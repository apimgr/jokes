package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

func TestAutomaticSecretLifecycleLeavesCookieRotationToScheduledTask(t *testing.T) {
	t.Cleanup(func() {
		server.SetCookieSigningKeys(nil, nil, time.Time{})
		server.SetCSRFTokenSecret(nil)
	})
	store := openSecretRotationTestStore(t)
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	beforeCookie, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		t.Fatal(err)
	}
	beforeCSRF, err := store.Secret(ctx, "csrf_token_secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE app_secrets SET updated_at=? WHERE name='cookie_signing_key'`, time.Now().UTC().Add(-91*24*time.Hour).Format(time.RFC3339Nano))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := maintainAutomaticSecretLifecycle(ctx, store, true); err != nil {
		t.Fatalf("maintain automatic secret lifecycle: %v", err)
	}
	afterCookie, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil || afterCookie != beforeCookie {
		t.Fatalf("cookie key after ordinary lifecycle = %q, %v; want no rotation", afterCookie, err)
	}
	if err := rotateScheduledCookieSigningKey(ctx, store); err != nil {
		t.Fatalf("scheduled cookie key rotation: %v", err)
	}
	afterCookie, err = store.Secret(ctx, "cookie_signing_key")
	if err != nil || afterCookie == beforeCookie {
		t.Fatalf("cookie key after scheduled rotation = %q, %v", afterCookie, err)
	}
	previousCookie, exists, err := store.OptionalSecret(ctx, "cookie_signing_key_previous")
	if err != nil || !exists || previousCookie != beforeCookie {
		t.Fatalf("previous cookie key = %q, %v, %v", previousCookie, exists, err)
	}
	afterCSRF, err := store.Secret(ctx, "csrf_token_secret")
	if err != nil || afterCSRF == beforeCSRF {
		t.Fatalf("CSRF key after forced rotation = %q, %v", afterCSRF, err)
	}
}

func TestPrepareDatabaseRuntimeUsesCompletedRemoteMirrorWithoutRotation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote, err := database.OpenSQLite(filepath.Join(root, "primary.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remote.Close() })
	if err := remote.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := remote.EnsurePGPSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := remote.MarkRemoteFallback("postgres"); err != nil {
		t.Fatal(err)
	}
	key := bytes.Repeat([]byte{0x37}, 32)
	keyText := base64.StdEncoding.EncodeToString(key)
	if err := remote.SetSecret(ctx, "security.encryption_key", keyText); err != nil {
		t.Fatal(err)
	}
	readCache, err := database.OpenReadCache(filepath.Join(root, "mirror.db"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readCache.Close() })
	if err := readCache.SetSecretEncryptionKey(key); err != nil {
		t.Fatal(err)
	}
	if err := readCache.SyncFrom(ctx, remote); err != nil {
		t.Fatal(err)
	}
	if err := readCache.SetMode(ctx, "degraded"); err != nil {
		t.Fatal(err)
	}
	fallback, err := readCache.OpenFallbackStore(database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fallback.Close() })
	if err := fallback.MarkRemoteFallback("postgres"); err != nil {
		t.Fatal(err)
	}
	fallback.ConfigureReadCache(readCache)
	stable := database.NewUnavailableStore()
	stable.ConfigureReadCache(readCache)
	configuration := &config.ServerConfig{}
	configuration.Server.Security.EncryptionKey = keyText
	prepared, err := prepareDatabaseRuntime(ctx, fallback, stable, configuration, false, "test")
	if err != nil {
		t.Fatalf("prepare runtime from complete mirror: %v", err)
	}
	prepared.wipeSecrets()
	if count, err := readCache.JournalCount(ctx); err != nil || count != 0 {
		t.Fatalf("startup created mirror journal entries: %d, %v", count, err)
	}
}

func TestSecurityReportRowsReencryptFromPreviousKey(t *testing.T) {
	store := openSecretRotationTestStore(t)
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	current := bytes.Repeat([]byte{0x31}, 32)
	previous := bytes.Repeat([]byte{0x42}, 32)
	bodyCiphertext, err := encryptRotationValue(previous, []byte("report body"))
	if err != nil {
		t.Fatal(err)
	}
	contactCiphertext, err := encryptRotationValue(previous, []byte("report contact"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO security_reports(tracking_id,id_window,severity,component,body_enc,body_alg,contact_enc,token_hash) VALUES(?,?,?,?,?,?,?,?)`, "sec_rotation_test", 1, "high", "test", bodyCiphertext, "aes-256-gcm", contactCiphertext, "hash")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := reencryptSecurityRows(ctx, store, current, previous); err != nil {
		t.Fatalf("reencrypt security report rows: %v", err)
	}
	var body, contact []byte
	if err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT body_enc,contact_enc FROM security_reports WHERE tracking_id=?`, "sec_rotation_test").Scan(&body, &contact)
	}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		data []byte
		want string
	}{{"body", body, "report body"}, {"contact", contact, "report contact"}} {
		plain, usedPrevious, err := decryptRotationValue(current, nil, test.data)
		if err != nil || usedPrevious || string(plain) != test.want {
			t.Errorf("%s after re-encryption = %q, usedPrevious=%t, err=%v", test.name, plain, usedPrevious, err)
		}
	}
}

func TestRecoverEncryptionAndInstallationSecrets(t *testing.T) {
	t.Cleanup(func() {
		server.SetSecurityInstallationSecret(nil)
		server.SetPreviousInstallationSecret(nil, time.Time{})
		server.SetContactSecret(nil)
		server.SetSecurityReportStorage(nil, nil)
		server.SetPreviousSecurityReportKey(nil, time.Time{})
	})
	store := openSecretRotationTestStore(t)
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	current := bytes.Repeat([]byte{0x53}, 32)
	previous := bytes.Repeat([]byte{0x64}, 32)
	configuration := &config.ServerConfig{}
	configuration.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(current)
	configuration.Server.Tokens.MaxLinked = 25
	if err := store.SetSecret(ctx, "encryption_key_previous", base64.RawStdEncoding.EncodeToString(mustSealRotationKey(t, current, previous))); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	if err := store.SetSecret(ctx, "encryption_key_previous_until", deadline); err != nil {
		t.Fatal(err)
	}
	if err := recoverSecretRotations(ctx, store, configuration); err != nil {
		t.Fatalf("recover active encryption key grace: %v", err)
	}
	if _, exists, err := store.OptionalSecret(ctx, "encryption_key_rotation_pending"); err != nil || exists {
		t.Fatalf("pending marker after recovery = %t, %v", exists, err)
	}
	if key, until, err := loadPreviousEncryptionKey(ctx, store, current); err != nil || len(key) != 32 || !time.Now().Before(until) {
		t.Fatalf("load previous encryption key = %d bytes until %s, %v", len(key), until, err)
	}
	if _, until, err := loadPreviousEncryptionKey(ctx, store, current); err != nil || !time.Now().Before(until) {
		t.Fatalf("repeated previous-key load = %s, %v", until, err)
	}
	if err := store.SetSecret(ctx, "encryption_key_previous_until", time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if key, _, err := loadPreviousEncryptionKey(ctx, store, current); err != nil || len(key) != 0 {
		t.Fatalf("expired previous encryption key = %d bytes, %v", len(key), err)
	}

	configDirectory := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configDirectory)
	oldInstallation := bytes.Repeat([]byte{0x75}, 32)
	newInstallation := bytes.Repeat([]byte{0x86}, 32)
	if err := store.RotateInstallationSecret(ctx, base64.StdEncoding.EncodeToString(oldInstallation), base64.StdEncoding.EncodeToString(newInstallation), time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := recoverInstallationSecret(ctx, store); err != nil {
		t.Fatalf("recover installation secret: %v", err)
	}
}

func TestParsePendingEncryptionKeySupportsFractionalLegacyAndCurrentMarkers(t *testing.T) {
	key := bytes.Repeat([]byte{0x27}, 32)
	sealed := mustSealRotationKey(t, key, bytes.Repeat([]byte{0x38}, 32))
	payload := base64.RawStdEncoding.EncodeToString(sealed)
	stamp := "2026-11-27T12:34:56.123456789Z"
	for _, delimiter := range []string{"|", "."} {
		gotAt, gotPayload, err := parsePendingEncryptionKey(stamp + delimiter + payload)
		if err != nil {
			t.Fatalf("parse %q marker: %v", delimiter, err)
		}
		if gotAt.Format(time.RFC3339Nano) != stamp || !bytes.Equal(gotPayload, sealed) {
			t.Errorf("parse %q marker = %s, %x; want %s, %x", delimiter, gotAt.Format(time.RFC3339Nano), gotPayload, stamp, sealed)
		}
	}
	for _, malformed := range []string{"", "not-a-time|" + payload, stamp + "|not-base64!"} {
		if _, _, err := parsePendingEncryptionKey(malformed); err == nil {
			t.Errorf("malformed pending marker %q was accepted", malformed)
		}
	}
}

func TestRefreshRuntimeSecretKeysMigratesAndReloadsExternalRotation(t *testing.T) {
	server.SetSecurityReportStorage(nil, nil)
	server.SetPreviousSecurityReportKey(nil, time.Time{})
	t.Cleanup(func() {
		server.SetSecurityReportStorage(nil, nil)
		server.SetPreviousSecurityReportKey(nil, time.Time{})
		server.SetSecurityInstallationSecret(nil)
		server.SetPreviousInstallationSecret(nil, time.Time{})
		server.SetContactSecret(nil)
	})
	configDirectory := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configDirectory)
	configuration, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load initial configuration: %v", err)
	}
	oldKey, err := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
	if err != nil || len(oldKey) != 32 {
		t.Fatalf("initial encryption key length = %d, err=%v", len(oldKey), err)
	}
	store := openSecretRotationTestStore(t)
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	manager, err := token.NewManager(store, oldKey, 10)
	if err != nil {
		t.Fatal(err)
	}
	owner, primary, record, err := manager.Issue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	newKey := bytes.Repeat([]byte{0xA7}, 32)
	encodedNewKey := base64.StdEncoding.EncodeToString(newKey)
	if err := config.PersistEncryptionKeySecret(encodedNewKey, configuration.Server.Security.EncryptionKeyVersion+1); err != nil {
		t.Fatalf("persist external rotation: %v", err)
	}
	deadline := time.Now().UTC().Add(time.Hour)
	wrappedOldKey := base64.RawStdEncoding.EncodeToString(mustSealRotationKey(t, newKey, oldKey))
	if err := store.SetSecretRotationState(ctx, "encryption_key", wrappedOldKey, deadline.Format(time.RFC3339Nano), ""); err != nil {
		t.Fatal(err)
	}
	activeKey := configuration.Server.Security.EncryptionKey
	if err := refreshRuntimeSecretKeys(ctx, store, manager, &activeKey); err != nil {
		t.Fatalf("refresh rotated runtime keys: %v", err)
	}
	if activeKey != encodedNewKey {
		t.Fatalf("active encryption key = %q, want newly persisted key", activeKey)
	}
	if got, err := manager.Reveal(ctx, owner, record.ID); err != nil || got != primary {
		t.Fatalf("reveal after runtime key refresh = %q, %v", got, err)
	}
}

func mustSealRotationKey(t *testing.T, key, value []byte) []byte {
	t.Helper()
	sealed, err := sealRotationKey(key, value)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func openSecretRotationTestStore(t *testing.T) *database.Store {
	t.Helper()
	directory := t.TempDir()
	store, err := database.OpenSQLite(filepath.Join(directory, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestRotationCipherReadsCurrentAndPreviousKeys(t *testing.T) {
	current := bytes.Repeat([]byte{0x11}, 32)
	previous := bytes.Repeat([]byte{0x22}, 32)
	plaintext := []byte("encrypted application value")

	oldCiphertext, err := encryptRotationValue(previous, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	got, usedPrevious, err := decryptRotationValue(current, previous, oldCiphertext)
	if err != nil || !usedPrevious || !bytes.Equal(got, plaintext) {
		t.Fatalf("previous-key decrypt = %q, usedPrevious=%t, err=%v", got, usedPrevious, err)
	}

	newCiphertext, err := encryptRotationValue(current, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	got, usedPrevious, err = decryptRotationValue(current, previous, newCiphertext)
	if err != nil || usedPrevious || !bytes.Equal(got, plaintext) {
		t.Fatalf("current-key decrypt = %q, usedPrevious=%t, err=%v", got, usedPrevious, err)
	}
	if _, _, err := decryptRotationValue(current, nil, oldCiphertext); err == nil {
		t.Fatal("old ciphertext decrypted without the previous key")
	}
}

func TestRotationCipherRejectsInvalidKeysAndCiphertext(t *testing.T) {
	if _, err := encryptRotationValue([]byte("short"), []byte("value")); err == nil {
		t.Fatal("encryption accepted a non-AES-256 key")
	}
	if _, _, err := decryptRotationValue(bytes.Repeat([]byte{1}, 32), nil, []byte("short")); err == nil {
		t.Fatal("decryption accepted truncated ciphertext")
	}
}
