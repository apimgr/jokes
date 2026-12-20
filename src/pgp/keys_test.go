package pgp

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGenerateEncryptImportAndPrivateKeyProtection(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	pair, err := Generate("Jokes <security@example.test>", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(pair.Fingerprint) != 40 || pair.CreatedAt != now || !pair.ExpiresAt.After(now) {
		t.Fatalf("unexpected generated key metadata: %+v", pair)
	}
	fingerprint, err := Fingerprint(pair.PublicArmor)
	if err != nil || fingerprint != pair.Fingerprint {
		t.Fatalf("fingerprint = %q, err = %v", fingerprint, err)
	}
	secret := bytes.Repeat([]byte{0x42}, 32)
	encrypted, err := EncryptPrivate(pair.PrivateArmor, secret)
	if err != nil {
		t.Fatal(err)
	}
	decrypted, err := DecryptPrivate(encrypted, secret)
	if err != nil || !bytes.Equal(decrypted, pair.PrivateArmor) {
		t.Fatalf("decrypt private key err = %v", err)
	}
	if _, err := DecryptPrivate(encrypted, bytes.Repeat([]byte{0x24}, 32)); err == nil {
		t.Fatal("DecryptPrivate accepted the wrong installation secret")
	}
	ciphertext, err := Encrypt(pair.PublicArmor, []byte("private report"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := Decrypt(pair.PrivateArmor, ciphertext)
	if err != nil || string(plaintext) != "private report" {
		t.Fatalf("Decrypt() = %q, err = %v", plaintext, err)
	}
	armored, err := EncryptArmored(pair.PublicArmor, []byte("encrypted acknowledgment"))
	if err != nil || !bytes.Contains(armored, []byte("-----BEGIN PGP MESSAGE-----")) {
		t.Fatalf("EncryptArmored() = %q, err = %v", armored, err)
	}
	plaintext, err = Decrypt(pair.PrivateArmor, armored)
	if err != nil || string(plaintext) != "encrypted acknowledgment" {
		t.Fatalf("Decrypt(armored) = %q, err = %v", plaintext, err)
	}
	imported, matched, err := ImportPrivate(pair.PrivateArmor, nil, "Jokes <security@example.test>")
	if err != nil || !matched || imported.Fingerprint != pair.Fingerprint {
		t.Fatalf("ImportPrivate() matched=%v fingerprint=%q err=%v", matched, imported.Fingerprint, err)
	}
}

func TestStageAndInstallKeyPairUsesPrivateModes(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "security")
	pair, err := Generate("Jokes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{0x55}, 32)
	if err := StageKeyPair(directory, pair, secret); err != nil {
		t.Fatal(err)
	}
	if err := InstallStagedKeyPair(directory); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pgp.pub.asc", "pgp.priv.asc.enc"} {
		info, err := os.Lstat(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %v; want regular mode 0600", name, info.Mode())
		}
	}
	if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("security directory mode = %v, err = %v; want 0700", info.Mode(), err)
	}
}

func TestPGPInputValidationAndSignatureOperations(t *testing.T) {
	for _, identity := range []string{"", "bad <identity", "bad>identity", "Name <bad<email@example.test>", "Name <line\nbreak@example.test>"} {
		if _, err := Generate(identity, time.Now()); err == nil {
			t.Errorf("Generate(%q) succeeded", identity)
		}
	}
	if got := NewKeyIdentity("  ", ""); got != "Application Security <security@localhost>" {
		t.Fatalf("NewKeyIdentity(fallback) = %q", got)
	}
	if got := NewKeyIdentity(" Jokes ", "unsafe\n@example.test"); got != "Jokes Security <security@localhost>" {
		t.Fatalf("NewKeyIdentity(unsafe email) = %q", got)
	}
	if _, err := Fingerprint([]byte("not armor")); err == nil {
		t.Fatal("Fingerprint accepted invalid armor")
	}
	if _, err := ParsePrivate([]byte("not armor")); err == nil {
		t.Fatal("ParsePrivate accepted invalid armor")
	}
	if _, err := DecodeFingerprint("bad"); err == nil {
		t.Fatal("DecodeFingerprint accepted a short value")
	}
	if _, err := DecodeFingerprint(strings.Repeat("a", 40)); err == nil {
		t.Fatal("DecodeFingerprint accepted lowercase hex")
	}
	if _, err := DecodeFingerprint(strings.Repeat("Z", 40)); err == nil {
		t.Fatal("DecodeFingerprint accepted non-hex characters")
	}
	if _, err := EncryptPrivate(nil, bytes.Repeat([]byte{1}, 32)); err == nil {
		t.Fatal("EncryptPrivate accepted an empty private key")
	}
	if _, err := EncryptPrivate([]byte("private"), bytes.Repeat([]byte{1}, 31)); err == nil {
		t.Fatal("EncryptPrivate accepted a short installation secret")
	}
	if _, err := DecryptPrivate([]byte{9}, bytes.Repeat([]byte{1}, 32)); err == nil {
		t.Fatal("DecryptPrivate accepted an invalid key version")
	}
	if _, err := DecryptPrivate([]byte{1}, []byte("short")); err == nil {
		t.Fatal("DecryptPrivate accepted a short installation secret")
	}
	if _, _, err := ImportPrivate([]byte("invalid"), nil, ""); err == nil {
		t.Fatal("ImportPrivate accepted invalid armor")
	}
	if _, err := Encrypt([]byte("invalid"), []byte("payload")); err == nil {
		t.Fatal("Encrypt accepted an invalid public key")
	}
	if _, err := Decrypt([]byte("invalid"), []byte("payload")); err == nil {
		t.Fatal("Decrypt accepted an invalid private key")
	}
	if _, err := SignDetached([]byte("invalid"), []byte("payload")); err == nil {
		t.Fatal("SignDetached accepted an invalid private key")
	}
	if _, err := EncodePrivateExport([]byte("invalid")); err == nil {
		t.Fatal("EncodePrivateExport accepted an invalid private key")
	}

	pair, err := Generate("Jokes <security@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := DecodeFingerprint(pair.Fingerprint); err != nil || len(decoded) != 20 {
		t.Fatalf("DecodeFingerprint(valid) length=%d error=%v", len(decoded), err)
	}
	if _, matched, err := ImportPrivate(pair.PrivateArmor, nil, "Other <security@example.test>"); err != nil || matched {
		t.Fatalf("ImportPrivate(identity mismatch) matched=%t error=%v", matched, err)
	}
	exported, err := EncodePrivateExport(pair.PrivateArmor)
	if err != nil {
		t.Fatalf("EncodePrivateExport(valid) error = %v", err)
	}
	if _, err := ParsePrivate(exported); err != nil {
		t.Fatalf("exported private key is invalid: %v", err)
	}
	signature, err := SignDetached(pair.PrivateArmor, []byte("rotation payload"))
	if err != nil || len(signature) == 0 {
		t.Fatalf("SignDetached() produced %d bytes, error=%v", len(signature), err)
	}
	rotatedSignature, err := SignRotatedPublicKey(pair.PrivateArmor, pair.PublicArmor)
	if err != nil || len(rotatedSignature) == 0 {
		t.Fatalf("SignRotatedPublicKey() produced %d bytes, error=%v", len(rotatedSignature), err)
	}
}

func TestRecoverAndWriteInitialPGPKeypair(t *testing.T) {
	pair, err := Generate("Jokes <security@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	secret := bytes.Repeat([]byte{0x31}, 32)
	directory := filepath.Join(t.TempDir(), "security")
	if err := RecoverStagedKeyPair(directory, ""); err != nil {
		t.Fatalf("recover empty staging area: %v", err)
	}
	if err := StageKeyPair(directory, pair, secret); err != nil {
		t.Fatal(err)
	}
	wrongFingerprint := strings.Repeat("A", 40)
	if wrongFingerprint == pair.Fingerprint {
		wrongFingerprint = strings.Repeat("B", 40)
	}
	if err := RecoverStagedKeyPair(directory, wrongFingerprint); err != nil {
		t.Fatalf("discard uncommitted staged key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "pgp.pub.asc.new")); !os.IsNotExist(err) {
		t.Fatalf("uncommitted staged key remains: %v", err)
	}
	if err := StageKeyPair(directory, pair, secret); err != nil {
		t.Fatal(err)
	}
	if err := RecoverStagedKeyPair(directory, pair.Fingerprint); err != nil {
		t.Fatalf("recover committed staged key: %v", err)
	}
	if err := WriteInitialKeyPair(filepath.Join(t.TempDir(), "initial"), pair, secret); err != nil {
		t.Fatalf("WriteInitialKeyPair() error = %v", err)
	}
	if err := WriteInitialKeyPair(filepath.Join(t.TempDir(), "invalid"), KeyPair{Fingerprint: pair.Fingerprint, PublicArmor: []byte("wrong"), PrivateArmor: pair.PrivateArmor}, secret); err == nil {
		t.Fatal("WriteInitialKeyPair accepted mismatched public key material")
	}
	orphanDirectory := filepath.Join(t.TempDir(), "orphan")
	if err := os.Mkdir(orphanDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanDirectory, "pgp.priv.asc.enc.new"), []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RecoverStagedKeyPair(orphanDirectory, pair.Fingerprint); err == nil {
		t.Fatal("RecoverStagedKeyPair accepted a staged private key without a public key")
	}
}
