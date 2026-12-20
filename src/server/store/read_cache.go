package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var cachedTables = []string{
	"ip_blocks", "scheduler_tasks", "scheduler_history", "backups", "owners", "api_tokens",
	"joke_public_ids", "security_reports", "captcha_challenges", "security_thanks",
	"health_request_totals", "health_request_buckets",
}

// ReadCache is a read-only SQLite replica of the non-secret, non-audit state
// needed by public routes while a remote libSQL database is unavailable.
type ReadCache struct {
	mu     sync.RWMutex
	store  *Store
	maxAge time.Duration
	dirty  bool
	closed bool
}

// OpenReadCache opens a private local SQLite cache and creates only the
// eligible schema. It never creates or copies app_secrets, audit, or per-request
// rate-limit counter tables.
func OpenReadCache(path string, maxAge time.Duration) (*ReadCache, error) {
	if maxAge <= 0 {
		return nil, errors.New("read cache max age must be positive")
	}
	store, err := OpenSQLite(path, PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		return nil, fmt.Errorf("open local database read cache: %w", err)
	}
	cache := &ReadCache{store: store, maxAge: maxAge}
	if err := cache.initialize(context.Background()); err != nil {
		_ = store.Close()
		return nil, err
	}
	return cache, nil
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
	return nil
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

// SyncFrom refreshes eligible tables in bounded batches from one consistent
// remote read transaction and commits each local batch atomically.
func (cache *ReadCache) SyncFrom(ctx context.Context, remote *Store) error {
	if cache == nil || remote == nil || !remote.IsRemote() {
		return errors.New("read cache requires an active remote database")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.closed {
		return errors.New("read cache is closed")
	}
	cache.dirty = true
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET dirty=1 WHERE id=1`)
		return err
	}); err != nil {
		return fmt.Errorf("mark local database cache unusable before sync: %w", err)
	}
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
		if err := syncCacheTable(syncContext, cache.store, remoteTx, table); err != nil {
			return fmt.Errorf("sync cache table %s: %w", table, err)
		}
	}
	err = remoteTx.Commit()
	if err != nil {
		return err
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE cache_state SET dirty=0, completed_at=? WHERE id=1`, time.Now().UTC().Unix())
		return err
	}); err != nil {
		return fmt.Errorf("mark local database cache usable after sync: %w", err)
	}
	cache.dirty = false
	return nil
}

func syncCacheTable(ctx context.Context, cache *Store, remoteTx *sql.Tx, table string) error {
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
	fullRefresh := updatedIndex < 0 || !initialized
	if err := cache.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cache_sync_keys WHERE table_name=?`, table); err != nil {
			return err
		}
		if fullRefresh {
			_, err := tx.ExecContext(ctx, "DELETE FROM "+quoteIdentifier(table))
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	query := "SELECT " + quoteColumns(columns) + " FROM " + quoteIdentifier(table)
	args := []any(nil)
	if updatedIndex >= 0 && initialized {
		query += " WHERE " + quoteIdentifier(columns[updatedIndex]) + " >= ?"
		args = append(args, watermark)
	}
	rows, err := remoteTx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	values := make([]any, len(columns))
	destinations := make([]any, len(columns))
	for index := range values {
		destinations[index] = &values[index]
	}
	batch := make([][]any, 0, 500)
	flushRows := func() error {
		if len(batch) == 0 {
			return nil
		}
		rowsToWrite := append([][]any(nil), batch...)
		statement := cacheUpsertSQL(table, columns, primaryKey)
		if err := cache.Write(ctx, func(tx *sql.Tx) error {
			for _, row := range rowsToWrite {
				if _, err := tx.ExecContext(ctx, statement, row...); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		batch = batch[:0]
		return waitCacheBatch(ctx)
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
		batch = append(batch, row)
		if len(batch) == 500 {
			if err := flushRows(); err != nil {
				_ = rows.Close()
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(batch) > 0 {
		if err := flushRows(); err != nil {
			return err
		}
	}
	if !fullRefresh {
		if err := reconcileCacheKeys(ctx, cache, remoteTx, table, primaryKey); err != nil {
			return err
		}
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
	return cache.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM cache_sync_keys WHERE table_name=?`, table); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO cache_meta(table_name, synced_at, watermark) VALUES(?, ?, ?) ON CONFLICT(table_name) DO UPDATE SET synced_at=excluded.synced_at, watermark=excluded.watermark`, table, time.Now().UTC().Unix(), currentWatermark)
		return err
	})
}

func reconcileCacheKeys(ctx context.Context, cache *Store, remoteTx *sql.Tx, table, primaryKey string) error {
	keys, err := remoteTx.QueryContext(ctx, "SELECT "+quoteIdentifier(primaryKey)+" FROM "+quoteIdentifier(table))
	if err != nil {
		return err
	}
	batch := make([]string, 0, 500)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		keysToWrite := append([]string(nil), batch...)
		if err := cache.Write(ctx, func(tx *sql.Tx) error {
			for _, key := range keysToWrite {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cache_sync_keys(table_name, value) VALUES(?, ?)`, table, key); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		batch = batch[:0]
		return waitCacheBatch(ctx)
	}
	for keys.Next() {
		var key any
		if err := keys.Scan(&key); err != nil {
			_ = keys.Close()
			return err
		}
		batch = append(batch, fmt.Sprint(key))
		if len(batch) == 500 {
			if err := flush(); err != nil {
				_ = keys.Close()
				return err
			}
		}
	}
	if err := keys.Err(); err != nil {
		_ = keys.Close()
		return err
	}
	if err := keys.Close(); err != nil {
		return err
	}
	if len(batch) > 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	statement := "DELETE FROM " + quoteIdentifier(table) + " WHERE " + quoteIdentifier(primaryKey) + " IN (SELECT " + quoteIdentifier(primaryKey) + " FROM " + quoteIdentifier(table) + " WHERE CAST(" + quoteIdentifier(primaryKey) + " AS TEXT) NOT IN (SELECT value FROM cache_sync_keys WHERE table_name=?) LIMIT 500)"
	for {
		var deleted int64
		if err := cache.Write(ctx, func(tx *sql.Tx) error {
			result, err := tx.ExecContext(ctx, statement, table)
			if err != nil {
				return err
			}
			deleted, err = result.RowsAffected()
			return err
		}); err != nil {
			return err
		}
		if deleted == 0 {
			return nil
		}
		if err := waitCacheBatch(ctx); err != nil {
			return err
		}
	}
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
	if cache.closed || cache.dirty {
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
	return cache.store.Close()
}
