package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func withCustomDomainTestResolvers(t *testing.T, lookup func(context.Context, string) ([]net.IP, error), public func() []net.IP) {
	t.Helper()
	customDomainState.Lock()
	previousEnabled, previousMax := customDomainState.enabled, customDomainState.max
	previousCache := customDomainState.cache
	previousLookup, previousPublic := customDomainState.lookup, customDomainState.public
	customDomainState.lookup = lookup
	customDomainState.public = public
	customDomainState.cache = make(map[string]customDomainCacheEntry)
	customDomainState.Unlock()
	ConfigureCustomDomains(true, 50)
	t.Cleanup(func() {
		customDomainState.Lock()
		customDomainState.enabled = previousEnabled
		customDomainState.max = previousMax
		customDomainState.cache = previousCache
		customDomainState.lookup = previousLookup
		customDomainState.public = previousPublic
		customDomainState.Unlock()
	})
}

func TestCustomDomainDNSAcceptanceAndCache(t *testing.T) {
	lookups := 0
	withCustomDomainTestResolvers(t, func(context.Context, string) ([]net.IP, error) {
		lookups++
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}, func() []net.IP { return []net.IP{net.ParseIP("8.8.8.8")} })

	if !IsCustomDomainAccepted("Jokes.Example.com.") || !IsCustomDomainAccepted("jokes.example.com") {
		t.Fatal("DNS-verified public custom domain was not accepted")
	}
	checkedAt := time.Now()
	if lookups != 1 {
		t.Fatalf("DNS lookup count = %d, want successful answer cached", lookups)
	}
	if entry := customDomainCacheEntryForTest("jokes.example.com"); entry.expires.Sub(checkedAt) > customDomainSuccessTTL || entry.expires.Sub(checkedAt) < customDomainSuccessTTL-time.Second {
		t.Fatalf("successful DNS cache expiry = %s after check, want one hour", entry.expires.Sub(checkedAt))
	}
	for _, host := range []string{"127.0.0.1", "localhost", "name.test", "name.onion", "bad..example.com"} {
		if IsCustomDomainAccepted(host) {
			t.Errorf("invalid custom domain %q was accepted", host)
		}
	}
}

func TestValidCustomDomainRequiresICANNSuffixAndRejectsReservedNames(t *testing.T) {
	for _, host := range []string{"example.com", "my.server.domain.co.uk", "api.example.com"} {
		if !validCustomDomain(host) {
			t.Errorf("valid ICANN hostname %q was rejected", host)
		}
	}
	for _, host := range []string{
		"localhost", "app.localhost", "app.test", "app.example", "app.invalid", "app.local", "app.lan",
		"app.internal", "app.home", "app.localdomain", "app.home.arpa", "app.intranet", "app.corp",
		"app.private", "app.jokes", "jokes", "app.onion", "app.i2p", "app.exit", "app.notarealtld",
		"127.0.0.1", "co.uk",
	} {
		if validCustomDomain(host) {
			t.Errorf("reserved or non-ICANN hostname %q was accepted", host)
		}
	}
}

func TestCustomDomainFailureUsesFiveMinuteCache(t *testing.T) {
	lookups := 0
	withCustomDomainTestResolvers(t, func(context.Context, string) ([]net.IP, error) {
		lookups++
		return nil, errors.New("DNS failure")
	}, func() []net.IP { return []net.IP{net.ParseIP("8.8.8.8")} })
	firstAccepted := IsCustomDomainAccepted("jokes.example.com")
	secondAccepted := IsCustomDomainAccepted("jokes.example.com")
	if firstAccepted || secondAccepted {
		t.Fatal("failed DNS lookup was accepted")
	}
	checkedAt := time.Now()
	if lookups != 1 {
		t.Fatalf("failed DNS lookup count = %d, want failure cached", lookups)
	}
	if entry := customDomainCacheEntryForTest("jokes.example.com"); entry.expires.Sub(checkedAt) > customDomainFailureTTL || entry.expires.Sub(checkedAt) < customDomainFailureTTL-time.Second {
		t.Fatalf("failed DNS cache expiry = %s after check, want five minutes", entry.expires.Sub(checkedAt))
	}
}

func TestCustomDomainRequiresMatchingPublicAddressAndHonorsLimit(t *testing.T) {
	withCustomDomainTestResolvers(t, func(_ context.Context, host string) ([]net.IP, error) {
		if host == "private.example.com" {
			return []net.IP{net.ParseIP("10.0.0.2")}, nil
		}
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}, func() []net.IP { return []net.IP{net.ParseIP("8.8.8.8")} })
	ConfigureCustomDomains(true, 1)

	if !IsCustomDomainAccepted("first.example.com") {
		t.Fatal("first matching public domain was not accepted")
	}
	if IsCustomDomainAccepted("second.example.com") {
		t.Fatal("domain beyond configured maximum was accepted")
	}
	if IsCustomDomainAccepted("private.example.com") {
		t.Fatal("private DNS address was accepted")
	}
	if IsCustomDomainAccepted("second.example.com") {
		t.Fatal("cached over-limit domain was accepted")
	}
}

func TestCustomDomainMayResolveToPrivateServerInterface(t *testing.T) {
	withCustomDomainTestResolvers(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("10.20.30.40")}, nil
	}, func() []net.IP { return []net.IP{net.ParseIP("10.20.30.40")} })
	if !IsCustomDomainAccepted("jokes.example.com") {
		t.Fatal("custom domain resolving to a server interface address was rejected")
	}
}

func TestCustomDomainURLAndOwnOriginRejectPrivateDirectConnection(t *testing.T) {
	withCustomDomainTestResolvers(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}, func() []net.IP { return []net.IP{net.ParseIP("8.8.8.8")} })
	ConfigureURLResolution("", nil, "0.0.0.0", "8080")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", "") })

	request := httptest.NewRequest(http.MethodGet, "http://jokes.example.com/about", nil)
	request = request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("8.8.8.8"), Port: 8080}))
	if got := BuildURL(request, "/about"); got != "http://jokes.example.com:8080/about" {
		t.Fatalf("BuildURL() = %q, want accepted custom host", got)
	}
	if !IsOwnOrigin(request, "http://jokes.example.com:8080") {
		t.Fatal("accepted public custom domain was not recognized as own origin")
	}

	privateRequest := request.WithContext(context.WithValue(request.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.168.1.8"), Port: 8080}))
	if IsCustomDomainAcceptedForRequest("jokes.example.com", privateRequest) {
		t.Fatal("custom domain was trusted on a private direct connection")
	}
	if IsOwnOrigin(privateRequest, "http://jokes.example.com:8080") {
		t.Fatal("private direct connection accepted a custom DNS-rebinding origin")
	}
}

func TestCustomDomainDisabledRejectsNewHosts(t *testing.T) {
	withCustomDomainTestResolvers(t, func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("8.8.8.8")}, nil
	}, func() []net.IP { return []net.IP{net.ParseIP("8.8.8.8")} })
	ConfigureCustomDomains(false, 50)
	if IsCustomDomainAccepted("jokes.example.com") {
		t.Fatal("custom domain accepted while disabled")
	}
	if entry := customDomainCacheEntryForTest("jokes.example.com"); entry.expires.After(time.Now()) {
		t.Fatal("disabled custom domain was cached")
	}
}

func customDomainCacheEntryForTest(host string) customDomainCacheEntry {
	customDomainState.Lock()
	defer customDomainState.Unlock()
	return customDomainState.cache[host]
}
