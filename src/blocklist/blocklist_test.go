package blocklist

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReadBlocklistResponseEnforcesTransferAndExpandedLimits(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write(bytes.Repeat([]byte("a"), 100)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if int64(compressed.Len()) >= 64 {
		t.Fatalf("fixture compressed size = %d, want less than transfer limit", compressed.Len())
	}
	response := &http.Response{Body: io.NopCloser(bytes.NewReader(compressed.Bytes())), Header: http.Header{"Content-Encoding": []string{"gzip"}}}
	if _, err := readBlocklistResponseWithLimits(response, 64, 128); err != nil {
		t.Fatalf("readBlocklistResponseWithLimits() rejected valid expanded body: %v", err)
	}

	response = &http.Response{Body: io.NopCloser(bytes.NewReader(compressed.Bytes())), Header: http.Header{"Content-Encoding": []string{"gzip"}}}
	if _, err := readBlocklistResponseWithLimits(response, 64, 32); err == nil {
		t.Fatal("expanded body above limit was accepted")
	} else {
		var updateError *UpdateError
		if !errors.As(err, &updateError) || updateError.Code != ErrorTooLarge {
			t.Fatalf("expanded-size error = %v, want %q classification", err, ErrorTooLarge)
		}
	}

	largeTransfer := bytes.Repeat([]byte("z"), 128)
	response = &http.Response{Body: io.NopCloser(bytes.NewReader(largeTransfer)), Header: make(http.Header)}
	if _, err := readBlocklistResponseWithLimits(response, 64, 256); err == nil {
		t.Fatal("transferred body above limit was accepted")
	} else {
		var updateError *UpdateError
		if !errors.As(err, &updateError) || updateError.Code != ErrorTooLarge {
			t.Fatalf("transfer-size error = %v, want %q classification", err, ErrorTooLarge)
		}
	}
}

func TestParseIPFiltersUnsafeAndTrustedOverlap(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24")}
	entries, err := Parse(TypeIP, strings.NewReader("# comment\n8.8.8.8 note\n10.0.0.0/8\n198.51.100.0/25\n2001:db8::1; note\nbad"), trusted)
	if err != nil {
		t.Fatal(err)
	}
	if entries.ValidCount != 2 || entries.SkippedCount != 3 {
		t.Fatalf("counts = valid %d, skipped %d; want 2 and 3", entries.ValidCount, entries.SkippedCount)
	}
	if !entries.MatchesIP(netip.MustParseAddr("8.8.8.8")) || !entries.MatchesIP(netip.MustParseAddr("2001:db8::1")) {
		t.Fatal("valid IPv4 and IPv6 entries should match")
	}
}

func TestDomainNormalizationAndWildcardBoundary(t *testing.T) {
	entries, err := Parse(TypeDomain, strings.NewReader("example.com\n*.service.example\n*.co.uk\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]bool{
		"https://User:pass@EXAMPLE.com:443/path": true,
		"https://api.service.example/":           true,
		"service.example":                        false,
		"notexample.com":                         false,
		"127.0.0.1":                              false,
		"bücher.example":                         false,
	}
	for target, want := range checks {
		if got := entries.MatchesDomain(target); got != want {
			t.Errorf("MatchesDomain(%q) = %v, want %v", target, got, want)
		}
	}
	if entries.SkippedCount != 1 {
		t.Fatalf("public suffix wildcard skipped count = %d, want 1", entries.SkippedCount)
	}
}

func TestUpdateContentRetainsPreviousDataWhenValidationFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lists", "feed.txt")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := UpdateContent("feed", TypeIP, path, []byte("8.8.8.8\n"), nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateContent("feed", TypeIP, path, []byte("10.0.0.1\ninvalid\n"), nil, now.Add(time.Hour)); err == nil {
		t.Fatal("expected empty validated source to fail")
	} else {
		var updateError *UpdateError
		if errors.As(err, &updateError) && updateError.Code == ErrorTooLarge {
			t.Fatalf("invalid content was misclassified as %q", ErrorTooLarge)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "8.8.8.8\n" {
		t.Fatalf("old source replaced after failed validation: %q", data)
	}
	health := CheckFreshness(filepath.Join(dir, "lists", "feed.last_updated"), now.Add(1))
	if health.Status != "healthy" || !health.LastUpdated.Equal(now) {
		t.Fatalf("health = %#v, want healthy at original timestamp", health)
	}
}

func TestCheckFreshnessStates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "updated")
	now := time.Now().UTC()
	if got := CheckFreshness(path, now); got.Status != "error" {
		t.Fatalf("missing timestamp status = %q", got.Status)
	}
	if err := os.WriteFile(path, []byte(now.Add(-MaxAge-time.Second).Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := CheckFreshness(path, now); got.Status != "degraded" {
		t.Fatalf("stale timestamp status = %q", got.Status)
	}
}
