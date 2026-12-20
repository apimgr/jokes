//go:build windows

package display

import (
	"os"

	"golang.org/x/sys/windows"
)

func (e *DisplayEnv) detectPlatformDisplay() {
	var sessionID uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &sessionID); err != nil || sessionID == 0 {
		e.DisplayType = "none"
		return
	}
	e.HasDisplay = true
	if os.Getenv("SESSIONNAME") != "" {
		e.DisplayType = "windows-rdp"
		return
	}
	e.DisplayType = "windows"
}
