package server

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
)

func TestContactRateLimitsAndDuplicateWindow(t *testing.T) {
	previous := currentContactAntispamConfig()
	SetContactAntispamConfig(config.ContactAntispamConfig{Window: "1h", PerIP: 1, DuplicateWindowHours: 1})
	t.Cleanup(func() { SetContactAntispamConfig(previous) })
	request := httptest.NewRequest("POST", "/server/contact", nil)
	request.RemoteAddr, request.Host = "192.0.2.50:1234", "jokes.example.test"
	context := &RequestContext{Writer: httptest.NewRecorder()}
	context.Request = request
	if reason, _ := checkContactRateLimits(context, "one@example.test", true); reason != "" {
		t.Fatalf("first rate check = %q", reason)
	}
	if reason, retry := checkContactRateLimits(context, "two@example.test", false); reason != "rate_ip" || retry < 1 {
		t.Fatalf("second rate check = %q, %d", reason, retry)
	}
	values := map[string]string{"email": "one@example.test", "subject": " A subject ", "message": "hello   there"}
	if contactIsDuplicate(values, time.Now()) {
		t.Fatal("first submission was treated as a duplicate")
	}
	values["subject"], values["message"] = "a SUBJECT", "hello there"
	if !contactIsDuplicate(values, time.Now()) {
		t.Fatal("normalized repeated submission was not detected")
	}
}

func TestContactMarkupConfigAndStrikeBan(t *testing.T) {
	previous := currentContactAntispamConfig()
	SetContactAntispamConfig(config.ContactAntispamConfig{Window: "1h", RejectMarkup: true, Strikes: 1, BanHours: 1})
	t.Cleanup(func() { SetContactAntispamConfig(previous) })
	if !contactMarkupDetected(map[string]string{"message": "<script>"}) {
		t.Fatal("markup rejection setting was ignored")
	}
	if !contactMarkupDetected(map[string]string{"message": "&#x3c;script&#x3e;"}) {
		t.Fatal("encoded markup was not rejected")
	}
	request := httptest.NewRequest("POST", "/server/contact", nil)
	request.RemoteAddr, request.Host = "192.0.2.51:1234", "jokes.example.test"
	context := &RequestContext{Writer: httptest.NewRecorder()}
	context.Request = request
	recordContactSpamBlocked("content", context, true)
	if retry, banned := contactBan(context, time.Now()); !banned || retry <= 0 {
		t.Fatalf("strike ban = %v, %v", retry, banned)
	}
}

func TestContactContentLinkRulesAndRegisteredReportedRoute(t *testing.T) {
	configureTestPublicDomain(t, "jokes.example.test")
	previousSettings := currentContactAntispamConfig()
	SetContactAntispamConfig(config.ContactAntispamConfig{MaxLinks: 1})
	t.Cleanup(func() { SetContactAntispamConfig(previousSettings) })
	request := httptest.NewRequest("POST", "/server/contact", nil)
	request.Host = "jokes.example.test"
	context := &RequestContext{Writer: httptest.NewRecorder()}
	context.Request = request
	if !validateContactContent(context, "privacy", map[string]string{"name": "A Person", "email": "a@example.test", "subject": "Request", "message": "https://jokes.example.test/privacy"}) {
		t.Fatal("a link to the request host was rejected")
	}
	if validateContactContent(context, "privacy", map[string]string{"name": "A Person", "email": "a@example.test", "subject": "Request", "message": "https://jokes.example.test/a https://jokes.example.test/b"}) {
		t.Fatal("links across fields exceeded the configured maximum without rejection")
	}
	previousRoutes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	SetDiscoveryRoutes([]DiscoveryRoute{{Method: "GET", Path: "/server/privacy"}, {Method: "GET", Path: "/jokes/:id"}})
	t.Cleanup(func() { SetDiscoveryRoutes(previousRoutes) })
	if !registeredContactGETPath("/server/privacy") || !registeredContactGETPath("/jokes/a-valid-id") || registeredContactGETPath("/server/contact") || registeredContactGETPath("/missing") {
		t.Fatal("registered GET route matching did not follow the route table")
	}
}

func TestContactFormTokenAgeReplayAndOrigin(t *testing.T) {
	configureTestPublicDomain(t, "jokes.example.test")
	previous := currentContactAntispamConfig()
	SetContactAntispamConfig(config.ContactAntispamConfig{MinFillSeconds: 3, MaxAgeSeconds: 60, ReviewMinSeconds: 2, ReviewMaxSeconds: 30})
	t.Cleanup(func() { SetContactAntispamConfig(previous) })
	issued := time.Now().Add(-10 * time.Second)
	token := newContactFormToken(issued)
	if valid, reason := verifyContactFormTokenDetailed(token, issued.Add(5*time.Second)); !valid || reason != "" {
		t.Fatalf("valid aged form token = %v, %q", valid, reason)
	}
	if valid, reason := verifyContactFormTokenDetailed(token, issued.Add(6*time.Second)); valid || reason != "replay" {
		t.Fatalf("replayed form token = %v, %q", valid, reason)
	}
	if valid, reason := verifyContactFormTokenDetailed(strings.Replace(token, ".", ".forged.", 1), issued.Add(5*time.Second)); valid || reason != "fill_time" {
		t.Fatalf("malformed form token = %v, %q", valid, reason)
	}
	expired := newContactFormToken(issued)
	SetContactAntispamConfig(config.ContactAntispamConfig{MinFillSeconds: 3, MaxAgeSeconds: 5})
	if valid, reason := verifyContactFormTokenDetailed(expired, issued.Add(10*time.Second)); valid || reason != "fill_time" {
		t.Fatalf("expired form token = %v, %q", valid, reason)
	}

	request := httptest.NewRequest("POST", "/server/contact", nil)
	request.Host = "jokes.example.test"
	context := &RequestContext{Writer: httptest.NewRecorder()}
	context.Request = request
	if validContactOrigin(context) {
		t.Fatal("origin-less browser form submission was accepted")
	}
	request.Header.Set("Origin", "http://jokes.example.test")
	if !validContactOrigin(context) {
		t.Fatal("matching request origin was rejected")
	}
	request.Header.Set("Origin", "http://attacker.example")
	if validContactOrigin(context) {
		t.Fatal("mismatched request origin was accepted")
	}
}
