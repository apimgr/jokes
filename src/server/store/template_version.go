package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const templateVersionStateKey = "template_version"

// TemplateVersion reads the template version recorded by the current store.
func (s *Store) TemplateVersion(ctx context.Context) (string, bool, error) {
	if s == nil {
		return "", false, errors.New("database store is unavailable")
	}
	var value string
	found := false
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		tables, err := restoreTableNames(ctx, db, s.dialect)
		if err != nil {
			return err
		}
		for _, name := range tables {
			if strings.TrimPrefix(name, "srv_") == "server_state" {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		err = db.QueryRowContext(ctx, `SELECT value FROM server_state WHERE key = ?`, templateVersionStateKey).Scan(&value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return value, found && value != "", err
}

// EnsureTemplateVersion stores the current version without replacing an existing record.
func (s *Store) EnsureTemplateVersion(ctx context.Context, value string) error {
	if s == nil || strings.TrimSpace(value) == "" {
		return errors.New("template version is required")
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO server_state(key, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(key) DO NOTHING`, templateVersionStateKey, value, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}
