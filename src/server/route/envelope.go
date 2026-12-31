package route

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/apiregistry"
)

type bufferedResponseWriter struct {
	header  http.Header
	body    bytes.Buffer
	status  int
	size    int
	written bool
}

func newBufferedResponseWriter(writer http.ResponseWriter) *bufferedResponseWriter {
	return &bufferedResponseWriter{header: writer.Header(), status: http.StatusOK, size: -1}
}

func (w *bufferedResponseWriter) WriteHeader(status int) {
	if !w.written {
		w.status = status
		w.written = true
	}
}

func (w *bufferedResponseWriter) Write(body []byte) (int, error) {
	w.written = true
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.body.Write(body)
	w.size = w.body.Len()
	return n, err
}

func (w *bufferedResponseWriter) Header() http.Header { return w.header }

// CanonicalJSONEnvelopeMiddleware sanitizes registered API responses, enforces
// the shared JSON envelope where required, and preserves native protocols.
func CanonicalJSONEnvelopeMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(original http.ResponseWriter, request *http.Request) {
			if isBinaryAPIPath(request.Method, request.URL.Path) || (!strings.HasPrefix(request.URL.Path, "/api/") && !isRegisteredAPIPath(request.URL.Path)) || strings.Contains(strings.ToLower(request.Header.Get("Accept")), "text/event-stream") {
				next.ServeHTTP(original, request)
				return
			}
			started := time.Now()
			buffered := newBufferedResponseWriter(original)
			next.ServeHTTP(buffered, request)
			if cacheControl := apiResponseCacheControl(request, buffered.status, buffered.header, buffered.body.Bytes()); cacheControl != "" {
				original.Header().Set("Cache-Control", cacheControl)
				if cacheControl == "public, max-age=30" {
					addVaryHeader(original.Header(), "Accept")
					addVaryHeader(original.Header(), "Accept-Language")
				}
			}
			body := buffered.body.Bytes()
			contentType := original.Header().Get("Content-Type")
			finalizeWrite := func() {
				if request.Method != http.MethodGet && request.Method != http.MethodHead && request.Method != http.MethodOptions {
					minimumSensitiveResponseDelay(started)
				}
			}
			if len(body) == 0 || !isJSONContentType(contentType) {
				if strings.HasPrefix(strings.ToLower(contentType), "text/plain") {
					key := ""
					if buffered.status >= http.StatusBadRequest {
						key = "message"
					}
					body = []byte(sanitizePublicString(string(body), key, nil))
				}
				finalizeWrite()
				if len(body) > 0 {
					original.Header().Del("Content-Length")
				}
				original.WriteHeader(buffered.status)
				if len(body) > 0 {
					_, _ = original.Write(body)
				}
				return
			}
			if shouldCanonicalizeJSON(request.URL.Path, buffered.status) {
				wrapped, changed := canonicalEnvelope(body, buffered.status)
				if changed {
					body = wrapped
				}
			}
			sanitized, sanitizeErr := sanitizePublicJSON(body, request.URL.Path, request.Method, buffered.status)
			if sanitizeErr != nil {
				log.Printf("ERROR public JSON response sanitization failed")
				body = []byte("{\"ok\":false,\"error\":\"INTERNAL_ERROR\",\"message\":\"An internal error occurred\"}\n")
				buffered.status = http.StatusInternalServerError
				original.Header().Set("Content-Type", "application/json; charset=utf-8")
			} else {
				body = sanitized
			}
			formatted, formatErr := formatJSONResponse(body)
			if formatErr != nil {
				log.Printf("ERROR public JSON response formatting failed")
				body = []byte("{\"ok\":false,\"error\":\"INTERNAL_ERROR\",\"message\":\"An internal error occurred\"}\n")
				buffered.status = http.StatusInternalServerError
				original.Header().Set("Content-Type", "application/json; charset=utf-8")
			} else {
				body = formatted
			}
			original.Header().Del("Content-Length")
			finalizeWrite()
			original.WriteHeader(buffered.status)
			_, _ = original.Write(body)
		})
	}
}

func isBinaryAPIPath(method, path string) bool {
	registry := apiregistry.Default()
	if registry == nil {
		return false
	}
	if method == http.MethodHead {
		method = http.MethodGet
	}
	for _, route := range registry.Routes() {
		if route.Method == method && route.Binary != "" && matchesRoutePath(route.Path, path) {
			return true
		}
	}
	return false
}

func shouldCanonicalizeJSON(path string, status int) bool {
	if rawAPIResponse(path) {
		return false
	}
	if isGraphQLPath(path) {
		return status == http.StatusUnauthorized || status == http.StatusTooManyRequests
	}
	return true
}

func apiResponseCacheControl(request *http.Request, status int, responseHeader http.Header, responseBody []byte) string {
	path := strings.TrimSuffix(request.URL.Path, ".txt")
	if !strings.HasPrefix(path, "/api/") && !isRegisteredAPIPath(path) {
		return ""
	}
	if status < http.StatusOK || status >= http.StatusMultipleChoices || rawAPIResponse(path) {
		return "no-store"
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		return "private, no-store"
	}
	if isGraphQLPath(path) {
		return graphQLResponseCacheControl(responseBody)
	}
	if request.Header.Get("Authorization") != "" || len(request.Cookies()) > 0 || len(responseHeader.Values("Set-Cookie")) > 0 {
		return "private, no-store"
	}
	for _, value := range responseHeader.Values("Cache-Control") {
		lower := strings.ToLower(value)
		if strings.Contains(lower, "no-store") || strings.Contains(lower, "private") {
			return "private, no-store"
		}
	}
	registry := apiregistry.Default()
	if registry != nil {
		method := request.Method
		if method == http.MethodHead {
			method = http.MethodGet
		}
		for _, route := range registry.Routes() {
			if route.Method == method && route.CacheSafe && route.Auth == "none" && !route.Security && !route.Internal && route.Binary == "" && matchesRoutePath(route.Path, path) {
				return "public, max-age=30"
			}
		}
	}
	return "private, no-store"
}

func graphQLResponseCacheControl(body []byte) string {
	var response struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []json.RawMessage          `json:"errors"`
	}
	if json.Unmarshal(body, &response) != nil || len(response.Errors) > 0 || len(response.Data) == 0 {
		return "private, no-store"
	}
	publicFields := map[string]struct{}{
		"get": {}, "jokesId": {}, "jokesAll": {}, "jokesAllText": {}, "jokesSearch": {}, "jokesSearchText": {}, "jokesCategories": {}, "jokesCategoriesText": {}, "jokesCountText": {},
		"jokesCategoriesCategory": {}, "jokesCount": {}, "__typename": {},
	}
	for field := range response.Data {
		if _, public := publicFields[field]; !public {
			return "private, no-store"
		}
	}
	return "public, max-age=30"
}

func isRegisteredAPIPath(path string) bool {
	registry := apiregistry.Default()
	if registry == nil {
		return false
	}
	for _, route := range registry.Routes() {
		internalMetrics := route.Internal && strings.Contains(route.Path, "/metrics")
		publicAPI := !route.Internal && route.Auth != "service"
		if route.Binary == "" && (internalMetrics || publicAPI) && matchesRoutePath(route.Path, path) {
			return true
		}
	}
	return false
}

func isJSONContentType(contentType string) bool {
	contentType = strings.ToLower(contentType)
	return strings.Contains(contentType, "application/json") || strings.Contains(contentType, "+json")
}

func formatJSONResponse(body []byte) ([]byte, error) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	formatted, err := json.MarshalIndent(decoded, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(formatted, '\n'), nil
}

func isGraphQLPath(path string) bool {
	trimmed := strings.TrimSuffix(path, ".txt")
	return trimmed == "/api/graphql" || strings.HasSuffix(trimmed, "/server/graphql")
}

func rawAPIResponse(path string) bool {
	trimmed := strings.TrimSuffix(path, ".txt")
	if trimmed == "/api/healthz" || trimmed == "/healthz" || trimmed == "/api/swagger" || strings.HasSuffix(trimmed, "/server/healthz") || strings.HasSuffix(trimmed, "/server/swagger") {
		return true
	}
	return strings.HasSuffix(path, "/mcp") || path == "/api/mcp"
}

func canonicalEnvelope(body []byte, status int) ([]byte, bool) {
	var decoded any
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, false
	}
	object, isObject := decoded.(map[string]any)
	if isObject {
		if okValue, exists := object["ok"]; exists {
			if status >= http.StatusBadRequest && okValue == false {
				if _, hasDetails := object["details"]; !hasDetails {
					object["details"] = map[string]any{}
					return marshalCanonical(object), true
				}
			}
			return nil, false
		}
	}
	if status < http.StatusBadRequest {
		return marshalCanonical(map[string]any{"ok": true, "data": decoded}), true
	}
	message := "request failed"
	code := errorCodeForStatus(status)
	if isObject {
		for _, key := range []string{"message", "value", "error"} {
			if value, ok := object[key].(string); ok && strings.TrimSpace(value) != "" {
				message = value
				break
			}
		}
		if value, ok := object["error"].(string); ok && isErrorCode(value) {
			code = value
		}
		if errors, ok := object["errors"].([]any); ok && len(errors) > 0 {
			if first, ok := errors[0].(map[string]any); ok {
				if value, ok := first["message"].(string); ok && strings.TrimSpace(value) != "" {
					message = value
				}
			}
		}
	}
	return marshalCanonical(map[string]any{"ok": false, "error": code, "message": message, "details": map[string]any{}}), true
}

func errorCodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "BAD_REQUEST"
	case http.StatusUnauthorized:
		return "UNAUTHORIZED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusMethodNotAllowed:
		return "METHOD_NOT_ALLOWED"
	case http.StatusConflict:
		return "CONFLICT"
	case http.StatusTooManyRequests:
		return "RATE_LIMITED"
	case http.StatusServiceUnavailable:
		return "MAINTENANCE"
	default:
		return "SERVER_ERROR"
	}
}

func isErrorCode(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range value {
		if (char < 'A' || char > 'Z') && char != '_' && (char < '0' || char > '9') {
			return false
		}
	}
	return true
}

func marshalCanonical(value any) []byte {
	body, _ := json.Marshal(value)
	return body
}
