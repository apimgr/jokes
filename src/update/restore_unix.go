//go:build !windows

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
	restorePath := currentPath + ".restore"
	if err := copyFileExclusive(previousPath, restorePath, info.Mode().Perm()); err != nil {
		return fmt.Errorf("prepare previous executable restore: %w", err)
	}
	if err := os.Rename(restorePath, currentPath); err != nil {
		_ = os.Remove(restorePath)
		return err
	}
	return nil
}
