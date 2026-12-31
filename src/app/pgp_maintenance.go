package app

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

func handlePGPMaintenance(args []string) {
	if len(args) == 0 {
		exitWithErrorf("%s", serverUsage("%s --maintenance pgp <generate|rotate|publish|export|import|delete>", binaryName()))
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		exitWithErrorf("load configuration: %v", err)
	}
	if !authorizeSecurityMaintenance(configuration) {
		exitWithErrorf("PGP maintenance requires server.operator_token or root")
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		exitWithErrorf("open application database: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		exitWithErrorf("initialize application database: %v", err)
	}
	if err := store.EnsurePGPSchema(context.Background()); err != nil {
		exitWithErrorf("initialize PGP metadata: %v", err)
	}
	secret := readInstallationSecret(store)
	defer wipePGPBytes(secret)
	directory := filepath.Join(paths.GetConfigDir(), "security")
	metadata, err := store.PGPMetadata(context.Background())
	if err != nil {
		exitWithErrorf("read PGP metadata: %v", err)
	}
	switch strings.ToLower(args[0]) {
	case "generate":
		if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp generate", binaryName()))
		}
		if metadata != nil && !metadata.Revoked {
			exitWithErrorf("a PGP keypair already exists; use rotate or delete")
		}
		pair := generatePGPKey(configuration)
		if err := commitPGPKeypair(store, directory, pair, secret, nil); err != nil {
			exitWithErrorf("generate PGP keypair: %v", err)
		}
		if err := publishPGPKey(context.Background(), store, configuration, directory, pair); err != nil {
			log.Printf("WARN PGP keyserver publication failed")
		}
		_, _ = consolePrintf("%s\n", serverTF("pgp.generated", map[string]string{"fingerprint": pair.Fingerprint}))
	case "rotate":
		if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp rotate", binaryName()))
		}
		oldPrivate := loadActivePGPPrivate(directory, secret)
		defer wipePGPBytes(oldPrivate)
		pair := generatePGPKey(configuration)
		if err := rotatePGPKeypair(store, directory, pair, oldPrivate, secret, metadata); err != nil {
			exitWithErrorf("rotate PGP keypair: %v", err)
		}
		if err := publishPGPKey(context.Background(), store, configuration, directory, pair); err != nil {
			log.Printf("WARN PGP keyserver publication failed")
		}
		_, _ = consolePrintf("%s\n", serverTF("pgp.rotated", map[string]string{"fingerprint": pair.Fingerprint}))
	case "publish":
		if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp publish", binaryName()))
		}
		publicKey := readPGPPublicKey(directory)
		fingerprint, err := pgp.Fingerprint(publicKey)
		if err != nil {
			exitWithErrorf("read active PGP public key: %v", err)
		}
		pair := pgp.KeyPair{PublicArmor: publicKey, Fingerprint: fingerprint}
		if err := publishPGPKey(context.Background(), store, configuration, directory, pair); err != nil {
			exitWithErrorf("publish PGP key: %v", err)
		}
		_, _ = consolePrintln(serverT("pgp.publication_checked"))
	case "export":
		handlePGPExport(args[1:], configuration, store, directory, secret)
	case "import":
		if len(args) != 2 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp import FILE", binaryName()))
		}
		if err := confirmSensitivePGPOperation(configuration, "IMPORT PGP KEY"); err != nil {
			exitWithErrorf("PGP import cancelled: %v", err)
		}
		armor, err := readPrivatePGPFile(args[1])
		if err != nil {
			exitWithErrorf("read PGP private key: %v", err)
		}
		identity := pgp.NewKeyIdentity("Jokes", configuration.Contact.Security.Email)
		pair, mismatch, err := pgp.ImportPrivate(armor, nil, identity)
		if err != nil {
			passphrase, promptErr := readSecretPrompt(serverT("setup.prompts.private_key_passphrase"))
			if promptErr != nil {
				exitWithErrorf("read private-key passphrase: %v", promptErr)
			}
			pair, mismatch, err = pgp.ImportPrivate(armor, []byte(passphrase), identity)
		}
		wipePGPBytes(armor)
		if err != nil {
			exitWithErrorf("import PGP private key: %v", err)
		}
		if mismatch {
			log.Printf("WARN imported PGP identity does not match configured security identity")
			if err := confirmTypedPGPText(serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": "IMPORT ANYWAY"}), "IMPORT ANYWAY"); err != nil {
				exitWithErrorf("PGP import cancelled")
			}
		}
		if metadata != nil && !metadata.Revoked {
			oldPrivate := loadActivePGPPrivate(directory, secret)
			defer wipePGPBytes(oldPrivate)
			if err := rotatePGPKeypair(store, directory, pair, oldPrivate, secret, metadata); err != nil {
				exitWithErrorf("import PGP key: %v", err)
			}
		} else if err := commitPGPKeypair(store, directory, pair, secret, nil); err != nil {
			exitWithErrorf("import PGP key: %v", err)
		}
		_, _ = consolePrintf("%s\n", serverTF("pgp.imported", map[string]string{"fingerprint": pair.Fingerprint}))
	case "delete":
		if len(args) != 1 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp delete", binaryName()))
		}
		_, _ = consoleFprintln(os.Stderr, serverT("pgp.delete_warning"))
		if err := confirmSensitivePGPOperation(configuration, "DELETE PGP KEY"); err != nil {
			exitWithErrorf("PGP deletion cancelled: %v", err)
		}
		for _, name := range []string{"pgp.pub.asc", "pgp.priv.asc.enc", "pgp.priv.old.asc.enc", "pgp.pub.asc.new", "pgp.priv.asc.enc.new", "pgp.pub.asc.sig", "pgp.pub.asc.sig.new"} {
			if err := os.Remove(filepath.Join(directory, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				exitWithErrorf("remove PGP key material: %v", err)
			}
		}
		configuration.Web.Security.PublishPGPKey = boolConfigPointer(false)
		if err := config.SavePublishPGPKey(false); err != nil {
			exitWithErrorf("disable PGP key publication: %v", err)
		}
		if err := store.RevokePGPKey(context.Background()); err != nil {
			exitWithErrorf("record PGP key deletion: %v", err)
		}
		_, _ = consolePrintln(serverT("pgp.deleted"))
	default:
		exitWithErrorf("%s", serverTF("pgp.unknown_action", map[string]string{"action": args[0]}))
	}
}

func handlePGPExport(args []string, configuration *config.ServerConfig, store *database.Store, directory string, secret []byte) {
	if len(args) == 0 {
		exitWithErrorf("%s", serverUsage("%s --maintenance pgp export <public [path]|private path>", binaryName()))
	}
	switch strings.ToLower(args[0]) {
	case "public":
		if len(args) > 2 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp export public [path]", binaryName()))
		}
		publicKey := readPGPPublicKey(directory)
		if len(args) == 1 {
			_, _ = os.Stdout.Write(publicKey)
			return
		}
		writePGPExport(args[1], publicKey)
		_, _ = consolePrintf("%s\n", serverTF("pgp.public_exported", map[string]string{"path": args[1]}))
	case "private":
		if len(args) != 2 {
			exitWithErrorf("%s", serverUsage("%s --maintenance pgp export private PATH", binaryName()))
		}
		if err := confirmSensitivePGPOperation(configuration, "EXPORT PGP PRIVATE KEY"); err != nil {
			exitWithErrorf("private-key export cancelled: %v", err)
		}
		reason, err := readSecretPrompt(serverT("setup.prompts.private_key_export_reason"))
		if err != nil || strings.TrimSpace(reason) == "" {
			exitWithErrorf("a reason is required for private-key export")
		}
		current, err := user.Current()
		if err != nil {
			exitWithErrorf("identify operator for export audit")
		}
		privateKey := loadActivePGPPrivate(directory, secret)
		defer wipePGPBytes(privateKey)
		if err := store.RecordPGPPrivateExport(context.Background(), current.Username, time.Now().UTC()); err != nil {
			exitWithErrorf("private-key export rate limit: %v", err)
		}
		if err := recordPGPExportAudit(configuration, current.Username, reason); err != nil {
			exitWithErrorf("record private-key export audit event: %v", err)
		}
		writePGPExport(args[1], privateKey)
		_, _ = consolePrintf("%s\n", serverTF("pgp.private_exported", map[string]string{"path": args[1]}))
	default:
		exitWithErrorf("%s", serverTF("pgp.unknown_export_type", map[string]string{"type": args[0]}))
	}
}

func generatePGPKey(configuration *config.ServerConfig) pgp.KeyPair {
	identity := pgp.NewKeyIdentity("Jokes", configuration.Contact.Security.Email)
	pair, err := pgp.Generate(identity, time.Now().UTC())
	if err != nil {
		exitWithErrorf("generate PGP keypair: %v", err)
	}
	return pair
}

func commitPGPKeypair(store *database.Store, directory string, pair pgp.KeyPair, secret []byte, rotateTransform func([]byte) ([]byte, error)) error {
	if err := pgp.StageKeyPair(directory, pair, secret); err != nil {
		return err
	}
	metadata := database.PGPKeyMetadata{Fingerprint: pair.Fingerprint, CreatedAt: pair.CreatedAt, ExpiresAt: pair.ExpiresAt, Published: []database.PGPKeyserverPublication{}}
	var err error
	if rotateTransform == nil {
		err = store.SetPGPMetadata(context.Background(), metadata)
	} else {
		err = store.RotatePGPReports(context.Background(), metadata, rotateTransform)
	}
	if err != nil {
		removeStagedPGPFiles(directory)
		return err
	}
	if err := pgp.InstallStagedKeyPair(directory); err != nil {
		return fmt.Errorf("install committed PGP keypair; startup recovery will retry: %w", err)
	}
	return nil
}

func rotatePGPKeypair(store *database.Store, directory string, pair pgp.KeyPair, oldPrivate, secret []byte, oldMetadata *database.PGPKeyMetadata) error {
	if oldMetadata == nil || oldMetadata.Revoked || len(oldPrivate) == 0 {
		return errors.New("active PGP private key is unavailable")
	}
	readPGPPublicKey(directory)
	signature, err := pgp.SignRotatedPublicKey(oldPrivate, pair.PublicArmor)
	if err != nil {
		return fmt.Errorf("sign rotated public key: %w", err)
	}
	transform := func(ciphertext []byte) ([]byte, error) {
		plaintext, err := pgp.Decrypt(oldPrivate, ciphertext)
		if err != nil {
			return nil, err
		}
		defer wipePGPBytes(plaintext)
		return pgp.Encrypt(pair.PublicArmor, plaintext)
	}
	if err := pgp.StageKeyPair(directory, pair, secret); err != nil {
		return err
	}
	if err := pgp.StageRotatedPublicKeySignature(directory, signature); err != nil {
		removeStagedPGPFiles(directory)
		return err
	}
	metadata := database.PGPKeyMetadata{Fingerprint: pair.Fingerprint, CreatedAt: pair.CreatedAt, ExpiresAt: pair.ExpiresAt, Published: []database.PGPKeyserverPublication{}}
	if err := store.RotatePGPReports(context.Background(), metadata, transform); err != nil {
		removeStagedPGPFiles(directory)
		return err
	}
	if err := pgp.InstallStagedKeyPair(directory); err != nil {
		return fmt.Errorf("install committed PGP keypair; startup recovery will retry: %w", err)
	}
	wipePGPBytes(signature)
	return nil
}

func publishPGPKey(ctx context.Context, store *database.Store, configuration *config.ServerConfig, directory string, pair pgp.KeyPair) error {
	statePath := filepath.Join(directory, "keyservers.state")
	attempts, err := pgp.Publish(ctx, statePath, pair.Fingerprint, pair.PublicArmor, configuration.Web.Security.Keyservers, time.Now().UTC())
	if err != nil {
		return err
	}
	for _, attempt := range attempts {
		if !attempt.PublishedAt.IsZero() {
			if err := store.RecordPGPKeyserverPublication(ctx, pair.Fingerprint, attempt.Host, attempt.PublishedAt); err != nil {
				return err
			}
		}
		if !attempt.PublishedAt.IsZero() {
			log.Printf("INFO security.pgp_keyserver_published host=%s", attempt.Host)
		} else if attempt.FinalError != "" || attempt.Attempts > 0 {
			log.Printf("WARN security.pgp_keyserver_pending host=%s attempts=%d", attempt.Host, attempt.Attempts)
		}
	}
	return nil
}

func retryPGPKeyserverPublications(ctx context.Context, store *database.Store, directory string) error {
	metadata, err := store.PGPMetadata(ctx)
	if err != nil || metadata == nil || metadata.Revoked {
		return err
	}
	publicKeyPath := filepath.Join(directory, "pgp.pub.asc")
	publicKey, err := os.ReadFile(publicKeyPath)
	if err != nil {
		return fmt.Errorf("read active PGP public key for keyserver retry")
	}
	fingerprint, err := pgp.Fingerprint(publicKey)
	if err != nil || fingerprint != metadata.Fingerprint {
		return errors.New("active PGP public key does not match metadata")
	}
	results, err := pgp.RetryDue(ctx, filepath.Join(directory, "keyservers.state"), map[string][]byte{fingerprint: publicKey}, time.Now().UTC())
	if err != nil {
		return err
	}
	for _, attempt := range results {
		if !attempt.PublishedAt.IsZero() {
			if err := store.RecordPGPKeyserverPublication(ctx, attempt.Fingerprint, attempt.Host, attempt.PublishedAt); err != nil {
				return err
			}
			log.Printf("INFO security.pgp_keyserver_published host=%s", attempt.Host)
		}
	}
	return nil
}

func loadActivePGPPrivate(directory string, secret []byte) []byte {
	path := filepath.Join(directory, "pgp.priv.asc.enc")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		exitWithErrorf("active encrypted PGP private key is unavailable or unsafe")
	}
	ciphertext, err := os.ReadFile(path)
	if err != nil {
		exitWithErrorf("read active encrypted PGP private key")
	}
	privateKey, err := pgp.DecryptPrivate(ciphertext, secret)
	wipePGPBytes(ciphertext)
	if err != nil {
		exitWithErrorf("decrypt active PGP private key: %v", err)
	}
	return privateKey
}

func readPGPPublicKey(directory string) []byte {
	path := filepath.Join(directory, "pgp.pub.asc")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 {
		exitWithErrorf("active PGP public key is unavailable or unsafe")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		exitWithErrorf("read active PGP public key")
	}
	return data
}

func readPrivatePGPFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() <= 0 || info.Size() > 1024*1024 {
		return nil, errors.New("private-key input must be a regular file no larger than 1 MiB")
	}
	return os.ReadFile(path)
}

func writePGPExport(path string, data []byte) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		exitWithErrorf("create PGP export: %v", err)
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		exitWithErrorf("secure PGP export")
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		exitWithErrorf("write PGP export")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		exitWithErrorf("sync PGP export")
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		exitWithErrorf("close PGP export")
	}
}

func confirmSensitivePGPOperation(configuration *config.ServerConfig, phrase string) error {
	if !paths.IsSystemMode() {
		provided, err := readSecretPrompt(serverT("setup.prompts.operator_token_again"))
		if err != nil || !token.ConstantTimeEqual(provided, configuration.Server.Token) {
			return errors.New("operator token confirmation failed")
		}
	}
	return confirmTypedPGPText(serverTF("setup.prompts.typed_confirmation", map[string]string{"phrase": phrase}), phrase)
}

func confirmTypedPGPText(prompt, expected string) error {
	provided, err := readSecretPrompt(prompt)
	if err != nil || subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		return errors.New("typed confirmation did not match")
	}
	return nil
}

func recordPGPExportAudit(configuration *config.ServerConfig, operator, reason string) error {
	policy := configuration.Server.Logs.Effective("audit")
	filename := policy.Filename
	if filename == "" {
		filename = "audit.log"
	}
	if filepath.Base(filename) != filename || filename == "." || filename == ".." {
		return errors.New("invalid audit log filename")
	}
	writer, err := auditlog.Open(filepath.Join(paths.GetLogDir(), filename), auditlog.AuditLogOptions{})
	if err != nil {
		return fmt.Errorf("open audit log")
	}
	defer func() { _ = writer.Close() }()
	_, err = writer.Append(pgpPrivateExportAuditEvent(operator, reason))
	return err
}

func pgpPrivateExportAuditEvent(operator, reason string) auditlog.Event {
	operator = strings.TrimSpace(operator)
	return auditlog.Event{
		Event: "security.private_key_exported", Category: "security", Severity: "critical",
		Actor: auditlog.Actor{Type: "operator", ID: operator}, Source: "cli", Result: "success",
		Details: map[string]any{"operator": operator, "ip": "local", "reason": strings.TrimSpace(reason)},
	}
}

func readInstallationSecret(store *database.Store) []byte {
	encoded, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		exitWithErrorf("load installation secret")
	}
	secret, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(secret) != 32 {
		exitWithErrorf("invalid installation secret")
	}
	return secret
}

func wipePGPBytes(data []byte) {
	for index := range data {
		data[index] = 0
	}
}

func removeStagedPGPFiles(directory string) {
	for _, name := range []string{"pgp.pub.asc.new", "pgp.priv.asc.enc.new", "pgp.pub.asc.sig.new"} {
		_ = os.Remove(filepath.Join(directory, name))
	}
}

func boolConfigPointer(value bool) *bool { return &value }
