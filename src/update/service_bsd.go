//go:build freebsd || openbsd || netbsd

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
	command := exec.CommandContext(ctx, "service", serviceName, "restart")
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("service restart failed: %s: %w", output, err)
	}
	return nil
}
