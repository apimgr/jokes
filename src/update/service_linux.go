//go:build linux

package update

import (
	"context"
	"fmt"
	"os/exec"
)

func restartService(ctx context.Context, serviceName string) error {
	if serviceName == "" {
		serviceName = "jokes"
	}
	if systemctl, err := exec.LookPath("systemctl"); err == nil {
		command := exec.CommandContext(ctx, systemctl, "restart", serviceName)
		if output, err := command.CombinedOutput(); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else if len(output) > 0 {
			return fmt.Errorf("systemctl restart failed: %s", output)
		}
	}
	service, err := exec.LookPath("service")
	if err != nil {
		return fmt.Errorf("no supported Linux service manager found: %w", err)
	}
	command := exec.CommandContext(ctx, service, serviceName, "restart")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("service restart failed: %s: %w", output, err)
	}
	return nil
}
