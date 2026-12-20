//go:build windows

package update

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func replaceBinary(currentPath, stagedPath string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect current executable: %w", err)
	}
	newPath := currentPath + ".update-new"
	oldPath := currentPath + ".old"
	for _, path := range []string{newPath, oldPath} {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("update recovery file already exists: %s", filepath.Base(path))
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	input, err := os.Open(stagedPath)
	if err != nil {
		return fmt.Errorf("open staged binary: %w", err)
	}
	defer input.Close()
	output, err := os.OpenFile(newPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create same-volume update binary: %w", err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		_ = os.Remove(newPath)
		return fmt.Errorf("copy verified update: %w", err)
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		_ = os.Remove(newPath)
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Chmod(newPath, info.Mode().Perm()); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Rename(currentPath, oldPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("move current executable aside: %w", err)
	}
	if err := os.Rename(newPath, currentPath); err != nil {
		if restoreErr := os.Rename(oldPath, currentPath); restoreErr != nil {
			return fmt.Errorf("install update failed: %v; restore old executable failed: %w", err, restoreErr)
		}
		_ = os.Remove(newPath)
		return fmt.Errorf("install update: %w", err)
	}
	oldWide, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(oldWide, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT); err != nil {
		return fmt.Errorf("schedule old executable cleanup: %w", err)
	}
	return nil
}
