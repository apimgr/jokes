//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package app

import (
	"os"
	"runtime"
	"syscall"
	"testing"
)

func TestUnixSignalActions(t *testing.T) {
	if classifyServerSignal(syscall.SIGUSR1) != signalActionReopenLogs {
		t.Fatal("SIGUSR1 is not classified as log reopen")
	}
	if classifyServerSignal(syscall.SIGUSR2) != signalActionDumpStatus {
		t.Fatal("SIGUSR2 is not classified as status dump")
	}
	if classifyServerSignal(syscall.SIGTERM) != signalActionShutdown {
		t.Fatal("SIGTERM is not classified as graceful shutdown")
	}
	signals := shutdownSignals()
	for _, required := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2} {
		if !containsSignal(signals, required) {
			t.Errorf("shutdownSignals() does not include %v", required)
		}
	}
	containsRealtime := containsSignal(signals, syscall.Signal(37))
	if runtime.GOOS == "linux" && !containsRealtime {
		t.Error("shutdownSignals() omits Linux SIGRTMIN+3")
	}
	if runtime.GOOS != "linux" && containsRealtime {
		t.Error("shutdownSignals() registers Linux SIGRTMIN+3 on a non-Linux platform")
	}
}

func containsSignal(signals []os.Signal, target os.Signal) bool {
	for _, value := range signals {
		if value == target {
			return true
		}
	}
	return false
}
