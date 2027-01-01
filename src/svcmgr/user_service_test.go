package svcmgr

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestInstallAndManageUserSystemdService(t *testing.T) {
	originalDetector, originalPrivilege, originalRunner, originalStatus := serviceManagerDetector, serviceCanInstallSystem, serviceCommandRunner, serviceStatusCommand
	t.Cleanup(func() {
		serviceManagerDetector, serviceCanInstallSystem, serviceCommandRunner, serviceStatusCommand = originalDetector, originalPrivilege, originalRunner, originalStatus
	})
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	serviceCanInstallSystem = func() bool { return false }
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	var commands []string
	serviceCommandRunner = func(name string, args ...string) error {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	serviceStatusCommand = func(string, ...string) ([]byte, error) { return []byte("loaded\nactive\nenabled\n123\n"), nil }
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	unitPath := filepath.Join(home, ".config", "systemd", "user", "jokes.service")
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "WantedBy=default.target") || strings.Contains(string(unit), "ProtectSystem=") {
		t.Fatalf("user unit is missing user-manager configuration or contains system-only hardening: %s", unit)
	}
	wantInstall := []string{"systemctl --user daemon-reload", "systemctl --user enable jokes", "systemctl --user start jokes"}
	if !reflect.DeepEqual(commands, wantInstall) {
		t.Fatalf("user install commands = %v, want %v", commands, wantInstall)
	}
	commands = nil
	if err := Start(); err != nil {
		t.Fatal(err)
	}
	if err := Stop(); err != nil {
		t.Fatal(err)
	}
	if err := Restart(); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	wantLifecycle := []string{
		"systemctl --user start jokes", "systemctl --user stop jokes", "systemctl --user restart jokes",
		"systemctl --user stop jokes", "systemctl --user disable jokes", "systemctl --user daemon-reload",
	}
	if !reflect.DeepEqual(commands, wantLifecycle) {
		t.Fatalf("user lifecycle commands = %v, want %v", commands, wantLifecycle)
	}
	if _, err := os.Stat(unitPath); !os.IsNotExist(err) {
		t.Fatalf("user unit still exists after uninstall: %v", err)
	}
}

func TestUserConfigDirectoryIgnoresRelativeXDGConfigHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "relative/config")
	if got, want := userConfigDirectory(), filepath.Join(home, ".config"); got != want {
		t.Fatalf("userConfigDirectory() = %q, want %q", got, want)
	}
}

func TestInstallUserLaunchAgentEscapesAndUsesUserScope(t *testing.T) {
	originalDetector, originalPrivilege, originalRunner := serviceManagerDetector, serviceCanInstallSystem, serviceCommandRunner
	t.Cleanup(func() {
		serviceManagerDetector, serviceCanInstallSystem, serviceCommandRunner = originalDetector, originalPrivilege, originalRunner
	})
	serviceManagerDetector = func() ServiceType { return ServiceLaunchd }
	serviceCanInstallSystem = func() bool { return false }
	home := filepath.Join(t.TempDir(), "user&profile")
	t.Setenv("HOME", home)
	var commands []string
	serviceCommandRunner = func(name string, args ...string) error {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "io.github.apimgr.jokes.plist")
	startCommand, supported := StartCommand()
	quotedPath := "'" + strings.ReplaceAll(plistPath, "'", "'\\''") + "'"
	if !supported || !strings.Contains(startCommand, "launchctl bootstrap gui/0 '") || !strings.Contains(startCommand, quotedPath) || !strings.Contains(startCommand, " && launchctl kickstart -k gui/0/io.github.apimgr.jokes") {
		t.Fatalf("StartCommand() = %q, %t; want detected LaunchAgent start commands", startCommand, supported)
	}
	plist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plist), "user&amp;profile") {
		t.Fatalf("user LaunchAgent path was not XML escaped: %s", plist)
	}
	if len(commands) != 3 || commands[0] != "launchctl bootstrap gui/0 "+plistPath || !strings.Contains(commands[1], "launchctl enable gui/0/io.github.apimgr.jokes") || !strings.Contains(commands[2], "launchctl kickstart -k gui/0/io.github.apimgr.jokes") {
		t.Fatalf("user LaunchAgent commands = %v", commands)
	}
}
