package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestResetConfigFilesKeepsOnlyDatabaseConnectionSettings(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	serverPath := filepath.Join(directory, "server.yml")
	secretPath := filepath.Join(directory, "secrets.yml")
	server := "server:\n  port: 64001\n  template_version: 202601010000\ndb:\n  driver: postgres\n  host: db.example\n  pool:\n    max_open: 12\npage:\n  theme: light\n"
	secret := "db:\n  password: ${DB_PASSWORD}\n  cache:\n    password: cache-secret\nsecurity:\n  encryption_key: removed-secret\n"
	if err := os.WriteFile(serverPath, []byte(server), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretPath, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ResetConfigFiles(); err != nil {
		t.Fatal(err)
	}
	serverData, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	secretData, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	var serverDocument yaml.Node
	if err := yaml.Unmarshal(serverData, &serverDocument); err != nil {
		t.Fatal(err)
	}
	version := configNodeAt(&serverDocument, "server", "template_version")
	if strings.Contains(string(serverData), "page:") || strings.Contains(string(serverData), "encryption_key") || version == nil || version.Value != "0" {
		t.Fatalf("reset server.yml retained non-connection settings or missed marker: %s", serverData)
	}
	if !strings.Contains(string(serverData), "db.example") || !strings.Contains(string(serverData), "max_open: 12") || strings.Contains(string(serverData), "DB_PASSWORD") {
		t.Fatalf("reset server.yml connection settings = %s", serverData)
	}
	if !strings.Contains(string(secretData), "${DB_PASSWORD}") || !strings.Contains(string(secretData), "cache-secret") || strings.Contains(string(secretData), "removed-secret") {
		t.Fatalf("reset secrets.yml = %s", secretData)
	}
}

func TestResetConfigFilesWritesThroughConfigSymlinks(t *testing.T) {
	directory := t.TempDir()
	configDirectory := filepath.Join(directory, "config")
	targetDirectory := filepath.Join(directory, "targets")
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configDirectory)
	serverTarget := filepath.Join(targetDirectory, "server.yml")
	secretTarget := filepath.Join(targetDirectory, "secrets.yml")
	if err := os.WriteFile(serverTarget, []byte("server:\n  template_version: 202601010000\ndb:\n  driver: sqlite\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secretTarget, []byte("db:\n  password: keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(serverTarget, filepath.Join(configDirectory, "server.yml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretTarget, filepath.Join(configDirectory, "secrets.yml")); err != nil {
		t.Fatal(err)
	}
	if err := ResetConfigFiles(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"server.yml", "secrets.yml"} {
		info, err := os.Lstat(filepath.Join(configDirectory, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("reset replaced %s symlink", name)
		}
	}
	serverData, err := os.ReadFile(serverTarget)
	if err != nil {
		t.Fatal(err)
	}
	secretData, err := os.ReadFile(secretTarget)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(serverData, &document); err != nil {
		t.Fatal(err)
	}
	if version := configNodeAt(&document, "server", "template_version"); version == nil || version.Value != "0" {
		t.Fatalf("target server.yml template_version = %v", version)
	}
	if !strings.Contains(string(secretData), "keep-me") {
		t.Fatalf("target secrets.yml lost database secret: %s", secretData)
	}
}

func TestCompleteConfigResetRemovesOnlyTemporaryVersionMarker(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	path := filepath.Join(directory, "server.yml")
	content := "server:\n  template_version: 0\ndb:\n  driver: postgres\n  host: db.example\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CompleteConfigReset(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	if configNodeAt(&document, "server", "template_version") != nil {
		t.Fatal("completed reset retained server.template_version")
	}
	if got := configNodeAt(&document, "db", "host"); got == nil || got.Value != "db.example" {
		t.Fatalf("completed reset lost database connection settings: %s", data)
	}
}
