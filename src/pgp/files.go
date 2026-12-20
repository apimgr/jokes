package pgp

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// StageKeyPair writes a complete encrypted keypair beside the active files before a rotation transaction.
func StageKeyPair(directory string, pair KeyPair, installationSecret []byte) error {
	if _, err := DecodeFingerprint(pair.Fingerprint); err != nil {
		return err
	}
	actual, err := Fingerprint(pair.PublicArmor)
	if err != nil || actual != pair.Fingerprint {
		return errors.New("staged keypair fingerprint mismatch")
	}
	private, err := EncryptPrivate(pair.PrivateArmor, installationSecret)
	if err != nil {
		return err
	}
	if err := secureKeyDirectory(directory); err != nil {
		return err
	}
	if err := atomicSecureWrite(filepath.Join(directory, "pgp.pub.asc.new"), pair.PublicArmor); err != nil {
		return err
	}
	if err := atomicSecureWrite(filepath.Join(directory, "pgp.priv.asc.enc.new"), private); err != nil {
		_ = os.Remove(filepath.Join(directory, "pgp.pub.asc.new"))
		return err
	}
	return nil
}

// StageRotatedPublicKeySignature securely stages the retiring key's detached signature.
func StageRotatedPublicKeySignature(directory string, signature []byte) error {
	if len(signature) == 0 || len(signature) > 128*1024 {
		return errors.New("invalid rotated-key signature")
	}
	if err := secureKeyDirectory(directory); err != nil {
		return err
	}
	return atomicSecureWrite(filepath.Join(directory, "pgp.pub.asc.sig.new"), signature)
}

// InstallStagedKeyPair commits staged files after the database fingerprint marker changed.
func InstallStagedKeyPair(directory string) error {
	if err := secureKeyDirectory(directory); err != nil {
		return err
	}
	publicStaged := filepath.Join(directory, "pgp.pub.asc.new")
	privateStaged := filepath.Join(directory, "pgp.priv.asc.enc.new")
	publicActive := filepath.Join(directory, "pgp.pub.asc")
	privateActive := filepath.Join(directory, "pgp.priv.asc.enc")
	privateOld := filepath.Join(directory, "pgp.priv.old.asc.enc")
	if stagedInfo, err := os.Lstat(privateStaged); err == nil {
		if !stagedInfo.Mode().IsRegular() || stagedInfo.Mode()&os.ModeSymlink != 0 || stagedInfo.Mode().Perm() != 0o600 {
			return errors.New("staged PGP private key is unsafe")
		}
		if _, activeErr := os.Lstat(privateActive); activeErr == nil {
			if err := os.Remove(privateOld); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove previous retired PGP private key: %w", err)
			}
			if err := os.Rename(privateActive, privateOld); err != nil {
				return fmt.Errorf("retire previous PGP private key: %w", err)
			}
			if err := os.Chtimes(privateOld, time.Now(), time.Now()); err != nil {
				return fmt.Errorf("set retired PGP key timestamp: %w", err)
			}
		} else if !errors.Is(activeErr, os.ErrNotExist) {
			return fmt.Errorf("inspect active PGP private key: %w", activeErr)
		}
		if err := os.Rename(privateStaged, privateActive); err != nil {
			return fmt.Errorf("install staged PGP private key: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect staged PGP private key: %w", err)
	}
	if stagedInfo, err := os.Lstat(publicStaged); err == nil {
		if !stagedInfo.Mode().IsRegular() || stagedInfo.Mode()&os.ModeSymlink != 0 || stagedInfo.Mode().Perm() != 0o600 {
			return errors.New("staged PGP public key is unsafe")
		}
		if err := os.Rename(publicStaged, publicActive); err != nil {
			return fmt.Errorf("install staged PGP public key: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect staged PGP public key: %w", err)
	}
	signatureStaged := filepath.Join(directory, "pgp.pub.asc.sig.new")
	if signatureInfo, err := os.Lstat(signatureStaged); err == nil {
		if !signatureInfo.Mode().IsRegular() || signatureInfo.Mode()&os.ModeSymlink != 0 || signatureInfo.Mode().Perm() != 0o600 || signatureInfo.Size() <= 0 || signatureInfo.Size() > 128*1024 {
			return errors.New("staged PGP rotation signature is unsafe")
		}
		if err := os.Remove(filepath.Join(directory, "pgp.pub.asc.sig")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove previous PGP rotation signature: %w", err)
		}
		if err := os.Rename(signatureStaged, filepath.Join(directory, "pgp.pub.asc.sig")); err != nil {
			return fmt.Errorf("install PGP rotation signature: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect staged PGP rotation signature: %w", err)
	}
	if err := ensurePrivateKeyFile(privateActive); err != nil {
		return err
	}
	if err := ensurePublicKeyFile(publicActive); err != nil {
		return err
	}
	return syncDirectory(directory)
}

// RecoverStagedKeyPair completes a committed file install or discards an uncommitted stage.
func RecoverStagedKeyPair(directory, committedFingerprint string) error {
	if _, err := DecodeFingerprint(committedFingerprint); err != nil && committedFingerprint != "" {
		return err
	}
	publicStaged := filepath.Join(directory, "pgp.pub.asc.new")
	privateStaged := filepath.Join(directory, "pgp.priv.asc.enc.new")
	publicInfo, err := os.Lstat(publicStaged)
	if errors.Is(err, os.ErrNotExist) {
		if _, privateErr := os.Lstat(privateStaged); privateErr == nil {
			return errors.New("staged PGP private key has no public key")
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect staged PGP public key: %w", err)
	}
	if !publicInfo.Mode().IsRegular() || publicInfo.Mode()&os.ModeSymlink != 0 || publicInfo.Mode().Perm() != 0o600 {
		return errors.New("staged PGP public key is unsafe")
	}
	stagedPublic, err := os.ReadFile(publicStaged)
	if err != nil {
		return fmt.Errorf("read staged PGP public key: %w", err)
	}
	stagedFingerprint, err := Fingerprint(stagedPublic)
	if err != nil {
		return errors.New("staged PGP public key is invalid")
	}
	if stagedFingerprint != committedFingerprint {
		if err := os.Remove(publicStaged); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(privateStaged); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(filepath.Join(directory, "pgp.pub.asc.sig.new")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if _, err := os.Lstat(privateStaged); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if errors.Is(err, os.ErrNotExist) {
		activePublic, readErr := os.ReadFile(filepath.Join(directory, "pgp.pub.asc"))
		activeFingerprint, fingerprintErr := Fingerprint(activePublic)
		if readErr != nil || fingerprintErr != nil || activeFingerprint != committedFingerprint {
			return errors.New("committed PGP rotation is missing its staged private key")
		}
	}
	return InstallStagedKeyPair(directory)
}

// WriteInitialKeyPair writes a generated or imported pair without stage suffixes.
func WriteInitialKeyPair(directory string, pair KeyPair, installationSecret []byte) error {
	if _, err := DecodeFingerprint(pair.Fingerprint); err != nil {
		return err
	}
	actual, err := Fingerprint(pair.PublicArmor)
	if err != nil || actual != pair.Fingerprint {
		return errors.New("keypair fingerprint mismatch")
	}
	private, err := EncryptPrivate(pair.PrivateArmor, installationSecret)
	if err != nil {
		return err
	}
	if err := secureKeyDirectory(directory); err != nil {
		return err
	}
	if err := atomicSecureWrite(filepath.Join(directory, "pgp.pub.asc"), pair.PublicArmor); err != nil {
		return err
	}
	if err := atomicSecureWrite(filepath.Join(directory, "pgp.priv.asc.enc"), private); err != nil {
		_ = os.Remove(filepath.Join(directory, "pgp.pub.asc"))
		return err
	}
	return syncDirectory(directory)
}

func secureKeyDirectory(directory string) error {
	if directory == "" || filepath.Clean(directory) == "." {
		return errors.New("invalid PGP key directory")
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return errors.New("create PGP key directory")
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("PGP key directory is unsafe")
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return errors.New("secure PGP key directory")
	}
	info, err = os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errors.New("PGP key directory is unsafe")
	}
	return nil
}

func atomicSecureWrite(path string, data []byte) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".pgp-key-*.tmp")
	if err != nil {
		return errors.New("create temporary PGP key file")
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return errors.New("secure temporary PGP key file")
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return errors.New("write temporary PGP key file")
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return errors.New("sync temporary PGP key file")
	}
	if err := temporary.Close(); err != nil {
		return errors.New("close temporary PGP key file")
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return errors.New("install PGP key file")
	}
	return nil
}

func ensurePrivateKeyFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		return errors.New("active PGP private key is missing or unsafe")
	}
	return nil
}

func ensurePublicKeyFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		return errors.New("active PGP public key is missing or unsafe")
	}
	return nil
}

func syncDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	return file.Sync()
}

// SignRotatedPublicKey signs the next public key with the retiring private key.
func SignRotatedPublicKey(oldPrivateArmor, newPublicArmor []byte) ([]byte, error) {
	if _, err := Fingerprint(newPublicArmor); err != nil {
		return nil, err
	}
	return SignDetached(oldPrivateArmor, bytes.TrimSpace(newPublicArmor))
}
