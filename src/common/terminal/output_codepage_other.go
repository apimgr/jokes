//go:build !windows

package terminal

func consoleOutputCodePage() uint32 { return 0 }
