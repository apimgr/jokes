package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/backup"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/diskusage"
	projectpaths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/svcmgr"
)

func TestPGPPrivateExportAuditUsesValidatedOperatorActorWithoutKeyMaterial(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(path, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	if _, err := writer.Append(pgpPrivateExportAuditEvent("operator-user", "incident response")); err != nil {
		t.Fatalf("append private export audit event: %v", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(contents))), &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "security.private_key_exported" || event.Actor.Type != "operator" || event.Actor.ID != "operator-user" || event.Source != "cli" || event.Result != "success" {
		t.Fatalf("private export audit event = %+v", event)
	}
	if strings.Contains(string(contents), "private-key-material") || event.Details["ip"] != "local" || event.Details["reason"] != "incident response" {
		t.Fatalf("private export audit data is incorrect or contains key material: %s", contents)
	}
}

func TestPGPMaintenanceCommitsAndRotatesKeypair(t *testing.T) {
	root := t.TempDir()
	var err error
	store, err := database.OpenSQLite(filepath.Join(root, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "security")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := []byte(strings.Repeat("s", 32))
	configuration := &config.ServerConfig{}
	configuration.Contact.Security.Email = "security@example.test"
	first := generatePGPKey(configuration)
	if err := commitPGPKeypair(store, directory, first, secret, nil); err != nil {
		t.Fatalf("commitPGPKeypair() error = %v", err)
	}
	metadata, err := store.PGPMetadata(context.Background())
	if err != nil || metadata == nil || metadata.Fingerprint != first.Fingerprint || metadata.Revoked {
		t.Fatalf("committed key metadata = %#v, %v", metadata, err)
	}
	publicKey := readPGPPublicKey(directory)
	if fingerprint, err := pgp.Fingerprint(publicKey); err != nil || fingerprint != first.Fingerprint {
		t.Fatalf("committed public key fingerprint = %q, %v", fingerprint, err)
	}
	privatePath := filepath.Join(directory, "pgp.priv.asc.enc")
	privateCiphertext, err := os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	oldPrivate, err := pgp.DecryptPrivate(privateCiphertext, secret)
	if err != nil {
		t.Fatal(err)
	}
	second := generatePGPKey(configuration)
	if err := rotatePGPKeypair(store, directory, second, oldPrivate, secret, metadata); err != nil {
		t.Fatalf("rotatePGPKeypair() error = %v", err)
	}
	updated, err := store.PGPMetadata(context.Background())
	if err != nil || updated == nil || updated.Fingerprint != second.Fingerprint || updated.LastRotatedAt == nil {
		t.Fatalf("rotated key metadata = %#v, %v", updated, err)
	}
	rotatedPublic := readPGPPublicKey(directory)
	if fingerprint, err := pgp.Fingerprint(rotatedPublic); err != nil || fingerprint != second.Fingerprint {
		t.Fatalf("rotated public key fingerprint = %q, %v", fingerprint, err)
	}
	rotatedCiphertext, err := os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	rotatedPrivate, err := pgp.DecryptPrivate(rotatedCiphertext, secret)
	if err != nil {
		t.Fatal(err)
	}
	imported, _, err := pgp.ImportPrivate(rotatedPrivate, nil, "")
	if err != nil || imported.Fingerprint != second.Fingerprint {
		t.Fatalf("rotated private key fingerprint = %q, %v", imported.Fingerprint, err)
	}
	if _, err := os.Stat(filepath.Join(directory, "pgp.pub.asc.sig")); err != nil {
		t.Fatalf("rotated public key signature is missing: %v", err)
	}
}

func TestPGPPrivateInputBoundsAndMaintenanceHelpers(t *testing.T) {
	directory := t.TempDir()
	validPath := filepath.Join(directory, "private.asc")
	if err := os.WriteFile(validPath, []byte("private-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readPrivatePGPFile(validPath); err != nil || string(data) != "private-key" {
		t.Fatalf("readPrivatePGPFile(valid) = %q, %v", data, err)
	}
	if _, err := readPrivatePGPFile(filepath.Join(directory, "missing.asc")); err == nil {
		t.Fatal("readPrivatePGPFile accepted a missing file")
	}
	largePath := filepath.Join(directory, "large.asc")
	if err := os.WriteFile(largePath, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivatePGPFile(largePath); err == nil {
		t.Fatal("readPrivatePGPFile accepted input larger than 1 MiB")
	}
	linkPath := filepath.Join(directory, "linked.asc")
	if err := os.Symlink(validPath, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := readPrivatePGPFile(linkPath); err == nil {
		t.Fatal("readPrivatePGPFile accepted a symlink")
	}

	for _, name := range []string{"pgp.pub.asc.new", "pgp.priv.asc.enc.new", "pgp.pub.asc.sig.new"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("staged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removeStagedPGPFiles(directory)
	for _, name := range []string{"pgp.pub.asc.new", "pgp.priv.asc.enc.new", "pgp.pub.asc.sig.new"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Errorf("staged file %s remains after cleanup: %v", name, err)
		}
	}
	secret := []byte("wipe me")
	wipePGPBytes(secret)
	if string(secret) != strings.Repeat("\x00", len(secret)) {
		t.Fatal("wipePGPBytes left sensitive bytes in memory")
	}
	if value := boolConfigPointer(true); value == nil || !*value {
		t.Fatal("boolConfigPointer(true) returned an invalid pointer")
	}
	if trackingID, output := parseSecurityExportArgs([]string{"report-id"}); trackingID != "report-id" || output != "" {
		t.Fatalf("parseSecurityExportArgs(default) = %q, %q", trackingID, output)
	}
	if trackingID, output := parseSecurityExportArgs([]string{"report-id", "--output", "report.asc"}); trackingID != "report-id" || output != "report.asc" {
		t.Fatalf("parseSecurityExportArgs(output) = %q, %q", trackingID, output)
	}
}

func TestDiskAlertTransitionsAndFormatting(t *testing.T) {
	now := time.Date(2026, time.November, 26, 12, 0, 0, 0, time.UTC)
	state := map[string]time.Time{}
	volumes := []diskusage.Volume{
		{Path: "/data", UsedPercent: 90},
		{Path: "/logs", UsedPercent: 85},
		{Path: "/backups", UsedPercent: 70},
	}
	alerts, recovered := diskAlertTransitions(volumes, 85, time.Hour, now, state)
	if len(alerts) != 2 || len(recovered) != 0 {
		t.Fatalf("first disk transition = %d alerts, %v recovered", len(alerts), recovered)
	}
	state["/data"] = now
	state["/logs"] = now
	alerts, recovered = diskAlertTransitions(volumes, 85, time.Hour, now.Add(30*time.Minute), state)
	if len(alerts) != 0 || len(recovered) != 0 {
		t.Fatalf("repeat-suppressed disk transition = %d alerts, %v recovered", len(alerts), recovered)
	}
	alerts, _ = diskAlertTransitions(volumes, 85, time.Hour, now.Add(time.Hour), state)
	if len(alerts) != 2 {
		t.Fatalf("repeat interval produced %d alerts, want 2", len(alerts))
	}
	state["/data"] = now
	state["/logs"] = now
	volumes[0].UsedPercent = 80
	volumes[1].UsedPercent = 81
	alerts, recovered = diskAlertTransitions(volumes, 85, time.Hour, now.Add(2*time.Hour), state)
	if len(alerts) != 0 || len(recovered) != 1 || recovered[0] != "/data" {
		t.Fatalf("recovery transition = %d alerts, %v recovered", len(alerts), recovered)
	}
	if _, exists := state["/data"]; exists {
		t.Fatal("recovered volume remained in alert state")
	}
	if err := checkDiskSpace(nil); err == nil {
		t.Fatal("checkDiskSpace accepted nil configuration")
	}
	if err := checkDiskSpace(&config.ServerConfig{}); err != nil {
		t.Fatalf("disabled disk check returned an error: %v", err)
	}
	if err := sendDiskAlerts(nil, nil, 85); err != nil {
		t.Fatalf("sendDiskAlerts(empty) error = %v", err)
	}
	for _, test := range []struct {
		value int64
		want  string
	}{
		{value: -1, want: "0 bytes"},
		{value: 5, want: "5 bytes"},
		{value: 1536, want: "1.5 kilobytes"},
		{value: 3 << 20, want: "3 megabytes"},
	} {
		if got := formatDiskBytes(test.value); got != test.want {
			t.Errorf("formatDiskBytes(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestScheduledBackupCreatesFullAndHourlySnapshots(t *testing.T) {
	previousCapacity, previousAvailable := backupVolumeCapacity, backupVolumeAvailable
	backupVolumeCapacity = func(string) (int64, error) { return 1_000_000, nil }
	backupVolumeAvailable = func(string) (int64, error) { return 900_000, nil }
	t.Cleanup(func() {
		backupVolumeCapacity, backupVolumeAvailable = previousCapacity, previousAvailable
	})
	t.Setenv("TMPDIR", "")
	accessibleTempRoot := os.TempDir()
	t.Setenv("TMPDIR", accessibleTempRoot)
	organizationTempRoot := filepath.Join(accessibleTempRoot, projectpaths.GetInternalOrg())
	if err := os.MkdirAll(organizationTempRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp(organizationTempRoot, projectpaths.GetInternalName()+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove scheduled-backup fixture: %v", err)
		}
	})
	configDir := filepath.Join(root, "config")
	dataDir := filepath.Join(root, "data")
	backupDir := filepath.Join(root, "backups")
	logDir := filepath.Join(root, "logs")
	tempDir := filepath.Join(root, "tmp")
	for _, directory := range []string{configDir, dataDir, backupDir, logDir, tempDir} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if uid, gid, identityErr := svcmgr.RuntimeIdentity(); identityErr == nil {
		if err := os.Chown(root, int(uid), int(gid)); err != nil {
			t.Fatalf("set backup fixture root ownership: %v", err)
		}
		if err := os.Chown(backupDir, int(uid), int(gid)); err != nil {
			t.Fatalf("set backup fixture service ownership: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(dataDir, "server.db")
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureSchema(context.Background()); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("BACKUP_DIR", backupDir)
	t.Setenv("LOG_DIR", logDir)
	t.Setenv("TMPDIR", tempDir)
	previousName := ProjectName
	ProjectName = "jokes"
	t.Cleanup(func() { ProjectName = previousName })
	previousConfig := runtimeConfig.Swap(&config.ServerConfig{})
	configuration := &config.ServerConfig{}
	configuration.Server.Database.Driver = "sqlite"
	configuration.Server.Database.URL = databasePath
	configuration.Server.Backup.Retention.MaxBackups = 5
	runtimeConfig.Store(configuration)
	t.Cleanup(func() { runtimeConfig.Store(previousConfig) })
	baseName := "jokes_backup_" + time.Now().UTC().Add(-24*time.Hour).Format("2006-01-02_150405") + ".tar.gz"
	basePath := filepath.Join(backupDir, baseName)
	if _, err := backup.CreateSnapshot(basePath, backup.BackupOptions{
		ConfigDir: configDir, DataDir: dataDir, DatabasePath: databasePath, AppVersion: "test",
	}, time.Now().UTC().Add(-24*time.Hour)); err != nil {
		t.Fatalf("create prior full backup: %v", err)
	}

	if err := createScheduledFullBackup(store); err != nil {
		t.Fatalf("createScheduledFullBackup() error = %v", err)
	}
	if err := createScheduledFullBackup(store); err != nil {
		t.Fatalf("idempotent createScheduledFullBackup() error = %v", err)
	}
	if err := createScheduledHourlyBackup(store); err != nil {
		t.Fatalf("createScheduledHourlyBackup() error = %v", err)
	}
	for _, name := range []string{"jokes-daily.tar.gz", "jokes-hourly.tar.gz"} {
		if _, err := os.Stat(filepath.Join(backupDir, name)); err != nil {
			t.Errorf("scheduled backup %s is missing: %v", name, err)
		}
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	foundFull := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "jokes_backup_") && strings.HasSuffix(entry.Name(), ".tar.gz") {
			foundFull = true
		}
	}
	if !foundFull {
		t.Fatal("scheduled full backup is missing")
	}
}

func TestDoBackupTestVerifiesSnapshotWithoutPGP(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "jokes_backup_test.tar.gz")
	databasePath := filepath.Join(root, "server.db")
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if _, err := backup.CreateSnapshot(archive, backup.BackupOptions{ConfigDir: configDir, DatabasePath: databasePath, SourceDriver: "sqlite", AppVersion: "test"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", filepath.Join(root, "tmp"))
	previousName := ProjectName
	ProjectName = "jokes"
	t.Cleanup(func() { ProjectName = previousName })
	doBackupTest(archive)
}
