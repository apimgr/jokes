package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
)

func installMaintenanceTestAuditWriter(t *testing.T, path string) {
	t.Helper()
	writer, err := auditlog.Open(path, auditlog.AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := runtimeConfig.Swap(&config.ServerConfig{})
	auditWriter = writer
	t.Cleanup(func() {
		auditWriter = previousWriter
		runtimeConfig.Store(previousConfig)
		_ = writer.Close()
	})
}

func TestMaintenanceRecoverySurvivesRestartAndDeduplicatesAuditEvent(t *testing.T) {
	root := t.TempDir()
	for key, value := range map[string]string{
		"DATA_DIR":   filepath.Join(root, "data"),
		"LOG_DIR":    filepath.Join(root, "logs"),
		"BACKUP_DIR": filepath.Join(root, "backups"),
	} {
		previous, existed := os.LookupEnv(key)
		if err := os.Setenv(key, value); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if existed {
				_ = os.Setenv(key, previous)
			} else {
				_ = os.Unsetenv(key)
			}
		})
		if err := os.MkdirAll(value, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	auditPath := filepath.Join(root, "logs", "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := runtimeConfig.Swap(&config.ServerConfig{})
	auditWriter = writer
	t.Cleanup(func() {
		auditWriter = previousWriter
		runtimeConfig.Store(previousConfig)
		_ = writer.Close()
	})
	settings := config.MaintenanceConfig{
		Cleanup: config.MaintenanceCleanupConfig{DiskThreshold: 100},
		Notify:  config.MaintenanceNotifyConfig{OnExit: true},
	}
	first := newMaintenanceRuntime(nil, settings, func() bool { return false })
	first.activate("file_write", maintenanceGuidance("file_write"))
	statePath := filepath.Join(root, "data", "maintenance-state.json")
	state, err := readMaintenanceEpisodeState(statePath)
	if err != nil {
		t.Fatalf("read initial maintenance state: %v", err)
	}
	info, err := os.Stat(statePath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("maintenance state mode = %v, error = %v; want 0600", info, err)
	}

	restarted := newMaintenanceRuntime(nil, settings, func() bool { return false })
	if !restarted.active || !restarted.restartedOpen || restarted.episodeID != state.EpisodeID {
		t.Fatalf("restarted runtime did not restore open episode: %+v", restarted)
	}
	restarted.recoverAfterRestart(context.Background())
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("completed state file remains or has unexpected error: %v", err)
	}
	if err := writeMaintenanceEpisodeState(statePath, state); err != nil {
		t.Fatalf("restore open state to simulate crash after audit append: %v", err)
	}
	restartedAgain := newMaintenanceRuntime(nil, settings, func() bool { return false })
	restartedAgain.recoverAfterRestart(context.Background())
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("deduplicated state file remains or has unexpected error: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		if line == "" {
			continue
		}
		var event struct {
			Event   string         `json:"event"`
			Details map[string]any `json:"details"`
		}
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event.Event == "server.maintenance_exited" {
			count++
			if event.Details["episode_id"] != state.EpisodeID || event.Details["cause"] != "operator_restart" {
				t.Errorf("maintenance exit details = %#v", event.Details)
			}
		}
	}
	if count != 1 {
		t.Fatalf("maintenance exit events = %d, want exactly one", count)
	}
}
