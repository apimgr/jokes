package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestReadCacheSnapshotAndSecretExclusions(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-1', 'Researcher', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("insert remote cached row: %v", err)
	}
	readCache, err := OpenReadCache(filepath.Join(root, "cache.db"), time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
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
	var secretTables int
	if err := readCache.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('app_secrets', 'audit_log', 'rate_limits')`).Scan(&secretTables)
	}); err != nil {
		t.Fatalf("check excluded cache tables: %v", err)
	}
	if secretTables != 0 {
		t.Fatalf("excluded cache tables present = %d, want 0", secretTables)
	}
	var credit string
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id = ?`, "SEC-1").Scan(&credit)
	}); err != nil || credit != "Researcher" {
		t.Fatalf("cached security acknowledgment = %q, %v", credit, err)
	}
}

func TestStoreUsesPermittedCacheWhenRemoteStoreUnavailable(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-unavailable.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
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
	readCache, err := OpenReadCache(filepath.Join(root, "offline-cache.db"), time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatalf("SyncFrom() error = %v", err)
	}
	store := NewUnavailableStore()
	store.ConfigureReadCache(readCache, true)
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
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("EnsurePGPSchema() error = %v", err)
	}
	if err := remote.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports (tracking_id, id_window, severity, component, body_enc, body_alg, token_hash, updated_at) VALUES ('SEC-OLD', 1, 'low', 'web', X'01', 'AES-256-GCM', 'hash-old', '2026-01-01T00:00:00Z')`)
		return err
	}); err != nil {
		t.Fatalf("seed remote security report: %v", err)
	}
	readCache, err := OpenReadCache(filepath.Join(root, "watermark-cache.db"), time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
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

func TestReadCachePersistedDirtyStateSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	remote := openTestStore(t, filepath.Join(root, "remote-dirty.db"))
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	remote.mu.Lock()
	remote.remote = true
	remote.mu.Unlock()
	cachePath := filepath.Join(root, "dirty-cache.db")
	readCache, err := OpenReadCache(cachePath, time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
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
	reopened, err := OpenReadCache(cachePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen interrupted cache: %v", err)
	}
	if reopened.CanServe(time.Now().UTC()) {
		t.Fatal("reopened interrupted cache was reported usable")
	}
	if err := reopened.Invalidate(ctx); err != nil {
		t.Fatalf("Invalidate() error = %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close invalidated cache: %v", err)
	}
	reopened, err = OpenReadCache(cachePath, time.Hour)
	if err != nil {
		t.Fatalf("reopen invalidated cache: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.CanServe(time.Now().UTC()) {
		t.Fatal("reopened invalidated cache was reported usable")
	}
}
