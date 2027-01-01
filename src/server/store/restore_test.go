package store

import (
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestRemoteRestoreRefreshesAttachedReadCache(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	sourcePath := filepath.Join(root, "restore-source.db")
	source, err := OpenSQLite(sourcePath, PoolConfig{})
	if err != nil {
		t.Fatalf("OpenSQLite(source) error = %v", err)
	}
	if err := source.EnsureSchema(ctx); err != nil {
		t.Fatalf("source EnsureSchema() error = %v", err)
	}
	if err := source.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("source EnsurePGPSchema() error = %v", err)
	}
	if err := source.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-RESTORE', 'Restore Researcher', 'low', '2026-01-01')`)
		return err
	}); err != nil {
		t.Fatalf("seed source acknowledgment: %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatalf("close source store: %v", err)
	}
	target, err := OpenSQLite(filepath.Join(root, "restore-target.db"), PoolConfig{})
	if err != nil {
		t.Fatalf("OpenSQLite(target) error = %v", err)
	}
	t.Cleanup(func() { _ = target.Close() })
	target.mu.Lock()
	target.remote = true
	target.mu.Unlock()
	readCache, err := OpenReadCache(filepath.Join(root, "restore-cache.db"), time.Hour)
	if err != nil {
		t.Fatalf("OpenReadCache() error = %v", err)
	}
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SetSecretEncryptionKey(bytes.Repeat([]byte{0x42}, 32)); err != nil {
		t.Fatalf("SetSecretEncryptionKey() error = %v", err)
	}
	target.ConfigureReadCache(readCache)
	if err := target.SeedFromSQLite(ctx, sourcePath); err != nil {
		t.Fatalf("SeedFromSQLite() error = %v", err)
	}
	var credit string
	if err := readCache.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-RESTORE'`).Scan(&credit)
	}); err != nil {
		t.Fatalf("read restored cache row: %v", err)
	}
	if credit != "Restore Researcher" {
		t.Fatalf("restored cache credit = %q, want %q", credit, "Restore Researcher")
	}
}

func TestSeedFromSQLiteReusesEmptySchemaAndPreservesLiveSecrets(t *testing.T) {
	ctx := context.Background()
	root := databaseTestDir(t)
	sourcePath := filepath.Join(root, "restore-initialized-source.db")
	source, err := OpenSQLite(sourcePath, PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := source.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := source.EnsurePGPSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := source.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-RESTORE-INIT', 'Archive Researcher', 'low', '2026-01-01')`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES('installation_secret', 'archive-secret', '2026-01-01T00:00:00Z') ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}

	target, err := OpenSQLite(filepath.Join(root, "restore-initialized-target.db"), PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = target.Close() })
	if err := target.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.EnsurePGPSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := target.writeDB.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES('installation_secret', 'live-secret', '2026-01-02T00:00:00Z') ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`); err != nil {
		t.Fatal(err)
	}
	target.mu.Lock()
	target.remote = true
	target.mu.Unlock()
	if empty, err := target.Empty(ctx); err != nil || !empty {
		t.Fatalf("initialized remote with live secret empty = %t, err %v", empty, err)
	}
	if err := target.SeedFromSQLite(ctx, sourcePath); err != nil {
		t.Fatalf("SeedFromSQLite() error = %v", err)
	}
	var credit, secret string
	if err := target.readDB.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id='SEC-RESTORE-INIT'`).Scan(&credit); err != nil {
		t.Fatal(err)
	}
	if err := target.readDB.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name='installation_secret'`).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if credit != "Archive Researcher" || secret != "live-secret" {
		t.Fatalf("restored credit/secret = %q/%q, want %q/%q", credit, secret, "Archive Researcher", "live-secret")
	}
}

func TestRemoteEmptyIgnoresSystemRowsAndChecksResources(t *testing.T) {
	ctx := context.Background()
	store, err := OpenSQLite(filepath.Join(databaseTestDir(t), "restore-empty.db"), PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.remote = true
	store.mu.Unlock()
	if _, err := store.writeDB.ExecContext(ctx, `CREATE TABLE srv_rate_limits (key TEXT PRIMARY KEY, count INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `CREATE TABLE srv_audit_log (id INTEGER PRIMARY KEY, category TEXT NOT NULL, action TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `INSERT INTO srv_rate_limits(key, count) VALUES('restore-test', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `INSERT INTO srv_audit_log(category, action) VALUES('test', 'restore-empty-check')`); err != nil {
		t.Fatal(err)
	}
	empty, err := store.Empty(ctx)
	if err != nil || !empty {
		t.Fatalf("remote database with system rows empty = %t, err %v", empty, err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `CREATE TABLE srv_owners (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writeDB.ExecContext(ctx, `INSERT INTO srv_owners(id) VALUES('restore-owner')`); err != nil {
		t.Fatal(err)
	}
	empty, err = store.Empty(ctx)
	if err != nil || empty {
		t.Fatalf("remote database with resource row empty = %t, err %v", empty, err)
	}
}

func TestQuoteIdentifierEscapesQuotes(t *testing.T) {
	if got, want := quoteIdentifier(`odd"name`), `"odd""name"`; got != want {
		t.Fatalf("quoteIdentifier() = %q, want %q", got, want)
	}
}

func TestMySQLRestoreCreatesFinalTokenTableInOneStatement(t *testing.T) {
	statement, err := mysqlRestoreTokenTableSQL("CREATE TABLE api_tokens (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL)")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(statement, "owner_id TEXT NOT NULL, primary_owner_id VARCHAR(255) GENERATED ALWAYS AS") || strings.Contains(strings.ToUpper(statement), "ALTER TABLE") {
		t.Fatalf("MySQL restore table statement = %q", statement)
	}
}

func TestTableCopyOrderHonorsForeignKeys(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "restore-order.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TABLE owners (id TEXT PRIMARY KEY); CREATE TABLE api_tokens (id INTEGER PRIMARY KEY, owner_id TEXT REFERENCES owners(id))`); err != nil {
		t.Fatal(err)
	}
	objects, err := readSQLiteObjects(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	tables, _, _ := splitSQLiteObjects(objects)
	ordered, err := tableCopyOrder(context.Background(), db, tables)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{ordered[0].name, ordered[1].name}
	if want := []string{"owners", "api_tokens"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("copy order = %v, want %v", got, want)
	}
}

func TestCopySQLiteTablePreservesValues(t *testing.T) {
	source, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "restore-source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	destination, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "restore-destination.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = destination.Close() }()
	if _, err := source.Exec(`CREATE TABLE sample (id INTEGER PRIMARY KEY, value BLOB); INSERT INTO sample VALUES (1, x'010203')`); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.Exec(`CREATE TABLE sample (id INTEGER PRIMARY KEY, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	if err := copySQLiteTable(context.Background(), source, destination, "sample"); err != nil {
		t.Fatal(err)
	}
	var gotID int
	var gotValue []byte
	if err := destination.QueryRow(`SELECT id, value FROM sample`).Scan(&gotID, &gotValue); err != nil {
		t.Fatal(err)
	}
	if gotID != 1 || !reflect.DeepEqual(gotValue, []byte{1, 2, 3}) {
		t.Fatalf("copied row = (%d, %v)", gotID, gotValue)
	}
}

func TestVerifySQLiteForeignKeysRejectsOrphans(t *testing.T) {
	source, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "foreign-source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = source.Close() }()
	destination, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "foreign-destination.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = destination.Close() }()
	ddl := `CREATE TABLE owners (id TEXT PRIMARY KEY); CREATE TABLE children (owner_id TEXT REFERENCES owners(id)); INSERT INTO children(owner_id) VALUES ('missing')`
	if _, err := source.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	if _, err := destination.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	if err := verifySQLiteForeignKeys(context.Background(), source, destination, []sqliteObject{{name: "children"}}); err == nil {
		t.Fatal("verifySQLiteForeignKeys() accepted an orphan row")
	}
}
