package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientResetPreservesRequiredStateAndRemovesMarkerLast(t *testing.T) {
	root := t.TempDir()
	roots := clientResetRoots{
		config: filepath.Join(root, "config"),
		data:   filepath.Join(root, "data"),
		cache:  filepath.Join(root, "cache"),
		logs:   filepath.Join(root, "logs"),
	}
	for _, path := range []string{
		filepath.Join(roots.config, "cli.yml"),
		filepath.Join(roots.config, "staging.yml"),
		filepath.Join(roots.config, "ssl", "client.pem"),
		filepath.Join(roots.config, "tor", "torrc"),
		filepath.Join(roots.data, "saved.json"),
		filepath.Join(roots.data, "i2p", "router.config"),
		filepath.Join(roots.cache, "response.json"),
		filepath.Join(roots.logs, "cli.log"),
		filepath.Join(roots.logs, "audit", "2026-12.log"),
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		contents := "data"
		if strings.HasSuffix(path, "cli.yml") {
			contents = "app:\n  spec_version: 202001010000\nserver:\n  url: https://old.example.test\n"
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	reset, firstRun, version, err := resetClientState(roots, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !reset || firstRun {
		t.Fatalf("resetClientState() = (%t, %t, %q), want reset and not first run", reset, firstRun, version)
	}
	if version != "202001010000" {
		t.Fatalf("reset recorded version = %q, want previous version", version)
	}
	for _, path := range []string{
		filepath.Join(roots.config, "staging.yml"),
		filepath.Join(roots.data, "saved.json"),
		filepath.Join(roots.cache, "response.json"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("stale client state %s remains, error = %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(roots.config, "ssl", "client.pem"),
		filepath.Join(roots.config, "tor", "torrc"),
		filepath.Join(roots.data, "i2p", "router.config"),
		filepath.Join(roots.logs, "cli.log"),
		filepath.Join(roots.logs, "audit", "2026-12.log"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("preserved client state %s is unavailable: %v", path, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(roots.config, "cli.yml")); !os.IsNotExist(err) {
		t.Fatalf("version-record file was not removed last: error = %v", err)
	}
}

func TestClientResetLeavesFirstRunConfigurationAlone(t *testing.T) {
	root := t.TempDir()
	roots := clientResetRoots{
		config: filepath.Join(root, "config"),
		data:   filepath.Join(root, "data"),
		cache:  filepath.Join(root, "cache"),
		logs:   filepath.Join(root, "logs"),
	}
	configPath := filepath.Join(roots.config, "cli.yml")
	if err := os.MkdirAll(roots.config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("server:\n  url: https://handwritten.example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reset, firstRun, _, err := resetClientState(roots, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if reset || !firstRun {
		t.Fatalf("resetClientState() = (%t, %t), want first run without reset", reset, firstRun)
	}
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("handwritten first-run config was removed: %v", err)
	}
}

func TestClientResetVersionMatchesProjectSpecification(t *testing.T) {
	ai, err := os.ReadFile(filepath.Join("..", "..", "AI.md"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := os.ReadFile(filepath.Join("..", "..", "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	if got := titleVersion(string(ai)); got != ClientSpecVersion {
		t.Errorf("client specification version = %q, AI.md title version = %q", ClientSpecVersion, got)
	}
	if !strings.Contains(string(spec), "app_reset: true") || !strings.Contains(string(spec), "reset_cutoff: "+ClientResetCutoff) {
		t.Errorf("client reset constants do not match SPEC.md app reset section")
	}
	if !strings.Contains(string(spec), "set_by: specification") {
		t.Error("SPEC.md app reset section is missing its specification marker")
	}
}

func titleVersion(specification string) string {
	line, _, found := strings.Cut(specification, "\n")
	if !found {
		line = specification
	}
	_, version, ok := strings.Cut(line, " - ")
	if !ok {
		return ""
	}
	version = strings.TrimSpace(version)
	if separator := strings.LastIndex(version, "."); separator >= 0 {
		version = version[separator+1:]
	}
	return version
}
