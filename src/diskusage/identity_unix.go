//go:build !windows

package diskusage

import (
	"fmt"
	"os"
	"syscall"
)

func filesystemIdentity(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("filesystem identity is unavailable for %q", path)
	}
	return fmt.Sprintf("device:%d", stat.Dev), nil
}
