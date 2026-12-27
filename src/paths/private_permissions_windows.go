//go:build windows

package paths

import (
	"fmt"
	"os"
	"os/exec"
)

func securePrivateDirectory(path string, _ os.FileMode) error {
	if !IsSystemMode() {
		return nil
	}
	for _, args := range windowsPrivateACLCommands(path, appName) {
		command := exec.Command("icacls.exe", args...)
		if output, err := command.CombinedOutput(); err != nil {
			return fmt.Errorf("protect private Windows directory %s: %w: %s", path, err, output)
		}
	}
	return nil
}

func securePrivateFile(string, os.FileMode) error { return nil }

func securePrivateTree(path string, mode os.FileMode) error {
	return securePrivateDirectory(path, mode)
}
