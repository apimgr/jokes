package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallRestoresFilesAndRewritesExternalTLSPaths(t *testing.T) {
	root := t.TempDir()
	configSource := filepath.Join(root, "source-config")
	if err := os.MkdirAll(configSource, 0o700); err != nil {
		t.Fatal(err)
	}
	serverYAML := "server:\n  ssl:\n    cert: /etc/letsencrypt/live/example/cert.pem\n    key: /etc/letsencrypt/live/example/key.pem\n"
	if err := os.WriteFile(filepath.Join(configSource, "server.yml"), []byte(serverYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	databaseSource := filepath.Join(root, "source.db")
	if err := os.WriteFile(databaseSource, []byte("restored database"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataSource := filepath.Join(root, "source-data")
	if err := os.MkdirAll(filepath.Join(dataSource, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataSource, "assets", "logo.svg"), []byte("<svg>logo</svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	certificate := filepath.Join(root, "cert.pem")
	privateKey := filepath.Join(root, "key.pem")
	if err := os.WriteFile(certificate, []byte("certificate"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privateKey, []byte("private key"), 0o600); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "backup.tar.gz")
	if _, err := Create(archivePath, BackupOptions{
		ConfigDir: configSource, DataDir: dataSource, DatabasePath: databaseSource,
		ExtraFiles: []string{certificate, privateKey}, AppVersion: "test",
	}); err != nil {
		t.Fatal(err)
	}
	if encrypted, err := IsEncryptedFile(archivePath); err != nil || encrypted {
		t.Fatalf("IsEncryptedFile(plain) = %t, error = %v", encrypted, err)
	}
	extracted := filepath.Join(root, "extracted")
	if _, err := Restore(archivePath, extracted, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	configTarget := filepath.Join(root, "target-config")
	if err := os.MkdirAll(configTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configTarget, "server.yml"), []byte("old config"), 0o600); err != nil {
		t.Fatal(err)
	}
	databaseTarget := filepath.Join(root, "target.db")
	if err := os.WriteFile(databaseTarget, []byte("old database"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataTarget := filepath.Join(root, "target-data")
	if err := Install(extracted, InstallOptions{ConfigDir: configTarget, DataDir: dataTarget, DatabasePath: databaseTarget}); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	data, err := os.ReadFile(filepath.Join(configTarget, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "/etc/letsencrypt") || !strings.Contains(string(data), filepath.Join(configTarget, "ssl", "cert.pem")) || !strings.Contains(string(data), filepath.Join(configTarget, "ssl", "key.pem")) {
		t.Fatalf("restored server.yml TLS paths = %s", data)
	}
	for name, want := range map[string]string{
		filepath.Join(configTarget, "ssl", "cert.pem"):  "certificate",
		filepath.Join(configTarget, "ssl", "key.pem"):   "private key",
		filepath.Join(dataTarget, "assets", "logo.svg"): "<svg>logo</svg>",
		databaseTarget: "restored database",
	} {
		got, err := os.ReadFile(name)
		if err != nil || string(got) != want {
			t.Errorf("restored %s = %q, error = %v; want %q", filepath.Base(name), got, err, want)
		}
	}
	keyInfo, err := os.Stat(filepath.Join(configTarget, "ssl", "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if keyInfo.Mode().Perm() != 0o600 {
		t.Errorf("restored TLS key permissions = %o, want 600", keyInfo.Mode().Perm())
	}
}
