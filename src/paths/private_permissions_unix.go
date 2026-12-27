//go:build !windows

package paths

import (
	"io/fs"
	"os"
	"path/filepath"
)

func securePrivateDirectory(path string, mode os.FileMode) error {
	return os.Chmod(path, mode)
}

func securePrivateFile(path string, mode os.FileMode) error {
	return os.Chmod(path, mode)
}

func securePrivateTree(path string, mode os.FileMode) error {
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			return os.Chmod(name, mode)
		}
		if entry.Type().IsRegular() {
			return os.Chmod(name, 0o600)
		}
		return nil
	})
}
