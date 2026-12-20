//go:build !windows

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func replaceClientBinary(currentPath, stagedPath string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect current CLI binary: %w", err)
	}
	temporary := currentPath + ".update-new"
	if _, err := os.Lstat(temporary); err == nil {
		return fmt.Errorf("update recovery file already exists: %s", temporary)
	} else if !os.IsNotExist(err) {
		return err
	}
	source, err := os.Open(stagedPath)
	if err != nil {
		return fmt.Errorf("open staged CLI binary: %w", err)
	}
	defer func() { _ = source.Close() }()
	target, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create replacement beside installed CLI: %w", err)
	}
	if _, err := io.Copy(target, source); err != nil {
		_ = target.Close()
		_ = os.Remove(temporary)
		return fmt.Errorf("copy verified CLI update: %w", err)
	}
	if err := target.Sync(); err != nil {
		_ = target.Close()
		_ = os.Remove(temporary)
		return err
	}
	if err := target.Close(); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Chmod(temporary, info.Mode().Perm()); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, currentPath); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("atomically replace CLI binary: %w", err)
	}
	if directory, err := os.Open(filepath.Dir(currentPath)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}
