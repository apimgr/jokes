package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

func TestTokenViewCookieUsesCurrentAndGraceKeys(t *testing.T) {
	current := []byte("0123456789abcdef0123456789abcdef")
	previous := []byte("abcdef0123456789abcdef0123456789")
	now := time.Now().Add(2 * time.Second).Truncate(time.Second)
	deadline := now.Add(30 * time.Second)
	SetCookieSigningKeys(current, previous, deadline)
	t.Cleanup(func() { SetCookieSigningKeys(nil, nil, time.Time{}) })

	signed := signTokenViewCookie("primary")
	if payload, ok := verifyTokenViewCookie(signed, now); !ok || payload != "primary" {
		t.Fatalf("current signed cookie = %q, %v", payload, ok)
	}
	mac := hmac.New(sha256.New, previous)
	issued := strconv.FormatInt(now.Unix(), 10)
	_, _ = mac.Write([]byte("token-view|17|" + issued))
	old := "17." + issued + "." + hex.EncodeToString(mac.Sum(nil))
	if payload, ok := verifyTokenViewCookie(old, now); !ok || payload != "17" {
		t.Fatalf("grace signed cookie = %q, %v", payload, ok)
	}
	if _, ok := verifyTokenViewCookie(old, deadline.Add(time.Second)); ok {
		t.Fatal("expired previous cookie signing key was accepted")
	}
	if _, ok := verifyTokenViewCookie(signed+"x", now); ok {
		t.Fatal("tampered signed cookie was accepted")
	}
}

func TestCSRFTokenIsHMACBoundAndRegeneratedWhenInvalid(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	SetCSRFTokenSecret(secret)
	t.Cleanup(func() { SetCSRFTokenSecret(nil) })
	request := httptest.NewRequest("GET", "/server/preferences", nil)
	response := httptest.NewRecorder()
	context := &RequestContext{Writer: response}
	context.Request = request
	token := issueCSRFToken(context)
	if !validCSRFToken(token) {
		t.Fatal("issued CSRF token failed HMAC validation")
	}
	if validCSRFToken(token + "x") {
		t.Fatal("tampered CSRF token passed HMAC validation")
	}
	parts := strings.Split(token, ".")
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte("csrf-v1|" + parts[0]))
	if parts[1] != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("CSRF token MAC used an unexpected domain: %q", parts[1])
	}
	if cookie := response.Result().Cookies(); len(cookie) != 1 || cookie[0].Name != csrfCookieName || cookie[0].Value != token || cookie[0].HttpOnly || cookie[0].SameSite != http.SameSiteLaxMode || cookie[0].MaxAge != 30*24*60*60 {
		t.Fatalf("CSRF cookie posture = %+v", cookie)
	}
}

func TestCSRFOriginSignalsUseFetchMetadataThenTrustedOrigin(t *testing.T) {
	ConfigureURLResolution("app.example.test", nil, "127.0.0.1", "")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", "") })
	request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/server/preferences", nil)
	request.Header.Set("Host", "127.0.0.1:8080")
	request.Header.Set("Origin", "https://elsewhere.example")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	if crossSiteFrontendWrite(request) {
		t.Fatal("same-origin fetch metadata did not take precedence over proxy host")
	}
	request.Header.Del("Sec-Fetch-Site")
	request.Header.Set("Origin", strings.TrimSuffix(BuildURL(request, "/"), "/"))
	if crossSiteFrontendWrite(request) {
		t.Fatal("trusted own origin was rejected")
	}
	request.Header.Set("Origin", "null")
	request.Header.Set("Referer", "https://elsewhere.example/form")
	if crossSiteFrontendWrite(request) {
		t.Fatal("null Origin should prove nothing and skip Referer fallback")
	}
	request.Header.Del("Origin")
	if !crossSiteFrontendWrite(request) {
		t.Fatal("cross-site Referer was not rejected when Origin was absent")
	}
}

func TestCSRFFailureNegotiatesJSONPlainTextAndThemedHTML(t *testing.T) {
	SetCSRFTokenSecret([]byte("0123456789abcdef0123456789abcdef"))
	t.Cleanup(func() { SetCSRFTokenSecret(nil) })
	if Templates == nil {
		if err := InitTemplates(); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		name, accept, contentType, want string
	}{
		{"json", "application/json", "application/json", `"error":"CSRF_FAILED"`},
		{"plain text", "text/plain", "text/plain", "Reload the page and submit the form again."},
		{"html", "text/html", "text/html", "Back to the form"},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/server/preferences", nil)
			request.Header.Set("Accept", test.accept)
			response := httptest.NewRecorder()
			ServeCSRFFailure(&RequestContext{Writer: response, Request: request})
			if response.Code != http.StatusForbidden || !strings.Contains(response.Header().Get("Content-Type"), test.contentType) || !strings.Contains(response.Body.String(), test.want) || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("CSRF failure response status=%d type=%q cache=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Header().Get("Cache-Control"), response.Body.String())
			}
		})
	}
}

func TestCSRFMiddlewareUsesFormOrHeaderAndSkipsBackendAndExemptPaths(t *testing.T) {
	SetCSRFTokenSecret([]byte("0123456789abcdef0123456789abcdef"))
	t.Cleanup(func() {
		SetCSRFTokenSecret(nil)
	})
	router := chi.NewRouter()
	router.Use(CSRFMiddleware())
	router.Post("/server/state", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	router.Post("/server/callback/complete", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	router.Post("/api/v1/state", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })

	tokenValue := newLifecycleTestCSRFToken(t)
	for _, test := range []struct {
		name, target string
		cookie       bool
		form         string
		header       string
		bearer       string
		want         int
	}{
		{name: "missing token", target: "/server/state", want: http.StatusForbidden},
		{name: "form token", target: "/server/state", cookie: true, form: tokenValue, want: http.StatusNoContent},
		{name: "header token", target: "/server/state", cookie: true, header: tokenValue, want: http.StatusNoContent},
		{name: "mismatched token", target: "/server/state", cookie: true, form: tokenValue + "x", want: http.StatusForbidden},
		{name: "API bypass", target: "/api/v1/state", want: http.StatusNoContent},
		{name: "frontend callback still requires token", target: "/server/callback/complete", want: http.StatusForbidden},
		{name: "bearer frontend request", target: "/server/state", bearer: "Bearer client-token", want: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, test.target, strings.NewReader(url.Values{"csrf_token": {test.form}}.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if test.cookie {
				request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: tokenValue})
			}
			if test.header != "" {
				request.Header.Set("X-CSRF-Token", test.header)
			}
			if test.bearer != "" {
				request.Header.Set("Authorization", test.bearer)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status = %d, want %d: %s", response.Code, test.want, response.Body.String())
			}
		})
	}
}

func TestCSRFCookieSecureMode(t *testing.T) {
	SetCSRFTokenSecret([]byte("0123456789abcdef0123456789abcdef"))
	ConfigureURLResolution("", nil, "", "")
	t.Cleanup(func() {
		SetCSRFTokenSecret(nil)
		ConfigureURLResolution("", nil, "", "")
	})
	for _, test := range []struct {
		url  string
		want bool
	}{{"https://example.test/", true}, {"http://example.test/", false}} {
		response := httptest.NewRecorder()
		context := &RequestContext{Writer: response}
		context.Request = httptest.NewRequest(http.MethodGet, test.url, nil)
		issueCSRFToken(context)
		cookies := response.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Secure != test.want {
			t.Errorf("request scheme %s produced cookies %+v, want Secure=%t", test.url, cookies, test.want)
		}
	}
}

func newLifecycleTestCSRFToken(t *testing.T) string {
	t.Helper()
	response := httptest.NewRecorder()
	context := &RequestContext{Writer: response}
	context.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	value := issueCSRFToken(context)
	if value == "" {
		t.Fatal("could not issue CSRF token")
	}
	return value
}
