package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

var createTables = []string{
	`CREATE TABLE IF NOT EXISTS app_secrets (
		name TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS server_state (
		key TEXT PRIMARY KEY,
		value TEXT NOT NULL,
		updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`,
	`CREATE TABLE IF NOT EXISTS update_check_state (
		id TEXT PRIMARY KEY,
		channel TEXT NOT NULL,
		current_version TEXT NOT NULL,
		latest_version TEXT NOT NULL,
		available INTEGER NOT NULL,
		checked_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS rate_limits (
		key TEXT PRIMARY KEY,
		count INTEGER NOT NULL DEFAULT 1,
		prev_count INTEGER NOT NULL DEFAULT 0,
		window_start INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now'))
	)`,
	`CREATE TABLE IF NOT EXISTS health_request_totals (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		request_count INTEGER NOT NULL DEFAULT 0 CHECK (request_count >= 0)
	)`,
	`CREATE TABLE IF NOT EXISTS health_request_buckets (
		bucket_hour INTEGER PRIMARY KEY,
		request_count INTEGER NOT NULL CHECK (request_count >= 0)
	)`,
	`CREATE TABLE IF NOT EXISTS ip_blocks (
		ip TEXT PRIMARY KEY,
		cidr TEXT,
		type TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '',
		blocked_at INTEGER NOT NULL,
		expires_at INTEGER,
		offense_count INTEGER NOT NULL DEFAULT 1,
		auto_blocked INTEGER NOT NULL DEFAULT 1
	)`,
	`CREATE TABLE IF NOT EXISTS audit_log (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		level TEXT NOT NULL DEFAULT 'info',
		category TEXT NOT NULL,
		action TEXT NOT NULL,
		actor_ip TEXT,
		target_type TEXT,
		target_id TEXT,
		details TEXT,
		success INTEGER NOT NULL DEFAULT 1
	)`,
	`CREATE TABLE IF NOT EXISTS scheduler_tasks (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 1,
		schedule TEXT NOT NULL,
		last_run INTEGER,
		next_run INTEGER,
		last_status TEXT,
		last_error TEXT,
		run_count INTEGER NOT NULL DEFAULT 0,
		fail_count INTEGER NOT NULL DEFAULT 0,
		locked_by TEXT,
		locked_at INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS scheduler_history (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		task_id TEXT NOT NULL,
		started_at INTEGER NOT NULL,
		finished_at INTEGER,
		status TEXT NOT NULL,
		error TEXT,
		duration_ms INTEGER
	)`,
	`CREATE TABLE IF NOT EXISTS backups (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		filename TEXT NOT NULL UNIQUE,
		filepath TEXT NOT NULL,
		size_bytes INTEGER NOT NULL,
		type TEXT NOT NULL DEFAULT 'auto',
		created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		checksum TEXT,
		notes TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS owners (
		id TEXT PRIMARY KEY,
		created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		last_seen_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now'))
	)`,
	`CREATE TABLE IF NOT EXISTS api_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		public_id TEXT NOT NULL UNIQUE,
		owner_id TEXT NOT NULL REFERENCES owners(id) ON DELETE CASCADE,
		kind TEXT NOT NULL CHECK (kind IN ('primary', 'linked')),
		name TEXT,
		scope TEXT NOT NULL DEFAULT 'read-write' CHECK (scope IN ('read', 'read-write', 'global')),
		token_hash TEXT NOT NULL UNIQUE,
		token_prefix TEXT NOT NULL,
		token_last4 TEXT NOT NULL,
		token_enc TEXT NOT NULL,
		created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
		rotated_at INTEGER,
		expires_at INTEGER,
		last_used_at INTEGER,
		revoked_at INTEGER,
		revoked_reason TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS joke_public_ids (
		source_id INTEGER PRIMARY KEY,
		public_id TEXT NOT NULL UNIQUE,
		created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now'))
	)`,
	`CREATE TABLE IF NOT EXISTS security_reports (
		tracking_id TEXT PRIMARY KEY,
		id_window INTEGER NOT NULL,
		severity TEXT NOT NULL,
		component TEXT NOT NULL,
		status TEXT NOT NULL DEFAULT 'received',
		body_enc BLOB NOT NULL,
		body_alg TEXT NOT NULL,
		contact_enc BLOB,
		credit_pref TEXT NOT NULL DEFAULT 'no',
		credit_name TEXT,
		researcher_comment TEXT NOT NULL DEFAULT '',
		disclosure_date TEXT,
		cve_requested INTEGER NOT NULL DEFAULT 0,
		token_hash TEXT NOT NULL,
		token_last_used TEXT,
		created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
		updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
		closed_at TEXT
	)`,
	`CREATE TABLE IF NOT EXISTS captcha_challenges (
		id TEXT PRIMARY KEY,
		answer_hash TEXT NOT NULL,
		expires_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS security_thanks (
		tracking_id TEXT PRIMARY KEY,
		credit TEXT NOT NULL,
		severity TEXT NOT NULL,
		disclosed_on TEXT NOT NULL
	)`,
}

// AssignJokeIDs returns stable UUIDv4 public identifiers for internal dataset IDs.
func (s *Store) AssignJokeIDs(ctx context.Context, sourceIDs []int) (map[int]string, error) {
	assigned := make(map[int]string, len(sourceIDs))
	err := s.WriteAtomic(ctx, func(tx *sql.Tx) error {
		for _, sourceID := range sourceIDs {
			if sourceID < 1 {
				return fmt.Errorf("invalid internal joke ID")
			}
			var publicID string
			err := tx.QueryRowContext(ctx, `SELECT public_id FROM joke_public_ids WHERE source_id=?`, sourceID).Scan(&publicID)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == sql.ErrNoRows {
				for attempt := 0; attempt < 5; attempt++ {
					publicID, err = newUUIDv4()
					if err != nil {
						return err
					}
					_, err = tx.ExecContext(ctx, `INSERT INTO joke_public_ids(source_id, public_id) VALUES(?, ?) ON CONFLICT(source_id) DO NOTHING`, sourceID, publicID)
					if err == nil {
						err = tx.QueryRowContext(ctx, `SELECT public_id FROM joke_public_ids WHERE source_id=?`, sourceID).Scan(&publicID)
						if err == nil {
							break
						}
					}
				}
				if err != nil {
					return fmt.Errorf("assign public joke ID: %w", err)
				}
			}
			assigned[sourceID] = publicID
		}
		return nil
	})
	return assigned, err
}

func newUUIDv4() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate public UUID")
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

var createIndexes = []string{
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_primary ON api_tokens(owner_id) WHERE kind = 'primary' AND revoked_at IS NULL`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_public_id ON api_tokens(public_id)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(token_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_prefix ON api_tokens(token_prefix)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_owner ON api_tokens(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_active ON api_tokens(revoked_at) WHERE revoked_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_rate_limits_window ON rate_limits(window_start)`,
	`CREATE INDEX IF NOT EXISTS idx_ip_blocks_expires ON ip_blocks(expires_at)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON audit_log(timestamp)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_category ON audit_log(category)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_actor_ip ON audit_log(actor_ip)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_target ON audit_log(target_type, target_id)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_task ON scheduler_history(task_id)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_started ON scheduler_history(started_at)`,
	`CREATE INDEX IF NOT EXISTS idx_backups_created ON backups(created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_security_reports_status ON security_reports(status, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_captcha_challenges_expires ON captcha_challenges(expires_at)`,
}

// EnsureSchema creates every server-state table and index idempotently, then
// inserts generated project secrets only when their rows are missing.
func (s *Store) EnsureSchema(ctx context.Context) error {
	return s.EnsureSchemaWithLegacySecrets(ctx, nil)
}

// EnsureSchemaWithLegacySecrets installs database-owned secrets from legacy
// configuration before generating any missing application secrets.
func (s *Store) EnsureSchemaWithLegacySecrets(ctx context.Context, legacy map[string]string) error {
	return s.writeWithTimeout(ctx, schemaWriteTimeout, func(tx *sql.Tx) error {
		for _, statement := range createTables {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create database schema: %w", err)
			}
		}
		if s.dialect == dialectMySQL {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE api_tokens ADD COLUMN primary_owner_id VARCHAR(255) GENERATED ALWAYS AS (CASE WHEN kind = 'primary' AND revoked_at IS NULL THEN owner_id ELSE NULL END) STORED`); err != nil && !isColumnExistsError(err) {
				return fmt.Errorf("add MySQL active-token key: %w", err)
			}
		}
		if err := migrateCanonicalColumns(ctx, tx); err != nil {
			return fmt.Errorf("upgrade canonical database columns: %w", err)
		}
		for _, statement := range createIndexes {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create database index: %w", err)
			}
		}
		for name, value := range legacy {
			if !legacyDatabaseSecretName(name) || value == "" {
				return fmt.Errorf("invalid legacy database secret %q", name)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
				ON CONFLICT(name) DO NOTHING`, name, value, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("import legacy database secret: %w", err)
			}
		}
		for _, name := range []string{"installation_secret", "cookie_signing_key", "csrf_token_secret"} {
			if err := ensureSecret(ctx, tx, name); err != nil {
				return fmt.Errorf("initialize database secret: %w", err)
			}
		}
		return nil
	})
}

func legacyDatabaseSecretName(name string) bool {
	switch name {
	case "installation_secret", "installation_secret_previous", "installation_secret_previous_until", "encryption_key_previous", "encryption_key_previous_until":
		return true
	default:
		return false
	}
}

// VerifyIntegrity checks the database's structural integrity after schema setup.
func (s *Store) VerifyIntegrity(ctx context.Context) error {
	if s == nil {
		return fmt.Errorf("database reader is unavailable")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.readDB == nil {
		return fmt.Errorf("database reader is closed")
	}
	dialect := s.dialect
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if dialect == dialectPostgres {
		return nil
	}
	if dialect == dialectMSSQL {
		if _, err := s.readDB.ExecContext(ctx, `DBCC CHECKDB WITH NO_INFOMSGS`); err != nil {
			return fmt.Errorf("check MSSQL database integrity: %w", err)
		}
		return nil
	}
	if dialect == dialectMySQL {
		for table := range applicationTables {
			var exists int
			if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`, "srv_"+table).Scan(&exists); err != nil {
				return fmt.Errorf("find MySQL table %s for integrity check: %w", table, err)
			}
			if exists == 0 {
				continue
			}
			rows, err := s.readDB.QueryContext(ctx, `CHECK TABLE `+quoteIdentifier("srv_"+table))
			if err != nil {
				return fmt.Errorf("check MySQL table %s: %w", table, err)
			}
			for rows.Next() {
				var name, operation, status, message string
				if err := rows.Scan(&name, &operation, &status, &message); err != nil {
					_ = rows.Close()
					return fmt.Errorf("read MySQL integrity result for %s: %w", table, err)
				}
				if !strings.EqualFold(status, "status") || !strings.EqualFold(message, "OK") {
					_ = rows.Close()
					return fmt.Errorf("MySQL table %s integrity check failed", table)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate MySQL integrity result for %s: %w", table, err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("close MySQL integrity result for %s: %w", table, err)
			}
		}
		var foreignKeyViolations int64
		if err := s.readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM api_tokens c LEFT JOIN owners p ON c.owner_id = p.id WHERE c.owner_id IS NOT NULL AND p.id IS NULL`).Scan(&foreignKeyViolations); err != nil {
			return fmt.Errorf("check MySQL owner-token foreign key: %w", err)
		}
		if foreignKeyViolations != 0 {
			return fmt.Errorf("MySQL owner-token foreign key has %d orphan rows", foreignKeyViolations)
		}
		return nil
	}
	rows, err := s.readDB.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("check database integrity: %w", err)
	}
	checked := false
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return errors.Join(fmt.Errorf("read database integrity result: %w", err), rows.Close())
		}
		checked = true
		if result != "ok" {
			return errors.Join(fmt.Errorf("database integrity check failed: %s", result), rows.Close())
		}
	}
	if err := rows.Err(); err != nil {
		return errors.Join(fmt.Errorf("database integrity check failed: %w", err), rows.Close())
	}
	if !checked {
		return errors.Join(fmt.Errorf("database integrity check returned no result"), rows.Close())
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close database integrity results: %w", err)
	}
	return nil
}

// Secret returns one persistent generated secret from the application database.
func (s *Store) Secret(ctx context.Context, name string) (string, error) {
	if cache := s.degradedReadCache(); cache != nil {
		return cache.Secret(ctx, name)
	}
	var value string
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name = ?`, name).Scan(&value)
	})
	if err != nil {
		return "", fmt.Errorf("read application secret: %w", err)
	}
	return value, nil
}

// ExportSecrets returns every application secret and rotation row for backup.
func (s *Store) ExportSecrets(ctx context.Context) (map[string]string, error) {
	if cache := s.degradedReadCache(); cache != nil {
		return cache.ExportSecrets(ctx)
	}
	secrets := make(map[string]string)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT name, value FROM app_secrets ORDER BY name`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name, value string
			if err := rows.Scan(&name, &value); err != nil {
				return err
			}
			secrets[name] = value
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("export application secrets: %w", err)
	}
	return secrets, nil
}

// ImportSecrets restores secret rows. When onlyIfAbsent is true, existing rows
// remain authoritative and the input is applied only to an empty secret table.
func (s *Store) ImportSecrets(ctx context.Context, secrets map[string]string, onlyIfAbsent bool) (bool, error) {
	if len(secrets) == 0 {
		return false, fmt.Errorf("application secrets are empty")
	}
	for name, value := range secrets {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(value) == "" {
			return false, fmt.Errorf("application secrets contain an empty name or value")
		}
	}
	imported := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS app_secrets (
			name TEXT PRIMARY KEY,
			value TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`); err != nil {
			return err
		}
		if onlyIfAbsent {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM app_secrets`).Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				return nil
			}
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for name, value := range secrets {
			if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
				ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, name, value, now); err != nil {
				return err
			}
		}
		imported = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("import application secrets: %w", err)
	}
	return imported, nil
}

// SetSecret updates one application secret in a transaction.
func (s *Store) SetSecret(ctx context.Context, name, value string) error {
	if strings.TrimSpace(name) == "" || value == "" {
		return fmt.Errorf("invalid application secret")
	}
	if cache := s.degradedReadCache(); cache != nil {
		return cache.SetSecret(ctx, name, value)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			name, value, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

// OptionalSecret returns a secret and whether its row exists.
func (s *Store) OptionalSecret(ctx context.Context, name string) (string, bool, error) {
	if cache := s.degradedReadCache(); cache != nil {
		return cache.OptionalSecret(ctx, name)
	}
	var value string
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name = ?`, name).Scan(&value)
	})
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	return value, err == nil, err
}

// RotateInstallationSecret atomically preserves the old value and installs its replacement.
func (s *Store) RotateInstallationSecret(ctx context.Context, previous, replacement, previousUntil string) error {
	if previous == "" || replacement == "" || previousUntil == "" {
		return fmt.Errorf("invalid installation secret rotation")
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for name, value := range map[string]string{
			"installation_secret_previous":       previous,
			"installation_secret_previous_until": previousUntil,
			"installation_secret":                replacement,
		} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
				ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, name, value, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// CompleteSecretRotation removes the pending recovery marker after re-encryption finishes.
func (s *Store) CompleteSecretRotation(ctx context.Context, name string) error {
	if name != "installation_secret" && name != "encryption_key" {
		return fmt.Errorf("unsupported rotatable secret")
	}
	return s.DeleteSecret(ctx, name+"_rotation_pending")
}

// SetSecretRotationState durably records fallback and recovery material before a new key is used.
func (s *Store) SetSecretRotationState(ctx context.Context, name, previous, previousUntil, pending string) error {
	if name != "installation_secret" && name != "encryption_key" {
		return fmt.Errorf("unsupported rotatable secret")
	}
	if previous == "" || previousUntil == "" {
		return fmt.Errorf("rotation fallback is incomplete")
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for key, value := range map[string]string{name + "_previous": previous, name + "_previous_until": previousUntil} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
				ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, now); err != nil {
				return err
			}
		}
		pendingKey := name + "_rotation_pending"
		if pending == "" {
			_, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE name = ?`, pendingKey)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, pendingKey, pending, now)
		return err
	})
}

// DeleteSecret removes one application secret row.
func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	if cache := s.degradedReadCache(); cache != nil {
		return cache.DeleteSecret(ctx, name)
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE name = ?`, name)
		return err
	})
}

// DeleteExpiredSecretFallbacks removes expired previous-key material and its timestamp.
func (s *Store) DeleteExpiredSecretFallbacks(ctx context.Context, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		for _, name := range []string{"installation_secret", "encryption_key", "cookie_signing_key", "csrf_token_secret"} {
			var until string
			if err := tx.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name=?`, name+"_previous_until").Scan(&until); err != nil && err != sql.ErrNoRows {
				return err
			}
			if until != "" {
				deadline, err := time.Parse(time.RFC3339Nano, until)
				if err != nil {
					return fmt.Errorf("invalid previous secret expiry")
				}
				if !now.Before(deadline) {
					if _, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE name IN (?, ?)`, name+"_previous", name+"_previous_until"); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// RotateManagedSecretIfDue rotates one generated database key when its age or force flag requires it.
func (s *Store) RotateManagedSecretIfDue(ctx context.Context, name string, period, grace time.Duration, force bool, now time.Time) (bool, error) {
	if name != "cookie_signing_key" && name != "csrf_token_secret" {
		return false, fmt.Errorf("unsupported automatic secret")
	}
	if period <= 0 || grace < 0 {
		return false, fmt.Errorf("invalid automatic secret rotation interval")
	}
	rotated := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var current, updated string
		if err := tx.QueryRowContext(ctx, `SELECT value, updated_at FROM app_secrets WHERE name=?`, name).Scan(&current, &updated); err != nil {
			return err
		}
		updatedAt, err := time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return fmt.Errorf("invalid %s update time", name)
		}
		if !force && now.Sub(updatedAt) < period {
			return nil
		}
		if name == "cookie_signing_key" {
			var until string
			if err := tx.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name=?`, name+"_previous_until").Scan(&until); err == nil {
				deadline, parseErr := time.Parse(time.RFC3339Nano, until)
				if parseErr != nil {
					return fmt.Errorf("invalid previous cookie signing key expiry")
				}
				if now.Before(deadline) {
					return fmt.Errorf("previous cookie signing key is still in its grace period")
				}
			} else if err != sql.ErrNoRows {
				return err
			}
		}
		value := make([]byte, 32)
		if _, err := rand.Read(value); err != nil {
			return fmt.Errorf("generate %s", name)
		}
		defer func() {
			for index := range value {
				value[index] = 0
			}
		}()
		encoded := base64.StdEncoding.EncodeToString(value)
		stamp := now.UTC().Format(time.RFC3339Nano)
		if name == "cookie_signing_key" {
			previousUntil := now.Add(grace).UTC().Format(time.RFC3339Nano)
			for key, next := range map[string]string{name + "_previous": current, name + "_previous_until": previousUntil} {
				if _, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name,value,updated_at) VALUES(?,?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, next, stamp); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE app_secrets SET value=?, updated_at=? WHERE name=?`, encoded, stamp, name); err != nil {
			return err
		}
		rotated = true
		return nil
	})
	return rotated, err
}

func migrateCanonicalColumns(ctx context.Context, tx *sql.Tx) error {
	for _, rename := range []struct {
		table string
		old   string
		new   string
	}{
		{table: "scheduler_tasks", old: "task_id", new: "id"},
		{table: "scheduler_tasks", old: "task_name", new: "name"},
		{table: "scheduler_history", old: "ran_at", new: "started_at"},
	} {
		columns, err := tableColumns(ctx, tx, rename.table)
		if err != nil {
			return err
		}
		if columns[rename.old] && !columns[rename.new] {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+rename.table+` RENAME COLUMN `+rename.old+` TO `+rename.new); err != nil {
				return err
			}
		}
	}
	for _, column := range []struct {
		table   string
		name    string
		typeSQL string
	}{
		{table: "scheduler_tasks", name: "enabled", typeSQL: "INTEGER NOT NULL DEFAULT 1"},
		{table: "scheduler_tasks", name: "schedule", typeSQL: "TEXT NOT NULL DEFAULT ''"},
		{table: "scheduler_tasks", name: "last_run", typeSQL: "INTEGER"},
		{table: "scheduler_tasks", name: "next_run", typeSQL: "INTEGER"},
		{table: "scheduler_tasks", name: "last_status", typeSQL: "TEXT"},
		{table: "scheduler_tasks", name: "last_error", typeSQL: "TEXT"},
		{table: "scheduler_tasks", name: "run_count", typeSQL: "INTEGER NOT NULL DEFAULT 0"},
		{table: "scheduler_tasks", name: "fail_count", typeSQL: "INTEGER NOT NULL DEFAULT 0"},
		{table: "scheduler_tasks", name: "locked_by", typeSQL: "TEXT"},
		{table: "scheduler_tasks", name: "locked_at", typeSQL: "INTEGER"},
		{table: "scheduler_history", name: "finished_at", typeSQL: "INTEGER"},
		{table: "scheduler_history", name: "status", typeSQL: "TEXT NOT NULL DEFAULT 'running'"},
		{table: "scheduler_history", name: "error", typeSQL: "TEXT"},
		{table: "scheduler_history", name: "duration_ms", typeSQL: "INTEGER"},
		{table: "rate_limits", name: "prev_count", typeSQL: "INTEGER NOT NULL DEFAULT 0"},
		{table: "api_tokens", name: "public_id", typeSQL: "TEXT"},
		{table: "api_tokens", name: "scope", typeSQL: "TEXT NOT NULL DEFAULT 'read-write' CHECK (scope IN ('read', 'read-write', 'global'))"},
	} {
		columns, err := tableColumns(ctx, tx, column.table)
		if err != nil {
			return err
		}
		if !columns[column.name] {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE `+column.table+` ADD COLUMN `+column.name+` `+column.typeSQL); err != nil {
				if !isColumnExistsError(err) {
					return err
				}
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET scope='global' WHERE kind='primary'`); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM api_tokens WHERE public_id IS NULL OR public_id = ''`)
	if err != nil {
		return err
	}
	var missingIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		missingIDs = append(missingIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range missingIDs {
		publicID, err := newUUIDv4()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET public_id=? WHERE id=?`, publicID, id); err != nil {
			return err
		}
	}
	return nil
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			return nil, err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return columns, nil
}

func isColumnExistsError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "duplicate column")
}

func ensureSecret(ctx context.Context, tx *sql.Tx, name string) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM app_secrets WHERE name = ?`, name).Scan(&exists); err == nil {
		return nil
	} else if err != sql.ErrNoRows {
		return err
	}
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return fmt.Errorf("generate %s: %w", name, err)
	}
	encoded := base64.StdEncoding.EncodeToString(value)
	_, err := tx.ExecContext(ctx,
		`INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?) ON CONFLICT(name) DO NOTHING`,
		name, encoded, time.Now().UTC().Format(time.RFC3339Nano),
	)
	for i := range value {
		value[i] = 0
	}
	return err
}
