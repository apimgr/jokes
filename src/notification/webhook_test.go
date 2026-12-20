package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
)

func TestWebhookDispatcherSignsGenericPayload(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		mac := hmac.New(sha256.New, []byte("secret"))
		_, _ = mac.Write(body)
		wantSignature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if got := request.Header.Get("X-Webhook-Signature"); got != wantSignature {
			t.Errorf("signature = %q, want %q", got, wantSignature)
		}
		if request.Header.Get("X-Webhook-ID") == "" || request.Header.Get("X-Webhook-Timestamp") == "" {
			t.Error("signed request is missing delivery metadata")
		}
		var payload genericWebhookPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		if payload.Role != "security" || payload.TrackingID != "report-1" || payload.Timestamp != "2026-01-15T09:30:00Z" {
			t.Errorf("unexpected payload: %+v", payload)
		}
	}))
	defer server.Close()

	dispatcher := NewWebhookDispatcher(server.Client())
	err := dispatcher.Deliver(context.Background(), WebhookEndpoint{Transport: "generic", URL: server.URL, Secret: "secret"}, WebhookEvent{
		Role: "security", Event: "security.report_received", Subject: "Report received", Body: "Summary only",
		Severity: "warning", Timestamp: time.Date(2026, 1, 15, 10, 30, 0, 500, time.FixedZone("local", 3600)),
		TrackingID: "report-1",
	})
	if err != nil {
		t.Fatalf("Deliver() error = %v", err)
	}
}

func TestWebhookDispatcherRejectsInsecureOrUnsignedEndpoint(t *testing.T) {
	dispatcher := NewWebhookDispatcher(nil)
	event := WebhookEvent{Severity: "info", Event: "test"}
	if err := dispatcher.Deliver(context.Background(), WebhookEndpoint{Transport: "generic", URL: "http://example.test/hook", Secret: "secret"}, event); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("insecure URL error = %v", err)
	}
	if err := dispatcher.Deliver(context.Background(), WebhookEndpoint{Transport: "generic", URL: "https://example.test/hook"}, event); err == nil || !strings.Contains(err.Error(), "secret") {
		t.Fatalf("empty secret error = %v", err)
	}
}

func TestWebhookRequestAdaptsPushoverAndGotify(t *testing.T) {
	event := WebhookEvent{Subject: "Alert", Body: "Failure", Severity: "critical"}
	pushURL, _ := url.Parse("https://api.pushover.net/1/messages.json?user=u&token=t")
	pushBody, _, _, err := webhookRequest("pushover", pushURL, event)
	if err != nil {
		t.Fatal(err)
	}
	values, err := url.ParseQuery(string(pushBody))
	if err != nil || values.Get("priority") != "1" || values.Get("message") != "Failure" {
		t.Fatalf("Pushover form = %q, err = %v", pushBody, err)
	}
	gotifyURL, _ := url.Parse("https://gotify.example/token?token=x")
	gotifyBody, _, _, err := webhookRequest("gotify", gotifyURL, event)
	if err != nil || !strings.Contains(string(gotifyBody), `"priority":8`) {
		t.Fatalf("Gotify payload = %q, err = %v", gotifyBody, err)
	}
}

func TestWebhookRequestSupportsChatAndTelegramTransports(t *testing.T) {
	event := WebhookEvent{Role: "admin", Event: "backup.failed", Subject: "Backup failed", Body: "Check logs", Severity: "warning", Timestamp: time.Date(2026, 1, 15, 9, 30, 0, 0, time.UTC), ProjectName: "jokes"}
	for _, transport := range []string{"discord", "slack", "mattermost"} {
		target, _ := url.Parse("https://hooks.example.test/notify")
		body, contentType, gotTarget, err := webhookRequest(transport, target, event)
		if err != nil || contentType != "application/json" || gotTarget != target || !strings.Contains(string(body), "Backup failed\\nCheck logs") {
			t.Errorf("%s request = %q, %q, %v", transport, body, contentType, err)
		}
	}

	target, _ := url.Parse("https://api.telegram.org/bot123/sendMessage?chat_id=456")
	body, contentType, gotTarget, err := webhookRequest("telegram", target, event)
	if err != nil || body != nil || contentType != "application/x-www-form-urlencoded" || gotTarget.Query().Get("text") != "Backup failed\nCheck logs" {
		t.Fatalf("Telegram request = %q, %q, %v", body, contentType, err)
	}
}

func TestWebhookRequestRejectsInvalidPayloadOptions(t *testing.T) {
	target, _ := url.Parse("https://hooks.example.test/notify")
	if _, _, _, err := webhookRequest("generic", target, WebhookEvent{Severity: "urgent"}); err == nil {
		t.Fatal("invalid severity was accepted")
	}
	for _, test := range []struct {
		transport string
		target    string
	}{
		{transport: "telegram", target: "https://api.telegram.org/bot123/sendMessage"},
		{transport: "pushover", target: "https://api.pushover.net/1/messages.json?user=u"},
		{transport: "gotify", target: "https://gotify.example.test/message"},
		{transport: "unsupported", target: "https://hooks.example.test/notify"},
	} {
		parsed, _ := url.Parse(test.target)
		if _, _, _, err := webhookRequest(test.transport, parsed, WebhookEvent{Severity: "info"}); err == nil {
			t.Errorf("%s accepted invalid target %q", test.transport, test.target)
		}
	}
}

func TestWebhookDispatcherReportsHTTPFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	dispatcher := NewWebhookDispatcher(server.Client())
	err := dispatcher.Deliver(context.Background(), WebhookEndpoint{Transport: "generic", URL: server.URL, Secret: "secret"}, WebhookEvent{Severity: "info"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("Deliver() error = %v", err)
	}
}

func TestWebhookDispatcherFailsClosedWhenConfiguredTorIsUnavailable(t *testing.T) {
	t.Cleanup(func() { outbound.SetTorRoute(false, nil) })
	outbound.SetTorRoute(true, func() *http.Client { return nil })
	dispatcher := NewWebhookDispatcher(nil)
	err := dispatcher.Deliver(context.Background(), WebhookEndpoint{
		Transport: "generic", URL: "https://hooks.example.test/events", Secret: "secret",
	}, WebhookEvent{Event: "test", Severity: "info"})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "tor") || !strings.Contains(strings.ToLower(err.Error()), "unavailable") {
		t.Fatalf("Deliver() error = %v; want unavailable Tor route", err)
	}
}

func TestWebhookFailureLogRateLimit(t *testing.T) {
	endpoint := WebhookEndpoint{Transport: "generic"}
	logWebhookFailure(endpoint, "test-role", errors.New("first failure"))
	logWebhookFailure(endpoint, "test-role", errors.New("duplicate failure"))
}

func TestWebhookDispatcherRetryEntryPointsOnSuccess(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	dispatcher := NewWebhookDispatcher(server.Client())
	endpoint := WebhookEndpoint{Transport: "generic", URL: server.URL, Secret: "secret"}
	event := WebhookEvent{Severity: "info", Event: "retry-success"}
	if err := dispatcher.DeliverWithRetry(context.Background(), endpoint, event); err != nil {
		t.Fatalf("DeliverWithRetry() error = %v", err)
	}
	if err := dispatcher.deliverWithID(context.Background(), endpoint, event, "request-id"); err != nil {
		t.Fatalf("deliverWithID() error = %v", err)
	}
}
