package email

import (
	"strings"
	"testing"
)

func TestEmbeddedDefaultTemplates(t *testing.T) {
	names := []string{
		"backup_complete", "backup_failed", "contact_submission", "database_error", "database_recovered", "disk_low",
		"maintenance_entered", "maintenance_recovered",
		"scheduler_error", "security_alert", "security_report_ack", "security_report_received",
		"security_report_status", "shutdown", "ssl_expiring", "ssl_renewal_failed", "ssl_renewed",
		"self_healing_exhausted", "startup", "test", "update_available", "update_failed", "update_installed", "update_staged",
	}
	for _, name := range names {
		contents, err := Read(name)
		if err != nil {
			t.Errorf("Read(%q) error = %v", name, err)
			continue
		}
		if !strings.HasPrefix(string(contents), "Subject:") || !strings.Contains(string(contents), "\n---\n") {
			t.Errorf("template %q is missing the subject header or separator", name)
		}
	}
}

func TestReadRejectsInvalidTemplateName(t *testing.T) {
	for _, name := range []string{"", ".", "..", "../secret", "missing"} {
		if _, err := Read(name); err == nil {
			t.Errorf("Read(%q) unexpectedly succeeded", name)
		}
	}
}
