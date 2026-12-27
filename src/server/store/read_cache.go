package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var cachedTables = []string{
	"app_secrets", "server_state", "update_check_state", "audit_log", "ip_blocks", "scheduler_tasks", "scheduler_history", "backups", "owners", "api_tokens",
	"joke_public_ids", "security_reports", "security_pgp_key_metadata", "pgp_private_exports",
	"captcha_challenges", "security_thanks", "health_request_totals", "health_request_buckets",
}

// ReadCache is a local SQLite replica of standard state. Rate-limit counters
// stay outside the mirror, and application secrets are encrypted at rest.
type ReadCache struct {
	mu        sync.RWMutex
	store     *Store
	path      string
	maxAge    time.Duration
	dirty     bool
	closed    bool
	secretKey []byte
	syncing   atomic.Bool
}

// OpenReadCache opens a private local SQLite mirror and creates the eligible
// schema without per-request rate-limit counters.
func OpenReadCache(path string, maxAge time.Duration) (*ReadCache, error) {
	if maxAge <= 0 {
		return nil, errors.New("read cache max age must be positive")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve local database cache path: %w", err)
	}
	store, err := OpenSQLite(absolutePath, PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		return nil, fmt.Errorf("open local database read cache: %w", err)
	}
	cache := &ReadCache{store: store, path: absolutePath, maxAge: maxAge}
	if err := cache.initialize(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	mode, err := cache.Mode(context.Background())
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("read local database cache mode: %w", err)
	}
	cache.syncing.Store(mode == "syncing")
	return cache, nil
}

// OpenFallbackStore opens a second SQLite handle to the existing mirror for
// the stable application store when startup cannot reach its remote primary.
func (cache *ReadCache) OpenFallbackStore(pool PoolConfig) (*Store, error) {
	if cache == nil {
		return nil, errors.New("local database cache is unavailable")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed || cache.path == "" {
		return nil, errors.New("local database cache is closed")
	}
	return OpenSQLite(cache.path, pool)
}

func (cache *ReadCache) initialize(ctx context.Context) error {
	allowed := make(map[string]struct{}, len(cachedTables))
	for _, table := range cachedTables {
		allowed[table] = struct{}{}
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cache_meta (table_name TEXT PRIMARY KEY, synced_at INTEGER NOT NULL, watermark TEXT NOT NULL DEFAULT '')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cache_sync_keys (table_name TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(table_name, value))`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cache_state (id INTEGER PRIMARY KEY CHECK(id=1), dirty INTEGER NOT NULL, completed_at INTEGER NOT NULL DEFAULT 0)`); err != nil {
			return err
		}
		if err := ensureCacheStateMode(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mirror_journal (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			table_name TEXT NOT NULL,
			row_key TEXT NOT NULL,
			op TEXT NOT NULL CHECK(op IN ('insert', 'update', 'delete')),
			row_data TEXT,
			base_updated_at TEXT,
			base_row TEXT,
			written_at TEXT NOT NULL
		)`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cache_state(id, dirty, completed_at) VALUES(1, 1, 0) ON CONFLICT(id) DO NOTHING`); err != nil {
			return err
		}
		for _, statement := range createTables {
			name := tableNameFromCreate(statement)
			if _, ok := allowed[name]; !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create cache table %s: %w", name, err)
			}
		}
		for _, statement := range createIndexes {
			name := indexTableName(statement)
			if _, ok := allowed[name]; !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create cache index for %s: %w", name, err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("initialize local database read cache: %w", err)
	}
	if err := cache.store.EnsurePGPSchema(ctx); err != nil {
		return fmt.Errorf("initialize local PGP metadata cache: %w", err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		for _, table := range cachedTables {
			if err := createMirrorJournalTriggers(ctx, tx, table); err != nil {
				return fmt.Errorf("create mirror journal triggers for %s: %w", table, err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("initialize mirror journal triggers: %w", err)
	}
	return nil
}

func ensureCacheStateMode(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(cache_state)`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ordinal, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&ordinal, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == "mode" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE cache_state ADD COLUMN mode TEXT NOT NULL DEFAULT 'normal'`)
	return err
}

func createMirrorJournalTriggers(ctx context.Context, tx *sql.Tx, table string) error {
	columns, primaryKey, err := tableDefinition(ctx, tx, table)
	if err != nil {
		return err
	}
	newRow := journalJSONExpression("NEW", columns)
	oldRow := journalJSONExpression("OLD", columns)
	updatedAt := "NULL"
	if columnIndex(columns, "updated_at") >= 0 {
		updatedAt = `CAST(OLD."updated_at" AS TEXT)`
	}
	triggers := []struct {
		operation string
		body      string
	}{
		{"insert", `CAST(NEW.` + quoteIdentifier(primaryKey) + ` AS TEXT), 'insert', ` + newRow + `, NULL, NULL`},
		{"update", `CAST(NEW.` + quoteIdentifier(primaryKey) + ` AS TEXT), 'update', ` + newRow + `, ` + updatedAt + `, ` + oldRow},
		{"delete", `CAST(OLD.` + quoteIdentifier(primaryKey) + ` AS TEXT), 'delete', NULL, ` + updatedAt + `, ` + oldRow},
	}
	for _, trigger := range triggers {
		name := "mirror_journal_" + table + "_" + trigger.operation
		statement := `CREATE TRIGGER IF NOT EXISTS ` + quoteIdentifier(name) + ` AFTER ` + strings.ToUpper(trigger.operation) + ` ON ` + quoteIdentifier(table) + `
WHEN (SELECT mode FROM cache_state WHERE id=1)='degraded'
BEGIN
INSERT INTO mirror_journal(table_name, row_key, op, row_data, base_updated_at, base_row, written_at)
VALUES (` + quoteSQLString(table) + `, ` + trigger.body + `, strftime('%Y-%m-%dT%H:%M:%fZ', 'now'));
END`
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if table == "app_secrets" {
		for _, operation := range []string{"INSERT", "UPDATE"} {
			name := "mirror_secret_guard_" + strings.ToLower(operation)
			statement := `CREATE TRIGGER IF NOT EXISTS ` + quoteIdentifier(name) + ` BEFORE ` + operation + ` ON "app_secrets"
WHEN (SELECT mode FROM cache_state WHERE id=1)='degraded' AND NEW."value" NOT LIKE 'enc:v1:%'
BEGIN
SELECT RAISE(ABORT, 'degraded mirror rejects plaintext application secrets');
END`
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	return nil
}

func journalJSONExpression(prefix string, columns []string) string {
	fields := make([]string, 0, len(columns)*2)
	for _, column := range columns {
		value := prefix + "." + quoteIdentifier(column)
		fields = append(fields, quoteSQLString(column), `json(CASE WHEN typeof(`+value+`)= 'blob' THEN '{"$blob":"' || hex(`+value+`) || '"}' ELSE json_quote(`+value+`) END)`)
	}
	return `json_object(` + strings.Join(fields, ", ") + `)`
}

func quoteSQLString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func tableNameFromCreate(statement string) string {
	fields := strings.Fields(statement)
	if len(fields) < 6 {
		return ""
	}
	return strings.Trim(fields[5], "(`")
}

func indexTableName(statement string) string {
	fields := strings.Fields(statement)
	for index, field := range fields {
		if strings.EqualFold(field, "ON") && index+1 < len(fields) {
			return strings.Trim(fields[index+1], "(`")
		}
	}
	return ""
}

// SyncFrom refreshes eligible tables from one consistent remote read transaction
// and commits each table's rows and metadata in one local transaction.
func (cache *ReadCache) SyncFrom(ctx context.Context, remote *Store) error {
	return cache.syncFrom(ctx, remote, false)
}

// FullSyncFrom replaces every mirrored table from the remote database.
func (cache *ReadCache) FullSyncFrom(ctx context.Context, remote *Store) error {
	return cache.syncFrom(ctx, remote, true)
}

func (cache *ReadCache) syncFrom(ctx context.Context, remote *Store, forceFullRefresh bool) error {
	if cache == nil || remote == nil || !remote.IsRemote() {
		return errors.New("read cache requires an active remote database")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.closed {
		return errors.New("read cache is closed")
	}
	var mode string
	var pending int64
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT mode FROM cache_state WHERE id=1`).Scan(&mode); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT count(*) FROM mirror_journal`).Scan(&pending)
	}); err != nil {
		return fmt.Errorf("read local mirror state before sync: %w", err)
	}
	if pending > 0 {
		return fmt.Errorf("cannot sync local database mirror with %d unapplied journal entries", pending)
	}
	cache.dirty = true
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET dirty=1, mode='syncing' WHERE id=1`)
		return err
	}); err != nil {
		return fmt.Errorf("mark local database cache unusable before sync: %w", err)
	}
	cache.syncing.Store(forceFullRefresh && mode == "degraded")
	syncCompleted := false
	defer func() {
		if syncCompleted {
			return
		}
		restored := true
		if err := cache.store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), `UPDATE cache_state SET mode=? WHERE id=1`, mode)
			return err
		}); err != nil {
			cache.dirty = true
			restored = false
		}
		cache.syncing.Store(!restored || mode == "syncing")
	}()
	remote.mu.RLock()
	defer remote.mu.RUnlock()
	if remote.readDB == nil {
		return errors.New("remote database reader is unavailable")
	}
	syncContext, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	remoteTx, err := remote.readDB.BeginTx(syncContext, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin consistent remote cache snapshot: %w", err)
	}
	defer func() { _ = remoteTx.Rollback() }()
	for _, table := range cachedTables {
		if err := syncCacheTable(syncContext, cache.store, remoteTx, table, forceFullRefresh, cache.secretKey); err != nil {
			return fmt.Errorf("sync cache table %s: %w", table, err)
		}
	}
	err = remoteTx.Commit()
	if err != nil {
		return err
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		finalMode := "normal"
		if mode == "degraded" {
			finalMode = "degraded"
		}
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET dirty=0, completed_at=?, mode=? WHERE id=1`, time.Now().UTC().Unix(), finalMode)
		return err
	}); err != nil {
		return fmt.Errorf("mark local database cache usable after sync: %w", err)
	}
	cache.dirty = false
	cache.syncing.Store(forceFullRefresh && mode == "degraded")
	syncCompleted = true
	return nil
}

func syncCacheTable(ctx context.Context, cache *Store, remoteTx *sql.Tx, table string, forceFullRefresh bool, secretKey []byte) error {
	columns, primaryKey, err := tableDefinition(ctx, remoteTx, table)
	if err != nil {
		return err
	}
	updatedIndex := columnIndex(columns, "updated_at")
	watermark := ""
	initialized := false
	if err := cache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT watermark FROM cache_meta WHERE table_name=?`, table).Scan(&watermark)
	}); err == nil {
		initialized = true
	}
	fullRefresh := forceFullRefresh || updatedIndex < 0 || !initialized
	query := "SELECT " + quoteColumns(columns) + " FROM " + quoteIdentifier(table)
	args := []any(nil)
	if updatedIndex >= 0 && initialized && !forceFullRefresh {
		query += " WHERE " + quoteIdentifier(columns[updatedIndex]) + " >= ?"
		args = append(args, watermark)
	}
	currentWatermark := watermark
	if updatedIndex >= 0 {
		var latest any
		if err := remoteTx.QueryRowContext(ctx, "SELECT MAX("+quoteIdentifier(columns[updatedIndex])+") FROM "+quoteIdentifier(table)).Scan(&latest); err != nil {
			return err
		}
		if latest != nil {
			currentWatermark = fmt.Sprint(latest)
		}
	}
	return cache.writeWithTimeout(ctx, 30*time.Minute, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cache_sync_keys WHERE table_name=?`, table); err != nil {
			return err
		}
		if fullRefresh {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+quoteIdentifier(table)); err != nil {
				return err
			}
		}
		statement := cacheUpsertSQL(table, columns, primaryKey)
		rows, err := remoteTx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		values := make([]any, len(columns))
		destinations := make([]any, len(values))
		for index := range values {
			destinations[index] = &values[index]
		}
		for rows.Next() {
			if err := rows.Scan(destinations...); err != nil {
				_ = rows.Close()
				return err
			}
			row := make([]any, len(values))
			for index, value := range values {
				if data, ok := value.([]byte); ok {
					row[index] = append([]byte(nil), data...)
				} else {
					row[index] = value
				}
			}
			if table == "app_secrets" {
				secretIndex := columnIndex(columns, "value")
				if secretIndex < 0 {
					_ = rows.Close()
					return errors.New("application secret value column is unavailable")
				}
				plain, ok := row[secretIndex].(string)
				if !ok {
					_ = rows.Close()
					return errors.New("application secret value is not text")
				}
				row[secretIndex], err = encryptMirrorSecret(plain, secretKey)
				if err != nil {
					_ = rows.Close()
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, statement, row...); err != nil {
				_ = rows.Close()
				return err
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if !fullRefresh {
			keys, err := remoteTx.QueryContext(ctx, "SELECT "+quoteIdentifier(primaryKey)+" FROM "+quoteIdentifier(table))
			if err != nil {
				return err
			}
			for keys.Next() {
				var key any
				if err := keys.Scan(&key); err != nil {
					_ = keys.Close()
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cache_sync_keys(table_name, value) VALUES(?, ?)`, table, fmt.Sprint(key)); err != nil {
					_ = keys.Close()
					return err
				}
			}
			if err := keys.Err(); err != nil {
				_ = keys.Close()
				return err
			}
			if err := keys.Close(); err != nil {
				return err
			}
			deleteStale := "DELETE FROM " + quoteIdentifier(table) + " WHERE CAST(" + quoteIdentifier(primaryKey) + " AS TEXT) NOT IN (SELECT value FROM cache_sync_keys WHERE table_name=?)"
			if _, err := tx.ExecContext(ctx, deleteStale, table); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM cache_sync_keys WHERE table_name=?`, table); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO cache_meta(table_name, synced_at, watermark) VALUES(?, ?, ?) ON CONFLICT(table_name) DO UPDATE SET synced_at=excluded.synced_at, watermark=excluded.watermark`, table, time.Now().UTC().Unix(), currentWatermark)
		return err
	})
}

func tableDefinition(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, table string) ([]string, string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+quoteIdentifier(table)+")")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()
	columns := make([]string, 0)
	primaryKey := ""
	for rows.Next() {
		var ordinal, notNull, primaryOrdinal int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&ordinal, &name, &columnType, &notNull, &defaultValue, &primaryOrdinal); err != nil {
			return nil, "", err
		}
		columns = append(columns, name)
		if primaryOrdinal > 0 {
			if primaryKey != "" {
				return nil, "", fmt.Errorf("table %s has a composite primary key", table)
			}
			primaryKey = name
		}
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(columns) == 0 || primaryKey == "" {
		return nil, "", fmt.Errorf("table %s has no columns or primary key", table)
	}
	return columns, primaryKey, nil
}

func cacheUpsertSQL(table string, columns []string, primaryKey string) string {
	marks := strings.TrimRight(strings.Repeat("?,", len(columns)), ",")
	updates := make([]string, 0, len(columns)-1)
	for _, column := range columns {
		if column != primaryKey {
			quoted := quoteIdentifier(column)
			updates = append(updates, quoted+"=excluded."+quoted)
		}
	}
	statement := "INSERT INTO " + quoteIdentifier(table) + " (" + quoteColumns(columns) + ") VALUES (" + marks + ") ON CONFLICT(" + quoteIdentifier(primaryKey) + ") "
	if len(updates) == 0 {
		return statement + "DO NOTHING"
	}
	return statement + "DO UPDATE SET " + strings.Join(updates, ",")
}

func waitCacheBatch(ctx context.Context) error {
	timer := time.NewTimer(10 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func quoteIdentifier(value string) string { return `"` + strings.ReplaceAll(value, `"`, `""`) + `"` }

func quoteColumns(columns []string) string {
	quoted := make([]string, len(columns))
	for index, column := range columns {
		quoted[index] = quoteIdentifier(column)
	}
	return strings.Join(quoted, ",")
}

func columnIndex(columns []string, name string) int {
	for index, column := range columns {
		if strings.EqualFold(column, name) {
			return index
		}
	}
	return -1
}

// CanServe reports whether every eligible table has a committed, fresh
// snapshot and no failed cache mutation has marked the replica dirty.
func (cache *ReadCache) CanServe(now time.Time) bool {
	if cache == nil {
		return false
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.canServeLocked(now)
}

func (cache *ReadCache) canServeLocked(now time.Time) bool {
	if cache.closed || cache.dirty || len(cache.secretKey) != 32 {
		return false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var count int
	var newest int64
	err := cache.store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*), min(synced_at) FROM cache_meta WHERE (SELECT dirty FROM cache_state WHERE id=1)=0 AND (SELECT completed_at FROM cache_state WHERE id=1)>0`).Scan(&count, &newest)
	})
	return err == nil && count == len(cachedTables) && newest > 0 && now.Sub(time.Unix(newest, 0)) <= cache.maxAge
}

// Read executes a query against the local replica only when its complete
// snapshot remains usable.
func (cache *ReadCache) Read(ctx context.Context, fn func(context.Context, *sql.DB) error) error {
	if cache == nil || fn == nil {
		return errors.New("no usable local database cache")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if !cache.canServeLocked(time.Now().UTC()) {
		return errors.New("no usable local database cache")
	}
	return cache.store.Read(ctx, fn)
}

// Invalidate removes cached rows after a failed post-write synchronization.
// The dirty flag remains set so partially cleared data cannot be served.
func (cache *ReadCache) Invalidate(ctx context.Context) error {
	if cache == nil {
		return nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.dirty = true
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET dirty=1 WHERE id=1`)
		return err
	}); err != nil {
		return fmt.Errorf("persist local database cache invalidation: %w", err)
	}
	for _, table := range cachedTables {
		var primaryKey string
		if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
			_, key, err := tableDefinition(ctx, db, table)
			primaryKey = key
			return err
		}); err != nil {
			return err
		}
		statement := "DELETE FROM " + quoteIdentifier(table) + " WHERE " + quoteIdentifier(primaryKey) + " IN (SELECT " + quoteIdentifier(primaryKey) + " FROM " + quoteIdentifier(table) + " LIMIT 500)"
		for {
			var deleted int64
			if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
				result, err := tx.ExecContext(ctx, statement)
				if err != nil {
					return err
				}
				deleted, err = result.RowsAffected()
				return err
			}); err != nil {
				return err
			}
			if deleted == 0 {
				break
			}
			if err := waitCacheBatch(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// SetMode persists the mirror's write-journaling state.
func (cache *ReadCache) SetMode(ctx context.Context, mode string) error {
	if cache == nil {
		return errors.New("local database cache is unavailable")
	}
	if mode != "normal" && mode != "degraded" && mode != "syncing" {
		return fmt.Errorf("invalid local database cache mode %q", mode)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.closed {
		return errors.New("local database cache is closed")
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET mode=? WHERE id=1`, mode)
		return err
	}); err != nil {
		return err
	}
	cache.syncing.Store(mode == "syncing")
	return nil
}

// IsSyncing reports a full mirror refresh without waiting for its long-held
// cache lock, allowing request middleware to return the required 503 promptly.
func (cache *ReadCache) IsSyncing() bool {
	return cache != nil && cache.syncing.Load()
}

// CanServeDegraded reports whether a complete committed snapshot is available
// for outage service, ignoring normal-operation freshness limits.
func (cache *ReadCache) CanServeDegraded() bool {
	if cache == nil {
		return false
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed || cache.dirty || len(cache.secretKey) != 32 {
		return false
	}
	var count int
	var dirty, completed int
	var mode string
	err := cache.store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT dirty, completed_at, mode FROM cache_state WHERE id=1`).Scan(&dirty, &completed, &mode); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT count(*) FROM cache_meta`).Scan(&count)
	})
	return err == nil && mode == "degraded" && dirty == 0 && completed > 0 && count == len(cachedTables)
}

// ReadDegraded reads the complete local mirror after it entered degraded mode.
func (cache *ReadCache) ReadDegraded(ctx context.Context, fn func(context.Context, *sql.DB) error) error {
	if cache == nil || fn == nil {
		return errors.New("no usable degraded database mirror")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed || cache.dirty || len(cache.secretKey) != 32 {
		return errors.New("no usable degraded database mirror")
	}
	var dirty, completed int
	var mode string
	var count int
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT dirty, completed_at, mode FROM cache_state WHERE id=1`).Scan(&dirty, &completed, &mode); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT count(*) FROM cache_meta`).Scan(&count)
	}); err != nil || mode != "degraded" || dirty != 0 || completed == 0 || count != len(cachedTables) {
		return errors.New("no usable degraded database mirror")
	}
	return cache.store.Read(ctx, fn)
}

// Mode reports the persisted mirror mode.
func (cache *ReadCache) Mode(ctx context.Context) (string, error) {
	if cache == nil {
		return "", errors.New("local database cache is unavailable")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed {
		return "", errors.New("local database cache is closed")
	}
	var mode string
	err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT mode FROM cache_state WHERE id=1`).Scan(&mode)
	})
	return mode, err
}

// JournalCount reports the number of locally committed outage mutations.
func (cache *ReadCache) JournalCount(ctx context.Context) (int64, error) {
	if cache == nil {
		return 0, errors.New("local database cache is unavailable")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed {
		return 0, errors.New("local database cache is closed")
	}
	var count int64
	err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM mirror_journal`).Scan(&count)
	})
	return count, err
}

// Close releases the local cache pools.
func (cache *ReadCache) Close() error {
	if cache == nil {
		return nil
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.closed {
		return nil
	}
	cache.closed = true
	wipeMirrorSecret(cache.secretKey)
	cache.secretKey = nil
	return cache.store.Close()
}
