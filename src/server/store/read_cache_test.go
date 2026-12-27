package store

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestReadCache(t *testing.T, path string) *ReadCache {
	t.Helper()
	cache, err := OpenReadCache(path, time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
	if err := cache.SetSecretEncryptionKey(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		_ = cache.Close()
		t.Fatalf("SetSecretEncryptionKey() error = %v", err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func TestReadCacheSnapshotIncludesEncryptedSecretTable(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-1', 'Researcher', 'low', '2026-01-01')`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO server_state(key, value) VALUES('owner_cookie_legacy_window', '{"started_at":"2026-01-01T00:00:00Z","expires_at":"2026-01-02T00:00:00Z"}')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO update_check_state(id, channel, current_version, latest_version, available, checked_at) VALUES('server', 'stable', '1.0.0', '1.1.0', 1, 1767225600)`)
		return err
	}); err != nil {
		t.Fatalf("insert remote cached row: %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "cache.db"))
	t.Cleanup(func() { _ = readCache.Close() })
	if readCache.CanServe(time.Now().UTC()) {
		t.Fatal("empty cache was reported usable")
	}
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom() error = %v", err)
	}
	if !readCache.CanServe(time.Now().UTC()) {
		t.Fatal("complete cache snapshot was not usable")
	}
	var excludedTables, mirroredTables, secretTables int
	var stateValue, updateVersion string
	if err := readCache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='rate_limits'`).Scan(&excludedTables); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='app_secrets'`).Scan(&secretTables); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('server_state', 'update_check_state', 'audit_log', 'security_pgp_key_metadata', 'pgp_private_exports')`).Scan(&mirroredTables); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key='owner_cookie_legacy_window'`).Scan(&stateValue); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT latest_version FROM update_check_state WHERE id='server'`).Scan(&updateVersion)
	}); err != nil {
		t.Fatalf("check local mirror tables: %v", err)
	}
	if excludedTables != 0 || mirroredTables != 5 || secretTables != 1 || updateVersion != "1.1.0" || stateValue == "" {
		t.Fatalf("excluded/mirrored/secret cache tables/state = %d/%d/%d/%q/%q, want 0/5/1/nonempty/1.1.0", excludedTables, mirroredTables, secretTables, stateValue, updateVersion)
	}
	var credit string
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id = ?`, "SEC-1").Scan(&credit)
	}); err != nil || credit != "Researcher" {
		t.Fatalf("cached security acknowledgment = %q, %v", credit, err)
	}
}

func TestRemotePrimaryStartsFromCompletedMirrorFallback(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "fallback-source.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.SetSecret(ctx, "installation_secret", "cached-secret"); err != nil {
		t.Fatalf("SetSecret(): %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "fallback-cache.db"))
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom(): %v", err)
	}
	if err := readCache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	if !readCache.CanServeDegraded() {
		t.Fatal("completed encrypted mirror cannot serve degraded startup")
	}

	fallback, err := readCache.OpenFallbackStore(PoolConfig{MaxOpen: 2, MaxIdle: 1})
	if err != nil {
		t.Fatalf("OpenFallbackStore(): %v", err)
	}
	if err := fallback.MarkRemoteFallback("postgres"); err != nil {
		_ = fallback.Close()
		t.Fatalf("MarkRemoteFallback(): %v", err)
	}
	fallback.ConfigureReadCache(readCache)
	stable := NewUnavailableStore()
	stable.ConfigureReadCache(readCache)
	if err := stable.Install(fallback); err != nil {
		_ = fallback.Close()
		t.Fatalf("Install(): %v", err)
	}
	t.Cleanup(func() { _ = stable.Close() })
	if !stable.IsRemote() || !stable.IsRemoteFallback() || stable.DriverName() != "postgres" {
		t.Fatalf("fallback store identity = remote %t, fallback %t, driver %q", stable.IsRemote(), stable.IsRemoteFallback(), stable.DriverName())
	}
	if secret, err := stable.Secret(ctx, "installation_secret"); err != nil || secret != "cached-secret" {
		t.Fatalf("fallback secret = %q, %v", secret, err)
	}
	if err := stable.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-STARTUP', 'Offline', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("fallback write: %v", err)
	}
	if count, err := readCache.JournalCount(ctx); err != nil || count != 1 {
		t.Fatalf("fallback journal count = %d, %v; want 1", count, err)
	}
	if err := readCache.FullSyncFrom(ctx, remote); err == nil {
		t.Fatal("full sync unexpectedly replaced a mirror with a pending journal")
	}
	if err := stable.ProbeRemote(ctx); err == nil {
		t.Fatal("remote probe unexpectedly succeeded against the local fallback")
	}
}

func TestStoreUsesPermittedCacheWhenRemoteStoreUnavailable(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-unavailable.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-2', 'Another Researcher', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("insert remote cached row: %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "offline-cache.db"))
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom() error = %v", err)
	}
	store := NewUnavailableStore()
	store.ConfigureReadCache(readCache)
	var credit string
	if err := store.Read(WithCacheReadPermission(ctx), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id = ?`, "SEC-2").Scan(&credit)
	}); err != nil || credit != "Another Researcher" {
		t.Fatalf("offline permitted cache read = %q, %v", credit, err)
	}
	if err := store.Read(ctx, func(context.Context, *sql.DB) error { return nil }); err == nil {
		t.Fatal("unclassified read unexpectedly used the offline cache")
	}
}

func TestReadCacheWatermarkUpsertsAndReconcilesDeletedRows(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-watermark.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports (tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, updated_at) VALUES ('SEC-OLD', 1, 'low', 'web', X'01', 'AES-256-GCM', 'hash-old', '2026-01-01T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote security report: %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "watermark-cache.db"))
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom() error = %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET token_hash='hash-updated', updated_at='2026-01-02T00:00:00Z' WHERE tracking_id='SEC-OLD'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports (tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, updated_at) VALUES ('SEC-NEW', 2, 'low', 'web', X'02', 'AES-256-GCM', 'hash-new', '2026-01-02T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("update remote security reports: %v", err)
	}
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("incremental SyncFrom() error = %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM security_reports WHERE tracking_id='SEC-OLD'`)
		return err
	}); err != nil {
		t.Fatalf("delete remote security report: %v", err)
	}
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("deletion SyncFrom() error = %v", err)
	}
	var remaining int
	var tokenHash string
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM security_reports`).Scan(&remaining); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT token_hash FROM security_reports WHERE tracking_id='SEC-NEW'`).Scan(&tokenHash)
	}); err != nil {
		t.Fatalf("read reconciled cache rows: %v", err)
	}
	if remaining != 1 || tokenHash != "hash-new" {
		t.Fatalf("cached security reports count/hash = %d/%q, want 1/\"hash-new\"", remaining, tokenHash)
	}
}

func TestReadCacheFullSyncReplacesRowsBeyondWatermark(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-full-sync.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports (tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, updated_at) VALUES ('SEC-FULL', 1, 'low', 'web', X'01', 'AES-256-GCM', 'remote-value', '2026-01-01T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("insert remote security report: %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "full-sync-cache.db"))
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom() error = %v", err)
	}
	var initialRows int
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM security_reports WHERE tracking_id='SEC-FULL'`).Scan(&initialRows)
	}); err != nil || initialRows != 1 {
		t.Fatalf("initial cache rows = %d, err = %v; want one", initialRows, err)
	}
	if err := readCache.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET token_hash='stale-local-value' WHERE tracking_id='SEC-FULL'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE cache_meta SET watermark='2027-01-01T00:00:00Z' WHERE table_name='security_reports'`)
		return err
	}); err != nil {
		t.Fatalf("prepare stale cache row: %v", err)
	}
	var remoteRows int
	if err := remote.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM security_reports WHERE tracking_id='SEC-FULL'`).Scan(&remoteRows)
	}); err != nil || remoteRows != 1 {
		t.Fatalf("remote rows before full sync = %d, err = %v; want one", remoteRows, err)
	}
	if err := readCache.FullSyncFrom(ctx, remote); err != nil {
		t.Fatalf("FullSyncFrom() error = %v", err)
	}
	var tokenHash string
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT token_hash FROM security_reports WHERE tracking_id='SEC-FULL'`).Scan(&tokenHash)
	}); err != nil {
		t.Fatalf("read full-synced security report: %v", err)
	}
	if tokenHash != "remote-value" {
		t.Fatalf("full-synced token_hash = %q, want remote-value", tokenHash)
	}
}

func TestFullSyncKeepsWriteGuardUntilApplicationLeavesDegradedMode(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "sync-guard-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatal(err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	cache := openTestReadCache(t, filepath.Join(root, "sync-guard-cache.db"))
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatal(err)
	}
	if err := cache.FullSyncFrom(ctx, remote); err != nil {
		t.Fatalf("FullSyncFrom(): %v", err)
	}
	if !cache.IsSyncing() {
		t.Fatal("write guard cleared before the application switched to remote mode")
	}
	if err := cache.SetMode(ctx, "normal"); err != nil {
		t.Fatalf("SetMode(normal): %v", err)
	}
	if cache.IsSyncing() {
		t.Fatal("write guard remained active after normal mode was restored")
	}
}

func TestReadCacheTableRefreshRollsBackAsOneTransaction(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-atomic-table.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-BASE', 'Baseline', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote acknowledgment: %v", err)
	}
	readCache := openTestReadCache(t, filepath.Join(root, "atomic-table-cache.db"))
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom() error = %v", err)
	}
	if err := readCache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TRIGGER reject_cache_row BEFORE INSERT ON security_thanks WHEN NEW.tracking_id='SEC-FAIL' BEGIN SELECT RAISE(ABORT, 'forced cache sync failure'); END`)
		return err
	}); err != nil {
		t.Fatalf("create cache failure trigger: %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-FAIL', 'Failure row', 'low', '2026-01-02')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote row that fails cache insert: %v", err)
	}
	if err := readCache.SyncFrom(ctx, remote); err == nil {
		t.Fatal("SyncFrom() unexpectedly succeeded after local table insert was rejected")
	}
	var cachedRows int
	if err := readCache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM security_thanks`).Scan(&cachedRows)
	}); err != nil {
		t.Fatalf("read table after failed sync: %v", err)
	}
	if cachedRows != 1 {
		t.Fatalf("cached rows after failed table refresh = %d, want unchanged baseline row", cachedRows)
	}
}

func TestReadCachePersistedDirtyStateSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-dirty.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	cachePath := filepath.Join(root, "dirty-cache.db")
	readCache := openTestReadCache(t, cachePath)
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom() error = %v", err)
	}
	remote.mu.Lock()
	closeErr := remote.readDB.Close()
	remote.mu.Unlock()
	if closeErr != nil {
		t.Fatalf("close remote reader to interrupt sync: %v", closeErr)
	}
	if err := readCache.SyncFrom(ctx, remote); err == nil {
		t.Fatal("SyncFrom() unexpectedly succeeded after remote reader closed")
	}
	if readCache.CanServe(time.Now().UTC()) {
		t.Fatal("cache stayed usable after sync was interrupted")
	}
	if err := readCache.Close(); err != nil {
		t.Fatalf("close interrupted cache: %v", err)
	}
	reopened := openTestReadCache(t, cachePath)
	if reopened.CanServe(time.Now().UTC()) {
		t.Fatal("reopened interrupted cache was reported usable")
	}
	if err := reopened.Invalidate(ctx); err != nil {
		t.Fatalf("Invalidate() error = %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close invalidated cache: %v", err)
	}
	reopened = openTestReadCache(t, cachePath)
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.CanServe(time.Now().UTC()) {
		t.Fatal("reopened invalidated cache was reported usable")
	}
}

func TestReadCacheJournalsMutationsAtomicallyOnlyInDegradedMode(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	cache := openTestReadCache(t, filepath.Join(root, "journal-cache.db"))
	t.Cleanup(func() { _ = cache.Close() })
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-JOURNAL', 'First', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("normal-mode insert: %v", err)
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 0 {
		t.Fatalf("normal-mode journal count = %d, %v; want 0", count, err)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	if cache.IsSyncing() {
		t.Fatal("degraded mirror reported that it was syncing")
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE security_thanks SET credit='Second' WHERE tracking_id='SEC-JOURNAL'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM security_thanks WHERE tracking_id='SEC-JOURNAL'`)
		return err
	}); err != nil {
		t.Fatalf("degraded-mode mutations: %v", err)
	}
	if err := cache.SetMode(ctx, "syncing"); err != nil {
		t.Fatalf("SetMode(syncing): %v", err)
	}
	if !cache.IsSyncing() {
		t.Fatal("syncing mirror did not publish its nonblocking state")
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("restore degraded mode: %v", err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-ROLLBACK', 'Rolled back', 'low', '2026-01-01')`); err != nil {
			return err
		}
		return tx.Rollback()
	}); err == nil {
		t.Fatal("write callback unexpectedly committed after explicit rollback")
	}
	var entries []struct {
		Table       string
		RowKey      string
		Operation   string
		RowData     string
		BaseUpdated sql.NullString
		BaseRow     sql.NullString
	}
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT table_name, row_key, op, coalesce(row_data, ''), base_updated_at, base_row FROM mirror_journal ORDER BY seq`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var entry struct {
				Table       string
				RowKey      string
				Operation   string
				RowData     string
				BaseUpdated sql.NullString
				BaseRow     sql.NullString
			}
			if err := rows.Scan(&entry.Table, &entry.RowKey, &entry.Operation, &entry.RowData, &entry.BaseUpdated, &entry.BaseRow); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return rows.Err()
	}); err != nil {
		t.Fatalf("read mirror journal: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("journal rows = %d, want update and delete only", len(entries))
	}
	if entries[0].Table != "security_thanks" || entries[0].RowKey != "SEC-JOURNAL" || entries[0].Operation != "update" || !strings.Contains(entries[0].RowData, `"credit":"Second"`) || !entries[0].BaseRow.Valid {
		t.Fatalf("update journal entry = %+v", entries[0])
	}
	if entries[1].Operation != "delete" || entries[1].RowData != "" || !strings.Contains(entries[1].BaseRow.String, `"credit":"Second"`) {
		t.Fatalf("delete journal entry = %+v", entries[1])
	}
	remote := openTestStore(t, filepath.Join(root, "journal-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := cache.FullSyncFrom(ctx, remote); err == nil {
		t.Fatal("full sync unexpectedly discarded pending outage journal entries")
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 2 {
		t.Fatalf("journal count after rejected sync = %d, %v; want 2", count, err)
	}
}

func TestReadCacheReplayAppliesSkipsAndPreservesConflicts(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "replay-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-APPLY', 'Base', 'low', '2026-01-01'), ('SEC-CONFLICT', 'Base', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote acknowledgments: %v", err)
	}
	cache := openTestReadCache(t, filepath.Join(root, "replay-cache.db"))
	t.Cleanup(func() { _ = cache.Close() })
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom(): %v", err)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE security_thanks SET credit='Local applied' WHERE tracking_id='SEC-APPLY'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE security_thanks SET credit='Local conflict' WHERE tracking_id='SEC-CONFLICT'`)
		return err
	}); err != nil {
		t.Fatalf("write degraded mirror rows: %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE security_thanks SET credit='Remote conflict' WHERE tracking_id='SEC-CONFLICT'`)
		return err
	}); err != nil {
		t.Fatalf("update conflicting remote row: %v", err)
	}
	summary, err := cache.ReplayJournal(ctx, remote)
	if err != nil {
		t.Fatalf("ReplayJournal(): %v", err)
	}
	if summary.Applied != 1 || summary.Skipped != 0 || len(summary.Conflicts) != 1 {
		t.Fatalf("replay summary = %+v, want one applied and one conflict", summary)
	}
	conflict := summary.Conflicts[0]
	if conflict.Table != "security_thanks" || conflict.RowKey != "SEC-CONFLICT" || conflict.LocalUpdated != "" || conflict.RemoteUpdated != "" {
		t.Fatalf("conflict record = %+v, want safe identity and empty timestamps", conflict)
	}
	var applied, preserved string
	if err := remote.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-APPLY'`).Scan(&applied); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-CONFLICT'`).Scan(&preserved)
	}); err != nil {
		t.Fatalf("read remote replay results: %v", err)
	}
	if applied != "Local applied" || preserved != "Remote conflict" {
		t.Fatalf("remote replay values applied=%q preserved=%q", applied, preserved)
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 0 {
		t.Fatalf("journal after replay = %d, %v; want empty", count, err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO mirror_journal(table_name, row_key, op, row_data, base_updated_at, base_row, written_at)
			VALUES('security_thanks', 'SEC-APPLY', 'update', '{"tracking_id":"SEC-APPLY","credit":"Local applied","severity":"low","disclosed_on":"2026-01-01"}', NULL,
			'{"tracking_id":"SEC-APPLY","credit":"Base","severity":"low","disclosed_on":"2026-01-01"}', '2026-01-01T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("seed idempotent replay row: %v", err)
	}
	summary, err = cache.ReplayJournal(ctx, remote)
	if err != nil || summary.Applied != 0 || summary.Skipped != 1 || len(summary.Conflicts) != 0 {
		t.Fatalf("idempotent replay summary = %+v, %v; want one skipped", summary, err)
	}
}

func TestReadCacheReplayUsesUpdatedAtAndRestoresJournalBlobs(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "replay-blob-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports(tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, updated_at)
			VALUES('SEC-BLOB', 1, 'low', 'web', X'010203', 'AES-256-GCM', 'old-hash', '2026-01-01T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote security report: %v", err)
	}
	cache := openTestReadCache(t, filepath.Join(root, "replay-blob-cache.db"))
	t.Cleanup(func() { _ = cache.Close() })
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom(): %v", err)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE security_reports SET body_enc=X'0405', token_hash='new-hash', updated_at='2026-01-02T00:00:00Z' WHERE tracking_id='SEC-BLOB'`)
		return err
	}); err != nil {
		t.Fatalf("update degraded security report: %v", err)
	}
	var rowData string
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT row_data FROM mirror_journal WHERE table_name='security_reports'`).Scan(&rowData)
	}); err != nil {
		t.Fatalf("read blob journal row: %v", err)
	}
	if !strings.Contains(rowData, `"$blob":"0405"`) {
		t.Fatalf("journal row did not preserve the BLOB marker: %s", rowData)
	}
	summary, err := cache.ReplayJournal(ctx, remote)
	if err != nil || summary.Applied != 1 {
		t.Fatalf("ReplayJournal() = %+v, %v; want one applied row", summary, err)
	}
	var body []byte
	var updatedAt string
	if err := remote.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT body_enc, updated_at FROM security_reports WHERE tracking_id='SEC-BLOB'`).Scan(&body, &updatedAt)
	}); err != nil {
		t.Fatalf("read replayed remote report: %v", err)
	}
	if !bytes.Equal(body, []byte{0x04, 0x05}) || updatedAt != "2026-01-02T00:00:00Z" {
		t.Fatalf("replayed body/time = %x/%q", body, updatedAt)
	}
}

func TestReadCacheEncryptsApplicationSecretsAndReplaysCiphertext(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "secret-mirror-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.SetSecret(ctx, "installation_secret", "initial-private-secret"); err != nil {
		t.Fatalf("seed remote application secret: %v", err)
	}
	cache := openTestReadCache(t, filepath.Join(root, "secret-mirror-cache.db"))
	t.Cleanup(func() { _ = cache.Close() })
	key := bytes.Repeat([]byte{0x42}, 32)
	if err := cache.SetSecretEncryptionKey(key); err != nil {
		t.Fatalf("SetSecretEncryptionKey(): %v", err)
	}
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom(): %v", err)
	}
	var encrypted string
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name='installation_secret'`).Scan(&encrypted)
	}); err != nil {
		t.Fatalf("read encrypted mirror secret: %v", err)
	}
	if !strings.HasPrefix(encrypted, mirrorSecretPrefix) || strings.Contains(encrypted, "initial-private-secret") {
		t.Fatalf("mirror secret is not encrypted: %q", encrypted)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	if !cache.CanServeDegraded() {
		t.Fatal("complete encrypted mirror was not available in degraded mode")
	}
	if value, err := cache.Secret(ctx, "installation_secret"); err != nil || value != "initial-private-secret" {
		t.Fatalf("degraded secret read = %q, %v", value, err)
	}
	if err := cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE app_secrets SET value='plaintext-write' WHERE name='installation_secret'`)
		return err
	}); err == nil {
		t.Fatal("degraded mirror accepted a plaintext application secret write")
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 0 {
		t.Fatalf("journal after rejected plaintext secret = %d, %v; want 0", count, err)
	}
	if err := cache.SetSecret(ctx, "installation_secret", "replacement-private-secret"); err != nil {
		t.Fatalf("update degraded mirrored secret: %v", err)
	}
	var journalData string
	if err := cache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT row_data FROM mirror_journal WHERE table_name='app_secrets'`).Scan(&journalData)
	}); err != nil {
		t.Fatalf("read encrypted secret journal entry: %v", err)
	}
	if strings.Contains(journalData, "replacement-private-secret") || !strings.Contains(journalData, mirrorSecretPrefix) {
		t.Fatalf("journal exposed plaintext secret: %s", journalData)
	}
	summary, err := cache.ReplayJournal(ctx, remote)
	if err != nil || summary.Applied != 1 {
		t.Fatalf("ReplayJournal() = %+v, %v; want one applied row", summary, err)
	}
	if value, err := remote.Secret(ctx, "installation_secret"); err != nil || value != "replacement-private-secret" {
		t.Fatalf("remote replayed secret = %q, %v", value, err)
	}
}

func TestUnavailableStoreUsesDegradedMirrorForReadsAndWrites(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "degraded-store-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.SetSecret(ctx, "installation_secret", "remote-secret"); err != nil {
		t.Fatalf("seed remote application secret: %v", err)
	}
	cache := openTestReadCache(t, filepath.Join(root, "degraded-store-cache.db"))
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom(): %v", err)
	}
	if err := cache.SetMode(ctx, "degraded"); err != nil {
		t.Fatalf("SetMode(degraded): %v", err)
	}
	store := NewUnavailableStore()
	store.ConfigureReadCache(cache)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-OFFLINE', 'Local', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("degraded Store.Write(): %v", err)
	}
	var credit string
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-OFFLINE'`).Scan(&credit)
	}); err != nil || credit != "Local" {
		t.Fatalf("degraded Store.Read() = %q, %v", credit, err)
	}
	if err := store.SetSecret(ctx, "installation_secret", "local-secret"); err != nil {
		t.Fatalf("degraded Store.SetSecret(): %v", err)
	}
	if secret, err := store.Secret(ctx, "installation_secret"); err != nil || secret != "local-secret" {
		t.Fatalf("degraded Store.Secret() = %q, %v", secret, err)
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 2 {
		t.Fatalf("degraded journal count = %d, %v; want row and secret mutations", count, err)
	}
	var remoteRows int
	if err := remote.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM security_thanks WHERE tracking_id='SEC-OFFLINE'`).Scan(&remoteRows)
	}); err != nil || remoteRows != 0 {
		t.Fatalf("remote database unexpectedly received outage write: rows=%d, error=%v", remoteRows, err)
	}
}

func TestRemoteWriteFailureSwitchesStoreToDegradedMirror(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "transition-remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("remote EnsureSchema(): %v", err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("remote EnsurePGPSchema(): %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	cache := openTestReadCache(t, filepath.Join(root, "transition-cache.db"))
	if err := cache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("initial SyncFrom(): %v", err)
	}
	remote.ConfigureReadCache(cache)
	if err := remote.Close(); err != nil {
		t.Fatalf("close remote database to simulate outage: %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-FAILOVER', 'Queued locally', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("remote outage write fallback: %v", err)
	}
	if mode, err := cache.Mode(ctx); err != nil || mode != "degraded" {
		t.Fatalf("mirror mode after remote failure = %q, %v; want degraded", mode, err)
	}
	if count, err := cache.JournalCount(ctx); err != nil || count != 1 {
		t.Fatalf("journal after remote failure = %d, %v; want one", count, err)
	}
	var credit string
	if err := remote.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-FAILOVER'`).Scan(&credit)
	}); err != nil || credit != "Queued locally" {
		t.Fatalf("remote Store.Read() after failover = %q, %v", credit, err)
	}
}
