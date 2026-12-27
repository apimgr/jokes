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
	if cfg.Logging.Keep != "none" {
		t.Errorf("log.keep = %q, want none", cfg.Logging.Keep)
	}
}

func TestValidateClientLogRotationPolicies(t *testing.T) {
	for _, value := range []string{"weekly,50MB", "daily", "monthly,1GB", "never"} {
		if err := validateClientLogRotation(value); err != nil {
			t.Errorf("validateClientLogRotation(%q) error = %v", value, err)
		}
	}
	for _, value := range []string{"", "weekly,", "hourly", "0MB", "12KB"} {
		if err := validateClientLogRotation(value); err == nil {
			t.Errorf("validateClientLogRotation(%q) succeeded, want error", value)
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
	cfg.Logging.Keep = "forever"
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
	contents := "output:\n  emoji: false\nlog:\n  level: info\n  file: cli.log\n  rotate: daily\n  keep: 3\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write CLI config: %v", err)
	}
	cfg, err := loadClientConfig(path)
	if err != nil {
		t.Fatalf("load CLI config with log section: %v", err)
	}
	if cfg.Logging.Level != "info" || cfg.Logging.File != "cli.log" || cfg.Logging.Rotate != "daily" || cfg.Logging.Keep != "3" {
		t.Fatalf("loaded log settings = %+v", cfg.Logging)
	}
	if cfg.Output.Emoji == nil || *cfg.Output.Emoji {
		t.Fatalf("output.emoji = %v, want explicit false", cfg.Output.Emoji)
	}
	if err := os.WriteFile(path, []byte("output:\n  emoji: enable\n"), 0o600); err != nil {
		t.Fatalf("write CLI config with truthy emoji setting: %v", err)
	}
	cfg, err = loadClientConfig(path)
	if err != nil {
		t.Fatalf("load CLI config with truthy emoji setting: %v", err)
	}
	if cfg.Output.Emoji == nil || !*cfg.Output.Emoji {
		t.Fatalf("output.emoji = %v, want truthy setting", cfg.Output.Emoji)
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
