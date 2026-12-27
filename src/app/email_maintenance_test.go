package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/notification"
)

func TestParseEmailMaintenanceArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantDry  bool
		wantTo   string
		wantFail bool
	}{
		{name: "dry run", args: []string{"test", "--dry-run"}, wantDry: true},
		{name: "explicit recipient", args: []string{"test", "--to", "ops@example.test"}, wantTo: "ops@example.test"},
		{name: "recipient and dry run rejected", args: []string{"test", "--to", "ops@example.test", "--dry-run"}, wantFail: true},
		{name: "missing recipient", args: []string{"test", "--to"}, wantFail: true},
		{name: "unknown option", args: []string{"test", "--force"}, wantFail: true},
		{name: "wrong command", args: []string{"send"}, wantFail: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dryRun, recipient, err := parseEmailMaintenanceArgs(test.args)
			if (err != nil) != test.wantFail {
				t.Fatalf("parseEmailMaintenanceArgs() error = %v", err)
			}
			if err == nil && (dryRun != test.wantDry || recipient != test.wantTo) {
				t.Fatalf("parseEmailMaintenanceArgs() = %v, %q; want %v, %q", dryRun, recipient, test.wantDry, test.wantTo)
			}
		})
	}
}

func TestRenderEmailTemplatePreviews(t *testing.T) {
	configuration := &config.ServerConfig{}
	configuration.Server.Title = "Jokes"
	configuration.Server.FQDN = "jokes.example.test"
	values := emailTemplateSampleValues(configuration)
	var stdout, stderr bytes.Buffer
	status, err := renderEmailTemplatePreviews(notification.NewTemplateEngine(""), values, &stdout, &stderr)
	if err != nil || status != 0 {
		t.Fatalf("renderEmailTemplatePreviews() = %d, %v; stderr=%s", status, err, stderr.String())
	}
	for _, name := range notification.EmailTemplateNames() {
		if !strings.Contains(stdout.String(), "Template: "+name+"\nSubject: ") {
			t.Errorf("preview output omits %q", name)
		}
	}
	if !strings.Contains(stdout.String(), "https://jokes.example.test") {
		t.Fatal("preview output omits the sample application URL")
	}
}

func TestRenderEmailTemplatePreviewsReportsEveryInvalidOverride(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"test", "startup"} {
		if err := os.WriteFile(filepath.Join(directory, name+".txt"), []byte("Subject: {unknown_"+name+"}\n---\nBody"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stdout, stderr bytes.Buffer
	status, err := renderEmailTemplatePreviews(notification.NewTemplateEngine(directory), emailTemplateSampleValues(&config.ServerConfig{}), &stdout, &stderr)
	if err != nil || status != 65 {
		t.Fatalf("renderEmailTemplatePreviews() = %d, %v", status, err)
	}
	for _, name := range []string{"test", "startup"} {
		if !strings.Contains(stderr.String(), "template "+name+": Unknown variable") {
			t.Errorf("validation output omits invalid %q template: %s", name, stderr.String())
		}
	}
	if !strings.Contains(stdout.String(), "Template: test\nSubject: Test Email") {
		t.Fatal("invalid override did not fall back to its embedded preview")
	}
}

type fakeEmailTestTransport struct {
	testErr  error
	sendErr  error
	tested   int
	messages []notification.Message
}

func (transport *fakeEmailTestTransport) TestConnection(context.Context) error {
	transport.tested++
	return transport.testErr
}

func (transport *fakeEmailTestTransport) Send(_ context.Context, message notification.Message) error {
	transport.messages = append(transport.messages, message)
	return transport.sendErr
}

func TestSendEmailTestRequiresWorkingSMTPAndPrefixesSubject(t *testing.T) {
	transport := &fakeEmailTestTransport{}
	rendered := notification.RenderedTemplate{Name: "test", Subject: "Test Email - Jokes", Text: "sample", HTML: "<p>sample</p>"}
	if err := sendEmailTest(context.Background(), transport, "ops@example.test", "[TEST] Test Email - Jokes", rendered); err != nil {
		t.Fatal(err)
	}
	if transport.tested != 1 || len(transport.messages) != 1 {
		t.Fatalf("SMTP calls: tested=%d messages=%d", transport.tested, len(transport.messages))
	}
	message := transport.messages[0]
	if message.To != "ops@example.test" || message.Subject != "[TEST] Test Email - Jokes" || message.Text != "sample" || message.HTML != "<p>sample</p>" {
		t.Fatalf("sent test message = %+v", message)
	}
	transport.testErr = errors.New("relay unreachable")
	if err := sendEmailTest(context.Background(), transport, "ops@example.test", "[TEST] Test Email", rendered); err == nil {
		t.Fatal("unreachable SMTP relay was accepted")
	}
	if len(transport.messages) != 1 {
		t.Fatal("message was sent without a successful SMTP check")
	}
}

func TestAppendEmailTestAudit(t *testing.T) {
	logDirectory := t.TempDir()
	t.Setenv("LOG_DIR", logDirectory)
	configuration := &config.ServerConfig{}
	if err := appendEmailTestAudit(configuration, "ops@example.test", "[TEST] Test Email"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(logDirectory, "audit.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"notification.email_test", "ops@example.test", "[TEST] Test Email"} {
		if !strings.Contains(string(data), expected) {
			t.Errorf("audit event omits %q", expected)
		}
	}
}
