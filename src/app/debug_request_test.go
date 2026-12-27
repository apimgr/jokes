package app

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
)

func TestDebugRequestLogUsesNormalizedResolvedClientIP(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	previousPrefix := log.Prefix()
	var output bytes.Buffer
	runtimeConfig.Store(&config.ServerConfig{})
	log.SetOutput(&output)
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})

	request := httptest.NewRequest(http.MethodGet, "http://example.test/debug/vars", nil)
	request.RemoteAddr = "[::ffff:192.0.2.1]:443"
	response := httptest.NewRecorder()
	debugRequestMiddleware(true)(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusNoContent)
	})).ServeHTTP(response, request)

	logged := output.String()
	if !strings.Contains(logged, `"remote_addr":"192.0.2.1"`) {
		t.Fatalf("debug request log does not contain the normalized client IP: %s", logged)
	}
	if strings.Contains(logged, "::ffff:") || strings.Contains(logged, request.RemoteAddr) {
		t.Fatalf("debug request log contains the raw TCP peer form: %s", logged)
	}
}

func TestDebugRequestBodyLogRedactsInternalValues(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	previousOutput := log.Writer()
	previousFlags := log.Flags()
	previousPrefix := log.Prefix()
	enabled := true
	runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Debug: config.DebugConfig{LogBodies: &enabled, MaxBodyLogSize: "10KB"}}})
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() {
		runtimeConfig.Store(previousConfig)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
		log.SetPrefix(previousPrefix)
	})

	body := `{"token":"token-secret", "host":"10.0.0.4", "path":"/var/lib/jokes/server.db", "url":"https://docs.example.test/config/guide"}`
	request := httptest.NewRequest(http.MethodPost, "http://example.test/debug/echo", strings.NewReader(body))
	response := httptest.NewRecorder()
	debugRequestMiddleware(true)(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		copied, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		_, _ = writer.Write(copied)
	})).ServeHTTP(response, request)

	logged := output.String()
	for _, forbidden := range []string{"token-secret", "10.0.0.4", "/var/lib/jokes/server.db"} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("debug body log retained %q: %s", forbidden, logged)
		}
	}
	if !strings.Contains(logged, "https://docs.example.test/config/guide") {
		t.Errorf("debug body log corrupted the benign URL path: %s", logged)
	}
}
