package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var ErrPGPExportRateLimited = errors.New("private-key export is limited to one per hour per operator")

const (
	pgpMetadataTable       = "security_pgp_key_metadata"
	legacyPGPMetadataTable = "pgp_key_metadata"
)

// PGPKeyserverPublication records a successful publication for one key fingerprint.
type PGPKeyserverPublication struct {
	Host      string    `json:"host"`
	Published time.Time `json:"published_at"`
}

// PGPKeyMetadata contains public key lifecycle metadata. Key material stays on disk.
type PGPKeyMetadata struct {
	Fingerprint   string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	LastRotatedAt *time.Time
	Published     []PGPKeyserverPublication
	Revoked       bool
}

// EnsurePGPSchema applies the additive PGP metadata migration.
func (s *Store) EnsurePGPSchema(ctx context.Context) error {
	if s.IsRemoteFallback() {
		return nil
	}
	return s.writeWithTimeout(ctx, schemaWriteTimeout, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS security_pgp_key_metadata (
			id INTEGER PRIMARY KEY CHECK (id = 1),
			fingerprint TEXT NOT NULL,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			last_rotated_at TEXT,
			keyservers_published TEXT NOT NULL DEFAULT '[]',
			revoked INTEGER NOT NULL DEFAULT 0 CHECK (revoked IN (0, 1))
		)`)
		if err != nil {
			return err
		}
		if err := migrateLegacyPGPMetadata(ctx, tx, s.dialect, s.remote); err != nil {
			return fmt.Errorf("migrate legacy PGP metadata: %w", err)
		}
		_, err = tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS pgp_private_exports (
			operator_id TEXT PRIMARY KEY,
			exported_at TEXT NOT NULL
		)`)
		return err
	})
}

func migrateLegacyPGPMetadata(ctx context.Context, tx *sql.Tx, dialect sqlDialect, remote bool) error {
	physicalName := databaseObjectName(remote, legacyPGPMetadataTable)
	var exists int
	var query string
	switch dialect {
	case dialectPostgres:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema() AND table_name=?`
	case dialectMySQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name=?`
	case dialectMSSQL:
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='dbo' AND table_name=?`
	default:
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`
	}
	if err := tx.QueryRowContext(ctx, query, physicalName).Scan(&exists); err != nil {
		return err
	}
	if exists == 0 {
		return nil
	}
	var fingerprint, created, expires, published string
	var rotated sql.NullString
	var revoked int
	legacyQuery := `SELECT fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked FROM ` + legacyPGPMetadataTable + ` WHERE id=1`
	if err := tx.QueryRowContext(ctx, legacyQuery).Scan(&fingerprint, &created, &expires, &rotated, &published, &revoked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	insertQuery := `INSERT INTO ` + pgpMetadataTable + `
		(id, fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked)
		VALUES (1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING`
	_, err := tx.ExecContext(ctx, insertQuery, fingerprint, created, expires, rotated, published, revoked)
	return err
}

// PGPMetadata returns the current key metadata, or nil if no key has been recorded.
func (s *Store) PGPMetadata(ctx context.Context) (*PGPKeyMetadata, error) {
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return nil, err
	}
	var metadata PGPKeyMetadata
	var created, expires string
	var rotated sql.NullString
	var published string
	var revoked int
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked
			FROM security_pgp_key_metadata WHERE id = 1`).Scan(&metadata.Fingerprint, &created, &expires, &rotated, &published, &revoked)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	metadata.CreatedAt, err = time.Parse(time.RFC3339Nano, created)
	if err != nil {
		return nil, fmt.Errorf("parse PGP creation time: %w", err)
	}
	metadata.ExpiresAt, err = time.Parse(time.RFC3339Nano, expires)
	if err != nil {
		return nil, fmt.Errorf("parse PGP expiration time: %w", err)
	}
	if rotated.Valid {
		value, parseErr := time.Parse(time.RFC3339Nano, rotated.String)
		if parseErr != nil {
			return nil, fmt.Errorf("parse PGP rotation time: %w", parseErr)
		}
		metadata.LastRotatedAt = &value
	}
	if err := json.Unmarshal([]byte(published), &metadata.Published); err != nil {
		return nil, fmt.Errorf("decode PGP keyserver publications: %w", err)
	}
	metadata.Revoked = revoked != 0
	return &metadata, nil
}

// SetPGPMetadata records a newly generated or imported keypair in one transaction.
func (s *Store) SetPGPMetadata(ctx context.Context, metadata PGPKeyMetadata) error {
	if err := validatePGPMetadata(metadata); err != nil {
		return err
	}
	if metadata.Published == nil {
		metadata.Published = []PGPKeyserverPublication{}
	}
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return err
	}
	publications, err := json.Marshal(metadata.Published)
	if err != nil {
		return err
	}
	var rotated any
	if metadata.LastRotatedAt != nil {
		rotated = metadata.LastRotatedAt.UTC().Format(time.RFC3339Nano)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_pgp_key_metadata (id, fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked)
			VALUES (1, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET fingerprint=excluded.fingerprint, created_at=excluded.created_at,
			expires_at=excluded.expires_at, last_rotated_at=excluded.last_rotated_at,
			keyservers_published=excluded.keyservers_published, revoked=excluded.revoked`,
			metadata.Fingerprint, metadata.CreatedAt.UTC().Format(time.RFC3339Nano), metadata.ExpiresAt.UTC().Format(time.RFC3339Nano), rotated, string(publications), metadata.Revoked)
		return err
	})
}

// RotatePGPReports atomically re-encrypts every PGP body and updates the key commit marker.
// transform is called only for PGP-encrypted bodies and must perform no file or network I/O.
func (s *Store) RotatePGPReports(ctx context.Context, metadata PGPKeyMetadata, transform func([]byte) ([]byte, error)) error {
	if err := validatePGPMetadata(metadata); err != nil {
		return err
	}
	if transform == nil {
		return errors.New("PGP report transform is required")
	}
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return err
	}
	metadata.LastRotatedAt = timePointer(metadata.CreatedAt)
	if metadata.Published == nil {
		metadata.Published = []PGPKeyserverPublication{}
	}
	publications, err := json.Marshal(metadata.Published)
	if err != nil {
		return err
	}
	return s.WriteAtomic(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT tracking_id, body_enc FROM security_reports WHERE body_alg = 'pgp' ORDER BY tracking_id`)
		if err != nil {
			return err
		}
		type reportBody struct {
			trackingID string
			body       []byte
		}
		bodies := make([]reportBody, 0)
		for rows.Next() {
			var item reportBody
			if err := rows.Scan(&item.trackingID, &item.body); err != nil {
				_ = rows.Close()
				return err
			}
			bodies = append(bodies, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, item := range bodies {
			reencrypted, err := transform(item.body)
			if err != nil {
				return fmt.Errorf("reencrypt PGP report %s: %w", item.trackingID, err)
			}
			if len(reencrypted) == 0 {
				return fmt.Errorf("reencrypt PGP report %s: empty ciphertext", item.trackingID)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET body_enc = ? WHERE tracking_id = ? AND body_alg = 'pgp'`, reencrypted, item.trackingID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO security_pgp_key_metadata (id, fingerprint, created_at, expires_at, last_rotated_at, keyservers_published, revoked)
			VALUES (1, ?, ?, ?, ?, ?, 0)
			ON CONFLICT(id) DO UPDATE SET fingerprint=excluded.fingerprint, created_at=excluded.created_at,
			expires_at=excluded.expires_at, last_rotated_at=excluded.last_rotated_at,
			keyservers_published=excluded.keyservers_published, revoked=0`,
			metadata.Fingerprint, metadata.CreatedAt.UTC().Format(time.RFC3339Nano), metadata.ExpiresAt.UTC().Format(time.RFC3339Nano),
			metadata.LastRotatedAt.UTC().Format(time.RFC3339Nano), string(publications))
		return err
	})
}

// RecordPGPKeyserverPublication records a successful server submission idempotently.
func (s *Store) RecordPGPKeyserverPublication(ctx context.Context, fingerprint, host string, published time.Time) error {
	if _, err := hex.DecodeString(fingerprint); len(fingerprint) != 40 || err != nil || fingerprint != strings.ToUpper(fingerprint) || host == "" || published.IsZero() {
		return errors.New("invalid PGP keyserver publication")
	}
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var current string
		if err := tx.QueryRowContext(ctx, `SELECT keyservers_published FROM security_pgp_key_metadata WHERE id = 1 AND fingerprint = ?`, fingerprint).Scan(&current); err != nil {
			return err
		}
		var items []PGPKeyserverPublication
		if err := json.Unmarshal([]byte(current), &items); err != nil {
			return err
		}
		for index := range items {
			if items[index].Host == host {
				items[index].Published = published.UTC()
				encoded, err := json.Marshal(items)
				if err != nil {
					return err
				}
				_, err = tx.ExecContext(ctx, `UPDATE security_pgp_key_metadata SET keyservers_published = ? WHERE id = 1 AND fingerprint = ?`, string(encoded), fingerprint)
				return err
			}
		}
		items = append(items, PGPKeyserverPublication{Host: host, Published: published.UTC()})
		encoded, err := json.Marshal(items)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE security_pgp_key_metadata SET keyservers_published = ? WHERE id = 1 AND fingerprint = ?`, string(encoded), fingerprint)
		return err
	})
}

// RevokePGPKey retains the last public metadata as an audit marker after deleting key files.
func (s *Store) RevokePGPKey(ctx context.Context) error {
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE security_pgp_key_metadata SET revoked = 1 WHERE id = 1`)
		return err
	})
}

// RecordPGPPrivateExport persists the one-per-hour export limit for an operator.
func (s *Store) RecordPGPPrivateExport(ctx context.Context, operator string, now time.Time) error {
	operator = strings.TrimSpace(operator)
	if operator == "" {
		return errors.New("operator identity is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if err := s.EnsurePGPSchema(ctx); err != nil {
		return err
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		var previous string
		err := tx.QueryRowContext(ctx, `SELECT exported_at FROM pgp_private_exports WHERE operator_id = ?`, operator).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			last, parseErr := time.Parse(time.RFC3339Nano, previous)
			if parseErr != nil {
				return errors.New("stored PGP export limit timestamp is invalid")
			}
			if now.UTC().Before(last.Add(time.Hour)) {
				return ErrPGPExportRateLimited
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO pgp_private_exports (operator_id, exported_at) VALUES (?, ?)
			ON CONFLICT(operator_id) DO UPDATE SET exported_at = excluded.exported_at`, operator, now.UTC().Format(time.RFC3339Nano))
		return err
	})
}

func validatePGPMetadata(metadata PGPKeyMetadata) error {
	if _, err := hex.DecodeString(metadata.Fingerprint); len(metadata.Fingerprint) != 40 || err != nil || metadata.Fingerprint != strings.ToUpper(metadata.Fingerprint) || metadata.CreatedAt.IsZero() || !metadata.ExpiresAt.IsZero() && !metadata.ExpiresAt.After(metadata.CreatedAt) {
		return errors.New("invalid PGP key metadata")
	}
	return nil
}

func timePointer(value time.Time) *time.Time {
	value = value.UTC()
	return &value
}
