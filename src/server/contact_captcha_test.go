package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
)

func TestContactCaptchaProviderHasSimpleFallbackAndKeepsSecretPrivate(t *testing.T) {
	SetContactCaptchaProvider("recaptcha", "public-site-key", "private-secret")
	t.Cleanup(func() { SetContactCaptchaProvider("simple", "", "") })
	request := httptest.NewRequest(http.MethodGet, "/server/contact", nil)
	request.Host = "jokes.example.test"
	context := &RequestContext{Writer: httptest.NewRecorder()}
	context.Request = request

	captcha := localizedContactCaptcha(context, "en")
	if captcha.Provider != "recaptcha" || captcha.SiteKey != "public-site-key" || captcha.Fallback == nil || captcha.Fallback.Provider != "simple" || captcha.Fallback.ID == "" {
		t.Fatalf("provider descriptor = %+v", captcha)
	}
	t.Cleanup(func() { verifyContactCaptcha(captcha.Fallback.ID, "") })
	encoded, err := json.Marshal(captcha)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "private-secret") {
		t.Fatalf("public CAPTCHA descriptor exposed the verification secret: %s", encoded)
	}
}

func TestContactCaptchaUsesSimpleChallengeOnOverlayHosts(t *testing.T) {
	SetContactCaptchaProvider("hcaptcha", "public-site-key", "private-secret")
	SetOverlayHosts("example.onion", "example.i2p")
	t.Cleanup(func() { SetContactCaptchaProvider("simple", "", "") })
	t.Cleanup(func() { SetOverlayHosts("", "") })
	for _, host := range []string{"example.onion", "example.i2p"} {
		request := httptest.NewRequest(http.MethodGet, "/server/contact", nil)
		request.Host = host
		context := &RequestContext{Writer: httptest.NewRecorder()}
		context.Request = request
		captcha := localizedContactCaptcha(context, "en")
		if captcha.Provider != "simple" || captcha.ID == "" || captcha.Fallback != nil {
			t.Errorf("overlay host %q CAPTCHA = %+v", host, captcha)
		}
		t.Cleanup(func() { verifyContactCaptcha(captcha.ID, "") })
	}
	spoofed := httptest.NewRequest(http.MethodGet, "/server/contact", nil)
	spoofed.Host = "spoofed.onion"
	spoofedContext := &RequestContext{Writer: httptest.NewRecorder(), Request: spoofed}
	got := localizedContactCaptcha(spoofedContext, "en")
	if got.Provider != "hcaptcha" || got.Fallback == nil {
		t.Fatalf("unpublished onion host CAPTCHA = %+v; want configured clearnet provider", got)
	}
	t.Cleanup(func() { verifyContactCaptcha(got.Fallback.ID, "") })
}

func TestVerifyExternalCaptchaFailsClosed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("verification request = %s %q", request.Method, request.Header.Get("Content-Type"))
		}
		if err := request.ParseForm(); err != nil {
			t.Errorf("parse verification form: %v", err)
		}
		if request.Form.Get("secret") != "secret-value" || request.Form.Get("response") != "response-value" || request.Form.Get("remoteip") != "192.0.2.4" {
			t.Errorf("verification form contained unexpected values")
		}
		_, _ = writer.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()
	verified, err := verifyExternalCaptchaResultWithContext(context.Background(), server.URL, "secret-value", "response-value", "192.0.2.4")
	if err != nil || !verified {
		t.Fatal("valid provider response was rejected")
	}
	verified, err = verifyExternalCaptchaResultWithContext(context.Background(), server.URL, "secret-value", "", "192.0.2.4")
	if err != nil || verified {
		t.Fatal("invalid empty provider token was accepted")
	}
}

func TestVerifyExternalCaptchaDistinguishesProviderFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	if verified, err := verifyExternalCaptchaResultWithContext(context.Background(), server.URL, "secret-value", "response-value", "192.0.2.4"); verified || err == nil {
		t.Fatalf("provider outage result = %v, %v", verified, err)
	}
	invalid := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(`{"success":false}`))
	}))
	defer invalid.Close()
	if verified, err := verifyExternalCaptchaResultWithContext(context.Background(), invalid.URL, "secret-value", "response-value", "192.0.2.4"); verified || err != nil {
		t.Fatalf("invalid challenge result = %v, %v", verified, err)
	}
}

func TestExternalCaptchaPropagatesRequestID(t *testing.T) {
	const requestID = "550e8400-e29b-41d4-a716-446655440000"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("X-Request-ID"); got != requestID {
			t.Errorf("X-Request-ID = %q, want %q", got, requestID)
		}
		_, _ = writer.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()
	ctx := commonhttputil.WithRequestID(context.Background(), requestID)
	verified, err := verifyExternalCaptchaResultWithContext(ctx, server.URL, "secret-value", "response-value", "192.0.2.4")
	if err != nil || !verified {
		t.Fatalf("captcha verification = %t, %v", verified, err)
	}
}
