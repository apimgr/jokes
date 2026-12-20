//go:build windows

package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

func platformIsElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

func platformElevationPromptMode() string {
	if platformIsElevated() {
		return "elevated"
	}
	if windowsDesktopAvailable() {
		return "gui"
	}
	if !IsWindowsServiceProcess() && term.IsTerminal(int(os.Stdin.Fd())) {
		return "console"
	}
	return "none"
}

func platformCanEscalate() bool {
	return platformIsElevated() || platformElevationPromptMode() == "gui" || platformElevationPromptMode() == "console"
}

func platformExecElevated(args []string, runAsUser string) error {
	if len(args) == 0 {
		return errors.New("elevated command arguments are empty")
	}
	if !windowsDesktopAvailable() {
		if strings.TrimSpace(runAsUser) == "" || strings.ContainsAny(runAsUser, "\x00\r\n") {
			return errors.New("Windows console runas requires an operator-selected account name")
		}
		command := exec.Command("runas", "/user:"+runAsUser, windows.ComposeCommandLine(args))
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("runas elevation: %w", err)
		}
		return nil
	}
	executable, err := filepath.Abs(args[0])
	if err != nil {
		return fmt.Errorf("resolve executable for UAC: %w", err)
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory for UAC: %w", err)
	}
	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	exe, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	commandLine, err := windows.UTF16PtrFromString(windows.ComposeCommandLine(args[1:]))
	if err != nil {
		return err
	}
	directory, err := windows.UTF16PtrFromString(workingDirectory)
	if err != nil {
		return err
	}
	if err := windows.ShellExecute(0, verb, exe, commandLine, directory, windows.SW_NORMAL); err != nil {
		return fmt.Errorf("request UAC elevation: %w", err)
	}
	return nil
}

func windowsDesktopAvailable() bool {
	var sessionID uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &sessionID); err != nil || sessionID == 0 {
		return false
	}
	sessionName := strings.ToLower(strings.TrimSpace(os.Getenv("SESSIONNAME")))
	return sessionName != "" && sessionName != "services"
}
