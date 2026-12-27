package store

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
	"strings"
	"time"
)

const mirrorSecretPrefix = "enc:v1:"

// SetSecretEncryptionKey installs the configured AES-256 key used for the
// encrypted app_secrets mirror. The cache keeps its own copy and wipes it on
// replacement or close.
func (cache *ReadCache) SetSecretEncryptionKey(key []byte) error {
	if cache == nil || len(key) != 32 {
		return errors.New("local mirror encryption key must be 32 bytes")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.closed {
		return errors.New("local database cache is closed")
	}
	wipeMirrorSecret(cache.secretKey)
	cache.secretKey = append(cache.secretKey[:0], key...)
	return nil
}

func (cache *ReadCache) copySecretEncryptionKey() ([]byte, error) {
	if cache == nil {
		return nil, errors.New("local database cache is unavailable")
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	if cache.closed {
		return nil, errors.New("local database cache is closed")
	}
	if len(cache.secretKey) != 32 {
		return nil, errors.New("local mirror encryption key is unavailable")
	}
	return append([]byte(nil), cache.secretKey...), nil
}

// Secret reads and decrypts one mirrored application secret in memory.
func (cache *ReadCache) Secret(ctx context.Context, name string) (string, error) {
	value, exists, err := cache.OptionalSecret(ctx, name)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", sql.ErrNoRows
	}
	return value, nil
}

// OptionalSecret reads and decrypts one mirrored application secret when it
// exists.
func (cache *ReadCache) OptionalSecret(ctx context.Context, name string) (string, bool, error) {
	key, err := cache.copySecretEncryptionKey()
	if err != nil {
		return "", false, err
	}
	defer wipeMirrorSecret(key)
	var encrypted string
	if err := cache.ReadDegraded(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT value FROM app_secrets WHERE name=?`, name).Scan(&encrypted)
	}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("read mirrored application secret: %w", err)
	}
	value, err := decryptMirrorSecret(encrypted, key)
	return value, err == nil, err
}

// ExportSecrets decrypts every mirrored application secret in memory.
func (cache *ReadCache) ExportSecrets(ctx context.Context) (map[string]string, error) {
	key, err := cache.copySecretEncryptionKey()
	if err != nil {
		return nil, err
	}
	defer wipeMirrorSecret(key)
	secrets := make(map[string]string)
	err = cache.ReadDegraded(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT name, value FROM app_secrets ORDER BY name`)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name, encrypted string
			if err := rows.Scan(&name, &encrypted); err != nil {
				return err
			}
			value, err := decryptMirrorSecret(encrypted, key)
			if err != nil {
				return err
			}
			secrets[name] = value
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("export mirrored application secrets: %w", err)
	}
	return secrets, nil
}

// SetSecret encrypts and journals one application secret in degraded mode.
func (cache *ReadCache) SetSecret(ctx context.Context, name, value string) error {
	if strings.TrimSpace(name) == "" || value == "" {
		return errors.New("invalid application secret")
	}
	mode, err := cache.Mode(ctx)
	if err != nil || mode != "degraded" || !cache.CanServeDegraded() {
		return errors.New("application secrets can only be written to a degraded mirror")
	}
	key, err := cache.copySecretEncryptionKey()
	if err != nil {
		return err
	}
	defer wipeMirrorSecret(key)
	encrypted, err := encryptMirrorSecret(value, key)
	if err != nil {
		return err
	}
	return cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			name, encrypted, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

// DeleteSecret removes one application secret through the degraded mirror.
func (cache *ReadCache) DeleteSecret(ctx context.Context, name string) error {
	mode, err := cache.Mode(ctx)
	if err != nil || mode != "degraded" || !cache.CanServeDegraded() {
		return errors.New("application secrets can only be changed in a degraded mirror")
	}
	return cache.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE name=?`, name)
		return err
	})
}

func encryptMirrorSecret(value string, key []byte) (string, error) {
	if len(key) != 32 {
		return "", errors.New("local mirror encryption key is unavailable")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", errors.New("generate local mirror secret nonce")
	}
	encoded := append(nonce, gcm.Seal(nil, nonce, []byte(value), nil)...)
	return mirrorSecretPrefix + base64.StdEncoding.EncodeToString(encoded), nil
}

func decryptMirrorSecret(value string, key []byte) (string, error) {
	if !strings.HasPrefix(value, mirrorSecretPrefix) || len(key) != 32 {
		return "", errors.New("mirrored application secret is invalid")
	}
	encoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, mirrorSecretPrefix))
	if err != nil {
		return "", errors.New("mirrored application secret is invalid")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", errors.New("local mirror encryption key is invalid")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(encoded) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("mirrored application secret is invalid")
	}
	plain, err := gcm.Open(nil, encoded[:gcm.NonceSize()], encoded[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("mirrored application secret could not be decrypted")
	}
	return string(plain), nil
}

func wipeMirrorSecret(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
