package app

import (
	"fmt"
	"strings"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
)

var requiredBackupAuditDetails = map[string][]string{
	"backup.created":             {"filename", "size_bytes", "encrypted", "verification_status"},
	"backup.restored":            {"filename"},
	"backup.deleted":             {"filename"},
	"backup.failed":              {"error_message"},
	"backup.retention_cleanup":   {"deleted_files", "reason", "remaining_count"},
	"backup.verification_failed": {"filename", "check_failed"},
	"backup.daily_updated":       {"filename", "changes_since_last"},
	"backup.skipped_disk_full":   {"free_space_bytes", "disk_usage_percent", "threshold_percent"},
}

var appendBackupMaintenanceAudit = appendMaintenanceAudit

func appendBackupAuditEvent(configuration *config.ServerConfig, eventName, source, severity, result string, details map[string]any) error {
	required, known := requiredBackupAuditDetails[eventName]
	if !known {
		return fmt.Errorf("unknown backup audit event %q", eventName)
	}
	if strings.TrimSpace(source) == "" {
		return fmt.Errorf("backup audit event %q requires a source", eventName)
	}
	if result != "success" && result != "failure" {
		return fmt.Errorf("backup audit event %q has invalid result %q", eventName, result)
	}
	for _, key := range required {
		if value, exists := details[key]; !exists || value == nil {
			return fmt.Errorf("backup audit event %q requires detail %q", eventName, key)
		}
	}

	event := auditlog.SanitizeEvent(auditlog.Event{
		Event: eventName, Category: "backup", Severity: severity,
		Actor: auditlog.Actor{Type: "system"}, Details: details,
		Source: source, Result: result,
	})
	if auditWriter != nil {
		_, err := appendAuditEvent(event)
		return err
	}
	if configuration == nil {
		return fmt.Errorf("configuration is required to append backup audit event %q", eventName)
	}
	return appendBackupMaintenanceAudit(configuration, event)
}
