//go:build !windows

package service

import (
	"context"
	"errors"
)

// RunWindowsService is a no-op on platforms without the Windows Service Control Manager.
func RunWindowsService(func(context.Context)) (bool, error) { return false, nil }

// IsWindowsServiceProcess is false on platforms without the Windows SCM.
func IsWindowsServiceProcess() bool { return false }

func createWindowsService(string, string, string, string) error {
	return errors.New("windows service installation is unavailable on this platform")
}
