package app

import (
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/pprof"
	"os"
	"path/filepath"
	"runtime"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/server"
	"github.com/go-chi/chi/v5"
)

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

func registerDebugRoutes(router chi.Router, enabled bool) {
	if !enabled {
		return
	}
	router.Route("/debug", func(debug chi.Router) {
		debug.Use(operatorTokenPageMiddleware)
		debug.Get("/components", server.ContextHandler(server.ServeComponentGallery))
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

func sanitizedExpvar(writer http.ResponseWriter, _ *http.Request) {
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
		http.Error(writer, "Internal Server Error", http.StatusInternalServerError)
	}
}
