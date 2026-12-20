package metrics

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/cache"
)

func newTestMetrics(t *testing.T) *Metrics {
	t.Helper()
	m, err := New(Options{Project: "jokes", Version: "test", Commit: "abc", BuildDate: "2026-01-01", IncludeRuntime: true, IncludeSystem: true})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return m
}

func TestNormalizePathBoundsIdentifiers(t *testing.T) {
	got := NormalizePath("/api/v1/jokes/123/9f8c4e2a-7d5b-4c1a-8b2d-3e4f5a6b7c8d")
	if got != "/api/v1/jokes/:id/:id" {
		t.Fatalf("NormalizePath() = %q", got)
	}
}

func TestPrometheusHandlerIncludesApplicationInfoAndRequestCounters(t *testing.T) {
	m := newTestMetrics(t)
	m.HTTPRequestsTotal.WithLabelValues("GET", "/api/v1/jokes", "200").Inc()
	m.HTTPRequestDuration.WithLabelValues("GET", "/api/v1/jokes").Observe(0.01)
	m.SetTorState(true, true, true)
	m.RecordTorRequest()
	response := httptest.NewRecorder()
	m.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()
	for _, expected := range []string{"jokes_app_info", "jokes_app_start_timestamp", "jokes_http_requests_total", "jokes_db_busy_total", "jokes_owner_tokens_active{kind=\"primary\"}", "jokes_tor_enabled 1", "jokes_tor_running 1", "jokes_tor_circuit_established 1", "jokes_tor_requests_total 1"} {
		if !strings.Contains(body, expected) {
			t.Errorf("Prometheus output missing %q", expected)
		}
	}
	if response.Header().Get("Content-Type") == "" {
		t.Error("Prometheus Content-Type is empty")
	}
}

func TestMetricsMiddlewareCountsHealthAndMetricsRequests(t *testing.T) {
	m := newTestMetrics(t)
	handler := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	for _, path := range []string{"/healthz", "/server/metrics"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s returned HTTP %d", path, response.Code)
		}
	}
	response := httptest.NewRecorder()
	m.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, sample := range []string{
		`jokes_http_requests_total{method="GET",path="/healthz",status="200"} 1`,
		`jokes_http_requests_total{method="GET",path="/server/metrics",status="200"} 1`,
	} {
		if !strings.Contains(response.Body.String(), sample) {
			t.Errorf("metrics output missing request sample %q", sample)
		}
	}
}

func TestMemoryCacheOperationsPopulateCacheMetrics(t *testing.T) {
	m := newTestMetrics(t)
	store := cache.NewMemoryStore()
	store.SetMetricsObserver(m, "derived")
	if err := store.Set(context.Background(), "key", map[string]string{"value": "test"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	var value map[string]string
	if err := store.Get(context.Background(), "key", &value); err != nil {
		t.Fatal(err)
	}
	if err := store.Get(context.Background(), "missing", &value); err != cache.ErrCacheMiss {
		t.Fatalf("missing cache read error = %v", err)
	}
	response := httptest.NewRecorder()
	m.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/metrics", nil))
	for _, sample := range []string{
		`jokes_cache_hits_total{cache="derived"} 1`,
		`jokes_cache_misses_total{cache="derived"} 1`,
		`jokes_cache_size{cache="derived"} 1`,
		`jokes_cache_bytes{cache="derived"}`,
	} {
		if !strings.Contains(response.Body.String(), sample) {
			t.Errorf("metrics output missing cache sample %q", sample)
		}
	}
}

func TestSchedulerFailuresUseDocumentedErrorStatus(t *testing.T) {
	m := newTestMetrics(t)
	m.RecordSchedulerTask("backup_daily", "failed", time.Second, time.Now())
	response := httptest.NewRecorder()
	m.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := response.Body.String()
	if !strings.Contains(body, `jokes_scheduler_tasks_total{`) || !strings.Contains(body, `status="error"`) || !strings.Contains(body, `task="backup_daily"`) {
		t.Fatalf("failed scheduler task did not use error status label: %s", body)
	}
	if strings.Contains(body, `status="other"`) {
		t.Fatal("failed scheduler task used the other status label")
	}
}

func TestAuthHandlerRequiresHeaderToken(t *testing.T) {
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) })
	handler := AuthHandler("private-token", false, next)

	request := httptest.NewRequest(http.MethodGet, "/metrics?token=private-token", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || called {
		t.Fatalf("query token request status=%d called=%t", response.Code, called)
	}

	request = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer private-token")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || !called {
		t.Fatalf("valid bearer request status=%d called=%t", response.Code, called)
	}
}

func TestAuthHandlerEmptyTokenForbidden(t *testing.T) {
	handler := AuthHandler("", false, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("downstream called") }))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusForbidden || response.Body.Len() != 0 {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestMiddlewareRecordsNormalizedRequestAndResponseSizes(t *testing.T) {
	m := newTestMetrics(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	})
	handler := m.Middleware(next)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/jokes/123", bytes.NewBufferString("payload"))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	output := httptest.NewRecorder()
	m.PrometheusHandler().ServeHTTP(output, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, expected := range []string{`path="/api/v1/jokes/:id",status="201"`, `jokes_http_request_size_bytes_count{method="POST",path="/api/v1/jokes/:id"} 1`, `jokes_http_response_size_bytes_count{method="POST",path="/api/v1/jokes/:id"} 1`} {
		if !strings.Contains(output.Body.String(), expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}
}

func TestLokiBufferBoundsAndRedactsSecrets(t *testing.T) {
	buffer := NewLokiBuffer(1, time.Hour)
	now := time.Now().UTC()
	buffer.Add(now, "info", `Authorization: Bearer abc123 password="hunter2" URL=https://example.test/callback?session=session-secret&code=oauth-secret&api_key=key-secret`)
	buffer.Add(now.Add(time.Second), "error", `token=second-secret`)
	response := httptest.NewRecorder()
	LokiHandler(buffer).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/metrics/loki", nil))
	body := response.Body.String()
	for _, secret := range []string{"abc123", "hunter2", "session-secret", "oauth-secret", "key-secret", "second-secret"} {
		if strings.Contains(body, secret) {
			t.Fatalf("Loki output exposed credentials: %s", body)
		}
	}
	var parsed struct {
		Streams []struct {
			Values [][2]string `json:"values"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode Loki response: %v", err)
	}
	if len(parsed.Streams) != 1 || len(parsed.Streams[0].Values) != 1 {
		t.Fatalf("unexpected bounded Loki streams: %+v", parsed.Streams)
	}
}

func TestGrafanaDashboardCoversEveryMetricFamily(t *testing.T) {
	response := httptest.NewRecorder()
	GrafanaHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/metrics/grafana", nil))
	var dashboard struct {
		SchemaVersion int `json:"schemaVersion"`
		Panels        []struct {
			Type    string `json:"type"`
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &dashboard); err != nil {
		t.Fatal(err)
	}
	if len(dashboard.Panels) < 44 {
		t.Fatalf("dashboard contains %d panels, want one panel for every exported metric family", len(dashboard.Panels))
	}
	if dashboard.SchemaVersion != 42 {
		t.Errorf("Grafana schemaVersion = %d, want 42", dashboard.SchemaVersion)
	}
	panelTypes := make(map[string]bool)
	var queries strings.Builder
	for _, panel := range dashboard.Panels {
		panelTypes[panel.Type] = true
		for _, target := range panel.Targets {
			queries.WriteString(target.Expr)
			queries.WriteByte('\n')
		}
	}
	for _, panelType := range []string{"timeseries", "stat", "gauge"} {
		if !panelTypes[panelType] {
			t.Errorf("Grafana dashboard has no %s panel", panelType)
		}
	}
	for _, family := range []string{"http_requests_total", "db_queries_total", "auth_attempts_total", "scheduler_tasks_total", "system_cpu_usage_percent", "cache_hits_total", "go_goroutines", "items_total", "tor_enabled", "tor_running", "tor_circuit_established", "tor_requests_total"} {
		if !strings.Contains(queries.String(), family) {
			t.Errorf("Grafana dashboard query set is missing metric family %s", family)
		}
	}
}

func TestLokiLogWriterRedactsCapturedLogsAndPreservesOutput(t *testing.T) {
	var output bytes.Buffer
	buffer := NewLokiBuffer(10, time.Hour)
	writer := NewLokiLogWriter(&output, buffer)
	line := []byte("WARN Authorization: Bearer private-secret password=hidden\n")
	if n, err := writer.Write(line); err != nil || n != len(line) {
		t.Fatalf("Write() = %d, %v", n, err)
	}
	if output.String() != string(line) {
		t.Fatalf("original log output = %q", output.String())
	}
	response := httptest.NewRecorder()
	LokiHandler(buffer).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(response.Body.String(), "private-secret") || strings.Contains(response.Body.String(), "hidden") {
		t.Fatalf("captured Loki output contains credentials: %s", response.Body.String())
	}
}

func TestGrafanaDashboardCoversRequiredCategories(t *testing.T) {
	response := httptest.NewRecorder()
	GrafanaHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/grafana", nil))
	body := response.Body.String()
	for _, expected := range []string{"DS_PROMETHEUS", "jokes_http_requests_total", "jokes_db_connections_open", "jokes_cache_hits_total", "jokes_scheduler_tasks_total", "jokes_system_memory_usage_percent", "jokes_items_total"} {
		if !strings.Contains(body, expected) {
			t.Errorf("Grafana dashboard missing %q", expected)
		}
	}
}
