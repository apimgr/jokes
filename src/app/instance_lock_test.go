package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	instanceLockHelperModeEnv = "JOKES_INSTANCE_LOCK_HELPER_MODE"
	instanceLockHelperDirEnv  = "JOKES_INSTANCE_LOCK_HELPER_DIR"
)

func TestStartupInstanceLockSubprocessHelper(t *testing.T) {
	mode := os.Getenv(instanceLockHelperModeEnv)
	if mode == "" {
		return
	}
	lock, err := acquireStartupInstanceLock(os.Getenv(instanceLockHelperDirEnv))
	if err != nil {
		_, _ = fmt.Fprintln(os.Stdout, "BUSY")
		return
	}
	if mode == "exclusive" {
		if err := lock.tryExclusive(); err != nil {
			_ = lock.close()
			_, _ = fmt.Fprintln(os.Stdout, "BUSY")
			return
		}
	}
	_, _ = fmt.Fprintln(os.Stdout, "READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	_ = lock.close()
}

func TestStartupInstanceLockSharedAndExclusiveTransitions(t *testing.T) {
	configDir := t.TempDir()
	lock, err := acquireStartupInstanceLock(configDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lock.close() })

	releaseShared, acquired := startInstanceLockHelper(t, configDir, "shared")
	if !acquired {
		t.Fatal("a second server process could not acquire the shared instance lock")
	}
	if err := lock.tryExclusive(); !errors.Is(err, errInstanceAlreadyRunning) {
		t.Fatalf("exclusive upgrade while another process is shared = %v, want already-running", err)
	}
	releaseShared()

	if err := lock.tryExclusive(); err != nil {
		t.Fatalf("exclusive upgrade after the other process released its lock: %v", err)
	}
	if err := lock.downgrade(); err != nil {
		t.Fatalf("downgrade exclusive lock to shared: %v", err)
	}

	releaseShared, acquired = startInstanceLockHelper(t, configDir, "shared")
	if !acquired {
		t.Fatal("a second server process could not share the downgraded lock")
	}
	if err := lock.tryExclusive(); !errors.Is(err, errInstanceAlreadyRunning) {
		t.Fatalf("exclusive upgrade while downgraded peer is shared = %v, want already-running", err)
	}
	releaseShared()
}

func TestStartupInstanceLockCloseReleasesLock(t *testing.T) {
	configDir := t.TempDir()
	lock, err := acquireStartupInstanceLock(configDir)
	if err != nil {
		t.Fatal(err)
	}
	release, acquired := startInstanceLockHelper(t, configDir, "exclusive")
	if acquired {
		release()
		t.Fatal("exclusive lock succeeded while a shared owner was active")
	}
	if err := lock.close(); err != nil {
		t.Fatalf("close shared instance lock: %v", err)
	}
	release, acquired = startInstanceLockHelper(t, configDir, "exclusive")
	if !acquired {
		t.Fatal("exclusive lock did not succeed after the shared owner closed")
	}
	release()
}

func TestStartupInstanceLockRejectsNonRegularPath(t *testing.T) {
	configDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(configDir, "instance.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := acquireStartupInstanceLock(configDir); err == nil {
		t.Fatal("directory at instance.lock was accepted")
	}
}

func TestStartupInstanceLockRejectsSymlink(t *testing.T) {
	configDir := t.TempDir()
	target := filepath.Join(configDir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(configDir, "instance.lock")); err != nil {
		t.Skipf("creating a symlink is unavailable: %v", err)
	}
	if _, err := acquireStartupInstanceLock(configDir); err == nil {
		t.Fatal("symlink at instance.lock was accepted")
	}
}

func startInstanceLockHelper(t *testing.T, configDir, mode string) (func(), bool) {
	t.Helper()
	command := exec.Command(os.Args[0], "-test.run=^TestStartupInstanceLockSubprocessHelper$")
	command.Env = append(os.Environ(), instanceLockHelperModeEnv+"="+mode, instanceLockHelperDirEnv+"="+configDir)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	status, readErr := bufio.NewReader(stdout).ReadString('\n')
	if readErr != nil {
		_ = command.Wait()
		t.Fatalf("read lock helper status: %v", readErr)
	}
	if strings.TrimSpace(status) != "READY" {
		if err := command.Wait(); err != nil {
			t.Fatalf("lock helper exited after reporting %q: %v", strings.TrimSpace(status), err)
		}
		return nil, false
	}
	released := false
	release := func() {
		t.Helper()
		if released {
			return
		}
		released = true
		_, _ = io.WriteString(stdin, "release\n")
		_ = stdin.Close()
		if err := command.Wait(); err != nil {
			t.Errorf("wait for lock helper: %v", err)
		}
	}
	t.Cleanup(release)
	return release, true
}
