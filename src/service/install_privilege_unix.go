//go:build !windows

package service

import "os"

func hasSystemInstallPrivileges() bool { return os.Geteuid() == 0 }
