//go:build !windows

package svcmgr

import "os"

func hasSystemInstallPrivileges() bool { return os.Geteuid() == 0 }
