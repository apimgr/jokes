package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUpdateInstalledNoticeIsSecureAndOneShot(t *testing.T) {
	dataDir := t.TempDir()
	if err := saveUpdateInstalledNotice(dataDir, "v1.2.3", "v1.2.4"); err != nil {
		t.Fatalf("saveUpdateInstalledNotice() error = %v", err)
	}
	path := filepath.Join(dataDir, updateNoticeFile)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat() error = %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("notice mode = %v, want regular mode 0600", info.Mode())
	}
	notice, pending, err := takeUpdateInstalledNotice(dataDir)
	if err != nil {
		t.Fatalf("takeUpdateInstalledNotice() error = %v", err)
	}
	if !pending || notice.PreviousVersion != "v1.2.3" || notice.NewVersion != "v1.2.4" {
		t.Fatalf("notice = %+v pending=%t", notice, pending)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("consumed notice still exists, Lstat() error = %v", err)
	}
	if _, pending, err := takeUpdateInstalledNotice(dataDir); err != nil || pending {
		t.Fatalf("second take = pending %t, error %v; want no notice", pending, err)
	}
}

func TestUpdateFailedNoticeSanitizesErrorAndConsumesOnce(t *testing.T) {
	dataDir := t.TempDir()
	if err := saveUpdateFailedNotice(dataDir, "v1.2.3", "v1.2.4", "replace failed\nforged log"); err != nil {
		t.Fatalf("saveUpdateFailedNotice() error = %v", err)
	}
	notice, pending, err := takeUpdateInstalledNotice(dataDir)
	if err != nil {
		t.Fatalf("takeUpdateInstalledNotice() error = %v", err)
	}
	if !pending || notice.Event != "update.failed" || notice.Error != "replace failed forged log" {
		t.Fatalf("notice = %+v pending=%t", notice, pending)
	}
	if _, pending, err := takeUpdateInstalledNotice(dataDir); err != nil || pending {
		t.Fatalf("second take = pending %t, error %v; want no notice", pending, err)
	}
}

func TestUpdateInstalledNoticeRejectsInvalidVersions(t *testing.T) {
	for _, test := range []struct {
		previous string
		next     string
	}{
		{previous: "v1.0.0\nInjected", next: "v1.1.0"},
		{previous: "v1.0.0", next: ""},
		{previous: "v1.0.0", next: string(make([]byte, 129))},
	} {
		if err := saveUpdateInstalledNotice(t.TempDir(), test.previous, test.next); err == nil {
			t.Errorf("saveUpdateInstalledNotice(%q, %q) accepted invalid version data", test.previous, test.next)
		}
	}
}
