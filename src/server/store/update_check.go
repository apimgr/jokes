package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UpdateCheckState is the last successful release-channel check.
type UpdateCheckState struct {
	Channel        string
	CurrentVersion string
	LatestVersion  string
	Available      bool
	CheckedAt      time.Time
}

// SaveUpdateCheckState replaces the singleton only after a successful check.
func (s *Store) SaveUpdateCheckState(ctx context.Context, state UpdateCheckState) error {
	state.Channel = strings.TrimSpace(state.Channel)
	state.CurrentVersion = strings.TrimSpace(state.CurrentVersion)
	state.LatestVersion = strings.TrimSpace(state.LatestVersion)
	if state.Channel == "" || state.CurrentVersion == "" || state.LatestVersion == "" || state.CheckedAt.IsZero() {
		return errors.New("update check state is incomplete")
	}
	if state.CheckedAt.Location() != time.UTC {
		state.CheckedAt = state.CheckedAt.UTC()
	}
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO update_check_state
			(id, channel, current_version, latest_version, available, checked_at)
			VALUES ('server', ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET channel=excluded.channel,
			current_version=excluded.current_version, latest_version=excluded.latest_version,
			available=excluded.available, checked_at=excluded.checked_at`,
			state.Channel, state.CurrentVersion, state.LatestVersion, boolToInt(state.Available), state.CheckedAt.Unix())
		if err != nil {
			return fmt.Errorf("save update check state: %w", err)
		}
		return nil
	})
}

// LoadUpdateCheckState returns the last successful check, or nil when absent.
func (s *Store) LoadUpdateCheckState(ctx context.Context) (*UpdateCheckState, error) {
	var state UpdateCheckState
	var available int
	var checkedAt int64
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT channel, current_version, latest_version, available, checked_at
			FROM update_check_state WHERE id='server'`).Scan(
			&state.Channel, &state.CurrentVersion, &state.LatestVersion, &available, &checkedAt)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load update check state: %w", err)
	}
	state.Available = available != 0
	state.CheckedAt = time.Unix(checkedAt, 0).UTC()
	return &state, nil
}
