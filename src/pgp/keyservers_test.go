package pgp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestKeyserverStateValidationAndPermissions(t *testing.T) {
	unsafeDirectory := filepath.Join(t.TempDir(), "unsafe")
	if err := os.Mkdir(unsafeDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyserverState(filepath.Join(unsafeDirectory, "keyservers.state")); err == nil {
		t.Fatal("LoadKeyserverState accepted a public state directory")
	}

	directory := filepath.Join(t.TempDir(), "security")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "keyservers.state")
	state := KeyserverState{Version: 1, Entries: map[string]KeyserverAttempt{}}
	if err := SaveKeyserverState(path, state); err != nil {
		t.Fatalf("SaveKeyserverState(empty) error = %v", err)
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state file info = %v, %v; want mode 0600", info, err)
	}
	loaded, err := LoadKeyserverState(path)
	if err != nil || loaded.Version != 1 || loaded.Entries == nil {
		t.Fatalf("LoadKeyserverState() = %#v, %v", loaded, err)
	}
	if err := SaveKeyserverState(path, KeyserverState{Version: 2, Entries: map[string]KeyserverAttempt{}}); err == nil {
		t.Fatal("SaveKeyserverState accepted an unsupported version")
	}
	if err := SaveKeyserverState(path, KeyserverState{Version: 1}); err == nil {
		t.Fatal("SaveKeyserverState accepted nil entries")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyserverState(path); err == nil {
		t.Fatal("LoadKeyserverState accepted a group-readable state file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyserverState(path); err == nil {
		t.Fatal("LoadKeyserverState accepted malformed JSON")
	}
	invalidEntry := KeyserverAttempt{Fingerprint: strings.Repeat("A", 40), Host: "localhost", Attempts: 1}
	if err := SaveKeyserverState(path, KeyserverState{Version: 1, Entries: map[string]KeyserverAttempt{stateEntryKey(invalidEntry.Fingerprint, invalidEntry.Host): invalidEntry}}); err == nil {
		t.Fatal("SaveKeyserverState accepted a local keyserver")
	}
}

func TestKeyserverHostnameAndAttemptValidation(t *testing.T) {
	for _, host := range []string{"keys.openpgp.org", "keys.example.test", "a-b.example.test"} {
		if err := validateKeyserverHostname(host); err != nil {
			t.Errorf("validateKeyserverHostname(%q) error = %v", host, err)
		}
	}
	for _, host := range []string{"", "localhost", "127.0.0.1", "host.local", "host.internal", "bad/name", "-bad.example", "bad-.example", "bad..example", strings.Repeat("a", 64) + ".test"} {
		if err := validateKeyserverHostname(host); err == nil {
			t.Errorf("validateKeyserverHostname(%q) succeeded", host)
		}
	}
	if !isPublicIP([]byte{8, 8, 8, 8}) || isPublicIP([]byte{127, 0, 0, 1}) || isPublicIP([]byte{10, 0, 0, 1}) {
		t.Fatal("isPublicIP did not distinguish public and private IPv4 addresses")
	}
	fingerprint := strings.Repeat("A", 40)
	valid := KeyserverAttempt{Fingerprint: fingerprint, Host: "keys.example.test", Attempts: 2}
	if err := validateKeyserverStateEntry(valid); err != nil {
		t.Fatalf("valid keyserver state entry: %v", err)
	}
	valid.Attempts = 9
	if err := validateKeyserverStateEntry(valid); err == nil {
		t.Fatal("keyserver state entry accepted more than eight attempts")
	}
	valid.Attempts = -1
	if err := validateKeyserverStateEntry(valid); err == nil {
		t.Fatal("keyserver state entry accepted negative attempts")
	}
}

func TestKeyserverFailureBackoffAndRequestFormats(t *testing.T) {
	now := time.Date(2026, time.November, 26, 12, 0, 0, 0, time.UTC)
	entry := KeyserverAttempt{}
	for attempt := 1; attempt <= 8; attempt++ {
		entry = recordKeyserverFailure(entry, "network_error", now, true)
		if entry.Attempts != attempt {
			t.Fatalf("attempt count = %d, want %d", entry.Attempts, attempt)
		}
		if attempt < 8 {
			want := now.Add(time.Minute << (attempt - 1))
			if !entry.NextAttempt.Equal(want) || entry.FinalError != "" {
				t.Fatalf("retry attempt %d = %#v, want next attempt %s", attempt, entry, want)
			}
		} else if !entry.NextAttempt.IsZero() || entry.FinalError != "network_error" {
			t.Fatalf("terminal failure state = %#v", entry)
		}
	}
	entry = recordKeyserverFailure(KeyserverAttempt{Attempts: 7}, "http_503", now, false)
	if entry.Attempts != 8 || !entry.NextAttempt.IsZero() || entry.FinalError != "http_503" {
		t.Fatalf("non-retryable failure = %#v", entry)
	}

	public := []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----\nexample\n-----END PGP PUBLIC KEY BLOCK-----\n")
	openPGPRequest, err := keyserverRequest(context.Background(), "keys.openpgp.org", public)
	if err != nil {
		t.Fatal(err)
	}
	if openPGPRequest.Method != http.MethodPost || openPGPRequest.URL.String() != "https://keys.openpgp.org/vks/v1/upload" || openPGPRequest.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("OpenPGP keyserver request = %#v", openPGPRequest)
	}
	var payload struct {
		KeyText string `json:"keytext"`
	}
	if err := json.NewDecoder(openPGPRequest.Body).Decode(&payload); err != nil || payload.KeyText != string(public) {
		t.Fatalf("OpenPGP upload payload = %q, %v", payload.KeyText, err)
	}
	otherRequest, err := keyserverRequest(context.Background(), "keys.example.test", public)
	if err != nil {
		t.Fatal(err)
	}
	if otherRequest.URL.String() != "https://keys.example.test/pks/add" || otherRequest.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Fatalf("generic keyserver request = %#v", otherRequest)
	}
}

func TestKeyserverResponseAndPublishedRetryFiltering(t *testing.T) {
	fingerprint := strings.Repeat("A", 40)
	for _, test := range []struct {
		body string
		want bool
	}{
		{body: `{"key_fpr":"` + fingerprint + `","status":"published"}`, want: true},
		{body: `{"key_fpr":"` + strings.Repeat("B", 40) + `","status":"published"}`},
		{body: `{"key_fpr":"` + fingerprint + `","status":" "}`},
		{body: `invalid`},
	} {
		response := &http.Response{Body: io.NopCloser(strings.NewReader(test.body))}
		if got := validVKSResponse(response, fingerprint); got != test.want {
			t.Errorf("validVKSResponse(%q) = %t, want %t", test.body, got, test.want)
		}
	}
	directory := filepath.Join(t.TempDir(), "security")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(directory, "keyservers.state")
	entry := KeyserverAttempt{Fingerprint: fingerprint, Host: "keys.example.test", Attempts: 1, NextAttempt: time.Now().UTC().Add(time.Hour)}
	state := KeyserverState{Version: 1, Entries: map[string]KeyserverAttempt{stateEntryKey(entry.Fingerprint, entry.Host): entry}}
	if err := SaveKeyserverState(statePath, state); err != nil {
		t.Fatal(err)
	}
	results, err := RetryDue(context.Background(), statePath, nil, time.Now().UTC())
	if err != nil || len(results) != 0 {
		t.Fatalf("RetryDue(future) = %#v, %v", results, err)
	}
}

func TestPublishRejectsInvalidHostBeforeNetworkAndSkipsPublishedHosts(t *testing.T) {
	pair, err := Generate("Security <security@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(t.TempDir(), "security")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(directory, "keyservers.state")
	if _, err := Publish(context.Background(), statePath, pair.Fingerprint, pair.PublicArmor, []string{"localhost"}, time.Now()); err == nil {
		t.Fatal("Publish accepted a localhost keyserver")
	}
	published := time.Now().UTC()
	entry := KeyserverAttempt{Fingerprint: pair.Fingerprint, Host: "keys.openpgp.org", Attempts: 1, PublishedAt: published}
	state := KeyserverState{Version: 1, Entries: map[string]KeyserverAttempt{stateEntryKey(entry.Fingerprint, entry.Host): entry}}
	if err := SaveKeyserverState(statePath, state); err != nil {
		t.Fatal(err)
	}
	attempts, err := Publish(context.Background(), statePath, pair.Fingerprint, pair.PublicArmor, []string{entry.Host}, time.Now().UTC())
	if err != nil || len(attempts) != 1 || !attempts[0].PublishedAt.Equal(published) {
		t.Fatalf("Publish(published host) = %#v, %v", attempts, err)
	}
	if _, err := Publish(context.Background(), statePath, strings.ToLower(pair.Fingerprint), pair.PublicArmor, nil, time.Now()); err == nil {
		t.Fatal("Publish accepted a lowercase fingerprint")
	}
}

func TestVKSResponseLimit(t *testing.T) {
	fingerprint := strings.Repeat("A", 40)
	response := &http.Response{Body: io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("x"), 65*1024)))}
	if validVKSResponse(response, fingerprint) {
		t.Fatal("validVKSResponse accepted malformed data over its input limit")
	}
}
