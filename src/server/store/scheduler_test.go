package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/scheduler"
)

func TestUnixSecondsRoundTripAcrossYear2038(t *testing.T) {
	cases := []struct {
		seconds int64
		utc     string
	}{
		{seconds: 2147483647, utc: "2038-01-19T03:14:07Z"},
		{seconds: 2147483648, utc: "2038-01-19T03:14:08Z"},
		{seconds: 2208988800, utc: "2040-01-01T00:00:00Z"},
		{seconds: 253402207200, utc: "9999-12-30T22:00:00Z"},
	}
	for _, test := range cases {
		t.Run(test.utc, func(t *testing.T) {
			value := fromUnixSeconds(sql.NullInt64{Int64: test.seconds, Valid: true})
			if value.Format(time.RFC3339) != test.utc || value.Unix() != test.seconds {
				t.Fatalf("fromUnixSeconds() = %s (%d), want %s (%d)", value.Format(time.RFC3339), value.Unix(), test.utc, test.seconds)
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				t.Fatalf("marshal timestamp: %v", err)
			}
			var decoded time.Time
			if err := json.Unmarshal(encoded, &decoded); err != nil {
				t.Fatalf("unmarshal timestamp: %v", err)
			}
			stored, ok := unixSecondsOrNil(decoded).(int64)
			if !ok || stored != test.seconds {
				t.Fatalf("unixSecondsOrNil() = %v, want int64 %d", stored, test.seconds)
			}
		})
	}
}

func TestSchedulerPersistenceStoresTaskAndRunHistory(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "scheduler.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	lastRun := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	nextRun := lastRun.Add(time.Hour)
	state := scheduler.TaskState{
		Name: "healthcheck_self", Schedule: "@every 5m", Enabled: true,
		LastRun: lastRun, NextRun: nextRun, Status: "success", RunCount: 4, FailCount: 1,
	}
	if err := store.SaveSchedulerTask(context.Background(), state); err != nil {
		t.Fatalf("SaveSchedulerTask() error = %v", err)
	}
	states, err := store.LoadScheduler(context.Background())
	if err != nil {
		t.Fatalf("LoadScheduler() error = %v", err)
	}
	if len(states) != 1 || states[0].Name != state.Name || !states[0].Enabled || !states[0].LastRun.Equal(lastRun) || !states[0].NextRun.Equal(nextRun) || states[0].RunCount != 4 || states[0].FailCount != 1 {
		t.Fatalf("LoadScheduler() = %+v, want persisted task state", states)
	}
	record := scheduler.RunRecord{TaskName: state.Name, StartedAt: lastRun, FinishedAt: lastRun.Add(250 * time.Millisecond), Status: "success"}
	if err := store.SaveSchedulerRun(context.Background(), record); err != nil {
		t.Fatalf("SaveSchedulerRun() error = %v", err)
	}
	var rows, duration int
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT count(*), max(duration_ms) FROM scheduler_history WHERE task_id = ?`, state.Name).Scan(&rows, &duration); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("read scheduler history: %v", err)
	}
	if rows != 1 || duration != 250 {
		t.Fatalf("scheduler history rows/duration = %d/%d, want 1/250", rows, duration)
	}
}

func TestSchedulerLeaseAcquisitionAndCompletion(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "scheduler-lease.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	state := scheduler.TaskState{Name: "backup_daily", Schedule: "0 2 * * *", Enabled: true, Status: "pending"}
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	lease := 10 * time.Minute
	acquired, err := store.AcquireSchedulerLock(ctx, state, "node-a", now, lease)
	if err != nil || !acquired {
		t.Fatalf("first AcquireSchedulerLock() = %t, %v; want acquired", acquired, err)
	}
	acquired, err = store.AcquireSchedulerLock(ctx, state, "node-b", now.Add(time.Minute), lease)
	if err != nil || acquired {
		t.Fatalf("competing AcquireSchedulerLock() = %t, %v; want held", acquired, err)
	}
	states, err := store.LoadScheduler(ctx)
	if err != nil || len(states) != 1 || states[0].LockedBy != "node-a" || !states[0].LockedAt.Equal(now) {
		t.Fatalf("persisted lease = %+v, %v; want node-a at %s", states, err, now)
	}
	acquired, err = store.AcquireSchedulerLock(ctx, state, "node-b", now.Add(11*time.Minute), lease)
	if err != nil || !acquired {
		t.Fatalf("stale AcquireSchedulerLock() = %t, %v; want takeover", acquired, err)
	}
	states, err = store.LoadScheduler(ctx)
	if err != nil || len(states) != 1 || states[0].Status != "running" || states[0].LockedBy != "node-b" {
		t.Fatalf("taken-over state = %+v, %v; want running under node-b", states, err)
	}
	var interruptedRows int
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_history WHERE task_id = ? AND status = 'interrupted'`, state.Name).Scan(&interruptedRows)
	}); err != nil {
		t.Fatalf("read interrupted history: %v", err)
	}
	if interruptedRows != 1 {
		t.Fatalf("interrupted history rows = %d, want 1", interruptedRows)
	}
	state.Status = "success"
	state.LastRun = now.Add(12 * time.Minute)
	state.NextRun = now.Add(2 * time.Hour)
	state.RunCount = 1
	record := scheduler.RunRecord{TaskName: state.Name, StartedAt: now.Add(11 * time.Minute), FinishedAt: now.Add(12 * time.Minute), Status: "success"}
	if err := store.CompleteSchedulerTask(ctx, state, record, "node-b"); err != nil {
		t.Fatalf("CompleteSchedulerTask() error = %v", err)
	}
	states, err = store.LoadScheduler(ctx)
	if err != nil || len(states) != 1 || states[0].Status != "success" || states[0].LockedBy != "" || !states[0].LockedAt.IsZero() {
		t.Fatalf("completed state = %+v, %v; want success with cleared lease", states, err)
	}
	if err := store.CompleteSchedulerTask(ctx, state, record, "node-a"); err == nil {
		t.Fatal("CompleteSchedulerTask() accepted a runner that no longer owns the lease")
	}
}

func TestSchedulerInterruptedReleasePreservesFailureCounters(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "scheduler-interrupted.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	state := scheduler.TaskState{Name: "geoip_update", Schedule: "0 3 * * 0", Enabled: true, Status: "running", FailCount: 2, LastError: "previous failure"}
	acquired, err := store.AcquireSchedulerLock(ctx, state, "node-a", time.Now().UTC(), time.Hour)
	if err != nil || !acquired {
		t.Fatalf("AcquireSchedulerLock() = %t, %v", acquired, err)
	}
	if err := store.InterruptSchedulerLocks(ctx, "node-a"); err != nil {
		t.Fatalf("InterruptSchedulerLocks() error = %v", err)
	}
	states, err := store.LoadScheduler(ctx)
	if err != nil || len(states) != 1 || states[0].Status != "interrupted" || states[0].FailCount != 2 || states[0].LastError != "previous failure" || states[0].LockedBy != "" {
		t.Fatalf("interrupted state = %+v, %v; want unchanged failure state and released lock", states, err)
	}
}

func TestSchedulerManualRunUsesCLIPIDLease(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "scheduler-cli-lease.db"))
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	var runs int
	instance := scheduler.NewWithPersistence(store)
	instance.AddScheduledTask("manual_task", "@every 1h", true, func() error {
		runs++
		return nil
	})
	if err := instance.RunNow("manual_task"); err != nil {
		t.Fatalf("RunNow() error = %v", err)
	}
	if runs != 1 {
		t.Fatalf("task executions = %d, want 1", runs)
	}
	states, err := store.LoadScheduler(ctx)
	if err != nil || len(states) != 1 || states[0].Status != "success" || states[0].LockedBy != "" {
		t.Fatalf("manual scheduler state = %+v, %v; want success and released lease", states, err)
	}
	var history int
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count(*) FROM scheduler_history WHERE task_id = 'manual_task'`).Scan(&history)
	}); err != nil {
		t.Fatalf("read scheduler history: %v", err)
	}
	if history != 1 {
		t.Fatalf("history rows = %d, want 1", history)
	}
}
