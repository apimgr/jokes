//go:build windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func replaceClientBinary(currentPath, stagedPath string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect current CLI binary: %w", err)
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
	source, err := os.Open(stagedPath)
	if err != nil {
		return fmt.Errorf("open staged CLI binary: %w", err)
	}
	defer source.Close()
	target, err := os.OpenFile(newPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create replacement beside installed CLI: %w", err)
	}
	if _, err := io.Copy(target, source); err != nil {
		_ = target.Close()
		_ = os.Remove(newPath)
		return fmt.Errorf("copy verified CLI update: %w", err)
	}
	if err := target.Sync(); err != nil {
		_ = target.Close()
		_ = os.Remove(newPath)
		return err
	}
	if err := target.Close(); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Chmod(newPath, info.Mode().Perm()); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Rename(currentPath, oldPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("move current CLI binary aside: %w", err)
	}
	if err := os.Rename(newPath, currentPath); err != nil {
		if restoreErr := os.Rename(oldPath, currentPath); restoreErr != nil {
			return fmt.Errorf("install update failed: %v; restoring old CLI failed: %w", err, restoreErr)
		}
		_ = os.Remove(newPath)
		return fmt.Errorf("install updated CLI: %w", err)
	}
	oldWide, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(oldWide, nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT); err != nil {
		return fmt.Errorf("schedule old CLI binary cleanup: %w", err)
	}
	return nil
}
