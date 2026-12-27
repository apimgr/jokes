package route

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/server"
)

func TestURLNormalizeMiddlewareCollapsesRepeatedSlashes(t *testing.T) {
	var got string
	handler := URLNormalizeMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		got = request.URL.Path
		writer.WriteHeader(http.StatusOK)
	}))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test//api///v1//items", nil)
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || got != "/api/v1/items" {
		t.Fatalf("normalized request = status %d path %q", response.Code, got)
	}
}

func TestURLNormalizeMiddlewareRedirectsDirectorySlashAfterCollapse(t *testing.T) {
	for _, test := range []struct {
		method string
		want   int
	}{
		{method: http.MethodGet, want: http.StatusMovedPermanently},
		{method: http.MethodPost, want: http.StatusPermanentRedirect},
	} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(test.method, "http://example.test///server/about///?q=one", strings.NewReader("body"))
		URLNormalizeMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("directory request should redirect")
		})).ServeHTTP(response, request)
		if response.Code != test.want || response.Header().Get("Location") != "/server/about?q=one" {
			t.Errorf("redirect = %d %q, want %d /server/about?q=one", response.Code, response.Header().Get("Location"), test.want)
		}
	}
}

func TestURLNormalizeMiddlewareRejectsTraversalBeforeRedirect(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/static/../server/admin/", nil)
	URLNormalizeMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("traversal path reached the handler")
	})).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("traversal redirect status = %d, want 400", response.Code)
	}
}

func TestURLNormalizeRedirectCarriesRequestIDAndSecurityHeaders(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/server/about/", nil)
	URLNormalizeMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("directory request should redirect")
	})).ServeHTTP(response, request)
	if response.Code != http.StatusMovedPermanently {
		t.Fatalf("redirect status = %d, want %d", response.Code, http.StatusMovedPermanently)
	}
	if response.Header().Get("X-Request-ID") == "" {
		t.Fatal("normalization redirect is missing its request ID")
	}
	if response.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("normalization redirect is missing security headers")
	}
}

func TestPathSecurityMiddlewareRejectsEncodedAndDecodedTraversal(t *testing.T) {
	for _, requestPath := range []string{"/static/../server", "/api/files/%2e%2e%2fsecret", "/server/....//secret", "/static/..\\secret"} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "http://example.test"+requestPath, nil)
		PathSecurityMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatalf("unsafe path %q reached the handler", requestPath)
		})).ServeHTTP(response, request)
		if response.Code != http.StatusBadRequest {
			t.Errorf("path %q status = %d, want 400", requestPath, response.Code)
		}
	}
}

func TestPathSecurityMiddlewareUsesCanonicalErrorForInvalidAPIPath(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/api/v1/files/%2e%2e/secret", nil)
	PathSecurityMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("invalid API path reached the handler")
	})).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid API path status = %d, want 400", response.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("invalid API path response is not JSON: %v", err)
	}
	if body["ok"] != false || body["error"] != "BAD_REQUEST" || body["message"] != "The request path is invalid." {
		t.Fatalf("invalid API path body = %v, want canonical BAD_REQUEST envelope", body)
	}
}

func TestPathSecurityMiddlewareRendersThemedHTMLForBrowserTraversal(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/server/%2e%2e/secret", nil)
	request.Header.Set("Accept", "text/html")
	PathSecurityMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("invalid browser path reached the handler")
	})).ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("browser traversal response = %d %q, want themed HTML 400", response.Code, response.Header().Get("Content-Type"))
	}
}

func TestAcceptsHTMLHonorsQualityValues(t *testing.T) {
	for _, test := range []struct {
		accept string
		want   bool
	}{
		{accept: "text/html", want: true},
		{accept: "application/json, text/html;q=0.5", want: true},
		{accept: "text/html;q=0", want: false},
		{accept: "text/html;q=invalid", want: false},
		{accept: "application/json", want: false},
	} {
		if got := acceptsHTML(test.accept); got != test.want {
			t.Errorf("acceptsHTML(%q) = %t, want %t", test.accept, got, test.want)
		}
	}
}

func TestRequestIDMiddlewareValidatesAndEchoesUUIDv4(t *testing.T) {
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	request.Header.Set("X-Request-ID", "not-a-uuid")
	RequestIDMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if commonhttputil.RequestID(request.Context()) == "" || request.Header.Get("X-Request-ID") != commonhttputil.RequestID(request.Context()) {
			t.Error("request ID was not propagated through the request context and header")
		}
	})).ServeHTTP(response, request)
	requestID := response.Header().Get("X-Request-ID")
	if requestID == "" || strings.Count(requestID, "-") != 4 {
		t.Fatalf("generated request ID = %q, want UUIDv4", requestID)
	}
}
