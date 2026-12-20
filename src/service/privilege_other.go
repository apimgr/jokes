//go:build !linux && !darwin && !freebsd

package service

import (
	"fmt"
	"os"
)

// DropPrivileges is unnecessary on platforms without the supported Unix account flow.
func DropPrivileges(string) error { return nil }

// VerifyBackupWritable verifies the configured path for the current service identity.
func VerifyBackupWritable(directory string) error {
	probe, err := os.CreateTemp(directory, ".jokes-backup-write-probe-*")
	if err != nil {
		return fmt.Errorf("backup directory is not writable: path=%s: %w", directory, err)
	}
	if err := probe.Close(); err != nil {
		_ = os.Remove(probe.Name())
		return fmt.Errorf("backup directory is not writable: path=%s: %w", directory, err)
	}
	if err := os.Remove(probe.Name()); err != nil {
		return fmt.Errorf("backup directory is not writable: path=%s: %w", directory, err)
	}
	return nil
}
