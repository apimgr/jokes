package service

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// IsManagedInvocation reports whether a service manager launched this process.
func IsManagedInvocation() bool {
	for _, value := range os.Environ() {
		if strings.HasPrefix(value, "S6_") {
			return true
		}
	}
	parent := os.Getppid()
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(parent), "comm"))
	parentName := ""
	if err == nil {
		parentName = strings.TrimSpace(string(data))
	}
	return isManagedInvocation(os.Getenv, parent, parentName)
}

func isManagedInvocation(getenv func(string) string, parentPID int, parentName string) bool {
	for _, name := range []string{"INVOCATION_ID", "RC_SVCNAME", "SVDIR"} {
		if getenv(name) != "" {
			return true
		}
	}
	if parentPID == 1 {
		return true
	}
	switch strings.TrimSpace(parentName) {
	case "systemd", "openrc-init", "launchd", "runsv", "runsvdir", "s6-svscan":
		return true
	default:
		return false
	}
}

func daemonChildEnvironment(environment []string) []string {
	filtered := make([]string, 0, len(environment)+1)
	for _, value := range environment {
		if !strings.HasPrefix(value, "_DAEMON_CHILD=") {
			filtered = append(filtered, value)
		}
	}
	return append(filtered, "_DAEMON_CHILD=1")
}

func filterDaemonFlag(args []string) []string {
	filtered := make([]string, 0, len(args))
	for _, argument := range args {
		if argument == "--daemon" || argument == "-daemon" || strings.HasPrefix(argument, "--daemon=") || strings.HasPrefix(argument, "-daemon=") {
			continue
		}
		filtered = append(filtered, argument)
	}
	return filtered
}
