package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
)

func TestTemplateVersionIsRecordedOnlyOnce(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.TemplateVersion(context.Background()); err != nil || found {
		t.Fatalf("initial TemplateVersion() = found %t, err %v", found, err)
	}
	if err := store.EnsureTemplateVersion(context.Background(), "202612311654"); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureTemplateVersion(context.Background(), "202612310900"); err != nil {
		t.Fatal(err)
	}
	if got, found, err := store.TemplateVersion(context.Background()); err != nil || !found || got != "202612311654" {
		t.Fatalf("TemplateVersion() = %q, %t, %v", got, found, err)
	}
}

func TestDropApplicationTablesWorksForSQLiteAndKeepsUserTables(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `CREATE TABLE usr_external(id INTEGER PRIMARY KEY)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.DropApplicationTables(context.Background()); err != nil {
		t.Fatalf("drop SQLite application tables: %v", err)
	}
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var applicationTables, userTables int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'owners'`).Scan(&applicationTables); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'usr_external'`).Scan(&userTables); err != nil {
			return err
		}
		if applicationTables != 0 || userTables != 1 {
			return fmt.Errorf("application tables=%d user tables=%d after reset", applicationTables, userTables)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
