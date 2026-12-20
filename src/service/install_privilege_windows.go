//go:build windows

package service

import "golang.org/x/sys/windows"

func hasSystemInstallPrivileges() bool { return windows.GetCurrentProcessToken().IsElevated() }
