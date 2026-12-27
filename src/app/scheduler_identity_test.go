package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestLoadOrCreateSchedulerNodeIDIsStableAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "scheduler.node_id")
	first, err := loadOrCreateSchedulerNodeID(path)
	if err != nil {
		t.Fatalf("create scheduler node identity: %v", err)
	}
	second, err := loadOrCreateSchedulerNodeID(path)
	if err != nil {
		t.Fatalf("reload scheduler node identity: %v", err)
	}
	if first != second {
		t.Fatalf("scheduler identity changed across loads: %q != %q", first, second)
	}
	if _, err := uuid.Parse(first); err != nil {
		t.Fatalf("scheduler identity is not a UUID: %q", first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat scheduler identity: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("scheduler identity permissions = %o, want 600", info.Mode().Perm())
	}
}

func TestLoadOrCreateSchedulerNodeIDRejectsInvalidAndSymlinkFiles(t *testing.T) {
	directory := t.TempDir()
	invalidPath := filepath.Join(directory, "invalid")
	if err := os.WriteFile(invalidPath, []byte("invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateSchedulerNodeID(invalidPath); err == nil {
		t.Fatal("invalid scheduler identity was accepted")
	}
	if err := os.Remove(invalidPath); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "target")
	if err := os.WriteFile(target, []byte(uuid.NewString()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(directory, "symlink")
	if err := os.Symlink(target, symlinkPath); err != nil {
		t.Skipf("create symlink: %v", err)
	}
	if _, err := loadOrCreateSchedulerNodeID(symlinkPath); err == nil {
		t.Fatal("symlink scheduler identity was accepted")
	}
}
