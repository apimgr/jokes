package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/backup"
	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/diskusage"
	"github.com/apimgr/jokes/src/metrics"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
)

type maintenanceRuntime struct {
	mu              sync.Mutex
	store           *database.Store
	statePath       string
	episodeID       string
	stateError      error
	restartedOpen   bool
	config          config.SelfHealingConfig
	cleanup         config.MaintenanceCleanupConfig
	notify          config.MaintenanceNotifyConfig
	active          bool
	reason          string
	message         string
	since           time.Time
	attempts        int
	lastAttempt     *time.Time
	nextAttempt     *time.Time
	exhausted       bool
	lastNotified    bool
	manualEnabled   func() bool
	recoverDatabase func(context.Context) error
	databaseFailed  func()
}

func newMaintenanceRuntime(store *database.Store, settings config.MaintenanceConfig, manualEnabled func() bool) *maintenanceRuntime {
	interval, err := units.ParseDuration(settings.SelfHealing.RetryInterval, "")
	if err != nil || interval < time.Second || interval > 24*time.Hour {
		interval = 30 * time.Second
	}
	runtime := &maintenanceRuntime{
		store: store, config: config.SelfHealingConfig{RetryInterval: interval.String(), MaxAttempts: max(0, settings.SelfHealing.MaxAttempts)},
		cleanup: settings.Cleanup, notify: settings.Notify,
		manualEnabled: manualEnabled, statePath: filepath.Join(paths.GetDataDir(), "maintenance-state.json"),
	}
	state, stateErr := readMaintenanceEpisodeState(runtime.statePath)
	if errors.Is(stateErr, os.ErrNotExist) {
		return runtime
	}
	if stateErr != nil {
		runtime.active = true
		runtime.reason = "file_write"
		runtime.message = maintenanceGuidance(runtime.reason)
		runtime.since = time.Now().UTC()
		runtime.stateError = stateErr
		log.Printf("ERROR maintenance state could not be read; remaining in maintenance")
		return runtime
	}
	if state.Phase != "open" {
		if err := removeMaintenanceEpisodeState(runtime.statePath); err != nil {
			log.Printf("WARN completed maintenance state could not be removed")
		}
		return runtime
	}
	runtime.active = true
	runtime.reason = state.Reason
	runtime.message = maintenanceGuidance(state.Reason)
	runtime.since, _ = time.Parse(time.RFC3339, state.Since)
	runtime.episodeID = state.EpisodeID
	runtime.restartedOpen = true
	runtime.nextAttempt = timePointer(time.Now().UTC().Add(runtime.retryInterval()))
	return runtime
}

func (runtime *maintenanceRuntime) retryInterval() time.Duration {
	interval, err := units.ParseDuration(runtime.config.RetryInterval, "")
	if err != nil || interval < time.Second {
		return 30 * time.Second
	}
	return interval
}

func (runtime *maintenanceRuntime) Check(ctx context.Context) error {
	if runtime == nil {
		return nil
	}
	if err := runtime.checkCriticalSystems(ctx); err != nil {
		reason := "file_write"
		if errors.Is(err, errMaintenanceDatabase) {
			reason = "database_connection"
			server.SetHealthChecks("error", "", "", "")
			runtime.markDatabaseFailed()
		} else if errors.Is(err, errMaintenanceDiskPressure) {
			reason = "disk_full"
			server.SetHealthChecks("", "", "error", "")
		} else {
			server.SetHealthChecks("", "", "error", "")
		}
		runtime.activate(reason, maintenanceGuidance(reason))
		return err
	}
	checks := server.HealthSnapshot().Checks
	server.SetHealthChecks("ok", checks.Cache, "ok", checks.Scheduler)
	return nil
}

func (runtime *maintenanceRuntime) SetDatabaseFailure(handler func()) {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	runtime.databaseFailed = handler
	runtime.mu.Unlock()
}

func (runtime *maintenanceRuntime) markDatabaseFailed() {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	handler := runtime.databaseFailed
	runtime.mu.Unlock()
	if handler != nil {
		handler()
	}
}

func (runtime *maintenanceRuntime) SetDatabaseRecovery(recover func(context.Context) error) {
	if runtime == nil {
		return
	}
	runtime.mu.Lock()
	runtime.recoverDatabase = recover
	runtime.mu.Unlock()
}

func maintenanceGuidance(reason string) string {
	switch reason {
	case "database_connection":
		return "Database connection failed. Check database status, network reachability for libSQL, configured credentials, and the database logs."
	case "disk_full":
		return "Disk usage exceeded the configured threshold. Check filesystem capacity and permissions; maintenance cleanup removes expired logs, temporary files, and backups according to the configured retention policy."
	case "file_write":
		return "A required directory cannot be written. Check filesystem capacity, directory ownership and permissions, and whether the filesystem is mounted read-only."
	default:
		return "The service is in operator-requested maintenance mode. Review the server logs and restore normal operation when maintenance is complete."
	}
}

var (
	errMaintenanceDatabase     = errors.New("maintenance database connection failed")
	errMaintenanceDiskPressure = errors.New("maintenance disk threshold exceeded")
)

func (runtime *maintenanceRuntime) checkCriticalSystems(ctx context.Context) error {
	if runtime.store != nil {
		if err := runtime.store.Read(ctx, func(ctx context.Context, db *sql.DB) error { return db.PingContext(ctx) }); err != nil {
			return fmt.Errorf("%w: %v", errMaintenanceDatabase, err)
		}
		if err := runtime.store.Write(ctx, func(*sql.Tx) error { return nil }); err != nil {
			return fmt.Errorf("%w: database write transaction failed: %v", errMaintenanceDatabase, err)
		}
	}
	volumes, err := diskusage.Measure([]string{paths.GetDataDir(), paths.GetLogDir(), paths.GetBackupDir()})
	if err != nil {
		return fmt.Errorf("measure required storage usage")
	}
	threshold := runtime.cleanup.DiskThreshold
	if threshold <= 0 || threshold > 100 {
		threshold = 90
	}
	for _, volume := range volumes {
		if volume.UsedPercent >= float64(threshold) {
			return fmt.Errorf("%w: %s", errMaintenanceDiskPressure, volume.Path)
		}
	}
	for _, directory := range []string{paths.GetDataDir(), paths.GetLogDir(), paths.GetBackupDir()} {
		if err := probeWritableDirectory(directory); err != nil {
			return fmt.Errorf("required directory write probe failed: %w", err)
		}
	}
	return nil
}

func probeWritableDirectory(directory string) error {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".healthcheck-*")
	if err != nil {
		return err
	}
	name := file.Name()
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

func (runtime *maintenanceRuntime) cleanupForMaintenance(ctx context.Context) error {
	configuration := currentConfig()
	if configuration == nil {
		return fmt.Errorf("maintenance cleanup configuration is unavailable")
	}
	retentionDays := runtime.cleanup.LogRetentionDays
	if retentionDays <= 0 || retentionDays > 3650 {
		retentionDays = 7
	}
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	activeLogs := map[string]struct{}{
		"server.log": {}, "access.log": {}, "error.log": {}, "audit.log": {}, "security.log": {}, "metrics.log": {}, "email.log": {},
	}
	for _, kind := range []string{"access", "server", "error", "audit", "security", "debug"} {
		if filename := configuration.Server.Logs.Effective(kind).Filename; filename != "" {
			activeLogs[strings.ToLower(filepath.Base(filename))] = struct{}{}
		}
	}
	var failures []error
	if err := removeExpiredFiles(ctx, paths.GetLogDir(), cutoff, func(name string) bool {
		_, active := activeLogs[strings.ToLower(filepath.Base(name))]
		return !active
	}); err != nil {
		failures = append(failures, fmt.Errorf("remove expired logs: %w", err))
	}
	if err := removeExpiredFiles(ctx, filepath.Join(paths.GetDataDir(), "tmp"), time.Now().UTC().Add(-24*time.Hour), func(string) bool { return true }); err != nil {
		failures = append(failures, fmt.Errorf("remove expired temporary files: %w", err))
	}
	backupDir := paths.GetBackupDir()
	if err := sweepBackupPartials(backupDir); err != nil && !os.IsNotExist(err) {
		failures = append(failures, fmt.Errorf("remove incomplete backups: %w", err))
	}
	if err := applyMaintenanceBackupRetention(configuration, backupDir); err != nil && !os.IsNotExist(err) {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func removeExpiredFiles(ctx context.Context, directory string, cutoff time.Time, include func(string) bool) error {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(directory, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if name == directory || entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !include(name) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			return nil
		}
		if err := os.Remove(name); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

func applyMaintenanceBackupRetention(configuration *config.ServerConfig, directory string) error {
	if _, err := os.Stat(directory); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	retention := configuration.Server.Backup.Retention
	protectedBases, err := protectedIncrementalBases(directory, configuration.Server.Backup.EncryptionPassword, configuration.Server.Restore)
	if err != nil {
		return fmt.Errorf("inspect retained incremental backup bases: %w", err)
	}
	var capacity int64
	if strings.HasSuffix(strings.TrimSpace(retention.MaxTotalSize), "%") {
		capacity, err = backup.VolumeCapacity(directory)
		if err != nil {
			return fmt.Errorf("determine backup volume capacity: %w", err)
		}
	}
	if _, err := backup.ApplyRetention(backup.RetentionOptions{
		Directory: directory, ProjectName: ProjectName, ProtectedBaseBackups: protectedBases,
		Policy:              backup.RetentionPolicy{MaxBackups: retention.MaxBackups, KeepWeekly: retention.KeepWeekly, KeepMonthly: retention.KeepMonthly, KeepYearly: retention.KeepYearly, MaxTotalSize: retention.MaxTotalSize},
		VolumeCapacityBytes: capacity,
	}); err != nil {
		return fmt.Errorf("apply maintenance backup retention: %w", err)
	}
	return nil
}

func (runtime *maintenanceRuntime) activate(reason, message string) {
	runtime.activateWithLogDetail(reason, message, message)
}

func (runtime *maintenanceRuntime) activateWithLogDetail(reason, message, logDetail string) {
	runtime.mu.Lock()
	newlyActive := !runtime.active
	if !runtime.active {
		now := time.Now().UTC()
		state, stateErr := newMaintenanceEpisodeState(reason, now)
		if stateErr == nil {
			stateErr = writeMaintenanceEpisodeState(runtime.statePath, state)
		}
		runtime.stateError = stateErr
		if stateErr == nil {
			runtime.episodeID = state.EpisodeID
		} else {
			log.Printf("ERROR maintenance state could not be persisted; remaining in maintenance")
		}
		runtime.active = true
		runtime.reason, runtime.message = reason, message
		runtime.since = now
		runtime.attempts = 0
		runtime.lastAttempt = nil
		runtime.exhausted = false
		runtime.lastNotified = false
	}
	since := runtime.since.UTC().Format(time.RFC3339)
	runtime.nextAttempt = timePointer(time.Now().UTC().Add(runtime.retryInterval()))
	info := runtime.infoLocked()
	runtime.mu.Unlock()
	server.SetHealthOperationalState("maintenance", false, nil)
	server.SetHealthMaintenanceInfo(&info)
	if newlyActive {
		log.Printf("ERROR server entered maintenance mode reason=%s detail=%q", reason, metrics.SanitizeLogMessage(logDetail))
		if runtime.stateError != nil {
			return
		}
		if runtime.notify.OnEnter {
			notifyOperatorEventWithDetails("server.maintenance_entered", "Server entered maintenance mode", message, "critical", map[string]any{"reason": reason, "since": since})
		} else {
			recordAuditEvent("server.maintenance_entered", "server", "critical", "failure", map[string]any{"reason": reason})
		}
	}
}

func (runtime *maintenanceRuntime) run(ctx context.Context) {
	ticker := time.NewTicker(runtime.retryInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runtime.attempt(ctx)
		}
	}
}

func (runtime *maintenanceRuntime) attempt(ctx context.Context) {
	runtime.mu.Lock()
	if !runtime.active || runtime.exhausted {
		runtime.mu.Unlock()
		return
	}
	runtime.attempts++
	now := time.Now().UTC()
	runtime.lastAttempt = timePointer(now)
	runtime.nextAttempt = timePointer(now.Add(runtime.retryInterval()))
	info := runtime.infoLocked()
	recoverDatabase := runtime.recoverDatabase
	runtime.mu.Unlock()
	server.SetHealthMaintenanceInfo(&info)

	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	var err error
	databaseRecoveryFailed := false
	if recoverDatabase != nil {
		err = recoverDatabase(checkCtx)
		databaseRecoveryFailed = err != nil
	}
	if err == nil {
		err = runtime.checkCriticalSystems(checkCtx)
	}
	if err != nil && !databaseRecoveryFailed && !errors.Is(err, errMaintenanceDatabase) {
		if cleanupErr := runtime.cleanupForMaintenance(checkCtx); cleanupErr == nil {
			err = runtime.checkCriticalSystems(checkCtx)
		}
	}
	cancel()
	if err == nil {
		runtime.recovered("self_healing")
		return
	}

	runtime.mu.Lock()
	if runtime.config.MaxAttempts > 0 && runtime.attempts >= runtime.config.MaxAttempts {
		runtime.exhausted = true
		runtime.nextAttempt = nil
	}
	exhausted := runtime.exhausted
	info = runtime.infoLocked()
	shouldNotify := exhausted && !runtime.lastNotified
	if shouldNotify {
		runtime.lastNotified = true
	}
	reason, attempts := runtime.reason, runtime.attempts
	since := runtime.since.UTC().Format(time.RFC3339)
	runtime.mu.Unlock()
	server.SetHealthMaintenanceInfo(&info)
	if exhausted && shouldNotify {
		notifyOperatorEventWithDetails("server.self_healing_exhausted", "Self-healing exhausted", "Operator action is required to restore the service.", "critical", map[string]any{"reason": reason, "attempts": attempts, "since": since})
	}
}

func (runtime *maintenanceRuntime) recoverAfterRestart(ctx context.Context) {
	runtime.mu.Lock()
	restartedOpen := runtime.restartedOpen
	manual := runtime.manualEnabled != nil && runtime.manualEnabled()
	runtime.mu.Unlock()
	if !restartedOpen || manual {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := runtime.checkCriticalSystems(checkCtx)
	cancel()
	if err != nil {
		return
	}
	runtime.recovered("operator_restart")
}

func (runtime *maintenanceRuntime) recovered(cause string) {
	runtime.mu.Lock()
	if !runtime.active {
		runtime.mu.Unlock()
		return
	}
	reason := runtime.reason
	since := runtime.since
	episodeID := runtime.episodeID
	stateError := runtime.stateError
	manual := runtime.manualEnabled != nil && runtime.manualEnabled()
	if manual {
		if runtime.config.MaxAttempts > 0 && runtime.attempts >= runtime.config.MaxAttempts {
			runtime.exhausted = true
			runtime.nextAttempt = nil
		} else {
			runtime.nextAttempt = timePointer(time.Now().UTC().Add(runtime.retryInterval()))
		}
	}
	info := runtime.infoLocked()
	runtime.mu.Unlock()
	if manual {
		server.SetHealthMaintenanceInfo(&info)
		return
	}
	if stateError != nil || episodeID == "" {
		log.Printf("ERROR maintenance recovery withheld because durable episode state is unavailable")
		return
	}
	recoveredAt := time.Now().UTC()
	duration := recoveredAt.Sub(since)
	if duration < 0 {
		duration = 0
	}
	configuration := currentConfig()
	auditPath := maintenanceAuditPath(configuration)
	exists, auditErr := maintenanceExitEventExists(auditPath, episodeID)
	if auditErr == nil && !exists {
		_, auditErr = appendAuditEvent(auditlog.Event{
			Event: "server.maintenance_exited", Category: "server", Severity: "info",
			Actor: auditlog.Actor{Type: "system"}, Result: "success",
			Details: map[string]any{"episode_id": episodeID, "cause": cause, "duration": duration.Round(time.Second).String()},
		})
	}
	if auditErr != nil {
		log.Printf("ERROR maintenance recovery withheld because audit append failed")
		return
	}
	phase := "notification_suppressed"
	adminEmail := ""
	if configuration != nil {
		adminEmail = strings.TrimSpace(configuration.Contact.Admin.Email)
	}
	if runtime.notify.OnExit && adminEmail != "" && activeEmailTransport() != nil {
		phase = "notification_attempted"
	}
	state := maintenanceEpisodeState{EpisodeID: episodeID, Reason: reason, Since: since.UTC().Format(time.RFC3339), Phase: phase}
	if err := writeMaintenanceEpisodeState(runtime.statePath, state); err != nil {
		log.Printf("ERROR maintenance recovery withheld because notification phase could not be persisted")
		return
	}
	runtime.mu.Lock()
	runtime.active = false
	runtime.nextAttempt = nil
	runtime.exhausted = false
	runtime.restartedOpen = false
	runtime.stateError = nil
	runtime.mu.Unlock()
	server.SetHealthChecks("ok", "", "ok", "")
	server.SetHealthOperationalState("", false, nil)
	server.SetHealthMaintenanceInfo(nil)
	log.Printf("INFO server recovered from maintenance mode reason=%s", reason)
	if phase == "notification_attempted" {
		status := server.HealthSnapshot().Status
		if status != "degraded" {
			status = "healthy"
		}
		notifyOperatorDelivery("server.maintenance_recovered", "Server recovered from maintenance mode", "Database and required directory checks now pass.", "info", map[string]any{"cause": cause, "recovered_at": recoveredAt.Format(time.RFC3339), "status": status})
	}
	if err := removeMaintenanceEpisodeState(runtime.statePath); err != nil {
		log.Printf("WARN completed maintenance state could not be removed")
	}
}

func (runtime *maintenanceRuntime) infoLocked() server.MaintenanceInfo {
	interval := runtime.retryInterval()
	next := runtime.nextAttempt
	if !runtime.exhausted && next == nil {
		next = timePointer(time.Now().UTC().Add(interval))
	}
	info := server.MaintenanceInfo{
		Reason: runtime.reason, Message: runtime.message, Since: runtime.since.Format(time.RFC3339),
		SelfHealing: server.SelfHealingInfo{
			Enabled: !runtime.exhausted, Exhausted: runtime.exhausted, Attempts: runtime.attempts,
			LastAttempt: formatTimePointer(runtime.lastAttempt), NextAttempt: formatTimePointer(next),
		},
	}
	return info
}

func formatTimePointer(value *time.Time) *string {
	if value == nil {
		return nil
	}
	formatted := value.UTC().Format(time.RFC3339)
	return &formatted
}

func timePointer(value time.Time) *time.Time { return &value }
