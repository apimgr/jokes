package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSnapshotConfigTreeTracksDropInsAndAssets(t *testing.T) {
	directory := t.TempDir()
	for name, content := range map[string]string{
		"server.yml":            "server:\n  port: 8080\n",
		"server.d/10-server.yml":  "web:\n  theme: dark\n",
		"server.d/backup.yml.bak": "ignored: true\n",
		"assets/logo.svg":       "<svg></svg>\n",
	} {
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before, err := snapshotConfigTree(directory)
	if err != nil {
		t.Fatalf("snapshotConfigTree() error = %v", err)
	}
	if _, ok := before["server.d/backup.yml.bak"]; ok {
		t.Fatal("snapshot included an ignored backup file")
	}
	if err := os.WriteFile(filepath.Join(directory, "assets/logo.svg"), []byte("<svg>updated</svg>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d/20-mail.yaml"), []byte("server:\n  contact: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := snapshotConfigTree(directory)
	if err != nil {
		t.Fatalf("second snapshotConfigTree() error = %v", err)
	}
	if sameSnapshot(before, after) {
		t.Fatal("snapshot did not detect changed assets and a new drop-in")
	}
}

func TestValidateConfigYAMLRejectsMalformedFileWithoutExposingContents(t *testing.T) {
	directory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := "private-password-value"
	if err := os.WriteFile(filepath.Join(directory, "secrets.yml"), []byte("server:\n  token: \""+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := validateConfigYAML(directory)
	if err == nil {
		t.Fatal("validateConfigYAML() accepted malformed secrets.yml")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("validation error exposed a secret value")
	}
}

func TestWatchConfigRejectsMalformedEditsAndRetainsLastGoodState(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloads := make(chan *Config, 4)
	errorsFound := make(chan error, 4)
	started := make(chan struct{})
	var loadCount atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- WatchConfig(ctx, WatchOptions{
			Directory: directory, PollInterval: 10 * time.Millisecond, Debounce: 20 * time.Millisecond,
			Load: func() (*Config, error) {
				loadCount.Add(1)
				return &Config{}, nil
			},
			OnStart:  func() { close(started) },
			OnReload: func(cfg *Config) { reloads <- cfg },
			OnError:  func(err error) { errorsFound <- err },
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("configuration watcher stopped with error: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("configuration watcher did not stop after cancellation")
		}
	})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not start")
	}

	if err := os.WriteFile(configPath, []byte("server:\n  port: 8081\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloads:
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload a valid change")
	}
	if err := os.MkdirAll(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d/10-invalid.yml"), []byte("server:\n  port: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8082\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errorsFound:
		if !strings.Contains(err.Error(), "10-invalid.yml") {
			t.Fatalf("drop-in error omitted its filename: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not report malformed drop-in YAML")
	}
	select {
	case <-reloads:
		t.Fatal("configuration watcher applied server.yml alongside malformed drop-in YAML")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d/10-invalid.yml"), []byte("server:\n  port: 8082\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloads:
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload after malformed drop-in was repaired")
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errorsFound:
		if !strings.Contains(err.Error(), "server.yml") {
			t.Fatalf("primary configuration error omitted its filename: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not report malformed YAML")
	}
	select {
	case <-reloads:
		t.Fatal("configuration watcher reloaded malformed primary YAML")
	case <-time.After(100 * time.Millisecond):
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8083\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reloads:
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not recover after primary YAML was repaired")
	}
	if got := loadCount.Load(); got != 3 {
		t.Fatalf("Load callback called %d times, want three valid reloads", got)
	}
}

func TestRejectedYAMLReportsOnlySafelyParsedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	if err := os.WriteFile(path, []byte("server:\n  token: \"private-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := validateYAMLFile(path)
	var rejected *ReloadRejectedError
	if !errors.As(err, &rejected) {
		t.Fatalf("validation error type = %T, want ReloadRejectedError", err)
	}
	if strings.Contains(err.Error(), "private-value") || strings.Contains(strings.Join(rejected.Keys, ","), "private-value") {
		t.Fatal("rejected config error exposed a value")
	}
	for _, key := range rejected.Keys {
		if key != "server" && key != "server.token" {
			t.Fatalf("unexpected rejected key %q", key)
		}
	}
}
