package auditlog

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type auditCredential struct {
	APIKey string `json:"api_key"`
}

func sampleEvent(name string) Event {
	return Event{Event: name, Category: "server", Severity: "info", Actor: Actor{Type: "system"}, Result: "success"}
}

func TestOpenUsesConfiguredFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := Open(path, AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := writer.Close(); err != nil {
			t.Errorf("close audit writer: %v", err)
		}
	}()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("audit file mode = %04o, want 0600", got)
	}
}

func TestSanitizeEventBoundsAndCleansActorUserAgent(t *testing.T) {
	value := SanitizeEvent(Event{Actor: Actor{Type: "anonymous", UserAgent: "test\r\n" + strings.Repeat("é", 200)}}).Actor.UserAgent
	if strings.ContainsAny(value, "\r\n") || len(value) > 256 || !utf8.ValidString(value) {
		t.Fatalf("sanitized user agent is invalid: bytes=%d value=%q", len(value), value)
	}
	if got := SanitizeEvent(Event{Actor: Actor{Type: "system", UserAgent: "private"}}).Actor.UserAgent; got != "" {
		t.Fatalf("system user agent = %q, want omitted", got)
	}
}

func TestAppendVerifyRotateAndContinueChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	resetCalls := 0
	writer, err := Open(path, AuditLogOptions{OnReset: func() { resetCalls++ }})
	if err != nil {
		t.Fatal(err)
	}
	firstID, err := writer.Append(sampleEvent("server.started"))
	if err != nil || !IsULID(firstID) {
		t.Fatalf("Append() = %q, %v", firstID, err)
	}
	if _, err := writer.Append(sampleEvent("server.health")); err != nil {
		t.Fatal(err)
	}
	unicodeEvent := sampleEvent("server.label")
	unicodeEvent.Details = map[string]any{"label": "café ☃"}
	if _, err := writer.Append(unicodeEvent); err != nil {
		t.Fatal(err)
	}
	fileData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range fileData {
		if value > 0x7e {
			t.Fatal("audit file contains non-ASCII data")
		}
	}
	if result := writer.Verify(); !result.Verified || result.Broken {
		t.Fatalf("Verify() = %+v", result)
	}
	if err := writer.Rotate(time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), "none"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".2026-11-26"); !os.IsNotExist(err) {
		t.Fatalf("keep none retained archive: %v", err)
	}
	if info, err := os.Stat(filepath.Join(filepath.Dir(path), "audit.anchor")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("anchor permissions = %v, error %v", info, err)
	}
	if _, err := writer.Append(sampleEvent("server.stopped")); err != nil {
		t.Fatal(err)
	}
	if result := writer.Verify(); !result.Verified || result.Broken {
		t.Fatalf("post-rotation Verify() = %+v", result)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if resetCalls != 1 {
		t.Fatalf("reset callback called %d times, want 1", resetCalls)
	}
}

func TestRotationsOnSameDayKeepDistinctArchives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := Open(path, AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	date := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)
	for _, event := range []string{"server.started", "server.reloaded"} {
		if _, err := writer.Append(sampleEvent(event)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Rotate(date, "forever"); err != nil {
			t.Fatal(err)
		}
	}
	for _, archive := range []string{path + ".2026-11-29", path + ".2026-11-29.1"} {
		if info, err := os.Stat(archive); err != nil || info.Size() == 0 {
			t.Fatalf("archive %s is missing or empty: %v", archive, err)
		}
	}
	if result := writer.Verify(); !result.Verified || result.Broken {
		t.Fatalf("chain after same-day rotations = %+v", result)
	}
}

func TestVerifyReportsTamperingWithoutEntryContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := Open(path, AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Append(sampleEvent("server.started")); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Append(sampleEvent("server.stopped")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	contents = []byte(string(contents))
	firstLineEnd := bytes.IndexByte(contents, '\n')
	if firstLineEnd < 0 || firstLineEnd+1 >= len(contents) {
		t.Fatal("audit log did not contain two entries")
	}
	contents[firstLineEnd+1] = ' '
	if err := os.WriteFile(path, contents, 0o640); err != nil {
		t.Fatal(err)
	}
	var reported Verification
	writer, err = Open(path, AuditLogOptions{OnChainBroken: func(result Verification) { reported = result }})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	result := writer.Verify()
	if !result.Broken || result.Line != 2 || reported.Reason == "" {
		t.Fatalf("tamper result=%+v callback=%+v", result, reported)
	}
	if reported.LastHash != "" {
		t.Fatalf("callback exposed hash data: %+v", reported)
	}
}

func TestAppendRejectsInvalidActorAndSeverity(t *testing.T) {
	writer, err := Open(filepath.Join(t.TempDir(), "audit.log"), AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	event := sampleEvent("server.started")
	event.Actor.ID = "bad"
	if _, err := writer.Append(event); err == nil {
		t.Fatal("system actor with invalid id was accepted")
	}
	event = sampleEvent("server.started")
	event.Severity = "fatal"
	if _, err := writer.Append(event); err == nil {
		t.Fatal("unknown severity was accepted")
	}
}

func TestAppendRedactsSensitiveFieldsAndURLParameters(t *testing.T) {
	sanitized := SanitizeEvent(Event{Details: map[string]any{"api_token": "submitted-secret"}})
	if sanitized.Details["api_token"] != "[redacted]" {
		t.Fatalf("SanitizeEvent() details = %#v, want redacted token", sanitized.Details)
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := Open(path, AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	event := sampleEvent("security.report_received")
	event.Details = map[string]any{
		"api_token":      "submitted-secret",
		"token_prefix":   "own_secret_prefix",
		"tokens_deleted": 2,
		"nested":         map[string]any{"password": "nested-secret"},
		"credential":     auditCredential{APIKey: "struct-secret"},
		"url":            "https://example.test/report?access_token=query-secret&lang=en",
	}
	if _, err := writer.Append(event); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"submitted-secret", "nested-secret", "struct-secret", "query-secret"} {
		if bytes.Contains(contents, []byte(secret)) {
			t.Fatalf("audit log retained sensitive value %q: %s", secret, contents)
		}
	}
	if !bytes.Contains(contents, []byte("[redacted]")) || !bytes.Contains(contents, []byte("lang=en")) || !bytes.Contains(contents, []byte(`"tokens_deleted":2`)) {
		t.Fatalf("audit log lacks redaction or non-sensitive URL data: %s", contents)
	}
}

func TestRotateCompressesRetainedAuditArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := Open(path, AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Append(sampleEvent("server.started")); err != nil {
		t.Fatal(err)
	}
	if err := writer.RotateWithCompression(time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC), "forever", true); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Open(path + ".2026-11-26.gz")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(archive)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if len(contents) == 0 {
		t.Fatal("compressed audit archive was empty")
	}
	if result := writer.Verify(); !result.Verified || result.Broken {
		t.Fatalf("post-compression chain verification failed: %+v", result)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}
