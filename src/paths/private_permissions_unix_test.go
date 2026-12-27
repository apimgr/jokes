//go:build !windows

package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSecurePrivateTreeSecuresEntriesWithoutFollowingNestedSymlinks(t *testing.T) {
	root := t.TempDir()
	privateDirectory := filepath.Join(root, "private")
	nestedDirectory := filepath.Join(privateDirectory, "nested")
	outsideDirectory := filepath.Join(root, "outside")
	for _, directory := range []string{nestedDirectory, outsideDirectory} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	privateFile := filepath.Join(nestedDirectory, "private.yml")
	outsideFile := filepath.Join(outsideDirectory, "outside.yml")
	for _, filename := range []string{privateFile, outsideFile} {
		if err := os.WriteFile(filename, []byte("content"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filename, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideDirectory, filepath.Join(privateDirectory, "link")); err != nil {
		t.Fatal(err)
	}
	if err := SecurePrivateTree(privateDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	for filename, want := range map[string]os.FileMode{
		privateDirectory: 0o700,
		nestedDirectory:  0o700,
		privateFile:      0o600,
		outsideDirectory: 0o777,
		outsideFile:      0o666,
	} {
		info, err := os.Stat(filename)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("mode for %s = %v, %v; want %04o", filename, info, err, want)
		}
	}
}
