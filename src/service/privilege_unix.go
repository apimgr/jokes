//go:build darwin || freebsd

package service

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

// DropPrivileges changes an elevated server process to its dedicated service identity.
func DropPrivileges(dataDirectory string) error {
	return dropPrivilegesWith(
		dataDirectory,
		os.Geteuid,
		user.Lookup,
		syscall.Setgroups,
		syscall.Setgid,
		syscall.Setuid,
		os.Setenv,
	)
}

// VerifyBackupWritable checks whether the current service identity can write the backup directory.
func VerifyBackupWritable(directory string) error {
	accountName := "unknown"
	if current, err := user.Current(); err == nil {
		accountName = current.Username
	}
	probe, err := os.CreateTemp(directory, ".jokes-backup-write-probe-*")
	if err == nil {
		name := probe.Name()
		if closeErr := probe.Close(); closeErr != nil {
			_ = os.Remove(name)
			err = closeErr
		} else if removeErr := os.Remove(name); removeErr != nil {
			err = removeErr
		}
	}
	if err == nil {
		return nil
	}
	owner, mode := "unknown", "unknown"
	if info, statErr := os.Stat(directory); statErr == nil {
		mode = fmt.Sprintf("%04o", info.Mode().Perm())
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			owner = strconv.FormatUint(uint64(stat.Uid), 10) + ":" + strconv.FormatUint(uint64(stat.Gid), 10)
		}
	}
	return fmt.Errorf("backup directory is not writable: path=%s owner=%s mode=%s user=%s: %w", filepath.Clean(directory), owner, mode, accountName, err)
}

func dropPrivilegesWith(
	dataDirectory string,
	getEUID func() int,
	lookupUser func(string) (*user.User, error),
	setGroups func([]int) error,
	setGID func(int) error,
	setUID func(int) error,
	setenv func(string, string) error,
) error {
	if getEUID() != 0 {
		return nil
	}
	account, err := lookupUser(appName)
	if err != nil {
		return fmt.Errorf("look up service account: %w", err)
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	if uidErr != nil || gidErr != nil || uid <= 0 || gid <= 0 {
		return fmt.Errorf("invalid service account identity uid=%q gid=%q", account.Uid, account.Gid)
	}
	if err := setGroups([]int{gid}); err != nil {
		return fmt.Errorf("set service supplementary groups: %w", err)
	}
	if err := setGID(gid); err != nil {
		return fmt.Errorf("set service group: %w", err)
	}
	if err := setUID(uid); err != nil {
		return fmt.Errorf("set service user: %w", err)
	}
	if err := setenv("HOME", dataDirectory); err != nil {
		return fmt.Errorf("set service home: %w", err)
	}
	if getEUID() == 0 {
		return fmt.Errorf("service privilege drop did not change the effective UID")
	}
	return nil
}
