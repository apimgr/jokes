//go:build linux

package overlay

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOverlayProcessIdentityAndOwnership(t *testing.T) {
	command := exec.Command("true")
	if err := setProcessIdentity(command, 123, 456); err != nil {
		t.Fatal(err)
	}
	if command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != 123 || command.SysProcAttr.Credential.Gid != 456 {
		t.Fatalf("process credentials = %+v", command.SysProcAttr)
	}
	if err := setProcessIdentity(command, 0, 0); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		return
	}
	root := t.TempDir()
	file := filepath.Join(root, "overlay.conf")
	if err := os.WriteFile(file, []byte("config"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := chownProcessPaths(65534, 65534, root); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Uid != 65534 || stat.Gid != 65534 {
		t.Fatalf("overlay config ownership = %+v", info.Sys())
	}
	if err := chownProcessPaths(0, 0, filepath.Join(root, "missing")); err != nil {
		t.Fatalf("zero identity no-op = %v", err)
	}
}
