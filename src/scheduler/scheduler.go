package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	_ "time/tzdata"

	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/metrics"
)

const defaultTimezone = "America/New_York"

// Task is a registered scheduler task and its current persistent state.
type Task struct {
	Name        string
	Schedule    string
	Interval    time.Duration
	Location    *time.Location
	Func        func() error
	FuncContext func(context.Context) error
	LastRun     time.Time
	NextRun     time.Time
	Enabled     bool
	Running     bool
	Status      string
	LastError   string
	RunCount    int64
	FailCount   int64
	RetryOnFail bool
	RetryDelay  time.Duration
	Timeout     time.Duration
	retries     int
}

// TaskState is the scheduler state persisted for one registered task.
type TaskState struct {
	Name      string
	Schedule  string
	Enabled   bool
	LastRun   time.Time
	NextRun   time.Time
	Status    string
	LastError string
	RunCount  int64
	FailCount int64
	LockedBy  string
	LockedAt  time.Time
}

// RunRecord describes one completed task invocation for persistent history.
type RunRecord struct {
	TaskName   string
	StartedAt  time.Time
	FinishedAt time.Time
	Status     string
	Error      string
}

type sanitizedTaskError struct {
	message string
	cause   error
}

func (err *sanitizedTaskError) Error() string { return err.message }
func (err *sanitizedTaskError) Unwrap() error { return err.cause }

// Persistence is implemented by the application database adapter.
type Persistence interface {
	LoadScheduler(context.Context) ([]TaskState, error)
	SaveSchedulerTask(context.Context, TaskState) error
	SaveSchedulerRun(context.Context, RunRecord) error
}

// LeasePersistence adds cross-process task leases to scheduler state storage.
type LeasePersistence interface {
	EnsureSchedulerTask(context.Context, TaskState) error
	AcquireSchedulerLock(context.Context, TaskState, string, time.Time, time.Duration) (bool, error)
	CompleteSchedulerTask(context.Context, TaskState, RunRecord, string) error
	InterruptSchedulerLocks(context.Context, string) error
	MarkSchedulerInterrupted(context.Context, string, string) error
}

// Scheduler manages persistent, timezone-aware periodic tasks.
type Scheduler struct {
	tasks          map[string]*Task
	stop           chan struct{}
	running        bool
	stopping       bool
	mu             sync.RWMutex
	location       *time.Location
	timezone       string
	catchUpWindow  time.Duration
	catchUpQueue   []string
	persistence    Persistence
	onRun          func(Task, RunRecord)
	onTaskState    func(Task, bool)
	workers        sync.WaitGroup
	nodeID         string
	heartbeat      atomic.Int64
	catchUpRunning bool
}

// New creates a scheduler using the required default timezone and catch-up window.
func New() *Scheduler {
	location, _ := schedulerLocation(defaultTimezone)
	return &Scheduler{
		tasks: make(map[string]*Task), stop: make(chan struct{}), location: location,
		timezone: defaultTimezone, catchUpWindow: time.Hour,
	}
}

func schedulerLocation(name string) (*time.Location, string) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultTimezone
	}
	location, err := time.LoadLocation(name)
	if err == nil {
		return location, name
	}
	defaultLocation, defaultErr := time.LoadLocation(defaultTimezone)
	if defaultErr != nil {
		log.Printf("WARN invalid server.scheduler.timezone %q; default %s unavailable, using UTC", name, defaultTimezone)
		return time.UTC, "UTC"
	}
	log.Printf("WARN invalid server.scheduler.timezone %q; using default %s", name, defaultTimezone)
	return defaultLocation, defaultTimezone
}

// NewWithPersistence creates a scheduler backed by the application's database adapter.
func NewWithPersistence(store Persistence) *Scheduler {
	s := New()
	s.persistence = store
	return s
}

// SetNodeID sets the stable identity used by persisted task leases.
func (s *Scheduler) SetNodeID(nodeID string) {
	s.mu.Lock()
	s.nodeID = strings.TrimSpace(nodeID)
	s.mu.Unlock()
}

// SetTaskTimeout updates the lease timeout used to recover abandoned runs.
func (s *Scheduler) SetTaskTimeout(name string, timeout time.Duration) {
	if timeout <= 0 {
		timeout = time.Hour
	}
	s.mu.Lock()
	if task, ok := s.tasks[name]; ok {
		task.Timeout = timeout
	}
	s.mu.Unlock()
}

// Configure installs the IANA timezone and missed-run catch-up window.
func (s *Scheduler) Configure(timezone string, catchUpWindow time.Duration) {
	name := strings.TrimSpace(timezone)
	if name == "" {
		name = defaultTimezone
	}
	location, name := schedulerLocation(name)
	if catchUpWindow <= 0 {
		catchUpWindow = time.Hour
	}
	s.mu.Lock()
	timezoneChanged := s.timezone != name
	s.timezone = name
	s.location = location
	s.catchUpWindow = catchUpWindow
	if timezoneChanged {
		for _, task := range s.tasks {
			if task.Enabled {
				taskLocation := scheduleLocation(task, location)
				if next, err := nextOccurrence(task.Schedule, time.Now().In(taskLocation), taskLocation); err == nil {
					task.NextRun = next
				}
			}
		}
	}
	s.mu.Unlock()
}

// AddTask adds a fixed-interval task and retains compatibility with existing callers.
func (s *Scheduler) AddTask(name string, interval time.Duration, fn func() error) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	seconds := int64(interval / time.Second)
	if interval%time.Second != 0 && seconds == 0 {
		seconds = 1
	}
	if interval%time.Second != 0 && seconds > 0 {
		seconds++
	}
	s.AddScheduledTask(name, fmt.Sprintf("@every %ds", seconds), true, fn)
}

// AddScheduledTask registers a cron or interval schedule without enabling runtime mutation.
func (s *Scheduler) AddScheduledTask(name, schedule string, enabled bool, fn func() error) {
	if fn == nil {
		return
	}
	s.addScheduledTask(name, schedule, enabled, nil, func(context.Context) error { return fn() })
}

// AddScheduledTaskContext registers a task that receives a cancellable run context.
func (s *Scheduler) AddScheduledTaskContext(name, schedule string, enabled bool, fn func(context.Context) error) {
	s.addScheduledTask(name, schedule, enabled, nil, fn)
}

// AddScheduledTaskInTimezone registers a task whose cron schedule is evaluated
// in its own IANA timezone, independent of the scheduler-wide timezone.
func (s *Scheduler) AddScheduledTaskInTimezone(name, schedule string, enabled bool, timezone string, fn func() error) {
	location, _ := schedulerLocation(timezone)
	if fn == nil {
		return
	}
	s.addScheduledTask(name, schedule, enabled, location, func(context.Context) error { return fn() })
}

// AddScheduledTaskInTimezoneContext registers a context-aware task with its own cron timezone.
func (s *Scheduler) AddScheduledTaskInTimezoneContext(name, schedule string, enabled bool, timezone string, fn func(context.Context) error) {
	location, _ := schedulerLocation(timezone)
	s.addScheduledTask(name, schedule, enabled, location, fn)
}

func (s *Scheduler) addScheduledTask(name, schedule string, enabled bool, location *time.Location, fn func(context.Context) error) {
	name = strings.TrimSpace(name)
	schedule = strings.TrimSpace(schedule)
	if name == "" || fn == nil || !validSchedule(schedule) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	locationOverride := location
	if location == nil {
		location = s.location
	}
	now := time.Now().In(location)
	next, err := nextOccurrence(schedule, now, location)
	if err != nil {
		return
	}
	interval, _ := parseEvery(schedule)
	deadlineGap := interval
	if deadlineGap <= 0 {
		if following, nextErr := nextOccurrence(schedule, next, location); nextErr == nil {
			deadlineGap = following.Sub(next)
		}
	}
	timeout := time.Hour
	if deadlineGap > 0 && deadlineGap/2 < timeout {
		timeout = deadlineGap / 2
	}
	if timeout < 10*time.Second {
		timeout = 10 * time.Second
	}
	s.tasks[name] = &Task{
		Name: name, Schedule: schedule, Interval: interval, Location: locationOverride,
		Func: func() error { return fn(context.Background()) }, FuncContext: fn,
		NextRun: next, Enabled: enabled, Status: "pending", RetryDelay: 5 * time.Minute, Timeout: timeout,
	}
}

// SetRetry configures bounded retry behavior for a registered task.
func (s *Scheduler) SetRetry(name string, enabled bool, delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[name]; ok {
		task.RetryOnFail = enabled
		if delay > 0 {
			task.RetryDelay = delay
		}
	}
}

// UpdateTask applies operator configuration to an already registered task and
// persists its updated schedule and enabled state.
func (s *Scheduler) UpdateTask(name, schedule string, enabled, retryOnFail bool, retryDelay time.Duration) error {
	name = strings.TrimSpace(name)
	schedule = strings.TrimSpace(schedule)
	if schedule == "" || !validSchedule(schedule) {
		return fmt.Errorf("task %q has an invalid schedule", name)
	}
	s.mu.Lock()
	task, ok := s.tasks[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown task %q", name)
	}
	scheduleChanged := task.Schedule != schedule
	enabledChanged := task.Enabled != enabled
	next := task.NextRun
	if !enabled {
		next = time.Time{}
	} else if scheduleChanged || enabledChanged || next.IsZero() {
		var err error
		location := scheduleLocation(task, s.location)
		next, err = nextOccurrence(schedule, time.Now().In(location), location)
		if err != nil {
			s.mu.Unlock()
			return fmt.Errorf("calculate next run for task %q: %w", name, err)
		}
	}
	task.Schedule = schedule
	task.Interval, _ = parseEvery(schedule)
	task.Enabled = enabled
	task.RetryOnFail = retryOnFail
	if retryDelay > 0 {
		task.RetryDelay = retryDelay
	}
	task.NextRun = next
	state := taskState(task)
	store := s.persistence
	s.mu.Unlock()
	if store != nil {
		if err := store.SaveSchedulerTask(context.Background(), state); err != nil {
			return fmt.Errorf("persist task %q configuration: %w", name, err)
		}
	}
	return nil
}

// SetRunObserver installs the audit and notification integration for task outcomes.
func (s *Scheduler) SetRunObserver(observer func(Task, RunRecord)) {
	s.mu.Lock()
	s.onRun = observer
	s.mu.Unlock()
}

func (s *Scheduler) SetTaskStateObserver(observer func(Task, bool)) {
	s.mu.Lock()
	s.onTaskState = observer
	s.mu.Unlock()
}

// RemoveTask removes a task from the in-memory registry.
func (s *Scheduler) RemoveTask(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, name)
}

// EnableTask enables a task and calculates its next scheduled occurrence.
func (s *Scheduler) EnableTask(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[name]; ok {
		task.Enabled = true
		location := scheduleLocation(task, s.location)
		task.NextRun, _ = nextOccurrence(task.Schedule, time.Now().In(location), location)
	}
}

// DisableTask disables a task.
func (s *Scheduler) DisableTask(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if task, ok := s.tasks[name]; ok {
		task.Enabled = false
	}
}

// Start loads persistent state, queues recent missed runs, and starts the scheduler loop.
func (s *Scheduler) Start() {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return
	}
	s.running = true
	s.heartbeat.Store(0)
	s.stop = make(chan struct{})
	s.catchUpQueue = nil
	registered := make([]string, 0, len(s.tasks))
	for name := range s.tasks {
		registered = append(registered, name)
	}
	sort.Strings(registered)
	s.stopping = false
	store := s.persistence
	catchUp := s.catchUpWindow
	location := s.location
	s.mu.Unlock()
	if store != nil {
		if states, err := store.LoadScheduler(context.Background()); err != nil {
			log.Printf("WARN scheduler state load failed: %v", err)
		} else {
			states = s.recoverAbandonedRuns(states, time.Now().UTC())
			s.restore(states, time.Now().In(location), catchUp)
		}
	}
	s.persistRegisteredTasks()
	s.mu.Lock()
	stop := s.stop
	s.mu.Unlock()
	log.Printf("INFO scheduler started tasks=%s", strings.Join(registered, ","))
	go s.runCatchUpQueue(stop)
	runnerStarted := make(chan struct{})
	go func() {
		s.heartbeat.Store(time.Now().UTC().UnixNano())
		close(runnerStarted)
		heartbeatTicker := time.NewTicker(time.Second)
		defer heartbeatTicker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-heartbeatTicker.C:
				s.heartbeat.Store(time.Now().UTC().UnixNano())
				s.runDueTasks()
			}
		}
	}()
	<-runnerStarted
}

// HeartbeatHealthy reports whether the scheduler loop is running and recently
// advanced within twice the shortest registered task interval.
func (s *Scheduler) HeartbeatHealthy(now time.Time) bool {
	s.mu.RLock()
	running := s.running
	shortest := time.Duration(0)
	for _, task := range s.tasks {
		if !task.Enabled {
			continue
		}
		interval := task.Interval
		if interval <= 0 {
			location := scheduleLocation(task, s.location)
			first, err := nextOccurrence(task.Schedule, now.In(location), location)
			if err == nil {
				second, nextErr := nextOccurrence(task.Schedule, first, location)
				if nextErr == nil {
					interval = second.Sub(first)
				}
			}
		}
		if interval > 0 && (shortest == 0 || interval < shortest) {
			shortest = interval
		}
	}
	s.mu.RUnlock()
	if !running {
		return false
	}
	if shortest <= 0 {
		// With no enabled tasks, the runner is still required to remain alive;
		// use a bounded heartbeat freshness window for that idle state.
		shortest = time.Minute
	}
	last := s.heartbeat.Load()
	if last <= 0 {
		return false
	}
	beat := time.Unix(0, last).UTC()
	return !beat.After(now) && now.Sub(beat) <= 2*shortest
}

// Stop waits up to 30 seconds for active task invocations to finish.
func (s *Scheduler) Stop() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
}

// Shutdown stops new task starts and waits until active jobs finish or the context expires.
func (s *Scheduler) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		close(s.stop)
		s.running = false
	}
	s.stopping = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.workers.Wait(); close(done) }()
	select {
	case <-done:
		s.persistAll()
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		for _, task := range s.tasks {
			if task.Running {
				task.Status = "interrupted"
			}
		}
		s.mu.Unlock()
		if leases, ok := s.persistence.(LeasePersistence); ok {
			holder := s.serverHolder()
			if holder != "" {
				if err := leases.InterruptSchedulerLocks(context.Background(), holder); err != nil {
					log.Printf("WARN scheduler lease interruption failed")
				}
			}
		}
		s.persistAll()
		return ctx.Err()
	}
}

func (s *Scheduler) restore(states []TaskState, now time.Time, catchUp time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	type catchUpTask struct {
		name     string
		schedule time.Time
	}
	var missed []catchUpTask
	for _, state := range states {
		task, ok := s.tasks[state.Name]
		if !ok {
			continue
		}
		wasRunning := state.Status == "running"
		wasInterrupted := state.Status == "interrupted"
		staleLock := state.LockedAt.IsZero() || now.Sub(state.LockedAt) > taskLease(task.Timeout)
		if wasRunning && state.LockedBy != "" && state.LockedBy != s.nodeID && !staleLock && !isDeadCLIRunner(state.LockedBy) {
			if task.Enabled {
				task.NextRun = state.LockedAt.Add(taskLease(task.Timeout))
			}
			task.Status = "running"
			task.LastRun = state.LastRun
			task.LastError = state.LastError
			task.RunCount = state.RunCount
			task.FailCount = state.FailCount
			continue
		}
		if wasRunning {
			state.Status = "interrupted"
			wasInterrupted = true
			task.Status = "interrupted"
			if task.Enabled {
				state.NextRun = now
			}
		}
		task.LastRun = state.LastRun
		task.NextRun = state.NextRun
		if wasInterrupted && task.Enabled {
			task.NextRun = now
		}
		if state.Status != "running" {
			task.Status = state.Status
		}
		task.LastError = state.LastError
		task.RunCount = state.RunCount
		task.FailCount = state.FailCount
		if task.Enabled && !wasRunning && !wasInterrupted && state.Schedule != "" && state.Schedule != task.Schedule {
			location := scheduleLocation(task, s.location)
			if next, err := nextOccurrence(task.Schedule, now.In(location), location); err == nil {
				task.NextRun = next
			}
			continue
		}
		if task.Enabled && (wasInterrupted || task.NextRun.IsZero() || !task.NextRun.After(now)) {
			if !task.NextRun.IsZero() && now.Sub(task.NextRun) <= catchUp {
				originalSchedule := task.NextRun
				if wasInterrupted && !state.LastRun.IsZero() {
					originalSchedule = state.LastRun
				}
				task.NextRun = now
				missed = append(missed, catchUpTask{name: task.Name, schedule: originalSchedule})
			} else if next, err := nextOccurrence(task.Schedule, now.In(scheduleLocation(task, s.location)), scheduleLocation(task, s.location)); err == nil {
				task.NextRun = next
			}
		}
	}
	sort.SliceStable(missed, func(i, j int) bool {
		if missed[i].schedule.Equal(missed[j].schedule) {
			return missed[i].name < missed[j].name
		}
		return missed[i].schedule.Before(missed[j].schedule)
	})
	for _, task := range missed {
		s.catchUpQueue = append(s.catchUpQueue, task.name)
	}
}

func taskLease(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		timeout = time.Hour
	}
	if timeout > time.Duration((1<<63-1)/2) {
		return time.Duration(1<<63 - 1)
	}
	lease := 2 * timeout
	if lease < 10*time.Minute {
		return 10 * time.Minute
	}
	return lease
}

func isDeadCLIRunner(holder string) bool {
	if !strings.HasPrefix(holder, "cli:") {
		return false
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(holder, "cli:"))
	return err != nil || pid <= 0 || !processExists(pid)
}

func (s *Scheduler) recoverAbandonedRuns(states []TaskState, now time.Time) []TaskState {
	store, ok := s.persistence.(LeasePersistence)
	if !ok {
		return states
	}
	s.mu.RLock()
	nodeID := s.nodeID
	tasks := make(map[string]*Task, len(s.tasks))
	for name, task := range s.tasks {
		copy := *task
		tasks[name] = &copy
	}
	s.mu.RUnlock()
	recovered := append([]TaskState(nil), states...)
	for index, state := range states {
		if state.Status != "running" {
			continue
		}
		task := tasks[state.Name]
		if task == nil {
			continue
		}
		stale := state.LockedBy == "" || state.LockedAt.IsZero() || now.Sub(state.LockedAt) > taskLease(task.Timeout)
		own := nodeID != "" && state.LockedBy == nodeID
		if !stale && !own && !isDeadCLIRunner(state.LockedBy) {
			continue
		}
		if err := store.MarkSchedulerInterrupted(context.Background(), state.Name, state.LockedBy); err != nil {
			log.Printf("WARN scheduler interrupted-state recovery failed task=%s", state.Name)
		} else {
			recovered[index].Status = "interrupted"
			recovered[index].LockedBy = ""
			recovered[index].LockedAt = time.Time{}
		}
	}
	return recovered
}

func (s *Scheduler) persistRegisteredTasks() {
	store, ok := s.persistence.(LeasePersistence)
	if !ok {
		return
	}
	s.mu.RLock()
	tasks := make([]TaskState, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, taskState(task))
	}
	s.mu.RUnlock()
	for _, state := range tasks {
		if err := store.EnsureSchedulerTask(context.Background(), state); err != nil {
			log.Printf("WARN scheduler task registration persistence failed task=%s", state.Name)
		}
	}
}

func (s *Scheduler) runCatchUpQueue(stop <-chan struct{}) {
	s.mu.Lock()
	if !s.running || s.stopping || len(s.catchUpQueue) == 0 {
		s.mu.Unlock()
		return
	}
	s.catchUpRunning = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.catchUpRunning = false
		s.mu.Unlock()
	}()
	for {
		select {
		case <-stop:
			return
		default:
		}
		s.mu.Lock()
		if !s.running || s.stopping || len(s.catchUpQueue) == 0 {
			s.mu.Unlock()
			return
		}
		name := s.catchUpQueue[0]
		s.catchUpQueue = s.catchUpQueue[1:]
		task := s.tasks[name]
		if task == nil || !task.Enabled || task.Running {
			s.mu.Unlock()
			continue
		}
		task.Running = true
		s.workers.Add(1)
		s.mu.Unlock()
		_ = s.execute(task, false, s.serverHolder())
		s.workers.Done()
	}
}

func (s *Scheduler) runDueTasks() {
	s.mu.Lock()
	if !s.running || s.stopping || s.catchUpRunning || len(s.catchUpQueue) > 0 {
		s.mu.Unlock()
		return
	}
	now := time.Now().In(s.location)
	due := make([]*Task, 0)
	for _, task := range s.tasks {
		if task.Enabled && !task.Running && !now.Before(task.NextRun) {
			task.Running = true
			due = append(due, task)
		}
	}
	sort.SliceStable(due, func(i, j int) bool {
		if due[i].NextRun.Equal(due[j].NextRun) {
			return due[i].Name < due[j].Name
		}
		return due[i].NextRun.Before(due[j].NextRun)
	})
	s.workers.Add(len(due))
	s.mu.Unlock()
	for _, task := range due {
		go func(task *Task) {
			defer s.workers.Done()
			_ = s.execute(task, false, s.serverHolder())
		}(task)
	}
}

func (s *Scheduler) execute(task *Task, manual bool, holder string) error {
	started := time.Now()
	s.mu.Lock()
	task.Status = "running"
	task.LastRun = started
	timeout := task.Timeout
	startingState := taskState(task)
	store := s.persistence
	stateObserver := s.onTaskState
	stateSnapshot := *task
	s.mu.Unlock()
	if stateObserver != nil {
		invokeTaskStateObserver(stateObserver, stateSnapshot, true)
		defer invokeTaskStateObserver(stateObserver, stateSnapshot, false)
	}
	if leases, ok := store.(LeasePersistence); ok {
		if holder == "" {
			s.finishUnacquired(task)
			return fmt.Errorf("scheduler node identity is not configured")
		}
		acquired, err := leases.AcquireSchedulerLock(context.Background(), startingState, holder, started, taskLease(timeout))
		if err != nil {
			s.finishUnacquired(task)
			return fmt.Errorf("acquire scheduler task lease: %w", err)
		}
		if !acquired {
			s.finishUnacquired(task)
			return fmt.Errorf("scheduler task %q is locked by another runner", task.Name)
		}
	} else if store != nil {
		if err := store.SaveSchedulerTask(context.Background(), startingState); err != nil {
			log.Printf("WARN scheduler state save failed task=%s", task.Name)
		}
	}
	if timeout <= 0 {
		timeout = time.Hour
	}
	runContext, cancel := context.WithTimeout(context.Background(), timeout)
	err := invoke(func() error { return task.FuncContext(runContext) })
	if errors.Is(runContext.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("task exceeded its %s deadline", timeout)
	}
	cancel()
	errorText := ""
	if err != nil {
		errorText = metrics.SanitizeLogMessage(err.Error())
	}
	finished := time.Now()
	s.mu.Lock()
	task.LastRun = finished
	task.Running = false
	if err != nil {
		task.Status = "failed"
		task.LastError = errorText
		task.FailCount++
	} else {
		task.Status = "success"
		task.LastError = ""
		task.RunCount++
		task.retries = 0
	}
	location := scheduleLocation(task, s.location)
	next, scheduleErr := nextOccurrence(task.Schedule, finished.In(location), location)
	if scheduleErr == nil {
		task.NextRun = next
	}
	retryFailure := err != nil && task.RetryOnFail && task.retries < 3
	var nonRetryable interface{ NonRetryable() bool }
	if retryFailure && errors.As(err, &nonRetryable) && nonRetryable.NonRetryable() {
		retryFailure = false
	}
	if retryFailure {
		task.retries++
		delay := task.RetryDelay * time.Duration(1<<(task.retries-1))
		task.NextRun = finished.Add(delay)
	}
	state := taskState(task)
	store = s.persistence
	observer := s.onRun
	record := RunRecord{TaskName: task.Name, StartedAt: started, FinishedAt: finished, Status: state.Status, Error: state.LastError}
	snapshot := *task
	s.mu.Unlock()
	if err != nil {
		if task.RetryOnFail && task.retries >= 3 {
			log.Printf("ERROR scheduler task=%s status=failed retries_exhausted=true error=%q", task.Name, errorText)
		} else {
			log.Printf("WARN scheduler task=%s status=failed error=%q", task.Name, errorText)
		}
	} else {
		log.Printf("DEBUG scheduler task=%s status=success", task.Name)
	}
	if leases, ok := store.(LeasePersistence); ok {
		if saveErr := leases.CompleteSchedulerTask(context.Background(), state, record, holder); saveErr != nil {
			log.Printf("WARN scheduler task completion persistence failed task=%s", task.Name)
		}
	} else if store != nil {
		if saveErr := store.SaveSchedulerTask(context.Background(), state); saveErr != nil {
			log.Printf("WARN scheduler state save failed task=%s", task.Name)
		}
		if saveErr := store.SaveSchedulerRun(context.Background(), record); saveErr != nil {
			log.Printf("WARN scheduler history save failed task=%s", task.Name)
		}
	}
	if observer != nil {
		invokeObserver(observer, snapshot, record)
	}
	_ = manual
	if err != nil {
		return &sanitizedTaskError{message: errorText, cause: err}
	}
	return nil
}

func (s *Scheduler) finishUnacquired(task *Task) {
	s.mu.Lock()
	task.Running = false
	location := scheduleLocation(task, s.location)
	if next, err := nextOccurrence(task.Schedule, time.Now().In(location), location); err == nil {
		task.NextRun = next
	}
	s.mu.Unlock()
}

func (s *Scheduler) serverHolder() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nodeID
}

func invokeObserver(observer func(Task, RunRecord), task Task, record RunRecord) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("ERROR scheduler observer panic task=%s panic=%v", task.Name, recovered)
		}
	}()
	observer(task, record)
}

func invokeTaskStateObserver(observer func(Task, bool), task Task, running bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("ERROR scheduler task-state observer panic task=%s panic=%v", task.Name, recovered)
		}
	}()
	observer(task, running)
}

func invoke(fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("task panic: %v", recovered)
		}
	}()
	return fn()
}

// RunNow immediately runs a registered task and records its result.
func (s *Scheduler) RunNow(name string) error {
	s.mu.Lock()
	task, ok := s.tasks[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown task %q", name)
	}
	if !task.Enabled {
		s.mu.Unlock()
		return fmt.Errorf("task %q is disabled", name)
	}
	if s.stopping {
		s.mu.Unlock()
		return fmt.Errorf("scheduler is stopping")
	}
	if task.Running {
		s.mu.Unlock()
		return fmt.Errorf("task %q is already running", name)
	}
	task.Running = true
	s.workers.Add(1)
	s.mu.Unlock()
	defer s.workers.Done()
	return s.execute(task, true, fmt.Sprintf("cli:%d", os.Getpid()))
}

// GetTasks returns a stable snapshot ordered by task name.
func (s *Scheduler) GetTasks() []Task {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tasks := make([]Task, 0, len(s.tasks))
	for _, task := range s.tasks {
		tasks = append(tasks, *task)
	}
	for i := 0; i < len(tasks); i++ {
		for j := i + 1; j < len(tasks); j++ {
			if tasks[j].Name < tasks[i].Name {
				tasks[i], tasks[j] = tasks[j], tasks[i]
			}
		}
	}
	return tasks
}

func (s *Scheduler) persistAll() {
	s.mu.RLock()
	store := s.persistence
	states := make([]TaskState, 0, len(s.tasks))
	for _, task := range s.tasks {
		states = append(states, taskState(task))
	}
	s.mu.RUnlock()
	if store == nil {
		return
	}
	for _, state := range states {
		if err := store.SaveSchedulerTask(context.Background(), state); err != nil {
			log.Printf("WARN scheduler state save failed task=%s", state.Name)
		}
	}
}

func taskState(task *Task) TaskState {
	return TaskState{Name: task.Name, Schedule: task.Schedule, Enabled: task.Enabled, LastRun: task.LastRun, NextRun: task.NextRun, Status: task.Status, LastError: task.LastError, RunCount: task.RunCount, FailCount: task.FailCount}
}

// ParseInterval parses legacy named intervals or documented duration values.
func ParseInterval(value string) time.Duration {
	switch value {
	case "minutely":
		return time.Minute
	case "hourly", "@hourly":
		return time.Hour
	case "daily", "@daily":
		return 24 * time.Hour
	case "weekly", "@weekly":
		return 7 * 24 * time.Hour
	case "monthly", "@monthly":
		return 30 * 24 * time.Hour
	default:
		duration, err := units.ParseDuration(strings.TrimPrefix(value, "@every "), "")
		if err == nil && duration > 0 {
			return duration
		}
		return 24 * time.Hour
	}
}

func validSchedule(schedule string) bool {
	schedule = canonicalSchedule(schedule)
	if _, err := parseEvery(schedule); err == nil {
		return true
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return false
	}
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, field := range fields {
		if _, err := parseCronField(field, limits[i][0], limits[i][1]); err != nil {
			return false
		}
	}
	return true
}

func scheduleLocation(task *Task, fallback *time.Location) *time.Location {
	if task != nil && task.Location != nil {
		return task.Location
	}
	if fallback != nil {
		return fallback
	}
	return time.UTC
}

func parseEvery(schedule string) (time.Duration, error) {
	if !strings.HasPrefix(schedule, "@every ") {
		return 0, fmt.Errorf("not an interval schedule")
	}
	interval, err := units.ParseDuration(strings.TrimSpace(strings.TrimPrefix(schedule, "@every ")), "")
	if err != nil || interval <= 0 {
		return 0, fmt.Errorf("invalid interval schedule")
	}
	return interval, nil
}

func nextOccurrence(schedule string, after time.Time, location *time.Location) (time.Time, error) {
	schedule = canonicalSchedule(schedule)
	if interval, err := parseEvery(schedule); err == nil {
		return after.Add(interval), nil
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return time.Time{}, fmt.Errorf("invalid cron schedule %q", schedule)
	}
	limits := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	sets := make([]map[int]bool, len(fields))
	for i, field := range fields {
		set, err := parseCronField(field, limits[i][0], limits[i][1])
		if err != nil {
			return time.Time{}, err
		}
		sets[i] = set
	}
	candidate := after.In(location).Truncate(time.Minute).Add(time.Minute)
	deadline := candidate.AddDate(5, 0, 0)
	for candidate.Before(deadline) {
		weekdayMatches := sets[4][int(candidate.Weekday())] || candidate.Weekday() == time.Sunday && sets[4][7]
		dayMatches := sets[2][candidate.Day()] && weekdayMatches
		if fields[2] == "*" && fields[4] != "*" {
			dayMatches = weekdayMatches
		} else if fields[2] != "*" && fields[4] == "*" {
			dayMatches = sets[2][candidate.Day()]
		} else if fields[2] != "*" && fields[4] != "*" {
			dayMatches = sets[2][candidate.Day()] || weekdayMatches
		}
		if sets[0][candidate.Minute()] && sets[1][candidate.Hour()] && dayMatches && sets[3][int(candidate.Month())] {
			return candidate, nil
		}
		candidate = candidate.Add(time.Minute)
	}
	return time.Time{}, fmt.Errorf("cron schedule %q has no occurrence within five years", schedule)
}

// NextOccurrenceAt returns the next task occurrence after the supplied time in
// the requested timezone, using the same parser and cron rules as Scheduler.
func NextOccurrenceAt(schedule string, after time.Time, timezone string) (time.Time, error) {
	location, _ := schedulerLocation(timezone)
	return nextOccurrence(schedule, after, location)
}

func canonicalSchedule(schedule string) string {
	switch schedule {
	case "@hourly":
		return "0 * * * *"
	case "@daily":
		return "0 0 * * *"
	case "@weekly":
		return "0 0 * * 0"
	case "@monthly":
		return "0 0 1 * *"
	default:
		return schedule
	}
}

func parseCronField(field string, minimum, maximum int) (map[int]bool, error) {
	values := make(map[int]bool)
	for _, part := range strings.Split(field, ",") {
		step := 1
		if split := strings.Split(part, "/"); len(split) == 2 {
			parsed, err := strconv.Atoi(split[1])
			if err != nil || parsed < 1 {
				return nil, fmt.Errorf("invalid cron step %q", part)
			}
			step = parsed
			part = split[0]
		} else if len(split) > 2 {
			return nil, fmt.Errorf("invalid cron field %q", field)
		}
		start, end := minimum, maximum
		if part != "*" {
			bounds := strings.Split(part, "-")
			if len(bounds) == 1 {
				parsed, err := strconv.Atoi(bounds[0])
				if err != nil {
					return nil, fmt.Errorf("invalid cron value %q", bounds[0])
				}
				start, end = parsed, parsed
			} else if len(bounds) == 2 {
				var err error
				start, err = strconv.Atoi(bounds[0])
				if err != nil {
					return nil, fmt.Errorf("invalid cron range %q", part)
				}
				end, err = strconv.Atoi(bounds[1])
				if err != nil {
					return nil, fmt.Errorf("invalid cron range %q", part)
				}
			} else {
				return nil, fmt.Errorf("invalid cron range %q", part)
			}
		}
		if start < minimum || end > maximum || start > end {
			return nil, fmt.Errorf("cron value out of range in %q", field)
		}
		for value := start; value <= end; value += step {
			values[value] = true
		}
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("empty cron field %q", field)
	}
	return values, nil
}
