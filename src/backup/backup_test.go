package backup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestBackupIgnoresLegacyDropInDirectory(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(filepath.Join(configDir, "yaml.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server:\n  port: 64001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "yaml.d", "operator.yml"), []byte("web:\n  theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "backup.tar.gz")
	manifest, err := Create(archivePath, BackupOptions{ConfigDir: configDir, AppVersion: "test"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configDir, "yaml.d", "operator.yml")); err != nil {
		t.Fatalf("legacy drop-in directory was changed: %v", err)
	}
	for _, name := range manifest.Contents {
		if name == "server.d/operator.yml" || name == "yaml.d/operator.yml" {
			t.Fatalf("backup included unsupported legacy drop-in %q", name)
		}
	}
}

func TestBuildAndRestorePortableArchive(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(filepath.Join(configDir, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(configDir, "security"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server:\n  port: 64001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "secrets.yml"), []byte("server:\n  operator_token: operator-token\ndb:\n  token: keep-this-secret\nbackup:\n  encryption:\n    password: enc:v1:encrypted-backup-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.d", "server.yml"), []byte("web:\n  theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "security", "pgp.pub.asc"), []byte("public key"), 0o600); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(root, "server.db")
	if err := os.WriteFile(databasePath, []byte("sqlite snapshot"), 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "assets", "logo.svg"), []byte("<svg></svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "jokes.json"), []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}

	archivePath := filepath.Join(root, "backup.tar.gz")
	manifest, err := Create(archivePath, BackupOptions{
		ConfigDir: configDir, DataDir: dataDir, DatabasePath: databasePath,
		AppSecrets:  map[string]string{"installation_secret": "secret", "installation_secret_previous_until": "2026-12-01T00:00:00Z"},
		IncludeData: true, AppVersion: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"server.yml", "server.d/server.yml", "security/pgp.pub.asc", "server.db", "app_secrets.json", "assets/logo.svg", "data/jokes.json"} {
		found := false
		for _, item := range manifest.Contents {
			if item == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("manifest contents missing %q: %v", name, manifest.Contents)
		}
	}
	verified, err := VerifyBytes(mustRead(t, archivePath), RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if verified.SHA256 != manifest.SHA256 {
		t.Fatalf("verified sha256 = %q, want %q", verified.SHA256, manifest.SHA256)
	}
	if verified.SHA256 == "" || verified.SHA256 != manifest.SHA256 || strings.HasPrefix(verified.SHA256, "sha256:") {
		t.Fatalf("canonical manifest sha256 = %q, want unprefixed %q", verified.SHA256, manifest.SHA256)
	}
	if manifest.Type != "full" || manifest.SnapshotAt.IsZero() || len(manifest.Files) != len(manifest.Contents) {
		t.Fatalf("full backup manifest lacks snapshot metadata: %+v", manifest)
	}
	restoreDir := filepath.Join(root, "restored")
	if _, err := Restore(archivePath, restoreDir, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	secretInfo, err := os.Stat(filepath.Join(restoreDir, "app_secrets.json"))
	if err != nil || secretInfo.Mode().Perm() != 0o600 {
		t.Fatalf("restored app_secrets.json mode = %v, err=%v; want 0600", secretInfo, err)
	}
	secretsData := mustRead(t, filepath.Join(restoreDir, "secrets.yml"))
	var secretsDoc yaml.Node
	if err := yaml.Unmarshal(secretsData, &secretsDoc); err != nil {
		t.Fatalf("decode restored secrets.yml: %v", err)
	}
	rootNode := documentRoot(&secretsDoc)
	if token := yamlMapValue(yamlMapValue(rootNode, "server"), "operator_token"); token != nil && token.Value != "" {
		t.Fatal("backup archive retained the operator token")
	}
	password := yamlMapValue(yamlMapValue(yamlMapValue(rootNode, "backup"), "encryption"), "password")
	if password != nil && password.Value != "" {
		t.Fatal("backup archive retained a scheduled-backup password")
	}
	if got, err := os.ReadFile(filepath.Join(restoreDir, "server.yml")); err != nil {
		t.Fatalf("read restored config: %v", err)
	} else {
		var restored struct {
			Server struct {
				Port int `yaml:"port"`
			} `yaml:"server"`
		}
		if err := yaml.Unmarshal(got, &restored); err != nil || restored.Server.Port != 64001 {
			t.Fatalf("restored config = %q, err=%v", got, err)
		}
	}
	secretsYAML, err := os.ReadFile(filepath.Join(restoreDir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secretsYAML), "operator-token") || strings.Contains(string(secretsYAML), "backup-password") || !strings.Contains(string(secretsYAML), "keep-this-secret") {
		t.Fatalf("restored secrets were not redacted correctly: %s", secretsYAML)
	}
}

func TestRemoteDatabaseBackupUsesCanonicalDriverAndOmitsLocalCache(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(root, "cache.db")
	if err := os.WriteFile(cachePath, []byte("derived cache must not be backed up"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, manifest, err := Build(BackupOptions{ConfigDir: configDir, DatabasePath: cachePath, SourceDriver: "mariadb", AppVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SourceDriver != "mysql" {
		t.Fatalf("source_driver = %q, want mysql", manifest.SourceDriver)
	}
	for _, name := range manifest.Contents {
		if name == "server.db" {
			t.Fatal("remote database backup included local cache.db as server.db")
		}
	}
	verified, err := VerifyBytes(archive, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if verified.SourceDriver != "mysql" {
		t.Fatalf("verified source_driver = %q, want mysql", verified.SourceDriver)
	}
}

func TestEncryptedBackupRequiresCorrectPassword(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, manifest, err := Build(BackupOptions{ConfigDir: configDir, Password: "long test password", AppVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Encrypted {
		t.Fatal("manifest does not identify encrypted archive")
	}
	encryptedPath := filepath.Join(root, "backup.tar.gz.enc")
	if err := os.WriteFile(encryptedPath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	if encrypted, err := IsEncryptedFile(encryptedPath); err != nil || !encrypted {
		t.Fatalf("IsEncryptedFile(encrypted) = %t, error = %v", encrypted, err)
	}
	if _, err := VerifyBytes(archive, RestoreOptions{Password: "wrong password"}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "password") {
		t.Fatalf("VerifyBytes with wrong password error = %v", err)
	}
	if _, err := VerifyBytes(archive, RestoreOptions{Password: "long test password"}); err != nil {
		t.Fatalf("VerifyBytes with correct password: %v", err)
	}
}

func TestEncryptedBaseBackupLegacyAndInvalidHeaders(t *testing.T) {
	if name, found, err := EncryptedBaseBackup([]byte("legacy backup")); err != nil || found || name != "" {
		t.Fatalf("legacy EncryptedBaseBackup() = %q, %t, %v", name, found, err)
	}
	configDir := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, _, err := Build(BackupOptions{ConfigDir: configDir, Password: "long test password", AppVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if name, found, err := EncryptedBaseBackup(archive); err != nil || !found || name != "" {
		t.Fatalf("full archive EncryptedBaseBackup() = %q, %t, %v", name, found, err)
	}
	if len(archive) < 55+16 || string(archive[:5]) != archiveMagic {
		t.Fatalf("encrypted archive header is not the canonical 55-byte header")
	}
	if memory, iterations, parallelism := archive[21:25], archive[25:29], archive[29:33]; string(memory) != "\x00\x01\x00\x00" || string(iterations) != "\x00\x00\x00\x03" || string(parallelism) != "\x00\x00\x00\x04" {
		t.Fatalf("Argon2 header values = %x/%x/%x", memory, iterations, parallelism)
	}
	if len(archive[45:53]) != 8 || !lowerHex(archive[45:53]) || string(archive[53:55]) != "\x00\x00" {
		t.Fatalf("key_id/base_len do not match canonical encoding: key_id=%q base_len=%s", archive[45:53], strconv.Quote(string(archive[53:55])))
	}
	for _, mutation := range []struct {
		name string
	}{
		{name: "memory below minimum"},
		{name: "memory above maximum"},
		{name: "iteration below minimum"},
		{name: "iteration above maximum"},
		{name: "parallelism below minimum"},
		{name: "parallelism above maximum"},
		{name: "base length over limit"},
	} {
		invalid := append([]byte(nil), archive...)
		switch mutation.name {
		case "memory above maximum":
			invalid[21], invalid[22], invalid[23], invalid[24] = 0, 1, 0, 1
		case "iteration below minimum":
			invalid[25], invalid[26], invalid[27], invalid[28] = 0, 0, 0, 0
		case "iteration above maximum":
			invalid[25], invalid[26], invalid[27], invalid[28] = 0, 0, 0, 4
		case "parallelism below minimum":
			invalid[29], invalid[30], invalid[31], invalid[32] = 0, 0, 0, 0
		case "parallelism above maximum":
			invalid[29], invalid[30], invalid[31], invalid[32] = 0, 0, 0, 5
		case "memory below minimum":
			invalid[21], invalid[22], invalid[23], invalid[24] = 0, 0, 31, 255
		case "base length over limit":
			invalid[53], invalid[54] = 1, 0
		}
		if _, err := parseArchiveHeader(invalid); err == nil {
			t.Errorf("parseArchiveHeader accepted %s", mutation.name)
		}
	}
}

func TestVerifyBytesRejectsLegacyChecksumManifest(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive, _, err := Build(BackupOptions{ConfigDir: configDir, AppVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(archive, normalizedLimits(Limits{}))
	if err != nil {
		t.Fatal(err)
	}
	for index := range entries {
		if entries[index].name != manifestName {
			continue
		}
		var manifest map[string]any
		if err := json.Unmarshal(entries[index].data, &manifest); err != nil {
			t.Fatal(err)
		}
		manifest["checksum"] = manifest["sha256"]
		delete(manifest, "sha256")
		entries[index].data, err = json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
	}
	legacyArchive, err := writeTarGzip(entries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBytes(legacyArchive, RestoreOptions{}); err == nil {
		t.Fatal("legacy checksum manifest was accepted")
	}
}

func TestBackupEnforcesCompliancePasswordAndNeverOverwrites(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := BackupOptions{ConfigDir: configDir, ComplianceMode: true}
	if _, _, err := Build(options); err == nil {
		t.Fatal("compliance backup without a password unexpectedly succeeded")
	}
	options.ComplianceMode = false
	destination := filepath.Join(root, "backup.tar.gz")
	if err := os.WriteFile(destination, []byte("keep existing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(destination, options); err == nil {
		t.Fatal("Create unexpectedly replaced an existing backup")
	}
	if got, err := os.ReadFile(destination); err != nil || string(got) != "keep existing" {
		t.Fatalf("existing backup content = %q, err=%v", got, err)
	}
}

func TestRestoreLimitsUseRestoreDefaults(t *testing.T) {
	limits := normalizedRestoreLimits(Limits{})
	if limits.MaxArchiveSize != 20<<30 || limits.MaxExpandedSize != 50<<30 || limits.MaxFiles != 1_000_000 || limits.MaxPathLength != 4096 || limits.MaxFileSize >= 0 || limits.MaxRatio >= 0 {
		t.Fatalf("normalized restore limits = %+v", limits)
	}
	importLimits := normalizedLimits(Limits{})
	if importLimits.MaxArchiveSize != defaultMaxArchive || importLimits.MaxExpandedSize != defaultMaxExpanded || importLimits.MaxFiles != defaultMaxFiles || importLimits.MaxFileSize != defaultMaxFileSize || importLimits.MaxRatio != defaultMaxRatio {
		t.Fatalf("normalized import limits = %+v", importLimits)
	}
}

func mustRead(t *testing.T, filename string) []byte {
	t.Helper()
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
