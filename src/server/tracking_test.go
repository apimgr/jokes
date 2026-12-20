package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestTrackingProvidersGenerateExternalTagsOrSameOriginBody(t *testing.T) {
	tests := []struct {
		settings TrackingSettings
		wantTag  string
		wantBody string
	}{
		{TrackingSettings{Type: "google", ID: "G-ABC123"}, "googletagmanager.com", "gtag('config'"},
		{TrackingSettings{Type: "matomo", ID: "1", URL: "https://analytics.example.test"}, "", "matomo.php"},
		{TrackingSettings{Type: "owa", ID: "site", URL: "https://analytics.example.test"}, "", "owa.tracker-combined-min.js"},
		{TrackingSettings{Type: "fathom", ID: "ABCDEFGH"}, "cdn.usefathom.com", ""},
		{TrackingSettings{Type: "plausible", ID: "example.test"}, "plausible.io", ""},
		{TrackingSettings{Type: "umami", ID: "550e8400-e29b-41d4-a716-446655440000", URL: "https://analytics.example.test"}, "analytics.example.test", ""},
		{TrackingSettings{Type: "simple"}, "simpleanalyticscdn.com", ""},
		{TrackingSettings{Type: "cloudflare", ID: "beacon-token"}, "cloudflareinsights.com", ""},
	}
	for _, test := range tests {
		generated, ok := trackerFor(test.settings)
		if !ok {
			t.Errorf("trackerFor(%q) reported disabled", test.settings.Type)
			continue
		}
		if test.wantTag != "" && !strings.Contains(generated.tags, test.wantTag) {
			t.Errorf("%s tags = %q, want host %q", test.settings.Type, generated.tags, test.wantTag)
		}
		if test.wantBody != "" && !strings.Contains(generated.body, test.wantBody) {
			t.Errorf("%s body = %q, want %q", test.settings.Type, generated.body, test.wantBody)
		}
	}
	if _, ok := trackerFor(TrackingSettings{Type: "none"}); ok {
		t.Fatal("disabled tracker was enabled")
	}
	if got := jsString("x\";alert(1)//"); !strings.HasPrefix(got, `"`) || !strings.Contains(got, `\"`) {
		t.Fatalf("JavaScript string was not JSON-escaped: %s", got)
	}
}

func TestTrackingJavaScriptRequiresConsentAndNeverRunsOnOverlay(t *testing.T) {
	previous := CurrentTrackingSettings()
	previousPrivacy, _ := currentPrivacySettings()
	urlConfigMu.RLock()
	previousOnion, previousI2P := urlConfig.onionAddress, urlConfig.i2pAddress
	urlConfigMu.RUnlock()
	SetTrackingSettings(TrackingSettings{Type: "matomo", ID: "1", URL: "https://analytics.example.test"})
	SetOverlayHosts("service.example.onion", previousI2P)
	privacy := previousPrivacy
	privacy.AnalyticsEnabled = true
	SetPrivacySettings(privacy)
	t.Cleanup(func() {
		SetTrackingSettings(previous)
		SetPrivacySettings(previousPrivacy)
		SetOverlayHosts(previousOnion, previousI2P)
	})
	consent := url.PathEscape(`{"essential":true,"analytics":true,"timestamp":1}`)
	request := httptest.NewRequest(http.MethodGet, "/server/tracking.js", nil)
	request.Host = "jokes.example.test"
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	response := httptest.NewRecorder()
	ServeTrackingJavaScript(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "matomo.php") || response.Header().Get("Cache-Control") == "" {
		t.Fatalf("consented tracking response = %d, headers=%v, body=%q", response.Code, response.Header(), response.Body.String())
	}
	request = httptest.NewRequest(http.MethodGet, "/server/tracking.js", nil)
	request.Host = "service.example.onion"
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	response = httptest.NewRecorder()
	ServeTrackingJavaScript(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("overlay tracking response = %d, want 404", response.Code)
	}
	if script, connect := TrackingCSPSources(request); script != "" || connect != "" {
		t.Fatalf("overlay CSP sources = %q, %q", script, connect)
	}
	request = httptest.NewRequest(http.MethodGet, "/server/tracking.js", nil)
	request.Host = "jokes.example.test"
	response = httptest.NewRecorder()
	ServeTrackingJavaScript(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unconsented tracking response = %d, want 404", response.Code)
	}
	if script, connect := TrackingCSPSources(request); script != "" || connect != "" {
		t.Fatalf("unconsented CSP sources = %q, %q", script, connect)
	}
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: consent})
	privacy.AnalyticsEnabled = false
	SetPrivacySettings(privacy)
	response = httptest.NewRecorder()
	ServeTrackingJavaScript(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled analytics response = %d, want 404", response.Code)
	}
}
