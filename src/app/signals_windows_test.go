//go:build windows

package app

import (
	"os"
	"testing"
)

func TestWindowsSignalActions(t *testing.T) {
	if classifyServerSignal(os.Interrupt) != signalActionShutdown {
		t.Fatal("os.Interrupt is not classified as graceful shutdown")
	}
	if len(shutdownSignals()) != 1 || shutdownSignals()[0] != os.Interrupt {
		t.Fatalf("shutdownSignals() = %#v, want only os.Interrupt", shutdownSignals())
	}
}
