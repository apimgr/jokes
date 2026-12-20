package service

import (
	"errors"
	"os"
	"path/filepath"
)

var (
	privilegeIsElevated   = platformIsElevated
	privilegeCanEscalate  = platformCanEscalate
	privilegeExecElevated = platformExecElevated
	privilegePromptMode   = platformElevationPromptMode
)

// IsElevated reports whether the current process has system-administration privileges.
func IsElevated() bool { return privilegeIsElevated() }

// CanEscalate reports whether a supported, explicitly invoked privilege path is available.
func CanEscalate() bool { return privilegeCanEscalate() }

// ElevationPromptMode reports whether the current invocation has a supported interactive consent surface.
func ElevationPromptMode() string { return privilegePromptMode() }

// ExecElevated re-executes the current command with elevated privileges.
func ExecElevated(args []string, runAsUser string) error {
	if len(args) == 0 {
		return errors.New("elevated command arguments are empty")
	}
	return privilegeExecElevated(args, runAsUser)
}

// IsUserServiceInstalled reports whether this account owns a supported user service definition.
func IsUserServiceInstalled() bool {
	return userServiceDefinitionExists(serviceManagerDetector())
}

// IsSystemServiceInstalled reports whether the detected host has the project's system service.
func IsSystemServiceInstalled() bool {
	manager := serviceManagerDetector()
	var path string
	switch manager {
	case ServiceSystemd:
		path = servicePath("/etc/systemd/system/" + appName + ".service")
	case ServiceRunit:
		path = servicePath("/var/service/" + appName)
	case ServiceOpenRC, ServiceSysV:
		path = servicePath("/etc/init.d/" + appName)
	case ServiceS6:
		if directory := s6ScanDirectory(); directory != "" {
			path = filepath.Join(directory, appName)
		}
	case ServiceLaunchd:
		path = servicePath("/Library/LaunchDaemons/" + launchdLabel() + ".plist")
	case ServiceBSDRC:
		path = servicePath("/usr/local/etc/rc.d/" + appName)
	case ServiceWindows:
		return serviceCommandRunner("sc.exe", "query", appName) == nil
	default:
		return false
	}
	if path == "" {
		return false
	}
	_, err := os.Lstat(path)
	return err == nil
}
