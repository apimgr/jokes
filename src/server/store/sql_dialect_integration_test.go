package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoteSQLDriverIntegrationSmoke(t *testing.T) {
	cases := []struct {
		name string
		env  string
		open func(string, PoolConfig) (*Store, error)
	}{
		{name: "postgres", env: "JOKES_TEST_POSTGRES_DSN", open: OpenPostgres},
		{name: "mysql", env: "JOKES_TEST_MYSQL_DSN", open: OpenMySQL},
		{name: "mssql", env: "JOKES_TEST_MSSQL_DSN", open: OpenMSSQL},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			dsn := os.Getenv(test.env)
			if dsn == "" {
				t.Skip("set " + test.env + " to run this remote-driver integration smoke test")
			}
			store, err := test.open(dsn, PoolConfig{MaxOpen: 2, MaxIdle: 1})
			if err != nil {
				t.Fatalf("open remote database: %v", err)
			}
			defer func() { _ = store.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var value int
			if err := store.readDB.QueryRowContext(ctx, `SELECT ?`, 42).Scan(&value); err != nil {
				t.Fatalf("read parameterized value: %v", err)
			}
			if value != 42 {
				t.Fatalf("parameterized value = %d, want 42", value)
			}
			connection, err := store.writeDB.Conn(ctx)
			if err != nil {
				t.Fatalf("acquire temporary-table connection: %v", err)
			}
			defer func() { _ = connection.Close() }()
			table := "jokes_dialect_smoke"
			if test.name == "mssql" {
				table = "#jokes_dialect_smoke"
			}
			create := `CREATE TEMPORARY TABLE ` + table + ` (id INTEGER PRIMARY KEY, payload INTEGER NOT NULL)`
			if test.name == "mssql" {
				create = `CREATE TABLE ` + table + ` (id INTEGER PRIMARY KEY, payload INTEGER NOT NULL)`
			}
			if _, err := connection.ExecContext(ctx, create); err != nil {
				t.Fatalf("create connection-local table: %v", err)
			}
			upsert := `INSERT INTO ` + table + `(id, payload) VALUES(?, ?) ON CONFLICT(id) DO UPDATE SET payload = excluded.payload`
			for _, rowValue := range []int{1, 2} {
				if _, err := connection.ExecContext(ctx, upsert, 1, rowValue); err != nil {
					t.Fatalf("execute dialect upsert: %v", err)
				}
			}
			var stored int
			if err := connection.QueryRowContext(ctx, `SELECT payload FROM `+table+` WHERE id = ?`, 1).Scan(&stored); err != nil {
				t.Fatalf("read dialect upsert result: %v", err)
			}
			if stored != 2 {
				t.Fatalf("dialect upsert value = %d, want 2", stored)
			}
		})
	}
}

func TestRemoteRestoreSeedIntegration(t *testing.T) {
	cases := []struct {
		name string
		env  string
		open func(string, PoolConfig) (*Store, error)
	}{
		{name: "libsql", env: "JOKES_TEST_LIBSQL_URL", open: func(dsn string, pool PoolConfig) (*Store, error) { return OpenLibSQL(dsn, "test-token", pool) }},
		{name: "postgres", env: "JOKES_TEST_POSTGRES_DSN", open: OpenPostgres},
		{name: "mysql", env: "JOKES_TEST_MYSQL_DSN", open: OpenMySQL},
		{name: "mariadb", env: "JOKES_TEST_MARIADB_DSN", open: OpenMySQL},
		{name: "mssql", env: "JOKES_TEST_MSSQL_DSN", open: OpenMSSQL},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			dsn := os.Getenv(test.env)
			if dsn == "" {
				t.Skip("set " + test.env + " to run remote restore seed integration")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			target, err := test.open(dsn, PoolConfig{MaxOpen: 4, MaxIdle: 2})
			if err != nil {
				t.Fatalf("open remote database: %v", err)
			}
			defer func() { _ = target.Close() }()
			for _, statement := range []string{
				`CREATE TABLE IF NOT EXISTS app_secrets (name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
				`CREATE TABLE IF NOT EXISTS security_thanks (tracking_id TEXT PRIMARY KEY, credit TEXT NOT NULL, severity TEXT NOT NULL, disclosed_on TEXT NOT NULL)`,
			} {
				if _, err := target.writeDB.ExecContext(ctx, statement); err != nil {
					t.Fatalf("initialize empty remote schema: %v", err)
				}
			}
			if _, err := target.writeDB.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)`, "installation_secret", "live-remote-secret", "2026-01-02T00:00:00Z"); err != nil {
				t.Fatalf("seed live remote secret: %v", err)
			}
			var liveSecret string
			if err := target.readDB.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name = ?`, "installation_secret").Scan(&liveSecret); err != nil {
				t.Fatalf("read initialized remote secret: %v", err)
			}
			if empty, err := target.Empty(ctx); err != nil || !empty {
				tableCounts := make(map[string]int64)
				if names, namesErr := restoreTableNames(ctx, target.readDB, target.dialect); namesErr == nil {
					for _, name := range names {
						var count int64
						if countErr := target.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteRestoreIdentifier(name, target.dialect)).Scan(&count); countErr == nil {
							tableCounts[name] = count
						}
					}
				}
				t.Fatalf("initialized remote schema with system rows empty = %t, err %v, table counts %v", empty, err, tableCounts)
			}
			sourcePath := filepath.Join(databaseTestDir(t), "remote-seed-source.db")
			source, err := OpenSQLite(sourcePath, PoolConfig{})
			if err != nil {
				t.Fatalf("open SQLite restore source: %v", err)
			}
			for _, statement := range []string{
				`CREATE TABLE app_secrets (name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
				`CREATE TABLE security_thanks (tracking_id TEXT PRIMARY KEY, credit TEXT NOT NULL, severity TEXT NOT NULL, disclosed_on TEXT NOT NULL)`,
			} {
				if _, err := source.writeDB.ExecContext(ctx, statement); err != nil {
					_ = source.Close()
					t.Fatalf("initialize SQLite restore source: %v", err)
				}
			}
			if err := source.Write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES('installation_secret', 'archive-secret', '2026-01-01T00:00:00Z')`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO security_thanks(tracking_id, credit, severity, disclosed_on) VALUES('SEC-REMOTE-SEED', 'Remote Seed Researcher', 'low', '2026-01-01')`)
				return err
			}); err != nil {
				_ = source.Close()
				t.Fatalf("populate SQLite restore source: %v", err)
			}
			if err := source.Close(); err != nil {
				t.Fatalf("close SQLite restore source: %v", err)
			}
			if err := target.SeedFromSQLite(ctx, sourcePath); err != nil {
				t.Fatalf("seed initialized empty remote schema: %v", err)
			}
			var credit, preservedSecret string
			if err := target.readDB.QueryRowContext(ctx, `SELECT credit FROM security_thanks WHERE tracking_id = ?`, "SEC-REMOTE-SEED").Scan(&credit); err != nil {
				t.Fatalf("read seeded remote row: %v", err)
			}
			if err := target.readDB.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name = ?`, "installation_secret").Scan(&preservedSecret); err != nil {
				t.Fatalf("read preserved remote secret: %v", err)
			}
			if credit != "Remote Seed Researcher" || preservedSecret != liveSecret {
				t.Fatalf("seed result credit/secret = %q/%q, want %q/%q", credit, preservedSecret, "Remote Seed Researcher", liveSecret)
			}
		})
	}
}
