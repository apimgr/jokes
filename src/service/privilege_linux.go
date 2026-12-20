//go:build linux

package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// DropPrivileges changes the process to the server's dedicated system identity.
func DropPrivileges(dataDirectory string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	account, err := user.Lookup(appName)
	if err != nil {
		return fmt.Errorf("look up service account: %w", err)
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil || uid <= 0 {
		return fmt.Errorf("invalid service account UID %q", account.Uid)
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil || gid <= 0 {
		return fmt.Errorf("invalid service account GID %q", account.Gid)
	}
	if err := syscall.Setgroups([]int{gid}); err != nil {
		return fmt.Errorf("set service supplementary groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("set service group: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("set service user: %w", err)
	}
	if err := os.Setenv("HOME", dataDirectory); err != nil {
		return fmt.Errorf("set service home: %w", err)
	}
	if os.Geteuid() == 0 {
		return fmt.Errorf("service privilege drop did not change the effective UID")
	}
	return nil
}

// VerifyBackupWritable checks the backup path using the identity that will run the server.
func VerifyBackupWritable(directory string) error {
	if os.Geteuid() != 0 {
		return verifyBackupWritableCurrent(directory, appName)
	}
	uid, gid, err := RuntimeIdentity()
	if err != nil {
		if errors.Is(err, user.UnknownUserError(appName)) {
			return verifyBackupWritableCurrent(directory, "root")
		}
		return backupWriteFailure(directory, appName, err)
	}
	return verifyBackupWritableAs(directory, uid, gid, appName)
}

func verifyBackupWritableCurrent(directory, name string) error {
	probe, err := os.CreateTemp(directory, ".jokes-backup-write-probe-*")
	if err != nil {
		return backupWriteFailure(directory, name, err)
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(probe.Name())
		return backupWriteFailure(directory, name, err)
	}
	if err := os.Remove(probe.Name()); err != nil {
		return backupWriteFailure(directory, name, err)
	}
	return nil
}

func verifyBackupWritableAs(directory string, uid, gid uint32, name string) error {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return backupWriteFailure(directory, name, err)
	}
	probe := filepath.Join(directory, ".jokes-backup-write-probe-"+hex.EncodeToString(random))
	command := exec.Command("sh", "-c", "set -C; umask 077; : > \"$1\" && rm -- \"$1\"", "jokes-backup-probe", probe)
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{gid}}}
	if output, err := command.CombinedOutput(); err != nil {
		_ = os.Remove(probe)
		if detail := strings.TrimSpace(string(output)); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return backupWriteFailure(directory, name, err)
	}
	return nil
}

func backupWriteFailure(directory, name string, cause error) error {
	owner, mode := "unknown", "unknown"
	if info, err := os.Stat(directory); err == nil {
		mode = fmt.Sprintf("%04o", info.Mode().Perm())
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			owner = strconv.FormatUint(uint64(stat.Uid), 10) + ":" + strconv.FormatUint(uint64(stat.Gid), 10)
			if account, lookupErr := user.LookupId(strconv.FormatUint(uint64(stat.Uid), 10)); lookupErr == nil {
				if group, groupErr := user.LookupGroupId(strconv.FormatUint(uint64(stat.Gid), 10)); groupErr == nil {
					owner = account.Username + ":" + group.Name
				} else {
					owner = account.Username + ":" + strconv.FormatUint(uint64(stat.Gid), 10)
				}
			}
		}
	}
	return fmt.Errorf("backup directory is not writable: path=%s owner=%s mode=%s user=%s: %w", directory, owner, mode, name, cause)
}
