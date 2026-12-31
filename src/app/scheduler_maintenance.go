package app

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/geoip"
	appLogs "github.com/apimgr/jokes/src/logs"
	"github.com/apimgr/jokes/src/overlay"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/scheduler"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/ssl"
	"github.com/apimgr/jokes/src/token"
	updateclient "github.com/apimgr/jokes/src/update"
)

func selfHealthURL(address string, secure bool, basePrefix, apiVersion string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return ""
	}
	parsed := net.ParseIP(host)
	if parsed == nil || parsed.IsUnspecified() {
		if strings.Contains(host, ":") {
			host = "::1"
		} else {
			host = "127.0.0.1"
		}
	}
	scheme := "http"
	if secure {
		scheme = "https"
	}
	basePrefix = strings.TrimSpace(basePrefix)
	if basePrefix == "/" {
		basePrefix = ""
	}
	if basePrefix != "" && (!strings.HasPrefix(basePrefix, "/") || strings.Contains(basePrefix, "?")) {
		return ""
	}
	apiVersion = strings.Trim(strings.TrimSpace(apiVersion), "/")
	if apiVersion == "" {
		apiVersion = server.DefaultAPIVersion
	}
	path := strings.TrimRight(basePrefix, "/") + "/api/" + apiVersion + "/server/healthz"
	return (&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port), Path: path}).String()
}

func probeSelfHealth(ctx context.Context, address string) error {
	if ctx == nil {
		return errors.New("self health check context is required")
	}
	requestContext, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, address, nil)
	if err != nil {
		return fmt.Errorf("build self health request: %w", err)
	}
	transport := &http.Transport{
		Proxy:           nil,
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext:     (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("self health request failed: %w", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
		return fmt.Errorf("self health request returned HTTP %d", response.StatusCode)
	}
	return nil
}

type schedulerHistoryEntry struct {
	StartedAt  int64
	FinishedAt sql.NullInt64
	Status     string
	Error      sql.NullString
	DurationMS sql.NullInt64
}

func scheduledTLSManagerConfig(configuration *config.ServerConfig, certificatePath string) (ssl.TLSManagerConfig, error) {
	listenerPorts, err := config.ResolveListenerPorts(configuration.Server.Port, configuration.Server.SSL.Enabled)
	if err != nil {
		return ssl.TLSManagerConfig{}, err
	}
	return tlsManagerConfig(configuration, certificatePath, listenerPorts), nil
}

func handleSchedulerMaintenance(args []string) {
	if len(args) == 0 {
		exitWithErrorf("%s", serverUsage("%s --maintenance scheduler <list|show|run|enable|disable|history> [id]", binaryName()))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("scheduler maintenance requires server.operator_token or root")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	if action == "list" {
		if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance scheduler list", binaryName()))
		}
		listSchedulerTasks(configuration, store)
		return
	}
	if len(args) != 2 {
		exitWithErrorf("%s", serverUsage("%s --maintenance scheduler %s <id>", binaryName(), action))
	}
	taskID := strings.TrimSpace(args[1])
	if !validSchedulerTaskID(taskID) {
		exitWithErrorf("%s", serverT("scheduler.invalid_task_id"))
	}
	if !schedulerTaskApplicable(configuration, taskID) {
		exitWithErrorf("%s", serverTF("scheduler.unknown_or_inactive_task", map[string]string{"task": taskID}))
	}
	switch action {
	case "show":
		showSchedulerTask(configuration, store, taskID)
	case "history":
		showSchedulerHistory(store, taskID)
	case "enable", "disable":
		setSchedulerTaskEnabled(configuration, store, taskID, action == "enable")
	case "run":
		runSchedulerTask(configuration, store, taskID)
	default:
		exitWithErrorf("%s", serverTF("scheduler.unknown_command", map[string]string{"command": action}))
	}
}

func listSchedulerTasks(configuration *config.ServerConfig, store *database.Store) {
	states, err := store.LoadScheduler(context.Background())
	if err != nil {
		exitWithErrorf("load scheduler state: %v", err)
	}
	stateByID := make(map[string]scheduler.TaskState, len(states))
	for _, state := range states {
		stateByID[state.Name] = state
	}
	ids := make([]string, 0, len(configuration.Server.Schedule.Tasks))
	for id := range configuration.Server.Schedule.Tasks {
		if schedulerTaskApplicable(configuration, id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	_, _ = consolePrintln(serverT("scheduler.task_header"))
	for _, id := range ids {
		setting := configuration.Server.Schedule.Tasks[id]
		state, persisted := stateByID[id]
		if !persisted {
			state = scheduler.TaskState{Name: id, Status: "pending"}
		}
		state.Schedule = setting.Schedule
		state.Enabled = setting.IsEnabled(defaultSchedulerEnabled(id))
		if criticalSchedulerTask(id) {
			state.Enabled = true
		}
		_, _ = consolePrintf("%s\t%t\t%s\t%s\t%s\t%s\t%s\t%s\n", id, state.Enabled, state.Schedule,
			formatSchedulerTimestamp(state.LastRun), formatSchedulerTimestamp(state.NextRun),
			defaultString(state.Status, "pending"), commonformat.Count(int64(state.RunCount), activeServerLanguage), commonformat.Count(int64(state.FailCount), activeServerLanguage))
	}
}

func showSchedulerTask(configuration *config.ServerConfig, store *database.Store, taskID string) {
	state, ok, err := loadSchedulerTaskState(store, taskID)
	if err != nil {
		exitWithErrorf("load scheduler task %q: %v", taskID, err)
	}
	if !ok {
		state = scheduler.TaskState{Name: taskID, Status: "pending"}
	}
	setting := configuration.Server.Schedule.Tasks[taskID]
	state.Schedule = setting.Schedule
	state.Enabled = setting.IsEnabled(defaultSchedulerEnabled(taskID))
	if criticalSchedulerTask(taskID) {
		state.Enabled = true
	}
	_, _ = consolePrintf("%s: %s\n%s: %t\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n%s: %s\n",
		serverT("scheduler.task"), state.Name,
		serverT("scheduler.enabled"), state.Enabled,
		serverT("scheduler.schedule"), state.Schedule,
		serverT("scheduler.status"), defaultString(state.Status, "pending"),
		serverT("scheduler.last_run"), formatSchedulerTimestamp(state.LastRun),
		serverT("scheduler.next_run"), formatSchedulerTimestamp(state.NextRun),
		serverT("scheduler.runs"), commonformat.Count(int64(state.RunCount), activeServerLanguage),
		serverT("scheduler.failures"), commonformat.Count(int64(state.FailCount), activeServerLanguage))
	if state.LastError != "" {
		_, _ = consolePrintf("%s: %s\n", serverT("scheduler.last_error"), strings.ReplaceAll(state.LastError, "\n", " "))
	}
	showSchedulerHistory(store, taskID)
}

func showSchedulerHistory(store *database.Store, taskID string) {
	var entries []schedulerHistoryEntry
	err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT started_at, finished_at, status, error, duration_ms FROM scheduler_history WHERE task_id = ? ORDER BY started_at DESC, id DESC LIMIT 20`, taskID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var entry schedulerHistoryEntry
			if err := rows.Scan(&entry.StartedAt, &entry.FinishedAt, &entry.Status, &entry.Error, &entry.DurationMS); err != nil {
				return err
			}
			entries = append(entries, entry)
		}
		return rows.Err()
	})
	if err != nil {
		exitWithErrorf("load scheduler history for %q: %v", taskID, err)
	}
	_, _ = consolePrintln(serverT("scheduler.history_header"))
	for _, entry := range entries {
		finished := "-"
		if entry.FinishedAt.Valid {
			finished = formatSchedulerTimestamp(time.Unix(entry.FinishedAt.Int64, 0))
		}
		errorText := strings.ReplaceAll(entry.Error.String, "\n", " ")
		_, _ = consolePrintf("%s\t%s\t%s\t%d\t%s\t%s\n", taskID,
			formatSchedulerTimestamp(time.Unix(entry.StartedAt, 0)), finished,
			entry.DurationMS.Int64, entry.Status, errorText)
	}
}

func setSchedulerTaskEnabled(configuration *config.ServerConfig, store *database.Store, taskID string, enabled bool) {
	if !enabled && criticalSchedulerTask(taskID) {
		exitWithErrorf("scheduler task %q is mandatory and cannot be disabled", taskID)
	}
	setting, exists := configuration.Server.Schedule.Tasks[taskID]
	if !exists {
		exitWithErrorf("unknown scheduler task %q", taskID)
	}
	previousEnabled := setting.IsEnabled(defaultSchedulerEnabled(taskID))
	if err := writeSchedulerTaskEnabled(taskID, enabled); err != nil {
		exitWithErrorf("write scheduler configuration: %v", err)
	}
	setting.Enabled = schedulerBoolPointer(enabled)
	configuration.Server.Schedule.Tasks[taskID] = setting
	state, found, err := loadSchedulerTaskState(store, taskID)
	if err != nil {
		exitWithErrorf("load scheduler task state: %v", err)
	}
	if !found {
		state = scheduler.TaskState{Name: taskID, Schedule: setting.Schedule, Status: "pending"}
	}
	state.Enabled = enabled
	if enabled {
		state.NextRun = time.Now().UTC()
	} else {
		state.NextRun = time.Time{}
	}
	if err := store.SaveSchedulerTask(context.Background(), state); err != nil {
		exitWithErrorf("persist scheduler task state: %v", err)
	}
	eventName := "scheduler.task_disabled"
	if enabled {
		eventName = "scheduler.task_enabled"
	}
	details, _ := json.Marshal(map[string]any{"source": "cli", "old_enabled": previousEnabled, "new_enabled": enabled})
	err = store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO audit_log(timestamp, level, category, action, target_type, target_id, details, success) VALUES(?, 'info', 'scheduler', ?, 'task', ?, ?, 1)`, time.Now().UTC().Unix(), eventName, taskID, string(details))
		return err
	})
	if err != nil {
		exitWithErrorf("audit scheduler task change: %v", err)
	}
	stateLabel := serverT("scheduler.task_disabled")
	if enabled {
		stateLabel = serverT("scheduler.task_enabled")
	}
	_, _ = consolePrintf("%s\n", serverTF("scheduler.task_updated", map[string]string{"task": taskID, "state": stateLabel}))
}

func runSchedulerTask(configuration *config.ServerConfig, store *database.Store, taskID string) {
	setting := configuration.Server.Schedule.Tasks[taskID]
	if !criticalSchedulerTask(taskID) && !setting.IsEnabled(defaultSchedulerEnabled(taskID)) {
		exitWithErrorf("scheduler task %q is disabled", taskID)
	}
	runner, err := standaloneSchedulerTask(configuration, store, taskID)
	if err != nil {
		exitWithErrorf("run scheduler task %q: %v", taskID, err)
	}
	outputs, err := appLogs.OpenOutputs(paths.GetLogDir(), configuration.Server.Logs)
	if err != nil {
		exitWithErrorf("open scheduler logs: %v", err)
	}
	outputs.SetRedactionSecrets(configuredLogSecrets(configuration))
	defer func() { _ = outputs.Close() }()
	previousLogWriter := log.Writer()
	log.SetOutput(outputs.ServerWriter())
	defer log.SetOutput(previousLogWriter)
	previousConfig := runtimeConfig.Load()
	runtimeConfig.Store(configuration)
	defer runtimeConfig.Store(previousConfig)
	if previousConfig == nil {
		cfg = configuration
	}
	sched := scheduler.NewWithPersistence(store)
	catchUpWindow, parseErr := units.ParseDuration(configuration.Server.Schedule.CatchUpWindow, "")
	if parseErr != nil || catchUpWindow <= 0 {
		catchUpWindow = time.Hour
	}
	sched.Configure(configuration.Server.Schedule.Timezone, catchUpWindow)
	sched.AddScheduledTask(taskID, setting.Schedule, true, runner)
	sched.SetRetry(taskID, setting.RetryEnabled(false), parseRetryDelay(setting.RetryDelay))
	timeout, timeoutErr := units.ParseDuration(setting.Timeout, "")
	if timeoutErr != nil || timeout <= 0 {
		timeout = time.Hour
	}
	sched.SetTaskTimeout(taskID, timeout)
	var auditErr error
	sched.SetRunObserver(func(task scheduler.Task, record scheduler.RunRecord) {
		status := record.Status
		event := "scheduler.task_manual_run"
		level := "info"
		success := 1
		if status != "success" {
			event, level, success = "scheduler.task_failed", "warn", 0
		}
		details, _ := json.Marshal(map[string]any{"source": "cli", "started_at": record.StartedAt.UTC().Format(time.RFC3339), "finished_at": record.FinishedAt.UTC().Format(time.RFC3339), "error": record.Error})
		auditErr = store.Write(context.Background(), func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), `INSERT INTO audit_log(timestamp, level, category, action, target_type, target_id, details, success) VALUES(?, ?, 'scheduler', ?, 'task', ?, ?, ?)`, time.Now().UTC().Unix(), level, event, task.Name, string(details), success)
			return err
		})
	})
	if err := sched.RunNow(taskID); err != nil {
		exitWithErrorf("run scheduler task %q: %v", taskID, err)
	}
	if auditErr != nil {
		exitWithErrorf("audit scheduler task %q run: %v", taskID, auditErr)
	}
	_, _ = consolePrintf("%s\n", serverTF("scheduler.task_completed", map[string]string{"task": taskID}))
}

func standaloneSchedulerTask(configuration *config.ServerConfig, store *database.Store, taskID string) (func() error, error) {
	ctx := context.Background()
	switch taskID {
	case "backup_daily":
		return func() error { return createScheduledFullBackup(store) }, nil
	case "backup_hourly":
		return func() error { return createScheduledHourlyBackup(store) }, nil
	case "database_check":
		return func() error {
			return store.Read(ctx, func(ctx context.Context, db *sql.DB) error { return db.PingContext(ctx) })
		}, nil
	case "healthcheck_self":
		return func() error {
			if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error { return db.PingContext(ctx) }); err != nil {
				return err
			}
			if health := server.HealthSnapshot(); health.Status == "unhealthy" {
				return errors.New("self health check reported unhealthy")
			}
			return nil
		}, nil
	case "disk_check":
		return func() error { return checkDiskSpace(configuration) }, nil
	case "geoip_update":
		manager := geoip.New(filepath.Join(paths.GetSecurityDir(), "geoip"))
		return func() error { return manager.Update(ctx) }, nil
	case "blocklist_update":
		runtime, err := newBlocklistRuntime(configuration)
		if err != nil {
			return nil, err
		}
		return func() error {
			if err := runtime.Update(ctx); err != nil {
				return err
			}
			return runtime.Reload()
		}, nil
	case "cve_update":
		manager := newVulnerabilityData(configuration)
		return func() error { return manager.Update(ctx) }, nil
	case "security_cleanup":
		return func() error {
			retentionDays := configuration.Server.Security.Reports.RetentionDays
			if retentionDays <= 0 {
				retentionDays = 365
			}
			if _, err := store.DeleteClosedSecurityReports(ctx, time.Now().UTC().AddDate(0, 0, -retentionDays)); err != nil {
				return err
			}
			retiredKey := filepath.Join(paths.GetConfigDir(), "security", "pgp.priv.old.asc.enc")
			info, err := os.Stat(retiredKey)
			if err == nil && time.Since(info.ModTime()) >= 30*24*time.Hour {
				return os.Remove(retiredKey)
			}
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}, nil
	case "token_cleanup":
		key, err := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
		if err != nil {
			return nil, errors.New("decode token encryption key")
		}
		manager, err := token.NewManager(store, key, configuration.Server.Tokens.MaxLinked)
		for index := range key {
			key[index] = 0
		}
		if err != nil {
			return nil, err
		}
		return func() error {
			if err := store.DeleteExpiredContactCaptchaChallenges(ctx, time.Now()); err != nil {
				return err
			}
			_, err := manager.PurgeIdleOwners(ctx, configuration.Server.Tokens.IdlePurgeDays)
			return err
		}, nil
	case "update_check":
		return func() error {
			client := updateClientFactory("apimgr", "jokes", nil)
			release, err := client.CheckForUpdate(ctx, updateclient.CheckOptions{Current: effectiveVersion(), Branch: configuration.Server.Update.Branch, BuildEpoch: buildEpoch(), Defer: configuration.Server.Update.DeferDuration(), Scheduled: true})
			if err != nil {
				return err
			}
			return store.SaveUpdateCheckState(ctx, newUpdateCheckState(configuration, release, time.Now()))
		}, nil
	case "keyserver_retry":
		return func() error {
			return retryPGPKeyserverPublications(ctx, store, filepath.Join(paths.GetConfigDir(), "security"))
		}, nil
	case "log_rotation":
		return func() error {
			outputs, err := appLogs.OpenOutputs(paths.GetLogDir(), configuration.Server.Logs)
			if err != nil {
				return err
			}
			defer func() { _ = outputs.Close() }()
			return outputs.Rotate(time.Now().UTC())
		}, nil
	case "ssl_renewal":
		managerConfig, err := scheduledTLSManagerConfig(configuration, paths.GetSSLDir())
		if err != nil {
			return nil, fmt.Errorf("resolve scheduled TLS listeners: %w", err)
		}
		manager := ssl.NewManager(managerConfig)
		domains := configuredTLSDomains(configuration.Server.FQDN, os.Getenv("DOMAIN"))
		return func() error { return manager.RenewIfNeeded(ctx, domains) }, nil
	case "tor_health":
		if !schedulerTaskApplicable(configuration, taskID) {
			return nil, errors.New("tor provider is unavailable")
		}
		return func() error { return runStandaloneTorHealth(configuration) }, nil
	case "i2p_health":
		if configuration.Server.I2P.Enabled == nil || !*configuration.Server.I2P.Enabled {
			return nil, errors.New("I2P is not enabled")
		}
		return func() error { return runStandaloneI2PHealth(configuration) }, nil
	default:
		return nil, fmt.Errorf("scheduler task %q has no standalone runner", taskID)
	}
}

type sslRenewalManager interface {
	RenewIfNeeded(context.Context, []string) error
	CertificateExpiry([]string) (time.Time, bool)
}

func runSSLRenewal(ctx context.Context, manager sslRenewalManager, stateStore *database.Store, configuration *config.ServerConfig, schedule string, domains []string, notify func(string, string, string, string, map[string]any)) error {
	if manager == nil {
		return errors.New("SSL renewal manager is unavailable")
	}
	previousExpiry, hadPreviousCertificate := manager.CertificateExpiry(domains)
	err := manager.RenewIfNeeded(ctx, domains)
	if err != nil {
		details := map[string]any{
			"error": err.Error(), "expires_in": "not available", "expiry_date": "not available",
			"next_retry": "not available",
		}
		if configuration != nil {
			domain := sslNotificationDomain(configuration, domains)
			details["fqdn"] = domain
			now := time.Now().UTC()
			if expiry, ok := manager.CertificateExpiry(domains); ok {
				details["expires_in"] = certificateDaysRemaining(expiry, now)
				details["expiry_date"] = expiry.UTC().Format(time.RFC3339)
			} else {
				details["expires_in"] = "no current certificate"
				details["expiry_date"] = "no current certificate"
			}
			if next, nextErr := scheduler.NextOccurrenceAt(schedule, now, configuration.Server.Schedule.Timezone); nextErr == nil {
				details["next_retry"] = next.UTC().Format(time.RFC3339)
			}
		}
		if notify != nil {
			notify("ssl.renewal_failed", "SSL renewal failed", err.Error(), "critical", details)
		}
		return err
	}
	if configuration == nil {
		return nil
	}
	currentExpiry, hasCurrentCertificate := manager.CertificateExpiry(domains)
	if hadPreviousCertificate && hasCurrentCertificate && currentExpiry.After(previousExpiry) && notify != nil {
		notify("ssl.renewed", "SSL certificate renewed", "The configured TLS certificate was renewed.", "info", map[string]any{
			"fqdn": sslNotificationDomain(configuration, domains), "valid_until": currentExpiry.UTC().Format(time.RFC3339),
			"expiry_date": currentExpiry.UTC().Format(time.RFC3339),
		})
	}
	if hasCurrentCertificate {
		if notifyErr := notifySSLExpiry(stateStore, currentExpiry, sslNotificationDomain(configuration, domains), notify); notifyErr != nil {
			log.Printf("WARN SSL expiry notification state could not be saved: %v", notifyErr)
		}
	}
	return nil
}

func sslNotificationDomain(configuration *config.ServerConfig, domains []string) string {
	for _, domain := range domains {
		if domain = strings.TrimSpace(domain); domain != "" {
			return domain
		}
	}
	if configuration != nil {
		return strings.TrimSpace(configuration.Server.FQDN)
	}
	return ""
}

func certificateDaysRemaining(expiry, now time.Time) string {
	remaining := expiry.Sub(now)
	days := int(remaining / (24 * time.Hour))
	if remaining > 0 && remaining%(24*time.Hour) != 0 {
		days++
	}
	if days < 0 {
		days = 0
	}
	return fmt.Sprintf("%d", days)
}

func runStandaloneTorHealth(configuration *config.ServerConfig) error {
	settings := configuration.Server.Tor
	startupTimeout := time.Duration(settings.StartupTimeout) * time.Second
	if startupTimeout <= 0 {
		startupTimeout = 60 * time.Second
	}
	bootstrapTimeout := time.Duration(settings.BootstrapTimeout) * time.Second
	if bootstrapTimeout <= 0 {
		bootstrapTimeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), startupTimeout+bootstrapTimeout)
	defer cancel()
	manager, err := overlay.StartTor(ctx, overlay.TorConfig{
		Binary: settings.Binary, ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), LogDir: filepath.Join(paths.GetLogDir(), "tor"),
		VirtualPort: settings.VirtualPort, StartupTimeout: startupTimeout, BootstrapTimeout: bootstrapTimeout,
		CircuitTimeout: settings.CircuitTimeout, MaxCircuits: settings.MaxCircuits, MaxStreamsPerCircuit: settings.MaxStreamsPerCircuit,
		CloseCircuitOnLimit: settings.CloseCircuitOnLimit != nil && *settings.CloseCircuitOnLimit,
		NumIntroPoints:      settings.NumIntroPoints, SafeLogging: settings.SafeLogging != nil && *settings.SafeLogging,
		UseNetwork: settings.UseNetwork, BandwidthRate: settings.BandwidthRate, BandwidthBurst: settings.BandwidthBurst,
		MaxMonthlyBandwidth: settings.MaxMonthlyBandwidth,
	})
	if err != nil {
		return fmt.Errorf("start tor health check: %w", err)
	}
	if manager == nil || manager.State() == "no_provider" {
		return errors.New("tor provider is unavailable")
	}
	defer func() { _ = manager.Close() }()
	if err := waitForTorHealth(ctx, manager); err != nil {
		return err
	}
	return nil
}

func waitForTorHealth(ctx context.Context, manager *overlay.TorManager) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		state := manager.State()
		if state == "healthy" {
			if !manager.MaintenanceStatus().CircuitEstablished {
				return errors.New("tor bootstrapped but has no established circuit")
			}
			return nil
		}
		if state == "error" || state == "unavailable" {
			return fmt.Errorf("tor provider is %s", state)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("tor health check timed out in state %s", state)
		case <-ticker.C:
		}
	}
}

func runStandaloneI2PHealth(configuration *config.ServerConfig) error {
	settings := configuration.Server.I2P
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	manager, err := overlay.StartI2P(ctx, overlay.I2PConfig{
		Enabled: true, Binary: settings.Binary, SAMAddress: settings.SAMAddress,
		ConfigDir: paths.GetConfigDir(), DataDir: paths.GetDataDir(), LogDir: paths.GetLogDir(),
		VirtualPort: settings.VirtualPort, InboundLength: settings.InboundLength, OutboundLength: settings.OutboundLength,
		InboundQuantity: settings.InboundQuantity, OutboundQuantity: settings.OutboundQuantity, SignatureType: settings.SignatureType,
	})
	if err != nil {
		return fmt.Errorf("start I2P health check: %w", err)
	}
	if manager == nil || manager.Provider() == overlay.I2PProviderNone {
		return errors.New("I2P provider is unavailable")
	}
	defer func() { _ = manager.Close() }()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		state := manager.State()
		if state == "running" {
			return nil
		}
		if state == "error" {
			return fmt.Errorf("I2P provider health check failed: %s", manager.LastError())
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("I2P health check timed out in state %s", state)
		case <-ticker.C:
		}
	}
}

func loadSchedulerTaskState(store *database.Store, taskID string) (scheduler.TaskState, bool, error) {
	states, err := store.LoadScheduler(context.Background())
	if err != nil {
		return scheduler.TaskState{}, false, err
	}
	for _, state := range states {
		if state.Name == taskID {
			return state, true, nil
		}
	}
	return scheduler.TaskState{}, false, nil
}

func schedulerTaskApplicable(configuration *config.ServerConfig, taskID string) bool {
	if configuration == nil {
		return false
	}
	_, exists := configuration.Server.Schedule.Tasks[taskID]
	if !exists {
		return false
	}
	switch taskID {
	case "geoip_update":
		return true
	case "blocklist_update":
		return configuration.Server.Security.Blocklists.Enabled
	case "tor_health":
		binary := strings.TrimSpace(configuration.Server.Tor.Binary)
		if binary == "" {
			binary = "tor"
		}
		_, err := exec.LookPath(binary)
		return err == nil
	case "i2p_health":
		return configuration.Server.I2P.Enabled != nil && *configuration.Server.I2P.Enabled && i2pProviderAvailable(configuration)
	default:
		return true
	}
}

func blocklistTaskScheduled(configuration *config.ServerConfig, setting config.SchedulerTaskConfig) bool {
	return configuration != nil && configuration.Server.Security.Blocklists.Enabled &&
		configuration.Server.Security.Blocklists.AutoUpdate && setting.IsEnabled(defaultSchedulerEnabled("blocklist_update"))
}

func i2pProviderAvailable(configuration *config.ServerConfig) bool {
	binary := strings.TrimSpace(configuration.Server.I2P.Binary)
	if binary == "" {
		binary = "i2pd"
	}
	if _, err := exec.LookPath(binary); err == nil {
		return true
	}
	address := strings.TrimSpace(configuration.Server.I2P.SAMAddress)
	if address == "" {
		address = "127.0.0.1:7656"
	}
	connection, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return false
	}
	_ = connection.Close()
	return true
}

func defaultSchedulerEnabled(taskID string) bool {
	return taskID != "backup_hourly"
}

func criticalSchedulerTask(taskID string) bool {
	switch taskID {
	case "ssl_renewal", "security_cleanup", "keyserver_retry", "token_cleanup", "ip_block_cleanup", "log_rotation", "healthcheck_self", "health_probe", "tor_health", "i2p_health":
		return true
	default:
		return false
	}
}

func validSchedulerTaskID(value string) bool {
	if value == "" || len(value) > 80 {
		return false
	}
	for _, char := range value {
		if char != '_' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func formatSchedulerTimestamp(value time.Time) string {
	if value.IsZero() {
		return "-"
	}
	return i18n.FormatTimeInZone(value, activeServerLanguage, i18n.ConfiguredServerTimezone())
}

func parseRetryDelay(value string) time.Duration {
	delay, err := units.ParseDuration(value, "")
	if err != nil || delay <= 0 {
		return 5 * time.Minute
	}
	return delay
}

func defaultString(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func schedulerBoolPointer(value bool) *bool { return &value }

func writeSchedulerTaskEnabled(taskID string, enabled bool) error {
	return config.SaveSchedulerTaskEnabled(taskID, enabled)
}

func applySchedulerConfiguration(instance *scheduler.Scheduler, configuration *config.ServerConfig, runners ...map[string]func() error) {
	if instance == nil || configuration == nil {
		return
	}
	catchUpWindow, err := units.ParseDuration(configuration.Server.Schedule.CatchUpWindow, "")
	if err != nil || catchUpWindow <= 0 {
		catchUpWindow = time.Hour
	}
	instance.Configure(configuration.Server.Schedule.Timezone, catchUpWindow)
	registered := make(map[string]bool)
	for _, task := range instance.GetTasks() {
		registered[task.Name] = true
		if modeBoundSchedulerTask(task.Name) && !schedulerTaskApplicable(configuration, task.Name) {
			instance.RemoveTask(task.Name)
			continue
		}
		setting, exists := configuration.Server.Schedule.Tasks[task.Name]
		if !exists {
			continue
		}
		delay := parseRetryDelay(setting.RetryDelay)
		enabled := setting.IsEnabled(defaultSchedulerEnabled(task.Name))
		if task.Name == "blocklist_update" {
			enabled = blocklistTaskScheduled(configuration, setting)
		}
		if criticalSchedulerTask(task.Name) {
			enabled = true
		}
		if err := instance.UpdateTask(task.Name, setting.Schedule, enabled, setting.RetryEnabled(false), delay); err != nil {
			log.Printf("WARN scheduler configuration reload failed task=%s", task.Name)
		}
		timeout, timeoutErr := units.ParseDuration(setting.Timeout, "")
		if timeoutErr != nil || timeout <= 0 {
			timeout = time.Hour
		}
		instance.SetTaskTimeout(task.Name, timeout)
	}
	if len(runners) > 0 {
		for _, name := range []string{"geoip_update", "blocklist_update", "ip_block_cleanup", "tor_health", "i2p_health"} {
			runner, hasRunner := runners[0][name]
			if registered[name] || !schedulerTaskApplicable(configuration, name) || !hasRunner {
				continue
			}
			setting := configuration.Server.Schedule.Tasks[name]
			enabled := setting.IsEnabled(defaultSchedulerEnabled(name))
			if name == "blocklist_update" {
				enabled = blocklistTaskScheduled(configuration, setting)
			}
			instance.AddScheduledTask(name, setting.Schedule, enabled, runner)
			instance.SetRetry(name, setting.RetryEnabled(false), parseRetryDelay(setting.RetryDelay))
			timeout, timeoutErr := units.ParseDuration(setting.Timeout, "")
			if timeoutErr != nil || timeout <= 0 {
				timeout = time.Hour
			}
			instance.SetTaskTimeout(name, timeout)
		}
	}
}

func modeBoundSchedulerTask(name string) bool {
	switch name {
	case "geoip_update", "blocklist_update", "tor_health", "i2p_health":
		return true
	default:
		return false
	}
}

func schedulerSettingsChanged(previous, next *config.ServerConfig) bool {
	if previous == nil || next == nil {
		return previous != next
	}
	return !reflect.DeepEqual(previous.Server.Schedule, next.Server.Schedule) ||
		!reflect.DeepEqual(previous.Server.Security.Blocklists, next.Server.Security.Blocklists) ||
		!reflect.DeepEqual(previous.Server.Tor, next.Server.Tor) ||
		!reflect.DeepEqual(previous.Server.I2P, next.Server.I2P)
}
