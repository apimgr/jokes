//go:build !windows

package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/term"
)

func platformIsElevated() bool { return os.Geteuid() == 0 }

func platformElevationPromptMode() string {
	if platformIsElevated() {
		return "elevated"
	}
	if runtime.GOOS == "linux" && graphicalSession() {
		if _, err := exec.LookPath("pkexec"); err == nil {
			return "gui"
		}
	}
	if runtime.GOOS == "darwin" && graphicalSession() {
		if _, err := exec.LookPath("osascript"); err == nil {
			return "gui"
		}
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return "console"
	}
	return "none"
}

func platformCanEscalate() bool {
	if runtime.GOOS == "darwin" {
		if memberOfGroups("admin") {
			return true
		}
		if graphicalSession() {
			_, err := exec.LookPath("osascript")
			return err == nil
		}
		return false
	}
	if commandWorks("sudo", "-n", "true") {
		return true
	}
	if runtime.GOOS == "linux" && memberOfGroups("sudo", "wheel", "admin") {
		return true
	}
	if _, err := exec.LookPath("doas"); err == nil && (commandWorks("doas", "-n", "true") || commandWorks("doas", "-C", "/etc/doas.conf", "true")) {
		return true
	}
	if runtime.GOOS == "linux" && graphicalSession() {
		if _, err := exec.LookPath("pkexec"); err == nil {
			return true
		}
	}
	if runtime.GOOS == "darwin" && graphicalSession() {
		if _, err := exec.LookPath("osascript"); err == nil {
			return true
		}
	}
	return false
}

func platformExecElevated(args []string, _ string) error {
	var failures []error
	methods := []string{"sudo", "doas", "pkexec", "osascript"}
	switch runtime.GOOS {
	case "darwin":
		methods = []string{"osascript"}
		if memberOfGroups("admin") {
			methods = []string{"sudo", "osascript"}
		}
	case "freebsd", "openbsd", "netbsd":
		methods = []string{"doas", "sudo"}
	case "linux":
		methods = []string{"sudo", "doas", "pkexec"}
	}
	for _, method := range methods {
		if method == "pkexec" && !graphicalSession() || method == "osascript" && !graphicalSession() {
			continue
		}
		if _, err := exec.LookPath(method); err != nil {
			continue
		}
		var commandArgs []string
		switch method {
		case "sudo", "doas":
			commandArgs = append([]string{"--"}, args...)
		case "osascript":
			commandArgs = []string{"-e", "do shell script " + appleScriptString(shellCommand(args)) + " with administrator privileges"}
		default:
			commandArgs = args
		}
		if runErr := runInherited(method, commandArgs...); runErr == nil {
			return nil
		} else {
			failures = append(failures, fmt.Errorf("%s: %w", method, runErr))
		}
	}
	if term.IsTerminal(int(os.Stdin.Fd())) {
		if _, err := exec.LookPath("su"); err == nil {
			if err := runInherited("su", "-c", shellCommand(args)); err == nil {
				return nil
			} else {
				failures = append(failures, fmt.Errorf("su: %w", err))
			}
		}
	}
	return errors.Join(failures...)
}

func commandWorks(name string, args ...string) bool {
	command := exec.Command(name, args...)
	command.Stdout, command.Stderr = nil, nil
	return command.Run() == nil
}

func memberOfGroups(names ...string) bool {
	current, err := user.Current()
	if err != nil {
		return false
	}
	groups, err := current.GroupIds()
	if err != nil {
		return false
	}
	for _, gid := range groups {
		group, err := user.LookupGroupId(gid)
		if err != nil {
			continue
		}
		for _, name := range names {
			if group.Name == name {
				return true
			}
		}
	}
	return false
}

func graphicalSession() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}

func runInherited(name string, args ...string) error {
	command := exec.Command(name, args...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}

func shellCommand(args []string) string {
	quoted := make([]string, len(args))
	for index, argument := range args {
		quoted[index] = "'" + strings.ReplaceAll(argument, "'", "'\\''") + "'"
	}
	return strings.Join(quoted, " ")
}

func appleScriptString(value string) string {
	return strconv.Quote(value)
}
