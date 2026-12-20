//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
)

func restartClientBinary() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve updated CLI binary: %w", err)
	}
	command := exec.Command(executable, os.Args[1:]...)
	command.Stdin = os.Stdin
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Env = os.Environ()
	if err := command.Start(); err != nil {
		return fmt.Errorf("start updated CLI: %w", err)
	}
	os.Exit(0)
	return nil
}
