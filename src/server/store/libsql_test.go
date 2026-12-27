package store

import (
	"net/url"
	"testing"
)

func TestLibSQLDSNAppendsSeparateToken(t *testing.T) {
	dsn, err := libSQLDSN("https://db.example.test", "token with spaces")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse resulting URL: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "db.example.test" || parsed.Query().Get("authToken") != "token with spaces" {
		t.Fatalf("unexpected libSQL URL: scheme=%q host=%q authToken=%q", parsed.Scheme, parsed.Host, parsed.Query().Get("authToken"))
	}
}

func TestLibSQLDSNPreservesEmbeddedToken(t *testing.T) {
	dsn, err := libSQLDSN("libsql://db.example.test?authToken=embedded&region=iad", "separate")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse resulting URL: %v", err)
	}
	if parsed.Scheme != "libsql" || parsed.Query().Get("authToken") != "embedded" || parsed.Query().Get("region") != "iad" {
		t.Fatalf("unexpected libSQL URL: %q", dsn)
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
			if _, err := libSQLDSN(input.url, input.tok); err == nil {
				t.Fatal("libSQLDSN() unexpectedly accepted invalid configuration")
			}
		})
	}
}

func TestLibSQLAllowsPrivateHTTP(t *testing.T) {
	dsn, err := libSQLDSN("http://127.0.0.1:8080", "token")
	if err != nil {
		t.Fatalf("libSQLDSN() error = %v", err)
	}
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "http" || parsed.Host != "127.0.0.1:8080" {
		t.Fatalf("private HTTP URL = %q, %v", dsn, err)
	}
}
