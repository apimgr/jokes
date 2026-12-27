package app

import (
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
)

func TestConfiguredLogSecretsCollectsCredentialsAndDatabaseURL(t *testing.T) {
	configuration := &config.ServerConfig{
		Security: config.SecurityConfig{EncryptionKey: "configured-encryption-secret"},
		Server: config.ServerSettings{
			Token:    "configured-operator-token",
			Database: config.DatabaseConfig{URL: "postgres://db-user:db-password@db.example.test/app"},
		},
	}
	secrets := strings.Join(configuredLogSecrets(configuration), "|")
	for _, expected := range []string{"configured-encryption-secret", "configured-operator-token", "postgres://db-user:db-password@db.example.test/app"} {
		if !strings.Contains(secrets, expected) {
			t.Errorf("configuredLogSecrets() omits %q: %s", expected, secrets)
		}
	}
}
