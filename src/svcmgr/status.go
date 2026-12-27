package svcmgr

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ServiceStatus describes the installed native service and its current process state.
type ServiceStatus struct {
	Manager   string
	Installed bool
	Running   bool
	Enabled   bool
	PID       int
	State     string
}

var serviceStatusCommand = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// GetStatus reads service-manager state without changing the service.
func GetStatus() (ServiceStatus, error) {
	manager := serviceManagerDetector()
	status := ServiceStatus{Manager: managerName(manager), State: "not installed"}
	if manager == ServiceUnknown {
		return status, nil
	}
	status.Installed = serviceDefinitionExists(manager)
	if manager == ServiceWindows {
		if output, err := serviceStatusCommand("sc.exe", "queryex", appName); err == nil {
			status.Installed = true
			status.Running = regexp.MustCompile(`(?im)^\s*STATE\s*:\s*4\s+RUNNING\b`).Match(output)
			status.PID = parseNamedPID(string(output), "PID")
		}
		if output, err := serviceStatusCommand("sc.exe", "qc", appName); err == nil {
			status.Installed = true
			status.Enabled = strings.Contains(strings.ToUpper(string(output)), "START_TYPE         : 2   AUTO_START") || strings.Contains(strings.ToUpper(string(output)), "START_TYPE: 2 AUTO_START")
		}
		return finishStatus(status), nil
	}
	if !status.Installed {
		return status, nil
	}

	var output []byte
	var err error
	userScope := userServiceDefinitionExists(manager)
	switch manager {
	case ServiceSystemd:
		args := []string{"show", appName, "--property=LoadState,ActiveState,UnitFileState,MainPID", "--value"}
		if userScope {
			args = append([]string{"--user"}, args...)
		}
		output, err = serviceStatusCommand("systemctl", args...)
		if err == nil {
			fields := strings.Split(strings.TrimSpace(string(output)), "\n")
			if len(fields) > 0 && fields[0] == "loaded" {
				status.Installed = true
			}
			if len(fields) > 1 {
				status.Running = fields[1] == "active"
			}
			if len(fields) > 2 {
				status.Enabled = isSystemdEnabled(fields[2])
			}
			if len(fields) > 3 {
				status.PID, _ = strconv.Atoi(strings.TrimSpace(fields[3]))
			}
		}
	case ServiceRunit:
		status.Enabled = pathExists(servicePath("/var/service/" + appName))
		output, err = serviceStatusCommand("sv", "status", servicePath("/var/service/"+appName))
		text := string(output)
		status.Running = strings.HasPrefix(strings.TrimSpace(text), "run:")
		status.PID = parseParenthesizedPID(text)
	case ServiceOpenRC:
		output, err = serviceStatusCommand("rc-service", appName, "status")
		status.Running = err == nil
		status.Enabled = commandTextContains("rc-update", []string{"show", "default"}, appName)
		status.PID = readServicePID(servicePath("/run/" + appName + ".pid"))
	case ServiceS6:
		scanDir := s6ScanDirectory()
		if scanDir != "" {
			status.Enabled = pathExists(filepath.Join(scanDir, appName))
			output, err = serviceStatusCommand("s6-svstat", "-o", "up", filepath.Join(scanDir, appName))
			status.Running = err == nil && strings.TrimSpace(string(output)) == "true"
			pidOutput, pidErr := serviceStatusCommand("s6-svstat", "-o", "pid", filepath.Join(scanDir, appName))
			if pidErr == nil {
				status.PID, _ = strconv.Atoi(strings.TrimSpace(string(pidOutput)))
			}
		}
	case ServiceSysV:
		output, err = serviceStatusCommand(servicePath("/etc/init.d/"+appName), "status")
		status.Running = err == nil
		status.Enabled = hasRunlevelActivation(appName)
		status.PID = readServicePID(servicePath("/var/run/" + orgName + "-" + appName + ".pid"))
	case ServiceLaunchd:
		label := launchdLabel()
		if userScope {
			output, err = serviceStatusCommand("launchctl", "print", launchdUserLabel(label))
		} else {
			output, err = serviceStatusCommand("launchctl", "list", label)
		}
		status.Enabled = err == nil
		status.Running = false
		if err == nil {
			if userScope {
				status.PID = parseNamedPID(string(output), "pid")
				status.Running = status.PID > 0
			} else {
				fields := strings.Fields(string(output))
				if len(fields) > 0 && fields[0] != "-" {
					status.PID, _ = strconv.Atoi(fields[0])
					status.Running = status.PID > 0
				}
			}
		}
	case ServiceBSDRC:
		output, err = serviceStatusCommand("service", appName, "status")
		status.Running = err == nil
		status.Enabled = commandTextContains("sysrc", []string{"-n", appName + "_enable"}, "YES")
		status.PID = readServicePID(servicePath("/var/run/" + orgName + "-" + appName + ".pid"))
	default:
		return status, fmt.Errorf("unsupported service manager %s", status.Manager)
	}
	if err != nil && len(output) == 0 {
		return finishStatus(status), fmt.Errorf("query %s service status: %w", status.Manager, err)
	}
	return finishStatus(status), nil
}

func finishStatus(status ServiceStatus) ServiceStatus {
	if !status.Installed {
		status.State = "not installed"
	} else if status.Running {
		status.State = "running"
	} else if !status.Enabled {
		status.State = "disabled"
	} else {
		status.State = "stopped"
	}
	return status
}

func managerName(manager ServiceType) string {
	switch manager {
	case ServiceSystemd:
		return "systemd"
	case ServiceRunit:
		return "runit"
	case ServiceLaunchd:
		return "launchd"
	case ServiceWindows:
		return "Windows Service Control Manager"
	case ServiceBSDRC:
		return "BSD rc.d"
	case ServiceOpenRC:
		return "OpenRC"
	case ServiceS6:
		return "s6"
	case ServiceSysV:
		return "SysV init"
	default:
		return "unknown"
	}
}

func serviceDefinitionExists(manager ServiceType) bool {
	switch manager {
	case ServiceSystemd:
		return userServiceDefinitionExists(manager) || pathExists(servicePath("/etc/systemd/system/"+appName+".service")) || pathExists(servicePath("/usr/lib/systemd/system/"+appName+".service")) || pathExists(servicePath("/lib/systemd/system/"+appName+".service"))
	case ServiceRunit:
		return pathExists(servicePath("/etc/sv/"+appName+"/run")) || pathExists(servicePath("/var/service/"+appName))
	case ServiceOpenRC, ServiceSysV:
		return pathExists(servicePath("/etc/init.d/" + appName))
	case ServiceS6:
		return pathExists(servicePath("/etc/s6/sv/"+appName+"/run")) || pathExists(servicePath("/etc/s6-overlay/s6-rc.d/"+appName+"/run"))
	case ServiceLaunchd:
		return userServiceDefinitionExists(manager) || pathExists(servicePath("/Library/LaunchDaemons/"+launchdLabel()+".plist"))
	case ServiceWindows:
		_, err := serviceStatusCommand("sc.exe", "query", appName)
		return err == nil
	case ServiceBSDRC:
		return pathExists(servicePath("/usr/local/etc/rc.d/" + appName))
	default:
		return false
	}
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isSystemdEnabled(value string) bool {
	switch strings.TrimSpace(value) {
	case "enabled", "enabled-runtime", "linked", "linked-runtime", "alias":
		return true
	default:
		return false
	}
}

var parenPID = regexp.MustCompile(`\(pid\s+(\d+)\)`)

func parseNamedPID(value, name string) int {
	pattern := regexp.MustCompile(`(?im)^\s*` + regexp.QuoteMeta(name) + `\s*:\s*(\d+)\s*$`)
	match := pattern.FindStringSubmatch(value)
	if len(match) != 2 {
		return 0
	}
	pid, _ := strconv.Atoi(match[1])
	return pid
}

func parseParenthesizedPID(value string) int {
	match := parenPID.FindStringSubmatch(value)
	if len(match) != 2 {
		return 0
	}
	pid, _ := strconv.Atoi(match[1])
	return pid
}

func readServicePID(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

func commandTextContains(name string, args []string, value string) bool {
	output, err := serviceStatusCommand(name, args...)
	return err == nil && strings.Contains(strings.ToUpper(string(output)), strings.ToUpper(value))
}

func hasRunlevelActivation(name string) bool {
	for level := 0; level <= 6; level++ {
		dir := servicePath(fmt.Sprintf("/etc/rc%d.d", level))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "S") && strings.HasSuffix(entry.Name(), name) {
				return true
			}
		}
	}
	return false
}
