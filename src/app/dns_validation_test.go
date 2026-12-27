package app

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	database "github.com/apimgr/jokes/src/server/store"
)

func TestDNSValidationTimestampTracksCredentialChanges(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	validatedAt := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if err := saveDNSValidationTime(store, validatedAt); err != nil {
		t.Fatal(err)
	}
	got, err := store.Secret(context.Background(), dnsValidationSecretName)
	if err != nil || got != validatedAt.Format(time.RFC3339Nano) {
		t.Fatalf("dns_validated_at = %q, %v", got, err)
	}
	previous := &config.ServerConfig{Server: config.ServerSettings{SSL: config.SSLConfig{LetsEncrypt: config.LetsEncryptConfig{DNSProvider: "cloudflare", DNSCredentials: map[string]string{"CF_DNS_API_TOKEN": "old"}}}}}
	unchanged := &config.ServerConfig{Server: config.ServerSettings{SSL: config.SSLConfig{LetsEncrypt: config.LetsEncryptConfig{DNSProvider: "cloudflare", DNSCredentials: map[string]string{"CF_DNS_API_TOKEN": "old"}}}}}
	if err := clearDNSValidationOnConfigChange(store, previous, unchanged); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Secret(context.Background(), dnsValidationSecretName); err != nil || got == "" {
		t.Fatalf("unchanged configuration cleared validation time: %q, %v", got, err)
	}
	changed := &config.ServerConfig{Server: config.ServerSettings{SSL: config.SSLConfig{LetsEncrypt: config.LetsEncryptConfig{DNSProvider: "route53", DNSCredentials: map[string]string{"AWS_ACCESS_KEY_ID": "new"}}}}}
	if err := clearDNSValidationOnConfigChange(store, previous, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Secret(context.Background(), dnsValidationSecretName); err == nil {
		t.Fatal("credential changes did not clear dns_validated_at")
	}
}

func TestEqualStringValues(t *testing.T) {
	if !equalStringValues(nil, map[string]string{}) {
		t.Fatal("nil and empty maps should be equal")
	}
	left := map[string]string{"one": "first", "two": "second"}
	if !equalStringValues(left, map[string]string{"two": "second", "one": "first"}) {
		t.Fatal("maps with the same key-value pairs should be equal")
	}
	for _, right := range []map[string]string{
		{"one": "first"},
		{"one": "changed", "two": "second"},
	} {
		if equalStringValues(left, right) {
			t.Errorf("maps unexpectedly equal: %#v and %#v", left, right)
		}
	}
}
