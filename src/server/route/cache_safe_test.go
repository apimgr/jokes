package route

import (
	"net/http"
	"testing"

	"github.com/apimgr/jokes/src/apiregistry"
)

func TestIsCacheSafeRequest(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{method: http.MethodGet, path: "/api/v1/server/security/thanks", want: true},
		{method: http.MethodHead, path: "/api/v1/server/security/thanks", want: true},
		{method: http.MethodGet, path: "/api/v1/server/healthz", want: false},
		{method: http.MethodGet, path: "/api/v1/server/preferences/tokens", want: false},
		{method: http.MethodPost, path: "/api/v1/server/security/thanks", want: false},
		{method: http.MethodGet, path: "/api/v1/server/unknown", want: false},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			if got := IsCacheSafeRequest(test.method, test.path); got != test.want {
				t.Fatalf("IsCacheSafeRequest() = %t, want %t", got, test.want)
			}
		})
	}
	for _, route := range apiregistry.Default().Routes() {
		if !route.CacheSafe {
			continue
		}
		if route.Method != http.MethodGet || route.Auth != "none" || route.Security || route.Internal {
			t.Errorf("cache-safe route %s %s is authenticated, secret-marked, or non-GET", route.Method, route.Path)
		}
		if route.Path == "/api/{api_version}/server/security/thanks" && !route.UsesDatabase {
			t.Error("security acknowledgments cache route is missing database dependency metadata")
		}
	}
}

func TestRequiresDatabaseCache(t *testing.T) {
	if !RequiresDatabaseCache(http.MethodGet, "/api/v1/server/security/thanks") {
		t.Fatal("security acknowledgments should require a usable database cache")
	}
	if RequiresDatabaseCache(http.MethodGet, "/api/v1/jokes/random") {
		t.Fatal("in-memory joke endpoint unexpectedly requires a database cache")
	}
}
