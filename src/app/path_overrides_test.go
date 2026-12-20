package app

import (
	"path/filepath"
	"testing"
)

func TestApplyPathOverridesNormalizesDirectoryFlagsAndRejectsTraversal(t *testing.T) {
	previous := []string{configDir, dataDir, cacheDir, backupDir, logDir, pidFile}
	t.Cleanup(func() {
		configDir, dataDir, cacheDir, backupDir, logDir, pidFile = previous[0], previous[1], previous[2], previous[3], previous[4], previous[5]
	})
	for _, name := range []string{"CONFIG_DIR", "DATA_DIR", "CACHE_DIR", "BACKUP_DIR", "LOG_DIR", "PID_FILE", "DATABASE_DIR"} {
		t.Setenv(name, "")
	}
	configDir, dataDir, cacheDir, backupDir, logDir, pidFile = "", "", "", "", "", ""

	root := t.TempDir()
	directory := root + string(filepath.Separator) + "." + string(filepath.Separator) + "config"
	configDir = directory
	if err := applyPathOverrides(); err != nil {
		t.Fatalf("applyPathOverrides() error = %v", err)
	}
	if want := filepath.Join(root, "config"); configDir != want {
		t.Fatalf("config directory = %q, want %q", configDir, want)
	}

	t.Setenv("DATA_DIR", "../outside")
	if err := applyPathOverrides(); err == nil {
		t.Fatal("applyPathOverrides() accepted a parent traversal")
	}
}
