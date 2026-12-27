package app

import (
	"net/url"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
)

func TestConfiguredLogSecretsCollectsCredentialsAndDatabaseURL(t *testing.T) {
	databaseURL := (&url.URL{Scheme: "postgres", User: url.UserPassword("db-user", "db-password"), Host: "db.example.test", Path: "/app"}).String()
	configuration := &config.ServerConfig{
		Security: config.SecurityConfig{EncryptionKey: "configured-encryption-secret"},
		Server: config.ServerSettings{
			Token:    "configured-operator-token",
			Database: config.DatabaseConfig{URL: databaseURL},
		},
	}
	secrets := strings.Join(configuredLogSecrets(configuration), "|")
	for _, expected := range []string{"configured-encryption-secret", "configured-operator-token", databaseURL} {
		if !strings.Contains(secrets, expected) {
			t.Errorf("configuredLogSecrets() omits %q: %s", expected, secrets)
		}
	}
}
