//go:build !windows

package paths

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

func pidExecutableMatches(pid int) (bool, error) {
	executable, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if err != nil {
		output, psErr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		if psErr != nil {
			return false, psErr
		}
		executable = strings.TrimSpace(string(output))
	}
	current, err := os.Executable()
	if err != nil {
		return false, err
	}
	return filepath.Base(executable) == filepath.Base(current), nil
}
