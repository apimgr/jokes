package route

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/go-chi/chi/v5"
)

func writeTestJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func TestCanonicalJSONEnvelopeMiddleware(t *testing.T) {
	router := chi.NewRouter()
	router.Use(CanonicalJSONEnvelopeMiddleware())
	router.Get("/api/v1/success", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"answer": 42})
	})
	router.Get("/api/v1/error", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusBadRequest, map[string]any{"message": "bad input"})
	})
	router.Get("/api/v1/already", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "NOT_FOUND", "message": "resource not found"})
	})
	router.Get("/api/v1/server/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unhealthy"})
	})
	router.Get("/api/v1/server/graphql", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]any{{"message": "bad query"}}})
	})
	router.Get("/api/v2/server/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/graphql-response+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"errors":[{"message":"Missing required query parameter: query"}]}`))
	})
	router.Get("/api/graphql", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"jokes": []any{}}, "errors": []any{}})
	})

	tests := []struct {
		path       string
		wantStatus int
		wantOK     any
		wantError  string
		wantRaw    string
	}{
		{path: "/api/v1/success", wantStatus: http.StatusOK, wantOK: true},
		{path: "/api/v1/error", wantStatus: http.StatusBadRequest, wantOK: false, wantError: "BAD_REQUEST"},
		{path: "/api/v1/already", wantStatus: http.StatusNotFound, wantOK: false, wantError: "NOT_FOUND"},
		{path: "/api/v1/server/healthz", wantStatus: http.StatusServiceUnavailable, wantRaw: `"status": "unhealthy"`},
		{path: "/api/v1/server/graphql", wantStatus: http.StatusBadRequest, wantRaw: `"errors":`},
		{path: "/api/v2/server/graphql", wantStatus: http.StatusUnprocessableEntity, wantRaw: `"errors":`},
		{path: "/api/graphql", wantStatus: http.StatusOK, wantRaw: `"data":`},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tt.path, nil))
			if response.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, tt.wantStatus)
			}
			if strings.Contains(response.Header().Get("Content-Type"), "application/json") {
				body := response.Body.String()
				if !strings.HasSuffix(body, "\n") || strings.HasSuffix(body, "\n\n") {
					t.Fatalf("JSON response must end with exactly one newline: %q", body)
				}
				if !strings.Contains(body, "\n  ") {
					t.Fatalf("JSON response is not indented with two spaces: %q", body)
				}
			}
			if tt.wantRaw != "" {
				if !strings.Contains(response.Body.String(), tt.wantRaw) {
					t.Fatalf("body %q does not contain %q", response.Body.String(), tt.wantRaw)
				}
				return
			}
			var envelope map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if envelope["ok"] != tt.wantOK {
				t.Errorf("ok = %v, want %v", envelope["ok"], tt.wantOK)
			}
			if tt.wantError != "" && envelope["error"] != tt.wantError {
				t.Errorf("error = %v, want %q", envelope["error"], tt.wantError)
			}
			if details, ok := envelope["details"].(map[string]any); tt.wantError != "" && (!ok || len(details) != 0) {
				t.Errorf("details = %#v, want empty object", envelope["details"])
			}
		})
	}
}

func TestCanonicalJSONEnvelopeSetsAPIResponseCachePolicy(t *testing.T) {
	previous := apiregistry.Default()
	registry := apiregistry.New(nil)
	for _, route := range []apiregistry.Route{
		{Method: http.MethodGet, Path: "/api/v1/public", OperationID: "public", Summary: "Public", Auth: "none"},
		{Method: http.MethodGet, Path: "/api/v1/private", OperationID: "private", Summary: "Private", Auth: "token"},
	} {
		if err := registry.Add(route); err != nil {
			t.Fatalf("register API cache test route: %v", err)
		}
	}
	apiregistry.SetDefault(registry)
	t.Cleanup(func() { apiregistry.SetDefault(previous) })

	router := chi.NewRouter()
	router.Use(CanonicalJSONEnvelopeMiddleware())
	router.Get("/api/v1/public", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"value": "public"})
	})
	router.Get("/api/v1/private", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"value": "private"})
	})
	router.Get("/api/v1/failure", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusInternalServerError, map[string]any{"message": "failed"})
	})
	router.Get("/api/v1/server/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"status": "healthy"})
	})
	for _, test := range []struct {
		path string
		want string
	}{
		{path: "/api/v1/public", want: "public, max-age=60"},
		{path: "/api/v1/private", want: "private, no-store"},
		{path: "/api/v1/failure", want: "no-store"},
		{path: "/api/v1/server/healthz", want: "no-store"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if got := response.Header().Get("Cache-Control"); got != test.want {
			t.Errorf("GET %s Cache-Control = %q, want %q", test.path, got, test.want)
		}
	}
}

func TestSanitizerMiddlewareCoversRootAPIAliases(t *testing.T) {
	router := chi.NewRouter()
	router.Use(CanonicalJSONEnvelopeMiddleware())
	router.Get("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"status": "healthy", "address": "10.1.2.3", "path": "/root/private/server.db"})
	})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	body := response.Body.String()
	if strings.Contains(body, "10.1.2.3") || strings.Contains(body, "/root/private") {
		t.Fatalf("root API alias exposed internal details: %s", body)
	}
	var sanitized map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &sanitized); err != nil {
		t.Fatalf("decode sanitized root API alias: %v", err)
	}
	if sanitized["status"] != "healthy" {
		t.Fatalf("root API alias lost its public health status: %s", body)
	}
}
