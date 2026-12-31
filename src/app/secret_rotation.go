package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

const (
	installationSecretGrace = 7 * 24 * time.Hour
	encryptionKeyGrace      = 30 * 24 * time.Hour
)

func handleSecretMaintenance(args []string) {
	if len(args) != 2 || !strings.EqualFold(args[0], "rotate") {
		exitWithErrorf("%s", serverUsage("%s --maintenance secret rotate <installation_secret|encryption_key>", binaryName()))
	}
	name := strings.ToLower(strings.TrimSpace(args[1]))
	if name != "installation_secret" && name != "encryption_key" {
		exitWithErrorf("secret %q cannot be manually rotated", args[1])
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("secret maintenance requires server.operator_token or root")
	}
	phrase := "ROTATE " + strings.ToUpper(strings.ReplaceAll(name, "_", " "))
	if err := confirmSecretRotation(configuration, phrase); err != nil {
		exitWithErrorf("secret rotation cancelled")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	ctx := context.Background()
	if err := store.EnsureSchema(ctx); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	if err := recoverSecretRotations(ctx, store, configuration); err != nil {
		exitWithErrorf("finish pending secret rotation: %v", err)
	}
	if _, exists, err := store.OptionalSecret(ctx, name+"_previous"); err != nil {
		exitWithErrorf("read previous secret state")
	} else if exists {
		exitWithErrorf("a previous %s key is still in its grace period; rotation is refused", name)
	}
	if name == "installation_secret" {
		if err := rotateInstallationSecret(ctx, store); err != nil {
			exitWithErrorf("rotate installation secret: %v", err)
		}
	} else {
		if err := rotateEncryptionKey(ctx, store, configuration); err != nil {
			exitWithErrorf("rotate encryption key: %v", err)
		}
	}
	if err := recordSecretRotationAudit(configuration, name); err != nil {
		exitWithErrorf("record secret rotation audit event")
	}
	if name == "encryption_key" {
		if err := store.CompleteSecretRotation(ctx, name); err != nil {
			exitWithErrorf("complete encryption key rotation: %v", err)
		}
	}
	_, _ = consolePrintf("%s\n", serverTF("secret_ops.rotated", map[string]string{"name": name}))
}

func confirmSecretRotation(configuration *config.ServerConfig, phrase string) error {
	if !paths.IsSystemMode() {
		provided, err := readSecretPrompt(serverT("setup.prompts.operator_token_again"))
		if err != nil || !token.ConstantTimeEqual(provided, configuration.Server.Token) {
			return errors.New("operator token confirmation failed")
		}
	}
	provided, err := readSecretPrompt(serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": phrase}))
	if err != nil || subtleTextEqual(provided, phrase) != 1 {
		return errors.New("typed confirmation did not match")
	}
	return nil
}

func rotateInstallationSecret(ctx context.Context, store *database.Store) error {
	oldText, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		return err
	}
	oldKey, err := base64.StdEncoding.DecodeString(oldText)
	if err != nil || len(oldKey) != 32 {
		return errors.New("stored installation secret is invalid")
	}
	defer wipeSecret(oldKey)
	newKey, err := randomSecret()
	if err != nil {
		return err
	}
	defer wipeSecret(newKey)
	now := time.Now().UTC()
	deadline := now.Add(installationSecretGrace)
	if err := preflightAndReencryptPGPPrivate(oldKey, newKey); err != nil {
		return err
	}
	if err := store.RotateInstallationSecret(ctx, base64.StdEncoding.EncodeToString(oldKey), base64.StdEncoding.EncodeToString(newKey), deadline.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	if err := reencryptPGPPrivate(oldKey, newKey); err != nil {
		return err
	}
	server.SetSecurityInstallationSecret(newKey)
	server.SetContactSecret(newKey)
	server.SetPreviousInstallationSecret(oldKey, deadline)
	return nil
}

func rotateEncryptionKey(ctx context.Context, store *database.Store, configuration *config.ServerConfig) error {
	oldKey, err := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
	if err != nil || len(oldKey) != 32 {
		return errors.New("configured encryption key is invalid")
	}
	defer wipeSecret(oldKey)
	newKey, err := randomSecret()
	if err != nil {
		return err
	}
	defer wipeSecret(newKey)
	now := time.Now().UTC()
	deadline := now.Add(encryptionKeyGrace)
	wrappedPrevious, err := sealRotationKey(newKey, oldKey)
	if err != nil {
		return err
	}
	pendingNew, err := sealRotationKey(oldKey, newKey)
	if err != nil {
		return err
	}
	pending := now.Format(time.RFC3339Nano) + "|" + base64.RawStdEncoding.EncodeToString(pendingNew)
	if err := store.SetSecretRotationState(ctx, "encryption_key", base64.RawStdEncoding.EncodeToString(wrappedPrevious), deadline.Format(time.RFC3339Nano), pending); err != nil {
		return err
	}
	version := configuration.Server.Security.EncryptionKeyVersion + 1
	if version <= 1 {
		version = 2
	}
	encoded := base64.StdEncoding.EncodeToString(newKey)
	if err := config.PersistEncryptionKeySecret(encoded, version); err != nil {
		return err
	}
	configuration.Server.Security.EncryptionKey = encoded
	configuration.Server.Security.EncryptionKeyVersion = version
	if err := finishEncryptionReencryption(ctx, store, configuration, newKey, oldKey, deadline); err != nil {
		return err
	}
	return nil
}

func recoverSecretRotations(ctx context.Context, store *database.Store, configuration *config.ServerConfig) error {
	if err := recoverInstallationSecret(ctx, store); err != nil {
		return err
	}
	return recoverEncryptionSecret(ctx, store, configuration)
}

func refreshRuntimeSecretKeys(ctx context.Context, store *database.Store, manager *token.Manager, activeEncryptionKey *string) error {
	if activeEncryptionKey == nil {
		return errors.New("active encryption key state is unavailable")
	}
	if err := recoverInstallationSecret(ctx, store); err != nil {
		return fmt.Errorf("refresh installation secret: %w", err)
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		return fmt.Errorf("reload encryption key configuration: %w", err)
	}
	_, hasPendingRotation, err := store.OptionalSecret(ctx, "encryption_key_rotation_pending")
	if err != nil {
		return err
	}
	if configuration.Server.Security.EncryptionKey == *activeEncryptionKey && !hasPendingRotation {
		return nil
	}
	if _, exists, err := store.OptionalSecret(ctx, "encryption_key_previous"); err != nil {
		return err
	} else if !exists {
		return errors.New("encryption key changed without a recoverable previous key")
	}
	if err := recoverEncryptionSecret(ctx, store, configuration); err != nil {
		return fmt.Errorf("finish encryption key rotation: %w", err)
	}
	current, err := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
	if err != nil || len(current) != 32 {
		return errors.New("reloaded encryption key is invalid")
	}
	defer wipeSecret(current)
	previous, until, err := loadPreviousEncryptionKey(ctx, store, current)
	if err != nil {
		return err
	}
	defer wipeSecret(previous)
	if err := manager.SetEncryptionKeys(current, previous, until); err != nil {
		return err
	}
	server.SetSecurityReportStorage(store, current)
	server.SetPreviousSecurityReportKey(previous, until)
	*activeEncryptionKey = configuration.Server.Security.EncryptionKey
	return nil
}

func loadPreviousEncryptionKey(ctx context.Context, store *database.Store, current []byte) ([]byte, time.Time, error) {
	wrapped, exists, err := store.OptionalSecret(ctx, "encryption_key_previous")
	if err != nil || !exists {
		return nil, time.Time{}, err
	}
	untilText, exists, err := store.OptionalSecret(ctx, "encryption_key_previous_until")
	if err != nil || !exists {
		return nil, time.Time{}, errors.New("encryption key grace period is incomplete")
	}
	until, err := time.Parse(time.RFC3339Nano, untilText)
	if err != nil {
		return nil, time.Time{}, errors.New("encryption key grace period is invalid")
	}
	if !time.Now().Before(until) {
		return nil, until, nil
	}
	encoded, err := base64.RawStdEncoding.DecodeString(wrapped)
	if err != nil {
		return nil, time.Time{}, errors.New("previous encryption key is invalid")
	}
	key, err := openRotationKey(current, encoded)
	if err != nil {
		return nil, time.Time{}, errors.New("cannot unwrap previous encryption key")
	}
	return key, until, nil
}

func maintainAutomaticSecretLifecycle(ctx context.Context, store *database.Store, operatorTokenRegenerated bool) error {
	now := time.Now().UTC()
	if err := store.DeleteExpiredSecretFallbacks(ctx, now); err != nil {
		return fmt.Errorf("retire expired secret fallbacks: %w", err)
	}
	csrfRotated, err := store.RotateManagedSecretIfDue(ctx, "csrf_token_secret", 180*24*time.Hour, 0, operatorTokenRegenerated, now)
	if err != nil {
		return err
	}
	cookieText, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		return err
	}
	cookieKey, err := base64.StdEncoding.DecodeString(cookieText)
	if err != nil || len(cookieKey) != 32 {
		return errors.New("stored cookie signing key is invalid")
	}
	defer wipeSecret(cookieKey)
	var cookiePrevious []byte
	var previousUntil time.Time
	previousText, hasPrevious, err := store.OptionalSecret(ctx, "cookie_signing_key_previous")
	if err != nil {
		return err
	}
	if hasPrevious {
		untilText, hasUntil, untilErr := store.OptionalSecret(ctx, "cookie_signing_key_previous_until")
		if untilErr != nil || !hasUntil {
			return errors.New("cookie signing key grace period is incomplete")
		}
		previousUntil, err = time.Parse(time.RFC3339Nano, untilText)
		if err != nil {
			return errors.New("cookie signing key grace period is invalid")
		}
		if now.Before(previousUntil) {
			cookiePrevious, err = base64.StdEncoding.DecodeString(previousText)
			if err != nil || len(cookiePrevious) != 32 {
				return errors.New("previous cookie signing key is invalid")
			}
			defer wipeSecret(cookiePrevious)
		}
	}
	csrfText, err := store.Secret(ctx, "csrf_token_secret")
	if err != nil {
		return err
	}
	csrfKey, err := base64.StdEncoding.DecodeString(csrfText)
	if err != nil || len(csrfKey) != 32 {
		return errors.New("stored CSRF token secret is invalid")
	}
	defer wipeSecret(csrfKey)
	server.SetCookieSigningKeys(cookieKey, cookiePrevious, previousUntil)
	server.SetCSRFTokenSecret(csrfKey)
	if csrfRotated {
		recordAuditEvent("security.csrf_token_secret_rotated", "security", "info", "success", map[string]any{"reason": map[bool]string{true: "operator_token_regenerated", false: "age"}[operatorTokenRegenerated]})
	}
	return nil
}

func rotateScheduledCookieSigningKey(ctx context.Context, store *database.Store) error {
	rotated, invalidTimestamp, err := store.RotateManagedSecretIfDueWithStatus(ctx, "cookie_signing_key", 90*24*time.Hour, 7*24*time.Hour, false, time.Now().UTC())
	if invalidTimestamp != "" {
		log.Printf("WARN cookie signing key row app_secrets.cookie_signing_key has unparseable updated_at=%q; treating it as due", invalidTimestamp)
	}
	if err != nil {
		return err
	}
	if !rotated {
		return nil
	}
	if err := maintainAutomaticSecretLifecycle(ctx, store, false); err != nil {
		return fmt.Errorf("refresh automatic secret lifecycle after cookie key rotation: %w", err)
	}
	recordAuditEvent("security.cookie_signing_key_rotated", "security", "info", "success", map[string]any{
		"source":   "scheduler",
		"reason":   "scheduled 90-day rotation",
		"recovered": false,
	})
	return nil
}

func recoverInstallationSecret(ctx context.Context, store *database.Store) error {
	currentText, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		return err
	}
	current, err := base64.StdEncoding.DecodeString(currentText)
	if err != nil || len(current) != 32 {
		return errors.New("stored installation secret is invalid")
	}
	defer wipeSecret(current)
	previousText, exists, err := store.OptionalSecret(ctx, "installation_secret_previous")
	if err != nil || !exists {
		return err
	}
	untilText, exists, err := store.OptionalSecret(ctx, "installation_secret_previous_until")
	if err != nil || !exists {
		return errors.New("installation secret grace period is incomplete")
	}
	until, err := time.Parse(time.RFC3339Nano, untilText)
	if err != nil {
		return errors.New("installation secret grace period is invalid")
	}
	previous, err := base64.StdEncoding.DecodeString(previousText)
	if err != nil || len(previous) != 32 {
		return errors.New("previous installation secret is invalid")
	}
	defer wipeSecret(previous)
	if err := reencryptPGPPrivateWithFallback(current, previous); err != nil {
		return err
	}
	server.SetSecurityInstallationSecret(current)
	server.SetContactSecret(current)
	server.SetPreviousInstallationSecret(previous, until)
	return nil
}

func recoverEncryptionSecret(ctx context.Context, store *database.Store, configuration *config.ServerConfig) error {
	if configuration == nil {
		return errors.New("configuration is unavailable")
	}
	current, err := base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
	if err != nil || len(current) != 32 {
		return errors.New("configured encryption key is invalid")
	}
	defer wipeSecret(current)
	pending, hasPending, err := store.OptionalSecret(ctx, "encryption_key_rotation_pending")
	if err != nil {
		return err
	}
	previousWrapped, hasPrevious, err := store.OptionalSecret(ctx, "encryption_key_previous")
	if err != nil {
		return err
	}
	if !hasPending && !hasPrevious {
		return nil
	}
	if !hasPrevious {
		return errors.New("encryption key rotation is missing its previous key")
	}
	previousUntilText, hasUntil, err := store.OptionalSecret(ctx, "encryption_key_previous_until")
	if err != nil || !hasUntil {
		return errors.New("encryption key grace period is incomplete")
	}
	deadline, err := time.Parse(time.RFC3339Nano, previousUntilText)
	if err != nil {
		return errors.New("encryption key grace period is invalid")
	}
	previousBlob, err := base64.RawStdEncoding.DecodeString(previousWrapped)
	if err != nil {
		return errors.New("previous encryption key is invalid")
	}
	previous, err := openRotationKey(current, previousBlob)
	if err != nil {
		if !hasPending {
			return errors.New("cannot unwrap previous encryption key")
		}
		_, pendingBlob, parseErr := parsePendingEncryptionKey(pending)
		if parseErr != nil {
			return parseErr
		}
		newKey, openErr := openRotationKey(current, pendingBlob)
		if openErr != nil {
			return errors.New("cannot recover pending encryption key")
		}
		defer wipeSecret(newKey)
		version := configuration.Server.Security.EncryptionKeyVersion + 1
		if version <= 1 {
			version = 2
		}
		encoded := base64.StdEncoding.EncodeToString(newKey)
		if persistErr := config.PersistEncryptionKeySecret(encoded, version); persistErr != nil {
			return persistErr
		}
		configuration.Server.Security.EncryptionKey = encoded
		configuration.Server.Security.EncryptionKeyVersion = version
		wipeSecret(current)
		current = append(current[:0], newKey...)
		previous, err = openRotationKey(current, previousBlob)
		if err != nil {
			return errors.New("cannot unwrap recovered previous encryption key")
		}
	}
	defer wipeSecret(previous)
	if err := finishEncryptionReencryption(ctx, store, configuration, current, previous, deadline); err != nil {
		return err
	}
	if hasPending {
		if err := recordSecretRotationAudit(configuration, "encryption_key"); err != nil {
			return err
		}
	}
	return store.CompleteSecretRotation(ctx, "encryption_key")
}

func parsePendingEncryptionKey(pending string) (time.Time, []byte, error) {
	delimiter := strings.LastIndexByte(pending, '|')
	if delimiter < 0 {
		// Older markers used a dot. A final dot is unambiguous because the
		// base64 payload cannot contain one, even when the timestamp is fractional.
		delimiter = strings.LastIndexByte(pending, '.')
	}
	if delimiter <= 0 || delimiter == len(pending)-1 {
		return time.Time{}, nil, errors.New("pending encryption key is invalid")
	}
	storedAt, err := time.Parse(time.RFC3339Nano, pending[:delimiter])
	if err != nil {
		return time.Time{}, nil, errors.New("pending encryption key timestamp is invalid")
	}
	payload, err := base64.RawStdEncoding.DecodeString(pending[delimiter+1:])
	if err != nil {
		return time.Time{}, nil, errors.New("pending encryption key is invalid")
	}
	return storedAt, payload, nil
}

func finishEncryptionReencryption(ctx context.Context, store *database.Store, configuration *config.ServerConfig, current, previous []byte, deadline time.Time) error {
	manager, err := token.NewManager(store, current, configuration.Server.Tokens.MaxLinked)
	if err != nil {
		return err
	}
	manager.SetPreviousKey(previous, deadline)
	if err := manager.ReencryptAll(ctx); err != nil {
		return err
	}
	if err := reencryptSecurityRows(ctx, store, current, previous); err != nil {
		return err
	}
	server.SetSecurityReportStorage(store, current)
	server.SetPreviousSecurityReportKey(previous, deadline)
	return nil
}

func reencryptSecurityRows(ctx context.Context, store *database.Store, current, previous []byte) error {
	var lastID string
	for {
		type encryptedRow struct {
			id, algorithm string
			body, contact []byte
		}
		batch := make([]encryptedRow, 0, 100)
		err := store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
			rows, err := db.QueryContext(ctx, `SELECT tracking_id, body_alg, body_enc, COALESCE(contact_enc, x'') FROM security_reports
				WHERE tracking_id > ? ORDER BY tracking_id LIMIT 100`, lastID)
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var row encryptedRow
				if err := rows.Scan(&row.id, &row.algorithm, &row.body, &row.contact); err != nil {
					return err
				}
				batch = append(batch, row)
			}
			return rows.Err()
		})
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		if err := store.Write(ctx, func(tx *sql.Tx) error {
			for _, row := range batch {
				body, contact := row.body, row.contact
				if strings.EqualFold(row.algorithm, "aes-256-gcm") {
					plain, old, err := decryptRotationValue(current, previous, body)
					if err != nil {
						log.Printf("ERROR security.decrypt_failed table=security_reports row_id=%s", row.id)
						return fmt.Errorf("could not decrypt security report row")
					}
					if old {
						body, err = encryptRotationValue(current, plain)
						wipeSecret(plain)
						if err != nil {
							return err
						}
					}
				}
				if len(contact) > 0 {
					plain, old, err := decryptRotationValue(current, previous, contact)
					if err != nil {
						log.Printf("ERROR security.decrypt_failed table=security_reports row_id=%s", row.id)
						return fmt.Errorf("could not decrypt security report row")
					}
					if old {
						contact, err = encryptRotationValue(current, plain)
						wipeSecret(plain)
						if err != nil {
							return err
						}
					}
				}
				if _, err := tx.ExecContext(ctx, `UPDATE security_reports SET body_enc=?, contact_enc=? WHERE tracking_id=?`, body, contact, row.id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		lastID = batch[len(batch)-1].id
	}
}

func preflightAndReencryptPGPPrivate(oldKey, newKey []byte) error {
	directory := filepath.Join(paths.GetConfigDir(), "security")
	path := filepath.Join(directory, "pgp.priv.asc.enc")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("encrypted PGP private key is not a regular file")
	}
	encrypted, err := os.ReadFile(path)
	if err != nil {
		return errors.New("read encrypted PGP private key")
	}
	private, err := pgp.DecryptPrivate(encrypted, oldKey)
	if err != nil {
		return errors.New("cannot decrypt active PGP private key with installation secret")
	}
	defer wipeSecret(private)
	_, err = pgp.EncryptPrivate(private, newKey)
	return err
}

func reencryptPGPPrivateWithFallback(current, previous []byte) error {
	path := filepath.Join(paths.GetConfigDir(), "security", "pgp.priv.asc.enc")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("encrypted PGP private key is not a regular file")
	}
	encrypted, err := os.ReadFile(path)
	if err != nil {
		return errors.New("read encrypted PGP private key")
	}
	if _, err := pgp.DecryptPrivate(encrypted, current); err == nil {
		return nil
	}
	return reencryptPGPPrivate(previous, current)
}

func reencryptPGPPrivate(oldKey, newKey []byte) error {
	directory := filepath.Join(paths.GetConfigDir(), "security")
	path := filepath.Join(directory, "pgp.priv.asc.enc")
	encrypted, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return errors.New("read encrypted PGP private key")
	}
	private, err := pgp.DecryptPrivate(encrypted, oldKey)
	if err != nil {
		return errors.New("cannot decrypt active PGP private key")
	}
	defer wipeSecret(private)
	replacement, err := pgp.EncryptPrivate(private, newKey)
	if err != nil {
		return err
	}
	return atomicPrivateWrite(path, replacement)
}

func atomicPrivateWrite(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".secret-rotation-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

func randomSecret() ([]byte, error) {
	secret := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, secret); err != nil {
		wipeSecret(secret)
		return nil, errors.New("generate secret")
	}
	return secret, nil
}

func sealRotationKey(key, value []byte) ([]byte, error) { return encryptRotationValue(key, value) }

func openRotationKey(key, encrypted []byte) ([]byte, error) {
	plain, _, err := decryptRotationValue(key, nil, encrypted)
	return plain, err
}

func encryptRotationValue(key, plain []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("invalid AES-256-GCM key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, errors.New("generate encryption nonce")
	}
	return gcm.Seal(nonce, nonce, plain, nil), nil
}

func decryptRotationValue(current, previous, ciphertext []byte) ([]byte, bool, error) {
	for index, key := range [][]byte{current, previous} {
		if len(key) != 32 {
			continue
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			continue
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil || len(ciphertext) < gcm.NonceSize()+gcm.Overhead() {
			continue
		}
		plain, err := gcm.Open(nil, ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():], nil)
		if err == nil {
			return plain, index == 1, nil
		}
	}
	return nil, false, errors.New("could not decrypt value")
}

func recordSecretRotationAudit(configuration *config.ServerConfig, name string) error {
	if configuration == nil {
		return errors.New("configuration unavailable")
	}
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return errors.New("invalid audit filename")
	}
	writer, err := auditlog.Open(filepath.Join(paths.GetLogDir(), filename), auditlog.AuditLogOptions{})
	if err != nil {
		return errors.New("open audit log")
	}
	defer func() { _ = writer.Close() }()
	event := "security." + name + "_rotated"
	_, err = writer.Append(auditlog.Event{Event: event, Category: "security", Severity: "critical", Actor: auditlog.Actor{Type: "operator"}, Source: "cli", Result: "success"})
	return err
}

func wipeSecret(secret []byte) {
	for index := range secret {
		secret[index] = 0
	}
}

func subtleTextEqual(got, want string) int {
	if len(got) != len(want) {
		return 0
	}
	var mismatch byte
	for index := range got {
		mismatch |= got[index] ^ want[index]
	}
	if mismatch == 0 {
		return 1
	}
	return 0
}

var _ = sql.ErrNoRows
