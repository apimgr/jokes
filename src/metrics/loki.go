package metrics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
)

const (
	defaultLokiQueueSize = 10000
	defaultLokiBatchSize = 1000
	defaultLokiFlush     = time.Second
)

// LokiOptions configures an asynchronous Loki push sink.
type LokiOptions struct {
	Enabled       bool
	URL           string
	BearerToken   string
	Username      string
	Password      string
	Tenant        string
	Service       string
	Environment   string
	ForwardDebug  bool
	RedactValues  []string
	QueueSize     int
	BatchSize     int
	FlushInterval time.Duration
	HTTPClient    *http.Client
}

// LokiDeliveryStatus is the read-only public delivery state.
type LokiDeliveryStatus struct {
	Enabled         bool       `json:"enabled"`
	State           string     `json:"state"`
	QueueDepth      int        `json:"queue_depth"`
	LastSuccessAt   *time.Time `json:"last_success_at"`
	LastFailureCode *string    `json:"last_failure_code"`
}

type lokiItem struct {
	timestamp time.Time
	level     string
	line      string
}

// LokiSink queues sanitized log records and delivers them in bounded batches.
type LokiSink struct {
	deliveryMu    sync.Mutex
	mu            sync.Mutex
	options       LokiOptions
	state         string
	lastSuccess   *time.Time
	lastFailure   *string
	started       bool
	items         chan lokiItem
	wake          chan struct{}
	done          chan struct{}
	batchSize     int
	flushInterval time.Duration
}

// NewLokiSink validates the configured URL and creates a bounded sink.
func NewLokiSink(options LokiOptions) (*LokiSink, error) {
	if options.Service == "" {
		options.Service = "jokes"
	}
	if options.QueueSize <= 0 {
		options.QueueSize = defaultLokiQueueSize
	}
	if options.BatchSize <= 0 || options.BatchSize > options.QueueSize {
		options.BatchSize = defaultLokiBatchSize
	}
	if options.FlushInterval <= 0 {
		options.FlushInterval = defaultLokiFlush
	}
	if options.Enabled && strings.TrimSpace(options.URL) == "" {
		return nil, errors.New("metrics.loki.url is required when Loki forwarding is enabled")
	}
	if options.HTTPClient == nil {
		options.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	options.HTTPClient = safeLokiHTTPClient(options.HTTPClient)
	if options.Enabled {
		if err := validateLokiURL(options.URL); err != nil {
			return nil, err
		}
	}
	state := "disabled"
	if options.Enabled {
		state = "idle"
	}
	return &LokiSink{options: options, state: state, items: make(chan lokiItem, options.QueueSize), wake: make(chan struct{}, 1), done: make(chan struct{}), batchSize: options.BatchSize, flushInterval: options.FlushInterval}, nil
}

func safeLokiHTTPClient(base *http.Client) *http.Client {
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func validateLokiURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || !strings.HasSuffix(parsed.Path, "/loki/api/v1/push") {
		return errors.New("metrics.loki.url must be a full Loki push URL ending in /loki/api/v1/push, without credentials, query, or fragment")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return errors.New("metrics.loki.url must use HTTP or HTTPS")
	}
	if parsed.Scheme == "http" {
		address, parseErr := netip.ParseAddr(parsed.Hostname())
		if parseErr != nil {
			return errors.New("metrics.loki.url may use HTTP only for a private or loopback IP address")
		}
		if !address.IsPrivate() && !address.IsLoopback() && !address.IsLinkLocalUnicast() {
			return errors.New("metrics.loki.url may use HTTP only for a private or loopback IP address")
		}
	}
	return nil
}

// Start launches the single bounded batch-delivery worker once.
func (s *LokiSink) Start(ctx context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go s.run(ctx)
}

// Write enqueues sanitized log lines without blocking the application logger.
func (s *LokiSink) Write(data []byte) (int, error) {
	if s == nil {
		return len(data), nil
	}
	s.mu.Lock()
	enabled, forwardDebug := s.options.Enabled, s.options.ForwardDebug
	if !enabled {
		s.mu.Unlock()
		return len(data), nil
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		item := lokiItem{timestamp: time.Now().UTC(), level: logLevel(line), line: SanitizeLogMessageWithSecrets(line, s.options.RedactValues)}
		if item.level == "debug" && !forwardDebug {
			continue
		}
		select {
		case s.items <- item:
		default:
			s.state = "error"
			code := "queue_full"
			s.lastFailure = &code
		}
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return len(data), nil
}

// SetRedactionSecrets replaces configured values removed before remote delivery.
func (s *LokiSink) SetRedactionSecrets(secrets []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.options.RedactValues = append([]string(nil), secrets...)
	s.mu.Unlock()
}

func logLevel(line string) string {
	upper := strings.ToUpper(line)
	for _, candidate := range []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"} {
		if strings.Contains(upper, candidate) {
			return strings.ToLower(candidate)
		}
	}
	return "info"
}

func formatUnixNano(value time.Time) string { return strconv.FormatInt(value.UnixNano(), 10) }

func (s *LokiSink) run(ctx context.Context) {
	defer close(s.done)
	ticker := time.NewTicker(s.flushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			if len(s.items) >= s.batchSize {
				s.flush(ctx)
			}
		case <-ticker.C:
			s.flush(ctx)
		}
	}
}

func (s *LokiSink) flush(ctx context.Context) {
	batch := make([]lokiItem, 0, s.batchSize)
	for len(batch) < s.batchSize {
		select {
		case item := <-s.items:
			batch = append(batch, item)
		default:
			goto send

		}
	}
send:
	if len(batch) == 0 {
		return
	}
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.mu.Lock()
	options := s.options
	if !options.Enabled {
		s.state = "disabled"
		s.mu.Unlock()
		return
	}
	s.state = "sending"
	s.mu.Unlock()
	if err := s.push(ctx, options, batch); err != nil {
		s.setFailure("delivery_failed")
		return
	}
	now := time.Now().UTC()
	s.mu.Lock()
	s.state = "idle"
	s.lastSuccess = &now
	s.lastFailure = nil
	s.mu.Unlock()
}

func (s *LokiSink) push(ctx context.Context, options LokiOptions, batch []lokiItem) error {
	grouped := make(map[string][][2]string)
	for _, item := range batch {
		encoded, err := json.Marshal(map[string]string{"level": item.level, "message": item.line})
		if err != nil {
			return err
		}
		grouped[item.level] = append(grouped[item.level], [2]string{formatUnixNano(item.timestamp), string(encoded)})
	}
	labels := map[string]string{"service": options.Service}
	if options.Environment != "" {
		labels["environment"] = options.Environment
	}
	levels := make([]string, 0, len(grouped))
	for level := range grouped {
		levels = append(levels, level)
	}
	sort.Strings(levels)
	streams := make([]lokiStream, 0, len(levels))
	for _, level := range levels {
		streamLabels := make(map[string]string, len(labels)+1)
		for key, value := range labels {
			streamLabels[key] = value
		}
		streamLabels["level"] = level
		streams = append(streams, lokiStream{Stream: streamLabels, Values: grouped[level]})
	}
	body, err := json.Marshal(lokiResponse{Streams: streams})
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, options.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	if options.BearerToken != "" {
		request.Header.Set("Authorization", "Bearer "+options.BearerToken)
	} else if options.Username != "" {
		request.SetBasicAuth(options.Username, options.Password)
	}
	if options.Tenant != "" {
		request.Header.Set("X-Scope-OrgID", options.Tenant)
	}
	client, err := outbound.Client(options.HTTPClient)
	if err != nil {
		return err
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096)); _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("loki returned HTTP %d", response.StatusCode)
	}
	return nil
}

// Status returns a snapshot that never contains the sink URL or credentials.
func (s *LokiSink) Status() LokiDeliveryStatus {
	if s == nil {
		return LokiDeliveryStatus{State: "disabled"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.options.Enabled {
		return LokiDeliveryStatus{State: "disabled"}
	}
	return LokiDeliveryStatus{Enabled: true, State: s.state, QueueDepth: len(s.items), LastSuccessAt: s.lastSuccess, LastFailureCode: s.lastFailure}
}

// Reconfigure replaces the sink target and credentials without restarting the worker.
func (s *LokiSink) Reconfigure(options LokiOptions) error {
	if s == nil {
		return errors.New("loki sink is nil")
	}
	if options.Service == "" {
		options.Service = "jokes"
	}
	if options.QueueSize <= 0 {
		options.QueueSize = cap(s.items)
	}
	if options.QueueSize != cap(s.items) {
		return errors.New("loki queue size cannot change after sink creation")
	}
	options.BatchSize = s.batchSize
	options.FlushInterval = s.flushInterval
	if options.HTTPClient == nil {
		s.mu.Lock()
		options.HTTPClient = s.options.HTTPClient
		s.mu.Unlock()
	}
	options.HTTPClient = safeLokiHTTPClient(options.HTTPClient)
	if options.Enabled {
		if err := validateLokiURL(options.URL); err != nil {
			return err
		}
	}
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	s.mu.Lock()
	wasEnabled := s.options.Enabled
	s.options = options
	if !options.Enabled {
		s.state = "disabled"
		s.lastFailure = nil
		for {
			select {
			case <-s.items:
			default:
				s.mu.Unlock()
				return nil
			}
		}
	}
	if !wasEnabled || s.state == "disabled" {
		s.state = "idle"
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return nil
}

func (s *LokiSink) setFailure(code string) {
	s.mu.Lock()
	if !s.options.Enabled {
		s.mu.Unlock()
		return
	}
	s.state = "error"
	s.lastFailure = &code
	s.mu.Unlock()
}

// Close stops the worker after the caller cancels its context.
func (s *LokiSink) Close() {
	if s == nil || !s.started {
		return
	}
	<-s.done
}

// LokiStatusHandler exposes the exact read-only delivery status contract.
func LokiStatusHandler(sink *LokiSink) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(sink.Status())
	})
}

var _ io.Writer = (*LokiSink)(nil)
