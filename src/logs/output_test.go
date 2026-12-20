package logs

import (
	"bytes"
	"strings"
	"testing"
)

func TestSanitizeLogBytesRemovesCredentialsAndControls(t *testing.T) {
	got := string(sanitizeLogBytes([]byte("INFO request token=private session=browser\x1b[31m\x01\n")))
	for _, secret := range []string{"private", "browser", "\x1b", "\x01"} {
		if strings.Contains(got, secret) {
			t.Fatalf("sanitized log retained %q: %q", secret, got)
		}
	}
	if !bytes.Contains([]byte(got), []byte("token=[REDACTED]")) || !strings.HasSuffix(got, "\n") {
		t.Fatalf("sanitized log = %q, want redaction and trailing newline", got)
	}
}
