//go:build windows

package svcmgr

import "golang.org/x/sys/windows"

func hasSystemInstallPrivileges() bool { return windows.GetCurrentProcessToken().IsElevated() }
