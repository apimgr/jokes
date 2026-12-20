//go:build linux

package overlay

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func setProcessIdentity(command *exec.Cmd, uid, gid uint32) error {
	if uid == 0 || gid == 0 {
		return nil
	}
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: gid, Groups: []uint32{gid}}}
	return nil
}

func chownProcessPaths(uid, gid uint32, paths ...string) error {
	if uid == 0 || gid == 0 {
		return nil
	}
	for _, root := range paths {
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if err := os.Chown(path, int(uid), int(gid)); err != nil {
				return err
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("assign service identity to overlay path %s: %w", root, err)
		}
	}
	return nil
}
