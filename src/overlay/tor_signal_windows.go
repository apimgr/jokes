//go:build windows

package overlay

import "os/exec"

func signalTorProcess(process *exec.Cmd) error {
	if process == nil || process.Process == nil {
		return nil
	}
	return process.Process.Kill()
}
