package app

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/scheduler"
	database "github.com/apimgr/jokes/src/server/store"
)

func TestSchedulerMaintenanceHelpers(t *testing.T) {
	for _, test := range []struct {
		id    string
		valid bool
	}{
		{id: "backup_daily", valid: true},
		{id: "task_09", valid: true},
		{id: "", valid: false},
		{id: "UPPER", valid: false},
		{id: "bad-id", valid: false},
		{id: string(make([]byte, 81)), valid: false},
	} {
		if got := validSchedulerTaskID(test.id); got != test.valid {
			t.Errorf("validSchedulerTaskID(%q) = %t, want %t", test.id, got, test.valid)
		}
	}

	if defaultSchedulerEnabled("backup_hourly") || !defaultSchedulerEnabled("backup_daily") {
		t.Fatal("default scheduler enabled state is incorrect")
	}
	for _, id := range []string{"ssl_renewal", "security_cleanup", "keyserver_retry", "token_cleanup", "ip_block_cleanup", "log_rotation", "healthcheck_self", "tor_health", "i2p_health"} {
		if !criticalSchedulerTask(id) {
			t.Errorf("criticalSchedulerTask(%q) = false", id)
		}
	}
	if criticalSchedulerTask("backup_daily") {
		t.Fatal("backup_daily should be operator controllable")
	}
	if got := parseRetryDelay("2m"); got != 2*time.Minute {
		t.Fatalf("parseRetryDelay() = %s, want 2m", got)
	}
	for _, invalid := range []string{"", "invalid", "0s", "-1m"} {
		if got := parseRetryDelay(invalid); got != 5*time.Minute {
			t.Errorf("parseRetryDelay(%q) = %s, want default 5m", invalid, got)
		}
	}
	if got := formatSchedulerTimestamp(time.Time{}); got != "-" {
		t.Errorf("zero timestamp = %q, want dash", got)
	}
	if got := defaultString("", "pending"); got != "pending" {
		t.Errorf("defaultString() = %q, want fallback", got)
	}
	if got := defaultString("running", "pending"); got != "running" {
		t.Errorf("defaultString() = %q, want value", got)
	}
}

func TestFormatSchedulerTimestampUsesLocaleAndConfiguredTimezone(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "de"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	t.Setenv("TZ", "UTC")
	got := formatSchedulerTimestamp(time.Date(2024, time.December, 31, 14, 30, 0, 0, time.UTC))
	if got != "31.12.2024 14:30" {
		t.Fatalf("formatSchedulerTimestamp() = %q, want localized date and time", got)
	}
}

func TestSchedulerTaskApplicabilityAndReload(t *testing.T) {
	task := config.SchedulerTaskConfig{Schedule: "@every 1h"}
	configuration := &config.ServerConfig{Server: config.ServerSettings{
		Schedule: config.ScheduleConfig{Timezone: "UTC", CatchUpWindow: "1h", Tasks: map[string]config.SchedulerTaskConfig{"backup_daily": task}},
	}}
	if !schedulerTaskApplicable(configuration, "backup_daily") {
		t.Fatal("configured task is not applicable")
	}
	if schedulerTaskApplicable(configuration, "unknown") || schedulerTaskApplicable(nil, "backup_daily") {
		t.Fatal("unknown task or nil configuration was applicable")
	}
	configuration.Server.Schedule.Tasks = map[string]config.SchedulerTaskConfig{
		"backup_daily":     {Schedule: "@every 1h"},
		"geoip_update":     {Schedule: "@every 1h"},
		"blocklist_update": {Schedule: "@every 1h"},
		"tor_health":       {Schedule: "@every 1h"},
		"i2p_health":       {Schedule: "@every 1h"},
	}
	configuration.Server.Tor.Binary = "jokes-missing-tor-binary"
	configuration.Server.I2P.SAMAddress = "127.0.0.1:1"
	if !schedulerTaskApplicable(configuration, "geoip_update") {
		t.Fatal("GeoIP refresh task was not applicable")
	}
	for _, id := range []string{"blocklist_update", "tor_health", "i2p_health"} {
		if schedulerTaskApplicable(configuration, id) {
			t.Errorf("inactive task %q was applicable", id)
		}
	}
	configuration.Server.Security.Blocklists.Enabled = true
	if !schedulerTaskApplicable(configuration, "blocklist_update") {
		t.Fatal("manual blocklist refresh was unavailable while auto_update was false")
	}
	if blocklistTaskScheduled(configuration, configuration.Server.Schedule.Tasks["blocklist_update"]) {
		t.Fatal("blocklist task remained scheduled while auto_update was false")
	}
	configuration.Server.Security.Blocklists.AutoUpdate = true
	if !schedulerTaskApplicable(configuration, "geoip_update") || !schedulerTaskApplicable(configuration, "blocklist_update") {
		t.Fatal("enabled GeoIP or blocklist task was not applicable")
	}
	if !blocklistTaskScheduled(configuration, configuration.Server.Schedule.Tasks["blocklist_update"]) {
		t.Fatal("blocklist task was not scheduled while auto_update was true")
	}
	configuration.Server.I2P.Enabled = schedulerBoolPointer(true)
	if schedulerTaskApplicable(configuration, "i2p_health") {
		t.Fatal("I2P without an available provider was applicable")
	}

	instance := scheduler.New()
	instance.AddScheduledTask("backup_daily", "@every 30m", true, func() error { return nil })
	configuration.Server.Schedule.Tasks["backup_daily"] = config.SchedulerTaskConfig{
		Schedule: "@every 2h", Enabled: schedulerBoolPointer(false), RetryOnFail: schedulerBoolPointer(true), RetryDelay: "3m",
	}
	applySchedulerConfiguration(instance, configuration)
	var current scheduler.Task
	for _, candidate := range instance.GetTasks() {
		if candidate.Name == "backup_daily" {
			current = candidate
		}
	}
	if current.Name == "" || current.Schedule != "@every 2h" || current.Enabled || !current.RetryOnFail || current.RetryDelay != 3*time.Minute {
		t.Fatalf("reloaded task = %+v", current)
	}
	if !schedulerSettingsChanged(nil, configuration) {
		t.Fatal("nil to configured scheduler settings was not detected")
	}
	unchanged := *configuration
	if schedulerSettingsChanged(configuration, &unchanged) {
		t.Fatal("identical scheduler settings were reported changed")
	}
	unchanged.Server.Schedule.Tasks = map[string]config.SchedulerTaskConfig{"backup_daily": {Schedule: "@every 3h"}}
	if !schedulerSettingsChanged(configuration, &unchanged) {
		t.Fatal("changed scheduler settings were not detected")
	}
}

func TestSchedulerMaintenanceViewsAndEnablePersistence(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	root := t.TempDir()
	t.Setenv("CONFIG_DIR", filepath.Join(root, "config"))
	store, err := database.OpenSQLite(filepath.Join(root, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	configuration := &config.ServerConfig{Server: config.ServerSettings{Schedule: config.ScheduleConfig{Tasks: map[string]config.SchedulerTaskConfig{
		"backup_daily": {Schedule: "0 2 * * *"},
	}}}}
	state := scheduler.TaskState{Name: "backup_daily", Schedule: "0 1 * * *", Enabled: false, Status: "success", RunCount: 2, FailCount: 1}
	if err := store.SaveSchedulerTask(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	runAt := time.Date(2026, 11, 27, 2, 0, 0, 0, time.UTC)
	if err := store.SaveSchedulerRun(context.Background(), scheduler.RunRecord{TaskName: state.Name, StartedAt: runAt, FinishedAt: runAt.Add(time.Second), Status: "success"}); err != nil {
		t.Fatal(err)
	}
	if output := captureStdout(t, func() { listSchedulerTasks(configuration, store) }); !strings.Contains(output, "backup_daily\ttrue\t0 2 * * *") {
		t.Fatalf("scheduler list output omitted task state: %s", output)
	}
	if output := captureStdout(t, func() { showSchedulerTask(configuration, store, state.Name) }); !strings.Contains(output, serverT("scheduler.schedule")+": 0 2 * * *") || !strings.Contains(output, serverT("scheduler.enabled")+": true") || !strings.Contains(output, serverT("scheduler.runs")+": 2") || !strings.Contains(output, serverT("scheduler.history_header")) {
		t.Fatalf("scheduler show output omitted state or history: %s", output)
	}
	setSchedulerTaskEnabled(configuration, store, state.Name, false)
	updated, found, err := loadSchedulerTaskState(store, state.Name)
	if err != nil || !found || updated.Enabled || !updated.NextRun.IsZero() {
		t.Fatalf("disabled scheduler state = %+v, found=%t, err=%v", updated, found, err)
	}
	if enabled, err := os.ReadFile(filepath.Join(root, "config", "server.yml")); err != nil || !strings.Contains(string(enabled), "enabled: false") {
		t.Fatalf("disabled configuration = %q, %v", enabled, err)
	}
	setSchedulerTaskEnabled(configuration, store, state.Name, true)
	updated, found, err = loadSchedulerTaskState(store, state.Name)
	if err != nil || !found || !updated.Enabled || updated.NextRun.IsZero() {
		t.Fatalf("enabled scheduler state = %+v, found=%t, err=%v", updated, found, err)
	}
}

func TestSchedulerModeBoundTaskReload(t *testing.T) {
	root := t.TempDir()
	store, err := database.OpenSQLite(filepath.Join(root, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	configuration := &config.ServerConfig{Server: config.ServerSettings{Schedule: config.ScheduleConfig{Timezone: "UTC", CatchUpWindow: "1h", Tasks: map[string]config.SchedulerTaskConfig{
		"geoip_update": {Schedule: "@every 1h"},
	}}}}
	instance := scheduler.New()
	runners := map[string]func() error{"geoip_update": func() error { return nil }}
	applySchedulerConfiguration(instance, configuration, runners)
	if tasks := instance.GetTasks(); len(tasks) != 1 || tasks[0].Name != "geoip_update" {
		t.Fatalf("always-active GeoIP task was not registered: %+v", tasks)
	}
}

type testSSLRenewalManager struct {
	err    error
	expiry time.Time
	ok     bool
}

func (manager testSSLRenewalManager) RenewIfNeeded(context.Context, []string) error {
	return manager.err
}
func (manager testSSLRenewalManager) CertificateExpiry([]string) (time.Time, bool) {
	return manager.expiry, manager.ok
}

func TestRunSSLRenewalNotifiesWithExpiryAndNextRetry(t *testing.T) {
	expectedErr := errors.New("certificate renewal failed")
	manager := testSSLRenewalManager{err: expectedErr, expiry: time.Now().UTC().Add(36 * time.Hour), ok: true}
	configuration := &config.ServerConfig{}
	configuration.Server.FQDN = "jokes.example"
	configuration.Server.Schedule.Timezone = "UTC"
	var notified bool
	err := runSSLRenewal(context.Background(), manager, nil, configuration, "0 3 * * *", []string{"jokes.example"}, func(event, subject, body, severity string, details map[string]any) {
		notified = true
		if event != "ssl.renewal_failed" || severity != "critical" || body != expectedErr.Error() {
			t.Fatalf("notification = event %q severity %q body %q", event, severity, body)
		}
		for key, want := range map[string]string{
			"fqdn": "jokes.example", "error": expectedErr.Error(), "expires_in": "2",
			"expiry_date": manager.expiry.UTC().Format(time.RFC3339),
		} {
			if got, ok := details[key].(string); !ok || got != want {
				t.Errorf("notification detail %q = %#v, want %q", key, details[key], want)
			}
		}
		if got, ok := details["next_retry"].(string); !ok || got == "" || got == "not available" {
			t.Errorf("next_retry = %#v, want a scheduled timestamp", details["next_retry"])
		}
	})
	if !errors.Is(err, expectedErr) {
		t.Fatalf("runSSLRenewal() error = %v, want %v", err, expectedErr)
	}
	if !notified {
		t.Fatal("failed renewal did not notify the operator")
	}
}

func TestSSLNotificationDomainFallsBackToConfiguredCertificateDomain(t *testing.T) {
	configuration := &config.ServerConfig{}
	if got := sslNotificationDomain(configuration, []string{"", " cert.example "}); got != "cert.example" {
		t.Fatalf("sslNotificationDomain() = %q, want cert.example", got)
	}
	configuration.Server.FQDN = "primary.example"
	if got := sslNotificationDomain(configuration, []string{"cert.example"}); got != "cert.example" {
		t.Fatalf("sslNotificationDomain() = %q, want cert.example", got)
	}
	if got := sslNotificationDomain(configuration, nil); got != "primary.example" {
		t.Fatalf("sslNotificationDomain() = %q, want primary.example", got)
	}
}

func TestStandaloneSchedulerDatabaseAndLocalMaintenanceRunners(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	logDir := filepath.Join(root, "logs")
	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("LOG_DIR", logDir)
	store, err := database.OpenSQLite(filepath.Join(root, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	configuration := config.DefaultConfig()
	configuration.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	configuration.Server.Tokens.IdlePurgeDays = 30
	configuration.Server.Schedule.Tasks = map[string]config.SchedulerTaskConfig{
		"database_check":   {Schedule: "@every 1h"},
		"healthcheck_self": {Schedule: "@every 1h"},
		"security_cleanup": {Schedule: "@every 1h"},
		"token_cleanup":    {Schedule: "@every 1h"},
		"keyserver_retry":  {Schedule: "@every 1h"},
		"log_rotation":     {Schedule: "@every 1h"},
		"ssl_renewal":      {Schedule: "@every 1h"},
	}
	for _, id := range []string{"database_check", "healthcheck_self", "security_cleanup", "token_cleanup", "keyserver_retry", "log_rotation", "ssl_renewal"} {
		runner, err := standaloneSchedulerTask(configuration, store, id)
		if err != nil {
			t.Fatalf("standaloneSchedulerTask(%q) error = %v", id, err)
		}
		if err := runner(); err != nil {
			t.Errorf("standalone runner %q error = %v", id, err)
		}
	}
	if _, err := standaloneSchedulerTask(configuration, store, "missing"); err == nil {
		t.Fatal("unknown task received a standalone runner")
	}
}
