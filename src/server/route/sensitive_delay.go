package route

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/metrics"
)

const sensitiveWriteResponseFloor = 100 * time.Millisecond

// SensitiveWriteResponseDelayMiddleware pads frontend state-changing responses
// before the first byte is sent. API responses are padded by their envelope.
func SensitiveWriteResponseDelayMiddleware() func(http.Handler) http.Handler {
	return sensitiveWriteResponseDelayMiddleware(sensitiveWriteResponseFloor, waitResponseFloor)
}

func sensitiveWriteResponseDelayMiddleware(floor time.Duration, wait func(context.Context, time.Duration)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(target http.ResponseWriter, request *http.Request) {
			if !isSensitiveWriteRequest(request) {
				next.ServeHTTP(target, request)
				return
			}
			started := time.Now()
			writer := newDelayedResponseWriter(target)
			next.ServeHTTP(writer, request)
			if writer.flushed || writer.hijacked || isStreamingResponse(writer.header, writer.status) {
				writer.commit()
				return
			}
			if remaining := floor - time.Since(started); remaining > 0 {
				wait(request.Context(), remaining)
			}
			writer.commit()
		})
	}
}

func isSensitiveWriteRequest(request *http.Request) bool {
	if request == nil || request.URL == nil || request.Method == http.MethodGet || request.Method == http.MethodHead || request.Method == http.MethodOptions || request.Method == http.MethodTrace {
		return false
	}
	path := strings.TrimSuffix(request.URL.Path, ".txt")
	if strings.HasPrefix(path, "/api/") || path == "/api" || path == "/graphql" || isRegisteredAPIPath(path) {
		return false
	}
	if request.Header.Get("Upgrade") != "" || strings.Contains(strings.ToLower(request.Header.Get("Accept")), "text/event-stream") {
		return false
	}
	return true
}

func isStreamingResponse(header http.Header, status int) bool {
	return status == http.StatusSwitchingProtocols || strings.HasPrefix(strings.ToLower(header.Get("Content-Type")), "text/event-stream")
}

func waitResponseFloor(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

type delayedResponseWriter struct {
	target      http.ResponseWriter
	header      http.Header
	body        bytes.Buffer
	status      int
	wroteHeader bool
	flushed     bool
	hijacked    bool
	committed   bool
}

func newDelayedResponseWriter(target http.ResponseWriter) *delayedResponseWriter {
	return &delayedResponseWriter{target: target, header: target.Header().Clone(), status: http.StatusOK}
}

func (writer *delayedResponseWriter) Header() http.Header { return writer.header }

func (writer *delayedResponseWriter) WriteHeader(status int) {
	if !writer.wroteHeader {
		writer.status = status
		writer.wroteHeader = true
	}
}

func (writer *delayedResponseWriter) Write(body []byte) (int, error) {
	if writer.committed {
		return writer.target.Write(body)
	}
	if !writer.wroteHeader {
		writer.status = http.StatusOK
		writer.wroteHeader = true
	}
	return writer.body.Write(body)
}

func (writer *delayedResponseWriter) WriteString(value string) (int, error) {
	return writer.Write([]byte(value))
}

func (writer *delayedResponseWriter) Flush() {
	writer.flushed = true
	writer.commit()
	if flusher, ok := writer.target.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (writer *delayedResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := writer.target.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	writer.hijacked = true
	writer.commit()
	return hijacker.Hijack()
}

func (writer *delayedResponseWriter) Unwrap() http.ResponseWriter { return writer.target }

func (writer *delayedResponseWriter) commit() {
	if writer.committed {
		return
	}
	writer.committed = true
	for key := range writer.target.Header() {
		writer.target.Header().Del(key)
	}
	for key, values := range writer.header {
		for _, value := range values {
			writer.target.Header().Add(key, value)
		}
	}
	writer.target.WriteHeader(writer.status)
	if writer.body.Len() > 0 {
		if _, err := io.Copy(writer.target, &writer.body); err != nil {
			log.Printf("WARN delayed response write failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
	}
}
