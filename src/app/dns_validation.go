package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/apimgr/jokes/src/config"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/ssl"
)

const dnsValidationSecretName = "dns_validated_at"

func saveDNSValidationTime(store *database.Store, validatedAt time.Time) error {
	if store == nil {
		return fmt.Errorf("DNS validation state requires a database")
	}
	ctx := context.Background()
	return store.Write(ctx, func(tx *sql.Tx) error {
		if validatedAt.IsZero() {
			_, err := tx.ExecContext(ctx, `DELETE FROM app_secrets WHERE name = ?`, dnsValidationSecretName)
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			dnsValidationSecretName, validatedAt.UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

func persistDNSCertificateUpdate(store *database.Store, manager *ssl.Manager) error {
	if manager != nil && manager.ConsumeDNSCertificateUpdate() {
		return saveDNSValidationTime(store, time.Now().UTC())
	}
	return nil
}

func clearDNSValidationOnConfigChange(store *database.Store, previous, next *config.ServerConfig) error {
	if previous == nil || next == nil {
		return nil
	}
	oldSettings := previous.Server.SSL.LetsEncrypt
	newSettings := next.Server.SSL.LetsEncrypt
	if oldSettings.DNSProvider == newSettings.DNSProvider && equalStringValues(oldSettings.DNSCredentials, newSettings.DNSCredentials) {
		return nil
	}
	return saveDNSValidationTime(store, time.Time{})
}

func equalStringValues(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}
