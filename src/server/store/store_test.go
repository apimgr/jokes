package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSQLiteWALFailureLogsDatabasePath(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	path := filepath.Join(databaseTestDir(t), "server.db")
	err := sqliteWALModeError(path, "delete")
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete") {
		t.Fatalf("WAL mode error = %v, want path and received mode", err)
	}
	if !strings.Contains(output.String(), "ERROR") || !strings.Contains(output.String(), path) {
		t.Fatalf("WAL failure log = %q, want ERROR and database path", output.String())
	}
}

func databaseTestDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := OpenSQLite(path, PoolConfig{MaxOpen: 25, MaxIdle: 5})
	if err != nil {
		t.Fatalf("open SQLite store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestSnapshotSQLiteCapturesConsistentWriterState(t *testing.T) {
	directory := databaseTestDir(t)
	store := openTestStore(t, filepath.Join(directory, "live.db"))
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO owners (id, created_at, last_seen_at) VALUES (?, 1, 1)`, "snapshot-owner")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshotPath := filepath.Join(directory, "snapshot", "server.db")
	if err := store.SnapshotSQLite(context.Background(), snapshotPath); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(snapshotPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot file mode = %v, err=%v; want 0600", info, err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM owners WHERE id = ?`, "snapshot-owner")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := OpenSQLite(snapshotPath, PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snapshot.Close() })
	var count int
	if err := snapshot.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM owners WHERE id = ?`, "snapshot-owner").Scan(&count)
	}); err != nil {
		t.Fatalf("read consistent SQLite snapshot: %v", err)
	}
	if count != 1 {
		t.Fatalf("snapshot contains %d owner rows, want 1", count)
	}
	if err := store.SnapshotSQLite(context.Background(), snapshotPath); err == nil {
		t.Fatal("SnapshotSQLite replaced an existing destination")
	}
}

func TestEnsureSchemaIsIdempotentAndCreatesSecrets(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "db", "server.db"))
	for range 2 {
		if err := store.EnsureSchema(context.Background()); err != nil {
			t.Fatalf("EnsureSchema() error = %v", err)
		}
	}
	if err := store.VerifyIntegrity(context.Background()); err != nil {
		t.Fatalf("VerifyIntegrity() error = %v", err)
	}
	err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var secrets int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM app_secrets`).Scan(&secrets); err != nil {
			return err
		}
		if secrets != 3 {
			return fmt.Errorf("app_secrets contains %d generated secrets, want 3", secrets)
		}
		var tokenTable int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'api_tokens'`).Scan(&tokenTable); err != nil {
			return err
		}
		if tokenTable != 1 {
			return fmt.Errorf("api_tokens table count = %d, want 1", tokenTable)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read initialized schema: %v", err)
	}
}

func TestHealthRequestStatsPersistLifetimeAndRollingBuckets(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "health", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("initialize schema: %v", err)
	}
	buckets := []HealthRequestBucket{{Hour: 490000, Count: 12}, {Hour: 490001, Count: 3}}
	if err := store.SaveHealthRequestStats(context.Background(), 47, buckets); err != nil {
		t.Fatalf("save health request statistics: %v", err)
	}
	total, loaded, err := store.LoadHealthRequestStats(context.Background())
	if err != nil {
		t.Fatalf("load health request statistics: %v", err)
	}
	if total != 47 || len(loaded) != len(buckets) || loaded[0] != buckets[0] || loaded[1] != buckets[1] {
		t.Fatalf("loaded health request statistics = total %d, buckets %+v", total, loaded)
	}
	if err := store.SaveHealthRequestStats(context.Background(), 50, buckets[1:]); err != nil {
		t.Fatalf("replace health request statistics: %v", err)
	}
	total, loaded, err = store.LoadHealthRequestStats(context.Background())
	if err != nil || total != 50 || len(loaded) != 1 || loaded[0] != buckets[1] {
		t.Fatalf("replaced health request statistics = total %d, buckets %+v, err %v", total, loaded, err)
	}
}

func TestUnavailableStoreInstallsInitializedPoolsInPlace(t *testing.T) {
	target := NewUnavailableStore()
	t.Cleanup(func() { _ = target.Close() })
	if err := target.Read(context.Background(), func(context.Context, *sql.DB) error { return nil }); err == nil {
		t.Fatal("unavailable store accepted a read")
	}
	candidate := openTestStore(t, filepath.Join(databaseTestDir(t), "recovery", "server.db"))
	if err := candidate.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("initialize candidate schema: %v", err)
	}
	if err := target.Install(candidate); err != nil {
		t.Fatalf("install initialized pools: %v", err)
	}
	if err := target.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var tables int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='app_secrets'`).Scan(&tables); err != nil {
			return err
		}
		if tables != 1 {
			return fmt.Errorf("app_secrets table count = %d, want 1", tables)
		}
		return nil
	}); err != nil {
		t.Fatalf("read installed store: %v", err)
	}
	if err := candidate.Read(context.Background(), func(context.Context, *sql.DB) error { return nil }); err == nil {
		t.Fatal("candidate retained pools after ownership transfer")
	}
	if err := target.Uninstall(); err != nil {
		t.Fatalf("uninstall failed pools: %v", err)
	}
	if err := target.Read(context.Background(), func(context.Context, *sql.DB) error { return nil }); err == nil {
		t.Fatal("uninstalled store accepted a read")
	}
	reconnected := openTestStore(t, filepath.Join(databaseTestDir(t), "recovery-again", "server.db"))
	if err := reconnected.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("initialize reconnected candidate schema: %v", err)
	}
	if err := target.Install(reconnected); err != nil {
		t.Fatalf("install reconnected pools: %v", err)
	}
	if err := target.Read(context.Background(), func(context.Context, *sql.DB) error { return nil }); err != nil {
		t.Fatalf("read reconnected store: %v", err)
	}
}

func TestSecretReadsPersistentInstallationSecret(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "secret-db", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	first, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatalf("Secret() error = %v", err)
	}
	second, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatalf("second Secret() error = %v", err)
	}
	if first == "" || first != second {
		t.Fatalf("Secret() values = %q and %q, want the same non-empty value", first, second)
	}
}

func TestImportAndExportSecretsHonorsRemotePreservationRule(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "secrets-import", "server.db"))
	if imported, err := store.ImportSecrets(ctx, map[string]string{"installation_secret": "archived", "cookie_signing_key_previous": "fallback"}, true); err != nil || !imported {
		t.Fatalf("first ImportSecrets() = %t, %v; want imported", imported, err)
	}
	if imported, err := store.ImportSecrets(ctx, map[string]string{"installation_secret": "replacement"}, true); err != nil || imported {
		t.Fatalf("preserving ImportSecrets() = %t, %v; want unchanged", imported, err)
	}
	if imported, err := store.ImportSecrets(ctx, map[string]string{"installation_secret": "replacement"}, false); err != nil || !imported {
		t.Fatalf("replacing ImportSecrets() = %t, %v; want imported", imported, err)
	}
	secrets, err := store.ExportSecrets(ctx)
	if err != nil {
		t.Fatalf("ExportSecrets() error = %v", err)
	}
	if secrets["installation_secret"] != "replacement" {
		t.Fatalf("ExportSecrets() = %#v, want replacement installation secret", secrets)
	}
}

func TestAutomaticSecretRotationAndGraceRetirement(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "rotation-db", "server.db"))
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	initialCookie, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(100 * 24 * time.Hour)
	rotated, err := store.RotateManagedSecretIfDue(ctx, "cookie_signing_key", 90*24*time.Hour, 7*24*time.Hour, false, now)
	if err != nil || !rotated {
		t.Fatalf("cookie key rotation = %v, %v", rotated, err)
	}
	currentCookie, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil || currentCookie == initialCookie {
		t.Fatalf("cookie key after rotation = %q, %v", currentCookie, err)
	}
	previousCookie, exists, err := store.OptionalSecret(ctx, "cookie_signing_key_previous")
	if err != nil || !exists || previousCookie != initialCookie {
		t.Fatalf("previous cookie key = %q, %v, %v", previousCookie, exists, err)
	}
	if err := store.DeleteExpiredSecretFallbacks(ctx, now.Add(6*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := store.OptionalSecret(ctx, "cookie_signing_key_previous"); err != nil || !exists {
		t.Fatalf("cookie fallback retired before grace elapsed: %v, %v", exists, err)
	}
	if err := store.DeleteExpiredSecretFallbacks(ctx, now.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := store.OptionalSecret(ctx, "cookie_signing_key_previous"); err != nil || exists {
		t.Fatalf("cookie fallback remains after grace: %v, %v", exists, err)
	}
	rotated, err = store.RotateManagedSecretIfDue(ctx, "csrf_token_secret", 180*24*time.Hour, 0, true, now)
	if err != nil || !rotated {
		t.Fatalf("forced CSRF secret rotation = %v, %v", rotated, err)
	}
}

func TestManagedSecretRotationTreatsInvalidTimestampAsDue(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "invalid-rotation-db", "server.db"))
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE app_secrets SET updated_at='not-a-timestamp' WHERE name='cookie_signing_key'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rotated, invalidTimestamp, err := store.RotateManagedSecretIfDueWithStatus(ctx, "cookie_signing_key", 90*24*time.Hour, 7*24*time.Hour, false, time.Now().UTC())
	if err != nil || !rotated || invalidTimestamp != "not-a-timestamp" {
		t.Fatalf("rotation = %t, invalid timestamp = %q, err = %v; want rotation due", rotated, invalidTimestamp, err)
	}
}

func TestParseDatabaseTimestampAcceptsSupportedDriverValues(t *testing.T) {
	want := time.Date(2026, time.December, 24, 3, 20, 0, 0, time.UTC)
	for _, value := range []any{
		"2026-12-24T03:20:00Z",
		"2026-12-24T03:20:00.000000000Z",
		"2026-12-24 03:20:00",
		[]byte("2026-12-24 03:20:00.000000000"),
		want,
	} {
		got, ok := parseDatabaseTimestamp(value)
		if !ok || !got.Equal(want) {
			t.Errorf("parseDatabaseTimestamp(%#v) = %s, %t; want %s", value, got, ok, want)
		}
	}
	if got, ok := parseDatabaseTimestamp("invalid"); ok {
		t.Fatalf("parseDatabaseTimestamp returned %s, true for invalid input", got)
	}
}

func TestReadPoolRejectsWrites(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `INSERT INTO audit_log(category, action) VALUES('test', 'write')`)
		return err
	})
	if err == nil {
		t.Fatal("read-only database pool accepted a write")
	}
}

func TestAssignJokeIDsPersistsOpaqueUUIDs(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	first, err := store.AssignJokeIDs(context.Background(), []int{1, 2})
	if err != nil {
		t.Fatalf("AssignJokeIDs() error = %v", err)
	}
	second, err := store.AssignJokeIDs(context.Background(), []int{1, 2})
	if err != nil {
		t.Fatalf("second AssignJokeIDs() error = %v", err)
	}
	for _, sourceID := range []int{1, 2} {
		publicID := first[sourceID]
		if len(publicID) != 36 || publicID[14] != '4' || !strings.Contains("89ab", string(publicID[19])) {
			t.Errorf("public ID %q is not a UUIDv4", publicID)
		}
		if publicID != second[sourceID] {
			t.Errorf("public ID changed between assignments: %q and %q", publicID, second[sourceID])
		}
	}
	if first[1] == first[2] {
		t.Fatal("distinct source IDs received the same public identifier")
	}
}

func TestAssignJokeIDsHandlesFullCuratedDataset(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	sourceIDs := make([]int, 5160)
	for index := range sourceIDs {
		sourceIDs[index] = index + 1
	}
	assigned, err := store.AssignJokeIDs(context.Background(), sourceIDs)
	if err != nil {
		t.Fatalf("AssignJokeIDs() for full curated dataset: %v", err)
	}
	if len(assigned) != len(sourceIDs) {
		t.Fatalf("AssignJokeIDs() returned %d IDs, want %d", len(assigned), len(sourceIDs))
	}
}

func TestSQLiteConcurrentReadersAndWriters(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errorsFound := make(chan error, 40)
	var workers sync.WaitGroup
	for worker := 0; worker < 20; worker++ {
		workers.Add(2)
		go func(worker int) {
			defer workers.Done()
			for ctx.Err() == nil {
				err := store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO rate_limits(key, count) VALUES(?, 1) ON CONFLICT(key) DO UPDATE SET count = count + 1`, fmt.Sprintf("writer:%d", worker))
					return err
				})
				if err != nil && ctx.Err() == nil {
					errorsFound <- err
					return
				}
			}
		}(worker)
		go func() {
			defer workers.Done()
			for ctx.Err() == nil {
				err := store.Read(ctx, func(readCtx context.Context, db *sql.DB) error {
					var count int
					return db.QueryRowContext(readCtx, `SELECT count(*) FROM rate_limits`).Scan(&count)
				})
				if err != nil && ctx.Err() == nil {
					errorsFound <- err
					return
				}
			}
		}()
	}
	workers.Wait()
	close(errorsFound)
	for err := range errorsFound {
		t.Errorf("concurrent read/write returned an error: %v", err)
	}
}
