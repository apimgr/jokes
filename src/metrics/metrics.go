// Package metrics exposes Prometheus instrumentation and protected monitoring
// handlers for the application.
package metrics

import (
	"errors"
	"math"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var (
	durationBuckets          = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	sizeBuckets              = []float64{100, 1_000, 10_000, 100_000, 1_000_000, 10_000_000}
	databaseDurationBuckets  = []float64{0.0001, 0.0005, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1}
	schedulerDurationBuckets = []float64{0.1, 0.5, 1, 5, 10, 30, 60, 300, 600}
)

// MetricsOptions controls metrics registration and optional collectors.
type MetricsOptions struct {
	Project         string
	Version         string
	Commit          string
	BuildDate       string
	IncludeRuntime  bool
	IncludeSystem   bool
	StartedAt       time.Time
	DurationBuckets []float64
	SizeBuckets     []float64
}

// Metrics owns an isolated registry so package users do not collide with other
// Prometheus registries in the same process.
type Metrics struct {
	Registry       *prometheus.Registry
	Started        time.Time
	gcMu           sync.Mutex
	lastNumGC      uint32
	lastPauseTotal uint64

	HTTPRequestsTotal     *prometheus.CounterVec
	HTTPRequestDuration   *prometheus.HistogramVec
	HTTPRequestSize       *prometheus.HistogramVec
	HTTPResponseSize      *prometheus.HistogramVec
	HTTPActiveRequests    prometheus.Gauge
	TorEnabled            prometheus.Gauge
	TorRunning            prometheus.Gauge
	TorCircuitEstablished prometheus.Gauge
	TorRequestsTotal      prometheus.Counter

	DBQueriesTotal     *prometheus.CounterVec
	DBQueryDuration    *prometheus.HistogramVec
	DBConnectionsOpen  prometheus.Gauge
	DBConnectionsInUse prometheus.Gauge
	DBErrors           *prometheus.CounterVec
	DBBusy             prometheus.Counter
	DBWriteWait        prometheus.Histogram
	CacheHits          *prometheus.CounterVec
	CacheMisses        *prometheus.CounterVec
	CacheEvictions     *prometheus.CounterVec
	CacheSize          *prometheus.GaugeVec
	CacheBytes         *prometheus.GaugeVec

	AuthAttempts          *prometheus.CounterVec
	OwnerTokensActive     *prometheus.GaugeVec
	SchedulerTasksTotal   *prometheus.CounterVec
	SchedulerTaskDuration *prometheus.HistogramVec
	SchedulerTasksRunning *prometheus.GaugeVec
	SchedulerLastRun      *prometheus.GaugeVec
	RateLimitRequests     *prometheus.CounterVec
	RateLimitBlocked      *prometheus.CounterVec
	ContactBlockedTotal   *prometheus.CounterVec
	RemoteLogDropped      prometheus.Counter
	ItemsTotal            prometheus.Gauge
	ItemsActive           prometheus.Gauge
	SystemCPUUsage        prometheus.Gauge
	SystemMemoryUsage     prometheus.Gauge
	SystemMemoryUsed      prometheus.Gauge
	SystemMemoryTotal     prometheus.Gauge
	SystemDiskUsage       *prometheus.GaugeVec
	SystemDiskUsed        *prometheus.GaugeVec
	SystemDiskTotal       *prometheus.GaugeVec

	AppInfo           *prometheus.GaugeVec
	AppUptime         prometheus.Gauge
	AppStartTimestamp prometheus.Gauge
	GoGoroutines      prometheus.Gauge
	GoMemAlloc        prometheus.Gauge
	GoMemSys          prometheus.Gauge
	GoGCRuns          prometheus.Counter
	GoGCPause         prometheus.Counter
}

// New registers the required metrics and initializes build and uptime gauges.
func New(options MetricsOptions) (*Metrics, error) {
	if options.Project == "" {
		return nil, errors.New("metrics project name is required")
	}
	if options.StartedAt.IsZero() {
		options.StartedAt = time.Now()
	}
	durationBuckets := normalizeBuckets(options.DurationBuckets, durationBuckets)
	sizeBuckets := normalizeBuckets(options.SizeBuckets, sizeBuckets)
	prefix := options.Project + "_"
	registry := prometheus.NewRegistry()
	m := &Metrics{Registry: registry, Started: options.StartedAt}
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: prefix + name, Help: help}, labels)
	}
	histogram := func(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: prefix + name, Help: help, Buckets: buckets}, labels)
	}
	gauge := func(name, help string) prometheus.Gauge {
		return prometheus.NewGauge(prometheus.GaugeOpts{Name: prefix + name, Help: help})
	}
	m.HTTPRequestsTotal = counter("http_requests_total", "Total number of HTTP requests", "method", "path", "status")
	m.HTTPRequestDuration = histogram("http_request_duration_seconds", "HTTP request duration in seconds", durationBuckets, "method", "path")
	m.HTTPRequestSize = histogram("http_request_size_bytes", "HTTP request size in bytes", sizeBuckets, "method", "path")
	m.HTTPResponseSize = histogram("http_response_size_bytes", "HTTP response size in bytes", sizeBuckets, "method", "path")
	m.HTTPActiveRequests = gauge("http_active_requests", "Number of active HTTP requests")
	m.TorEnabled = gauge("tor_enabled", "Whether a Tor binary is available for the hidden service")
	m.TorRunning = gauge("tor_running", "Whether the Tor process is running")
	m.TorCircuitEstablished = gauge("tor_circuit_established", "Whether Tor has established a circuit")
	m.TorRequestsTotal = prometheus.NewCounter(prometheus.CounterOpts{Name: prefix + "tor_requests_total", Help: "Total requests received through the Tor hidden service"})
	m.DBQueriesTotal = counter("db_queries_total", "Total number of database queries", "operation", "table")
	m.DBQueryDuration = histogram("db_query_duration_seconds", "Database query duration in seconds", databaseDurationBuckets, "operation", "table")
	m.DBConnectionsOpen = gauge("db_connections_open", "Number of open database connections")
	m.DBConnectionsInUse = gauge("db_connections_in_use", "Number of database connections in use")
	m.DBErrors = counter("db_errors_total", "Total number of database errors", "operation", "error_type")
	m.DBBusy = prometheus.NewCounter(prometheus.CounterOpts{Name: prefix + "db_busy_total", Help: "SQLite writes that hit a busy or locked error and were retried"})
	m.DBWriteWait = prometheus.NewHistogram(prometheus.HistogramOpts{Name: prefix + "db_write_wait_seconds", Help: "Time a write waited for the single write handle and file lock", Buckets: durationBuckets})
	m.CacheHits = counter("cache_hits_total", "Total cache hits", "cache")
	m.CacheMisses = counter("cache_misses_total", "Total cache misses", "cache")
	m.CacheEvictions = counter("cache_evictions_total", "Total cache evictions", "cache")
	m.CacheSize = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "cache_size", Help: "Current number of items in cache"}, []string{"cache"})
	m.CacheBytes = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "cache_bytes", Help: "Current cache size in bytes"}, []string{"cache"})
	m.AuthAttempts = counter("auth_attempts_total", "Total authentication attempts", "method", "status")
	m.OwnerTokensActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "owner_tokens_active", Help: "Number of active owner tokens"}, []string{"kind"})
	m.SchedulerTasksTotal = counter("scheduler_tasks_total", "Total scheduled task executions", "task", "status")
	m.SchedulerTaskDuration = histogram("scheduler_task_duration_seconds", "Scheduled task duration in seconds", schedulerDurationBuckets, "task")
	m.SchedulerTasksRunning = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "scheduler_tasks_running", Help: "Number of currently running scheduled tasks"}, []string{"task"})
	m.SchedulerLastRun = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "scheduler_last_run_timestamp", Help: "Unix timestamp of last task run"}, []string{"task"})
	m.RateLimitRequests = counter("ratelimit_requests_total", "Total rate-limited requests", "limit", "status")
	m.RateLimitBlocked = counter("ratelimit_blocked_total", "Requests blocked by rate limiter", "limit")
	m.ContactBlockedTotal = counter("contact_blocked_total", "Contact form rejections and silent drops", "reason")
	m.RemoteLogDropped = prometheus.NewCounter(prometheus.CounterOpts{Name: prefix + "remote_log_dropped_total", Help: "Remote log events dropped because a bounded delivery queue was full"})
	m.ItemsTotal = gauge("items_total", "Total number of jokes")
	m.ItemsActive = gauge("items_active", "Number of jokes updated in the last 24 hours")
	m.SystemCPUUsage = gauge("system_cpu_usage_percent", "Current CPU usage percentage")
	m.SystemMemoryUsage = gauge("system_memory_usage_percent", "Current memory usage percentage")
	m.SystemMemoryUsed = gauge("system_memory_used_bytes", "Memory currently in use")
	m.SystemMemoryTotal = gauge("system_memory_total_bytes", "Total system memory")
	m.SystemDiskUsage = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "system_disk_usage_percent", Help: "Disk usage percentage for the data directory"}, []string{"path"})
	m.SystemDiskUsed = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "system_disk_used_bytes", Help: "Disk space used"}, []string{"path"})
	m.SystemDiskTotal = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "system_disk_total_bytes", Help: "Total disk space"}, []string{"path"})
	m.AppInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: prefix + "app_info", Help: "Application build information"}, []string{"version", "commit", "build_date", "go_version"})
	m.AppUptime = gauge("app_uptime_seconds", "Application uptime in seconds")
	m.AppStartTimestamp = gauge("app_start_timestamp", "Unix timestamp when the application started")
	m.GoGoroutines = gauge("go_goroutines", "Current number of goroutines")
	m.GoMemAlloc = gauge("go_mem_alloc_bytes", "Bytes allocated and in use on the heap")
	m.GoMemSys = gauge("go_mem_sys_bytes", "Total bytes obtained from the system")
	m.GoGCRuns = prometheus.NewCounter(prometheus.CounterOpts{Name: prefix + "go_gc_runs_total", Help: "Total number of garbage collection runs"})
	m.GoGCPause = prometheus.NewCounter(prometheus.CounterOpts{Name: prefix + "go_gc_pause_total_seconds", Help: "Total time spent in garbage collection pauses"})
	collectors := []prometheus.Collector{
		m.HTTPRequestsTotal, m.HTTPRequestDuration, m.HTTPRequestSize, m.HTTPResponseSize, m.HTTPActiveRequests,
		m.TorEnabled, m.TorRunning, m.TorCircuitEstablished, m.TorRequestsTotal,
		m.DBQueriesTotal, m.DBQueryDuration, m.DBConnectionsOpen, m.DBConnectionsInUse, m.DBErrors, m.DBBusy, m.DBWriteWait,
		m.AuthAttempts, m.OwnerTokensActive, m.SchedulerTasksTotal, m.SchedulerTaskDuration, m.SchedulerTasksRunning, m.SchedulerLastRun,
		m.RateLimitRequests, m.RateLimitBlocked, m.ContactBlockedTotal, m.RemoteLogDropped, m.ItemsTotal, m.ItemsActive, m.AppInfo, m.AppUptime, m.AppStartTimestamp,
		m.CacheHits, m.CacheMisses, m.CacheEvictions, m.CacheSize, m.CacheBytes,
	}
	if options.IncludeRuntime {
		collectors = append(collectors, m.GoGoroutines, m.GoMemAlloc, m.GoMemSys, m.GoGCRuns, m.GoGCPause)
	}
	if options.IncludeSystem {
		collectors = append(collectors, m.SystemCPUUsage, m.SystemMemoryUsage, m.SystemMemoryUsed, m.SystemMemoryTotal, m.SystemDiskUsage, m.SystemDiskUsed, m.SystemDiskTotal)
	}
	for _, collector := range collectors {
		if err := registry.Register(collector); err != nil {
			return nil, err
		}
	}
	m.AppInfo.WithLabelValues(options.Version, options.Commit, options.BuildDate, runtime.Version()).Set(1)
	m.AppStartTimestamp.Set(float64(options.StartedAt.Unix()))
	m.OwnerTokensActive.WithLabelValues("primary").Set(0)
	m.OwnerTokensActive.WithLabelValues("linked").Set(0)
	return m, nil
}

// SetTorState publishes the latest hidden-service availability snapshot.
func (m *Metrics) SetTorState(enabled, running, circuitEstablished bool) {
	set := func(gauge prometheus.Gauge, value bool) {
		if value {
			gauge.Set(1)
			return
		}
		gauge.Set(0)
	}
	set(m.TorEnabled, enabled)
	set(m.TorRunning, running)
	set(m.TorCircuitEstablished, circuitEstablished)
}

// RecordTorRequest increments the hidden-service request counter.
func (m *Metrics) RecordTorRequest() { m.TorRequestsTotal.Inc() }

func normalizeBuckets(configured, fallback []float64) []float64 {
	if len(configured) == 0 {
		return append([]float64(nil), fallback...)
	}
	previous := 0.0
	for _, value := range configured {
		if math.IsNaN(value) || math.IsInf(value, 0) || value <= previous {
			return append([]float64(nil), fallback...)
		}
		previous = value
	}
	return append([]float64(nil), configured...)
}

// PrometheusHandler returns the complete Prometheus exposition handler.
func (m *Metrics) PrometheusHandler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{EnableOpenMetrics: false})
}

// StartUptimeUpdater periodically refreshes uptime and optional runtime metrics.
func (m *Metrics) StartUptimeUpdater(ctxDone <-chan struct{}, includeRuntime bool) {
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.AppUptime.Set(time.Since(m.Started).Seconds())
				if includeRuntime {
					m.UpdateRuntime()
				}
			case <-ctxDone:
				return
			}
		}
	}()
}

// ObserveDatabase records one completed query using bounded operation/table labels.
func (m *Metrics) ObserveDatabase(operation, table string, elapsed time.Duration, err error) {
	operation = bounded(operation, "select", "insert", "update", "delete")
	table = boundedTable(table)
	m.DBQueriesTotal.WithLabelValues(operation, table).Inc()
	m.DBQueryDuration.WithLabelValues(operation, table).Observe(elapsed.Seconds())
	if err != nil {
		m.DBErrors.WithLabelValues(operation, classifyDatabaseError(err)).Inc()
	}
}

func (m *Metrics) ObserveDatabaseBusy() {
	m.DBBusy.Inc()
}

func (m *Metrics) ObserveDatabaseWriteWait(wait time.Duration) {
	if wait < 0 {
		wait = 0
	}
	m.DBWriteWait.Observe(wait.Seconds())
}

// RecordAuthentication records a bounded authentication outcome.
func (m *Metrics) RecordAuthentication(method, status string) {
	method = bounded(method, "owner_token", "api_token", "mcp_linked_token")
	status = bounded(status, "success", "failed")
	m.AuthAttempts.WithLabelValues(method, status).Inc()
}

// SetOwnerTokenCounts publishes active token totals without owner identifiers.
func (m *Metrics) SetOwnerTokenCounts(primary, linked int) {
	if primary < 0 {
		primary = 0
	}
	if linked < 0 {
		linked = 0
	}
	m.OwnerTokensActive.WithLabelValues("primary").Set(float64(primary))
	m.OwnerTokensActive.WithLabelValues("linked").Set(float64(linked))
}

// SetDatabaseConnections updates the current database pool gauges.
func (m *Metrics) SetDatabaseConnections(open, inUse int) {
	if open < 0 {
		open = 0
	}
	if inUse < 0 {
		inUse = 0
	}
	m.DBConnectionsOpen.Set(float64(open))
	m.DBConnectionsInUse.Set(float64(inUse))
}

// SetBusinessMetrics publishes aggregate application counts without labels.
func (m *Metrics) SetBusinessMetrics(total, active int) {
	if total < 0 {
		total = 0
	}
	if active < 0 {
		active = 0
	}
	m.ItemsTotal.Set(float64(total))
	m.ItemsActive.Set(float64(active))
}

// RecordCacheOutcome increments aggregate cache counters for a stable cache name.
func (m *Metrics) RecordCacheOutcome(cache string, hit bool) {
	cache = boundedCache(cache)
	if hit {
		m.CacheHits.WithLabelValues(cache).Inc()
	} else {
		m.CacheMisses.WithLabelValues(cache).Inc()
	}
}

func (m *Metrics) RecordCacheEviction(cache string) {
	m.CacheEvictions.WithLabelValues(boundedCache(cache)).Inc()
}

func (m *Metrics) SetCacheStats(cache string, size int, bytes int64) {
	label := boundedCache(cache)
	if size < 0 {
		size = 0
	}
	if bytes < 0 {
		bytes = 0
	}
	m.CacheSize.WithLabelValues(label).Set(float64(size))
	m.CacheBytes.WithLabelValues(label).Set(float64(bytes))
}

func boundedCache(cache string) string {
	switch cache {
	case "items", "config", "rate_limit", "discovery", "cli", "derived":
		return cache
	default:
		return "other"
	}
}

// RecordSchedulerTask instruments one scheduled task run.
func (m *Metrics) RecordSchedulerTask(task, status string, elapsed time.Duration, finished time.Time) {
	task = boundedTask(task)
	if status != "success" {
		status = "error"
	}
	m.SchedulerTasksTotal.WithLabelValues(task, status).Inc()
	m.SchedulerTaskDuration.WithLabelValues(task).Observe(elapsed.Seconds())
	if !finished.IsZero() {
		m.SchedulerLastRun.WithLabelValues(task).Set(float64(finished.Unix()))
	}
}

// StartSchedulerTask and EndSchedulerTask track active task executions.
func (m *Metrics) StartSchedulerTask(task string) {
	m.SchedulerTasksRunning.WithLabelValues(boundedTask(task)).Inc()
}

func (m *Metrics) EndSchedulerTask(task string) {
	m.SchedulerTasksRunning.WithLabelValues(boundedTask(task)).Dec()
}

func boundedTask(task string) string {
	switch task {
	case "ssl_renewal", "geoip_update", "blocklist_update", "security_cleanup", "keyserver_retry", "cve_update", "update_check", "token_cleanup", "ip_block_cleanup", "log_rotation", "backup_daily", "backup_hourly", "disk_check", "healthcheck_self", "tor_health", "i2p_health":
		return task
	default:
		return "other"
	}
}

// RecordRateLimit records aggregate outcomes without exposing client addresses.
func (m *Metrics) RecordRateLimit(limit string, limited bool) {
	limit = bounded(limit, "global", "per_ip", "per_user", "per_endpoint")
	status := "allowed"
	if limited {
		status = "limited"
		m.RateLimitBlocked.WithLabelValues(limit).Inc()
	}
	m.RateLimitRequests.WithLabelValues(limit, status).Inc()
}

// RecordContactBlocked increments a bounded contact antispam reason counter.
func (m *Metrics) RecordContactBlocked(reason string) {
	reason = bounded(reason, "shape", "honeypot", "fill_time", "captcha", "rate_ip", "rate_email", "rate_global", "content", "markup", "duplicate", "banned", "origin", "replay", "review")
	m.ContactBlockedTotal.WithLabelValues(reason).Inc()
}

func bounded(value string, allowed ...string) string {
	for _, candidate := range allowed {
		if value == candidate {
			return value
		}
	}
	return "other"
}

func boundedTable(value string) string {
	switch value {
	case "jokes", "owners", "api_tokens", "app_secrets", "audit_log", "backups", "captcha_challenges", "health_request_buckets", "health_request_totals", "ip_blocks", "joke_public_ids", "rate_limits", "scheduler_history", "scheduler_tasks", "security_reports", "security_thanks":
		return value
	default:
		return "other"
	}
}

func classifyDatabaseError(err error) string {
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "connection"):
		return "connection"
	case strings.Contains(message, "timeout") || strings.Contains(message, "deadline"):
		return "timeout"
	case strings.Contains(message, "constraint"):
		return "constraint"
	case strings.Contains(message, "unique") || strings.Contains(message, "duplicate"):
		return "duplicate"
	default:
		return "other"
	}
}
