//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package service

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// StartDaemon re-executes the current binary in a detached session. It returns
// started=true only in the parent, which should print the child PID and exit.
func StartDaemon() (pid int, started bool, err error) {
	if os.Getenv("_DAEMON_CHILD") != "" || os.Getppid() == 1 {
		return 0, false, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return 0, false, fmt.Errorf("resolve executable: %w", err)
	}
	command := exec.Command(executable, filterDaemonFlag(os.Args[1:])...)
	command.Env = daemonChildEnvironment(os.Environ())
	command.Stdin = nil
	command.Stdout = nil
	command.Stderr = nil
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return 0, false, fmt.Errorf("re-execute daemon: %w", err)
	}
	return command.Process.Pid, true, nil
}
