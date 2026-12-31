package logs

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	"gopkg.in/yaml.v3"
)

func TestRotationPolicyDefaultsAndCanonicalConfig(t *testing.T) {
	var cfg config.LogsConfig
	if err := yaml.Unmarshal([]byte("level: info\naccess:\n  filename: /var/log/access.log\nserver:\n  filename: server.log\n"), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Access != "/var/log/access.log" || cfg.Server != "server.log" {
		t.Fatalf("configured filenames not preserved: access=%q server=%q", cfg.Access, cfg.Server)
	}
	if got := cfg.Effective("access"); got.Rotate != "monthly" || got.Keep != "none" || got.Format != "apache" {
		t.Fatalf("unexpected access defaults: %+v", got)
	}
	if got := cfg.Effective("audit"); got.Rotate != "daily" || got.Format != "json" {
		t.Fatalf("unexpected audit defaults: %+v", got)
	}
}

func TestRetentionMonthsUseCalendarMonths(t *testing.T) {
	now := time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC)
	cutoff, err := retentionCutoff(now, "12m")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2025, time.March, 31, 0, 0, 0, 0, time.UTC)
	if !cutoff.Equal(want) {
		t.Fatalf("12m retention cutoff = %s, want %s", cutoff, want)
	}
	cutoff, err = retentionCutoff(now, "1m")
	if err != nil {
		t.Fatal(err)
	}
	want = time.Date(2026, time.February, 28, 0, 0, 0, 0, time.UTC)
	if !cutoff.Equal(want) {
		t.Fatalf("1m month-end cutoff = %s, want %s", cutoff, want)
	}
	cutoff, err = retentionCutoff(now, "72m")
	if err != nil {
		t.Fatal(err)
	}
	want = time.Date(2020, time.March, 31, 0, 0, 0, 0, time.UTC)
	if !cutoff.Equal(want) {
		t.Fatalf("72m retention cutoff = %s, want %s", cutoff, want)
	}
}

func TestRotationConfigRoundTripAndDiskLowDefaults(t *testing.T) {
	input := []byte("server:\n  logs:\n    defaults:\n      rotate: daily,1GB\n      keep: 4\n    access:\n      rotate: monthly\n      compress: true\n    debug:\n      enabled: false\n  notifications:\n    disk_low:\n      enabled: true\n      threshold_percent: 85\n      repeat: 24h\n")
	var cfg struct {
		Server struct {
			Logs          config.LogsConfig `yaml:"logs"`
			Notifications struct {
				DiskLow config.DiskLowConfig `yaml:"disk_low"`
			} `yaml:"notifications"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(input, &cfg); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Server.Logs.Effective("access"); got.Rotate != "monthly" || got.Keep != "4" || !got.Compress {
		t.Fatalf("configured access policy not merged: %+v", got)
	}
	if got := cfg.Server.Logs.Effective("server"); got.Rotate != "daily,1GB" || got.Keep != "4" {
		t.Fatalf("configured defaults not inherited: %+v", got)
	}
	if got := cfg.Server.Notifications.DiskLow; !got.Enabled || got.ThresholdPercent != 85 || got.Repeat != "24h" {
		t.Fatalf("unexpected disk low settings: %+v", got)
	}
}

func TestRotateLogCompressesAndAppliesRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.log")
	old := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.WriteFile(path, []byte("older log contents"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2025, time.January, 8, 0, 0, 0, 0, time.UTC)
	rotated, err := RotateLog(path, config.LogKindConfig{Rotate: "weekly", Keep: "1", Compress: true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated {
		t.Fatal("expected weekly rotation")
	}
	archive := path + ".2025-01-08.gz"
	compressed, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(compressed)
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
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	if string(contents) != "older log contents" {
		t.Fatalf("unexpected archive contents %q", contents)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fresh log was not created: %v", err)
	}
}

func TestRestrictedGroupRotationKeepsNonAuditFilesPrivate(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, os.FileMode(0o750)|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "server.log")
	old := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.WriteFile(path, []byte("older log contents"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2025, time.January, 8, 0, 0, 0, 0, time.UTC)
	policy := config.LogKindConfig{Rotate: "weekly", Keep: "forever", GroupRestricted: true}
	rotated, err := RotateLog(path, policy, now)
	if err != nil || !rotated {
		t.Fatalf("RotateLog() = %t, %v; want rotation", rotated, err)
	}
	for _, name := range []string{"server.log", "server.log.2025-01-08"} {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm()&0o040 != 0 {
			t.Errorf("non-audit log %s is group-readable after rotation: mode %04o", name, info.Mode().Perm())
		}
	}
}

func TestSizeRotationAndNoneRetention(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	if err := os.WriteFile(path, []byte("large enough"), 0o640); err != nil {
		t.Fatal(err)
	}
	rotated, err := RotateLog(path, config.LogKindConfig{Rotate: "1MB", Keep: "none"}, time.Date(2025, time.March, 4, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if rotated {
		t.Fatal("small file unexpectedly triggered size rotation")
	}
	if err := os.WriteFile(path, make([]byte, 1024*1024), 0o640); err != nil {
		t.Fatal(err)
	}
	rotated, err = RotateLog(path, config.LogKindConfig{Rotate: "1MB", Keep: "none"}, time.Date(2025, time.March, 4, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !rotated {
		t.Fatal("expected size rotation")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "error.log" {
		t.Fatalf("none retention left archives: %v", entries)
	}
}

func TestParseSizeUsesCommonDecimalUnitsAndBareMegabytes(t *testing.T) {
	for value, want := range map[string]int64{"10": 10_000_000, "2K": 2_000, "3GB": 3_000_000_000, "1TB": 1_000_000_000_000} {
		if got, ok, err := parseSize(value); err != nil || !ok || got != want {
			t.Errorf("parseSize(%q) = %d, %t, %v; want %d, true, nil", value, got, ok, err, want)
		}
	}
	if _, ok, err := parseSize("1MiB"); err == nil || !ok {
		t.Fatalf("parseSize(1MiB) = %t, %v; want recognized unsupported size", ok, err)
	}
}

func TestOutputsRouteAndRotateLogFiles(t *testing.T) {
	dir := t.TempDir()
	cfg := config.LogsConfig{
		Access: "access.log", Server: "server.log",
		ServerPolicy: config.LogKindConfig{Rotate: "daily", Keep: "1"},
	}
	outputs, err := OpenOutputs(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outputs.Close() }()
	if _, err := outputs.ServerWriter().Write([]byte("ERROR security.test message\n")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"server.log", "error.log", "security.log"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "ERROR security.test message\n" {
			t.Fatalf("%s contents=%q error=%v", name, data, err)
		}
	}
	path := filepath.Join(dir, "server.log")
	old := time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := outputs.Rotate(time.Date(2025, time.January, 8, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".2025-01-08"); err != nil {
		t.Fatalf("server log was not rotated: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("server log was not reopened: %v", err)
	}
}

func TestOutputsReopenUsesReplacementFile(t *testing.T) {
	dir := t.TempDir()
	outputs, err := OpenOutputs(dir, config.LogsConfig{Server: "server.log"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outputs.Close() }()
	if _, err := outputs.ServerWriter().Write([]byte("before reopen\n")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "server.log")
	archived := filepath.Join(dir, "server.log.old")
	if err := os.Rename(path, archived); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := outputs.Reopen(); err != nil {
		t.Fatal(err)
	}
	if _, err := outputs.ServerWriter().Write([]byte("after reopen\n")); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(archived); err != nil || string(data) != "before reopen\n" {
		t.Fatalf("archived log = %q, error=%v", data, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "after reopen\n" {
		t.Fatalf("reopened log = %q, error=%v", data, err)
	}
}
