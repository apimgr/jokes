// Package pgp manages the application's security-report OpenPGP keypair.
package pgp

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"golang.org/x/crypto/hkdf"
)

const keyVersion = 1

// KeyPair contains armored public and private OpenPGP material and its v4 fingerprint.
type KeyPair struct {
	PublicArmor  []byte
	PrivateArmor []byte
	Fingerprint  string
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// Generate creates an Ed25519 signing key with a Curve25519 encryption subkey.
func Generate(identity string, now time.Time) (KeyPair, error) {
	identity = strings.TrimSpace(identity)
	name, email, err := splitIdentity(identity)
	if err != nil {
		return KeyPair{}, errors.New("invalid PGP identity")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC().Truncate(time.Second)
	expires := now.AddDate(2, 0, 0)
	config := &packet.Config{
		Algorithm: packet.PubKeyAlgoEdDSA, Curve: packet.Curve25519,
		Time: func() time.Time { return now }, KeyLifetimeSecs: uint32(expires.Sub(now).Seconds()),
		DefaultHash: cryptoHashSHA256(),
	}
	entity, err := openpgp.NewEntity(name, "", email, config)
	if err != nil {
		return KeyPair{}, fmt.Errorf("generate OpenPGP entity: %w", err)
	}
	public, err := serializeEntity(entity, false)
	if err != nil {
		return KeyPair{}, err
	}
	private, err := serializeEntity(entity, true)
	if err != nil {
		return KeyPair{}, err
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(entity.PrimaryKey.Fingerprint))
	if len(fingerprint) != 40 {
		return KeyPair{}, errors.New("generated key does not have an OpenPGP v4 fingerprint")
	}
	return KeyPair{PublicArmor: public, PrivateArmor: private, Fingerprint: fingerprint, CreatedAt: now, ExpiresAt: expires}, nil
}

func splitIdentity(value string) (string, string, error) {
	if value == "" || strings.ContainsAny(value, "()\x00\r\n") {
		return "", "", errors.New("invalid identity")
	}
	left := strings.LastIndexByte(value, '<')
	if left < 0 {
		if strings.ContainsRune(value, '>') {
			return "", "", errors.New("invalid identity")
		}
		return value, "", nil
	}
	if !strings.HasSuffix(value, ">") || strings.Contains(value[:left], ">") {
		return "", "", errors.New("invalid identity")
	}
	name := strings.TrimSpace(value[:left])
	email := strings.TrimSpace(strings.TrimSuffix(value[left+1:], ">"))
	if name == "" || email == "" || strings.ContainsAny(email, "<>\r\n") {
		return "", "", errors.New("invalid identity")
	}
	return name, email, nil
}

// Fingerprint returns the uppercase OpenPGP v4 fingerprint of an armored public key.
func Fingerprint(publicArmor []byte) (string, error) {
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(publicArmor))
	if err != nil || len(entities) != 1 {
		return "", errors.New("invalid armored OpenPGP public key")
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(entities[0].PrimaryKey.Fingerprint))
	if len(fingerprint) != 40 {
		return "", errors.New("OpenPGP key is not version 4")
	}
	return fingerprint, nil
}

// EncryptPrivate protects armored private key bytes with an installation-secret-derived key.
func EncryptPrivate(privateArmor, installationSecret []byte) ([]byte, error) {
	if len(installationSecret) < 32 || len(privateArmor) == 0 {
		return nil, errors.New("invalid private-key encryption input")
	}
	salt := make([]byte, 32)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate private-key salt: %w", err)
	}
	key, err := deriveKey(installationSecret, append([]byte("jokes/pgp/private/v1/"), salt...))
	if err != nil {
		return nil, err
	}
	defer wipe(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate private-key nonce: %w", err)
	}
	ciphertext := gcm.Seal(nil, nonce, privateArmor, salt)
	result := make([]byte, 0, 1+len(salt)+len(nonce)+len(ciphertext))
	result = append(result, keyVersion)
	result = append(result, salt...)
	result = append(result, nonce...)
	result = append(result, ciphertext...)
	return result, nil
}

// DecryptPrivate decrypts an installation-secret-protected private-key file.
func DecryptPrivate(encrypted, installationSecret []byte) ([]byte, error) {
	if len(installationSecret) < 32 || len(encrypted) < 1+32+12+16 || encrypted[0] != keyVersion {
		return nil, errors.New("invalid encrypted PGP private key")
	}
	salt := encrypted[1:33]
	key, err := deriveKey(installationSecret, append([]byte("jokes/pgp/private/v1/"), salt...))
	if err != nil {
		return nil, err
	}
	defer wipe(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(encrypted) < 33+gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("truncated encrypted PGP private key")
	}
	nonce := encrypted[33 : 33+gcm.NonceSize()]
	plaintext, err := gcm.Open(nil, nonce, encrypted[33+gcm.NonceSize():], salt)
	if err != nil {
		return nil, errors.New("could not decrypt PGP private key")
	}
	if _, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(plaintext)); err != nil {
		wipe(plaintext)
		return nil, errors.New("decrypted data is not an armored OpenPGP private key")
	}
	return plaintext, nil
}

// ParsePrivate reads a single armored private key and returns its entity.
func ParsePrivate(privateArmor []byte) (*openpgp.Entity, error) {
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(privateArmor))
	if err != nil || len(entities) != 1 || entities[0].PrivateKey == nil {
		return nil, errors.New("invalid armored OpenPGP private key")
	}
	return entities[0], nil
}

// ImportPrivate validates an armored private key, decrypts an optional passphrase, and reports identity mismatch.
func ImportPrivate(privateArmor, passphrase []byte, expectedIdentity string) (KeyPair, bool, error) {
	entity, err := ParsePrivate(privateArmor)
	if err != nil {
		return KeyPair{}, false, err
	}
	if err := entity.DecryptPrivateKeys(passphrase); err != nil {
		return KeyPair{}, false, errors.New("could not decrypt imported OpenPGP private key")
	}
	public, err := serializeEntity(entity, false)
	if err != nil {
		return KeyPair{}, false, err
	}
	private, err := serializeEntity(entity, true)
	if err != nil {
		return KeyPair{}, false, err
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(entity.PrimaryKey.Fingerprint))
	if len(fingerprint) != 40 {
		return KeyPair{}, false, errors.New("imported key is not OpenPGP version 4")
	}
	created := entity.PrimaryKey.CreationTime.UTC()
	var expires time.Time
	if selfSignature, _ := entity.PrimarySelfSignature(); selfSignature != nil && selfSignature.KeyLifetimeSecs != nil && *selfSignature.KeyLifetimeSecs > 0 {
		expires = created.Add(time.Duration(*selfSignature.KeyLifetimeSecs) * time.Second)
	}
	matched := expectedIdentity == ""
	if expectedIdentity != "" {
		for identity := range entity.Identities {
			if identity == expectedIdentity {
				matched = true
				break
			}
		}
	}
	return KeyPair{PublicArmor: public, PrivateArmor: private, Fingerprint: fingerprint, CreatedAt: created, ExpiresAt: expires}, matched, nil
}

// Encrypt encrypts a report body to the project's armored public key.
func Encrypt(publicArmor, plaintext []byte) ([]byte, error) {
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(publicArmor))
	if err != nil || len(entities) != 1 {
		return nil, errors.New("invalid armored OpenPGP public key")
	}
	var output bytes.Buffer
	writer, err := openpgp.Encrypt(&output, entities, nil, &openpgp.FileHints{IsBinary: true}, &packet.Config{DefaultHash: cryptoHashSHA256()})
	if err != nil {
		return nil, fmt.Errorf("create OpenPGP report: %w", err)
	}
	if _, err := writer.Write(plaintext); err != nil {
		_ = writer.Close()
		return nil, fmt.Errorf("encrypt OpenPGP report: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("finish OpenPGP report: %w", err)
	}
	return output.Bytes(), nil
}

// EncryptArmored encrypts plaintext to a public key and returns an ASCII-armored message.
func EncryptArmored(publicArmor, plaintext []byte) ([]byte, error) {
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(publicArmor))
	if err != nil || len(entities) != 1 {
		return nil, errors.New("invalid armored OpenPGP public key")
	}
	var output bytes.Buffer
	armored, err := armor.Encode(&output, openpgp.MessageType, nil)
	if err != nil {
		return nil, fmt.Errorf("armored OpenPGP message: %w", err)
	}
	writer, err := openpgp.Encrypt(armored, entities, nil, &openpgp.FileHints{IsBinary: true}, &packet.Config{DefaultHash: cryptoHashSHA256()})
	if err != nil {
		_ = armored.Close()
		return nil, fmt.Errorf("create armored OpenPGP message: %w", err)
	}
	if _, err := writer.Write(plaintext); err != nil {
		_ = writer.Close()
		_ = armored.Close()
		return nil, fmt.Errorf("encrypt armored OpenPGP message: %w", err)
	}
	if err := writer.Close(); err != nil {
		_ = armored.Close()
		return nil, fmt.Errorf("finish armored OpenPGP message: %w", err)
	}
	if err := armored.Close(); err != nil {
		return nil, fmt.Errorf("finish armored OpenPGP message: %w", err)
	}
	return output.Bytes(), nil
}

// Decrypt decrypts an OpenPGP report body with the given armored private key.
func Decrypt(privateArmor, ciphertext []byte) ([]byte, error) {
	entity, err := ParsePrivate(privateArmor)
	if err != nil {
		return nil, err
	}
	if err := entity.DecryptPrivateKeys(nil); err != nil {
		return nil, errors.New("private OpenPGP key is passphrase-protected")
	}
	packetReader := bytes.NewReader(ciphertext)
	if bytes.HasPrefix(bytes.TrimSpace(ciphertext), []byte("-----BEGIN PGP MESSAGE-----")) {
		block, err := armor.Decode(packetReader)
		if err != nil {
			return nil, fmt.Errorf("decode armored OpenPGP report: %w", err)
		}
		if block.Type != openpgp.MessageType {
			return nil, errors.New("OpenPGP armor is not an encrypted message")
		}
		packetData, readErr := io.ReadAll(io.LimitReader(block.Body, 16*1024*1024+1))
		if readErr != nil {
			return nil, fmt.Errorf("read armored OpenPGP report: %w", readErr)
		}
		if len(packetData) > 16*1024*1024 {
			return nil, errors.New("armored OpenPGP report is too large")
		}
		packetReader = bytes.NewReader(packetData)
	}
	message, err := openpgp.ReadMessage(packetReader, openpgp.EntityList{entity}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("read encrypted OpenPGP report: %w", err)
	}
	plaintext, err := io.ReadAll(io.LimitReader(message.UnverifiedBody, 16*1024*1024+1))
	if err != nil || len(plaintext) > 16*1024*1024 {
		wipe(plaintext)
		return nil, errors.New("read OpenPGP report body")
	}
	return plaintext, nil
}

// SignDetached returns an armored detached signature over data.
func SignDetached(privateArmor, data []byte) ([]byte, error) {
	entity, err := ParsePrivate(privateArmor)
	if err != nil {
		return nil, err
	}
	if err := entity.DecryptPrivateKeys(nil); err != nil {
		return nil, errors.New("private OpenPGP key is passphrase-protected")
	}
	var signature bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&signature, entity, bytes.NewReader(data), &packet.Config{DefaultHash: cryptoHashSHA256()}); err != nil {
		return nil, fmt.Errorf("sign OpenPGP data: %w", err)
	}
	return signature.Bytes(), nil
}

func serializeEntity(entity *openpgp.Entity, private bool) ([]byte, error) {
	var output bytes.Buffer
	typeName := openpgp.PublicKeyType
	if private {
		typeName = openpgp.PrivateKeyType
	}
	writer, err := armor.Encode(&output, typeName, nil)
	if err != nil {
		return nil, fmt.Errorf("encode OpenPGP armor: %w", err)
	}
	if private {
		err = entity.SerializePrivate(writer, nil)
	} else {
		err = entity.Serialize(writer)
	}
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, fmt.Errorf("serialize OpenPGP key: %w", err)
	}
	return output.Bytes(), nil
}

func deriveKey(secret, info []byte) ([]byte, error) {
	key := make([]byte, 32)
	reader := hkdf.New(sha256.New, secret, nil, info)
	if _, err := io.ReadFull(reader, key); err != nil {
		wipe(key)
		return nil, err
	}
	return key, nil
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func cryptoHashSHA256() crypto.Hash { return crypto.SHA256 }

// DecodeFingerprint validates an OpenPGP v4 fingerprint string.
func DecodeFingerprint(value string) ([]byte, error) {
	if len(value) != 40 || value != strings.ToUpper(value) {
		return nil, errors.New("fingerprint must be 40 uppercase hexadecimal characters")
	}
	decoded, err := hex.DecodeString(value)
	if err != nil {
		return nil, errors.New("invalid OpenPGP fingerprint")
	}
	return decoded, nil
}

// EncodePrivateExport returns an ASCII-armored decrypted private entity.
func EncodePrivateExport(privateArmor []byte) ([]byte, error) {
	entity, err := ParsePrivate(privateArmor)
	if err != nil {
		return nil, err
	}
	if err := entity.DecryptPrivateKeys(nil); err != nil {
		return nil, errors.New("private OpenPGP key is passphrase-protected")
	}
	return serializeEntity(entity, true)
}

// NewKeyIdentity formats a safe project security identity.
func NewKeyIdentity(applicationName, contactEmail string) string {
	applicationName = strings.TrimSpace(applicationName)
	contactEmail = strings.TrimSpace(contactEmail)
	if applicationName == "" {
		applicationName = "Application"
	}
	if contactEmail == "" || strings.ContainsAny(contactEmail, "<>\r\n") {
		contactEmail = "security@localhost"
	}
	return applicationName + " Security <" + contactEmail + ">"
}
