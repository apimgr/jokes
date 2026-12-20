//go:build !windows

package update

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func replaceBinary(currentPath, stagedPath string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect current executable: %w", err)
	}
	temporary := currentPath + ".update-new"
	if _, err := os.Lstat(temporary); err == nil {
		return fmt.Errorf("update staging destination already exists: %s", temporary)
	} else if !os.IsNotExist(err) {
		return err
	}
	input, err := os.Open(stagedPath)
	if err != nil {
		return fmt.Errorf("open staged binary: %w", err)
	}
	defer func() { _ = input.Close() }()
	output, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("create same-volume update binary: %w", err)
	}
	if _, err := io.Copy(output, input); err != nil {
		_ = output.Close()
		_ = os.Remove(temporary)
		return fmt.Errorf("copy verified update: %w", err)
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		_ = os.Remove(temporary)
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Chmod(temporary, info.Mode().Perm()); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	if err := os.Rename(temporary, currentPath); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("replace executable: %w", err)
	}
	if directory, err := os.Open(filepath.Dir(currentPath)); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}
