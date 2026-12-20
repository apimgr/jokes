//go:build windows

package service

import (
	"fmt"
	"os"

	"github.com/apimgr/jokes/src/common/display"
)

// StartDaemon keeps Windows starts in the foreground and directs users to SCM.
func StartDaemon() (int, bool, error) {
	_, _ = fmt.Fprintln(display.NewPlainOutputWriter(os.Stderr), "Warning: --daemon is not supported on Windows")
	_, _ = fmt.Fprintln(display.NewPlainOutputWriter(os.Stderr), "Use --service --install for Windows Service (it also enables and starts it)")
	return 0, false, nil
}
