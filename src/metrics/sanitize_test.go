package metrics

import (
	"strings"
	"testing"
)

func TestSanitizeLogMessageRedactsCredentialsNetworkAndPaths(t *testing.T) {
	input := `Authorization: Bearer abc.def token=private 192.168.1.20 [fd00::1] /var/lib/jokes/server.db C:\Users\alice\private.txt`
	got := SanitizeLogMessage(input)
	for _, forbidden := range []string{"abc.def", "token=private", "192.168.1.20", "fd00::1", "/var/lib/jokes/server.db", `C:\Users\alice\private.txt`} {
		if strings.Contains(got, forbidden) {
			t.Errorf("sanitized log retains %q: %s", forbidden, got)
		}
	}
	for _, expected := range []string{"[REDACTED]", "[redacted]"} {
		if !strings.Contains(got, expected) {
			t.Errorf("sanitized log omits %q: %s", expected, got)
		}
	}
}

func TestSanitizeLogMessageWithSecretsRedactsConfiguredValues(t *testing.T) {
	got := SanitizeLogMessageWithSecrets("startup database_password=custom-db-secret", []string{"custom-db-secret"})
	if strings.Contains(got, "custom-db-secret") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("configured secret was not redacted: %s", got)
	}
}

func TestSanitizeLogMessagePreservesBenignStructuredAndURLFields(t *testing.T) {
	input := `service=api url=https://docs.example.test/config/guide?token=secret public_ip=8.8.8.8 state=[redacted]`
	got := SanitizeLogMessage(input)
	for _, expected := range []string{"service=api", "https://docs.example.test/config/guide", "8.8.8.8", "state=[redacted]"} {
		if !strings.Contains(got, expected) {
			t.Errorf("sanitizer corrupted benign field %q: %s", expected, got)
		}
	}
	if strings.Contains(got, "token=secret") {
		t.Errorf("sanitizer retained URL credential: %s", got)
	}
}

func TestSanitizeLogMessageRedactsPrivateIPFamilies(t *testing.T) {
	input := `10.0.0.8 172.16.0.1 172.31.255.254 127.0.0.1 169.254.2.3 ::1 [fe80::1] [fd12:3456::2]`
	got := SanitizeLogMessage(input)
	for _, forbidden := range []string{"10.0.0.8", "172.16.0.1", "172.31.255.254", "127.0.0.1", "169.254.2.3", "::1", "fe80::1", "fd12:3456::2"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("sanitizer retained private address %q: %s", forbidden, got)
		}
	}
	if !strings.Contains(got, "[redacted]") {
		t.Fatalf("sanitizer did not redact private addresses: %s", got)
	}
}
