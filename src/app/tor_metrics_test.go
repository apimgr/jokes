package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/server"
)

func TestTorRequestMetricsCountOnlyPublishedOnionHost(t *testing.T) {
	recorder, err := metrics.New(metrics.MetricsOptions{Project: "jokes"})
	if err != nil {
		t.Fatal(err)
	}
	server.SetOverlayHosts("exampleonionaddress.onion", "")
	t.Cleanup(func() { server.SetOverlayHosts("", "") })
	handler := torRequestMetricsMiddleware(recorder)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for _, host := range []string{"exampleonionaddress.onion:8080", "spoofed.onion:8080"} {
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.Host = host
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	response := httptest.NewRecorder()
	recorder.PrometheusHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(response.Body.String(), "jokes_tor_requests_total 1") {
		t.Fatalf("Tor request counter did not count only the published onion host: %s", response.Body.String())
	}
}
