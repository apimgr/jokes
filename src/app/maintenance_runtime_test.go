package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/go-chi/chi/v5"
)

func setMaintenanceTestDirectories(t *testing.T, root string) {
	t.Helper()
	t.Setenv("DATA_DIR", filepath.Join(root, "data"))
	t.Setenv("LOG_DIR", filepath.Join(root, "logs"))
	t.Setenv("BACKUP_DIR", filepath.Join(root, "backups"))
	t.Cleanup(func() {
		server.SetHealthOperationalState("", false, nil)
		server.SetHealthChecks("ok", "ok", "ok", "ok")
	})
}

func maintenanceTestConfig(maxAttempts int) config.MaintenanceConfig {
	return config.MaintenanceConfig{
		SelfHealing: config.SelfHealingConfig{RetryInterval: "1s", MaxAttempts: maxAttempts},
		Cleanup:     config.MaintenanceCleanupConfig{DiskThreshold: 100, LogRetentionDays: 7},
	}
}

func TestMaintenanceRuntimeChecksWritesAndReportsMaintenance(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	configuration := maintenanceTestConfig(0)
	runtime := newMaintenanceRuntime(nil, configuration, func() bool { return false })
	if err := runtime.Check(context.Background()); err != nil {
		t.Fatalf("healthy check returned error: %v", err)
	}
	for _, directory := range []string{filepath.Join(root, "data"), filepath.Join(root, "logs"), filepath.Join(root, "backups")} {
		if _, err := os.Stat(directory); err != nil {
			t.Errorf("write probe did not create directory %q: %v", directory, err)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "logs")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "logs"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Check(context.Background()); err == nil {
		t.Fatal("failed write probe returned no error")
	}
	health := server.HealthSnapshot()
	if health.Status != "maintenance" || health.Maintenance == nil || health.Maintenance.Reason != "file_write" || !health.Maintenance.SelfHealing.Enabled {
		t.Fatalf("failed write probe health = %+v", health)
	}
	if !strings.Contains(health.Maintenance.Message, "ownership and permissions") {
		t.Errorf("file-write guidance = %q", health.Maintenance.Message)
	}
}

func TestMaintenanceRuntimeMarksDatabaseFailureForRecovery(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	runtime := newMaintenanceRuntime(database.NewUnavailableStore(), maintenanceTestConfig(0), func() bool { return false })
	marked := false
	runtime.SetDatabaseFailure(func() { marked = true })
	if err := runtime.Check(context.Background()); err == nil {
		t.Fatal("unavailable database passed critical-system check")
	}
	if !marked {
		t.Fatal("database failure did not invoke the recovery transition")
	}
	health := server.HealthSnapshot()
	if health.Status != "maintenance" || health.Maintenance == nil || health.Maintenance.Reason != "database_connection" || health.Checks.Database != "error" {
		t.Fatalf("database failure health = %+v", health)
	}
}

func TestDatabaseInitializationFailureKeepsListenerAvailableAndRecovers(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	installMaintenanceTestAuditWriter(t, filepath.Join(root, "maintenance-audit.log"))
	if err := os.WriteFile(filepath.Join(root, "not-a-directory"), []byte("file"), 0o600); err != nil {
		t.Fatalf("create invalid database parent: %v", err)
	}
	if _, err := database.OpenSQLite(filepath.Join(root, "not-a-directory", "server.db"), database.PoolConfig{}); err == nil {
		t.Fatal("database open unexpectedly succeeded with a file as its parent")
	}
	store := database.NewUnavailableStore()
	t.Cleanup(func() { _ = store.Close() })
	if _, err := prepareDatabaseRuntime(context.Background(), database.NewUnavailableStore(), store, &config.ServerConfig{}, false, "test"); err == nil {
		t.Fatal("database schema initialization unexpectedly succeeded without a database")
	}

	runtime := newMaintenanceRuntime(store, maintenanceTestConfig(0), func() bool { return false })
	server.SetHealthDatasets(map[string]string{
		"data_jokes": "ok", "geoip_country": "ok", "geoip_city_ipv4": "ok",
		"geoip_city_ipv6": "ok", "geoip_asn": "ok", "blocklist_firehol_level1": "ok", "cve_nvd": "ok",
	})
	server.SetHealthChecks("error", "ok", "ok", "ok")
	runtime.activate("database_connection", maintenanceGuidance("database_connection"))
	runtime.SetDatabaseRecovery(func(ctx context.Context) error {
		candidate, err := database.OpenSQLite(filepath.Join(root, "recovered", "server.db"), database.PoolConfig{})
		if err != nil {
			return err
		}
		if err := candidate.EnsureSchema(ctx); err != nil {
			_ = candidate.Close()
			return err
		}
		return store.Install(candidate)
	})

	mux := chi.NewRouter()
	mux.Get("/server/healthz", server.ContextHandler(server.ServeHealth))
	mux.Post("/work", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("open test listener: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, &config.ServerConfig{}, []*http.Server{{Handler: maintenanceModeMiddleware()(mux)}}, nil, func(address string) { ready <- address }, nil, listener)
	}()
	address := <-ready
	client := &http.Client{Timeout: 2 * time.Second}
	for _, test := range []struct {
		path   string
		method string
		want   int
	}{{path: "/server/healthz", method: http.MethodGet, want: http.StatusServiceUnavailable}, {path: "/work", method: http.MethodPost, want: http.StatusServiceUnavailable}} {
		request, requestErr := http.NewRequest(test.method, "http://"+address+test.path, nil)
		if requestErr != nil {
			t.Fatalf("build request %s %s while database unavailable: %v", test.method, test.path, requestErr)
		}
		response, requestErr := client.Do(request)
		if requestErr != nil {
			t.Fatalf("request %s %s while database unavailable: %v", test.method, test.path, requestErr)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("read response %s: %v", test.path, readErr)
		}
		if response.StatusCode != test.want {
			t.Errorf("%s %s status = %d, want %d", test.method, test.path, response.StatusCode, test.want)
		}
		if test.path == "/server/healthz" && !strings.Contains(strings.ToLower(string(body)), "maintenance") {
			t.Errorf("health response does not expose maintenance state: %s", body)
		}
	}

	runtime.attempt(context.Background())
	if health := server.HealthSnapshot(); health.Status == "maintenance" || health.Maintenance != nil {
		t.Fatalf("database recovery left server in maintenance: %+v", health)
	}
	if err := store.Read(context.Background(), func(context.Context, *sql.DB) error { return nil }); err != nil {
		t.Fatalf("recovered store is not available: %v", err)
	}
	response, requestErr := client.Get("http://" + address + "/server/healthz")
	if requestErr != nil {
		t.Fatalf("request health after database recovery: %v", requestErr)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Errorf("health after recovery status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("stop test listener: %v", err)
	}
}

func TestMaintenanceGuidanceCoversCriticalFailures(t *testing.T) {
	for reason, want := range map[string]string{
		"database_connection":  "network reachability",
		"disk_full":            "retention policy",
		"file_write":           "read-only",
		"operator_maintenance": "server logs",
	} {
		if guidance := maintenanceGuidance(reason); !strings.Contains(guidance, want) {
			t.Errorf("maintenanceGuidance(%q) = %q, want %q", reason, guidance, want)
		}
	}
}

func TestMaintenanceRuntimeExhaustionAndRecovery(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	installMaintenanceTestAuditWriter(t, filepath.Join(root, "maintenance-audit.log"))
	logPath := filepath.Join(root, "logs")
	if err := os.WriteFile(logPath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime := newMaintenanceRuntime(nil, maintenanceTestConfig(1), func() bool { return false })
	runtime.activate("file_write", "A required directory cannot be written")
	runtime.attempt(context.Background())
	health := server.HealthSnapshot()
	if health.Status != "maintenance" || health.Maintenance == nil || health.Maintenance.SelfHealing.Enabled || !health.Maintenance.SelfHealing.Exhausted || health.Maintenance.SelfHealing.Attempts != 1 || health.Maintenance.SelfHealing.NextAttempt != nil {
		t.Fatalf("exhausted maintenance health = %+v", health)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.exhausted = false
	runtime.mu.Unlock()
	runtime.attempt(context.Background())
	if health := server.HealthSnapshot(); health.Status == "maintenance" || health.Maintenance != nil {
		t.Fatalf("recovered health still reports maintenance: %+v", health)
	}
}

func TestMaintenanceRuntimeWritesAuditLifecycleEvents(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	logPath := filepath.Join(root, "logs")
	if err := os.WriteFile(logPath, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(root, "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatalf("open test audit log: %v", err)
	}
	previousWriter := auditWriter
	previousConfig := runtimeConfig.Swap(&config.ServerConfig{})
	auditWriter = writer
	t.Cleanup(func() {
		auditWriter = previousWriter
		runtimeConfig.Store(previousConfig)
		_ = writer.Close()
	})
	runtime := newMaintenanceRuntime(nil, maintenanceTestConfig(1), func() bool { return false })
	runtime.activate("file_write", "A required directory cannot be written")
	runtime.attempt(context.Background())
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logPath, 0o700); err != nil {
		t.Fatal(err)
	}
	runtime.mu.Lock()
	runtime.exhausted = false
	runtime.mu.Unlock()
	runtime.attempt(context.Background())
	if err := writer.Close(); err != nil {
		t.Fatalf("close test audit log: %v", err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read test audit log: %v", err)
	}
	var events []struct {
		Event string `json:"event"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		var event struct {
			Event string `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode audit event: %v", err)
		}
		events = append(events, event)
	}
	want := []string{"server.maintenance_entered", "server.self_healing_exhausted", "server.maintenance_exited"}
	if len(events) != len(want) {
		t.Fatalf("audit events = %#v, want %#v", events, want)
	}
	for index, event := range events {
		if event.Event != want[index] {
			t.Errorf("audit event[%d] = %q, want %q", index, event.Event, want[index])
		}
	}
}

func TestMaintenanceRuntimeKeepsOperatorMaintenanceAfterChecksPass(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	runtime := newMaintenanceRuntime(nil, maintenanceTestConfig(3), func() bool { return true })
	runtime.activate("operator_maintenance", "Scheduled maintenance is active")
	runtime.attempt(context.Background())
	health := server.HealthSnapshot()
	if health.Status != "maintenance" || health.Maintenance == nil || health.Maintenance.SelfHealing.Attempts != 1 || health.Maintenance.SelfHealing.NextAttempt == nil {
		t.Fatalf("operator maintenance after successful checks = %+v", health)
	}
}

func TestDatabaseRecoveryInitializationErrorCannotClearMaintenance(t *testing.T) {
	root := t.TempDir()
	setMaintenanceTestDirectories(t, root)
	runtime := newMaintenanceRuntime(nil, maintenanceTestConfig(0), func() bool { return false })
	runtime.SetDatabaseRecovery(func(context.Context) error { return errors.New("schema initialization failed") })
	runtime.activate("database_connection", maintenanceGuidance("database_connection"))
	runtime.attempt(context.Background())
	health := server.HealthSnapshot()
	if health.Status != "maintenance" || health.Maintenance == nil || health.Maintenance.Reason != "database_connection" {
		t.Fatalf("database initialization error cleared maintenance: %+v", health)
	}
}

func TestRemoveExpiredFilesHonorsCutoffAndContext(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "nested")
	if err := os.Mkdir(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(nested, "expired.log")
	newFile := filepath.Join(root, "current.log")
	for _, name := range []string{oldFile, newFile} {
		if err := os.WriteFile(name, []byte("log"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	if err := removeExpiredFiles(context.Background(), root, cutoff, func(string) bool { return true }); err != nil {
		t.Fatalf("removeExpiredFiles() error = %v", err)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Errorf("expired file remains or returned unexpected stat error: %v", err)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Errorf("recent file was removed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := removeExpiredFiles(ctx, root, cutoff, func(string) bool { return true }); !errors.Is(err, context.Canceled) {
		t.Errorf("removeExpiredFiles() with canceled context error = %v, want context canceled", err)
	}
}

func TestApplyMaintenanceBackupRetentionAcceptsEmptyBackupDirectory(t *testing.T) {
	directory := t.TempDir()
	configuration := &config.ServerConfig{Server: config.ServerSettings{Backup: config.BackupConfig{Retention: config.BackupRetentionConfig{MaxBackups: 1}}}}
	if err := applyMaintenanceBackupRetention(configuration, directory); err != nil {
		t.Fatalf("applyMaintenanceBackupRetention() error = %v", err)
	}
}
