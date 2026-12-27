package logs

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/config"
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

func TestOpenOutputsKeepsNonAuditFilesPrivateFromAuditGroup(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, os.FileMode(0o750)|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	cfg := config.LogsConfig{Audit: config.LogKindConfig{Group: "auditread"}}
	outputs, err := OpenOutputs(dir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := outputs.Close(); err != nil {
			t.Errorf("close log outputs: %v", err)
		}
	}()
	for _, name := range []string{"access.log", "server.log", "error.log", "security.log"} {
		info, statErr := os.Stat(filepath.Join(dir, name))
		if statErr != nil {
			t.Fatal(statErr)
		}
		if info.Mode().Perm()&0o040 != 0 {
			t.Errorf("non-audit log %s is readable by its group: mode %04o", name, info.Mode().Perm())
		}
	}
}
