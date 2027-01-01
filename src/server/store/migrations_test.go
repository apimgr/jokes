package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

func TestEmptyMigrationRegistryDoesNotRecordVersion(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := store.RunMigrations(context.Background()); err != nil {
		t.Fatal(err)
	}
	if version, found, err := store.SpecVersion(context.Background()); err != nil || found {
		t.Fatalf("empty migration registry recorded version %q, found %t, err %v", version, found, err)
	}
}

func TestMigrationRunnerRunsNewerFixtureStepOnce(t *testing.T) {
	ctx := context.Background()
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	runs := 0
	steps := []migrationStep{{
		SpecVersion: "202612311500",
		Apply: func(ctx context.Context, store *Store) error {
			runs++
			return store.Write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `CREATE TABLE migration_fixture (id INTEGER PRIMARY KEY)`); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO migration_fixture(id) VALUES(1)`)
				return err
			})
		},
	}}
	if err := runMigrationSteps(ctx, store, "202612311400", steps); err != nil {
		t.Fatal(err)
	}
	if err := runMigrationSteps(ctx, store, "202612311500", steps); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Fatalf("fixture migration ran %d times, want 1", runs)
	}
	if version, found, err := store.SpecVersion(ctx); err != nil || !found || version != "202612311500" {
		t.Fatalf("migration version = %q, found %t, err %v", version, found, err)
	}
}
