package app

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/notification"
	"github.com/apimgr/jokes/src/pgp"
	web "github.com/apimgr/jokes/src/server"
)

func TestSecurityReportAcknowledgmentEncryptsForResearcher(t *testing.T) {
	pair, err := pgp.Generate("Researcher <researcher@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	report := web.SecurityReportNotification{ResearcherEmail: "researcher@example.test", ResearcherGPG: string(pair.PublicArmor)}
	rendered := notification.RenderedTemplate{Subject: "Report received", Text: "Tracking ID: sec_0123456789abcdef\nStatus: https://example.test/report?token=secret"}
	message, err := securityReportAcknowledgmentMessage(report, rendered)
	if err != nil {
		t.Fatal(err)
	}
	if message.Subject != "Encrypted security report acknowledgment" || message.HTML != "" || bytes.Contains([]byte(message.Text), []byte("sec_0123456789abcdef")) {
		t.Fatalf("acknowledgment exposed its content: %+v", message)
	}
	plaintext, err := pgp.Decrypt(pair.PrivateArmor, []byte(message.Text))
	if err != nil || !bytes.Contains(plaintext, []byte("sec_0123456789abcdef")) || !bytes.Contains(plaintext, []byte("https://example.test/report?token=secret")) {
		t.Fatalf("decrypted acknowledgment = %q, err = %v", plaintext, err)
	}
}

func TestSecurityReportStatusMessageEncryptsForResearcher(t *testing.T) {
	pair, err := pgp.Generate("Researcher <researcher@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	rendered := notification.RenderedTemplate{Subject: "Report status updated", Text: "Status changed to confirmed\nMaintainer comment: Fix is in progress"}
	message, err := securityReportStatusMessage("researcher@example.test", string(pair.PublicArmor), rendered)
	if err != nil {
		t.Fatal(err)
	}
	if message.Subject != "Encrypted security report status update" || message.HTML != "" || strings.Contains(message.Text, "confirmed") {
		t.Fatalf("status email exposed its contents: %+v", message)
	}
	plaintext, err := pgp.Decrypt(pair.PrivateArmor, []byte(message.Text))
	if err != nil || !bytes.Contains(plaintext, []byte("confirmed")) || !bytes.Contains(plaintext, []byte("Fix is in progress")) {
		t.Fatalf("decrypted status email = %q, err = %v", plaintext, err)
	}
}

func TestSMTPCandidateHostsUseRequiredPriority(t *testing.T) {
	hosts := smtpCandidateHosts("mail.example.org")
	if len(hosts) < 2 || !reflect.DeepEqual(hosts[:2], []string{"127.0.0.1", "172.17.0.1"}) {
		t.Fatalf("SMTP candidate priority starts with %v", hosts)
	}
	for _, want := range []string{"mail.example.org", "mail.mail.example.org", "smtp.mail.example.org"} {
		found := false
		for _, host := range hosts {
			if host == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("SMTP candidates omit %q: %v", want, hosts)
		}
	}
}

func TestParseLinuxDefaultGateway(t *testing.T) {
	routes := []byte("Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\neth0 00000000 0102A8C0 0003 0 0 100 00000000 0 0 0\neth1 00000000 0100000A 0001 0 0 50 00000000 0 0 0\n")
	if got := parseLinuxDefaultGateway(routes); got != "192.168.2.1" {
		t.Fatalf("default gateway = %q, want 192.168.2.1", got)
	}
	if got := parseLinuxDefaultGateway([]byte("Iface Destination Gateway Flags\neth0 00000000 0102A8C0 0001\n")); got != "" {
		t.Fatalf("route without gateway flag returned %q", got)
	}
}

func TestEmailDisabledWithoutUsableFQDN(t *testing.T) {
	previousConfig := runtimeConfig.Swap(nil)
	emailTransportState.Lock()
	previousSMTP, previousWebhook := emailTransportState.transport, emailTransportState.webhooks
	emailTransportState.transport, emailTransportState.webhooks = nil, nil
	emailTransportState.Unlock()
	previousOutput := log.Writer()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() {
		log.SetOutput(previousOutput)
		runtimeConfig.Store(previousConfig)
		emailTransportState.Lock()
		emailTransportState.transport, emailTransportState.webhooks = previousSMTP, previousWebhook
		emailTransportState.Unlock()
	})

	for _, fqdn := range []string{"", " localhost "} {
		configuration := &config.ServerConfig{}
		configuration.Server.FQDN = fqdn
		configuration.Server.Notifications.Enabled = true
		configuration.Server.Notifications.Email.SMTP.Host = "smtp.example.test"
		configureEmail(configuration)
		if activeEmailTransport() != nil {
			t.Fatalf("email transport enabled with unusable FQDN %q", fqdn)
		}
		if !unavailableEmailFQDN(fqdn) {
			t.Fatalf("FQDN %q should be unavailable for email", fqdn)
		}
	}
	if !strings.Contains(output.String(), "email is disabled because server.fqdn is unavailable") {
		t.Fatalf("missing email FQDN warning: %s", output.String())
	}
}

func TestEmailNotificationLanguageUsesEnabledDefault(t *testing.T) {
	configuration := &config.ServerConfig{}
	configuration.Server.I18n.DefaultLanguage = "fr"
	configuration.Server.I18n.AvailableLanguages = []string{"en", "fr"}
	if got := emailNotificationLanguage(configuration); got != "fr" {
		t.Fatalf("emailNotificationLanguage() = %q, want fr", got)
	}
	configuration.Server.I18n.AvailableLanguages = []string{"en"}
	if got := emailNotificationLanguage(configuration); got != "en" {
		t.Fatalf("disabled email language = %q, want en", got)
	}
}

func TestOperatorNotificationTimeout(t *testing.T) {
	if got := operatorNotificationTimeout("shutdown"); got != 5*time.Second {
		t.Fatalf("shutdown notification timeout = %s, want 5s", got)
	}
	if got := operatorNotificationTimeout("backup.failed"); got != 15*time.Second {
		t.Fatalf("default notification timeout = %s, want 15s", got)
	}
}

func TestShutdownWebhookDeliveryUsesOneTotalDeadline(t *testing.T) {
	started := make(chan struct{}, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started <- struct{}{}
		select {
		case <-request.Context().Done():
		case <-time.After(time.Second):
		}
	}))
	defer server.Close()

	configuration := &config.ServerConfig{}
	configuration.Contact.Admin.Webhooks = map[string]string{
		"generic": server.URL,
		"slack":   server.URL,
	}
	configuration.Contact.Admin.WebhookSecrets = map[string]string{
		"generic": "generic-secret",
		"slack":   "slack-secret",
	}
	emailTransportState.Lock()
	previousDispatcher := emailTransportState.webhooks
	emailTransportState.webhooks = notification.NewWebhookDispatcher(server.Client())
	emailTransportState.Unlock()
	t.Cleanup(func() {
		emailTransportState.Lock()
		emailTransportState.webhooks = previousDispatcher
		emailTransportState.Unlock()
	})

	startedAt := time.Now()
	delivered := deliverWebhookSummaryWithTimeout(configuration, "admin", "shutdown", "Server Stopped", "signal", "info", "", 100*time.Millisecond)
	elapsed := time.Since(startedAt)
	if delivered {
		t.Fatal("shutdown webhook delivery succeeded despite the test endpoint waiting for cancellation")
	}
	if elapsed > time.Second {
		t.Fatalf("shutdown webhook delivery took %s, exceeding its shared deadline", elapsed)
	}
	select {
	case <-started:
	default:
		t.Fatal("shutdown webhook request did not start")
	}
	select {
	case <-started:
		t.Fatal("shutdown delivery attempted a second webhook after the shared deadline")
	default:
	}
}

func TestEmailNotificationLanguageUsesEnabledRequestLanguage(t *testing.T) {
	configuration := &config.ServerConfig{}
	configuration.Server.I18n.DefaultLanguage = "en"
	configuration.Server.I18n.AvailableLanguages = []string{"en", "fr"}
	if got := emailNotificationLanguageFor(configuration, "fr"); got != "fr" {
		t.Fatalf("enabled request language = %q, want fr", got)
	}
	if got := emailNotificationLanguageFor(configuration, "de"); got != "en" {
		t.Fatalf("disabled request language = %q, want en", got)
	}
}

func TestSecurityAcknowledgmentUsesRequestLocale(t *testing.T) {
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes"
	configuration.Server.FQDN = "jokes.example.test"
	configuration.Server.I18n.AvailableLanguages = []string{"en", "fr"}
	configDirectory := t.TempDir()
	t.Setenv("CONFIG_DIR", configDirectory)
	rendered, err := renderConfiguredEmailWithLanguage(configuration, "security_report_ack", map[string]string{
		"tracking_id": "sec_0123456789abcdef", "status_url": "https://jokes.example.test/server/security/report/sec_0123456789abcdef",
	}, "fr")
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Language != "fr" || rendered.Subject != "Rapport de sécurité reçu - Jokes" || !strings.Contains(rendered.Text, "Nous avons reçu votre rapport") {
		t.Fatalf("French acknowledgment = %+v", rendered)
	}
}

func TestPrivateSMTPHostClassification(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "172.17.0.1", "100.64.0.1", "::1", "fe80::1"} {
		if !privateSMTPHost(host) {
			t.Errorf("privateSMTPHost(%q) = false", host)
		}
	}
	for _, host := range []string{"smtp.example.test", "8.8.8.8", "2001:4860:4860::8888"} {
		if privateSMTPHost(host) {
			t.Errorf("privateSMTPHost(%q) = true", host)
		}
	}
}

func TestHTMLEscapeContactContent(t *testing.T) {
	if got, want := htmlEscape(`<script>&"'`), "&lt;script&gt;&amp;&quot;&#39;"; got != want {
		t.Fatalf("htmlEscape() = %q, want %q", got, want)
	}
}

func TestOperatorEmailUsesDefaultAndLiveCustomTemplate(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CONFIG_DIR", configDir)
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes Service"
	configuration.Server.FQDN = "jokes.example.test"
	configuration.Server.Mode = "production"

	defaultMessage, err := renderOperatorEmail(configuration, "backup.failed", "Backup failed", "backup directory is not writable")
	if err != nil {
		t.Fatal(err)
	}
	if defaultMessage.Source != "embedded" || defaultMessage.Subject != "Backup Failed - Jokes Service" || !strings.Contains(defaultMessage.Text, "backup directory is not writable") || !strings.Contains(defaultMessage.Text, "https://jokes.example.test") {
		t.Fatalf("unexpected embedded backup notification: %+v", defaultMessage)
	}

	templateDir := filepath.Join(configDir, "template", "email")
	if err := os.MkdirAll(templateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templateDir, "backup_failed.txt"), []byte("Subject: Custom {app_name}\n---\n{error}"), 0o600); err != nil {
		t.Fatal(err)
	}
	customMessage, err := renderOperatorEmail(configuration, "backup.failed", "Backup failed", "custom error")
	if err != nil {
		t.Fatal(err)
	}
	if customMessage.Source != "override" || customMessage.Subject != "Custom Jokes Service" || customMessage.Text != "custom error" {
		t.Fatalf("custom template was not loaded: %+v", customMessage)
	}
}

func TestSSLFailureEmailUsesExpiryAndRetryDetails(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	t.Setenv("TZ", "America/New_York")
	configuration := &config.ServerConfig{}
	configuration.Server.FQDN = "jokes.example.test"
	rendered, err := renderOperatorEmailWithDetails(configuration, "ssl.renewal_failed", "SSL renewal failed", "ACME request failed", map[string]any{
		"fqdn": "jokes.example.test", "expires_in": "2", "expiry_date": "2025-01-03T03:00:00Z",
		"next_retry": "2025-01-02T03:00:00Z",
	})
	if err != nil {
		t.Fatalf("renderOperatorEmailWithDetails() error = %v", err)
	}
	for _, expected := range []string{"jokes.example.test", "ACME request failed", "2 days", "01/02/2025 10:00 PM", "01/01/2025 10:00 PM"} {
		if !strings.Contains(rendered.Text, expected) {
			t.Errorf("SSL renewal failure email omits %q: %s", expected, rendered.Text)
		}
	}
}

func TestDatabaseRecoveryEmailUsesMirrorSyncDetails(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	t.Setenv("TZ", "America/New_York")
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes Service"
	configuration.Server.FQDN = "jokes.example.test"
	rendered, err := renderOperatorEmailWithDetails(configuration, "database.recovered", "Database Recovered", "", map[string]any{
		"since": "2026-12-24T12:00:00Z", "duration": "5m0s", "replayed": "3", "conflicts": "1",
	})
	if err != nil {
		t.Fatalf("renderOperatorEmailWithDetails() error = %v", err)
	}
	if rendered.Source != "embedded" || rendered.Subject != "Database Recovered - Jokes Service" {
		t.Fatalf("unexpected database recovery email: %+v", rendered)
	}
	for _, expected := range []string{"12/24/2026 7:00 AM", "5m0s", "3", "1"} {
		if !strings.Contains(rendered.Text, expected) {
			t.Errorf("database recovery email omits %q: %s", expected, rendered.Text)
		}
	}
}

func TestMaintenanceEmailTemplatesUseOperationalDetails(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	t.Setenv("TZ", "America/New_York")
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes Service"
	configuration.Server.FQDN = "jokes.example.test"
	cases := []struct {
		event   string
		subject string
		details map[string]any
		want    []string
	}{
		{
			event: "server.maintenance_entered", subject: "Maintenance Started",
			details: map[string]any{"reason": "database_connection", "since": "2026-12-27T12:00:00Z"},
			want:    []string{"database_connection", "12/27/2026 7:00 AM", "healthz"},
		},
		{
			event: "server.self_healing_exhausted", subject: "Self-healing exhausted",
			details: map[string]any{"reason": "disk_full", "attempts": 4, "since": "2026-12-27T12:00:00Z"},
			want:    []string{"disk_full", "4", "12/27/2026 7:00 AM", "operator restart"},
		},
		{
			event: "server.maintenance_recovered", subject: "Server recovered",
			details: map[string]any{"cause": "operator_restart", "recovered_at": "2026-12-27T12:10:00Z", "status": "healthy"},
			want:    []string{"Operator restart", "12/27/2026 7:10 AM", "All Systems Operational"},
		},
	}
	for _, test := range cases {
		t.Run(test.event, func(t *testing.T) {
			rendered, err := renderOperatorEmailWithDetails(configuration, test.event, test.subject, "", test.details)
			if err != nil {
				t.Fatal(err)
			}
			for _, value := range test.want {
				if !strings.Contains(rendered.Text, value) {
					t.Errorf("maintenance email omits %q from %q", value, rendered.Text)
				}
			}
			if strings.Contains(rendered.Text, "{") {
				t.Errorf("maintenance email contains an unresolved placeholder: %q", rendered.Text)
			}
		})
	}
}

func TestMaintenanceRecoveryEmailLocalizesStatusAndCause(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	t.Setenv("TZ", "America/New_York")
	configuration := &config.ServerConfig{}
	configuration.Server.I18n.DefaultLanguage = "es"
	configuration.Server.I18n.AvailableLanguages = []string{"es"}
	rendered, err := renderOperatorEmailWithDetails(configuration, "server.maintenance_recovered", "Server recovered", "", map[string]any{
		"cause": "self_healing", "recovered_at": "2026-12-27T12:10:00Z", "status": "healthy",
	})
	if err != nil {
		t.Fatalf("render maintenance recovery email: %v", err)
	}
	for _, expected := range []string{"Recuperación automática", "27/12/2026 07:10", "Todos los sistemas funcionan"} {
		if !strings.Contains(rendered.Text, expected) {
			t.Errorf("localized recovery email omits %q: %s", expected, rendered.Text)
		}
	}
}

func TestEmailNotificationEventDefaultsAndOverrides(t *testing.T) {
	configuration := &config.ServerConfig{}
	defaults := map[string]bool{
		"startup":                       false,
		"shutdown":                      false,
		"backup.complete":               false,
		"backup.failed":                 true,
		"database.recovered":            true,
		"ssl.expiring":                  true,
		"ssl.renewed":                   false,
		"ssl.renewal_failed":            true,
		"security.alert":                true,
		"scheduler.task_failed":         true,
		"update.available":              false,
		"update.installed":              true,
		"update.failed":                 true,
		"update.staged":                 true,
		"server.maintenance_entered":    true,
		"server.self_healing_exhausted": true,
		"server.maintenance_recovered":  true,
	}
	for eventType, want := range defaults {
		if got := emailNotificationEnabled(configuration, eventType, "info"); got != want {
			t.Errorf("emailNotificationEnabled(%q) = %v, want %v", eventType, got, want)
		}
	}
	configuration.Server.Notifications.Email.Events = map[string]bool{"startup": true, "backup_failed": false}
	if !emailNotificationEnabled(configuration, "startup", "info") {
		t.Error("explicit startup email preference was ignored")
	}
	if emailNotificationEnabled(configuration, "backup.failed", "error") {
		t.Error("explicit backup failure email preference was ignored")
	}
}

func TestParseDiskLowNotification(t *testing.T) {
	used, path, free, threshold, ok := parseDiskLowNotification("Disk usage is 95.4% at /var/lib/apimgr/jokes. Free space: 1.2 GiB. Alert threshold: 85%.")
	if !ok || used != "95.4" || path != "/var/lib/apimgr/jokes" || free != "1.2 GiB" || threshold != "85" {
		t.Fatalf("parsed disk alert = %q, %q, %q, %q, %v", used, path, free, threshold, ok)
	}
	if _, _, _, _, ok := parseDiskLowNotification("unrecognized alert"); ok {
		t.Fatal("malformed alert was accepted")
	}
}

func TestContactAndSecurityEmailsUseCustomizableTemplates(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes"
	configuration.Server.FQDN = "jokes.example.test"
	cases := []struct {
		name     string
		values   map[string]string
		contains []string
	}{
		{
			name:     "contact_submission",
			values:   map[string]string{"contact_type": "privacy", "submitter_email": "person@example.test", "details": "Data export request"},
			contains: []string{"A privacy contact submission", "person@example.test", "Data export request"},
		},
		{
			name:     "security_report_received",
			values:   map[string]string{"tracking_id": "sec_0123456789abcdef", "severity": "high", "component": "server", "researcher_gpg": "ABCD1234", "encrypted_report": "BASE64-CIPHERTEXT"},
			contains: []string{"sec_0123456789abcdef", "ABCD1234", "BASE64-CIPHERTEXT"},
		},
		{
			name:     "security_report_ack",
			values:   map[string]string{"tracking_id": "sec_0123456789abcdef", "status_url": "https://jokes.example.test/server/security/report/token"},
			contains: []string{"sec_0123456789abcdef", "https://jokes.example.test/server/security/report/token"},
		},
		{
			name:     "security_report_status",
			values:   map[string]string{"tracking_id": "sec_0123456789abcdef", "old_status": "received", "new_status": "triaged", "researcher_comment": "We are reviewing this report."},
			contains: []string{"received", "triaged", "We are reviewing this report."},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			rendered, err := renderConfiguredEmail(configuration, test.name, test.values)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range test.contains {
				if !strings.Contains(rendered.Text, want) {
					t.Errorf("template %s omits %q from %q", test.name, want, rendered.Text)
				}
			}
		})
	}
}

func TestEmailHelpersHandleMissingConfigurationAndTransports(t *testing.T) {
	previousConfig := runtimeConfig.Swap(nil)
	emailTransportState.Lock()
	previousSMTP, previousWebhook := emailTransportState.transport, emailTransportState.webhooks
	emailTransportState.transport, emailTransportState.webhooks = nil, nil
	emailTransportState.Unlock()
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		emailTransportState.Lock()
		emailTransportState.transport, emailTransportState.webhooks = previousSMTP, previousWebhook
		emailTransportState.Unlock()
	})
	applyPublicContactSettings(nil)
	configureEmail(nil)
	if activeEmailTransport() != nil || activeWebhookDispatcher() != nil {
		t.Fatal("unconfigured email transports should be nil")
	}
	if deliverWebhookSummary(nil, "admin", "test", "subject", "body", "info", "") {
		t.Fatal("webhook summary delivered without configuration")
	}
	if deliverWebhookSummary(&config.ServerConfig{}, "admin", "test", "subject", "body", "info", "") {
		t.Fatal("webhook summary delivered without a dispatcher")
	}
}

func TestContactDeliveryWithoutRecipients(t *testing.T) {
	previous := runtimeConfig.Swap(&config.ServerConfig{})
	t.Cleanup(func() { runtimeConfig.Store(previous) })

	if err := deliverContactEmail(web.ContactSubmission{Type: "unknown"}); err == nil {
		t.Fatal("unsupported contact type was accepted")
	}
	if err := deliverContactEmail(web.ContactSubmission{Type: "abuse", Email: "researcher@example.test", Fields: map[string]string{"z": "last", "a": "first"}}); err == nil {
		t.Fatal("contact submission without an internal recipient or working transport succeeded")
	}
	if err := deliverContactEmail(web.ContactSubmission{Type: "privacy", Email: "researcher@example.test"}); err == nil {
		t.Fatal("privacy submission without an internal recipient or working transport succeeded")
	}
}

func TestSecurityReportNotificationWithoutConfiguredTransports(t *testing.T) {
	previousConfig := runtimeConfig.Swap(&config.ServerConfig{})
	emailTransportState.Lock()
	previousSMTP, previousWebhook := emailTransportState.transport, emailTransportState.webhooks
	emailTransportState.transport = nil
	emailTransportState.webhooks = nil
	emailTransportState.Unlock()
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		emailTransportState.Lock()
		emailTransportState.transport, emailTransportState.webhooks = previousSMTP, previousWebhook
		emailTransportState.Unlock()
	})

	for _, severity := range []string{"critical", "low", "informational", "medium"} {
		maintainerNotified, researcherAcknowledged := deliverSecurityReportEmail(web.SecurityReportNotification{
			TrackingID: "report-1", Severity: severity, Component: "server", ResearcherEmail: "researcher@example.test", StatusURL: "https://example.test/status",
		})
		if maintainerNotified || researcherAcknowledged {
			t.Errorf("severity %q reported delivery without configured transports", severity)
		}
	}
}

func TestContactWebhookReceivesSummaryWithoutSubmitterData(t *testing.T) {
	bodies := make(chan string, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read webhook: %v", err)
		}
		bodies <- string(body)
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	configuration := &config.ServerConfig{}
	configuration.Contact.General.Webhooks = map[string]string{"generic": server.URL}
	configuration.Contact.General.WebhookSecrets = map[string]string{"generic": "secret"}
	configuration.Contact.Admin.Webhooks = map[string]string{"generic": server.URL}
	configuration.Contact.Admin.WebhookSecrets = map[string]string{"generic": "secret"}
	previousConfig := runtimeConfig.Swap(configuration)
	emailTransportState.Lock()
	previousSMTP, previousWebhook := emailTransportState.transport, emailTransportState.webhooks
	emailTransportState.transport = nil
	emailTransportState.webhooks = nil
	emailTransportState.Unlock()
	configureEmail(configuration)
	emailTransportState.Lock()
	emailTransportState.webhooks = notification.NewWebhookDispatcher(server.Client())
	emailTransportState.Unlock()
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		emailTransportState.Lock()
		emailTransportState.transport, emailTransportState.webhooks = previousSMTP, previousWebhook
		emailTransportState.Unlock()
	})

	if err := deliverContactEmail(web.ContactSubmission{Type: "abuse", Email: "private@example.test", Fields: map[string]string{"message": "sensitive report text"}}); err != nil {
		t.Fatalf("deliverContactEmail() error = %v", err)
	}
	var contactBody string
	select {
	case contactBody = <-bodies:
	case <-time.After(3 * time.Second):
		t.Fatal("contact webhook request was not received")
	}
	if !strings.Contains(contactBody, `"event":"contact.abuse"`) || !strings.Contains(contactBody, "A contact form submission was received.") {
		t.Fatalf("webhook summary = %s", contactBody)
	}
	if strings.Contains(contactBody, "private@example.test") || strings.Contains(contactBody, "sensitive report text") {
		t.Fatalf("webhook leaked submitter data: %s", contactBody)
	}

	notifyOperatorEvent("backup.failed", "Backup failed", "Check the server log.", "critical")
	var operatorBody string
	select {
	case operatorBody = <-bodies:
	case <-time.After(3 * time.Second):
		t.Fatal("operator webhook request was not received")
	}
	if !strings.Contains(operatorBody, `"event":"backup.failed"`) || !strings.Contains(operatorBody, `"severity":"critical"`) {
		t.Fatalf("operator webhook payload = %s", operatorBody)
	}
}

func TestOverlayContactWebhookIsSkipped(t *testing.T) {
	called := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		called <- struct{}{}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	configuration := &config.ServerConfig{}
	configuration.Contact.General.Webhooks = map[string]string{"generic": server.URL}
	configuration.Contact.General.WebhookSecrets = map[string]string{"generic": "secret"}
	previousOutput := log.Writer()
	var logOutput bytes.Buffer
	log.SetOutput(&logOutput)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	for _, network := range []string{"tor", "i2p"} {
		logOutput.Reset()
		if delivered := deliverOverlayAwareWebhookSummary(configuration, "general", "contact.abuse", "Contact submission", "Summary", "info", "", network); delivered {
			t.Fatalf("%s webhook was reported as delivered", network)
		}
		if got := strings.Count(logOutput.String(), "WARN notify.webhook_skipped"); got != 1 {
			t.Fatalf("%s skip warning count = %d, want one: %q", network, got, logOutput.String())
		}
	}
	select {
	case <-called:
		t.Fatal("overlay contact webhook reached its configured endpoint")
	default:
	}
}
