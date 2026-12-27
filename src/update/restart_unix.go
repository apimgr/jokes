//go:build !windows

package update

import (
	"fmt"
	"os"
	"syscall"
)

// RestartSelf re-executes the already replaced binary in place.
func RestartSelf() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable for restart: %w", err)
	}
	if err := syscall.Exec(executable, []string{executable}, os.Environ()); err != nil {
		return fmt.Errorf("re-execute updated binary: %w", err)
	}
	return nil
}
