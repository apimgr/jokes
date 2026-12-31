package scheduler

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memoryPersistence struct {
	mu     sync.Mutex
	states []TaskState
	runs   []RunRecord
}

type permanentTaskError struct{}

func (permanentTaskError) Error() string      { return "permanent source failure" }
func (permanentTaskError) NonRetryable() bool { return true }

func (p *memoryPersistence) LoadScheduler(context.Context) ([]TaskState, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]TaskState(nil), p.states...), nil
}

func (p *memoryPersistence) SaveSchedulerTask(_ context.Context, state TaskState) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.states = append(p.states, state)
	return nil
}

func (p *memoryPersistence) SaveSchedulerRun(_ context.Context, record RunRecord) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runs = append(p.runs, record)
	return nil
}

func TestAddRemoveTask(t *testing.T) {
	s := New()
	s.AddTask("task1", time.Hour, func() error { return nil })

	tasks := s.GetTasks()
	if len(tasks) != 1 {
		t.Fatalf("GetTasks() len = %d, want 1", len(tasks))
	}
	if tasks[0].Name != "task1" {
		t.Errorf("task name = %q, want task1", tasks[0].Name)
	}
	if !tasks[0].Enabled {
		t.Error("newly added task should be enabled")
	}

	s.RemoveTask("task1")
	if got := len(s.GetTasks()); got != 0 {
		t.Fatalf("GetTasks() len after remove = %d, want 0", got)
	}
}

func TestScheduledTaskDefaultTimeoutUsesHalfIntervalAndOneHourCap(t *testing.T) {
	scheduler := New()
	scheduler.AddScheduledTask("frequent", "@every 2m", true, func() error { return nil })
	scheduler.AddScheduledTask("daily", "0 3 * * *", true, func() error { return nil })
	scheduler.AddScheduledTask("minimum", "@every 5s", true, func() error { return nil })
	tasks := make(map[string]time.Duration)
	for _, task := range scheduler.GetTasks() {
		tasks[task.Name] = task.Timeout
	}
	if tasks["frequent"] != time.Minute {
		t.Errorf("frequent task timeout = %s, want 1m", tasks["frequent"])
	}
	if tasks["daily"] != time.Hour {
		t.Errorf("daily task timeout = %s, want 1h cap", tasks["daily"])
	}
	if tasks["minimum"] != 10*time.Second {
		t.Errorf("minimum task timeout = %s, want 10s floor", tasks["minimum"])
	}
}

func TestEnableDisableTask(t *testing.T) {
	s := New()
	s.AddTask("task1", time.Hour, func() error { return nil })

	s.DisableTask("task1")
	tasks := s.GetTasks()
	if tasks[0].Enabled {
		t.Error("task should be disabled after DisableTask")
	}

	s.EnableTask("task1")
	tasks = s.GetTasks()
	if !tasks[0].Enabled {
		t.Error("task should be enabled after EnableTask")
	}
}

func TestEnableDisableTaskUnknownName(t *testing.T) {
	s := New()
	s.EnableTask("missing")
	s.DisableTask("missing")
	if got := len(s.GetTasks()); got != 0 {
		t.Fatalf("GetTasks() len = %d, want 0", got)
	}
}

func TestUpdateTaskAppliesAndPersistsConfiguration(t *testing.T) {
	persistence := &memoryPersistence{}
	s := NewWithPersistence(persistence)
	s.AddScheduledTask("configured", "@every 1h", false, func() error { return nil })
	delay := 2 * time.Minute
	if err := s.UpdateTask("configured", "@every 2h", true, true, delay); err != nil {
		t.Fatalf("UpdateTask() error = %v", err)
	}
	task := s.GetTasks()[0]
	if task.Schedule != "@every 2h" || !task.Enabled || !task.RetryOnFail || task.RetryDelay != delay || task.NextRun.IsZero() {
		t.Fatalf("updated task = %+v", task)
	}
	persistence.mu.Lock()
	defer persistence.mu.Unlock()
	if len(persistence.states) != 1 || persistence.states[0].Schedule != task.Schedule || !persistence.states[0].Enabled {
		t.Fatalf("persisted task states = %+v", persistence.states)
	}
}

func TestRunNow(t *testing.T) {
	s := New()
	var ran int32
	s.AddTask("task1", time.Hour, func() error {
		atomic.AddInt32(&ran, 1)
		return nil
	})

	if err := s.RunNow("task1"); err != nil {
		t.Fatalf("RunNow() error = %v", err)
	}
	if atomic.LoadInt32(&ran) != 1 {
		t.Errorf("task function ran %d times, want 1", ran)
	}

	tasks := s.GetTasks()
	if tasks[0].LastRun.IsZero() {
		t.Error("LastRun should be set after RunNow")
	}
	if !tasks[0].NextRun.After(tasks[0].LastRun) {
		t.Error("NextRun should be after LastRun")
	}
}

func TestRunNowPropagatesError(t *testing.T) {
	s := New()
	wantErr := errors.New("boom")
	s.AddTask("task1", time.Hour, func() error { return wantErr })

	if err := s.RunNow("task1"); !errors.Is(err, wantErr) {
		t.Errorf("RunNow() error = %v, want %v", err, wantErr)
	}
}

func TestRunNowContainsTaskPanic(t *testing.T) {
	s := New()
	s.AddTask("panic", time.Hour, func() error { panic("failure") })
	err := s.RunNow("panic")
	if err == nil || !strings.Contains(err.Error(), "task panic: failure") {
		t.Fatalf("RunNow() error = %v, want recovered panic", err)
	}
	task := s.GetTasks()[0]
	if task.Status != "failed" || task.LastError == "" || task.Running {
		t.Fatalf("task after panic = %+v, want failed and not running", task)
	}
	if !task.NextRun.After(time.Now()) {
		t.Fatalf("NextRun = %v, want future time", task.NextRun)
	}
}

func TestContextTaskReceivesDeadlineAndRecordsTimeout(t *testing.T) {
	s := New()
	s.AddScheduledTaskContext("deadline", "@every 1h", true, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	s.SetTaskTimeout("deadline", 10*time.Millisecond)

	err := s.RunNow("deadline")
	if err == nil || err.Error() != "task exceeded its 10ms deadline" {
		t.Fatalf("RunNow() error = %v, want configured deadline error", err)
	}
	task := s.GetTasks()[0]
	if task.Status != "failed" || task.LastError != "task exceeded its 10ms deadline" || task.Running {
		t.Fatalf("task after deadline = %+v, want a recorded failed run", task)
	}
}

func TestSchedulerFailureStateRedactsCredentials(t *testing.T) {
	s := New()
	s.AddTask("credential-error", time.Hour, func() error {
		return errors.New("Authorization: Bearer bearer-secret token=query-secret")
	})
	err := s.RunNow("credential-error")
	if err == nil {
		t.Fatal("RunNow() error = nil, want task failure")
	}
	if strings.Contains(err.Error(), "bearer-secret") || strings.Contains(err.Error(), "query-secret") {
		t.Fatalf("RunNow() exposed task credentials: %q", err)
	}
	lastError := s.GetTasks()[0].LastError
	if strings.Contains(lastError, "bearer-secret") || strings.Contains(lastError, "query-secret") {
		t.Fatalf("scheduler persisted credentials in LastError: %q", lastError)
	}
	if !strings.Contains(lastError, "[REDACTED]") {
		t.Fatalf("scheduler LastError = %q, want redaction marker", lastError)
	}
}

func TestRestoreMarksRunningTaskInterruptedAndQueuesIt(t *testing.T) {
	s := New()
	s.AddTask("interrupted", time.Hour, func() error { return nil })
	now := time.Now()
	s.restore([]TaskState{{Name: "interrupted", Schedule: "@every 1h", Enabled: true, Status: "running", LastRun: now.Add(-time.Minute), NextRun: now.Add(time.Hour)}}, now, time.Hour)

	task := s.GetTasks()[0]
	if task.Status != "interrupted" {
		t.Fatalf("task status = %q, want interrupted", task.Status)
	}
	if task.Running {
		t.Fatal("restored task should not remain marked running")
	}
	if !task.NextRun.Equal(now) {
		t.Fatalf("task next run = %v, want immediate retry at %v", task.NextRun, now)
	}
	if task.FailCount != 0 || task.LastError != "" {
		t.Fatalf("interrupted task failure state = count %d, error %q; want no failure", task.FailCount, task.LastError)
	}
}

func TestRunNowContainsObserverPanic(t *testing.T) {
	s := New()
	s.AddTask("observed", time.Hour, func() error { return nil })
	s.SetRunObserver(func(Task, RunRecord) { panic("observer failure") })

	if err := s.RunNow("observed"); err != nil {
		t.Fatalf("RunNow() error = %v, want task success", err)
	}
	if task := s.GetTasks()[0]; task.Status != "success" || task.Running {
		t.Fatalf("task after observer panic = %+v, want successful completion", task)
	}
}

func TestRunNowReportsTaskRunningTransitions(t *testing.T) {
	s := New()
	s.AddTask("observed", time.Hour, func() error { return nil })
	var transitions []bool
	s.SetTaskStateObserver(func(_ Task, running bool) {
		transitions = append(transitions, running)
	})
	if err := s.RunNow("observed"); err != nil {
		t.Fatalf("RunNow() error = %v", err)
	}
	if len(transitions) != 2 || !transitions[0] || transitions[1] {
		t.Fatalf("task state transitions = %v, want [true false]", transitions)
	}
}

func TestRunNowRejectsConcurrentRun(t *testing.T) {
	s := New()
	started := make(chan struct{})
	finish := make(chan struct{})
	s.AddTask("slow", time.Hour, func() error {
		close(started)
		<-finish
		return nil
	})
	done := make(chan error, 1)
	go func() { done <- s.RunNow("slow") }()
	<-started
	if err := s.RunNow("slow"); err == nil {
		t.Fatal("second RunNow() should reject an overlapping task")
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatalf("first RunNow() error = %v", err)
	}
}

func TestShutdownWaitsForManualTaskWhenLoopWasNotStarted(t *testing.T) {
	s := New()
	started := make(chan struct{})
	release := make(chan struct{})
	s.AddScheduledTask("manual", "@every 1h", true, func() error {
		close(started)
		<-release
		return nil
	})
	manualDone := make(chan error, 1)
	go func() { manualDone <- s.RunNow("manual") }()
	<-started
	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		shutdownDone <- s.Shutdown(ctx)
	}()
	select {
	case err := <-shutdownDone:
		t.Fatalf("Shutdown returned before the manual task finished: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-manualDone; err != nil {
		t.Fatalf("RunNow() error = %v", err)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}
}

func TestRunNowUnknownTask(t *testing.T) {
	s := New()
	if err := s.RunNow("missing"); err == nil {
		t.Error("RunNow() on unknown task should return an error")
	}
}

func TestRunNowSkipsDisabledTask(t *testing.T) {
	s := New()
	var ran atomic.Bool
	s.AddScheduledTask("disabled", "@every 1h", false, func() error {
		ran.Store(true)
		return nil
	})
	if err := s.RunNow("disabled"); err == nil {
		t.Fatal("RunNow() on a disabled task should fail")
	}
	if ran.Load() {
		t.Fatal("disabled task ran manually")
	}
}

func TestGetTasksEmpty(t *testing.T) {
	s := New()
	tasks := s.GetTasks()
	if tasks == nil {
		t.Error("GetTasks() should return non-nil empty slice")
	}
	if len(tasks) != 0 {
		t.Errorf("GetTasks() len = %d, want 0", len(tasks))
	}
}

func TestStartStop(t *testing.T) {
	s := New()
	ran := make(chan struct{}, 1)
	s.AddTask("task1", time.Second, func() error {
		select {
		case ran <- struct{}{}:
		default:
		}
		return nil
	})

	s.Start()
	defer s.Stop()

	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("task did not run within timeout")
	}

	s.Stop()

	select {
	case <-ran:
	default:
	}
	select {
	case <-ran:
		t.Error("task ran again after Stop")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestConfigureUsesEmbeddedTimezoneFallbackAndWarnsOnce(t *testing.T) {
	var output bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	s := New()
	s.Configure("Invalid/Unknown", time.Hour)
	if s.timezone != defaultTimezone || s.location.String() != defaultTimezone {
		t.Fatalf("timezone fallback = %q (%s), want %q", s.timezone, s.location, defaultTimezone)
	}
	if count := strings.Count(output.String(), "WARN invalid server.scheduler.timezone"); count != 1 {
		t.Fatalf("timezone warning count = %d, output %q", count, output.String())
	}
	if !strings.Contains(output.String(), defaultTimezone) {
		t.Fatalf("timezone warning does not name the fallback: %q", output.String())
	}
}

func TestTaskTimezoneRemainsUTCWhenSchedulerTimezoneChanges(t *testing.T) {
	s := New()
	s.Configure("America/New_York", time.Hour)
	s.AddScheduledTaskInTimezone("log_rotation", "0 0 * * *", true, "UTC", func() error { return nil })
	if err := s.UpdateTask("log_rotation", "0 1 * * *", true, false, 0); err != nil {
		t.Fatalf("UpdateTask() error = %v", err)
	}
	s.Configure("Asia/Tokyo", time.Hour)

	tasks := s.GetTasks()
	if len(tasks) != 1 {
		t.Fatalf("GetTasks() returned %d tasks, want 1", len(tasks))
	}
	next := tasks[0].NextRun
	if next.Location().String() != "UTC" || next.Hour() != 1 || next.Minute() != 0 {
		t.Fatalf("log_rotation next run = %s (%s), want 01:00 UTC", next.Format(time.RFC3339), next.Location())
	}
}

func TestCatchUpTasksRunSequentiallyInOriginalScheduleOrder(t *testing.T) {
	now := time.Now().In(time.FixedZone("scheduler-test", 0))
	store := &memoryPersistence{states: []TaskState{
		{Name: "later", Schedule: "@every 1h", Enabled: true, Status: "success", LastRun: now.Add(-time.Hour), NextRun: now.Add(-20 * time.Minute)},
		{Name: "earlier", Schedule: "@every 1h", Enabled: true, Status: "success", LastRun: now.Add(-time.Hour), NextRun: now.Add(-50 * time.Minute)},
	}}
	s := NewWithPersistence(store)
	s.Configure("UTC", time.Hour)
	order := make(chan string, 2)
	releaseFirst := make(chan struct{})
	s.AddScheduledTask("later", "@every 1h", true, func() error {
		order <- "later"
		return nil
	})
	s.AddScheduledTask("earlier", "@every 1h", true, func() error {
		order <- "earlier"
		<-releaseFirst
		return nil
	})
	s.Start()
	defer s.Stop()
	select {
	case name := <-order:
		if name != "earlier" {
			t.Fatalf("first catch-up task = %q, want earlier", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first catch-up task did not start")
	}
	select {
	case name := <-order:
		t.Fatalf("catch-up task %q started before the earlier task finished", name)
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseFirst)
	select {
	case name := <-order:
		if name != "later" {
			t.Fatalf("second catch-up task = %q, want later", name)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second catch-up task did not start")
	}
	deadline := time.Now().Add(time.Second)
	runCount := 0
	for time.Now().Before(deadline) {
		store.mu.Lock()
		runCount = len(store.runs)
		store.mu.Unlock()
		if runCount == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if runCount != 2 {
		t.Fatalf("persisted run records = %d, want 2", runCount)
	}
}

func TestRestoreSkipsMissedTaskOutsideCatchUpWindow(t *testing.T) {
	s := New()
	s.Configure("UTC", time.Hour)
	s.AddScheduledTask("stale", "@every 1h", true, func() error { return nil })
	now := time.Now().UTC()
	s.restore([]TaskState{{Name: "stale", Schedule: "@every 1h", Enabled: true, Status: "success", LastRun: now.Add(-5 * time.Hour), NextRun: now.Add(-4 * time.Hour)}}, now, time.Hour)
	task := s.GetTasks()[0]
	if !task.NextRun.After(now) {
		t.Fatalf("stale missed task next run = %v, want future run", task.NextRun)
	}
	if len(s.catchUpQueue) != 0 {
		t.Fatalf("stale catch-up queue = %v, want empty", s.catchUpQueue)
	}
}

func TestRestoreUsesConfiguredScheduleWhenPersistedScheduleChanged(t *testing.T) {
	s := New()
	s.Configure("UTC", time.Hour)
	s.AddScheduledTask("scheduled", "@every 2h", true, func() error { return nil })
	now := time.Now().UTC()
	s.restore([]TaskState{{Name: "scheduled", Schedule: "@every 1h", Enabled: true, Status: "success", LastRun: now.Add(-time.Minute), NextRun: now.Add(30 * time.Minute)}}, now, time.Hour)
	task := s.GetTasks()[0]
	want := now.Add(2 * time.Hour)
	if task.NextRun.Sub(want) > time.Second || want.Sub(task.NextRun) > time.Second {
		t.Fatalf("next run with changed configured schedule = %v, want %v", task.NextRun, want)
	}
	if len(s.catchUpQueue) != 0 {
		t.Fatalf("changed schedule catch-up queue = %v, want empty", s.catchUpQueue)
	}
}

func TestRetryPolicyStopsAfterThreeRetries(t *testing.T) {
	var output bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	s := New()
	var attempts atomic.Int32
	s.AddScheduledTask("retry", "@every 1h", true, func() error {
		attempts.Add(1)
		return errors.New("temporary failure")
	})
	s.SetRetry("retry", true, time.Minute)
	for range 4 {
		if err := s.RunNow("retry"); err == nil {
			t.Fatal("RunNow() unexpectedly succeeded")
		}
	}
	task := s.GetTasks()[0]
	if attempts.Load() != 4 || task.retries != 3 || task.FailCount != 4 || task.RunCount != 0 {
		t.Fatalf("retry state = attempts:%d retries:%d failed:%d succeeded:%d", attempts.Load(), task.retries, task.FailCount, task.RunCount)
	}
	if !strings.Contains(output.String(), "ERROR scheduler task=retry status=failed retries_exhausted=true") {
		t.Fatalf("retry exhaustion was not logged at ERROR: %q", output.String())
	}
}

func TestRetryPolicySkipsPermanentFailures(t *testing.T) {
	s := New()
	var attempts atomic.Int32
	s.AddScheduledTask("permanent", "@every 1h", true, func() error {
		attempts.Add(1)
		return permanentTaskError{}
	})
	s.SetRetry("permanent", true, time.Minute)
	if err := s.RunNow("permanent"); err == nil {
		t.Fatal("RunNow() unexpectedly succeeded")
	}
	task := s.GetTasks()[0]
	if attempts.Load() != 1 || task.retries != 0 {
		t.Fatalf("permanent failure retried: attempts=%d retries=%d", attempts.Load(), task.retries)
	}
}

func TestStartTwiceIsNoop(t *testing.T) {
	s := New()
	s.AddTask("task1", time.Hour, func() error { return nil })
	s.Start()
	s.Start()
	s.Stop()
}

func TestStopWithoutStartIsSafe(t *testing.T) {
	s := New()
	s.Stop()
	s.Stop()
}

func TestStopIsIdempotent(t *testing.T) {
	s := New()
	s.Start()
	s.Stop()
	s.Stop()
}

func TestParseInterval(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  time.Duration
	}{
		{"minutely", "minutely", time.Minute},
		{"hourly", "hourly", time.Hour},
		{"daily", "daily", 24 * time.Hour},
		{"weekly", "weekly", 7 * 24 * time.Hour},
		{"monthly", "monthly", 30 * 24 * time.Hour},
		{"duration string", "5m", 5 * time.Minute},
		{"duration hours", "2h", 2 * time.Hour},
		{"duration seconds", "30s", 30 * time.Second},
		{"compound duration falls back to daily", "1h30m", 24 * time.Hour},
		{"empty string falls back to daily", "", 24 * time.Hour},
		{"garbage falls back to daily", "not-a-duration", 24 * time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ParseInterval(tt.input); got != tt.want {
				t.Errorf("ParseInterval(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestNextOccurrenceAtUsesSchedulerScheduleRules(t *testing.T) {
	started := time.Date(2025, time.January, 2, 4, 0, 0, 0, time.UTC)
	got, err := NextOccurrenceAt("0 3 * * *", started, "UTC")
	if err != nil {
		t.Fatalf("NextOccurrenceAt() error = %v", err)
	}
	want := time.Date(2025, time.January, 3, 3, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("NextOccurrenceAt() = %s, want %s", got, want)
	}

	if _, err := NextOccurrenceAt("invalid", started, "UTC"); err == nil {
		t.Fatal("NextOccurrenceAt() accepted an invalid schedule")
	}
}

func TestSchedulerHeartbeatHealth(t *testing.T) {
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	newScheduler := func(last time.Time, running bool) *Scheduler {
		s := New()
		s.AddScheduledTask("short", "@every 30s", true, func() error { return nil })
		s.mu.Lock()
		s.running = running
		s.heartbeat.Store(last.UnixNano())
		s.mu.Unlock()
		return s
	}
	if newScheduler(now, false).HeartbeatHealthy(now) {
		t.Fatal("stopped scheduler reported healthy")
	}
	if !newScheduler(now.Add(-time.Minute), true).HeartbeatHealthy(now) {
		t.Fatal("fresh heartbeat reported unhealthy at the 2x interval boundary")
	}
	if newScheduler(now.Add(-time.Minute-time.Second), true).HeartbeatHealthy(now) {
		t.Fatal("stale heartbeat reported healthy")
	}
	if newScheduler(now.Add(time.Second), true).HeartbeatHealthy(now) {
		t.Fatal("future heartbeat reported healthy")
	}

	disabledShort := New()
	disabledShort.AddScheduledTask("disabled", "@every 1s", false, func() error { return nil })
	disabledShort.AddScheduledTask("active", "@every 30s", true, func() error { return nil })
	disabledShort.mu.Lock()
	disabledShort.running = true
	disabledShort.heartbeat.Store(now.Add(-time.Minute).UnixNano())
	disabledShort.mu.Unlock()
	if !disabledShort.HeartbeatHealthy(now) {
		t.Fatal("disabled task interval incorrectly made a fresh scheduler unhealthy")
	}
	activeIntervals := New()
	activeIntervals.AddScheduledTask("short", "@every 15s", true, func() error { return nil })
	activeIntervals.AddScheduledTask("long", "@every 1m", true, func() error { return nil })
	activeIntervals.mu.Lock()
	activeIntervals.running = true
	activeIntervals.heartbeat.Store(now.Add(-31 * time.Second).UnixNano())
	activeIntervals.mu.Unlock()
	if activeIntervals.HeartbeatHealthy(now) {
		t.Fatal("heartbeat older than twice the shortest enabled interval reported healthy")
	}

	cronScheduler := New()
	cronScheduler.AddScheduledTask("cron", "*/5 * * * *", true, func() error { return nil })
	cronScheduler.mu.Lock()
	cronScheduler.running = true
	cronScheduler.heartbeat.Store(now.Add(-10 * time.Minute).UnixNano())
	cronScheduler.mu.Unlock()
	if !cronScheduler.HeartbeatHealthy(now) {
		t.Fatal("cron task interval boundary reported unhealthy")
	}
	cronScheduler.heartbeat.Store(now.Add(-10*time.Minute - time.Second).UnixNano())
	if cronScheduler.HeartbeatHealthy(now) {
		t.Fatal("stale cron task heartbeat reported healthy")
	}

	idleScheduler := New()
	idleScheduler.AddScheduledTask("disabled", "@every 1s", false, func() error { return nil })
	idleScheduler.mu.Lock()
	idleScheduler.running = true
	idleScheduler.heartbeat.Store(now.Add(-time.Minute).UnixNano())
	idleScheduler.mu.Unlock()
	if !idleScheduler.HeartbeatHealthy(now) {
		t.Fatal("running scheduler with all tasks disabled reported unhealthy")
	}
}

func TestSchedulerStartPublishesRunnerHeartbeatBeforeReturning(t *testing.T) {
	s := New()
	s.AddScheduledTask("idle", "@every 1h", true, func() error { return nil })
	s.Start()
	t.Cleanup(s.Stop)
	if !s.HeartbeatHealthy(time.Now().UTC()) {
		t.Fatal("Start returned before publishing a healthy runner heartbeat")
	}
}
