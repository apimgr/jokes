package svcmgr

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

var (
	appName = "jokes"
	orgName = "apimgr"
)

var (
	serviceManagerDetector  = DetectServiceManager
	serviceCanInstallSystem = hasSystemInstallPrivileges
	serviceLookPath         = exec.LookPath
	serviceStat             = os.Stat
	s6ScanRunningFunc       = s6ScanRunning
	serviceCommandRunner    = func(name string, args ...string) error {
		return exec.Command(name, args...).Run()
	}
	serviceRoot = "/"
)

// ServiceType represents the type of service manager
type ServiceType int

const (
	ServiceUnknown ServiceType = iota
	ServiceSystemd
	ServiceRunit
	ServiceLaunchd
	ServiceWindows
	ServiceBSDRC
	ServiceOpenRC
	ServiceS6
	ServiceSysV
)

func servicePath(path string) string {
	if runtime.GOOS == "windows" && filepath.VolumeName(path) != "" {
		return path
	}
	return filepath.Join(serviceRoot, strings.TrimLeft(path, "/"))
}

func launchdLabel() string { return "io.github." + orgName + "." + appName }

// DetectServiceManager detects the system's service manager
func DetectServiceManager() ServiceType {
	switch runtime.GOOS {
	case "linux":
		return detectLinuxServiceManager()

	case "darwin":
		return ServiceLaunchd

	case "windows":
		return ServiceWindows

	case "freebsd", "openbsd", "netbsd":
		return ServiceBSDRC

	default:
		return ServiceUnknown
	}
}

func detectLinuxServiceManager() ServiceType {
	if _, err := serviceStat(servicePath("/run/systemd/system")); err == nil {
		return ServiceSystemd
	}
	if _, err := serviceStat(servicePath("/sbin/openrc-run")); err == nil {
		if _, err := serviceStat(servicePath("/run/openrc")); err == nil {
			return ServiceOpenRC
		}
	}
	if _, err := serviceStat(servicePath("/etc/runit")); err == nil {
		return ServiceRunit
	}
	if _, err := serviceLookPath("sv"); err == nil {
		return ServiceRunit
	}
	if _, err := serviceLookPath("s6-svc"); err == nil && s6ScanRunningFunc() {
		return ServiceS6
	}
	if _, err := serviceStat(servicePath("/etc/init.d")); err == nil {
		if _, err := serviceLookPath("update-rc.d"); err == nil {
			return ServiceSysV
		}
		if _, err := serviceLookPath("chkconfig"); err == nil {
			return ServiceSysV
		}
	}
	return ServiceUnknown
}

func s6ScanRunning() bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err == nil && strings.Contains(string(data), "s6-svscan") {
			return true
		}
	}
	return false
}

// Install installs the service for the detected service manager
func Install() error {
	serviceType := serviceManagerDetector()
	if !serviceCanInstallSystem() {
		switch serviceType {
		case ServiceSystemd:
			return installUserSystemd()
		case ServiceLaunchd:
			return installUserLaunchd()
		default:
			return fmt.Errorf("user service installation is not supported for %s", managerName(serviceType))
		}
	}
	if serviceType != ServiceWindows {
		if err := ensureServiceAccount(); err != nil {
			return err
		}
		if err := prepareServiceDirectories(); err != nil {
			return err
		}
	}

	switch serviceType {
	case ServiceSystemd:
		return installSystemd()
	case ServiceRunit:
		return installRunit()
	case ServiceOpenRC:
		return installOpenRC()
	case ServiceS6:
		return installS6()
	case ServiceSysV:
		return installSysV()
	case ServiceLaunchd:
		return installLaunchd()
	case ServiceWindows:
		return installWindows()
	case ServiceBSDRC:
		return installBSDRC()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Uninstall removes the service
func Uninstall() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		return uninstallUserService(serviceType)
	}

	switch serviceType {
	case ServiceSystemd:
		return uninstallSystemd()
	case ServiceRunit:
		return uninstallRunit()
	case ServiceOpenRC:
		return uninstallOpenRC()
	case ServiceS6:
		return uninstallS6()
	case ServiceSysV:
		return uninstallSysV()
	case ServiceLaunchd:
		return uninstallLaunchd()
	case ServiceWindows:
		return uninstallWindows()
	case ServiceBSDRC:
		return uninstallBSDRC()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Disable stops the service and removes its boot activation while preserving
// its service definition and application data.
func Disable() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		return disableUserService(serviceType)
	}
	var failures []error
	try := func(label string, name string, args ...string) {
		if err := serviceCommandRunner(name, args...); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", label, err))
		}
	}
	switch serviceType {
	case ServiceSystemd:
		try("stop service", "systemctl", "stop", appName)
		try("disable service", "systemctl", "disable", appName)
	case ServiceOpenRC:
		try("stop service", "rc-service", appName, "stop")
		try("disable service", "rc-update", "del", appName, "default")
	case ServiceSysV:
		try("stop service", servicePath("/etc/init.d/"+appName), "stop")
		if _, err := serviceLookPath("update-rc.d"); err == nil {
			try("disable service", "update-rc.d", "-f", appName, "remove")
		} else {
			try("disable service", "chkconfig", appName, "off")
		}
	case ServiceRunit:
		link := servicePath("/var/service/" + appName)
		try("stop service", "sv", "down", link)
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Errorf("remove runit activation link: %w", err))
		}
	case ServiceS6:
		scandir := s6ScanDirectory()
		if scandir == "" {
			failures = append(failures, fmt.Errorf("could not find the running s6-svscan directory"))
			break
		}
		link := filepath.Join(scandir, appName)
		try("stop service", "s6-svc", "-d", link)
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			failures = append(failures, fmt.Errorf("remove s6 activation link: %w", err))
		}
		try("refresh s6 scan directory", "s6-svscanctl", "-a", scandir)
	case ServiceLaunchd:
		try("stop service", "launchctl", "unload", servicePath("/Library/LaunchDaemons/"+launchdLabel()+".plist"))
	case ServiceWindows:
		try("stop service", "sc.exe", "stop", appName)
		try("disable service", "sc.exe", "config", appName, "start=", "disabled")
	case ServiceBSDRC:
		try("stop service", "service", appName, "stop")
		try("disable service", "sysrc", appName+"_enable=NO")
	default:
		return fmt.Errorf("unsupported service manager")
	}
	return errors.Join(failures...)
}

func userServiceDefinitionExists(manager ServiceType) bool {
	path := userServiceDefinitionPath(manager)
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

func userServiceDefinitionPath(manager ServiceType) string {
	switch manager {
	case ServiceSystemd:
		return filepath.Join(userConfigDirectory(), "systemd", "user", appName+".service")
	case ServiceLaunchd:
		return filepath.Join(userHomeDirectory(), "Library", "LaunchAgents", launchdLabel()+".plist")
	default:
		return ""
	}
}

func userConfigDirectory() string {
	if path := os.Getenv("XDG_CONFIG_HOME"); filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(userHomeDirectory(), ".config")
}

func userHomeDirectory() string {
	if path, err := os.UserHomeDir(); err == nil && path != "" {
		return path
	}
	if account, err := user.Current(); err == nil && account.HomeDir != "" {
		return account.HomeDir
	}
	return "."
}

func installUserSystemd() error {
	unitPath := userServiceDefinitionPath(ServiceSystemd)
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve current executable for user service: %w", err)
	}
	quotedExecutable := strings.ReplaceAll(strings.ReplaceAll(executable, `\`, `\\`), `"`, `\"`)
	content := fmt.Sprintf(`[Unit]
Description=%s user service

[Service]
Type=simple
ExecStart="%s"
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=5
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=default.target
`, appName, quotedExecutable)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return fmt.Errorf("create user systemd unit directory: %w", err)
	}
	if err := os.WriteFile(unitPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write user systemd unit: %w", err)
	}
	for _, command := range [][]string{{"daemon-reload"}, {"enable", appName}, {"start", appName}} {
		args := append([]string{"--user"}, command...)
		if err := serviceCommandRunner("systemctl", args...); err != nil {
			return fmt.Errorf("systemd --user %s: %w", strings.Join(command, " "), err)
		}
	}
	return nil
}

func installUserLaunchd() error {
	plistPath := userServiceDefinitionPath(ServiceLaunchd)
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve current executable for user LaunchAgent: %w", err)
	}
	label := launchdLabel()
	logDirectory := filepath.Join(userHomeDirectory(), "Library", "Logs", orgName, appName)
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o700); err != nil {
		return fmt.Errorf("create user LaunchAgents directory: %w", err)
	}
	if err := os.MkdirAll(logDirectory, 0o700); err != nil {
		return fmt.Errorf("create user LaunchAgent log directory: %w", err)
	}
	content := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string></array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, xmlEscape(label), xmlEscape(executable), xmlEscape(filepath.Join(logDirectory, "output.log")), xmlEscape(filepath.Join(logDirectory, "error.log")))
	if err := os.WriteFile(plistPath, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write user LaunchAgent: %w", err)
	}
	if err := serviceCommandRunner("launchctl", "bootstrap", launchdUserDomain(), plistPath); err != nil {
		return fmt.Errorf("load user LaunchAgent: %w", err)
	}
	if err := serviceCommandRunner("launchctl", "enable", launchdUserLabel(label)); err != nil {
		return fmt.Errorf("enable user LaunchAgent: %w", err)
	}
	if err := serviceCommandRunner("launchctl", "kickstart", "-k", launchdUserLabel(label)); err != nil {
		return fmt.Errorf("start user LaunchAgent: %w", err)
	}
	return nil
}

func xmlEscape(value string) string {
	var escaped bytes.Buffer
	if err := xml.EscapeText(&escaped, []byte(value)); err != nil {
		return ""
	}
	return escaped.String()
}

func launchdUserLabel(label string) string { return launchdUserDomain() + "/" + label }

func disableUserService(manager ServiceType) error {
	status, err := GetStatus()
	if err != nil {
		return fmt.Errorf("inspect user service before disabling: %w", err)
	}
	switch manager {
	case ServiceSystemd:
		if status.Running {
			if err := serviceCommandRunner("systemctl", "--user", "stop", appName); err != nil {
				return fmt.Errorf("stop user service: %w", err)
			}
		}
		return serviceCommandRunner("systemctl", "--user", "disable", appName)
	case ServiceLaunchd:
		label := launchdLabel()
		if status.Running {
			if err := serviceCommandRunner("launchctl", "bootout", launchdUserDomain(), userServiceDefinitionPath(ServiceLaunchd)); err != nil {
				return fmt.Errorf("stop user LaunchAgent: %w", err)
			}
		}
		return serviceCommandRunner("launchctl", "disable", launchdUserLabel(label))
	default:
		return fmt.Errorf("user service disable is not supported for %s", managerName(manager))
	}
}

func uninstallUserService(manager ServiceType) error {
	if err := disableUserService(manager); err != nil {
		return err
	}
	if err := os.Remove(userServiceDefinitionPath(manager)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove user service definition: %w", err)
	}
	if manager == ServiceSystemd {
		if err := serviceCommandRunner("systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("reload user systemd units: %w", err)
		}
	}
	return nil
}

// GetBinaryPath returns the path where the binary should be installed
func GetBinaryPath() string {
	switch runtime.GOOS {
	case "windows":
		return fmt.Sprintf(`C:\Program Files\%s\%s\%s.exe`, orgName, appName, appName)
	default:
		return fmt.Sprintf("/usr/local/bin/%s", appName)
	}
}

// installSystemd creates systemd service file
func installSystemd() error {
	binaryPath := GetBinaryPath()
	docsURL := strings.TrimSpace(os.Getenv("DOCS_URL"))
	if docsURL == "" {
		docsURL = fmt.Sprintf("https://github.com/%s/%s/tree/main/docs", orgName, appName)
	}

	serviceContent := fmt.Sprintf(`[Unit]
Description=%[1]s service
Documentation=%[2]s
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=CONFIG_DIR=/etc/%[3]s/%[1]s
Environment=DATA_DIR=/var/lib/%[3]s/%[1]s
Environment=CACHE_DIR=/var/cache/%[3]s/%[1]s
Environment=LOG_DIR=/var/log/%[3]s/%[1]s
Environment=BACKUP_DIR=/mnt/Backups/%[3]s/%[1]s
Environment=DATABASE_DIR=/var/lib/%[3]s/%[1]s/db
Environment=PID_FILE=/var/run/%[3]s/%[1]s/%[1]s.pid
ExecStart=%[4]s
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=5
StandardOutput=journal
StandardError=journal
Environment="HOME=/var/lib/%[3]s/%[1]s"
ProtectSystem=true
ProtectHome=yes
PrivateTmp=yes
ExecStartPre=+/usr/bin/install -d -m 0755 /etc/%[3]s/%[1]s /var/lib/%[3]s/%[1]s /var/cache/%[3]s/%[1]s /var/log/%[3]s/%[1]s /var/run/%[3]s/%[1]s
ExecStartPre=+/usr/bin/chown -R %[1]s:%[1]s /etc/%[3]s/%[1]s /var/lib/%[3]s/%[1]s /var/cache/%[3]s/%[1]s /var/log/%[3]s/%[1]s /var/run/%[3]s/%[1]s
ExecStartPre=+/usr/bin/install -d -m 0755 /mnt/Backups/%[3]s/%[1]s
ExecStartPre=-+/usr/bin/chown %[1]s:%[1]s /mnt/Backups/%[3]s/%[1]s
ReadWritePaths=-/etc/%[3]s/%[1]s
ReadWritePaths=-/var/lib/%[3]s/%[1]s
ReadWritePaths=-/var/cache/%[3]s/%[1]s
ReadWritePaths=-/var/log/%[3]s/%[1]s
ReadWritePaths=-/var/run/%[3]s/%[1]s
ReadWritePaths=-/mnt/Backups/%[3]s/%[1]s
ReadWritePaths=-/usr/local/bin

[Install]
WantedBy=multi-user.target
	`, appName, docsURL, orgName, binaryPath)

	unitPath := servicePath(fmt.Sprintf("/etc/systemd/system/%s.service", appName))

	// Create directories
	dirs := []string{
		filepath.Dir(fmt.Sprintf("/etc/systemd/system/%s.service", appName)),
		fmt.Sprintf("/var/lib/%s/%s", orgName, appName),
		fmt.Sprintf("/var/log/%s/%s", orgName, appName),
		fmt.Sprintf("/etc/%s/%s", orgName, appName),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(servicePath(dir), 0o755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Write service file
	if err := os.WriteFile(unitPath, []byte(serviceContent), 0o644); err != nil {
		return fmt.Errorf("failed to write service file: %w", err)
	}

	// Copy binary if not already in place
	if exePath, err := os.Executable(); err == nil && exePath != servicePath(binaryPath) {
		if err := copyBinary(exePath, servicePath(binaryPath)); err != nil {
			return fmt.Errorf("failed to copy binary: %w", err)
		}
	}

	// Reload systemd
	if err := serviceCommandRunner("systemctl", "daemon-reload"); err != nil {
		return fmt.Errorf("failed to reload systemd: %w", err)
	}

	// Enable service
	if err := serviceCommandRunner("systemctl", "enable", appName); err != nil {
		return fmt.Errorf("failed to enable service: %w", err)
	}
	if err := serviceCommandRunner("systemctl", "start", appName); err != nil {
		return fmt.Errorf("failed to start service: %w", err)
	}

	consolePrintf("✅ Service installed at: %s\n", unitPath)
	consolePrintf("✅ Binary installed at: %s\n", binaryPath)

	return nil
}

// uninstallSystemd removes systemd service
func uninstallSystemd() error {
	unitPath := servicePath(fmt.Sprintf("/etc/systemd/system/%s.service", appName))

	// Stop service if running
	_ = serviceCommandRunner("systemctl", "stop", appName)

	// Disable service
	_ = serviceCommandRunner("systemctl", "disable", appName)

	// Remove service file
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove service file: %w", err)
	}

	// Reload systemd
	_ = serviceCommandRunner("systemctl", "daemon-reload")

	consolePrintf("✅ Service uninstalled: %s\n", unitPath)
	return nil
}

// installRunit creates runit service
func installRunit() error {
	svDir := servicePath(fmt.Sprintf("/etc/sv/%s", appName))
	binaryPath := GetBinaryPath()

	// Create service directory
	if err := os.MkdirAll(svDir, 0o755); err != nil {
		return fmt.Errorf("failed to create service directory: %w", err)
	}

	runScript := fmt.Sprintf(`#!/bin/sh
exec %s 2>&1
`, binaryPath)

	runPath := filepath.Join(svDir, "run")
	if err := os.WriteFile(runPath, []byte(runScript), 0o755); err != nil {
		return fmt.Errorf("failed to write run script: %w", err)
	}

	// Create log directory
	logDir := filepath.Join(svDir, "log")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("failed to create log directory: %w", err)
	}

	logRunScript := fmt.Sprintf("#!/bin/sh\nexec svlogd -tt /var/log/%s/%s\n", orgName, appName)
	logRunPath := filepath.Join(logDir, "run")
	if err := os.WriteFile(logRunPath, []byte(logRunScript), 0o755); err != nil {
		return fmt.Errorf("failed to write log run script: %w", err)
	}

	// Link to service directory
	if err := installBinary(); err != nil {
		return err
	}
	linkPath := servicePath(fmt.Sprintf("/var/service/%s", appName))
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		return err
	}
	if err := os.Symlink(svDir, linkPath); err != nil && !os.IsExist(err) {
		return err
	}
	if err := serviceCommandRunner("sv", "up", appName); err != nil {
		return err
	}

	consolePrintf("✅ Runit service installed at: %s\n", svDir)
	return nil
}

// uninstallRunit removes runit service
func uninstallRunit() error {
	svDir := servicePath(fmt.Sprintf("/etc/sv/%s", appName))
	linkPath := servicePath(fmt.Sprintf("/var/service/%s", appName))

	var failures []error
	if err := serviceCommandRunner("sv", "down", appName); err != nil {
		failures = append(failures, fmt.Errorf("stop runit service: %w", err))
	}

	// Remove link
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		failures = append(failures, fmt.Errorf("remove runit activation link: %w", err))
	}

	// Remove service directory
	if err := os.RemoveAll(svDir); err != nil {
		failures = append(failures, fmt.Errorf("remove runit service directory: %w", err))
	}

	consolePrintf("✅ Runit service uninstalled\n")
	return errors.Join(failures...)
}

func installOpenRC() error {
	path := servicePath("/etc/init.d/" + appName)
	content := fmt.Sprintf(`#!/sbin/openrc-run
name="%[1]s"
description="%[1]s"
command="%[3]s"
export CONFIG_DIR="/etc/%[2]s/%[1]s"
export DATA_DIR="/var/lib/%[2]s/%[1]s"
export HOME="/var/lib/%[2]s/%[1]s"
export CACHE_DIR="/var/cache/%[2]s/%[1]s"
export LOG_DIR="/var/log/%[2]s/%[1]s"
export BACKUP_DIR="/mnt/Backups/%[2]s/%[1]s"
export DATABASE_DIR="/var/lib/%[2]s/%[1]s/db"
export PID_FILE="/var/run/%[2]s/%[1]s/%[1]s.pid"
command_args=""
pidfile="/var/run/%[2]s-%[1]s.pid"
command_background=true
output_log="/var/log/%[2]s/%[1]s/server.log"
error_log="/var/log/%[2]s/%[1]s/error.log"

depend() {
    need net
    after firewall
    use dns logger
}

start_pre() {
    checkpath -d -m 0755 /var/run/%[2]s
    checkpath -d -m 0755 /var/log/%[2]s
    checkpath -d -m 0755 -o %[1]s:%[1]s /var/run/%[2]s/%[1]s
    checkpath -d -m 0755 -o %[1]s:%[1]s /var/log/%[2]s/%[1]s
}
	`, appName, orgName, GetBinaryPath())
	if err := writeServiceScript(path, content); err != nil {
		return err
	}
	if err := installBinary(); err != nil {
		return err
	}
	if err := serviceCommandRunner("rc-update", "add", appName, "default"); err != nil {
		return err
	}
	return serviceCommandRunner("rc-service", appName, "start")
}

func uninstallOpenRC() error {
	_ = serviceCommandRunner("rc-service", appName, "stop")
	_ = serviceCommandRunner("rc-update", "del", appName, "default")
	if err := os.Remove(servicePath("/etc/init.d/" + appName)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func installSysV() error {
	path := servicePath("/etc/init.d/" + appName)
	content := fmt.Sprintf(`#!/bin/sh
### BEGIN INIT INFO
# Provides:          %s
# Required-Start:    $network $remote_fs $syslog
# Required-Stop:     $network $remote_fs $syslog
# Default-Start:     2 3 4 5
# Default-Stop:      0 1 6
# Short-Description: %s
# Description:       %s daemon
### END INIT INFO
NAME=%s
DAEMON=%s
DAEMON_USER=%s
PIDFILE=/var/run/%s-%s.pid
LOGFILE=/var/log/%s/%s/server.log
case "$1" in
 start)
  mkdir -p "$(dirname "$LOGFILE")"
  chown -R "$DAEMON_USER:$DAEMON_USER" "$(dirname "$LOGFILE")"
  start-stop-daemon --start --quiet --background --make-pidfile --pidfile "$PIDFILE" --exec "$DAEMON" --no-close >> "$LOGFILE" 2>&1
  ;;
 stop)
  start-stop-daemon --stop --quiet --pidfile "$PIDFILE" --retry 30
  rm -f "$PIDFILE"
  ;;
 restart) "$0" stop; sleep 1; "$0" start ;;
 status)
  if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then exit 0; else exit 3; fi
  ;;
 *) echo "Usage: $0 {start|stop|restart|status}" >&2; exit 2 ;;
esac
exit 0
`, appName, appName, appName, appName, GetBinaryPath(), appName, orgName, appName, orgName, appName)
	if err := writeServiceScript(path, content); err != nil {
		return err
	}
	if err := installBinary(); err != nil {
		return err
	}
	if _, err := serviceLookPath("update-rc.d"); err == nil {
		if err := serviceCommandRunner("update-rc.d", appName, "defaults"); err != nil {
			return err
		}
	} else if err := serviceCommandRunner("chkconfig", "--add", appName); err != nil {
		return err
	}
	return serviceCommandRunner(servicePath("/etc/init.d/"+appName), "start")
}

func uninstallSysV() error {
	path := servicePath("/etc/init.d/" + appName)
	_ = serviceCommandRunner("service", appName, "stop")
	if _, err := serviceLookPath("update-rc.d"); err == nil {
		_ = serviceCommandRunner("update-rc.d", "-f", appName, "remove")
	} else {
		_ = serviceCommandRunner("chkconfig", "--del", appName)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func installS6() error {
	serviceDir := servicePath("/etc/s6/sv/" + appName)
	if err := os.MkdirAll(filepath.Join(serviceDir, "log"), 0o755); err != nil {
		return err
	}
	if err := writeServiceScript(filepath.Join(serviceDir, "run"), fmt.Sprintf("#!/bin/sh\nexec %s 2>&1\n", GetBinaryPath())); err != nil {
		return err
	}
	if err := writeServiceScript(filepath.Join(serviceDir, "log", "run"), fmt.Sprintf("#!/bin/sh\nexec s6-log n10 s1000000 /var/log/%s/%s\n", orgName, appName)); err != nil {
		return err
	}
	if err := installBinary(); err != nil {
		return err
	}
	scandir := s6ScanDirectory()
	if scandir == "" {
		return fmt.Errorf("could not find the running s6-svscan directory")
	}
	link := filepath.Join(scandir, appName)
	if err := os.Symlink(serviceDir, link); err != nil && !os.IsExist(err) {
		return err
	}
	if err := serviceCommandRunner("s6-svscanctl", "-a", scandir); err != nil {
		return err
	}
	return serviceCommandRunner("s6-svc", "-u", filepath.Join(scandir, appName))
}

func uninstallS6() error {
	scandir := s6ScanDirectory()
	if scandir != "" {
		link := filepath.Join(scandir, appName)
		_ = serviceCommandRunner("s6-svc", "-d", link)
		_ = os.Remove(link)
		_ = serviceCommandRunner("s6-svscanctl", "-a", scandir)
	}
	return os.RemoveAll(servicePath("/etc/s6/sv/" + appName))
}

func s6ScanDirectory() string {
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(data), "\x00")
		for i, arg := range args {
			if strings.Contains(filepath.Base(arg), "s6-svscan") && i+1 < len(args) && args[i+1] != "" {
				return args[i+1]
			}
		}
	}
	if _, err := serviceStat(servicePath("/run/service")); err == nil {
		return servicePath("/run/service")
	}
	return ""
}

func writeServiceScript(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o755)
}

func installBinary() error {
	binaryPath := servicePath(GetBinaryPath())
	if exe, err := os.Executable(); err == nil && exe != binaryPath {
		return copyBinary(exe, binaryPath)
	}
	return nil
}

// installLaunchd creates macOS launchd plist
func installLaunchd() error {
	binaryPath := GetBinaryPath()
	plistPath := servicePath("/Library/LaunchDaemons/" + launchdLabel() + ".plist")

	plistContent := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardErrorPath</key>
    <string>/usr/local/var/log/%s/%s/error.log</string>
    <key>StandardOutPath</key>
    <string>/usr/local/var/log/%s/%s/output.log</string>
</dict>
</plist>
`, launchdLabel(), binaryPath, orgName, appName, orgName, appName)

	// Create directories
	dirs := []string{
		fmt.Sprintf("/usr/local/etc/%s/%s", orgName, appName),
		fmt.Sprintf("/usr/local/var/%s/%s", orgName, appName),
		fmt.Sprintf("/usr/local/var/log/%s/%s", orgName, appName),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(servicePath(dir), 0o755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Write plist file
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plistPath, []byte(plistContent), 0o644); err != nil {
		return fmt.Errorf("failed to write plist file: %w", err)
	}

	// Copy binary
	if exePath, err := os.Executable(); err == nil && exePath != servicePath(binaryPath) {
		if err := copyBinary(exePath, servicePath(binaryPath)); err != nil {
			return fmt.Errorf("failed to copy binary: %w", err)
		}
	}

	consolePrintf("✅ LaunchDaemon installed at: %s\n", plistPath)
	consolePrintln()
	consolePrintln("To load the service:")
	return serviceCommandRunner("launchctl", "load", plistPath)
}

// uninstallLaunchd removes macOS launchd plist
func uninstallLaunchd() error {
	plistPath := servicePath("/Library/LaunchDaemons/" + launchdLabel() + ".plist")

	// Unload if running
	_ = serviceCommandRunner("launchctl", "unload", plistPath)

	// Remove plist
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove plist file: %w", err)
	}

	consolePrintf("✅ LaunchDaemon uninstalled\n")
	return nil
}

// installWindows creates Windows service
func installWindows() error {
	binaryPath := servicePath(GetBinaryPath())

	// Copy binary
	binDir := filepath.Dir(binaryPath)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("failed to create directory: %w", err)
	}

	if exePath, err := os.Executable(); err == nil && exePath != binaryPath {
		if err := copyBinary(exePath, binaryPath); err != nil {
			return fmt.Errorf("failed to copy binary: %w", err)
		}
	}

	if err := createWindowsService(appName, binaryPath, appName, appName+" service"); err != nil {
		return fmt.Errorf("failed to create Windows service: %w", err)
	}
	if err := serviceCommandRunner("sc.exe", "failure", appName, "reset=", "86400", "actions=", "restart/5000"); err != nil {
		return fmt.Errorf("failed to configure Windows service restart recovery: %w", err)
	}
	if err := serviceCommandRunner("sc.exe", "failureflag", appName, "1"); err != nil {
		return fmt.Errorf("failed to enable Windows service recovery for nonzero exit codes: %w", err)
	}
	programData := os.Getenv("ProgramData")
	if strings.TrimSpace(programData) == "" {
		return errors.New("ProgramData is not set")
	}
	appDirectory := filepath.Join(programData, orgName, appName)
	backupDirectory := filepath.Join(programData, "Backups", orgName, appName)
	for _, directory := range []string{
		appDirectory,
		filepath.Join(appDirectory, "config"), filepath.Join(appDirectory, "config", "server.d"),
		filepath.Join(appDirectory, "config", "tor"), filepath.Join(appDirectory, "config", "i2p"),
		filepath.Join(appDirectory, "data"), filepath.Join(appDirectory, "data", "assets"),
		filepath.Join(appDirectory, "data", "security"), filepath.Join(appDirectory, "data", "tor"),
		filepath.Join(appDirectory, "data", "tor", "site"), filepath.Join(appDirectory, "data", "i2p"),
		filepath.Join(appDirectory, "data", "i2p", "site"), filepath.Join(appDirectory, "cache"),
		filepath.Join(appDirectory, "logs"), filepath.Join(appDirectory, "ssl"), backupDirectory,
	} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return fmt.Errorf("create Windows service directory %s: %w", directory, err)
		}
	}
	for _, directory := range []string{appDirectory, backupDirectory} {
		if err := serviceCommandRunner("icacls.exe", directory, "/grant", "NT SERVICE\\"+appName+":(OI)(CI)F", "/T"); err != nil {
			return fmt.Errorf("grant Windows service account access to %s: %w", directory, err)
		}
	}

	consolePrintf("✅ Windows service '%s' installed\n", appName)
	consolePrintln()
	return serviceCommandRunner("sc.exe", "start", appName)
}

// uninstallWindows removes Windows service
func uninstallWindows() error {
	// Stop service
	_ = serviceCommandRunner("sc.exe", "stop", appName)

	// Delete service
	if err := serviceCommandRunner("sc.exe", "delete", appName); err != nil {
		return fmt.Errorf("failed to delete Windows service: %w", err)
	}

	consolePrintf("✅ Windows service '%s' uninstalled\n", appName)
	return nil
}

// installBSDRC creates BSD rc.d script
func installBSDRC() error {
	binaryPath := GetBinaryPath()
	rcPath := servicePath(fmt.Sprintf("/usr/local/etc/rc.d/%s", appName))

	rcContent := fmt.Sprintf(`#!/bin/sh

# PROVIDE: %s
# REQUIRE: NETWORKING
# KEYWORD: shutdown

. /etc/rc.subr

name="%s"
rcvar="%s_enable"
# The daemon supervisor owns this PID file; it is not the server's PID file.
pidfile="/var/run/%s-%s.pid"
command="/usr/sbin/daemon"
command_args="-P ${pidfile} -r -f %s"
start_precmd="%s_prestart"

%s_prestart()
{
    install -d -m 0755 /var/run/%s/%s /var/log/%s/%s
}

load_rc_config $name
: ${%s_enable:="NO"}

run_rc_command "$1"
`, appName, appName, appName, orgName, appName, binaryPath, appName, appName, orgName, appName, orgName, appName, appName)

	if err := os.MkdirAll(filepath.Dir(rcPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(rcPath, []byte(rcContent), 0o755); err != nil {
		return fmt.Errorf("failed to write rc.d script: %w", err)
	}

	// Copy binary
	if exePath, err := os.Executable(); err == nil && exePath != servicePath(binaryPath) {
		if err := copyBinary(exePath, servicePath(binaryPath)); err != nil {
			return fmt.Errorf("failed to copy binary: %w", err)
		}
	}

	consolePrintf("✅ BSD rc.d script installed at: %s\n", rcPath)
	consolePrintln()
	if err := serviceCommandRunner("sysrc", appName+"_enable=YES"); err != nil {
		return err
	}
	return serviceCommandRunner("service", appName, "start")
}

// uninstallBSDRC removes BSD rc.d script
func uninstallBSDRC() error {
	rcPath := servicePath(fmt.Sprintf("/usr/local/etc/rc.d/%s", appName))

	// Stop service
	_ = serviceCommandRunner("service", appName, "stop")

	// Remove script
	if err := os.Remove(rcPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove rc.d script: %w", err)
	}

	consolePrintf("✅ BSD rc.d script uninstalled\n")
	return nil
}

// copyBinary copies the binary to the destination
func copyBinary(src, dst string) error {
	// Create destination directory if needed
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	// Read source
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}

	// Write to destination
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		return err
	}

	return nil
}

// Start starts the service
func Start() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		return startUserService(serviceType)
	}

	switch serviceType {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "start", appName)
	case ServiceRunit:
		return serviceCommandRunner("sv", "start", appName)
	case ServiceOpenRC:
		return serviceCommandRunner("rc-service", appName, "start")
	case ServiceS6:
		return serviceCommandRunner("s6-svc", "-u", filepath.Join(s6ScanDirectory(), appName))
	case ServiceSysV:
		return serviceCommandRunner(servicePath("/etc/init.d/"+appName), "start")
	case ServiceLaunchd:
		plistPath := "/Library/LaunchDaemons/" + launchdLabel() + ".plist"
		return serviceCommandRunner("launchctl", "load", plistPath)
	case ServiceWindows:
		return serviceCommandRunner("sc.exe", "start", appName)
	case ServiceBSDRC:
		return serviceCommandRunner("service", appName, "start")
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// StartCommand reports the detected service start command without running it.
func StartCommand() (string, bool) {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		switch serviceType {
		case ServiceSystemd:
			return "systemctl --user start " + appName, true
		case ServiceLaunchd:
			path := userServiceDefinitionPath(ServiceLaunchd)
			command := "launchctl bootstrap " + launchdUserDomain() + " " + quoteCommandArgument(path)
			command += " && launchctl kickstart -k " + launchdUserLabel(launchdLabel())
			return command, true
		}
	}

	switch serviceType {
	case ServiceSystemd:
		return "systemctl start " + appName, true
	case ServiceRunit:
		return "sv start " + appName, true
	case ServiceOpenRC:
		return "rc-service " + appName + " start", true
	case ServiceS6:
		return "s6-svc -u " + quoteCommandArgument(filepath.Join(s6ScanDirectory(), appName)), true
	case ServiceSysV:
		return quoteCommandArgument(servicePath("/etc/init.d/"+appName)) + " start", true
	case ServiceLaunchd:
		return "launchctl load /Library/LaunchDaemons/" + launchdLabel() + ".plist", true
	case ServiceWindows:
		return "sc.exe start " + appName, true
	case ServiceBSDRC:
		return "service " + appName + " start", true
	default:
		return "", false
	}
}

func quoteCommandArgument(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

// Stop stops the service
func Stop() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		return stopUserService(serviceType)
	}

	switch serviceType {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "stop", appName)
	case ServiceRunit:
		return serviceCommandRunner("sv", "stop", appName)
	case ServiceOpenRC:
		return serviceCommandRunner("rc-service", appName, "stop")
	case ServiceS6:
		return serviceCommandRunner("s6-svc", "-d", filepath.Join(s6ScanDirectory(), appName))
	case ServiceSysV:
		return serviceCommandRunner(servicePath("/etc/init.d/"+appName), "stop")
	case ServiceLaunchd:
		plistPath := "/Library/LaunchDaemons/" + launchdLabel() + ".plist"
		return serviceCommandRunner("launchctl", "unload", plistPath)
	case ServiceWindows:
		return serviceCommandRunner("sc.exe", "stop", appName)
	case ServiceBSDRC:
		return serviceCommandRunner("service", appName, "stop")
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Restart restarts the service
func Restart() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		switch serviceType {
		case ServiceSystemd:
			return serviceCommandRunner("systemctl", "--user", "restart", appName)
		case ServiceLaunchd:
			return serviceCommandRunner("launchctl", "kickstart", "-k", launchdUserLabel(launchdLabel()))
		}
	}

	switch serviceType {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "restart", appName)
	case ServiceRunit:
		return serviceCommandRunner("sv", "restart", appName)
	case ServiceOpenRC:
		return serviceCommandRunner("rc-service", appName, "restart")
	case ServiceS6:
		return serviceCommandRunner("s6-svc", "-r", filepath.Join(s6ScanDirectory(), appName))
	case ServiceSysV:
		return serviceCommandRunner(servicePath("/etc/init.d/"+appName), "restart")
	case ServiceLaunchd:
		if err := Stop(); err != nil {
			return err
		}
		return Start()
	case ServiceWindows:
		if err := serviceCommandRunner("sc.exe", "stop", appName); err != nil {
			return err
		}
		return serviceCommandRunner("sc.exe", "start", appName)
	case ServiceBSDRC:
		return serviceCommandRunner("service", appName, "restart")
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Reload sends reload signal to the service
func Reload() error {
	serviceType := serviceManagerDetector()
	if userServiceDefinitionExists(serviceType) {
		switch serviceType {
		case ServiceSystemd:
			return serviceCommandRunner("systemctl", "--user", "reload", appName)
		case ServiceLaunchd:
			return serviceCommandRunner("launchctl", "kickstart", "-k", launchdUserLabel(launchdLabel()))
		}
	}

	switch serviceType {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "reload", appName)
	case ServiceRunit:
		return serviceCommandRunner("sv", "hup", appName)
	case ServiceS6:
		return serviceCommandRunner("s6-svc", "-h", filepath.Join(s6ScanDirectory(), appName))
	default:
		// For others, restart is the fallback
		return Restart()
	}
}

func startUserService(manager ServiceType) error {
	switch manager {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "--user", "start", appName)
	case ServiceLaunchd:
		path := userServiceDefinitionPath(ServiceLaunchd)
		if err := serviceCommandRunner("launchctl", "bootstrap", launchdUserDomain(), path); err != nil {
			return fmt.Errorf("load user LaunchAgent: %w", err)
		}
		return serviceCommandRunner("launchctl", "kickstart", launchdUserLabel(launchdLabel()))
	default:
		return fmt.Errorf("user service start is not supported for %s", managerName(manager))
	}
}

func stopUserService(manager ServiceType) error {
	switch manager {
	case ServiceSystemd:
		return serviceCommandRunner("systemctl", "--user", "stop", appName)
	case ServiceLaunchd:
		return serviceCommandRunner("launchctl", "bootout", launchdUserDomain(), userServiceDefinitionPath(ServiceLaunchd))
	default:
		return fmt.Errorf("user service stop is not supported for %s", managerName(manager))
	}
}
