package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/apimgr/jokes/src/scheduler"
)

// LoadScheduler returns the persisted state for every scheduled task.
func (s *Store) LoadScheduler(ctx context.Context) ([]scheduler.TaskState, error) {
	states := make([]scheduler.TaskState, 0)
	err := s.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `
			SELECT id, schedule, enabled, last_run, next_run, last_status,
			       last_error, run_count, fail_count, locked_by, locked_at
			FROM scheduler_tasks
			ORDER BY id`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var state scheduler.TaskState
			var enabled bool
			var lastRun, nextRun sql.NullInt64
			var status, lastError sql.NullString
			var lockedBy sql.NullString
			var lockedAt sql.NullInt64
			if err := rows.Scan(
				&state.Name,
				&state.Schedule,
				&enabled,
				&lastRun,
				&nextRun,
				&status,
				&lastError,
				&state.RunCount,
				&state.FailCount,
				&lockedBy,
				&lockedAt,
			); err != nil {
				return err
			}
			state.Enabled = enabled
			state.LastRun = fromUnixSeconds(lastRun)
			state.NextRun = fromUnixSeconds(nextRun)
			state.Status = status.String
			state.LastError = lastError.String
			state.LockedBy = lockedBy.String
			state.LockedAt = fromUnixSeconds(lockedAt)
			states = append(states, state)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return states, nil
}

// EnsureSchedulerTask creates the persistent row without replacing state owned by another node.
func (s *Store) EnsureSchedulerTask(ctx context.Context, state scheduler.TaskState) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO scheduler_tasks (id, name, enabled, schedule, last_status, last_error, run_count, fail_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING`, state.Name, state.Name, s.sqlBoolean(state.Enabled), state.Schedule,
			stringOrNil(state.Status), stringOrNil(state.LastError), state.RunCount, state.FailCount)
		return err
	})
}

// AcquireSchedulerLock atomically acquires a free or expired task lease.
func (s *Store) AcquireSchedulerLock(ctx context.Context, state scheduler.TaskState, holder string, now time.Time, lease time.Duration) (bool, error) {
	if holder == "" {
		return false, fmt.Errorf("scheduler lease holder is empty")
	}
	if lease < 10*time.Minute {
		lease = 10 * time.Minute
	}
	if err := s.EnsureSchedulerTask(ctx, state); err != nil {
		return false, err
	}
	acquired := false
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var previousHolder, previousStatus sql.NullString
		var previousLastRun sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT locked_by, last_status, last_run FROM scheduler_tasks WHERE id = ?`, state.Name).Scan(&previousHolder, &previousStatus, &previousLastRun); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE scheduler_tasks
			SET locked_by = ?, locked_at = ?, name = ?, enabled = ?, schedule = ?,
			    last_run = ?, next_run = ?,
			    last_status = 'running',
			    run_count = ?, fail_count = ?
			WHERE id = ? AND (locked_by IS NULL OR locked_at < ?)`,
			holder, now.UTC().Unix(), state.Name, s.sqlBoolean(state.Enabled), state.Schedule,
			unixSecondsOrNil(state.LastRun), unixSecondsOrNil(state.NextRun), state.RunCount, state.FailCount,
			state.Name, now.UTC().Add(-lease).Unix())
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		acquired = changed == 1
		if acquired && previousHolder.Valid && previousStatus.String == "running" {
			started := fromUnixSeconds(previousLastRun)
			if started.IsZero() {
				started = now.UTC()
			}
			if err := appendSchedulerRun(ctx, tx, scheduler.RunRecord{
				TaskName: state.Name, StartedAt: started, FinishedAt: now.UTC(),
				Status: "interrupted",
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return acquired, err
}

// CompleteSchedulerTask stores the outcome, history, and lease release atomically.
func (s *Store) CompleteSchedulerTask(ctx context.Context, state scheduler.TaskState, record scheduler.RunRecord, holder string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			UPDATE scheduler_tasks SET name = ?, enabled = ?, schedule = ?, last_run = ?, next_run = ?,
			    last_status = ?, last_error = ?, run_count = ?, fail_count = ?, locked_by = NULL, locked_at = NULL
			WHERE id = ? AND locked_by = ?`, state.Name, s.sqlBoolean(state.Enabled), state.Schedule,
			unixSecondsOrNil(state.LastRun), unixSecondsOrNil(state.NextRun), stringOrNil(state.Status),
			stringOrNil(state.LastError), state.RunCount, state.FailCount, state.Name, holder)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if changed != 1 {
			return fmt.Errorf("scheduler lease for %q is no longer owned by this runner", state.Name)
		}
		return appendSchedulerRun(ctx, tx, record)
	})
}

// InterruptSchedulerLocks releases leases held by a server during forced shutdown.
func (s *Store) InterruptSchedulerLocks(ctx context.Context, holder string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE scheduler_tasks SET last_status = 'interrupted', locked_by = NULL, locked_at = NULL WHERE locked_by = ?`, holder)
		return err
	})
}

// MarkSchedulerInterrupted marks an abandoned run without changing failure counters.
func (s *Store) MarkSchedulerInterrupted(ctx context.Context, taskID, holder string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		var result sql.Result
		var err error
		if holder == "" {
			result, err = tx.ExecContext(ctx, `UPDATE scheduler_tasks SET last_status = 'interrupted', locked_by = NULL, locked_at = NULL WHERE id = ? AND last_status = 'running' AND locked_by IS NULL`, taskID)
		} else {
			result, err = tx.ExecContext(ctx, `UPDATE scheduler_tasks SET last_status = 'interrupted', locked_by = NULL, locked_at = NULL WHERE id = ? AND last_status = 'running' AND locked_by = ?`, taskID, holder)
		}
		if err != nil {
			return err
		}
		_, err = result.RowsAffected()
		return err
	})
}

// SaveSchedulerTask inserts or updates the current persisted state for a task.
func (s *Store) SaveSchedulerTask(ctx context.Context, state scheduler.TaskState) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO scheduler_tasks
				(id, name, enabled, schedule, last_run, next_run, last_status,
				 last_error, run_count, fail_count)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				name = excluded.name,
				enabled = excluded.enabled,
				schedule = excluded.schedule,
				last_run = excluded.last_run,
				next_run = excluded.next_run,
				last_status = excluded.last_status,
				last_error = excluded.last_error,
				run_count = excluded.run_count,
				fail_count = excluded.fail_count`,
			state.Name,
			state.Name,
			s.sqlBoolean(state.Enabled),
			state.Schedule,
			unixSecondsOrNil(state.LastRun),
			unixSecondsOrNil(state.NextRun),
			stringOrNil(state.Status),
			stringOrNil(state.LastError),
			state.RunCount,
			state.FailCount,
		)
		return err
	})
}

// SaveSchedulerRun appends a completed invocation and retains at most 100
// history rows for that task.
func (s *Store) SaveSchedulerRun(ctx context.Context, record scheduler.RunRecord) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		return appendSchedulerRun(ctx, tx, record)
	})
}

func appendSchedulerRun(ctx context.Context, tx *sql.Tx, record scheduler.RunRecord) error {
	started := record.StartedAt.UTC()
	finished := record.FinishedAt.UTC()
	duration := finished.Sub(started).Milliseconds()
	if duration < 0 {
		duration = 0
	}
	if _, err := tx.ExecContext(ctx, `
			INSERT INTO scheduler_history
				(task_id, started_at, finished_at, status, error, duration_ms)
			VALUES (?, ?, ?, ?, ?, ?)`,
		record.TaskName,
		started.Unix(),
		unixSecondsOrNil(finished),
		record.Status,
		stringOrNil(record.Error),
		duration,
	); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
			DELETE FROM scheduler_history
			WHERE task_id = ?
			  AND id NOT IN (
				SELECT id FROM scheduler_history
				WHERE task_id = ?
				ORDER BY started_at DESC, id DESC
				LIMIT 100
			  )`, record.TaskName, record.TaskName)
	return err
}

func fromUnixSeconds(value sql.NullInt64) time.Time {
	if !value.Valid || value.Int64 <= 0 {
		return time.Time{}
	}
	return time.Unix(value.Int64, 0).UTC()
}

func unixSecondsOrNil(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value.UTC().Unix()
}

func stringOrNil(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
