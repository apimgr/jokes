package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestEnsurePGPSchemaMigratesLegacyMetadataTable(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "pgp-schema.db"))
	if err := store.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("initial EnsurePGPSchema() error = %v", err)
	}
	created := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE pgp_key_metadata (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			fingerprint TEXT NOT NULL,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			last_rotated_at TEXT,
			keyservers_published TEXT NOT NULL DEFAULT '[]',
			revoked INTEGER NOT NULL DEFAULT 0
		)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO pgp_key_metadata
			(id, fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked)
			VALUES (1, ?, ?, ?, NULL, '[]', 0)`,
			"0123456789ABCDEF0123456789ABCDEF01234567",
			created.Format(time.RFC3339Nano), created.AddDate(1, 0, 0).Format(time.RFC3339Nano))
		return err
	}); err != nil {
		t.Fatalf("seed legacy PGP metadata: %v", err)
	}
	if err := store.EnsurePGPSchema(ctx); err != nil {
		t.Fatalf("migrating EnsurePGPSchema() error = %v", err)
	}
	metadata, err := store.PGPMetadata(ctx)
	if err != nil {
		t.Fatalf("PGPMetadata() error = %v", err)
	}
	if metadata == nil || metadata.Fingerprint != "0123456789ABCDEF0123456789ABCDEF01234567" || !metadata.CreatedAt.Equal(created) {
		t.Fatalf("migrated PGP metadata = %#v", metadata)
	}
	var canonical, legacy int
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='security_pgp_key_metadata'`).Scan(&canonical); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='pgp_key_metadata'`).Scan(&legacy)
	}); err != nil {
		t.Fatalf("check PGP metadata tables: %v", err)
	}
	if canonical != 1 || legacy != 1 {
		t.Fatalf("PGP metadata tables: canonical=%d legacy=%d, want both retained", canonical, legacy)
	}
}
