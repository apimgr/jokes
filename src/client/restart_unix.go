//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

func restartClientBinary() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve updated CLI binary: %w", err)
	}
	if err := syscall.Exec(executable, os.Args, os.Environ()); err != nil {
		return fmt.Errorf("restart updated CLI: %w", err)
	}
	return nil
}
