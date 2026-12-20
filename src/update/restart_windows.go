//go:build windows

package update

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/apimgr/jokes/src/service"
)

// RestartSelf starts the replaced executable and exits the old process.
func RestartSelf() error {
	if service.IsWindowsServiceProcess() {
		os.Exit(75)
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for restart: %w", err)
	}
	command := exec.Command(executable, os.Args[1:]...)
	command.Stdout = os.Stdout
	command.Stderr = os.Stderr
	command.Stdin = os.Stdin
	command.Env = os.Environ()
	if err := command.Start(); err != nil {
		return fmt.Errorf("start updated binary: %w", err)
	}
	os.Exit(0)
	return nil
}

func restartService(ctx context.Context, serviceName string) error {
	if serviceName == "" {
		serviceName = "jokes"
	}
	stop := exec.CommandContext(ctx, "sc", "stop", serviceName)
	_ = stop.Run()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}
	start := exec.CommandContext(ctx, "sc", "start", serviceName)
	if output, err := start.CombinedOutput(); err != nil {
		return fmt.Errorf("Windows service restart failed: %s: %w", output, err)
	}
	return nil
}
