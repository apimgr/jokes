package app

import (
	"encoding/json"
	"expvar"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/config"
	appmetrics "github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/scheduler"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/go-chi/chi/v5"
	"go.yaml.in/yaml/v3"
)

var debugStore atomic.Pointer[database.Store]
var debugScheduler atomic.Pointer[scheduler.Scheduler]
var debugMetrics atomic.Pointer[appmetrics.Metrics]

func configureDebugProfiling(enabled bool, settings config.DebugConfig) {
	blockRate, mutexFraction := 0, 0
	if enabled && settings.IsPprofEnabled() {
		blockRate = settings.BlockProfileRate
		mutexFraction = settings.MutexProfileFraction
	}
	runtime.SetBlockProfileRate(blockRate)
	runtime.SetMutexProfileFraction(mutexFraction)
}

func verbosePanicDetailsEnabled() bool {
	configuration := currentConfig()
	return configuration != nil && (configuration.Server.Mode == "development" || configuration.Server.Mode == "debug")
}

func writeDebugJSON(writer http.ResponseWriter, request *http.Request, value any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
		http.Error(writer, i18n.T(language, "errors.internal"), http.StatusInternalServerError)
	}
}

func debugConfig(writer http.ResponseWriter, request *http.Request) {
	if configuration := currentConfig(); configuration != nil {
		data, err := configuration.SanitizedYAML()
		var sanitized map[string]any
		if err == nil {
			err = yaml.Unmarshal(data, &sanitized)
		}
		if err != nil {
			language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
			http.Error(writer, i18n.T(language, "errors.internal"), http.StatusInternalServerError)
			return
		}
		writeDebugJSON(writer, request, sanitized)
		return
	}
	writeDebugJSON(writer, request, map[string]string{"status": "unavailable"})
}

func debugRoutes(router chi.Router) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		routes := make([]map[string]string, 0)
		err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			routes = append(routes, map[string]string{"method": method, "route": route})
			return nil
		})
		if err != nil {
			language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
			http.Error(writer, i18n.T(language, "errors.internal"), http.StatusInternalServerError)
			return
		}
		writeDebugJSON(writer, request, map[string]any{"count": len(routes), "routes": routes})
	}
}

func debugCache(writer http.ResponseWriter, request *http.Request) {
	configuration := currentConfig()
	if configuration == nil {
		writeDebugJSON(writer, request, map[string]string{"status": "unavailable"})
		return
	}
	cacheStats := map[string]any{"type": configuration.Server.Cache.Type, "enabled": configuration.Server.Cache.Type != ""}
	if recorder := debugMetrics.Load(); recorder != nil {
		families, err := recorder.Registry.Gather()
		if err == nil {
			for _, family := range families {
				if strings.Contains(family.GetName(), "cache_") {
					cacheStats[family.GetName()] = family.Metric
				}
			}
		}
	}
	writeDebugJSON(writer, request, cacheStats)
}

func debugDatabase(writer http.ResponseWriter, request *http.Request) {
	store := debugStore.Load()
	if store == nil {
		writeDebugJSON(writer, request, map[string]string{"status": "unavailable"})
		return
	}
	stats := store.PoolStats()
	writeDebugJSON(writer, request, map[string]any{
		"open_connections": stats.OpenConnections, "in_use": stats.InUse, "idle": stats.Idle,
		"wait_count": stats.WaitCount, "wait_duration_ms": stats.WaitDuration.Milliseconds(),
		"max_idle_closed": stats.MaxIdleClosed, "max_idle_time_closed": stats.MaxIdleTimeClosed,
		"max_lifetime_closed": stats.MaxLifetimeClosed,
	})
}

func debugSchedulerStatus(writer http.ResponseWriter, request *http.Request) {
	sched := debugScheduler.Load()
	if sched == nil {
		writeDebugJSON(writer, request, []map[string]any{})
		return
	}
	tasks := sched.GetTasks()
	statuses := make([]map[string]any, 0, len(tasks))
	for _, task := range tasks {
		statuses = append(statuses, map[string]any{
			"name": task.Name, "schedule": task.Schedule, "enabled": task.Enabled, "running": task.Running,
			"status": task.Status, "last_run": task.LastRun, "next_run": task.NextRun,
			"run_count": task.RunCount, "fail_count": task.FailCount, "retry_on_fail": task.RetryOnFail,
			"retry_delay": task.RetryDelay.String(), "timeout": task.Timeout.String(), "last_error": task.LastError,
		})
	}
	writeDebugJSON(writer, request, statuses)
}

func debugMemory(writer http.ResponseWriter, request *http.Request) {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	writeDebugJSON(writer, request, map[string]any{
		"alloc_mb": memory.Alloc / 1024 / 1024, "total_alloc_mb": memory.TotalAlloc / 1024 / 1024,
		"sys_mb": memory.Sys / 1024 / 1024, "num_gc": memory.NumGC,
		"heap_objects": memory.HeapObjects, "goroutines": runtime.NumGoroutine(),
	})
}

func debugGoroutines(writer http.ResponseWriter, _ *http.Request) {
	buffer := make([]byte, 1024*1024)
	length := runtime.Stack(buffer, true)
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	stack := redactDebugValues(strings.TrimSpace(string(buffer[:length])))
	_, _ = fmt.Fprintf(writer, "goroutines=%d\n%s", runtime.NumGoroutine(), stack)
}

func redactDebugValues(value string) string {
	for _, secret := range configuredLogSecrets(currentConfig()) {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[REDACTED]")
		}
	}
	return value
}

func registerDebugRoutes(router chi.Router, enabled bool) {
	if !enabled {
		return
	}
	router.Route("/debug", func(debug chi.Router) {
		debug.Use(operatorTokenPageMiddleware)
		debug.Get("/config", debugSettingHandler("runtime_endpoints", debugConfig))
		debug.Get("/routes", debugSettingHandler("runtime_endpoints", debugRoutes(router)))
		debug.Get("/cache", debugSettingHandler("runtime_endpoints", debugCache))
		debug.Get("/db", debugSettingHandler("runtime_endpoints", debugDatabase))
		debug.Get("/scheduler", debugSettingHandler("runtime_endpoints", debugSchedulerStatus))
		debug.Get("/memory", debugSettingHandler("runtime_endpoints", debugMemory))
		debug.Get("/goroutines", debugSettingHandler("runtime_endpoints", debugGoroutines))
		debug.Get("/components", server.ContextHandler(server.ServeComponentGallery))
		debug.Get("/error500", server.ContextHandler(server.ServeInternalError))
		debug.Get("/pprof", debugSettingHandler("pprof", pprof.Index))
		debug.Get("/pprof/cmdline", debugSettingHandler("pprof", sanitizedPprofCmdline))
		debug.Get("/pprof/profile", debugSettingHandler("pprof", pprof.Profile))
		debug.Get("/pprof/symbol", debugSettingHandler("pprof", pprof.Symbol))
		debug.Post("/pprof/symbol", debugSettingHandler("pprof", pprof.Symbol))
		debug.Get("/pprof/trace", debugSettingHandler("pprof", pprof.Trace))
		for _, profile := range []string{"heap", "goroutine", "allocs", "block", "mutex", "threadcreate"} {
			debug.Get("/pprof/"+profile, debugSettingHandler("pprof", pprof.Handler(profile).ServeHTTP))
		}
		debug.Get("/vars", debugSettingHandler("runtime_endpoints", sanitizedExpvar))
	})
}

func debugSettingHandler(setting string, handler http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		configuration := currentConfig()
		if configuration != nil {
			settings := configuration.Server.Debug
			if setting == "pprof" && !settings.IsPprofEnabled() || setting == "runtime_endpoints" && !settings.IsRuntimeEndpointsEnabled() {
				http.NotFound(writer, request)
				return
			}
		}
		handler.ServeHTTP(writer, request)
	}
}

func sanitizedPprofCmdline(writer http.ResponseWriter, _ *http.Request) {
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = writer.Write([]byte(filepath.Base(os.Args[0])))
}

func sanitizedExpvar(writer http.ResponseWriter, request *http.Request) {
	variables := make(map[string]json.RawMessage)
	expvar.Do(func(variable expvar.KeyValue) {
		if variable.Key == "cmdline" {
			binaryName, err := json.Marshal([]string{filepath.Base(os.Args[0])})
			if err == nil {
				variables[variable.Key] = binaryName
			}
			return
		}
		value := []byte(variable.Value.String())
		if json.Valid(value) {
			variables[variable.Key] = value
		}
	})
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(writer).Encode(variables); err != nil {
		language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
		http.Error(writer, i18n.T(language, "errors.internal"), http.StatusInternalServerError)
	}
}
