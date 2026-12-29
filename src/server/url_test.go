package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBuildURLRejectsUntrustedForwardedHeadersAndHostInjection(t *testing.T) {
	ConfigureURLResolution("public.example.test", nil, "0.0.0.0", "64580")
	SetBaseURLPrefix("/")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	request := httptest.NewRequest("GET", "http://attacker.example.test/path", nil)
	request.Header.Set("X-Forwarded-Host", "forged.example.test")
	request.Header.Set("X-Forwarded-Proto", "https")
	got := BuildURL(request, "/sitemap.xml")
	if got != "http://public.example.test:64580/sitemap.xml" {
		t.Fatalf("BuildURL() = %q, want safe primary DOMAIN origin", got)
	}
}

func TestResolveClientIPTrustedPeerAndPinnedHeader(t *testing.T) {
	ConfigureURLResolution("", []string{"10.0.0.0/8"}, "0.0.0.0", "")
	SetClientIPHeader("X-Real-IP")
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetClientIPHeader("auto")
	})

	request := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	request.RemoteAddr = "10.1.2.3:1234"
	request.Header.Set("X-Real-IP", "198.51.100.7")
	request.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := ResolveClientIP(request); got == nil || got.String() != "198.51.100.7" {
		t.Fatalf("trusted pinned header result = %v, want 198.51.100.7", got)
	}

	request.RemoteAddr = "192.0.2.20:1234"
	if got := ResolveClientIP(request); got == nil || got.String() != "192.0.2.20" {
		t.Fatalf("untrusted peer result = %v, want 192.0.2.20", got)
	}
}

func TestResolveClientIPWalksTrustedForwardedChainFromRight(t *testing.T) {
	ConfigureURLResolution("", []string{"10.0.0.0/8"}, "0.0.0.0", "")
	SetClientIPHeader("X-Forwarded-For")
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetClientIPHeader("auto")
	})

	request := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	request.RemoteAddr = "10.1.2.3:1234"
	request.Header.Add("X-Forwarded-For", "198.51.100.8, 10.2.3.4")
	request.Header.Add("X-Forwarded-For", "10.3.4.5")
	if got := ResolveClientIP(request); got == nil || got.String() != "198.51.100.8" {
		t.Fatalf("forwarded chain result = %v, want 198.51.100.8", got)
	}
}

func TestResolveClientIPFallsThroughInvalidAutoHeader(t *testing.T) {
	ConfigureURLResolution("", []string{"10.0.0.0/8"}, "0.0.0.0", "")
	SetClientIPHeader("auto")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetClientIPHeader("auto") })

	request := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
	request.RemoteAddr = "10.1.2.3:1234"
	request.Header.Set("X-Forwarded-For", "unknown")
	request.Header.Set("CF-Connecting-IP", "198.51.100.9")
	if got := ResolveClientIP(request); got == nil || got.String() != "198.51.100.9" {
		t.Fatalf("invalid first header fallback = %v, want 198.51.100.9", got)
	}
}

func TestIsTrustedProxyIncludesConfiguredListenSubnet(t *testing.T) {
	tests := []struct {
		name        string
		listen      string
		remote      string
		wantTrusted bool
	}{
		{name: "same IPv4 /24", listen: "192.0.2.1", remote: "192.0.2.240:9000", wantTrusted: true},
		{name: "different IPv4 /24", listen: "192.0.2.1", remote: "192.0.3.1:9000"},
		{name: "same IPv6 /64", listen: "2001:db8:1:2::1", remote: "[2001:db8:1:2::abcd]:9000", wantTrusted: true},
		{name: "different IPv6 /64", listen: "2001:db8:1:2::1", remote: "[2001:db8:1:3::1]:9000"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := isTrustedProxy(test.remote, urlResolutionConfig{listenAddress: test.listen})
			if got != test.wantTrusted {
				t.Fatalf("isTrustedProxy(%q, listen %q) = %t, want %t", test.remote, test.listen, got, test.wantTrusted)
			}
		})
	}
}

func TestBuildURLUsesTrustedForwardedOriginAndPrefix(t *testing.T) {
	ConfigureURLResolution("public.example.test", []string{"10.1.2.3"}, "0.0.0.0", "64580")
	SetBaseURLPrefix("/")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	request := httptest.NewRequest("GET", "http://internal/path", nil)
	request.RemoteAddr = "10.1.2.3:9000"
	request.Header.Set("X-Forwarded-Host", "api.example.test")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Port", "443")
	request.Header.Set("X-Forwarded-Prefix", "/jokes")
	got := BuildURL(request, "/api/v1/jokes/random?category=dad")
	want := "https://api.example.test/jokes/api/v1/jokes/random?category=dad"
	if got != want {
		t.Fatalf("BuildURL() = %q, want %q", got, want)
	}
}

func TestTrustedForwardedOriginRequiresTrustedPeerAndKeepsNonDefaultPort(t *testing.T) {
	ConfigureURLResolution("", []string{"10.1.2.3"}, "0.0.0.0", "64580")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", "") })
	request := httptest.NewRequest(http.MethodGet, "http://internal/", nil)
	request.RemoteAddr = "10.1.2.3:9000"
	request.Header.Set("X-Forwarded-Host", "api.example.test:8443")
	request.Header.Set("X-Forwarded-Proto", "https")
	if got, ok := TrustedForwardedOrigin(request); !ok || got != "https://api.example.test:8443" {
		t.Fatalf("TrustedForwardedOrigin() = %q, %t; want explicit proxy origin", got, ok)
	}
	request.RemoteAddr = "192.0.2.20:9000"
	if got, ok := TrustedForwardedOrigin(request); ok || got != "" {
		t.Fatalf("untrusted TrustedForwardedOrigin() = %q, %t; want empty, false", got, ok)
	}
}

func TestBuildURLStripsDefaultPortsAndRejectsMalformedHeaders(t *testing.T) {
	ConfigureURLResolution("example.test", nil, "127.0.0.1", "80")
	SetBaseURLPrefix("/")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	request := httptest.NewRequest("GET", "https://example.test:443/path", nil)
	request.Header.Set("X-Forwarded-Host", "bad.example.test\r\nInjected: yes")
	request.Header.Set("X-Forwarded-Proto", "javascript")
	got := BuildURL(request, "/healthz")
	if got != "https://example.test/healthz" {
		t.Fatalf("BuildURL() = %q, want normalized request origin", got)
	}
}

func TestBuildURLUsesSchemeSpecificListenerPort(t *testing.T) {
	ConfigureURLResolutionPorts("public.example.test", nil, "0.0.0.0", "8080", "8443")
	SetBaseURLPrefix("/")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	httpRequest := httptest.NewRequest("GET", "http://internal/path", nil)
	if got := BuildURL(httpRequest, "/server/about"); got != "http://public.example.test:8080/server/about" {
		t.Fatalf("HTTP BuildURL() = %q", got)
	}
	httpsRequest := httptest.NewRequest("GET", "https://internal/path", nil)
	if got := BuildURL(httpsRequest, "/server/about"); got != "https://public.example.test:8443/server/about" {
		t.Fatalf("HTTPS BuildURL() = %q", got)
	}
}

func TestResolveStaticURLHostUsesPublicIPAfterConfiguredNames(t *testing.T) {
	config := urlResolutionConfig{publicIPv4: "198.51.100.7", publicIPv6: "2001:db8::7"}
	if got := resolveStaticURLHost(config, "", ""); got != "2001:db8::7" {
		t.Fatalf("public IP fallback = %q, want IPv6 before IPv4", got)
	}
	config.publicIPv6 = ""
	if got := resolveStaticURLHost(config, "", ""); got != "198.51.100.7" {
		t.Fatalf("IPv4 fallback = %q, want 198.51.100.7", got)
	}
	config.publicIPv4 = ""
	if got := resolveStaticURLHost(config, "", ""); got != "" {
		t.Fatalf("unresolved static URL host = %q, want empty", got)
	}
	config.domain = "api.example.test"
	if got := resolveStaticURLHost(config, "server", ""); got != "api.example.test" {
		t.Fatalf("configured domain priority = %q, want api.example.test", got)
	}
}

func TestSetPublicIPAddressesRejectsNonGlobalAndWrongFamily(t *testing.T) {
	SetPublicIPAddresses("192.168.1.2", "2001:db8::8")
	defer SetPublicIPAddresses("", "")
	ipv4, ipv6 := PublicIPAddresses()
	if ipv4 != "" || ipv6 != "2001:db8::8" {
		t.Fatalf("stored public addresses = %q, %q; want empty IPv4 and public IPv6", ipv4, ipv6)
	}
	SetPublicIPAddresses("2001:db8::9", "198.51.100.8")
	ipv4, ipv6 = PublicIPAddresses()
	if ipv4 != "" || ipv6 != "" {
		t.Fatalf("wrong-family public addresses were accepted: %q, %q", ipv4, ipv6)
	}
}

func TestPathURLUsesConfiguredAndTrustedForwardedPrefix(t *testing.T) {
	ConfigureURLResolution("public.example.test", []string{"10.1.2.3"}, "0.0.0.0", "64580")
	SetBaseURLPrefix("/configured/")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	request := httptest.NewRequest("GET", "http://internal/path", nil)
	request.Header.Set("X-Forwarded-Prefix", "/untrusted")
	if got := PathURL(request, "/server/about"); got != "/configured/server/about" {
		t.Fatalf("PathURL() with untrusted header = %q, want configured prefix", got)
	}
	if got := BuildURL(request, "/server/about"); got != "http://public.example.test:64580/configured/server/about" {
		t.Fatalf("BuildURL() with configured prefix = %q", got)
	}

	request.RemoteAddr = "10.1.2.3:9000"
	request.Header.Set("X-Forwarded-Prefix", "/proxy/")
	if got := PathURL(request, "/server/about?q=one&x=two"); got != "/proxy/server/about?q=one&x=two" {
		t.Fatalf("PathURL() with trusted prefix = %q", got)
	}
	if got := BuildURL(request, "/server/about"); got != "http://public.example.test:64580/proxy/server/about" {
		t.Fatalf("BuildURL() with trusted prefix = %q", got)
	}
}

func TestSafePublicRequestURIRedactsSensitiveQueryParameters(t *testing.T) {
	got := safePublicRequestURI("/server/preferences?theme=dark&access_token=secret&Code=oauth-secret")
	for _, secret := range []string{"secret", "oauth-secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("safePublicRequestURI() exposed %q: %s", secret, got)
		}
	}
	for _, expected := range []string{"theme=dark", "access_token=%5Bredacted%5D", "Code=%5Bredacted%5D"} {
		if !strings.Contains(got, expected) {
			t.Errorf("safePublicRequestURI() = %q, missing %q", got, expected)
		}
	}
}

func TestBaseURLHandlerStripsConfiguredAndForwardedPrefix(t *testing.T) {
	ConfigureURLResolution("public.example.test", []string{"10.1.2.3"}, "0.0.0.0", "64580")
	SetBaseURLPrefix("/configured")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", ""); SetBaseURLPrefix("/") })

	wrapped := BaseURLHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(request.URL.Path))
	}))
	tests := []struct {
		name       string
		path       string
		remoteAddr string
		forwarded  string
		want       string
		status     int
	}{
		{name: "configured prefix", path: "/configured/server/about", want: "/server/about"},
		{name: "prefix root without slash", path: "/configured", want: "/"},
		{name: "prefix root with slash", path: "/configured/", want: "/"},
		{name: "unprefixed direct request rejected", path: "/server/about", status: http.StatusNotFound},
		{name: "trusted proxy already stripped", path: "/healthz", remoteAddr: "10.1.2.3:9000", forwarded: "/proxy", want: "/healthz"},
		{name: "trusted proxy path prefix", path: "/proxy/healthz", remoteAddr: "10.1.2.3:9000", forwarded: "/proxy", want: "/healthz"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "http://internal"+test.path, nil)
			if test.remoteAddr != "" {
				request.RemoteAddr = test.remoteAddr
			}
			if test.forwarded != "" {
				request.Header.Set("X-Forwarded-Prefix", test.forwarded)
			}
			response := httptest.NewRecorder()
			wrapped.ServeHTTP(response, request)
			if test.status != 0 && response.Code != test.status {
				t.Fatalf("status = %d, want %d", response.Code, test.status)
			}
			if test.status != 0 {
				return
			}
			if got := response.Body.String(); got != test.want {
				t.Fatalf("routed path = %q, want %q", got, test.want)
			}
		})
	}
}

func TestBaseURLHandlerUsesUpdatedConfiguredPrefixForNextRequest(t *testing.T) {
	ConfigureURLResolution("public.example.test", nil, "127.0.0.1", "64580")
	SetBaseURLPrefix("/before")
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetBaseURLPrefix("/")
	})

	handler := BaseURLHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(request.URL.Path + "|" + PathURL(request, request.URL.Path)))
	}))
	serve := func(path string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "http://internal"+path, nil)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	before := serve("/before/server/healthz")
	if before.Code != http.StatusOK || before.Body.String() != "/server/healthz|/before/server/healthz" {
		t.Fatalf("request before prefix reload = %d %q", before.Code, before.Body.String())
	}

	SetBaseURLPrefix("/after")
	after := serve("/after/server/healthz")
	if after.Code != http.StatusOK || after.Body.String() != "/server/healthz|/after/server/healthz" {
		t.Fatalf("request after prefix reload = %d %q", after.Code, after.Body.String())
	}

	stale := serve("/before/server/healthz")
	if stale.Code != http.StatusNotFound {
		t.Fatalf("stale prefix status = %d, want %d", stale.Code, http.StatusNotFound)
	}
}
