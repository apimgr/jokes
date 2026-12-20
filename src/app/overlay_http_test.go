package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apimgr/jokes/src/server"
)

func TestOverlayBackendHidesTorMaintenanceRoutes(t *testing.T) {
	called := false
	handler := overlayBackendHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		called = true
		if got := server.RequestOverlayNetwork(request); got != "tor" {
			t.Errorf("trusted overlay marker = %q, want tor", got)
		}
		writer.WriteHeader(http.StatusNoContent)
	}), "tor")
	for _, path := range []string{"/server/tor", "/server/tor/status"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Errorf("%s status = %d, want 404", path, response.Code)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent || !called {
		t.Fatalf("ordinary overlay route status = %d, next handler called = %t", response.Code, called)
	}
}

func TestOverlayBaseURLHandlerKeepsTorControlPrivate(t *testing.T) {
	server.ConfigureURLResolution("", nil, "127.0.0.1", "8080")
	server.SetBaseURLPrefix("/myapp")
	t.Cleanup(func() {
		server.ConfigureURLResolution("", nil, "", "")
		server.SetBaseURLPrefix("/")
	})
	handler := server.BaseURLHandler(overlayBackendHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := server.RequestOverlayNetwork(request); got != "i2p" {
			t.Errorf("trusted overlay marker = %q, want i2p", got)
		}
		writer.WriteHeader(http.StatusNoContent)
	}), "i2p"))
	for path, want := range map[string]int{
		"/myapp/server/tor/status": http.StatusNotFound,
		"/myapp/server/about":      http.StatusNoContent,
	} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want {
			t.Errorf("%s status = %d, want %d", path, response.Code, want)
		}
	}
}

func TestOverlayMarkerIgnoresSpoofedHost(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "http://clearnet.example.test/server/contact", nil)
	request.Host = "published-address.onion"
	if got := server.RequestOverlayNetwork(request); got != "" {
		t.Fatalf("unmarked request with spoofed Host was classified as %q", got)
	}
}
