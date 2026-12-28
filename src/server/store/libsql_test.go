package store

import (
	"net/url"
	"strings"
	"testing"
)

func TestLibSQLDSNReturnsSeparateTokenWithoutURLQuery(t *testing.T) {
	dsn, token, err := libSQLDSN("https://db.example.test", "token with spaces")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse resulting URL: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "db.example.test" || parsed.RawQuery != "" || token != "token with spaces" {
		t.Fatalf("unexpected libSQL connection info: URL=%q token-present=%t", dsn, token != "")
	}
}

func TestLibSQLDSNExtractsEmbeddedTokenAndDropsQuery(t *testing.T) {
	dsn, token, err := libSQLDSN("libsql://db.example.test?authToken=embedded&region=iad", "")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse resulting URL: %v", err)
	}
	if parsed.Scheme != "libsql" || parsed.RawQuery != "" || token != "embedded" {
		t.Fatalf("unexpected libSQL connection info: URL=%q token-present=%t", dsn, token != "")
	}
}

func TestLibSQLDSNSeparateTokenOverridesEmbeddedToken(t *testing.T) {
	dsn, token, err := libSQLDSN("libsql://db.example.test?authToken=embedded&region=iad", "separate")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	if strings.Contains(dsn, "?") || token != "separate" {
		t.Fatalf("unexpected libSQL connection info: URL=%q token-present=%t", dsn, token != "")
	}
}

func TestLibSQLDSNRequiresRemoteSecureURLAndToken(t *testing.T) {
	for _, input := range []struct {
		name string
		url  string
		tok  string
	}{
		{name: "empty", url: ""},
		{name: "local file", url: "file:///tmp/db.sqlite", tok: "token"},
		{name: "public HTTP", url: "http://203.0.113.10", tok: "token"},
		{name: "missing token", url: "https://db.example.test"},
		{name: "user information", url: "https://user:pass@db.example.test", tok: "token"},
	} {
		t.Run(input.name, func(t *testing.T) {
			if _, _, err := libSQLDSN(input.url, input.tok); err == nil {
				t.Fatal("libSQLDSN() unexpectedly accepted invalid configuration")
			}
		})
	}
}

func TestLibSQLAllowsPrivateHTTP(t *testing.T) {
	dsn, _, err := libSQLDSN("http://127.0.0.1:8080", "token")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "http" || parsed.Host != "127.0.0.1:8080" {
		t.Fatalf("private HTTP URL = %q, %v", dsn, err)
	}
}
