package notification

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/i18n"
)

func TestEmbeddedEmailTemplatesRender(t *testing.T) {
	engine := NewTemplateEngine("")
	values := map[string]string{
		"app_name": "Jokes", "app_url": "https://jokes.example.test", "fqdn": "jokes.example.test",
		"timestamp": "2026-11-26T12:00:00Z", "event": "Rate limit exceeded", "ip": "192.0.2.4",
		"details": "Repeated requests", "filename": "backup.tar.gz", "size": "2 MB", "error": "disk full",
		"expires_in": "7", "expiry_date": "2026-12-03", "valid_until": "2027-11-26",
		"next_retry": "tomorrow", "task_name": "backup_daily", "next_run": "tonight",
		"hostname": "host-1", "version": "1.2.3", "mode": "production", "reason": "signal",
		"attempts": "3", "cause": "self_healing", "recovered_at": "2026-11-26T12:05:00Z", "status": "healthy",
		"path": "/var/lib/jokes", "used_percent": "95", "free": "1 GB", "threshold_percent": "85",
		"since": "12:00", "current_version": "1.2.2", "new_version": "1.2.3", "channel": "stable",
		"previous_version": "1.2.2", "notification_reply_to": "ops@example.test",
		"contact_type": "privacy", "submitter_email": "researcher@example.test",
		"tracking_id": "sec_0123456789abcdef", "severity": "medium", "component": "server",
		"researcher_gpg": "ABCD1234", "encrypted_report": "BASE64",
		"status_url": "https://jokes.example.test/server/security/report/token",
		"old_status": "received", "new_status": "triaged", "researcher_comment": "Updated",
	}
	for _, name := range EmailTemplateNames() {
		t.Run(name, func(t *testing.T) {
			if !i18n.HasTranslation("en", "email.templates."+name+".subject") || !i18n.HasTranslation("en", "email.templates."+name+".body") {
				t.Fatal("built-in email subject and body must be defined by translation keys")
			}
			rendered, err := engine.Render(name, values)
			if err != nil {
				t.Fatal(err)
			}
			if rendered.Source != "embedded" || rendered.Subject == "" || rendered.Text == "" || rendered.HTML == "" {
				t.Fatalf("incomplete rendered template: %+v", rendered)
			}
			if strings.Contains(rendered.Text, "{") {
				t.Fatalf("unexpanded variable in rendered body %q", rendered.Text)
			}
		})
	}
}

func TestBuiltInEmailTemplatesAreTranslatedWithMatchingPlaceholders(t *testing.T) {
	values := map[string]string{
		"app_name": "Jokes", "app_url": "https://jokes.example.test", "fqdn": "jokes.example.test",
		"timestamp": "2026-11-26T12:00:00Z", "event": "Rate limit exceeded", "ip": "192.0.2.4",
		"details": "Repeated requests", "filename": "backup.tar.gz", "size": "2 MB", "error": "disk full",
		"expires_in": "7", "expiry_date": "2026-12-03", "valid_until": "2027-11-26",
		"next_retry": "tomorrow", "task_name": "backup_daily", "next_run": "tonight",
		"hostname": "host-1", "version": "1.2.3", "mode": "production", "reason": "signal",
		"attempts": "3", "cause": "self_healing", "recovered_at": "2026-11-26T12:05:00Z", "status": "healthy",
		"path": "/var/lib/jokes", "used_percent": "95", "free": "1 GB", "threshold_percent": "85",
		"since": "12:00", "current_version": "1.2.2", "new_version": "1.2.3", "channel": "stable",
		"previous_version": "1.2.2", "notification_reply_to": "ops@example.test",
		"contact_type": "privacy", "submitter_email": "researcher@example.test",
		"tracking_id": "sec_0123456789abcdef", "severity": "medium", "component": "server",
		"researcher_gpg": "ABCD1234", "encrypted_report": "BASE64",
		"status_url": "https://jokes.example.test/server/security/report/token",
		"old_status": "received", "new_status": "triaged", "researcher_comment": "Updated",
	}
	engine := NewTemplateEngine("")
	for _, name := range EmailTemplateNames() {
		name := name
		t.Run(name, func(t *testing.T) {
			subjectKey := "email.templates." + name + ".subject"
			bodyKey := "email.templates." + name + ".body"
			if name == "security_report_ack" {
				subjectKey = "email.security_report_ack_subject"
				bodyKey = "email.security_report_ack_body"
			}
			englishSubject, englishBody := i18n.T("en", subjectKey), i18n.T("en", bodyKey)
			englishRendered, err := engine.RenderWithLanguage(name, values, "en")
			if err != nil {
				t.Fatalf("render English template: %v", err)
			}
			for _, language := range []string{"es", "fr", "ar", "de", "it"} {
				localizedSubject, localizedBody := i18n.T(language, subjectKey), i18n.T(language, bodyKey)
				if localizedSubject == englishSubject || localizedBody == englishBody {
					t.Errorf("%s subject/body is untranslated in %s", name, language)
				}
				if emailTemplatePlaceholderList(localizedSubject) != emailTemplatePlaceholderList(englishSubject) || emailTemplatePlaceholderList(localizedBody) != emailTemplatePlaceholderList(englishBody) {
					t.Errorf("%s placeholder set differs from English in %s", name, language)
				}
				localized, renderErr := engine.RenderWithLanguage(name, values, language)
				if renderErr != nil {
					t.Errorf("render %s in %s: %v", name, language, renderErr)
					continue
				}
				if localized.Subject == englishRendered.Subject || localized.Text == englishRendered.Text {
					t.Errorf("%s did not render translated text in %s", name, language)
				}
			}
		})
	}
}

func emailTemplatePlaceholderList(value string) string {
	placeholders := templateVariablePattern.FindAllString(value, -1)
	sort.Strings(placeholders)
	return strings.Join(placeholders, ",")
}

func TestEmbeddedDatabaseErrorTemplateUsesRequestedLanguage(t *testing.T) {
	values := map[string]string{
		"app_name": "Jokes", "app_url": "https://jokes.example.test", "fqdn": "jokes.example.test",
		"timestamp": "2026-11-27T12:00:00Z", "error": "connection refused {app_name}", "since": "12:00 UTC",
	}
	for _, test := range []struct {
		language string
		subject  string
		bodyText string
	}{
		{language: "en", subject: "Database Connection Problem - Jokes", bodyText: "Database connection failed."},
		{language: "es", subject: "Problema de conexión a la base de datos - Jokes", bodyText: "Falló la conexión a la base de datos."},
		{language: "fr", subject: "Problème de connexion à la base de données - Jokes", bodyText: "La connexion à la base de données a échoué."},
		{language: "ar", subject: "مشكلة في اتصال قاعدة البيانات - Jokes", bodyText: "تعذر الاتصال بقاعدة البيانات."},
		{language: "de", subject: "Datenbankverbindungsproblem - Jokes", bodyText: "Die Datenbankverbindung ist fehlgeschlagen."},
		{language: "it", subject: "Problema di connessione al database - Jokes", bodyText: "Connessione al database non riuscita."},
	} {
		rendered, err := NewTemplateEngine("").RenderWithLanguage("database_error", values, test.language)
		if err != nil {
			t.Fatalf("render database_error in %s: %v", test.language, err)
		}
		if rendered.Language != test.language || rendered.Subject != test.subject || !strings.Contains(rendered.Text, test.bodyText) || !strings.Contains(rendered.Text, "connection refused {app_name}") {
			t.Errorf("database_error in %s = %+v", test.language, rendered)
		}
	}
}

func TestEmailTemplateOverrideReloadAndEscape(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "test.txt")
	if err := os.WriteFile(path, []byte("Subject: Hello {app_name}\n---\nWelcome <{app_name}> at {app_url}"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := NewTemplateEngine(directory)
	values := map[string]string{"app_name": "<Jokes>", "app_url": "https://example.test", "fqdn": "example.test"}
	first, err := engine.Render("test", values)
	if err != nil {
		t.Fatal(err)
	}
	if first.Source != "override" || first.Subject != "Hello <Jokes>" || !strings.Contains(first.HTML, "&lt;Jokes&gt;") {
		t.Fatalf("custom template was not rendered and escaped: %+v", first)
	}
	if err := os.WriteFile(path, []byte("Subject: Changed\n---\nNew content for {app_name}"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := engine.Render("test", values)
	if err != nil {
		t.Fatal(err)
	}
	if second.Subject != "Changed" || !strings.Contains(second.Text, "New content") {
		t.Fatalf("template override did not reload: %+v", second)
	}
	localizedOverride, err := engine.RenderWithLanguage("test", values, "es")
	if err != nil {
		t.Fatal(err)
	}
	if localizedOverride.Language != "es" || localizedOverride.Subject != "Changed" {
		t.Fatalf("literal custom override was translated unexpectedly: %+v", localizedOverride)
	}
}

func TestInvalidEmailTemplateOverrideFallsBackAndReportsDryRunError(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "test.txt"), []byte("Subject: {unknown}\n---\nBody"), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := NewTemplateEngine(directory)
	rendered, err := engine.Render("test", map[string]string{"app_name": "Jokes", "app_url": "https://example.test", "fqdn": "example.test", "unknown": "must-not-allow"})
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Source != "embedded" || len(rendered.Warnings) != 1 || !strings.Contains(rendered.Warnings[0], "Unknown variable: {unknown}") {
		t.Fatalf("invalid override did not fall back with a warning: %+v", rendered)
	}
	failures := engine.ValidateOverrides(map[string]string{"app_name": "Jokes", "app_url": "https://example.test", "fqdn": "example.test", "unknown": "must-not-allow"})
	if len(failures) != 1 || !strings.Contains(failures[0].Error(), "Unknown variable: {unknown}") {
		t.Fatalf("dry-run validation errors = %v", failures)
	}
}

func TestEmailTemplateParserRejectsMalformedAndEmptyTemplates(t *testing.T) {
	allowed := map[string]struct{}{"fqdn": {}}
	for _, test := range []struct {
		name string
		text string
		want string
	}{
		{name: "missing header", text: "hello", want: "invalid template syntax"},
		{name: "missing separator", text: "Subject: Hello\nBody", want: "missing --- separator"},
		{name: "empty subject", text: "Subject: \n---\nBody", want: "Subject cannot be empty"},
		{name: "empty body", text: "Subject: Hello\n---\n  \n", want: "Body cannot be empty"},
		{name: "unclosed variable", text: "Subject: Hello\n---\n{fqdn", want: "invalid template syntax"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseEmailTemplate(test.text, allowed)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("parseEmailTemplate() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestUnknownEmailTemplateVariableSuggestsClosestName(t *testing.T) {
	err := validateTemplateVariables(emailTemplate{subject: "Subject", body: "Hello {app_nam}"}, templateVariables("test"))
	if err == nil || err.Error() != "Unknown variable: {app_nam}. Did you mean {app_name}?" {
		t.Fatalf("template variable diagnostic = %v", err)
	}
}
