//go:build windows

package terminal

import "golang.org/x/sys/windows"

func consoleOutputCodePage() uint32 {
	codePage, err := windows.GetConsoleOutputCP()
	if err != nil {
		return 0
	}
	return codePage
}
