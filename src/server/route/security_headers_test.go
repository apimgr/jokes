package route

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	serverapp "github.com/apimgr/jokes/src/server"
	"github.com/go-chi/chi/v5"
)

func TestSecurityHeadersMiddlewareIncludesBaselineAndRequestID(t *testing.T) {
	SetSecurityHeaderSettings(SecurityHeaderSettings{CSPEnabled: true, CSPReportsEnabled: true, CSPMode: "enforce", HSTSEnabled: true, HSTSMaxAge: 63072000, HSTSIncludeSubdomains: true, HSTSPreload: true, COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin", CrossDomainPolicies: "none", OriginAgentCluster: true, NEL: NELHeaderSettings{Enabled: true, MaxAge: 2592000, IncludeSubdomains: true, SampleRate: 1}})
	t.Cleanup(func() {
		SetSecurityHeaderSettings(SecurityHeaderSettings{CSPEnabled: true, CSPReportsEnabled: true, CSPMode: "enforce", COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin", CrossDomainPolicies: "none", OriginAgentCluster: true})
	})
	handler := SecurityHeadersMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { writer.WriteHeader(http.StatusNotFound) }))
	request := httptest.NewRequest(http.MethodGet, "http://example.test/missing", nil)
	request.Header.Set("X-Request-ID", "62b90711-6f88-4a8f-9917-37105410e4f1")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	for name, expected := range map[string]string{
		"X-Content-Type-Options": "nosniff", "X-Frame-Options": "SAMEORIGIN", "X-XSS-Protection": "1; mode=block",
		"Referrer-Policy": "strict-origin-when-cross-origin", "X-Permitted-Cross-Domain-Policies": "none",
		"Origin-Agent-Cluster": "?1", "Cross-Origin-Opener-Policy": "unsafe-none",
		"Cross-Origin-Embedder-Policy": "unsafe-none", "Cross-Origin-Resource-Policy": "cross-origin",
		"X-Request-ID": request.Header.Get("X-Request-ID"),
	} {
		if got := response.Header().Get(name); got != expected {
			t.Errorf("%s = %q, want %q", name, got, expected)
		}
	}
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.Code)
	}
	if got := response.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") || !strings.Contains(got, "report-to default") {
		t.Errorf("CSP missing required defaults/reporting: %q", got)
	}
	if got := response.Header().Get("Reporting-Endpoints"); !strings.Contains(got, "/api/v1/server/reports/default") || !strings.Contains(got, "/api/v1/server/reports/nel") {
		t.Errorf("Reporting-Endpoints = %q", got)
	}
	if got := response.Header().Get("NEL"); !strings.Contains(got, `"report_to":"nel"`) {
		t.Errorf("NEL = %q", got)
	}
}

func TestReportIngestionAcceptsAndDiscardsWithoutEchoingPayload(t *testing.T) {
	SetSecurityHeaderSettings(SecurityHeaderSettings{CSPReportsEnabled: true, CSPReportsSampleRate: 1})
	t.Cleanup(func() { SetSecurityHeaderSettings(SecurityHeaderSettings{}) })
	previousWriter, previousFlags := log.Writer(), log.Flags()
	var output bytes.Buffer
	var recordedEvent string
	var recordedDetails map[string]any
	serverapp.SetRequestAuditRecorder(func(_ *http.Request, event string, details map[string]any) error {
		recordedEvent = event
		recordedDetails = details
		return nil
	})
	log.SetOutput(&output)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
		serverapp.SetRequestAuditRecorder(nil)
	})
	for _, test := range []struct {
		path, media, body string
		wantLogged        string
	}{
		{"/server/reports/csp", "application/csp-report", `{"csp-report":{"document-uri":"https://private.example/path","violated-directive":"script-src","blocked-uri":"https://secret.example"}}`, "security.csp_violation"},
		{"/server/reports/csp", "application/csp-report", `{"csp-report":{"blocked-uri":"https://secret.example"}}`, ""},
		{"/server/reports/default", "application/reports+json", `[{"type":"deprecation","body":{"url":"https://private.example/path"}}]`, "security.browser_report"},
		{"/server/reports/default", "application/reports+json", `[{"type":"deprecation","url":"https://private.example/path"}]`, ""},
		{"/server/reports/nel", "application/reports+json", "{malformed", ""},
	} {
		handler := reportIngestionHandler()
		request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
		request = withReportName(request, strings.TrimPrefix(test.path, "/server/reports/"))
		request.Header.Set("Content-Type", test.media)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Errorf("%s response = %d %q", test.path, response.Code, response.Body.String())
		}
		if test.wantLogged != "" && !strings.Contains(output.String(), test.wantLogged) {
			t.Errorf("report event %q missing from logs", test.wantLogged)
		}
	}
	if strings.Contains(output.String(), "private.example") || strings.Contains(output.String(), "secret.example") {
		t.Fatal("raw report data leaked into logs")
	}
	if recordedEvent != "security.browser_report" || recordedDetails["route_name"] != "default" || recordedDetails["media_type"] != "application/reports+json" || recordedDetails["report_count"] != 1 {
		t.Fatalf("browser report audit event = %q %#v", recordedEvent, recordedDetails)
	}
	request := httptest.NewRequest(http.MethodPost, "/server/reports/default", strings.NewReader("[]"))
	request.Header.Set("Content-Type", "text/plain")
	response := httptest.NewRecorder()
	request = withReportName(request, "default")
	reportIngestionHandler().ServeHTTP(response, request)
	if response.Code != http.StatusUnsupportedMediaType || !strings.Contains(response.Body.String(), "UNSUPPORTED_MEDIA_TYPE") {
		t.Fatalf("unsupported media response = %d %s", response.Code, response.Body.String())
	}
	unknown := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/unknown", strings.NewReader("[]"))
	unknown.Header.Set("Content-Type", "application/reports+json")
	unknown = withReportName(unknown, "unknown")
	unknownResponse := httptest.NewRecorder()
	reportIngestionHandler().ServeHTTP(unknownResponse, unknown)
	if unknownResponse.Code != http.StatusNotFound || !strings.Contains(unknownResponse.Body.String(), "NOT_FOUND") {
		t.Fatalf("unknown report name response = %d %s", unknownResponse.Code, unknownResponse.Body.String())
	}
}

func withReportName(request *http.Request, name string) *http.Request {
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("name", name)
	return request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeContext))
}

func TestBrowserReportRateLimitsUseBothConfiguredWindows(t *testing.T) {
	settings := currentSecurityHeaderSettings()
	settings.ReportRateLimitPerMinute = 60
	settings.ReportRateLimitIPBurst = 10
	SetSecurityHeaderSettings(settings)
	t.Cleanup(func() {
		SetSecurityHeaderSettings(SecurityHeaderSettings{ReportRateLimitPerMinute: 60, ReportRateLimitIPBurst: 10})
	})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/reports/default", nil)
	request.RemoteAddr = "192.0.2.88:12345"
	limited := false
	for index := 0; index < 11; index++ {
		response := httptest.NewRecorder()
		if enforceBrowserReportLimits(response, request, "192.0.2.88") {
			continue
		}
		limited = true
		if response.Code != http.StatusTooManyRequests || response.Body.Len() != 0 || response.Header().Get("Retry-After") == "" {
			t.Fatalf("rate-limit response = %d %q headers=%v", response.Code, response.Body.String(), response.Header())
		}
	}
	if !limited {
		t.Fatal("burst report limit was not enforced")
	}
}

func TestBrowserReportRoutesAreRegisteredForAllReportGroups(t *testing.T) {
	router := chi.NewRouter()
	SetupRoutesWithLimits(router, true, 120, time.Minute)
	for _, path := range []string{"/api/v1/server/reports/default", "/api/v1/server/reports/nel", "/api/v1/server/reports/csp"} {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("[]"))
		request.Header.Set("Content-Type", "application/reports+json")
		if strings.HasSuffix(path, "/csp") {
			request.Header.Set("Content-Type", "application/csp-report")
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusNoContent {
			t.Errorf("POST %s status = %d, want 204 (body %s)", path, response.Code, response.Body.String())
		}
	}
}

func TestSecurityHeadersMiddlewareSecureAndOverlayConditions(t *testing.T) {
	settings := SecurityHeaderSettings{HSTSEnabled: true, HSTSMaxAge: 63072000, HSTSIncludeSubdomains: true, HSTSPreload: true, CSPEnabled: true, CSPMode: "enforce", COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin"}
	SetSecurityHeaderSettings(settings)
	handler := SecurityHeadersMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	secure := httptest.NewRequest(http.MethodGet, "https://example.test/", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, secure)
	if got := response.Header().Get("Strict-Transport-Security"); got != "max-age=63072000; includeSubDomains; preload" {
		t.Errorf("HSTS = %q", got)
	}
	plain := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	plainResponse := httptest.NewRecorder()
	handler.ServeHTTP(plainResponse, plain)
	if got := plainResponse.Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("plain HTTP HSTS = %q", got)
	}
	if strings.Contains(plainResponse.Header().Get("Content-Security-Policy"), "upgrade-insecure-requests") {
		t.Error("plain HTTP CSP unexpectedly upgrades insecure requests")
	}
}

func TestSecurityHeadersMiddlewareReportOnlyUsesReportOnlyHeader(t *testing.T) {
	SetSecurityHeaderSettings(SecurityHeaderSettings{CSPEnabled: true, CSPReportsEnabled: true, CSPMode: "report-only", COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin"})
	handler := SecurityHeadersMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://example.test/", nil))
	if response.Header().Get("Content-Security-Policy") != "" {
		t.Fatal("enforcing CSP header was set in report-only mode")
	}
	if response.Header().Get("Content-Security-Policy-Report-Only") == "" {
		t.Fatal("report-only CSP header was not set")
	}
}

func TestSecFetchSiteRejectsOnlyExplicitCrossSiteFrontendWrites(t *testing.T) {
	serverapp.SetCSRFSecurityConfig(true, "auto", []string{"/server/exempt"})
	t.Cleanup(func() { serverapp.SetCSRFSecurityConfig(true, "auto", nil) })
	settings := SecurityHeaderSettings{SecFetchValidation: true}
	for _, test := range []struct {
		name, path, site, authorization string
		wantReject                      bool
	}{
		{"cross-site write", "/server/preferences", "cross-site", "", true},
		{"missing signal", "/server/preferences", "", "", false},
		{"same-origin write", "/server/preferences", "same-origin", "", false},
		{"bearer write", "/server/preferences", "cross-site", "Bearer linked-token", false},
		{"csrf exempt write", "/server/exempt", "cross-site", "", false},
		{"API write", "/api/v1/server/preferences", "cross-site", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, test.path, nil)
			if test.site != "" {
				request.Header.Set("Sec-Fetch-Site", test.site)
			}
			if test.authorization != "" {
				request.Header.Set("Authorization", test.authorization)
			}
			response := httptest.NewRecorder()
			allowed := validateSecFetchRequest(response, request, settings)
			if allowed == test.wantReject {
				t.Fatalf("allowed=%t, want reject=%t (response %d)", allowed, test.wantReject, response.Code)
			}
			if test.wantReject && response.Code != http.StatusForbidden {
				t.Fatalf("status=%d, want 403", response.Code)
			}
		})
	}
}

func TestSecFetchIframeUsesPageRegistrationAndFrameAncestors(t *testing.T) {
	settings := SecurityHeaderSettings{SecFetchValidation: true, CSPDirectives: map[string]CSPDirectiveSetting{}}
	for _, test := range []struct {
		name, path, site, referer string
		sources                   map[string]CSPDirectiveSetting
		wantReject                bool
	}{
		{"disallowed page iframe", "/server/privacy", "cross-site", "https://outside.example/", nil, true},
		{"same-origin page iframe", "/server/privacy", "same-origin", "http://example.test/", nil, false},
		{"configured frame ancestor", "/server/privacy", "cross-site", "https://allowed.example/", map[string]CSPDirectiveSetting{"frame_ancestors": {Extra: "https://allowed.example"}}, false},
		{"non-document path", "/api/v1/jokes/random", "cross-site", "https://outside.example/", nil, false},
		{"missing fetch destination", "/server/privacy", "cross-site", "https://outside.example/", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://example.test"+test.path, nil)
			if test.name != "missing fetch destination" {
				request.Header.Set("Sec-Fetch-Dest", "iframe")
			}
			if test.site != "" {
				request.Header.Set("Sec-Fetch-Site", test.site)
			}
			if test.referer != "" {
				request.Header.Set("Referer", test.referer)
			}
			localSettings := settings
			localSettings.CSPDirectives = test.sources
			response := httptest.NewRecorder()
			allowed := validateSecFetchRequest(response, request, localSettings)
			if allowed == test.wantReject {
				t.Fatalf("allowed=%t, want reject=%t (response %d)", allowed, test.wantReject, response.Code)
			}
		})
	}
}

func TestSecFetchUserOnlyRejectsSensitiveOperatorStateChange(t *testing.T) {
	serverapp.SetOperatorToken("test-operator-secret")
	t.Cleanup(func() { serverapp.SetOperatorToken("") })
	request := httptest.NewRequest(http.MethodPost, "/debug/vars", nil)
	request.Header.Set("Authorization", "Bearer test-operator-secret")
	request.Header.Set("Sec-Fetch-User", "?0")
	response := httptest.NewRecorder()
	if validateSecFetchRequest(response, request, SecurityHeaderSettings{SecFetchValidation: true}) || response.Code != http.StatusForbidden {
		t.Fatalf("operator navigation rejection = %d", response.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/server/contact", nil)
	request.Header.Set("Sec-Fetch-User", "?0")
	response = httptest.NewRecorder()
	if !validateSecFetchRequest(response, request, SecurityHeaderSettings{SecFetchValidation: true}) {
		t.Fatal("ordinary state change was rejected by Sec-Fetch-User")
	}
}

func TestServerTimingIsDebugOnlyAndContainsNoSubsystemDetails(t *testing.T) {
	settings := SecurityHeaderSettings{ServerTimingInDebugOnly: true, COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin"}
	SetSecurityHeaderSettings(settings)
	defer SetSecurityHeaderSettings(SecurityHeaderSettings{})
	handler := SecurityHeadersMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		commonhttputil.RecordServerTiming(request.Context(), "db", 12*time.Millisecond)
		commonhttputil.RecordServerTiming(request.Context(), "render", 3*time.Millisecond)
		_, _ = writer.Write([]byte("ok"))
	}))
	t.Setenv("DEBUG", "false")
	production := httptest.NewRecorder()
	handler.ServeHTTP(production, httptest.NewRequest(http.MethodGet, "http://example.test/", nil))
	if production.Header().Get("Server-Timing") != "" {
		t.Fatalf("production Server-Timing = %q", production.Header().Get("Server-Timing"))
	}
	t.Setenv("DEBUG", "true")
	debug := httptest.NewRecorder()
	handler.ServeHTTP(debug, httptest.NewRequest(http.MethodGet, "http://example.test/", nil))
	value := debug.Header().Get("Server-Timing")
	if !strings.HasPrefix(value, "db;dur=12.0, render;dur=3.0, total;dur=") {
		t.Fatalf("debug Server-Timing = %q", value)
	}
}
