//go:build linux

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyBackupWritableAsServiceIdentity(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root to exercise a different service identity")
	}
	root, err := os.MkdirTemp("/tmp", "jokes-backup-probe-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	writable := filepath.Join(root, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(writable, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if err := verifyBackupWritableAs(writable, 65534, 65534, "nobody"); err != nil {
		t.Fatalf("writable backup directory check = %v", err)
	}
	entries, err := os.ReadDir(writable)
	if err != nil || len(entries) != 0 {
		t.Fatalf("backup probe cleanup: entries=%v err=%v", entries, err)
	}
	readonly := filepath.Join(root, "readonly")
	if err := os.Mkdir(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	err = verifyBackupWritableAs(readonly, 65534, 65534, "nobody")
	if err == nil || !strings.Contains(err.Error(), "path="+readonly) || !strings.Contains(err.Error(), "owner=root:root") || !strings.Contains(err.Error(), "mode=0500") || !strings.Contains(err.Error(), "user=nobody") {
		t.Fatalf("unwritable backup directory error = %v", err)
	}
}

func TestVerifyBackupWritableReportsMissingDirectory(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "missing")
	err := VerifyBackupWritable(directory)
	if err == nil || !strings.Contains(err.Error(), "path="+directory) || !strings.Contains(err.Error(), "owner=unknown") || !strings.Contains(err.Error(), "mode=unknown") {
		t.Fatalf("VerifyBackupWritable() error = %v", err)
	}
}
