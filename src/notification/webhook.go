package notification

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/google/uuid"
)

type WebhookEndpoint struct {
	Transport string
	URL       string
	Secret    string
}

type WebhookEvent struct {
	Role        string
	Event       string
	Subject     string
	Body        string
	Severity    string
	Timestamp   time.Time
	ProjectName string
	Version     string
	AppURL      string
	TrackingID  string
}

type WebhookDispatcher struct {
	client *http.Client
}

var webhookFailureLogState = struct {
	sync.Mutex
	last map[string]time.Time
}{last: make(map[string]time.Time)}

func NewWebhookDispatcher(client *http.Client) *WebhookDispatcher {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &WebhookDispatcher{client: client}
}

// Deliver sends one signed event to one configured transport.
func (dispatcher *WebhookDispatcher) Deliver(ctx context.Context, endpoint WebhookEndpoint, event WebhookEvent) error {
	requestID, err := uuid.NewV7()
	if err != nil {
		return errors.New("generate webhook request ID")
	}
	return dispatcher.deliver(ctx, endpoint, event, requestID.String())
}

// DeliverWithRetry sends immediately, then retries failures at the configured
// backoff intervals using the same event and idempotency ID.
func (dispatcher *WebhookDispatcher) DeliverWithRetry(ctx context.Context, endpoint WebhookEndpoint, event WebhookEvent) error {
	requestID, err := uuid.NewV7()
	if err != nil {
		return errors.New("generate webhook request ID")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC().Truncate(time.Second)
	}
	err = dispatcher.deliver(ctx, endpoint, event, requestID.String())
	if err == nil {
		return nil
	}
	logWebhookFailure(endpoint, event.Role, err)
	go dispatcher.retry(endpoint, event, requestID.String())
	return nil
}

func (dispatcher *WebhookDispatcher) retry(endpoint WebhookEndpoint, event WebhookEvent, requestID string) {
	for _, delay := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour} {
		time.Sleep(delay)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := dispatcher.deliverWithID(ctx, endpoint, event, requestID)
		cancel()
		if err == nil {
			return
		}
		logWebhookFailure(endpoint, event.Role, err)
	}
	logWebhookFailure(endpoint, event.Role, errors.New("retries exhausted; dropping event"))
}

func logWebhookFailure(endpoint WebhookEndpoint, role string, err error) {
	key := strings.ToLower(strings.TrimSpace(role)) + "." + strings.ToLower(strings.TrimSpace(endpoint.Transport))
	webhookFailureLogState.Lock()
	defer webhookFailureLogState.Unlock()
	if last := webhookFailureLogState.last[key]; time.Since(last) < time.Minute {
		return
	}
	webhookFailureLogState.last[key] = time.Now()
	log.Printf("WARN notify.webhook_failed role_transport=%s error=%q", key, err.Error())
}

func (dispatcher *WebhookDispatcher) deliver(ctx context.Context, endpoint WebhookEndpoint, event WebhookEvent, requestID string) error {
	if dispatcher == nil || dispatcher.client == nil {
		return errors.New("webhook dispatcher is unavailable")
	}
	if strings.TrimSpace(endpoint.Secret) == "" {
		return errors.New("webhook signing secret is empty")
	}
	parsed, err := url.Parse(strings.TrimSpace(endpoint.URL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return errors.New("webhook URL must be a valid HTTPS URL without user information")
	}
	transport := strings.ToLower(strings.TrimSpace(endpoint.Transport))
	if transport == "" {
		return errors.New("webhook transport is empty")
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now().UTC()
	}
	event.Timestamp = event.Timestamp.UTC().Truncate(time.Second)
	body, contentType, target, err := webhookRequest(transport, parsed, event)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), strings.NewReader(string(body)))
	if err != nil {
		return errors.New("create webhook request")
	}
	request.Header.Set("Content-Type", contentType)
	request.Header.Set("X-Webhook-Signature", "sha256="+webhookSignature(endpoint.Secret, body))
	request.Header.Set("X-Webhook-Timestamp", fmt.Sprintf("%d", time.Now().UTC().Unix()))
	request.Header.Set("X-Webhook-ID", requestID)
	request.Header.Set("X-Webhook-Event", event.Event)
	project := strings.TrimSpace(event.ProjectName)
	if project == "" {
		project = "application"
	}
	version := strings.TrimSpace(event.Version)
	if version == "" {
		version = "unknown"
	}
	appURL := strings.TrimRight(strings.TrimSpace(event.AppURL), "/")
	if appURL == "" {
		appURL = "https://localhost"
	}
	request.Header.Set("User-Agent", project+"/"+version+" (+"+appURL+")")
	client, err := outbound.Client(dispatcher.client)
	if err != nil {
		return fmt.Errorf("route webhook through configured outbound network: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("send %s webhook: %w", transport, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%s webhook returned HTTP %d", transport, response.StatusCode)
	}
	return nil
}

func (dispatcher *WebhookDispatcher) deliverWithID(ctx context.Context, endpoint WebhookEndpoint, event WebhookEvent, requestID string) error {
	return dispatcher.deliver(ctx, endpoint, event, requestID)
}

func webhookSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

type genericWebhookPayload struct {
	Role        string `json:"role"`
	Event       string `json:"event"`
	Subject     string `json:"subject"`
	Body        string `json:"body"`
	Severity    string `json:"severity"`
	Timestamp   string `json:"timestamp"`
	ProjectName string `json:"project_name"`
	Version     string `json:"project_version"`
	AppURL      string `json:"app_url"`
	TrackingID  string `json:"tracking_id,omitempty"`
}

func webhookRequest(transport string, target *url.URL, event WebhookEvent) ([]byte, string, *url.URL, error) {
	severity := strings.ToLower(strings.TrimSpace(event.Severity))
	if severity != "info" && severity != "warning" && severity != "critical" {
		return nil, "", nil, errors.New("webhook severity must be info, warning, or critical")
	}
	payload := genericWebhookPayload{
		Role: event.Role, Event: event.Event, Subject: event.Subject, Body: event.Body,
		Severity: severity, Timestamp: event.Timestamp.Format(time.RFC3339),
		ProjectName: event.ProjectName, Version: event.Version, AppURL: event.AppURL, TrackingID: event.TrackingID,
	}
	encodeJSON := func(value any) ([]byte, string, *url.URL, error) {
		body, err := json.Marshal(value)
		return body, "application/json", target, err
	}
	switch transport {
	case "generic":
		return encodeJSON(payload)
	case "discord":
		return encodeJSON(struct {
			Content  string `json:"content"`
			Username string `json:"username"`
		}{Content: event.Subject + "\n" + event.Body, Username: event.ProjectName})
	case "slack", "mattermost":
		return encodeJSON(struct {
			Text string `json:"text"`
		}{Text: event.Subject + "\n" + event.Body})
	case "telegram":
		if !strings.Contains(target.Path, "/bot") || strings.TrimSpace(target.Query().Get("chat_id")) == "" {
			return nil, "", nil, errors.New("telegram webhook requires a bot sendMessage URL and chat_id")
		}
		values := target.Query()
		values.Set("text", event.Subject+"\n"+event.Body)
		target.RawQuery = values.Encode()
		return nil, "application/x-www-form-urlencoded", target, nil
	case "pushover":
		query := target.Query()
		user := query.Get("user")
		token := query.Get("token")
		if user == "" || token == "" {
			return nil, "", nil, errors.New("pushover webhook requires user and token query parameters")
		}
		values := url.Values{"user": {user}, "token": {token}, "title": {event.Subject}, "message": {event.Body}}
		priority := "0"
		if severity == "critical" {
			priority = "1"
		}
		values.Set("priority", priority)
		target.RawQuery = ""
		return []byte(values.Encode()), "application/x-www-form-urlencoded", target, nil
	case "gotify":
		query := target.Query()
		if strings.TrimSpace(query.Get("token")) == "" {
			return nil, "", nil, errors.New("gotify webhook requires a token query parameter")
		}
		if !strings.HasSuffix(strings.TrimRight(target.Path, "/"), "/message") {
			target.Path = strings.TrimRight(target.Path, "/") + "/message"
		}
		priority := 2
		switch severity {
		case "warning":
			priority = 5
		case "critical":
			priority = 8
		}
		return encodeJSON(struct {
			Title    string `json:"title"`
			Message  string `json:"message"`
			Priority int    `json:"priority"`
		}{Title: event.Subject, Message: event.Body, Priority: priority})
	default:
		return nil, "", nil, fmt.Errorf("unsupported webhook transport %q", transport)
	}
}
