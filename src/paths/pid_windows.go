//go:build windows

package paths

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func pidAlive(pid int) bool {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	var exitCode uint32
	if windows.GetExitCodeProcess(handle, &exitCode) != nil {
		return false
	}
	return exitCode == 259
}

func pidExecutableMatches(pid int) (bool, error) {
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(handle)
	var target [windows.MAX_PATH]uint16
	targetLength := uint32(len(target))
	if err := windows.QueryFullProcessImageName(handle, 0, &target[0], &targetLength); err != nil {
		return false, err
	}
	current, err := os.Executable()
	if err != nil {
		return false, err
	}
	return strings.EqualFold(filepath.Base(windows.UTF16ToString(target[:targetLength])), filepath.Base(current)), nil
}
