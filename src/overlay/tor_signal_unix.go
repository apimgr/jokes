//go:build !windows

package overlay

import (
	"os/exec"
	"syscall"
)

func signalTorProcess(process *exec.Cmd) error {
	if process == nil || process.Process == nil {
		return nil
	}
	return process.Process.Signal(syscall.Signal(15))
}
