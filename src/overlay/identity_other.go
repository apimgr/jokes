//go:build !linux

package overlay

import "os/exec"

func setProcessIdentity(*exec.Cmd, uint32, uint32) error { return nil }

func chownProcessPaths(uint32, uint32, ...string) error { return nil }
