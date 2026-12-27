package store

import (
	"context"
	"os"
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
