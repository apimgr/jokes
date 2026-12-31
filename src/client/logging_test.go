package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDefaultClientLoggingRotationMatchesSpec(t *testing.T) {
	cfg := defaultClientConfig()
	if cfg.Logging.Rotate != "weekly,50MB" {
		t.Errorf("log.rotate = %q, want weekly,50MB", cfg.Logging.Rotate)
	}
	if cfg.Logging.Retention != "none" {
		t.Errorf("logging.retention = %q, want none", cfg.Logging.Retention)
	}
}

func TestValidateClientLogRotationPolicies(t *testing.T) {
	for _, value := range []string{"weekly,50MB", "daily", "monthly,1GB", "never"} {
		if err := validateClientLogRotation(value); err != nil {
			t.Errorf("validateClientLogRotation(%q) error = %v", value, err)
		}
	}
	for _, value := range []string{"", "weekly,", "hourly", "0MB", "2MiB"} {
		if err := validateClientLogRotation(value); err == nil {
			t.Errorf("validateClientLogRotation(%q) succeeded, want error", value)
		}
	}
	for _, value := range []string{"12KB", "25", "1TB"} {
		if err := validateClientLogRotation(value); err != nil {
			t.Errorf("validateClientLogRotation(%q) error = %v", value, err)
		}
	}
}

func TestParseClientSizeUsesDocumentedUnitsAndRequiresAUnit(t *testing.T) {
	for value, want := range map[string]int64{"1B": 1, "2KB": 2000, "3M": 3_000_000, "4TB": 4_000_000_000_000} {
		if got, err := parseClientSize(value); err != nil || got != want {
			t.Errorf("parseClientSize(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
	for _, value := range []string{"1", "1MiB", "0MB"} {
		if _, err := parseClientSize(value); err == nil {
			t.Errorf("parseClientSize(%q) succeeded", value)
		}
	}
}

func TestValidateClientLogRetentionPolicies(t *testing.T) {
	for _, value := range []string{"none", "forever", "0", "5", "7d", "4w", "2m", "weekly:4", "monthly:12"} {
		if err := validateClientLogRetention(value); err != nil {
			t.Errorf("validateClientLogRetention(%q) error = %v", value, err)
		}
	}
	for _, value := range []string{"-1", "weekly:-1", "hourly:2", "2y"} {
		if err := validateClientLogRetention(value); err == nil {
			t.Errorf("validateClientLogRetention(%q) succeeded, want error", value)
		}
	}
}

func TestClientLoggerRotatesWithConfiguredPolicyAndSecuresArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.log")
	cfg := defaultClientConfig()
	cfg.Logging.File = path
	cfg.Logging.Level = "info"
	cfg.Logging.Rotate = "1MB"
	cfg.Logging.Retention = "forever"
	logger, err := openClientLogger(cfg, nil)
	if err != nil {
		t.Fatalf("openClientLogger() error = %v", err)
	}
	defer func() { _ = logger.close() }()

	logger.write("info", "large_entry", map[string]any{"payload": strings.Repeat("x", 1<<20)}, false)
	logger.write("info", "after_rotation", nil, false)
	archives, err := filepath.Glob(path + ".*")
	if err != nil {
		t.Fatalf("find rotated log: %v", err)
	}
	if len(archives) != 1 {
		t.Fatalf("rotated archives = %v, want one archive", archives)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(archives[0])
		if err != nil {
			t.Fatalf("stat rotated archive: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("archive permissions = %04o, want 0600", got)
		}
	}
}

func TestClientConfigLoadsCanonicalLogSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	contents := "terminal:\n  emoji: false\nlogging:\n  level: info\n  file: cli.log\n  rotate: daily\n  retention: 3\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write CLI config: %v", err)
	}
	cfg, err := loadClientConfig(path)
	if err != nil {
		t.Fatalf("load CLI config with logging section: %v", err)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.File != "cli.log" || cfg.Logging.Rotate != "daily" || cfg.Logging.Retention != "3" {
		t.Fatalf("loaded logging settings = %+v", cfg.Logging)
	}
	if cfg.Terminal.Emoji == nil || *cfg.Terminal.Emoji {
		t.Fatalf("terminal.emoji = %v, want explicit false", cfg.Terminal.Emoji)
	}
	if err := os.WriteFile(path, []byte("terminal:\n  emoji: enable\n"), 0o600); err != nil {
		t.Fatalf("write CLI config with truthy emoji setting: %v", err)
	}
	cfg, err = loadClientConfig(path)
	if err != nil {
		t.Fatalf("load CLI config with truthy emoji setting: %v", err)
	}
	if cfg.Terminal.Emoji == nil || !*cfg.Terminal.Emoji {
		t.Fatalf("terminal.emoji = %v, want truthy setting", cfg.Terminal.Emoji)
	}
}

func TestSavedClientConfigOmitsUnsupportedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	if err := saveClientConfig(path, defaultClientConfig()); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read client config: %v", err)
	}
	for _, key := range []string{"check_interval", "verify_ssl"} {
		if strings.Contains(string(contents), key) {
			t.Fatalf("saved CLI config contains unsupported key %q: %s", key, contents)
		}
	}
}

func TestSavedClientConfigUsesCanonicalKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	if err := saveClientConfig(path, defaultClientConfig()); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"url:", "logging:", "terminal:", "color: auto", "pager: auto", "retention:", "response_expiry:", "max_size:"} {
		if !strings.Contains(string(contents), required) {
			t.Errorf("saved CLI config does not contain canonical key %q", required)
		}
	}
	for _, obsolete := range []string{"primary:", "log:", "keep:", "ttl:", "output:\n  color:", "output:\n  emoji:", "output:\n  pager:"} {
		if strings.Contains(string(contents), obsolete) {
			t.Errorf("saved CLI config contains obsolete key %q", obsolete)
		}
	}
}

func TestLoadClientConfigRemovesUnknownKeysWithBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	original := []byte("# operator preferences\nserver:\n  url: https://jokes.example\n  obsolete_option: true\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := loadClientConfig(path)
	if err != nil {
		t.Fatalf("load CLI config with unknown key: %v", err)
	}
	if configuration.Server.Primary != "https://jokes.example" {
		t.Fatalf("server.url = %q", configuration.Server.Primary)
	}
	cleaned, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cleaned), "obsolete_option") || !strings.Contains(string(cleaned), "# operator preferences") {
		t.Fatalf("unknown key was not removed while comments were preserved: %s", cleaned)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("read CLI config backup: %v", err)
	}
	if string(backup) != string(original) {
		t.Fatalf("CLI config backup = %q, want %q", backup, original)
	}
}
