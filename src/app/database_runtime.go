package app

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/server"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

type preparedDatabaseRuntime struct {
	installationSecret         []byte
	previousInstallationSecret []byte
	previousInstallationUntil  time.Time
	encryptionKey              []byte
	previousEncryptionKey      []byte
	previousEncryptionUntil    time.Time
	tokenManager               *token.Manager
	activeEncryptionKey        string
}

func (prepared *preparedDatabaseRuntime) wipeSecrets() {
	if prepared == nil {
		return
	}
	for _, secret := range [][]byte{prepared.installationSecret, prepared.previousInstallationSecret, prepared.encryptionKey, prepared.previousEncryptionKey} {
		for index := range secret {
			secret[index] = 0
		}
	}
}

func prepareDatabaseRuntime(ctx context.Context, candidate, stableStore *database.Store, configuration *config.ServerConfig, recordSpecVersion bool, commitID string, locks ...*startupInstanceLock) (preparedResult *preparedDatabaseRuntime, resultErr error) {
	var installationSecret, previousInstallationSecret []byte
	var encryptionKey, previousEncryptionKey []byte
	var err error
	defer func() {
		if resultErr != nil {
			for _, secret := range [][]byte{installationSecret, previousInstallationSecret, encryptionKey, previousEncryptionKey} {
				for index := range secret {
					secret[index] = 0
				}
			}
		}
	}()
	if candidate == nil || stableStore == nil || configuration == nil {
		return nil, fmt.Errorf("database initialization inputs are unavailable")
	}
	offlineMirror := candidate.IsRemoteFallback()
	if !offlineMirror {
		var startupLock *startupInstanceLock
		if len(locks) > 0 {
			startupLock = locks[0]
		}
		resetDatabase, err := resetConnectedDatabase(ctx, candidate, configuration, startupLock)
		if err != nil {
			return nil, fmt.Errorf("check connected database reset cutoff: %w", err)
		}
		recordSpecVersion = recordSpecVersion || resetDatabase
		if err := candidate.EnsureSchema(ctx); err != nil {
			return nil, fmt.Errorf("initialize application database schema: %w", err)
		}
		if err := candidate.RunMigrations(ctx); err != nil {
			return nil, fmt.Errorf("run specification migrations: %w", err)
		}
		if recordSpecVersion {
			if err := candidate.EnsureSpecVersion(ctx, configuration.Server.SpecVersion); err != nil {
				return nil, fmt.Errorf("record application specification version: %w", err)
			}
		}
	}
	if err := candidate.VerifyIntegrity(ctx); err != nil {
		return nil, fmt.Errorf("verify application database integrity: %w", err)
	}
	if !offlineMirror {
		if err := recoverSecretRotations(ctx, candidate, configuration); err != nil {
			return nil, fmt.Errorf("recover secret rotation: %w", err)
		}
		if err := maintainAutomaticSecretLifecycle(ctx, candidate, configuration.Server.TokenCreated); err != nil {
			return nil, fmt.Errorf("initialize automatic secret lifecycle: %w", err)
		}
		if err := candidate.EnsurePGPSchema(ctx); err != nil {
			return nil, fmt.Errorf("initialize PGP metadata: %w", err)
		}
	}
	pgpMetadata, err := candidate.PGPMetadata(ctx)
	if err != nil {
		return nil, fmt.Errorf("load PGP metadata: %w", err)
	}
	committedPGPFingerprint := ""
	if pgpMetadata != nil {
		committedPGPFingerprint = pgpMetadata.Fingerprint
	}
	pgpDirectory := filepath.Join(paths.GetConfigDir(), "security")
	if err := pgp.RecoverStagedKeyPair(pgpDirectory, committedPGPFingerprint); err != nil {
		log.Printf("WARN PGP staged-key recovery failed; PGP operations remain unavailable: %v", err)
	}
	if pgpMetadata != nil && !pgpMetadata.Revoked {
		publicKey, readErr := os.ReadFile(filepath.Join(pgpDirectory, "pgp.pub.asc"))
		fingerprint, fingerprintErr := pgp.Fingerprint(publicKey)
		if readErr != nil || fingerprintErr != nil || fingerprint != pgpMetadata.Fingerprint {
			log.Printf("WARN active PGP key does not match stored metadata; PGP operations remain unavailable")
		}
	}
	installationSecretText, err := candidate.Secret(ctx, "installation_secret")
	if err != nil {
		return nil, fmt.Errorf("load installation secret: %w", err)
	}
	installationSecret, err = base64.StdEncoding.DecodeString(installationSecretText)
	if err != nil || len(installationSecret) != 32 {
		return nil, fmt.Errorf("installation secret is invalid")
	}
	var previousInstallationUntil time.Time
	if previousText, exists, previousErr := candidate.OptionalSecret(ctx, "installation_secret_previous"); previousErr != nil {
		return nil, fmt.Errorf("load previous installation secret: %w", previousErr)
	} else if exists {
		untilText, untilExists, untilErr := candidate.OptionalSecret(ctx, "installation_secret_previous_until")
		if untilErr != nil || !untilExists {
			return nil, fmt.Errorf("load installation secret grace period")
		}
		previousInstallationSecret, err = base64.StdEncoding.DecodeString(previousText)
		if err != nil || len(previousInstallationSecret) != 32 {
			return nil, fmt.Errorf("previous installation secret is invalid")
		}
		previousInstallationUntil, err = time.Parse(time.RFC3339Nano, untilText)
		if err != nil {
			return nil, fmt.Errorf("previous installation secret is invalid")
		}
	}
	if !offlineMirror && configuration.Server.TokenCreated {
		if err := auditSecretGenerated(candidate, "server.operator_token"); err != nil {
			return nil, fmt.Errorf("record generated secret audit event: %w", err)
		}
	}
	if !offlineMirror && configuration.Server.Security.EncryptionKeyCreated {
		if err := auditSecretGenerated(candidate, "security.encryption_key"); err != nil {
			return nil, fmt.Errorf("record generated secret audit event: %w", err)
		}
	}
	for _, serviceName := range []string{"prometheus", "grafana", "loki"} {
		if offlineMirror {
			break
		}
		if configuration.Server.Metrics.TokenCreated[serviceName] {
			if err := auditSecretGenerated(candidate, metricsTokenAuditKey(serviceName)); err != nil {
				return nil, fmt.Errorf("record generated metrics secret audit event: %w", err)
			}
		}
	}
	roles := []struct {
		name   string
		config config.ContactRoleConfig
	}{
		{name: "admin", config: configuration.Contact.Admin},
		{name: "security", config: configuration.Contact.Security},
		{name: "abuse", config: configuration.Contact.Abuse},
		{name: "general", config: configuration.Contact.General},
	}
	for _, role := range roles {
		if offlineMirror {
			break
		}
		transports := make([]string, 0, len(role.config.WebhookSecretsCreated))
		for transport, created := range role.config.WebhookSecretsCreated {
			if created {
				transports = append(transports, transport)
			}
		}
		sort.Strings(transports)
		for _, transport := range transports {
			key := "contact." + role.name + ".webhooks_" + transport + "_secret"
			if err := auditSecretGenerated(candidate, key); err != nil {
				return nil, fmt.Errorf("record generated contact webhook secret audit event: %w", err)
			}
		}
	}
	encryptionKey, err = base64.StdEncoding.DecodeString(configuration.Server.Security.EncryptionKey)
	if err != nil || len(encryptionKey) != 32 {
		return nil, fmt.Errorf("token encryption key is invalid")
	}
	manager, err := token.NewManager(stableStore, encryptionKey, configuration.Server.Tokens.MaxLinked)
	if err != nil {
		for index := range encryptionKey {
			encryptionKey[index] = 0
		}
		return nil, fmt.Errorf("initialize token manager: %w", err)
	}
	previousEncryptionKey, previousEncryptionUntil, err := loadPreviousEncryptionKey(ctx, candidate, encryptionKey)
	if err != nil {
		for index := range encryptionKey {
			encryptionKey[index] = 0
		}
		return nil, fmt.Errorf("load previous encryption key: %w", err)
	}
	return &preparedDatabaseRuntime{
		installationSecret: installationSecret, previousInstallationSecret: previousInstallationSecret,
		previousInstallationUntil: previousInstallationUntil, encryptionKey: encryptionKey,
		previousEncryptionKey: previousEncryptionKey, previousEncryptionUntil: previousEncryptionUntil,
		tokenManager: manager, activeEncryptionKey: configuration.Server.Security.EncryptionKey,
	}, nil
}

func metricsTokenAuditKey(service string) string {
	if service == "loki" {
		return "metric.loki.status_token"
	}
	return "metric." + service + ".token"
}

func activateDatabaseRuntime(stableStore *database.Store, prepared *preparedDatabaseRuntime, cookieName, cookieMaxAge, commitID string) {
	if prepared == nil {
		return
	}
	server.SetSecurityInstallationSecret(prepared.installationSecret)
	server.SetContactSecret(prepared.installationSecret)
	if len(prepared.previousInstallationSecret) == 32 {
		server.SetPreviousInstallationSecret(prepared.previousInstallationSecret, prepared.previousInstallationUntil)
	} else {
		server.SetPreviousInstallationSecret(nil, time.Time{})
	}
	server.SetSecurityReportStorage(stableStore, prepared.encryptionKey)
	server.SetSecurityReportCommitHash(commitID)
	if len(prepared.previousEncryptionKey) == 32 {
		prepared.tokenManager.SetPreviousKey(prepared.previousEncryptionKey, prepared.previousEncryptionUntil)
		server.SetPreviousSecurityReportKey(prepared.previousEncryptionKey, prepared.previousEncryptionUntil)
	} else {
		server.SetPreviousSecurityReportKey(nil, time.Time{})
	}
	server.SetContactCaptchaStorage(stableStore)
	server.SetTokenManager(prepared.tokenManager, cookieName, cookieMaxAge)
	for _, secret := range [][]byte{prepared.installationSecret, prepared.previousInstallationSecret, prepared.encryptionKey, prepared.previousEncryptionKey} {
		for index := range secret {
			secret[index] = 0
		}
	}
}
