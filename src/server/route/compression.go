package route

import (
	"bufio"
	"compress/gzip"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/apimgr/jokes/src/config"
)

type responseCompressionPolicy struct {
	enabled bool
	level   int
	types   map[string]struct{}
}

var responseCompressionState atomic.Pointer[responseCompressionPolicy]

// SetResponseCompression replaces the live compression policy after config load or reload.
func SetResponseCompression(configuration config.CompressionConfig) {
	policy := &responseCompressionPolicy{enabled: configuration.Enabled, level: configuration.Level, types: make(map[string]struct{}, len(configuration.Types))}
	if policy.level < gzip.BestSpeed || policy.level > gzip.BestCompression {
		policy.level = 5
	}
	for _, mediaType := range configuration.Types {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
		if mediaType != "" {
			policy.types[mediaType] = struct{}{}
		}
	}
	responseCompressionState.Store(policy)
}

type gzipResponseWriter struct {
	http.ResponseWriter
	request  *http.Request
	policy   *responseCompressionPolicy
	compress *gzip.Writer
	started  bool
}

func (writer *gzipResponseWriter) WriteHeader(status int) {
	if writer.started {
		return
	}
	writer.started = true
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(writer.Header().Get("Content-Type"), ";", 2)[0]))
	if _, compressible := writer.policy.types[mediaType]; compressible {
		addVaryHeader(writer.Header(), "Accept-Encoding")
		if writer.policy.enabled && requestAcceptsGzip(writer.request.Header.Get("Accept-Encoding")) && writer.request.Method != http.MethodHead && status != http.StatusNoContent && status != http.StatusNotModified && status >= 200 {
			if writer.Header().Get("Content-Encoding") == "" {
				writer.compress, _ = gzip.NewWriterLevel(writer.ResponseWriter, writer.policy.level)
				if writer.compress != nil {
					writer.Header().Set("Content-Encoding", "gzip")
					writer.Header().Del("Content-Length")
				}
			}
		}
	}
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *gzipResponseWriter) Write(body []byte) (int, error) {
	if !writer.started {
		writer.WriteHeader(http.StatusOK)
	}
	if writer.compress != nil {
		return writer.compress.Write(body)
	}
	return writer.ResponseWriter.Write(body)
}

func (writer *gzipResponseWriter) WriteString(body string) (int, error) {
	return writer.Write([]byte(body))
}

func (writer *gzipResponseWriter) Flush() {
	if !writer.started {
		writer.WriteHeader(http.StatusOK)
	}
	if writer.compress != nil {
		_ = writer.compress.Flush()
	}
	if flusher, ok := writer.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (writer *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := writer.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (writer *gzipResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

// ResponseCompressionMiddleware compresses configured response media types with gzip.
func ResponseCompressionMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			policy := responseCompressionState.Load()
			if policy == nil || len(policy.types) == 0 || strings.Contains(strings.ToLower(request.Header.Get("Accept")), "text/event-stream") {
				next.ServeHTTP(w, request)
				return
			}
			writer := &gzipResponseWriter{ResponseWriter: w, request: request, policy: policy}
			next.ServeHTTP(writer, request)
			if writer.compress != nil {
				_ = writer.compress.Close()
			}
		})
	}
}

func requestAcceptsGzip(header string) bool {
	for _, item := range strings.Split(header, ",") {
		parts := strings.Split(item, ";")
		if !strings.EqualFold(strings.TrimSpace(parts[0]), "gzip") {
			continue
		}
		accepted := true
		for _, parameter := range parts[1:] {
			name, value, found := strings.Cut(strings.TrimSpace(parameter), "=")
			if found && strings.EqualFold(strings.TrimSpace(name), "q") {
				quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				accepted = err == nil && quality > 0
			}
		}
		return accepted
	}
	return false
}

func addVaryHeader(header http.Header, value string) {
	for _, current := range header.Values("Vary") {
		for _, item := range strings.Split(current, ",") {
			if strings.EqualFold(strings.TrimSpace(item), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}
