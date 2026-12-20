//go:build darwin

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
	command := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", "system/"+serviceName)
	if output, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl restart failed: %s: %w", output, err)
	}
	return nil
}
