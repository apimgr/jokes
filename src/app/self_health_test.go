package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/server"
)

func TestSelfHealthURLUsesBoundLoopbackAddressAndFamily(t *testing.T) {
	tests := []struct {
		name    string
		bound   string
		secure  bool
		prefix  string
		version string
		want    string
	}{
		{name: "wildcard ipv4", bound: "0.0.0.0:8123", version: server.DefaultAPIVersion, want: "http://127.0.0.1:8123/api/" + server.DefaultAPIVersion + "/server/healthz"},
		{name: "wildcard ipv6 tls", bound: "[::]:9443", secure: true, version: server.DefaultAPIVersion, want: "https://[::1]:9443/api/" + server.DefaultAPIVersion + "/server/healthz"},
		{name: "explicit loopback", bound: "127.0.0.1:8123", version: server.DefaultAPIVersion, want: "http://127.0.0.1:8123/api/" + server.DefaultAPIVersion + "/server/healthz"},
		{name: "configured base prefix", bound: "127.0.0.1:8123", prefix: "/jokes", version: server.DefaultAPIVersion, want: "http://127.0.0.1:8123/jokes/api/" + server.DefaultAPIVersion + "/server/healthz"},
		{name: "configured API version", bound: "127.0.0.1:8123", prefix: "/jokes", version: "v2", want: "http://127.0.0.1:8123/jokes/api/v2/server/healthz"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := selfHealthURL(test.bound, test.secure, test.prefix, test.version); got != test.want {
				t.Fatalf("selfHealthURL() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestProbeSelfHealthAcceptsHealthyAndMaintenanceAndRejectsOtherStatus(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(status)
		}))
		if err := probeSelfHealth(context.Background(), server.URL); err != nil {
			server.Close()
			t.Errorf("probeSelfHealth(%d) error = %v", status, err)
		} else {
			server.Close()
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	if err := probeSelfHealth(context.Background(), server.URL); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("probeSelfHealth(500) error = %v, want HTTP status failure", err)
	}
}
