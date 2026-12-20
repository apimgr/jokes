package route

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestSanitizeSchemaValueAllowListsRedactsAndTruncates(t *testing.T) {
	longMessage := strings.Repeat("m", 220)
	longStack := strings.Repeat("s", 2100)
	value := map[string]any{
		"message":        longMessage + " 10.1.2.3 /etc/private/config",
		"url":            "https://example.test/callback?access_token=secret&lang=en",
		"stack":          longStack,
		"_debug":         "internal detail",
		"unexpected":     "must be dropped",
		"internal_paths": []any{"/var/lib/jokes/server.db", "127.0.0.1"},
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{
		"message":        map[string]any{"type": "string"},
		"url":            map[string]any{"type": "string", "format": "uri"},
		"stack":          map[string]any{"type": "string"},
		"_debug":         map[string]any{"type": "string", "dev_only": "true"},
		"internal_paths": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	}}
	got, ok := sanitizeSchemaValue(value, schema, nil, "production", "").(map[string]any)
	if !ok {
		t.Fatal("sanitized value is not an object")
	}
	if _, exists := got["unexpected"]; exists {
		t.Fatal("sanitizer retained a field outside the response allow-list")
	}
	if _, exists := got["_debug"]; exists {
		t.Fatal("production response retained a dev-only field")
	}
	message := got["message"].(string)
	if len([]rune(message)) > 200 || strings.Contains(message, "10.1.2.3") || strings.Contains(message, "/etc/private") {
		t.Fatalf("message was not safely bounded and scrubbed: %q", message)
	}
	urlValue := got["url"].(string)
	if len([]rune(urlValue)) > 256 || strings.Contains(urlValue, "secret") {
		t.Fatalf("URL was not safely bounded and redacted: %q", urlValue)
	}
	if len([]rune(got["stack"].(string))) > 2048 {
		t.Fatal("stack exceeded 2KB")
	}
	paths := got["internal_paths"].([]any)
	if strings.Contains(paths[0].(string), "/var/lib") || strings.Contains(paths[1].(string), "127.0.0.1") {
		t.Fatalf("internal paths or addresses were exposed: %#v", paths)
	}
	development, _ := sanitizeSchemaValue(value, schema, nil, "development", "").(map[string]any)
	if development["_debug"] != "internal detail" {
		t.Fatal("development response dropped a dev-only field")
	}
}

func TestCanonicalEnvelopeSanitizerFailsClosedForMalformedJSON(t *testing.T) {
	router := chi.NewRouter()
	router.Use(CanonicalJSONEnvelopeMiddleware())
	router.Get("/api/broken", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"message":"/root/private/config", "token":"must-not-leak"`))
	})

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/broken", nil))
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if strings.Contains(response.Body.String(), "private/config") || strings.Contains(response.Body.String(), "must-not-leak") {
		t.Fatalf("malformed response leaked unsanitized content: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "INTERNAL_ERROR") {
		t.Fatalf("fallback response = %s, want generic internal error", response.Body.String())
	}
}

func TestSanitizeMalformedURLDoesNotEchoCredentialQuery(t *testing.T) {
	got := sanitizePublicString("https://example.test/callback?token=secret%", "url", map[string]any{"format": "uri"})
	if strings.Contains(got, "secret") || got != "[redacted]" {
		t.Fatalf("malformed URL = %q, want complete redaction", got)
	}
}
