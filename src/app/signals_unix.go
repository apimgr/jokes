//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package app

import (
	"os"
	"os/signal"
	"runtime"
	"syscall"
)

func shutdownSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2}
	if runtime.GOOS == "linux" {
		signals = append(signals, syscall.Signal(37))
	}
	return signals
}

func ignoreReloadSignal() { signal.Ignore(syscall.SIGHUP) }

func classifyServerSignal(value os.Signal) int {
	switch value {
	case syscall.SIGUSR1:
		return signalActionReopenLogs
	case syscall.SIGUSR2:
		return signalActionDumpStatus
	default:
		return signalActionShutdown
	}
}
