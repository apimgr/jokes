package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/scheduler"
	"github.com/apimgr/jokes/src/server"
	"github.com/go-chi/chi/v5"
)

func TestDebugRoutesRequireOperatorTokenAndSanitizeCommandLine(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("initialize server templates: %v", err)
	}
	previousConfig := runtimeConfig.Load()
	previousScheduler := debugScheduler.Load()
	runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Debug: config.DebugConfig{}}})
	statusScheduler := scheduler.New()
	statusScheduler.AddScheduledTask("debug-test", "@every 1h", true, func() error { return nil })
	debugScheduler.Store(statusScheduler)
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		debugScheduler.Store(previousScheduler)
	})
	server.SetOperatorToken("debug-operator-token")
	t.Cleanup(func() { server.SetOperatorToken("") })
	router := chi.NewRouter()
	registerDebugRoutes(router, true)

	for _, path := range []string{"/debug/error500", "/debug/pprof", "/debug/pprof/cmdline", "/debug/vars", "/debug/config", "/debug/routes", "/debug/cache", "/debug/db", "/debug/scheduler", "/debug/memory", "/debug/goroutines"} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without token status = %d, want 401", path, response.Code)
		}
	}
	for _, path := range []string{"/debug/config", "/debug/routes", "/debug/cache", "/debug/db", "/debug/scheduler", "/debug/memory", "/debug/goroutines"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer debug-operator-token")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Errorf("GET %s with operator token status = %d, want 200: %s", path, response.Code, response.Body.String())
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/debug/scheduler", nil)
	request.Header.Set("Authorization", "Bearer debug-operator-token")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var taskStatuses []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &taskStatuses); err != nil || len(taskStatuses) != 1 || taskStatuses[0]["name"] != "debug-test" {
		t.Fatalf("scheduler diagnostics = (%d, %q), want one JSON task status", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/debug/vars", nil)
	request.Header.Set("Authorization", "Bearer debug-operator-token")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /debug/vars with token status = %d, want 200", response.Code)
	}
	var variables map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &variables); err != nil {
		t.Fatalf("decode debug vars: %v", err)
	}
	var commandLine []string
	if err := json.Unmarshal(variables["cmdline"], &commandLine); err != nil {
		t.Fatalf("decode sanitized cmdline: %v", err)
	}
	if len(commandLine) != 1 || commandLine[0] != filepath.Base(os.Args[0]) {
		t.Fatalf("sanitized cmdline = %#v, want only binary name %q", commandLine, filepath.Base(os.Args[0]))
	}

	request = httptest.NewRequest(http.MethodGet, "/debug/error500", nil)
	request.Header.Set("Authorization", "Bearer debug-operator-token")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), `class="section-card error-page"`) {
		t.Fatalf("GET /debug/error500 with token = (%d, %q), want themed 500", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil)
	request.Header.Set("Authorization", "Bearer debug-operator-token")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != filepath.Base(os.Args[0]) {
		t.Fatalf("sanitized pprof cmdline = (%d, %q), want binary name", response.Code, response.Body.String())
	}
}

func TestDebugRoutesAreAbsentWhenDisabled(t *testing.T) {
	router := chi.NewRouter()
	registerDebugRoutes(router, false)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled debug route status = %d, want 404", response.Code)
	}
}

func TestDebugEndpointSettingsCanDisableProfileAndRuntimeRoutes(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	previousTokenConfig := cfg
	falseValue := false
	runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Debug: config.DebugConfig{Pprof: &falseValue, RuntimeEndpoints: &falseValue}}})
	server.SetOperatorToken("debug-operator-token")
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		cfg = previousTokenConfig
		server.SetOperatorToken("")
	})
	router := chi.NewRouter()
	registerDebugRoutes(router, true)
	for _, path := range []string{"/debug/pprof", "/debug/vars", "/debug/config", "/debug/routes", "/debug/cache", "/debug/db", "/debug/scheduler", "/debug/memory", "/debug/goroutines"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer debug-operator-token")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404 when the endpoint setting is disabled", path, response.Code)
		}
	}
}

func TestDebugLoggingRedactsCredentialsAndBoundsResponseBody(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Token: "debug-secret-marker"}})
	t.Cleanup(func() { runtimeConfig.Store(previousConfig) })
	if got := redactDebugValues("stack arg debug-secret-marker"); strings.Contains(got, "debug-secret-marker") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("debug stack secret redaction = %q", got)
	}
	if got := sanitizeDebugLogValue("opaque debug-secret-marker"); strings.Contains(got, "debug-secret-marker") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("debug log secret redaction = %q", got)
	}
	headers := sanitizeDebugHeaders(http.Header{
		"Authorization": []string{"Bearer secret-value"},
		"X-Request-Id":  []string{"550e8400-e29b-41d4-a716-446655440000"},
		"X-Profile":     []string{"opaque debug-secret-marker"},
	})
	if headers["Authorization"][0] != "[REDACTED]" || headers["X-Request-Id"][0] == "" || strings.Contains(headers["X-Profile"][0], "debug-secret-marker") {
		t.Fatalf("sanitized debug headers = %#v", headers)
	}
	underlying := httptest.NewRecorder()
	writer := &debugResponseWriter{ResponseWriter: underlying, maxBody: 4}
	if _, err := writer.Write([]byte("abcdef")); err != nil {
		t.Fatalf("write response: %v", err)
	}
	if string(writer.body) != "abcd" || !writer.bodyTruncated || underlying.Body.String() != "abcdef" {
		t.Fatalf("captured response = %q truncated=%t; delivered body=%q", writer.body, writer.bodyTruncated, underlying.Body.String())
	}
}

func TestVerbosePanicDetailsFollowApplicationMode(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	previousFallback := cfg
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		cfg = previousFallback
	})
	for _, test := range []struct {
		mode string
		want bool
	}{
		{mode: "production", want: false},
		{mode: "development", want: true},
		{mode: "debug", want: true},
	} {
		runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Mode: test.mode}})
		if got := verbosePanicDetailsEnabled(); got != test.want {
			t.Errorf("verbosePanicDetailsEnabled() in %s = %t, want %t", test.mode, got, test.want)
		}
	}
}

func TestDevelopmentRecoveryKeepsPanicDetailsOutOfResponse(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	previousFallback := cfg
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		cfg = previousFallback
	})
	for _, test := range []struct {
		mode   string
		accept string
	}{
		{mode: "production"},
		{mode: "development"},
		{mode: "debug"},
		{mode: "development", accept: "application/json"},
	} {
		runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Mode: test.mode}})
		request := httptest.NewRequest(http.MethodGet, "/panic", nil)
		request.Header.Set("Accept", test.accept)
		response := httptest.NewRecorder()
		guaranteedRecovery()(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("fixture panic") })).ServeHTTP(response, request)
		if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "fixture panic") || strings.Contains(response.Body.String(), "goroutine") {
			t.Errorf("%s panic response = (%d, %q), want minimal fallback without panic details", test.mode, response.Code, response.Body.String())
		}
	}
}
