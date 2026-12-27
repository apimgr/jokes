//go:build !windows

package update

import (
	"os"
	"path/filepath"
	"syscall"
)

// CanInstallManually verifies an unelevated user owns a regular executable in an owner-writable directory.
func CanInstallManually(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return false
	}
	dirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode().Perm()&0o200 == 0 {
		return false
	}
	dirStat, ok := dirInfo.Sys().(*syscall.Stat_t)
	return ok && int(dirStat.Uid) == os.Geteuid()
}
