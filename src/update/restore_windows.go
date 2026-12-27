//go:build windows

package update

import (
	"fmt"
	"os"
)

func restorePrevious(currentPath, previousPath string) error {
	info, err := os.Stat(previousPath)
	if err != nil {
		return err
	}
	failedPath := currentPath + ".failed-update"
	if _, err := os.Lstat(failedPath); err == nil {
		return fmt.Errorf("failed-update recovery file already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(currentPath, failedPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	restorePath := currentPath + ".restore"
	if err := copyFileExclusive(previousPath, restorePath, info.Mode().Perm()); err != nil {
		_ = os.Rename(failedPath, currentPath)
		return err
	}
	if err := os.Rename(restorePath, currentPath); err != nil {
		_ = os.Remove(restorePath)
		_ = os.Rename(failedPath, currentPath)
		return err
	}
	_ = os.Remove(failedPath)
	return nil
}
