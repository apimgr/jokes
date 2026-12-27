package app

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/notification"
	paths "github.com/apimgr/jokes/src/paths"
)

type emailTestTransport interface {
	TestConnection(context.Context) error
	Send(context.Context, notification.Message) error
}

type emailMaintenanceOptions struct {
	loadConfig func() (*config.ServerConfig, error)
	newSMTP    func(config.EmailSMTPConfig, config.EmailFromConfig, string, string) emailTestTransport
}

func handleEmailMaintenance(args []string) (int, error) {
	return runEmailMaintenance(args, os.Stdout, os.Stderr, emailMaintenanceOptions{})
}

func runEmailMaintenance(args []string, stdout, stderr io.Writer, options emailMaintenanceOptions) (int, error) {
	dryRun, recipient, err := parseEmailMaintenanceArgs(args)
	if err != nil {
		return 2, err
	}
	loadConfig := options.loadConfig
	if loadConfig == nil {
		loadConfig = config.LoadConfig
	}
	loadedConfig, err := loadConfig()
	if err != nil {
		return 1, fmt.Errorf("load configuration: %w", err)
	}
	previousConfig := cfg
	previousRuntimeConfig := runtimeConfig.Swap(loadedConfig)
	cfg = loadedConfig
	defer func() {
		cfg = previousConfig
		runtimeConfig.Store(previousRuntimeConfig)
	}()

	engine := notification.NewTemplateEngine(filepath.Join(paths.GetConfigDir(), "template", "email"))
	values := emailTemplateSampleValues(loadedConfig)
	if dryRun {
		return renderEmailTemplatePreviews(engine, values, stdout, stderr)
	}

	settings := loadedConfig.Server.Notifications.Email
	if !loadedConfig.Server.Notifications.Enabled {
		return 1, fmt.Errorf("email features require SMTP configuration")
	}
	if recipient == "" {
		recipient = strings.TrimSpace(settings.ReplyTo)
	}
	if recipient == "" {
		return 1, fmt.Errorf("email test recipient is required; configure server.notifications.email.reply_to or pass --to ADDRESS")
	}
	if strings.TrimSpace(loadedConfig.Server.FQDN) == "" {
		return 1, fmt.Errorf("email requires a configured server FQDN")
	}
	smtpSettings := settings.SMTP
	if strings.TrimSpace(smtpSettings.Host) == "" {
		var found bool
		smtpSettings, found = detectSMTP(settings.SMTP, settings.From, settings.ReplyTo, loadedConfig.Server.FQDN)
		if !found {
			return 1, fmt.Errorf("email features require SMTP configuration")
		}
	}
	newSMTP := options.newSMTP
	if newSMTP == nil {
		newSMTP = func(smtpConfig config.EmailSMTPConfig, from config.EmailFromConfig, replyTo, fqdn string) emailTestTransport {
			return notification.NewSMTP(notification.SMTPConfig{
				Host: smtpConfig.Host, Port: smtpConfig.Port, Username: smtpConfig.Username,
				Password: smtpConfig.Password, TLS: smtpConfig.TLS, FromName: from.Name,
				FromEmail: from.Email, ReplyTo: replyTo, FQDN: fqdn,
			})
		}
	}
	transport := newSMTP(smtpSettings, settings.From, settings.ReplyTo, loadedConfig.Server.FQDN)
	rendered, err := engine.Render("test", values)
	if err != nil {
		return 1, fmt.Errorf("render test email template: %w", err)
	}
	for _, warning := range rendered.Warnings {
		if _, err := consoleFprintf(stderr, "WARN %s\n", warning); err != nil {
			return 1, fmt.Errorf("write email template warning: %w", err)
		}
	}
	messageSubject := "[TEST] " + rendered.Subject
	if _, err := consoleFprintf(stdout, "Recipient: %s\nTemplate: %s\nSubject: %s\n", recipient, rendered.Name, messageSubject); err != nil {
		return 1, fmt.Errorf("write email test confirmation: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err = sendEmailTest(ctx, transport, recipient, messageSubject, rendered)
	cancel()
	if err != nil {
		return 1, fmt.Errorf("send test email: %w", err)
	}
	if err := appendEmailTestAudit(loadedConfig, recipient, messageSubject); err != nil {
		return 1, fmt.Errorf("record email test in audit log: %w", err)
	}
	if _, err := consoleFprintln(stdout, "Test email sent successfully."); err != nil {
		return 1, fmt.Errorf("write email test result: %w", err)
	}
	return 0, nil
}

func parseEmailMaintenanceArgs(args []string) (dryRun bool, recipient string, err error) {
	if len(args) == 0 || !strings.EqualFold(strings.TrimSpace(args[0]), "test") {
		return false, "", fmt.Errorf("%s", serverUsage("%s --maintenance email test [--to ADDRESS] [--dry-run]", binaryName()))
	}
	for index := 1; index < len(args); index++ {
		switch args[index] {
		case "--dry-run":
			if dryRun {
				return false, "", fmt.Errorf("--dry-run may be specified only once")
			}
			dryRun = true
		case "--to":
			if recipient != "" || index+1 >= len(args) || strings.HasPrefix(args[index+1], "--") || strings.TrimSpace(args[index+1]) == "" {
				return false, "", fmt.Errorf("--to requires one email address")
			}
			index++
			recipient = strings.TrimSpace(args[index])
		default:
			return false, "", fmt.Errorf("unknown email test option %q", args[index])
		}
	}
	if dryRun && recipient != "" {
		return false, "", fmt.Errorf("--dry-run cannot be combined with --to")
	}
	return dryRun, recipient, nil
}

func emailTemplateSampleValues(configuration *config.ServerConfig) map[string]string {
	now := time.Now().UTC()
	language := emailNotificationLanguage(configuration)
	values := emailTemplateGlobalValues(configuration, language)
	for name, value := range map[string]string{
		"onion_url": "http://sample-address.onion", "onion_address": "sample-address.onion",
		"i2p_url": "http://sample-address.b32.i2p", "i2p_address": "sample-address.b32.i2p",
		"timestamp": i18n.FormatTimeInZone(now, language, i18n.ConfiguredServerTimezone()), "year": fmt.Sprint(now.Year()),
		"event": "Rate limit exceeded", "ip": "192.168.1.100", "details": "Sample security event details",
		"filename": "jokes_backup_2026-11-26.tar.gz", "size": "2.4 MB", "error": "Sample failure reason",
		"expires_in": "7", "expiry_date": "2026-12-03", "valid_until": "2027-11-26",
		"next_retry": "2026-11-27T03:00:00Z", "reason": "signal", "path": "/var/lib/apimgr/jokes",
		"used_percent": "95", "free": "1.2 GiB", "threshold_percent": "85",
		"since": now.Format(time.RFC3339), "task_name": "backup_daily", "next_run": "2026-11-27T03:00:00Z",
		"current_version": effectiveVersion(), "new_version": "2.0.0", "channel": "stable",
		"previous_version": "1.9.0", "contact_type": "privacy", "submitter_email": "submitter@example.test",
		"tracking_id": "report-2026-0001", "severity": "medium", "component": "server",
		"researcher_gpg": "ABCD 1234", "encrypted_report": "BASE64-ENCODED-REPORT",
		"status_url": "https://example.test/server/security/report/report-2026-0001",
		"old_status": "new", "new_status": "triaged", "researcher_comment": "Sample status update",
	} {
		values[name] = value
	}
	formatEmailTimestampValues(values, language)
	return values
}

func renderEmailTemplatePreviews(engine *notification.TemplateEngine, values map[string]string, stdout, stderr io.Writer) (int, error) {
	validationErrors := engine.ValidateOverrides(values)
	for _, validationErr := range notification.TemplateValidationErrors(validationErrors) {
		if _, err := consoleFprintf(stderr, "ERROR %s\n", validationErr); err != nil {
			return 1, fmt.Errorf("write template validation error: %w", err)
		}
	}
	var renderErrors []string
	for _, name := range notification.EmailTemplateNames() {
		rendered, err := engine.Render(name, values)
		if err != nil {
			renderErrors = append(renderErrors, fmt.Sprintf("template %s: %v", name, err))
			continue
		}
		for _, warning := range rendered.Warnings {
			if _, err := consoleFprintf(stderr, "WARN %s\n", warning); err != nil {
				return 1, fmt.Errorf("write template warning: %w", err)
			}
		}
		if _, err := consoleFprintf(stdout, "Template: %s\nSubject: %s\n\n%s\n\n", name, rendered.Subject, rendered.Text); err != nil {
			return 1, fmt.Errorf("write template preview: %w", err)
		}
	}
	for _, renderErr := range renderErrors {
		if _, err := consoleFprintf(stderr, "ERROR %s\n", renderErr); err != nil {
			return 1, fmt.Errorf("write template rendering error: %w", err)
		}
	}
	if len(validationErrors)+len(renderErrors) > 0 {
		return 65, nil
	}
	return 0, nil
}

func sendEmailTest(ctx context.Context, transport emailTestTransport, recipient, subject string, rendered notification.RenderedTemplate) error {
	if err := transport.TestConnection(ctx); err != nil {
		return fmt.Errorf("SMTP connection test failed: %w", err)
	}
	return transport.Send(ctx, notification.Message{
		To: recipient, Subject: subject, Text: rendered.Text, HTML: rendered.HTML,
	})
}

func appendEmailTestAudit(configuration *config.ServerConfig, recipient, subject string) error {
	if auditWriter != nil {
		_, err := auditWriter.Append(emailTestAuditEvent(recipient, subject))
		return err
	}
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return fmt.Errorf("invalid server.logs.audit.filename")
	}
	writer, err := auditlog.Open(filepath.Join(paths.GetLogDir(), filename), auditlog.AuditLogOptions{})
	if err != nil {
		return err
	}
	_, appendErr := writer.Append(emailTestAuditEvent(recipient, subject))
	closeErr := writer.Close()
	if appendErr != nil {
		return appendErr
	}
	return closeErr
}

func emailTestAuditEvent(recipient, subject string) auditlog.Event {
	return auditlog.Event{
		Event: "notification.email_test", Category: "notification", Severity: "info",
		Actor:   auditlog.Actor{Type: "system"},
		Details: map[string]any{"recipient": recipient, "template": "test", "subject": subject},
		Result:  "success",
	}
}
