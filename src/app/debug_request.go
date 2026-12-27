package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/server"
)

func debugRequestMiddleware(enabled bool) func(http.Handler) http.Handler {
	if !enabled {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			started := time.Now()
			settings := config.DebugConfig{}
			if current := currentConfig(); current != nil {
				settings = current.Server.Debug
			}
			var requestBody []byte
			var requestBodyTruncated bool
			if settings.IsBodyLoggingEnabled() && request.Body != nil {
				limit := settings.MaxBodyLogBytes()
				originalBody := request.Body
				captured, err := io.ReadAll(io.LimitReader(originalBody, limit+1))
				requestBodyTruncated = int64(len(captured)) > limit
				requestBody = captured
				if requestBodyTruncated {
					requestBody = requestBody[:limit]
				}
				request.Body = io.NopCloser(io.MultiReader(bytes.NewReader(captured), originalBody))
				defer func() { _ = originalBody.Close() }()
				if err != nil {
					requestBodyTruncated = true
				}
			}

			captured := &debugResponseWriter{ResponseWriter: writer}
			if settings.IsBodyLoggingEnabled() {
				captured.maxBody = settings.MaxBodyLogBytes()
			}
			next.ServeHTTP(captured, request)
			if captured.status == 0 {
				captured.status = http.StatusOK
			}
			clientIP := ""
			if resolved := server.ResolveClientIP(request); resolved != nil {
				clientIP = resolved.String()
			}
			entry := map[string]any{
				"method": request.Method, "path": sanitizeDebugLogValue(redactQueryCredentials(request.URL.RequestURI())),
				"status": captured.status, "duration_ms": time.Since(started).Milliseconds(),
				"request_headers":  sanitizeDebugHeaders(request.Header),
				"response_headers": sanitizeDebugHeaders(captured.Header()),
				"request_id":       sanitizeDebugLogValue(request.Header.Get("X-Request-ID")), "remote_addr": clientIP,
			}
			if settings.IsBodyLoggingEnabled() {
				entry["request_body"] = sanitizeDebugLogValue(string(requestBody))
				entry["request_body_truncated"] = requestBodyTruncated
				entry["response_body"] = sanitizeDebugLogValue(string(captured.body))
				entry["response_body_truncated"] = captured.bodyTruncated
			}
			encoded, err := json.Marshal(entry)
			if err == nil {
				logDebugRequest(string(encoded))
			}
		})
	}
}

func logDebugRequest(message string) {
	log.Printf("DEBUG request %s", message)
}

func sanitizeDebugHeaders(headers http.Header) map[string][]string {
	clean := make(map[string][]string, len(headers))
	for key, values := range headers {
		if sensitiveDebugHeader(key) {
			clean[key] = []string{"[REDACTED]"}
			continue
		}
		bounded := make([]string, 0, len(values))
		for _, value := range values {
			bounded = append(bounded, sanitizeDebugLogValue(safeAccessLogField(value)))
		}
		clean[key] = bounded
	}
	return clean
}

func sanitizeDebugLogValue(value string) string {
	return metrics.SanitizeLogMessageWithSecrets(value, configuredLogSecrets(currentConfig()))
}

func sensitiveDebugHeader(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "x-api-key", "x-auth-token", "x-csrf-token":
		return true
	default:
		return strings.Contains(strings.ToLower(key), "token") || strings.Contains(strings.ToLower(key), "secret")
	}
}

type debugResponseWriter struct {
	http.ResponseWriter
	status        int
	maxBody       int64
	body          []byte
	bodyTruncated bool
}

func (writer *debugResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *debugResponseWriter) Write(body []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if writer.maxBody > 0 {
		remaining := writer.maxBody - int64(len(writer.body))
		if remaining > 0 {
			if int64(len(body)) > remaining {
				writer.body = append(writer.body, body[:remaining]...)
				writer.bodyTruncated = true
			} else {
				writer.body = append(writer.body, body...)
			}
		} else if len(body) > 0 {
			writer.bodyTruncated = true
		}
	}
	return writer.ResponseWriter.Write(body)
}

func (writer *debugResponseWriter) Flush() {
	if flusher, ok := writer.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (writer *debugResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := writer.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (writer *debugResponseWriter) Push(target string, options *http.PushOptions) error {
	pusher, ok := writer.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}

func (writer *debugResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }
