package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
)

func TestAppendBackupAuditEventRequiresDetailsForEachEvent(t *testing.T) {
	originalWriter := auditWriter
	auditWriter = nil
	t.Cleanup(func() { auditWriter = originalWriter })
	originalAppender := appendBackupMaintenanceAudit
	appendBackupMaintenanceAudit = func(_ *config.ServerConfig, _ auditlog.Event) error { return nil }
	t.Cleanup(func() { appendBackupMaintenanceAudit = originalAppender })

	for eventName, required := range requiredBackupAuditDetails {
		details := make(map[string]any, len(required))
		for _, key := range required {
			details[key] = "present"
		}
		if err := appendBackupAuditEvent(&config.ServerConfig{}, eventName, "cli", "info", "success", details); err != nil {
			t.Errorf("appendBackupAuditEvent(%q) error = %v", eventName, err)
		}
	}
	if err := appendBackupAuditEvent(&config.ServerConfig{}, "backup.unknown", "cli", "info", "success", map[string]any{}); err == nil {
		t.Fatal("unknown backup event was accepted")
	}
	if err := appendBackupAuditEvent(&config.ServerConfig{}, "backup.created", "cli", "info", "success", map[string]any{"filename": "backup.tar.gz"}); err == nil {
		t.Fatal("backup.created without the required details was accepted")
	}
}

func TestAppendBackupAuditEventUsesActiveWriterAndSanitizesDetails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(path, auditlog.AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatalf("open audit writer: %v", err)
	}
	originalWriter := auditWriter
	auditWriter = writer
	t.Cleanup(func() {
		auditWriter = originalWriter
		_ = writer.Close()
	})

	if err := appendBackupAuditEvent(nil, "backup.failed", "scheduler", "error", "failure", map[string]any{
		"error_message": "archive creation failed",
		"password":      "private-value",
	}); err != nil {
		t.Fatalf("append backup audit event: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close audit writer: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if strings.Contains(string(data), "private-value") || !strings.Contains(string(data), `"password":"[redacted]"`) {
		t.Fatalf("sensitive backup audit detail was not redacted: %s", data)
	}
	var event auditlog.Event
	if err := json.Unmarshal(bytes.TrimSpace(data), &event); err != nil {
		t.Fatalf("decode backup audit event: %v", err)
	}
	if event.Event != "backup.failed" || event.Category != "backup" || event.Source != "scheduler" || event.Result != "failure" {
		t.Fatalf("backup audit event metadata = %+v", event)
	}
}

func TestAppendBackupAuditEventReturnsDirectAppenderFailure(t *testing.T) {
	originalWriter := auditWriter
	auditWriter = nil
	t.Cleanup(func() { auditWriter = originalWriter })
	wantErr := errors.New("audit disk unavailable")
	originalAppender := appendBackupMaintenanceAudit
	appendBackupMaintenanceAudit = func(_ *config.ServerConfig, _ auditlog.Event) error { return wantErr }
	t.Cleanup(func() { appendBackupMaintenanceAudit = originalAppender })

	err := appendBackupAuditEvent(&config.ServerConfig{}, "backup.restored", "cli", "info", "success", map[string]any{"filename": "backup.tar.gz"})
	if !errors.Is(err, wantErr) {
		t.Fatalf("appendBackupAuditEvent() error = %v, want %v", err, wantErr)
	}
}
