package route

import (
	"log"
	"net/http"
	"path"
	"regexp"
	"strings"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/google/uuid"
)

var repeatedSlashes = regexp.MustCompile(`/{2,}`)

// URLNormalizeMiddleware collapses repeated slashes and redirects non-root
// directory URLs to their canonical no-trailing-slash form.
func URLNormalizeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		canonical := repeatedSlashes.ReplaceAllString(request.URL.Path, "/")
		request.URL.Path = canonical
		request.URL.RawPath = ""
		if canonical == "/" || !strings.HasSuffix(canonical, "/") {
			next.ServeHTTP(writer, request)
			return
		}
		lastSegment := canonical[strings.LastIndex(canonical, "/"):]
		if strings.Contains(lastSegment, ".") {
			next.ServeHTTP(writer, request)
			return
		}
		canonical = strings.TrimSuffix(canonical, "/")
		if canonical == "" {
			canonical = "/"
		}
		if request.URL.RawQuery != "" {
			canonical += "?" + request.URL.RawQuery
		}
		status := http.StatusMovedPermanently
		if request.Method != http.MethodGet && request.Method != http.MethodHead {
			status = http.StatusPermanentRedirect
		}
		redirectHandler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, canonical, status)
		})
		RequestIDMiddleware(PathSecurityMiddleware(SecurityHeadersMiddleware(redirectHandler))).ServeHTTP(writer, request)
	})
}

// RequestIDMiddleware validates or generates a UUIDv4 request identifier and
// carries it in both the request context and the response header.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requestID := request.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = request.Header.Get("X-Correlation-ID")
		}
		if requestID == "" {
			requestID = request.Header.Get("X-Trace-ID")
		}
		parsed, parseErr := uuid.Parse(requestID)
		if parseErr != nil || parsed.Version() != 4 {
			if requestID != "" {
				log.Printf("WARN invalid request id; generated a new request id")
			}
			generated, err := uuid.NewRandom()
			if err != nil {
				log.Printf("ERROR generate request id: %v", err)
				applySecurityHeaders(writer.Header(), request, currentSecurityHeaderSettings())
				http.Error(writer, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			requestID = generated.String()
		}
		writer.Header().Set("X-Request-ID", requestID)
		request.Header.Set("X-Request-ID", requestID)
		ctx := commonhttputil.WithRequestID(request.Context(), requestID)
		next.ServeHTTP(writer, request.WithContext(ctx))
	})
}

// PathSecurityMiddleware blocks encoded and decoded traversal attempts before
// authentication or route dispatch.
func PathSecurityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		original := request.URL.Path
		rawPath := request.URL.RawPath
		if rawPath == "" {
			rawPath = request.URL.EscapedPath()
		}
		if strings.Contains(original, "..") || strings.Contains(rawPath, "..") ||
			strings.Contains(strings.ToLower(rawPath), "%2e") || strings.Contains(original, "\\") {
			if isAPIPath(original) {
				writeJSON(writer, http.StatusBadRequest, map[string]any{
					"ok":      false,
					"error":   "BAD_REQUEST",
					"message": "invalid API path",
					"details": map[string]any{},
				})
				return
			}
			language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
			http.Error(writer, i18n.T(language, "errors.bad_request"), http.StatusBadRequest)
			return
		}
		cleaned := path.Clean(original)
		if !strings.HasPrefix(cleaned, "/") {
			cleaned = "/" + cleaned
		}
		if original != "/" && strings.HasSuffix(original, "/") && !strings.HasSuffix(cleaned, "/") {
			cleaned += "/"
		}
		request.URL.Path = cleaned
		request.URL.RawPath = ""
		next.ServeHTTP(writer, request)
	})
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}
