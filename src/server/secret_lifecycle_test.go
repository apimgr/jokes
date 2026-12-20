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
	if cookie := response.Result().Cookies(); len(cookie) != 1 || cookie[0].Value != token || cookie[0].HttpOnly || cookie[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("CSRF cookie posture = %+v", cookie)
	}
}

func TestCSRFMiddlewareUsesFormOrHeaderAndSkipsBackendAndExemptPaths(t *testing.T) {
	SetCSRFTokenSecret([]byte("0123456789abcdef0123456789abcdef"))
	SetCSRFSecurityConfig(true, "auto", []string{"/server/callback/*"})
	t.Cleanup(func() {
		SetCSRFTokenSecret(nil)
		SetCSRFSecurityConfig(true, "auto", nil)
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
		{name: "exempt frontend path", target: "/server/callback/complete", want: http.StatusNoContent},
		{name: "bearer frontend request", target: "/server/state", bearer: "Bearer client-token", want: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, test.target, strings.NewReader(url.Values{"csrf_token": {test.form}}.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if test.cookie {
				request.AddCookie(&http.Cookie{Name: "csrf_token", Value: tokenValue})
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
		SetCSRFSecurityConfig(true, "auto", nil)
		ConfigureURLResolution("", nil, "", "")
	})
	for _, test := range []struct {
		mode string
		url  string
		want bool
	}{{"true", "http://example.test/", true}, {"false", "https://example.test/", false}, {"auto", "https://example.test/", true}, {"auto", "http://example.test/", false}} {
		SetCSRFSecurityConfig(true, test.mode, nil)
		response := httptest.NewRecorder()
		context := &RequestContext{Writer: response}
		context.Request = httptest.NewRequest(http.MethodGet, test.url, nil)
		issueCSRFToken(context)
		cookies := response.Result().Cookies()
		if len(cookies) != 1 || cookies[0].Secure != test.want {
			t.Errorf("secure mode %s for %s produced cookies %+v, want Secure=%t", test.mode, test.url, cookies, test.want)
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
