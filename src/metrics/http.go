package metrics

import (
	"bufio"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

var (
	uuidPathSegment    = regexp.MustCompile(`(?i)/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}(/|$)`)
	numericPathSegment = regexp.MustCompile(`/[0-9]+(/|$)`)
	privateIPInLog     = regexp.MustCompile(`(?i)\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|127\.\d{1,3}\.\d{1,3}\.\d{1,3}|169\.254\.\d{1,3}\.\d{1,3})\b`)
	privateIPv6InLog   = regexp.MustCompile(`(?i)\[?[0-9a-f:]{2,}\]?`)
	internalPathInLog  = regexp.MustCompile(`(?i)(^|[\s"'=:(])((?:/root/|/home/|/etc/|/var/|/tmp/|/opt/|/usr/|/srv/|/mnt/|/run/|/data/|/workspace/|/workspaces/|/project/|/projects/|/app/|/config/|/logs/|/users/|/applications/|/library/|/volumes/|/system/|/private/|[a-z]:\\(?:users|programdata|windows)\\)[^\s\"'<>]*)`)
)

// NormalizePath prevents per-resource identifiers from creating unbounded
// Prometheus label cardinality.
func NormalizePath(path string) string {
	path = uuidPathSegment.ReplaceAllString(path, "/:id${1}")
	path = numericPathSegment.ReplaceAllString(path, "/:id${1}")
	if path == "" {
		return "/"
	}
	return path
}

// Middleware instruments a net/http handler and uses chi's route template
// when available so identifiers never enter metric labels.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		method := normalizedMethod(r.Method)
		path := NormalizePath(r.URL.Path)
		m.HTTPActiveRequests.Inc()
		defer m.HTTPActiveRequests.Dec()
		requestBody := &countingReadCloser{ReadCloser: r.Body}
		if r.Body != nil {
			r.Body = requestBody
		}
		wrapped := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(wrapped, r)
		if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
			if pattern := routeContext.RoutePattern(); pattern != "" {
				path = pattern
			}
		}
		m.HTTPRequestSize.WithLabelValues(method, path).Observe(float64(requestBody.bytesRead))
		m.HTTPRequestsTotal.WithLabelValues(method, path, strconv.Itoa(wrapped.status)).Inc()
		m.HTTPRequestDuration.WithLabelValues(method, path).Observe(time.Since(started).Seconds())
		m.HTTPResponseSize.WithLabelValues(method, path).Observe(float64(wrapped.size))
	})
}

func normalizedMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions, http.MethodHead:
		return method
	default:
		return "OTHER"
	}
}

type responseRecorder struct {
	http.ResponseWriter
	status      int
	size        int
	wroteHeader bool
}

func (w *responseRecorder) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseRecorder) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	count, err := w.ResponseWriter.Write(body)
	w.size += count
	return count, err
}

func (w *responseRecorder) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *responseRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (w *responseRecorder) Push(target string, options *http.PushOptions) error {
	if pusher, ok := w.ResponseWriter.(http.Pusher); ok {
		return pusher.Push(target, options)
	}
	return http.ErrNotSupported
}

func (w *responseRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type countingReadCloser struct {
	io.ReadCloser
	bytesRead int64
}

func (r *countingReadCloser) Read(buffer []byte) (int, error) {
	count, err := r.ReadCloser.Read(buffer)
	r.bytesRead += int64(count)
	return count, err
}

// AuthHandler protects one service endpoint with its own bearer token. Tokens
// are accepted only in Authorization headers and are never included in errors.
func AuthHandler(token string, allowUnauthenticated bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if allowUnauthenticated {
			next.ServeHTTP(w, r)
			return
		}
		if token == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		authorization := r.Header.Get("Authorization")
		expected := "Bearer " + token
		if len(authorization) != len(expected) || subtle.ConstantTimeCompare([]byte(authorization), []byte(expected)) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// HTTPHandlers returns handlers for the three service formats. The caller
// registers aliases to these same handler values; aliases must never redirect.
func (m *Metrics) HTTPHandlers(loki *LokiSink, allowUnauthenticated bool, tokens map[string]string) map[string]http.Handler {
	return map[string]http.Handler{
		"prometheus": AuthHandler(tokens["prometheus"], allowUnauthenticated, m.PrometheusHandler()),
		"grafana":    AuthHandler(tokens["grafana"], allowUnauthenticated, GrafanaHandler()),
		"loki":       AuthHandler(tokens["loki"], allowUnauthenticated, LokiStatusHandler(loki)),
	}
}

// SanitizeLogMessage redacts common credential-bearing fields before Loki or
// structured logs receive an entry.
func SanitizeLogMessage(message string) string {
	message = bearerSecret.ReplaceAllString(message, `Authorization: Bearer [REDACTED]`)
	for _, key := range []string{"password", "token", "session", "code", "key", "secret", "auth", "pwd", "api_key", "apikey", "access_token", "refresh_token", "authorization"} {
		pattern := regexp.MustCompile(`(?i)(["']?` + regexp.QuoteMeta(key) + `["']?\s*[:=]\s*["']?)[^\s,"'}]+`)
		message = pattern.ReplaceAllString(message, `${1}[REDACTED]`)
	}
	message = privateIPInLog.ReplaceAllString(message, "[redacted]")
	message = privateIPv6InLog.ReplaceAllStringFunc(message, func(candidate string) string {
		address, err := netip.ParseAddr(strings.Trim(candidate, "[]"))
		if err != nil {
			return candidate
		}
		if address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsUnspecified() {
			return "[redacted]"
		}
		return candidate
	})
	message = internalPathInLog.ReplaceAllString(message, `${1}[redacted]`)
	return strings.TrimSpace(message)
}

// SanitizeLogMessageWithSecrets removes configured credential values and applies standard log redaction.
func SanitizeLogMessageWithSecrets(message string, secrets []string) string {
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[REDACTED]")
		}
	}
	return SanitizeLogMessage(message)
}

var bearerSecret = regexp.MustCompile(`(?i)bearer\s+[A-Za-z0-9._~+/-]+=*`)
