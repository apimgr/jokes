package route

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
	"github.com/go-chi/chi/v5"
)

func TestResponseCompressionMiddlewareCompressesConfiguredTypes(t *testing.T) {
	SetResponseCompression(config.CompressionConfig{Enabled: true, Level: 5, Types: []string{"application/json"}})
	defer SetResponseCompression(config.CompressionConfig{})
	router := chi.NewRouter()
	router.Use(ResponseCompressionMiddleware())
	router.Get("/", func(w http.ResponseWriter, r *http.Request) {
		writeTestJSON(w, http.StatusOK, map[string]any{"message": strings.Repeat("response-data-", 100)})
	})
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "gzip" || response.Header().Get("Content-Length") != "" || response.Header().Get("Vary") != "Accept-Encoding" {
		t.Fatalf("compression headers = %v", response.Header())
	}
	compressed, err := gzip.NewReader(response.Body)
	if err != nil {
		t.Fatalf("read gzip response: %v", err)
	}
	defer func() { _ = compressed.Close() }()
	body, err := io.ReadAll(compressed)
	if err != nil {
		t.Fatalf("decompress response: %v", err)
	}
	if !strings.Contains(string(body), "response-data-") {
		t.Fatalf("decompressed response is incomplete: %s", body)
	}
}

func TestResponseCompressionRespectsQualityAndMIMEPolicy(t *testing.T) {
	SetResponseCompression(config.CompressionConfig{Enabled: true, Level: 5, Types: []string{"application/json"}})
	defer SetResponseCompression(config.CompressionConfig{})
	router := chi.NewRouter()
	router.Use(ResponseCompressionMiddleware())
	router.Get("/text", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "plain response")
	})
	request := httptest.NewRequest(http.MethodGet, "/text", nil)
	request.Header.Set("Accept-Encoding", "gzip;q=0")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Header().Get("Content-Encoding") != "" || response.Body.String() != "plain response" {
		t.Fatalf("unconfigured response was compressed: headers=%v body=%q", response.Header(), response.Body.String())
	}
	if requestAcceptsGzip("br, gzip;q=0.5") != true || requestAcceptsGzip("gzip;q=0") || requestAcceptsGzip("br") {
		t.Fatal("gzip quality negotiation did not honor the Accept-Encoding header")
	}
}
