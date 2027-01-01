package app

import (
	"os"
	"testing"

	"github.com/apimgr/jokes/src/config"
)

func TestResetRestoresPreConfigPathEnvironment(t *testing.T) {
	t.Setenv("DATA_DIR", "")
	_ = os.Unsetenv("DATA_DIR")
	previousDataDir := dataDir
	dataDir = ""
	t.Cleanup(func() { dataDir = previousDataDir })
	initial := captureStartupPathEnvironment()
	if err := os.Setenv("DATA_DIR", "/old/configured/data"); err != nil {
		t.Fatal(err)
	}
	restoreStartupPathEnvironment(initial)
	if err := applyStartupPathOverrides(config.StartupSettings{DataDir: "/new/default/data"}); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DATA_DIR"); got != "/new/default/data" {
		t.Fatalf("DATA_DIR after reset = %q, want new config path", got)
	}
}

func TestResetPreservesExplicitPathEnvironment(t *testing.T) {
	t.Setenv("DATA_DIR", "/operator/data")
	previousDataDir := dataDir
	dataDir = ""
	t.Cleanup(func() { dataDir = previousDataDir })
	initial := captureStartupPathEnvironment()
	if err := os.Setenv("DATA_DIR", "/old/configured/data"); err != nil {
		t.Fatal(err)
	}
	restoreStartupPathEnvironment(initial)
	if err := applyStartupPathOverrides(config.StartupSettings{DataDir: "/new/default/data"}); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DATA_DIR"); got != "/operator/data" {
		t.Fatalf("DATA_DIR after reset = %q, want explicit operator path", got)
	}
}
