package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"time"

	database "github.com/apimgr/jokes/src/server/store"
)

func notifySSLExpiry(store *database.Store, expiry time.Time, domain string, notify func(string, string, string, string, map[string]any)) error {
	now := time.Now().UTC()
	if !expiry.After(now) {
		return nil
	}
	days := certificateDaysRemaining(expiry, now)
	switch days {
	case "30", "14":
		log.Printf("WARN ssl.expiring domain=%q days=%s expires_at=%s", domain, days, expiry.UTC().Format(time.RFC3339))
		return nil
	case "7", "3", "1":
	default:
		return nil
	}
	if store != nil {
		notified, err := claimSSLExpiryNotice(store, domain, expiry, days)
		if err != nil {
			return err
		}
		if !notified {
			return nil
		}
	}
	if notify != nil {
		text := fmt.Sprintf("The TLS certificate for %s expires in %s days.", domain, days)
		notify("ssl.expiring", "SSL certificate expiring", text, "warning", map[string]any{
			"fqdn": domain, "expires_in": days, "expiry_date": expiry.UTC().Format(time.RFC3339),
		})
	}
	return nil
}

func claimSSLExpiryNotice(store *database.Store, domain string, expiry time.Time, days string) (bool, error) {
	if store == nil {
		return false, fmt.Errorf("SSL expiry notification state requires a database")
	}
	key := sha256.Sum256([]byte(domain))
	name := "ssl_expiry_notice_" + hex.EncodeToString(key[:]) + "_" + days
	value := expiry.UTC().Format(time.RFC3339Nano)
	claimed := false
	err := store.Write(context.Background(), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(context.Background(), `INSERT INTO app_secrets(name, value, updated_at) VALUES(?, ?, ?)
			ON CONFLICT(name) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at
			WHERE app_secrets.value <> excluded.value`, name, value, time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		claimed = rows > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("claim SSL expiry notification: %w", err)
	}
	return claimed, nil
}
