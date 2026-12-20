package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	paths "github.com/apimgr/jokes/src/paths"
)

func TestCreatePrivateRunDirectoryUsesProjectRunsRoot(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	directory, err := createPrivateRunDirectory("test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	wantRoot := filepath.Join(paths.GetProjectTempDir(), "runs") + string(filepath.Separator)
	if !strings.HasPrefix(directory, wantRoot) {
		t.Fatalf("run directory %q is outside %q", directory, wantRoot)
	}
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("run directory permissions = %04o, want owner-only", info.Mode().Perm())
	}
}
