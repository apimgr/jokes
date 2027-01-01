package app

import (
	"strings"
	"testing"
	"time"
)

func TestResolveServerLanguagePrecedenceAndFallback(t *testing.T) {
	tests := []struct {
		name   string
		flag   string
		config string
		lcAll  string
		lang   string
		want   string
	}{
		{name: "flag overrides config and environment", flag: "fr", config: "de", lcAll: "it", want: "fr"},
		{name: "config overrides environment", config: "de", lcAll: "it", want: "de"},
		{name: "LC_ALL precedes LANG", lcAll: "it_IT.UTF-8", lang: "de", want: "it"},
		{name: "LANG regional locale", lang: "es_MX.UTF-8", want: "es"},
		{name: "auto falls through", flag: "auto", config: "auto", lang: "ar_EG.UTF-8", want: "ar"},
		{name: "unsupported falls back to English", flag: "xx", config: "de", want: "en"},
		{name: "default is English", want: "en"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := resolveServerLanguage(test.flag, test.config, test.lcAll, test.lang); got != test.want {
				t.Fatalf("resolveServerLanguage() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServerCLITranslationsFormatValuesAcrossLocales(t *testing.T) {
	previous := activeServerLanguage
	t.Cleanup(func() { activeServerLanguage = previous })
	for _, language := range []string{"en", "es", "fr", "de", "it", "ar"} {
		activeServerLanguage = language
		if got := serverUsage("%s --maintenance pgp import FILE", "jokes"); !strings.Contains(got, "jokes --maintenance pgp import FILE") || strings.Contains(got, "{command}") {
			t.Errorf("formatted usage translation for %s = %q", language, got)
		}
		if got := serverTF("usage_hint", map[string]string{"binary": "jokes"}); !strings.Contains(got, "jokes --help") || strings.Contains(got, "{binary}") {
			t.Errorf("formatted usage hint translation for %s = %q", language, got)
		}
		if got := serverT("service.help.title"); got == "" || strings.Contains(got, "server_cli.") {
			t.Errorf("service help translation for %s = %q", language, got)
		}
		if got := serverTF("status.loaded", map[string]string{"count": "17"}); !strings.Contains(got, "17") || strings.Contains(got, "{count}") {
			t.Errorf("formatted status translation for %s = %q", language, got)
		}
		if got := serverTF("tor.response_close_failed", map[string]string{"error": "closed"}); !strings.Contains(got, "closed") || strings.Contains(got, "{error}") {
			t.Errorf("formatted Tor maintenance translation for %s = %q", language, got)
		}
		if got := serverT("update.help_title"); got == "" || strings.Contains(got, "server_cli.") {
			t.Errorf("update help translation for %s = %q", language, got)
		}
		if got := serverTF("update.checking", map[string]string{"branch": "stable", "version": "1.2.3"}); !strings.Contains(got, "stable") || !strings.Contains(got, "1.2.3") || strings.Contains(got, "{branch}") || strings.Contains(got, "{version}") {
			t.Errorf("formatted update status translation for %s = %q", language, got)
		}
		if got := serverTF("update.unknown_command", map[string]string{"command": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{command}") || strings.Contains(got, "{stable|") {
			t.Errorf("formatted update usage translation for %s = %q", language, got)
		}
		if got := serverTF("update.operation_failed", map[string]string{"error": "unavailable"}); !strings.Contains(got, "unavailable") || strings.Contains(got, "{error}") {
			t.Errorf("formatted update error translation for %s = %q", language, got)
		}
		if got := serverTF("update.readiness_failed", map[string]string{"version": "1.2.3"}); !strings.Contains(got, "1.2.3") || strings.Contains(got, "{version}") {
			t.Errorf("formatted update readiness translation for %s = %q", language, got)
		}
		if got := serverTF("scheduler.task_updated", map[string]string{"task": "backup_daily", "state": serverT("scheduler.task_enabled")}); !strings.Contains(got, "backup_daily") || strings.Contains(got, "{task}") || strings.Contains(got, "{state}") {
			t.Errorf("formatted scheduler task translation for %s = %q", language, got)
		}
		if got := serverTF("backup.created_verified", map[string]string{"path": "archive.tar.gz", "entries": "3", "encryption": serverT("backup.encrypted")}); !strings.Contains(got, "archive.tar.gz") || !strings.Contains(got, "3") || strings.Contains(got, "{path}") || strings.Contains(got, "{entries}") || strings.Contains(got, "{encryption}") {
			t.Errorf("formatted backup status translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"pgp.generated",
			"pgp.rotated",
			"pgp.publication_checked",
			"pgp.imported",
			"pgp.delete_warning",
			"pgp.deleted",
			"pgp.public_exported",
			"pgp.private_exported",
			"status.overlay_tor",
			"status.overlay_i2p",
			"status.connected",
			"status.address",
			"status.overlay_state.building",
			"status.overlay_state.disabled",
			"status.overlay_state.failed",
			"status.overlay_state.starting",
			"status.overlay_state.stopped",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("overlay status translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("pgp.generated", map[string]string{"fingerprint": "ABCD1234"}); !strings.Contains(got, "ABCD1234") || strings.Contains(got, "{fingerprint}") {
			t.Errorf("formatted PGP translation for %s = %q", language, got)
		}
		if got := serverTF("pgp.unknown_action", map[string]string{"action": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{action}") {
			t.Errorf("formatted PGP action error translation for %s = %q", language, got)
		}
		if got := serverTF("pgp.unknown_export_type", map[string]string{"type": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{type}") {
			t.Errorf("formatted PGP export error translation for %s = %q", language, got)
		}
		if got := serverTF("unknown_maintenance_command", map[string]string{"command": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{command}") {
			t.Errorf("formatted maintenance error translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"data.export_written",
			"data.deleting_owner",
			"data.owner_deleted",
			"data.report_title",
			"data.enabled_standards",
			"data.none",
			"data.standard_enabled",
			"data.minimum_audit_retention",
			"data.configured_audit_retention",
			"data.privacy_retention",
			"data.security_report_retention",
			"data.owners",
			"data.resources",
			"data.active_tokens",
			"data.open_reports",
			"data.recent_events",
			"data.last_backup",
			"data.audit_intact",
			"data.audit_status",
			"data.none_default",
			"data.not_configured",
			"data.configured",
			"data.yes_not_valid_for_export",
			"data.output_only_valid_for_export",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("operator data translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("data.audit_status", map[string]string{"status": "broken at audit.log:12"}); !strings.Contains(got, "audit.log:12") || strings.Contains(got, "{status}") {
			t.Errorf("formatted compliance status translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"token_ops.table_header",
			"token_ops.kind_primary",
			"token_ops.kind_linked",
			"token_ops.revoking",
			"token_ops.revoked",
			"secret_ops.rotated",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("token or secret maintenance translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("token_ops.revoked", map[string]string{"kind": "linked", "prefix": "abc123", "owner": "owner123", "tokens": "1", "resources": "0"}); !strings.Contains(got, "abc123") || !strings.Contains(got, "owner123") || strings.Contains(got, "{prefix}") || strings.Contains(got, "{owner}") || strings.Contains(got, "{tokens}") || strings.Contains(got, "{resources}") {
			t.Errorf("formatted token maintenance translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"scheduler.task_header",
			"scheduler.history_header",
			"scheduler.task",
			"scheduler.enabled",
			"scheduler.schedule",
			"scheduler.status",
			"scheduler.last_run",
			"scheduler.next_run",
			"scheduler.runs",
			"scheduler.failures",
			"scheduler.last_error",
			"scheduler.task_updated",
			"scheduler.task_enabled",
			"scheduler.task_disabled",
			"scheduler.task_completed",
			"scheduler.invalid_task_id",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("scheduler translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("scheduler.unknown_or_inactive_task", map[string]string{"task": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{task}") {
			t.Errorf("formatted scheduler task error translation for %s = %q", language, got)
		}
		if got := serverTF("scheduler.unknown_command", map[string]string{"command": "invalid"}); !strings.Contains(got, "invalid") || strings.Contains(got, "{command}") {
			t.Errorf("formatted scheduler command error translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"backup.created_verified",
			"backup.encrypted",
			"backup.not_encrypted",
			"backup.test_failed",
			"backup.pgp_key_ok",
			"backup.pgp_key_missing",
			"backup.test_passed",
			"backup.type",
			"backup.snapshot",
			"backup.checksum",
			"backup.verified_ok",
			"backup.database_integrity_ok",
			"backup.selected_newest_full",
			"backup.verify_start",
			"backup.verify_ok",
			"backup.restoring",
			"backup.version_warning",
			"backup.restore_complete",
			"backup.restore_start_command",
			"backup.restore_no_service_manager",
			"backup.errors.operation_failed",
			"backup.errors.no_backup_file",
			"backup.errors.restore_auth_required",
			"backup.errors.invalid_operator_token",
			"backup.errors.restore_cancelled",
			"backup.errors.verification_failed",
			"backup.errors.invalid_source_driver",
			"backup.errors.missing_server_db",
			"backup.errors.remote_not_empty",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("backup translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("backup.restore_start_command", map[string]string{"command": "systemctl start jokes"}); !strings.Contains(got, "systemctl start jokes") || strings.Contains(got, "{command}") {
			t.Errorf("formatted restore start command for %s = %q", language, got)
		}
		if got := serverTF("backup.errors.invalid_source_driver", map[string]string{"driver": "postgres"}); !strings.Contains(got, "postgres") || strings.Contains(got, "{driver}") {
			t.Errorf("formatted backup error translation for %s = %q", language, got)
		}
		if got := serverT("tor.usage_full"); got == "" || strings.Contains(got, "server_cli.") {
			t.Errorf("Tor maintenance usage translation for %s = %q", language, got)
		}
		if got := serverTF("help.shell_title", map[string]string{"binary": "jokes"}); !strings.Contains(got, "jokes") || strings.Contains(got, "{binary}") {
			t.Errorf("formatted shell help translation for %s = %q", language, got)
		}
		if got := serverTF("help.shell_unsupported", map[string]string{"shell": "csh"}); !strings.Contains(got, "csh") || strings.Contains(got, "{shell}") {
			t.Errorf("formatted unsupported shell translation for %s = %q", language, got)
		}
		for _, key := range []string{
			"setup.prompts.privilege_escalation",
			"setup.prompts.windows_account",
			"setup.prompts.restore_token",
			"setup.prompts.restore_confirm",
			"setup.prompts.service_uninstall_confirm",
			"setup.prompts.backup_password",
			"setup.prompts.new_backup_password",
			"setup.prompts.confirm_backup_password",
			"setup.prompts.operator_token",
			"setup.prompts.operator_token_again",
			"setup.prompts.typed_confirmation",
			"setup.prompts.private_key_passphrase",
			"setup.prompts.private_key_export_reason",
		} {
			if got := serverT(key); got == "" || strings.Contains(got, "server_cli.") {
				t.Errorf("server prompt translation %s for %s = %q", key, language, got)
			}
		}
		if got := serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": "CONFIRM"}); !strings.Contains(got, "CONFIRM") || strings.Contains(got, "{phrase}") {
			t.Errorf("formatted typed confirmation for %s = %q", language, got)
		}
		if got := serverTF("setup.prompts.database_degraded", map[string]string{"error": "offline"}); !strings.Contains(got, "offline") || strings.Contains(got, "{error}") {
			t.Errorf("formatted database degraded prompt for %s = %q", language, got)
		}
	}
}

func TestPrintOverlayStatusUsesLocalizedLabelsAndStates(t *testing.T) {
	previous := activeServerLanguage
	activeServerLanguage = "fr"
	t.Cleanup(func() { activeServerLanguage = previous })
	var details statusHealthDetails
	details.Tor.Running = true
	details.Tor.State = "healthy"
	details.Tor.Host = "example.onion"
	details.I2P.State = "starting"
	output := captureStdout(t, func() { printOverlayStatus(details) })
	for _, expected := range []string{"Service caché Tor", "Connecté", "Adresse: example.onion", "Site I2P", "Démarrage"} {
		if !strings.Contains(output, expected) {
			t.Errorf("overlay status output %q does not contain localized text %q", output, expected)
		}
	}
}

func TestFormatServerTimestampUsesLocalizedHumanFormat(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "de"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	t.Setenv("TZ", "UTC")

	got := formatServerTimestamp(time.Date(2024, time.December, 31, 14, 30, 0, 0, time.UTC))
	if got != "31.12.2024 14:30" {
		t.Fatalf("formatServerTimestamp() = %q, want localized German date and time", got)
	}
}
