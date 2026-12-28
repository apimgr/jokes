package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/metrics"
	"modernc.org/sqlite"
)

// PoolConfig configures the read pool. SQLite writes always use one connection.
type PoolConfig struct {
	MaxOpen     int
	MaxIdle     int
	MaxLifetime time.Duration
	MaxIdleTime time.Duration
}

// Store owns separate SQLite read and write pools so query-only enforcement
// prevents callers from accidentally writing through the reader pool.
type Store struct {
	mu             sync.RWMutex
	writeDB        *sql.DB
	readDB         *sql.DB
	remote         bool
	remoteFallback bool
	dialect        sqlDialect
	readCache      *ReadCache
}

// PoolStats returns aggregate connection-pool counters without exposing database contents.
func (s *Store) PoolStats() sql.DBStats {
	var combined sql.DBStats
	if s == nil {
		return combined
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, db := range []*sql.DB{s.readDB, s.writeDB} {
		if db == nil {
			continue
		}
		stats := db.Stats()
		combined.MaxOpenConnections += stats.MaxOpenConnections
		combined.OpenConnections += stats.OpenConnections
		combined.InUse += stats.InUse
		combined.Idle += stats.Idle
		combined.WaitCount += stats.WaitCount
		combined.WaitDuration += stats.WaitDuration
		combined.MaxIdleClosed += stats.MaxIdleClosed
		combined.MaxIdleTimeClosed += stats.MaxIdleTimeClosed
		combined.MaxLifetimeClosed += stats.MaxLifetimeClosed
	}
	return combined
}

type cacheReadContextKey struct{}

// WithCacheReadPermission marks a request context as eligible for the local
// read replica. Callers must only use it for routes that do not require secrets.
func WithCacheReadPermission(ctx context.Context) context.Context {
	return context.WithValue(ctx, cacheReadContextKey{}, true)
}

// ConfigureReadCache attaches the local replica to the stable store.
func (s *Store) ConfigureReadCache(cache *ReadCache) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.readCache = cache
	s.mu.Unlock()
}

func (s *Store) refreshReadCacheAfterWrite(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.RLock()
	cache, remote := s.readCache, s.remote
	s.mu.RUnlock()
	if !remote || cache == nil {
		return
	}
	if err := cache.SyncFrom(ctx, s); err != nil {
		invalidateErr := cache.Invalidate(ctx)
		log.Printf("WARN remote database write succeeded but local cache update failed: %s", metrics.SanitizeLogMessage(errors.Join(err, invalidateErr).Error()))
	}
}

// HasUsableReadCache reports whether an attached replica has a fresh complete snapshot.
func (s *Store) HasUsableReadCache() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	cache := s.readCache
	s.mu.RUnlock()
	if cache == nil {
		return false
	}
	mode, err := cache.Mode(context.Background())
	if err != nil {
		return false
	}
	if mode == "degraded" {
		return cache.CanServeDegraded()
	}
	return cache.CanServe(time.Now().UTC())
}

func (s *Store) degradedReadCache() *ReadCache {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	cache := s.readCache
	s.mu.RUnlock()
	if cache == nil {
		return nil
	}
	mode, err := cache.Mode(context.Background())
	if err != nil || mode != "degraded" || !cache.CanServeDegraded() {
		return nil
	}
	return cache
}

// NewUnavailableStore creates a stable store handle that reports database
// unavailability until a fully initialized candidate is installed.
func NewUnavailableStore() *Store { return &Store{} }

func (s *Store) sqlBoolean(value bool) any {
	if s.dialect == dialectPostgres {
		return value
	}
	return boolToInt(value)
}

// MarkRemoteFallback configures an opened mirror handle as the local backing
// store for a remote primary that could not be reached during startup.
func (s *Store) MarkRemoteFallback(driver string) error {
	if s == nil {
		return errors.New("database store is unavailable")
	}
	var dialect sqlDialect
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "libsql", "turso":
		dialect = dialectLibSQL
	case "postgres":
		dialect = dialectPostgres
	case "mysql":
		dialect = dialectMySQL
	case "mssql":
		dialect = dialectMSSQL
	default:
		return fmt.Errorf("unsupported remote database driver %q", driver)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readDB == nil || s.writeDB == nil {
		return errors.New("database fallback store is unavailable")
	}
	s.remote = true
	s.remoteFallback = true
	s.dialect = dialect
	return nil
}

// IsRemoteFallback reports whether this remote primary currently uses its
// local SQLite mirror because its remote pools are unavailable.
func (s *Store) IsRemoteFallback() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.remoteFallback
}

// Install replaces this store's pools with an initialized candidate. Active
// operations finish before the old pools are closed, and future operations
// use the new pair through this stable Store pointer.
func (s *Store) Install(candidate *Store) error {
	if s == nil || candidate == nil || s == candidate {
		return errors.New("database store replacement is invalid")
	}
	candidate.mu.Lock()
	readDB, writeDB, remote, remoteFallback, dialect := candidate.readDB, candidate.writeDB, candidate.remote, candidate.remoteFallback, candidate.dialect
	if readDB == nil || writeDB == nil {
		candidate.mu.Unlock()
		return errors.New("database candidate is unavailable")
	}
	candidate.readDB, candidate.writeDB = nil, nil
	candidate.mu.Unlock()

	s.mu.Lock()
	oldRead, oldWrite := s.readDB, s.writeDB
	s.readDB, s.writeDB, s.remote, s.remoteFallback, s.dialect = readDB, writeDB, remote, remoteFallback, dialect
	var closeErr error
	if oldRead != nil {
		closeErr = oldRead.Close()
	}
	if oldWrite != nil {
		if err := oldWrite.Close(); closeErr == nil {
			closeErr = err
		}
	}
	s.mu.Unlock()
	if closeErr != nil {
		log.Printf("WARN close replaced database pools failed")
	}
	return nil
}

// Uninstall detaches and closes active pools, returning the handle to its
// unavailable state after a failed higher-level initialization attempt.
func (s *Store) Uninstall() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	readDB, writeDB := s.readDB, s.writeDB
	s.readDB, s.writeDB, s.remote, s.remoteFallback, s.dialect = nil, nil, false, false, 0
	var closeErr error
	if readDB != nil {
		closeErr = readDB.Close()
	}
	if writeDB != nil {
		if err := writeDB.Close(); closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

// IsRemote reports whether the active connection targets a remote database.
func (s *Store) IsRemote() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.remote
}

// DriverName reports the normalized driver used by the active store.
func (s *Store) DriverName() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.dialect {
	case dialectSQLite:
		return "sqlite"
	case dialectLibSQL:
		return "libsql"
	case dialectPostgres:
		return "postgres"
	case dialectMySQL:
		return "mysql"
	case dialectMSSQL:
		return "mssql"
	default:
		return ""
	}
}

// ProbeRemote checks the remote primary directly, without routing through the
// local mirror. It is used by recovery orchestration to distinguish an outage
// from a healthy degraded-mode mirror.
func (s *Store) ProbeRemote(ctx context.Context) error {
	if s == nil || !s.IsRemote() {
		return errors.New("remote database is unavailable")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.remoteFallback {
		return errors.New("remote database is using its local fallback")
	}
	if s.readDB == nil || s.writeDB == nil {
		return errors.New("remote database handles are unavailable")
	}
	probeContext, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var result int
	if err := s.writeDB.QueryRowContext(probeContext, "SELECT 1").Scan(&result); err != nil {
		return fmt.Errorf("remote database write handle probe failed: %w", err)
	}
	if err := s.readDB.QueryRowContext(probeContext, "SELECT 1").Scan(&result); err != nil {
		return fmt.Errorf("remote database read handle probe failed: %w", err)
	}
	return nil
}

var activeMetrics atomic.Pointer[metrics.Metrics]

func SetMetrics(recorder *metrics.Metrics) { activeMetrics.Store(recorder) }

func (s *Store) UpdateMetrics() {
	if s == nil {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var open, inUse int
	if s.readDB != nil {
		stats := s.readDB.Stats()
		open += stats.OpenConnections
		inUse += stats.InUse
	}
	if s.writeDB != nil {
		stats := s.writeDB.Stats()
		open += stats.OpenConnections
		inUse += stats.InUse
	}
	if recorder := activeMetrics.Load(); recorder != nil {
		recorder.SetDatabaseConnections(open, inUse)
	}
}

var (
	busyWriteCount     atomic.Uint64
	busyWriteWaitNanos atomic.Uint64
)

const (
	sqliteWriteTimeout = 10 * time.Second
	remoteWriteTimeout = 30 * time.Second
	schemaWriteTimeout = 5 * time.Minute
	atomicWriteTimeout = 5 * time.Minute
)

// BusyMetrics returns write-lock waits longer than one second and their total
// accumulated duration for the database metrics exporter.
func BusyMetrics() (uint64, float64) {
	return busyWriteCount.Load(), float64(busyWriteWaitNanos.Load()) / float64(time.Second)
}

// OpenSQLite opens a local SQLite store with an immediate single-writer pool
// and a query-only reader pool.
func OpenSQLite(path string, pool PoolConfig) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("SQLite database path is empty")
	}
	if pool.MaxOpen <= 0 {
		pool.MaxOpen = 25
	}
	if pool.MaxIdle < 0 || pool.MaxIdle > pool.MaxOpen {
		pool.MaxIdle = 5
	}
	if pool.MaxIdle == 0 {
		pool.MaxIdle = 5
	}
	if pool.MaxLifetime <= 0 {
		pool.MaxLifetime = 5 * time.Minute
	}
	if pool.MaxIdleTime <= 0 {
		pool.MaxIdleTime = time.Minute
	}

	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(absolutePath), 0o700); err != nil {
		return nil, fmt.Errorf("secure database directory: %w", err)
	}
	file, err := os.OpenFile(absolutePath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create database file: %w", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("secure database file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close database file: %w", err)
	}

	baseURL := (&url.URL{Scheme: "file", Path: absolutePath}).String()
	baseQuery := url.Values{}
	baseQuery.Add("_pragma", "busy_timeout(10000)")
	baseQuery.Add("_pragma", "journal_mode(WAL)")
	baseQuery.Add("_pragma", "synchronous(NORMAL)")
	baseQuery.Add("_pragma", "foreign_keys(1)")
	writeURL := baseURL + "?" + baseQuery.Encode() + "&_txlock=immediate"
	readQuery := baseQuery
	readQuery.Add("_pragma", "query_only(1)")
	readURL := baseURL + "?" + readQuery.Encode()

	writeConnector, err := sqlite.NewConnector(writeURL)
	if err != nil {
		return nil, fmt.Errorf("create SQLite writer connector: %w", err)
	}
	writeDB := sql.OpenDB(debugConnector{Connector: writeConnector})
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	writeDB.SetConnMaxLifetime(0)
	writeDB.SetConnMaxIdleTime(0)

	readConnector, err := sqlite.NewConnector(readURL)
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("create SQLite reader connector: %w", err)
	}
	readDB := sql.OpenDB(debugConnector{Connector: readConnector})
	readDB.SetMaxOpenConns(pool.MaxOpen)
	readDB.SetMaxIdleConns(pool.MaxIdle)
	readDB.SetConnMaxLifetime(pool.MaxLifetime)
	readDB.SetConnMaxIdleTime(pool.MaxIdleTime)

	store := &Store{writeDB: writeDB, readDB: readDB, dialect: dialectSQLite}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := writeDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping SQLite writer: %w", err)
	}
	if err := readDB.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("ping SQLite reader: %w", err)
	}
	var journalMode string
	if err := writeDB.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("read SQLite journal mode: %w", err)
	}
	if !strings.EqualFold(journalMode, "wal") {
		_ = store.Close()
		return nil, sqliteWALModeError(absolutePath, journalMode)
	}
	return store, nil
}

func sqliteWALModeError(path, mode string) error {
	err := fmt.Errorf("SQLite database %q must use WAL journal mode; received %q", path, mode)
	log.Printf("ERROR SQLite database %q must use WAL journal mode; received %q", path, mode)
	return err
}

// Read runs a query-only callback with the required simple-query timeout.
func (s *Store) Read(ctx context.Context, fn func(context.Context, *sql.DB) error) error {
	started := time.Now()
	defer func() { commonhttputil.RecordServerTiming(ctx, "db", time.Since(started)) }()
	if s == nil {
		return errors.New("database reader is unavailable")
	}
	if fn == nil {
		return errors.New("database read callback is nil")
	}
	if cache := s.degradedReadCache(); cache != nil {
		return cache.ReadDegraded(ctx, fn)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	cachePermitted, _ := ctx.Value(cacheReadContextKey{}).(bool)
	if cachePermitted {
		cache := s.readCache
		if cache != nil && s.remote {
			started := time.Now()
			if cache.CanServe(time.Now().UTC()) {
				if err := cache.Read(ctx, fn); err == nil {
					debugReadCache("hit", started, nil)
					return nil
				} else {
					debugReadCache("miss", started, err)
				}
			} else {
				debugReadCache("miss", started, nil)
			}
		}
	}
	if s.readDB == nil {
		if cachePermitted && s.readCache != nil {
			started := time.Now()
			if err := s.readCache.Read(ctx, fn); err == nil {
				debugReadCache("hit", started, nil)
				return nil
			} else {
				debugReadCache("miss", started, err)
				return fmt.Errorf("database reader unavailable and local cache cannot answer: %w", err)
			}
		}
		return errors.New("database reader is closed")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := fn(ctx, s.readDB)
	cache := s.readCache
	remoteUnavailable := s.remote && err != nil && remoteConnectionUnavailable(s.readDB)
	if s.readDB == nil {
		remoteUnavailable = true
	}
	if cachePermitted && remoteUnavailable && cache != nil {
		started := time.Now()
		if cacheErr := cache.Read(ctx, fn); cacheErr == nil {
			debugReadCache("hit", started, nil)
			return nil
		} else {
			debugReadCache("miss", started, cacheErr)
			return errors.Join(err, fmt.Errorf("read local database cache: %w", cacheErr))
		}
	}
	if remoteUnavailable && cache != nil && cache.CanServe(time.Now().UTC()) {
		if modeErr := cache.SetMode(ctx, "degraded"); modeErr == nil && cache.CanServeDegraded() {
			if cacheErr := cache.ReadDegraded(ctx, fn); cacheErr == nil {
				return nil
			} else {
				return errors.Join(err, fmt.Errorf("read degraded local database mirror: %w", cacheErr))
			}
		}
	}
	return err
}

func remoteConnectionUnavailable(db *sql.DB) bool {
	if db == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return db.PingContext(ctx) != nil
}

// Write runs a bounded write transaction, using the SQLite or remote database
// deadline, and retries SQLite busy and locked errors.
func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.writeWithTimeout(ctx, 0, fn)
}

// WriteAtomic runs an explicitly long, bounded transaction for owner privacy
// deletion and PGP key rotation, which must remain atomic when they process
// their bounded records.
func (s *Store) WriteAtomic(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.writeWithTimeout(ctx, atomicWriteTimeout, fn)
}

func (s *Store) writeWithTimeout(ctx context.Context, timeout time.Duration, fn func(*sql.Tx) error) error {
	started := time.Now()
	defer func() { commonhttputil.RecordServerTiming(ctx, "db", time.Since(started)) }()
	if s == nil {
		return errors.New("database writer is unavailable")
	}
	if fn == nil {
		return errors.New("database write callback is nil")
	}
	if cache := s.degradedReadCache(); cache != nil {
		return cache.store.writeWithTimeout(ctx, timeout, fn)
	}
	s.mu.RLock()
	lockHeld := true
	defer func() {
		if lockHeld {
			s.mu.RUnlock()
		}
	}()
	if s.writeDB == nil {
		return errors.New("database writer is closed")
	}
	if timeout <= 0 {
		timeout = sqliteWriteTimeout
		if s.remote {
			timeout = remoteWriteTimeout
		}
	}
	if fn == nil {
		return errors.New("database write callback is nil")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	caller := "unknown"
	if pc, _, _, ok := runtime.Caller(1); ok {
		if function := runtime.FuncForPC(pc); function != nil {
			caller = function.Name()
		}
	}
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		var wait time.Duration
		wait, err = s.writeOnce(ctx, fn)
		busyWriteWaitNanos.Add(uint64(wait))
		if wait > time.Second {
			busyWriteCount.Add(1)
			log.Printf("WARN db.busy wait_ms=%d caller=%s", wait.Milliseconds(), caller)
		}
		if recorder := activeMetrics.Load(); recorder != nil {
			recorder.ObserveDatabaseWriteWait(wait)
			if isBusy(err) {
				recorder.ObserveDatabaseBusy()
			}
		}
		if !isBusy(err) {
			if err != nil && s.remote && s.readCache != nil && remoteConnectionUnavailable(s.writeDB) {
				cache := s.readCache
				if cache.CanServe(time.Now().UTC()) {
					s.mu.RUnlock()
					lockHeld = false
					if modeErr := cache.SetMode(ctx, "degraded"); modeErr == nil && cache.CanServeDegraded() {
						return cache.store.writeWithTimeout(ctx, timeout, fn)
					}
					return errors.Join(err, errors.New("local database mirror is not usable for outage writes"))
				}
			}
			s.mu.RUnlock()
			lockHeld = false
			if err == nil {
				s.refreshReadCacheAfterWrite(ctx)
			}
			return err
		}
		sleepFor := time.Duration(25<<attempt)*time.Millisecond + time.Duration(rand.Intn(25))*time.Millisecond
		select {
		case <-time.After(sleepFor):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (s *Store) writeOnce(ctx context.Context, fn func(*sql.Tx) error) (time.Duration, error) {
	started := time.Now()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	wait := time.Since(started)
	if err != nil {
		return wait, err
	}
	if err := fn(tx); err != nil {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			return wait, errors.Join(err, fmt.Errorf("rollback write transaction: %w", rollbackErr))
		}
		return wait, err
	}
	err = tx.Commit()
	return wait, err
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToUpper(err.Error())
	return strings.Contains(message, "SQLITE_BUSY") || strings.Contains(message, "SQLITE_LOCKED") || strings.Contains(message, "DATABASE IS LOCKED")
}

// Checkpoint flushes the WAL before shutdown.
func (s *Store) Checkpoint(ctx context.Context) error {
	if s.IsRemote() {
		return nil
	}
	if s == nil {
		return errors.New("database writer is unavailable")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.writeDB == nil {
		return errors.New("database writer is closed")
	}
	if s.remote {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := s.writeDB.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// SnapshotSQLite creates a consistent SQLite snapshot through the serialized
// writer connection. The destination must not already exist.
func (s *Store) SnapshotSQLite(ctx context.Context, destination string) error {
	if s == nil || strings.TrimSpace(destination) == "" {
		return errors.New("SQLite snapshot destination is required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.writeDB == nil {
		return errors.New("database writer is unavailable")
	}
	if s.remote {
		return errors.New("SQLite snapshots are unavailable for remote databases")
	}
	absolute, err := filepath.Abs(filepath.Clean(destination))
	if err != nil {
		return fmt.Errorf("resolve SQLite snapshot destination: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0o700); err != nil {
		return fmt.Errorf("create SQLite snapshot directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(absolute), 0o700); err != nil {
		return fmt.Errorf("secure SQLite snapshot directory: %w", err)
	}
	if _, err := os.Lstat(absolute); err == nil {
		return errors.New("SQLite snapshot destination already exists")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect SQLite snapshot destination: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, atomicWriteTimeout)
	defer cancel()
	if _, err := s.writeDB.ExecContext(ctx, "VACUUM INTO ?", absolute); err != nil {
		_ = os.Remove(absolute)
		return fmt.Errorf("create consistent SQLite snapshot: %w", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		_ = os.Remove(absolute)
		return fmt.Errorf("inspect created SQLite snapshot: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(absolute)
		return errors.New("created SQLite snapshot is not a regular file")
	}
	if err := os.Chmod(absolute, 0o600); err != nil {
		_ = os.Remove(absolute)
		return fmt.Errorf("secure SQLite snapshot file: %w", err)
	}
	return nil
}

// Close closes the read pool before the write pool, after any checkpoint.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var firstErr error
	if s.readDB != nil {
		firstErr = s.readDB.Close()
	}
	if s.writeDB != nil {
		if err := s.writeDB.Close(); firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
