package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apimgr/jokes/src/config"
	"github.com/go-chi/chi/v5"
)

func TestTorControlPathIncludesConfiguredBaseURL(t *testing.T) {
	configuration := &config.ServerConfig{Server: config.ServerSettings{BaseURL: "/myapp/"}}
	if got := torControlPath(configuration, "/server/tor/status"); got != "/myapp/server/tor/status" {
		t.Fatalf("torControlPath() = %q", got)
	}
	configuration.Server.BaseURL = "/"
	if got := torControlPath(configuration, "/server/tor/status"); got != "/server/tor/status" {
		t.Fatalf("torControlPath() for root prefix = %q", got)
	}
}

func TestTorMaintenanceRoutesAreLoopbackOnlyAndUndiscoverable(t *testing.T) {
	router := chi.NewRouter()
	registerTorMaintenanceRoutes(router, nil)

	remote := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/server/tor/status", nil)
	request.RemoteAddr = "192.0.2.7:4321"
	router.ServeHTTP(remote, request)
	if remote.Code != http.StatusNotFound {
		t.Fatalf("remote Tor status = %d, want 404", remote.Code)
	}

	methodMismatch := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodPost, "/server/tor/status", nil)
	request.RemoteAddr = "127.0.0.1:4321"
	router.ServeHTTP(methodMismatch, request)
	if methodMismatch.Code != http.StatusNotFound {
		t.Fatalf("method-mismatched Tor status = %d, want 404", methodMismatch.Code)
	}

	local := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/server/tor/status", nil)
	request.RemoteAddr = "[::1]:4321"
	router.ServeHTTP(local, request)
	if local.Code != http.StatusOK {
		t.Fatalf("loopback Tor status = %d, want 200", local.Code)
	}
	var envelope struct {
		OK   bool           `json:"ok"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(local.Body.Bytes(), &envelope); err != nil || !envelope.OK {
		t.Fatalf("Tor status envelope = %s, %v", local.Body.String(), err)
	}
	for _, key := range []string{"secret_key", "private_key", "control_cookie", "secret"} {
		if _, exists := envelope.Data[key]; exists {
			t.Errorf("Tor status exposed %q", key)
		}
	}
}
