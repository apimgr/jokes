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

	"gopkg.in/yaml.v3"
)

func TestSnapshotConfigTreeTracksDropInsAndAssets(t *testing.T) {
	directory := t.TempDir()
	for name, content := range map[string]string{
		"server.yml":              "server:\n  port: 8080\n",
		"server.d/10-server.yml":  "web:\n  theme: dark\n",
		"server.d/backup.yml.bak": "ignored: true\n",
	} {
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	assetsDirectory := filepath.Join(t.TempDir(), "assets")
	if err := os.MkdirAll(assetsDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDirectory, "logo.svg"), []byte("<svg></svg>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := snapshotConfigTree(directory, filepath.Dir(assetsDirectory))
	if err != nil {
		t.Fatalf("snapshotConfigTree() error = %v", err)
	}
	if _, ok := before["server.d/backup.yml.bak"]; ok {
		t.Fatal("snapshot included an ignored backup file")
	}
	if err := os.WriteFile(filepath.Join(assetsDirectory, "logo.svg"), []byte("<svg>updated</svg>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d/20-mail.yaml"), []byte("contact: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := snapshotConfigTree(directory, filepath.Dir(assetsDirectory))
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

func TestWatchConfigReloadsValidSiblingsWithMalformedFileFallback(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloads := make(chan string, 8)
	started := make(chan struct{})
	var loadCount atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- WatchConfig(ctx, WatchOptions{
			Directory: directory, PollInterval: 10 * time.Millisecond, Debounce: 20 * time.Millisecond,
			Load: func() (*ServerConfig, error) {
				loadCount.Add(1)
				loaded := getDefaultConfig()
				sources := []string{configPath, filepath.Join(directory, "server.d/10-override.yml")}
				for _, source := range sources {
					data, err := readConfigFile(source)
					if os.IsNotExist(err) {
						continue
					}
					if err != nil {
						return nil, err
					}
					if err := yaml.Unmarshal(data, loaded); err != nil {
						return nil, err
					}
				}
				return loaded, nil
			},
			OnStart:  func() { close(started) },
			OnReload: func(cfg *ServerConfig) { reloads <- cfg.Server.Port },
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
	case got := <-reloads:
		if got != "8081" {
			t.Fatalf("first reloaded port = %q, want 8081", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload a valid change")
	}
	if err := os.MkdirAll(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	dropInPath := filepath.Join(directory, "server.d/10-override.yml")
	if err := os.WriteFile(dropInPath, []byte("server:\n  port: 8084\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8082\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8084" {
			t.Fatalf("valid drop-in port = %q, want 8084", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload valid primary and drop-in changes")
	}
	if err := os.WriteFile(dropInPath, []byte("server:\n  port: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8083\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8084" {
			t.Fatalf("port with malformed drop-in = %q, want cached 8084", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload a valid sibling change with malformed drop-in")
	}
	if err := os.WriteFile(dropInPath, []byte("server:\n  port: 8085\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8085" {
			t.Fatalf("repaired drop-in port = %q, want 8085", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload after malformed drop-in was repaired")
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8085" {
			t.Fatalf("port with malformed primary = %q, want valid drop-in 8085", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload a valid drop-in with malformed primary YAML")
	}
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8086\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8085" {
			t.Fatalf("port after primary repair = %q, want drop-in 8085", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload after primary YAML was repaired")
	}
	if err := os.Remove(dropInPath); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-reloads:
		if got != "8086" {
			t.Fatalf("port after drop-in removal = %q, want primary 8086", got)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload after drop-in removal")
	}
	if got := loadCount.Load(); got < 7 {
		t.Fatalf("Load callback called %d times, want at least seven reloads", got)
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
		if key != "server" && key != "server.operator_token" {
			t.Fatalf("unexpected rejected key %q", key)
		}
	}
}

func TestValidateYAMLFileRejectsWrongPrivacyContainersForReload(t *testing.T) {
	directory := t.TempDir()
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		body string
		key  string
	}{
		{name: "root privacy container", body: "privacy: []\n", key: "privacy"},
		{name: "nested privacy container", body: "privacy:\n  data: []\n", key: "privacy.data"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(dropInDirectory, "10-invalid-privacy.yml")
			if err := os.WriteFile(path, []byte(test.body), 0o600); err != nil {
				t.Fatal(err)
			}
			err := validateYAMLFile(path)
			var rejected *ReloadRejectedError
			if !errors.As(err, &rejected) {
				t.Fatalf("validateYAMLFile() error = %v, want ReloadRejectedError", err)
			}
			if rejected.Filename != "10-invalid-privacy.yml" || len(rejected.Keys) != 1 || rejected.Keys[0] != test.key {
				t.Fatalf("validateYAMLFile() rejection = %+v, want safe filename and key %q", rejected, test.key)
			}
		})
	}
}

func TestWatchConfigPreservesStructuredReloadRejection(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	rejected := make(chan error, 1)
	reloaded := make(chan *ServerConfig, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- WatchConfig(ctx, WatchOptions{
			Directory: directory, PollInterval: 10 * time.Millisecond, Debounce: 20 * time.Millisecond,
			Load: func() (*ServerConfig, error) {
				return nil, &ReloadRejectedError{Filename: "10-invalid-privacy.yml", Keys: []string{"privacy.data"}}
			},
			OnStart:  func() { close(started) },
			OnReload: func(cfg *ServerConfig) { reloaded <- cfg },
			OnError:  func(err error) { rejected <- err },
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
	case err := <-rejected:
		var typed *ReloadRejectedError
		if !errors.As(err, &typed) {
			t.Fatalf("load rejection type = %T, want ReloadRejectedError", err)
		}
		if typed.Filename != "10-invalid-privacy.yml" || len(typed.Keys) != 1 || typed.Keys[0] != "privacy.data" {
			t.Fatalf("load rejection = %+v, want filename and safe rejected key", typed)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not report the load rejection")
	}
	select {
	case <-reloaded:
		t.Fatal("configuration watcher reloaded a rejected candidate")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWatchConfigRejectsInsecureConfigModeUntilRepaired(t *testing.T) {
	directory := t.TempDir()
	configPath := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  port: 8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	rejected := make(chan error, 1)
	reloaded := make(chan *ServerConfig, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var loadCount atomic.Int32
	go func() {
		done <- WatchConfig(ctx, WatchOptions{
			Directory: directory, PollInterval: 10 * time.Millisecond, Debounce: 20 * time.Millisecond,
			Load: func() (*ServerConfig, error) {
				loadCount.Add(1)
				return &ServerConfig{Server: ServerSettings{Port: "8081"}}, nil
			},
			OnStart:  func() { close(started) },
			OnReload: func(cfg *ServerConfig) { reloaded <- cfg },
			OnError:  func(err error) { rejected <- err },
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
	if err := os.Chmod(configPath, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-rejected:
		var typed *ReloadRejectedError
		if !errors.As(err, &typed) || typed.Filename != "server.yml" {
			t.Fatalf("permission rejection = %v, want server.yml ReloadRejectedError", err)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reject an insecure file mode")
	}
	select {
	case <-reloaded:
		t.Fatal("configuration watcher applied a file with an insecure mode")
	case <-time.After(100 * time.Millisecond):
	}
	if got := loadCount.Load(); got != 0 {
		t.Fatalf("Load callback called %d times before permission repair, want zero", got)
	}
	if err := os.Chmod(configPath, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case cfg := <-reloaded:
		if cfg.Server.Port != "8081" {
			t.Fatalf("reloaded port = %q, want 8081", cfg.Server.Port)
		}
	case <-time.After(time.Second):
		t.Fatal("configuration watcher did not reload after file mode repair")
	}
	if got := loadCount.Load(); got != 1 {
		t.Fatalf("Load callback called %d times after permission repair, want one", got)
	}
}

func TestValidateConfigYAMLRejectsWrongPrivacyContainerWithSafeKey(t *testing.T) {
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("privacy:\n  data: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var rejected *ReloadRejectedError
	err := validateConfigYAML(directory)
	if !errors.As(err, &rejected) {
		t.Fatalf("validateConfigYAML() error = %v, want ReloadRejectedError", err)
	}
	if rejected.Filename != "server.yml" || len(rejected.Keys) != 1 || rejected.Keys[0] != "privacy.data" {
		t.Fatalf("rejection = %+v, want safe filename and key", rejected)
	}
}
