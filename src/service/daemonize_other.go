//go:build !windows && !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris

package service

import "fmt"

// StartDaemon reports that detached startup is unavailable on this platform.
func StartDaemon() (int, bool, error) {
	return 0, false, fmt.Errorf("daemonization is unsupported on this platform")
}
