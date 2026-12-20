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

	"github.com/apimgr/jokes/src/backup"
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
	interval, err := time.ParseDuration(settings.SelfHealing.RetryInterval)
	if err != nil || interval < time.Second || interval > 24*time.Hour {
		interval = 30 * time.Second
	}
	return &maintenanceRuntime{
		store: store, config: config.SelfHealingConfig{RetryInterval: interval.String(), MaxAttempts: max(0, settings.SelfHealing.MaxAttempts)},
		cleanup: settings.Cleanup, notify: settings.Notify,
		manualEnabled: manualEnabled,
	}
}

func (runtime *maintenanceRuntime) retryInterval() time.Duration {
	interval, err := time.ParseDuration(runtime.config.RetryInterval)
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
	server.SetHealthChecks("ok", "", "ok", "")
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

func applyMaintenanceBackupRetention(configuration *config.Config, directory string) error {
	if _, err := os.Stat(directory); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	retention := configuration.Server.Backup.Retention
	protectedBases, err := protectedIncrementalBases(directory, configuration.Server.Backup.EncryptionPassword)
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
		runtime.active = true
		runtime.reason, runtime.message = reason, message
		runtime.since = time.Now().UTC()
		runtime.attempts = 0
		runtime.lastAttempt = nil
		runtime.exhausted = false
		runtime.lastNotified = false
	}
	runtime.nextAttempt = timePointer(time.Now().UTC().Add(runtime.retryInterval()))
	info := runtime.infoLocked()
	runtime.mu.Unlock()
	server.SetHealthOperationalState("maintenance", false, nil)
	server.SetHealthMaintenanceInfo(&info)
	if newlyActive {
		log.Printf("ERROR server entered maintenance mode reason=%s detail=%q", reason, metrics.SanitizeLogMessage(logDetail))
		if runtime.notify.OnEnter {
			notifyOperatorEventWithDetails("server.maintenance_entered", "Server entered maintenance mode", message, "critical", map[string]any{"reason": reason})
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
		runtime.recovered()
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
	runtime.mu.Unlock()
	server.SetHealthMaintenanceInfo(&info)
	if exhausted && shouldNotify {
		notifyOperatorEventWithDetails("server.self_healing_exhausted", "Self-healing exhausted", "Operator action is required to restore the service.", "critical", map[string]any{"reason": reason, "attempts": attempts})
	}
}

func (runtime *maintenanceRuntime) recovered() {
	runtime.mu.Lock()
	if !runtime.active {
		runtime.mu.Unlock()
		return
	}
	reason := runtime.reason
	manual := runtime.manualEnabled != nil && runtime.manualEnabled()
	if manual {
		if runtime.config.MaxAttempts > 0 && runtime.attempts >= runtime.config.MaxAttempts {
			runtime.exhausted = true
			runtime.nextAttempt = nil
		} else {
			runtime.nextAttempt = timePointer(time.Now().UTC().Add(runtime.retryInterval()))
		}
	} else {
		runtime.active = false
		runtime.nextAttempt = nil
		runtime.exhausted = false
	}
	info := runtime.infoLocked()
	runtime.mu.Unlock()
	server.SetHealthChecks("ok", "", "ok", "")
	server.SetHealthMaintenanceInfo(&info)
	if !manual {
		server.SetHealthOperationalState("", false, nil)
		log.Printf("INFO server recovered from maintenance mode reason=%s", reason)
		if runtime.notify.OnExit {
			notifyOperatorEventWithDetails("server.maintenance_recovered", "Server recovered from maintenance mode", "Database and required directory checks now pass.", "info", map[string]any{"reason": reason})
		}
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
