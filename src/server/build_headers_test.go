package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBuildStampCookieSecureFlagFollowsPublishedI2PHost(t *testing.T) {
	SetOverlayHosts("", "jokes-example.b32.i2p")
	t.Cleanup(func() { SetOverlayHosts("", "") })
	handler := HTMLBuildHeadersMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))

	for _, test := range []struct {
		name       string
		host       string
		wantSecure bool
	}{
		{name: "clearnet", host: "jokes.example.test", wantSecure: true},
		{name: "published I2P", host: "jokes-example.b32.i2p", wantSecure: false},
		{name: "unpublished I2P suffix", host: "spoofed.b32.i2p", wantSecure: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://"+test.host+"/", nil)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			var buildCookie *http.Cookie
			for _, cookie := range response.Result().Cookies() {
				if cookie.Name == buildCookieName {
					buildCookie = cookie
				}
			}
			if buildCookie == nil {
				t.Fatal("HTML response omitted build-stamp cookie")
			}
			if buildCookie.Secure != test.wantSecure {
				t.Errorf("build cookie Secure = %t, want %t", buildCookie.Secure, test.wantSecure)
			}
		})
	}
}
