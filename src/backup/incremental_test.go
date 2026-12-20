package backup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSnapshotManifestFromBaseCarriesMetadataAndHash(t *testing.T) {
	data := []byte("encrypted archive bytes")
	wantHash := sha256.Sum256(data)
	created := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)
	manifest := Manifest{Version: "1", CreatedAt: created, CreatedBy: "jokes", AppVersion: "1.2.3", Contents: []string{"server.yml"}, Encrypted: true, EncryptionMethod: "AES-256-GCM", Checksum: "checksum"}
	got := snapshotManifestFromBase(manifest, data)
	if got.Version != manifest.Version || !got.CreatedAt.Equal(created) || got.CreatedBy != manifest.CreatedBy || got.AppVersion != manifest.AppVersion {
		t.Fatalf("snapshot manifest metadata = %+v", got)
	}
	if got.Type != "full" || !got.SnapshotAt.Equal(created) || got.SHA256 != hex.EncodeToString(wantHash[:]) || !got.Encrypted || got.EncryptionMethod != manifest.EncryptionMethod {
		t.Fatalf("snapshot manifest content = %+v", got)
	}
}

func TestCreateAndRestoreCumulativeIncremental(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(filepath.Join(configDir, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeBackupFixture(t, filepath.Join(configDir, "server.yml"), "server: one\n")
	writeBackupFixture(t, filepath.Join(configDir, "server.d", "old.yml"), "old: true\n")
	dataDir := filepath.Join(root, "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeBackupFixture(t, filepath.Join(dataDir, "keep.txt"), "before\n")
	options := Options{ConfigDir: configDir, DataDir: dataDir, IncludeData: true, Password: "correct horse"}
	basePath := filepath.Join(root, "jokes_backup_2026-11-25.tar.gz.enc")
	if _, err := CreateSnapshot(basePath, options, time.Date(2026, 11, 25, 7, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	baseBytes, err := os.ReadFile(basePath)
	if err != nil {
		t.Fatal(err)
	}
	if matches, err := PasswordMatches(baseBytes, options.Password); err != nil || !matches {
		t.Fatalf("PasswordMatches(correct) = %t, %v", matches, err)
	}
	if matches, err := PasswordMatches(baseBytes, "different password"); err != nil || matches {
		t.Fatalf("PasswordMatches(changed) = %t, %v; want false, nil", matches, err)
	}
	writeBackupFixture(t, filepath.Join(configDir, "server.yml"), "server: two\n")
	if err := os.Remove(filepath.Join(configDir, "server.d", "old.yml")); err != nil {
		t.Fatal(err)
	}
	writeBackupFixture(t, filepath.Join(dataDir, "keep.txt"), "after\n")
	writeBackupFixture(t, filepath.Join(dataDir, "new.txt"), "new\n")
	incrementalPath := filepath.Join(root, "jokes-daily.tar.gz.enc")
	manifest, err := CreateIncremental(incrementalPath, basePath, options, time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	baseManifest, err := InspectSnapshot(basePath, RestoreOptions{Password: options.Password})
	if err != nil {
		t.Fatal(err)
	}
	if manifest.BaseSHA256 != baseManifest.SHA256 {
		t.Fatalf("incremental base_sha256 = %q, want base manifest sha256 %q", manifest.BaseSHA256, baseManifest.SHA256)
	}
	if manifest.Type != "incremental" || manifest.BaseBackup != filepath.Base(basePath) || len(manifest.Deleted) != 1 || manifest.Deleted[0] != "server.d/old.yml" {
		t.Fatalf("incremental manifest = %+v", manifest)
	}
	archive, err := os.ReadFile(incrementalPath)
	if err != nil {
		t.Fatal(err)
	}
	baseNameOffset := 5 + 16 + 12 + 12 + 8
	baseNameLength := int(archive[baseNameOffset])<<8 | int(archive[baseNameOffset+1])
	if got := string(archive[baseNameOffset+2 : baseNameOffset+2+baseNameLength]); got != filepath.Base(basePath) {
		t.Fatalf("cleartext base_backup = %q, want %q", got, filepath.Base(basePath))
	}
	plain, _, err := decryptArchive(archive, options.Password)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := readArchive(plain, normalizedLimits(Limits{}))
	if err != nil {
		t.Fatal(err)
	}
	var archived SnapshotManifest
	for _, entry := range entries {
		if entry.name == manifestName {
			if err := json.Unmarshal(entry.data, &archived); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(archived.Files) != 3 {
		t.Fatalf("incremental file inventory has %d paths, want 3", len(archived.Files))
	}
	if _, ok := findEntry(entries, "server.yml"); !ok {
		t.Error("changed server.yml missing from incremental payload")
	}
	if _, ok := findEntry(entries, "data/new.txt"); !ok {
		t.Error("new data file missing from incremental payload")
	}
	if _, ok := findEntry(entries, "server.d/old.yml"); ok {
		t.Error("deleted file unexpectedly included in incremental payload")
	}

	restored := filepath.Join(root, "restored")
	if _, err := RestoreSnapshot(incrementalPath, restored, RestoreOptions{Password: options.Password}); err != nil {
		t.Fatal(err)
	}
	for filename, want := range map[string]string{
		"server.yml":    "server: two\n",
		"data/keep.txt": "after\n",
		"data/new.txt":  "new\n",
	} {
		got, err := os.ReadFile(filepath.Join(restored, filepath.FromSlash(filename)))
		if err != nil || string(got) != want {
			t.Errorf("restored %s = %q, err=%v; want %q", filename, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(restored, "server.d", "old.yml")); !os.IsNotExist(err) {
		t.Errorf("deleted file remains after restore: err=%v", err)
	}
}

func TestRestoreIncrementalRejectsCorruptBase(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeBackupFixture(t, filepath.Join(configDir, "server.yml"), "server: one\n")
	options := Options{ConfigDir: configDir}
	basePath := filepath.Join(root, "base.tar.gz")
	if _, err := CreateSnapshot(basePath, options, time.Now()); err != nil {
		t.Fatal(err)
	}
	incrementalPath := filepath.Join(root, "daily.tar.gz")
	if _, err := CreateIncremental(incrementalPath, basePath, options, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(basePath, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(root, "restored")
	if _, err := RestoreSnapshot(incrementalPath, destination, RestoreOptions{}); err == nil {
		t.Fatal("RestoreSnapshot() succeeded with a corrupt base")
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed restore published destination: %v", err)
	}
}

func TestCreateDailyAndFullUsesOneSnapshotInstant(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeBackupFixture(t, filepath.Join(configDir, "server.yml"), "server: current\n")
	options := Options{ConfigDir: configDir, Password: "password"}
	basePath := filepath.Join(root, "jokes_backup_2026-11-25.tar.gz.enc")
	if _, err := CreateSnapshot(basePath, options, time.Date(2026, 11, 25, 2, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	dailyPath := filepath.Join(root, "jokes-daily.tar.gz.enc")
	fullPath := filepath.Join(root, "jokes_backup_2026-11-26.tar.gz.enc")
	t0 := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)
	full, incremental, err := CreateDailyAndFull(dailyPath, fullPath, basePath, options, t0)
	if err != nil {
		t.Fatal(err)
	}
	if incremental == nil || !full.SnapshotAt.Equal(t0) || !incremental.SnapshotAt.Equal(t0) {
		t.Fatalf("paired snapshots = full(%v), incremental(%v); want both at %v", full.SnapshotAt, incremental, t0)
	}
	fullRead, err := InspectSnapshot(fullPath, RestoreOptions{Password: options.Password})
	if err != nil {
		t.Fatal(err)
	}
	incrementalRead, err := InspectSnapshot(dailyPath, RestoreOptions{Password: options.Password})
	if err != nil {
		t.Fatal(err)
	}
	if !fullRead.SnapshotAt.Equal(incrementalRead.SnapshotAt) {
		t.Fatalf("archive snapshot times differ: full=%s daily=%s", fullRead.SnapshotAt, incrementalRead.SnapshotAt)
	}
}

func writeBackupFixture(t *testing.T, filename, contents string) {
	t.Helper()
	if err := os.WriteFile(filename, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}
