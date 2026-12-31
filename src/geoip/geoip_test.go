package geoip

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/server"
	"github.com/oschwald/maxminddb-golang"
)

type lookupFixture struct {
	record           Record
	err              error
	calls            int
	stale            bool
	countryAvailable bool
}

func (fixture *lookupFixture) Lookup(net.IP) (Record, error) {
	fixture.calls++
	return fixture.record, fixture.err
}

func (fixture *lookupFixture) Stale(string, time.Time) bool { return fixture.stale }

func (fixture *lookupFixture) HasDatabase(string) bool { return fixture.countryAvailable }

func TestDatabaseSourcesMatchAISpec(t *testing.T) {
	want := map[string]string{
		"origin-asn.mmdb":     "ASN (compat=GeoLite2-ASN)",
		"user-country.mmdb":   "Country (compat=GeoLite2-Country)",
		"dbip-city-ipv4.mmdb": "city ipv4",
		"dbip-city-ipv6.mmdb": "city ipv6",
	}
	wantIDs := map[string]string{
		"origin-asn.mmdb":     "asn",
		"user-country.mmdb":   "country",
		"dbip-city-ipv4.mmdb": "city_ipv4",
		"dbip-city-ipv6.mmdb": "city_ipv6",
	}
	if len(databaseFiles) != len(want) {
		t.Fatalf("database file count = %d, want %d", len(databaseFiles), len(want))
	}
	for _, name := range databaseFiles {
		if got := databaseTypes[name]; got != want[name] {
			t.Errorf("database type for %s = %q, want %q", name, got, want[name])
		}
		if got := databaseIDs[name]; got != wantIDs[name] {
			t.Errorf("database freshness ID for %s = %q, want %q", name, got, wantIDs[name])
		}
		delete(want, name)
		delete(wantIDs, name)
	}
	for name := range want {
		t.Errorf("required database %s is not configured", name)
	}
	for name := range wantIDs {
		t.Errorf("required database freshness ID %s is not configured", name)
	}
}

func TestValidateMetadata(t *testing.T) {
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for name, databaseType := range databaseTypes {
		ipVersion := uint(4)
		if strings.HasSuffix(name, "ipv6.mmdb") || name == "user-country.mmdb" {
			ipVersion = 6
		}
		metadata := maxminddb.Metadata{DatabaseType: databaseType, BuildEpoch: uint(now.Unix()), NodeCount: 1, RecordSize: 24, IPVersion: ipVersion}
		if err := validateMetadata(metadata, name, now); err != nil {
			t.Errorf("valid %s metadata rejected: %v", name, err)
		}
		for label, mutate := range map[string]func(*maxminddb.Metadata){
			"type":        func(value *maxminddb.Metadata) { value.DatabaseType = "unexpected" },
			"epoch":       func(value *maxminddb.Metadata) { value.BuildEpoch = 0 },
			"future":      func(value *maxminddb.Metadata) { value.BuildEpoch = uint(now.Add(48 * time.Hour).Unix()) },
			"node count":  func(value *maxminddb.Metadata) { value.NodeCount = 0 },
			"record size": func(value *maxminddb.Metadata) { value.RecordSize = 16 },
			"IP version":  func(value *maxminddb.Metadata) { value.IPVersion = 99 },
		} {
			invalid := metadata
			mutate(&invalid)
			if err := validateMetadata(invalid, name, now); err == nil {
				t.Errorf("invalid %s metadata for %s was accepted", label, name)
			}
		}
	}
}

func TestDownloadUsesOnlyTheMMDBReleaseAsset(t *testing.T) {
	manager := New(t.TempDir())
	var requested string
	manager.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requested = request.URL.Path
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("database bytes")), Header: make(http.Header), Request: request}, nil
	})}
	path, err := manager.download(context.Background(), "user-country.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(path) })
	if requested != "/sapics/ip-location-db/releases/download/latest/user-country.mmdb" {
		t.Fatalf("download requested %q", requested)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "database bytes" {
		t.Fatalf("staged database = %q, %v", data, err)
	}
}

func TestDownloadRejectsOversizedContentLength(t *testing.T) {
	manager := New(t.TempDir())
	manager.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, ContentLength: maxGeoIPDatabaseSize + 1, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: request}, nil
	})}
	if _, err := manager.download(context.Background(), "user-country.mmdb"); err == nil {
		t.Fatal("download accepted a database larger than its size limit")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestUpdateContinuesAcrossIndependentDatabaseFailures(t *testing.T) {
	manager := New(t.TempDir())
	manager.readers["user-country.mmdb"] = fakeDatabaseReader{lookup: func(net.IP, any) error { return nil }}
	requested := make(map[string]bool)
	manager.client = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		name := filepath.Base(request.URL.Path)
		requested[name] = true
		status, body := http.StatusOK, "invalid database"
		if name == "origin-asn.mmdb" {
			status, body = http.StatusNotFound, "missing"
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: request}, nil
	})}
	if err := manager.Update(context.Background()); err == nil {
		t.Fatal("Update() succeeded with invalid and missing sources")
	}
	for _, name := range databaseFiles {
		if !requested[name] {
			t.Errorf("Update() did not attempt independent database %q", name)
		}
	}
	if _, ok := manager.readers["user-country.mmdb"]; !ok {
		t.Fatal("failed country update discarded the previously available database")
	}
}

func TestReplaceGeoIPDatabaseReplacesExistingFile(t *testing.T) {
	directory := t.TempDir()
	staged := filepath.Join(directory, "database.staged")
	target := filepath.Join(directory, "database.mmdb")
	if err := os.WriteFile(staged, []byte("new database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("old database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := replaceGeoIPDatabase(staged, target); err != nil {
		t.Fatalf("replaceGeoIPDatabase() error = %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new database" {
		t.Fatalf("replacement contents = %q, want new database", got)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("staged file remains after replacement: %v", err)
	}
}

type fakeDatabaseReader struct {
	lookup func(net.IP, any) error
}

func (reader fakeDatabaseReader) Lookup(ip net.IP, destination any) error {
	return reader.lookup(ip, destination)
}

func (fakeDatabaseReader) Close() error { return nil }

func TestLookupUsesCountryDatabaseWithoutOptionalEnrichment(t *testing.T) {
	manager := New(t.TempDir())
	manager.readers["user-country.mmdb"] = fakeDatabaseReader{lookup: func(_ net.IP, destination any) error {
		country := reflect.ValueOf(destination).Elem().FieldByName("Country")
		country.FieldByName("ISOCode").SetString("us")
		return nil
	}}
	got, err := manager.Lookup(net.ParseIP("8.8.8.8"))
	if err != nil {
		t.Fatalf("Lookup without optional ASN/city databases: %v", err)
	}
	if got.CountryCode != "US" || got.ASN != 0 || got.City != "" {
		t.Fatalf("Lookup record = %#v", got)
	}
}

func TestIsPrivateIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"10.0.0.1", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"127.0.0.1", true},
		{"169.254.0.1", true},
		{"::1", true},
		{"fc00::1", true},
		{"fe80::1", true},
		{"8.8.8.8", false},
		{"2001:4860:4860::8888", false},
	}
	for _, test := range tests {
		if got := IsPrivateIP(net.ParseIP(test.ip)); got != test.want {
			t.Errorf("IsPrivateIP(%s) = %v, want %v", test.ip, got, test.want)
		}
	}
	if !IsPrivateIP(nil) {
		t.Error("IsPrivateIP(nil) = false, want true")
	}
}

func TestShouldBlock(t *testing.T) {
	tests := []struct {
		country string
		deny    []string
		allow   []string
		want    bool
	}{
		{"CN", nil, nil, false},
		{"cn", []string{"CN"}, nil, true},
		{"US", []string{"CN"}, nil, false},
		{"US", []string{"CN"}, []string{"US", "CA"}, false},
		{"CN", []string{"CN"}, []string{"US", "CA"}, true},
		{"", nil, []string{"US"}, false},
	}
	for _, test := range tests {
		if got := ShouldBlock(test.country, test.deny, test.allow); got != test.want {
			t.Errorf("ShouldBlock(%q, %v, %v) = %v, want %v", test.country, test.deny, test.allow, got, test.want)
		}
	}
}

func TestIsIPInRanges(t *testing.T) {
	for _, test := range []struct {
		ip     string
		ranges []string
		want   bool
	}{
		{"192.0.2.10", []string{"192.0.2.0/24"}, true},
		{"2001:db8::1", []string{"2001:db8::1"}, true},
		{"198.51.100.5", []string{"192.0.2.0/24"}, false},
	} {
		if got := IsIPInRanges(net.ParseIP(test.ip), test.ranges); got != test.want {
			t.Errorf("IsIPInRanges(%q, %v) = %v, want %v", test.ip, test.ranges, got, test.want)
		}
	}
}

func TestStaleUsesIndependentDatabaseMarkers(t *testing.T) {
	dir := t.TempDir()
	manager := New(dir)
	if !manager.Stale("origin-asn.mmdb", time.Now()) {
		t.Fatal("missing update marker should be stale")
	}
	marker := time.Now().Add(-22 * 24 * time.Hour)
	if err := os.WriteFile(filepath.Join(dir, "asn.last_updated"), []byte(marker.Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	if !manager.Stale("origin-asn.mmdb", time.Now()) {
		t.Fatal("update marker older than 21 days should be stale")
	}
	if !manager.Stale("user-country.mmdb", time.Now()) {
		t.Fatal("a different database's update marker must not make this database fresh")
	}
}

func TestHealthChecksReportAvailabilityAndStaleness(t *testing.T) {
	manager := New(t.TempDir())
	if checks := manager.HealthChecks(false, time.Now()); checks != nil {
		t.Fatalf("disabled GeoIP health checks = %v, want nil", checks)
	}
	checks := manager.HealthChecks(true, time.Now())
	for _, key := range []string{"geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6"} {
		if checks[key] != "degraded" {
			t.Errorf("unavailable %s check = %q, want degraded", key, checks[key])
		}
	}

	manager.mu.Lock()
	manager.readers["user-country.mmdb"] = &maxminddb.Reader{}
	manager.readers["origin-asn.mmdb"] = &maxminddb.Reader{}
	manager.readers["dbip-city-ipv4.mmdb"] = &maxminddb.Reader{}
	manager.readers["dbip-city-ipv6.mmdb"] = &maxminddb.Reader{}
	manager.mu.Unlock()
	checks = manager.HealthChecks(true, time.Now())
	for _, key := range []string{"geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6"} {
		if checks[key] != "degraded" {
			t.Errorf("stale %s check = %q, want degraded", key, checks[key])
		}
	}
	if err := os.WriteFile(filepath.Join(manager.dir, "asn.last_updated"), []byte(time.Now().UTC().Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	checks = manager.HealthChecks(true, time.Now())
	if checks["geoip_asn"] != "ok" || checks["geoip_country"] != "degraded" {
		t.Fatalf("independent freshness checks = %v", checks)
	}
	for _, database := range databaseFiles {
		if err := os.WriteFile(filepath.Join(manager.dir, databaseIDs[database]+".last_updated"), []byte(time.Now().UTC().Format(time.RFC3339)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	checks = manager.HealthChecks(true, time.Now())
	for _, key := range []string{"geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6"} {
		if checks[key] != "ok" {
			t.Errorf("current %s check = %q, want ok", key, checks[key])
		}
	}
}

func TestOpenExistingRejectsMissingDatabaseFiles(t *testing.T) {
	manager := New(t.TempDir())
	if err := manager.OpenExisting(); err == nil {
		t.Fatal("OpenExisting() with no database files succeeded")
	}
	if manager.Available() {
		t.Fatal("manager reports available without required database files")
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("Close() = %v", err)
	}
}

func TestMiddlewareCountryPolicyAndFailOpen(t *testing.T) {
	tests := []struct {
		name         string
		fixture      *lookupFixture
		allowlisted  bool
		ip           string
		wantStatus   int
		wantCalls    int
		unknown      string
		tor          string
		host         string
		restrictions map[string][]string
		wantDeniedID string
	}{
		{name: "blocked country", fixture: &lookupFixture{record: Record{CountryCode: "CN"}}, ip: "8.8.8.8", wantStatus: http.StatusForbidden, wantCalls: 1},
		{name: "unknown country allowed by default", fixture: &lookupFixture{}, ip: "8.8.8.8", wantStatus: http.StatusNoContent, wantCalls: 1},
		{name: "unknown country blocked when configured", fixture: &lookupFixture{}, ip: "8.8.8.8", unknown: "block", wantStatus: http.StatusForbidden, wantCalls: 1},
		{name: "tor allowed by default despite country allowlist", fixture: &lookupFixture{record: Record{CountryCode: "CN"}, countryAvailable: true}, ip: "127.0.0.1", host: "active.onion", wantStatus: http.StatusNoContent, wantCalls: 0},
		{name: "country restriction context is attached", fixture: &lookupFixture{record: Record{CountryCode: "US"}, countryAvailable: true}, ip: "8.8.8.8", restrictions: map[string][]string{"US": {"joke:00000000-0000-4000-8000-000000000001"}}, wantDeniedID: "joke:00000000-0000-4000-8000-000000000001", wantStatus: http.StatusNoContent, wantCalls: 1},
		{name: "unknown restriction context is attached", fixture: &lookupFixture{countryAvailable: true}, ip: "8.8.8.8", restrictions: map[string][]string{"UNKNOWN": {"joke:00000000-0000-4000-8000-000000000002"}}, wantDeniedID: "joke:00000000-0000-4000-8000-000000000002", wantStatus: http.StatusNoContent, wantCalls: 1},
		{name: "tor restriction context uses active onion host", fixture: &lookupFixture{countryAvailable: true}, ip: "127.0.0.1", host: "active.onion", restrictions: map[string][]string{"TOR": {"joke:00000000-0000-4000-8000-000000000003"}}, wantDeniedID: "joke:00000000-0000-4000-8000-000000000003", wantStatus: http.StatusNoContent, wantCalls: 0},
		{name: "missing country database skips tor content restrictions", fixture: &lookupFixture{}, ip: "127.0.0.1", host: "active.onion", restrictions: map[string][]string{"TOR": {"joke:00000000-0000-4000-8000-000000000004"}}, wantStatus: http.StatusNoContent, wantCalls: 0},
		{name: "tor blocked by host policy without GeoIP lookup", fixture: &lookupFixture{record: Record{CountryCode: "US"}}, ip: "127.0.0.1", host: "active.onion", tor: "block", wantStatus: http.StatusForbidden, wantCalls: 0},
		{name: "tor policy works without a country database", ip: "127.0.0.1", host: "active.onion", tor: "block", wantStatus: http.StatusForbidden},
		{name: "spoofed onion host is clearnet", fixture: &lookupFixture{record: Record{CountryCode: "CN"}}, ip: "8.8.8.8", host: "spoof.onion", wantStatus: http.StatusForbidden, wantCalls: 1},
		{name: "stale database remains in use for country policy", fixture: &lookupFixture{record: Record{CountryCode: "CN"}, stale: true}, ip: "8.8.8.8", wantStatus: http.StatusForbidden, wantCalls: 1},
		{name: "lookup error fails open", fixture: &lookupFixture{err: errors.New("missing database")}, ip: "8.8.8.8", wantStatus: http.StatusNoContent, wantCalls: 1},
		{name: "allowlisted IP bypasses lookup", fixture: &lookupFixture{record: Record{CountryCode: "CN"}}, allowlisted: true, ip: "8.8.8.8", wantStatus: http.StatusNoContent, wantCalls: 0},
		{name: "private IP bypasses lookup", fixture: &lookupFixture{record: Record{CountryCode: "CN"}}, ip: "192.168.1.2", wantStatus: http.StatusNoContent, wantCalls: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			auditEvents := 0
			server.SetRequestAuditRecorder(func(request *http.Request, event string, details map[string]any) error {
				auditEvents++
				if event != "security.country_blocked" || request.RemoteAddr == "" {
					t.Errorf("country-block audit = event %q details=%v remote=%q", event, details, request.RemoteAddr)
				}
				return nil
			})
			t.Cleanup(func() { server.SetRequestAuditRecorder(nil) })
			server.SetOverlayHosts("active.onion", "")
			t.Cleanup(func() { server.SetOverlayHosts("", "") })
			handler := Middleware(test.fixture, func() (bool, []string, []string, string, string, map[string][]string) {
				return true, []string{"CN"}, []string{"US"}, test.unknown, test.tor, test.restrictions
			}, func(net.IP) bool { return test.allowlisted })(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				denied := server.GeoIPDeniedContentIDs(request)
				if test.wantDeniedID != "" {
					if _, exists := denied[test.wantDeniedID]; !exists {
						t.Errorf("request denied IDs = %v, missing %q", denied, test.wantDeniedID)
					}
					if responseCache := w.Header().Get("Cache-Control"); responseCache != "private, no-store" {
						t.Errorf("restricted response cache policy = %q, want private, no-store", responseCache)
					}
				} else if len(denied) != 0 {
					t.Errorf("unexpected request denied IDs = %v", denied)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.RemoteAddr = net.JoinHostPort(test.ip, "1234")
			request.Host = test.host
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("response status = %d, want %d", response.Code, test.wantStatus)
			}
			if test.fixture != nil && test.fixture.calls != test.wantCalls {
				t.Fatalf("lookup calls = %d, want %d", test.fixture.calls, test.wantCalls)
			}
			wantAuditEvents := 0
			if test.wantStatus == http.StatusForbidden {
				wantAuditEvents = 1
			}
			if auditEvents != wantAuditEvents {
				t.Fatalf("country-block audit count = %d, want %d", auditEvents, wantAuditEvents)
			}
		})
	}
}
