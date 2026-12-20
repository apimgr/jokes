package metrics

import (
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type logEntry struct {
	timestamp time.Time
	level     string
	message   string
}

// LokiBuffer keeps a bounded, sanitized view of recent structured logs.
type LokiBuffer struct {
	mu         sync.Mutex
	entries    []logEntry
	maxEntries int
	maxAge     time.Duration
}

type LokiLogWriter struct {
	Output io.Writer
	Buffer *LokiBuffer
}

func NewLokiLogWriter(output io.Writer, buffer *LokiBuffer) io.Writer {
	return &LokiLogWriter{Output: output, Buffer: buffer}
}

func (w *LokiLogWriter) Write(data []byte) (int, error) {
	if w.Output != nil {
		written, err := w.Output.Write(data)
		if err != nil {
			return written, err
		}
		if written != len(data) {
			return written, io.ErrShortWrite
		}
	}
	if w.Buffer != nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			level := "info"
			upper := strings.ToUpper(line)
			for _, candidate := range []string{"DEBUG", "INFO", "WARN", "ERROR", "FATAL"} {
				if strings.Contains(upper, candidate) {
					level = strings.ToLower(candidate)
					break
				}
			}
			w.Buffer.Add(time.Now(), level, line)
		}
	}
	return len(data), nil
}

// NewLokiBuffer creates a bounded log buffer; zero values select safe defaults.
func NewLokiBuffer(maxEntries int, maxAge time.Duration) *LokiBuffer {
	if maxEntries <= 0 {
		maxEntries = 1000
	}
	if maxAge <= 0 {
		maxAge = time.Hour
	}
	return &LokiBuffer{maxEntries: maxEntries, maxAge: maxAge}
}

// Add records one structured log line after credential redaction.
func (b *LokiBuffer) Add(timestamp time.Time, level, message string) {
	if b == nil {
		return
	}
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	switch level {
	case "debug", "info", "warn", "error", "fatal":
	default:
		level = "info"
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if timestamp.Before(time.Now().Add(-b.maxAge)) {
		return
	}
	b.prune(time.Now())
	entry := logEntry{timestamp: timestamp.UTC(), level: level, message: SanitizeLogMessage(message)}
	index := sort.Search(len(b.entries), func(i int) bool { return !b.entries[i].timestamp.Before(entry.timestamp) })
	b.entries = append(b.entries, logEntry{})
	copy(b.entries[index+1:], b.entries[index:])
	b.entries[index] = entry
	if overflow := len(b.entries) - b.maxEntries; overflow > 0 {
		b.entries = append([]logEntry(nil), b.entries[overflow:]...)
	}
}

func (b *LokiBuffer) prune(now time.Time) {
	cutoff := now.Add(-b.maxAge)
	first := 0
	for first < len(b.entries) && b.entries[first].timestamp.Before(cutoff) {
		first++
	}
	if first > 0 {
		b.entries = append([]logEntry(nil), b.entries[first:]...)
	}
}

type lokiResponse struct {
	Streams []lokiStream `json:"streams"`
}
type lokiStream struct {
	Stream map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

// LokiHandler serves recent records in the Loki push API stream JSON shape.
func LokiHandler(buffer *LokiBuffer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entries := make([]logEntry, 0)
		if buffer != nil {
			buffer.mu.Lock()
			buffer.prune(time.Now())
			entries = append(entries, buffer.entries...)
			buffer.mu.Unlock()
		}
		response := lokiResponse{Streams: []lokiStream{}}
		if len(entries) > 0 {
			stream := lokiStream{Stream: map[string]string{"app": "jokes", "source": "server"}, Values: make([][2]string, 0, len(entries))}
			for _, entry := range entries {
				line, err := json.Marshal(map[string]string{"level": entry.level, "message": entry.message})
				if err != nil {
					continue
				}
				stream.Values = append(stream.Values, [2]string{formatUnixNano(entry.timestamp), string(line)})
			}
			response.Streams = append(response.Streams, stream)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(response)
	})
}

func formatUnixNano(value time.Time) string { return strconv.FormatInt(value.UnixNano(), 10) }

type dashboardVariable struct {
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	Label    string            `json:"label"`
	PluginID string            `json:"pluginId,omitempty"`
	Query    string            `json:"query,omitempty"`
	Current  map[string]string `json:"current,omitempty"`
	Hide     int               `json:"hide"`
}

type dashboardTarget struct {
	Expr         string `json:"expr"`
	LegendFormat string `json:"legendFormat,omitempty"`
	RefID        string `json:"refId"`
}

type dashboardPanel struct {
	ID         int               `json:"id"`
	Title      string            `json:"title"`
	Type       string            `json:"type"`
	GridPos    map[string]int    `json:"gridPos"`
	Datasource map[string]string `json:"datasource"`
	Targets    []dashboardTarget `json:"targets"`
}

// GrafanaHandler serves an importable dashboard with a Prometheus datasource
// template variable and panels for all applicable metric categories.
func GrafanaHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		queries := []struct {
			title string
			kind  string
			expr  string
		}{
			{"HTTP Requests", "timeseries", `sum by (method, status) (rate(jokes_http_requests_total[5m]))`},
			{"HTTP Request Duration", "timeseries", `histogram_quantile(0.95, sum by (le, path) (rate(jokes_http_request_duration_seconds_bucket[5m])))`},
			{"HTTP Request Size", "timeseries", `histogram_quantile(0.95, sum by (le, path) (rate(jokes_http_request_size_bytes_bucket[5m])))`},
			{"HTTP Response Size", "timeseries", `histogram_quantile(0.95, sum by (le, path) (rate(jokes_http_response_size_bytes_bucket[5m])))`},
			{"HTTP Active Requests", "timeseries", `jokes_http_active_requests`},
			{"Database Queries", "timeseries", `sum by (operation, table) (rate(jokes_db_queries_total[5m]))`},
			{"Database Query Duration", "timeseries", `histogram_quantile(0.95, sum by (le, operation, table) (rate(jokes_db_query_duration_seconds_bucket[5m])))`},
			{"Database Connections Open", "timeseries", `jokes_db_connections_open`},
			{"Database Connections In Use", "timeseries", `jokes_db_connections_in_use`},
			{"Database Errors", "timeseries", `sum by (operation, error_type) (rate(jokes_db_errors_total[5m]))`},
			{"Database Busy Retries", "timeseries", `rate(jokes_db_busy_total[5m])`},
			{"Database Write Wait", "timeseries", `histogram_quantile(0.95, rate(jokes_db_write_wait_seconds_bucket[5m]))`},
			{"Authentication Attempts", "timeseries", `sum by (method, status) (rate(jokes_auth_attempts_total[5m]))`},
			{"Active Owner Tokens", "timeseries", `jokes_owner_tokens_active`},
			{"Scheduler Task Runs", "timeseries", `sum by (task, status) (rate(jokes_scheduler_tasks_total[5m]))`},
			{"Scheduler Task Duration", "timeseries", `histogram_quantile(0.95, sum by (le, task) (rate(jokes_scheduler_task_duration_seconds_bucket[5m])))`},
			{"Scheduler Tasks Running", "timeseries", `jokes_scheduler_tasks_running`},
			{"Scheduler Last Run", "timeseries", `jokes_scheduler_last_run_timestamp`},
			{"Rate Limited Requests", "timeseries", `sum by (limit, status) (rate(jokes_ratelimit_requests_total[5m]))`},
			{"Rate Limit Blocks", "timeseries", `sum by (limit) (rate(jokes_ratelimit_blocked_total[5m]))`},
			{"Total Jokes", "stat", `jokes_items_total`},
			{"Active Jokes", "stat", `jokes_items_active`},
			{"System CPU Usage", "gauge", `jokes_system_cpu_usage_percent`},
			{"System Memory Usage", "gauge", `jokes_system_memory_usage_percent`},
			{"System Memory Used", "timeseries", `jokes_system_memory_used_bytes`},
			{"System Memory Total", "stat", `jokes_system_memory_total_bytes`},
			{"System Disk Usage", "timeseries", `jokes_system_disk_usage_percent`},
			{"System Disk Used", "timeseries", `jokes_system_disk_used_bytes`},
			{"System Disk Total", "stat", `jokes_system_disk_total_bytes`},
			{"Cache Hits", "timeseries", `sum by (cache) (rate(jokes_cache_hits_total[5m]))`},
			{"Cache Misses", "timeseries", `sum by (cache) (rate(jokes_cache_misses_total[5m]))`},
			{"Cache Evictions", "timeseries", `sum by (cache) (rate(jokes_cache_evictions_total[5m]))`},
			{"Cache Size", "timeseries", `jokes_cache_size`},
			{"Cache Bytes", "timeseries", `jokes_cache_bytes`},
			{"Application Build", "stat", `jokes_app_info`},
			{"Application Uptime", "stat", `jokes_app_uptime_seconds`},
			{"Application Start Time", "stat", `jokes_app_start_timestamp`},
			{"Go Goroutines", "timeseries", `jokes_go_goroutines`},
			{"Go Heap Allocated", "timeseries", `jokes_go_mem_alloc_bytes`},
			{"Go Memory System", "timeseries", `jokes_go_mem_sys_bytes`},
			{"Go GC Runs", "timeseries", `rate(jokes_go_gc_runs_total[5m])`},
			{"Go GC Pause Time", "timeseries", `rate(jokes_go_gc_pause_total_seconds[5m])`},
			{"Tor Enabled", "stat", `jokes_tor_enabled`},
			{"Tor Process Running", "stat", `jokes_tor_running`},
			{"Tor Circuit Established", "stat", `jokes_tor_circuit_established`},
			{"Tor Hidden Service Requests", "timeseries", `rate(jokes_tor_requests_total[5m])`},
		}
		panels := make([]dashboardPanel, 0, len(queries))
		for index, query := range queries {
			panels = append(panels, panel(index+1, query.title, query.kind, index%3*8, index/3*8, query.expr))
		}
		dashboard := map[string]any{
			"id": nil, "uid": "jokes-metrics", "title": "Jokes Metrics", "schemaVersion": 42,
			"version": 1, "refresh": "30s", "time": map[string]string{"from": "now-6h", "to": "now"},
			"editable": true, "panels": panels,
			"templating": map[string]any{"list": []dashboardVariable{{Name: "DS_PROMETHEUS", Type: "datasource", Label: "Prometheus", PluginID: "prometheus", Current: map[string]string{"text": "Prometheus", "value": "Prometheus"}, Hide: 0}}},
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(dashboard)
	})
}

func panel(id int, title, kind string, x, y int, expression string) dashboardPanel {
	return dashboardPanel{ID: id, Title: title, Type: kind, GridPos: map[string]int{"h": 8, "w": 8, "x": x, "y": y}, Datasource: map[string]string{"type": "prometheus", "uid": "${DS_PROMETHEUS}"}, Targets: []dashboardTarget{{Expr: expression, RefID: "A"}}}
}
