package svcmgr

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestDetectServiceManager(t *testing.T) {
	got := DetectServiceManager()

	valid := map[ServiceType]bool{
		ServiceUnknown: true,
		ServiceSystemd: true,
		ServiceRunit:   true,
		ServiceLaunchd: true,
		ServiceWindows: true,
		ServiceBSDRC:   true,
		ServiceOpenRC:  true,
		ServiceS6:      true,
		ServiceSysV:    true,
	}
	if !valid[got] {
		t.Errorf("DetectServiceManager() = %v, not a recognized ServiceType", got)
	}

	switch runtime.GOOS {
	case "darwin":
		if got != ServiceLaunchd {
			t.Errorf("DetectServiceManager() on darwin = %v, want ServiceLaunchd", got)
		}
	case "windows":
		if got != ServiceWindows {
			t.Errorf("DetectServiceManager() on windows = %v, want ServiceWindows", got)
		}
	case "freebsd", "openbsd", "netbsd":
		if got != ServiceBSDRC {
			t.Errorf("DetectServiceManager() on %s = %v, want ServiceBSDRC", runtime.GOOS, got)
		}
	}
}

func TestStartCommandReportsWithoutRunningService(t *testing.T) {
	oldDetector, oldRunner := serviceManagerDetector, serviceCommandRunner
	t.Cleanup(func() {
		serviceManagerDetector, serviceCommandRunner = oldDetector, oldRunner
	})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	serviceCommandRunner = func(string, ...string) error {
		t.Fatal("StartCommand invoked the service manager")
		return nil
	}
	if command, ok := StartCommand(); !ok || command != "systemctl start jokes" {
		t.Fatalf("StartCommand() = %q, %t; want systemctl start jokes, true", command, ok)
	}

	serviceManagerDetector = func() ServiceType { return ServiceUnknown }
	if command, ok := StartCommand(); ok || command != "" {
		t.Fatalf("StartCommand() for an unsupported manager = %q, %t; want empty, false", command, ok)
	}
}

func TestStartCommandUsesUserServiceScope(t *testing.T) {
	oldDetector := serviceManagerDetector
	t.Cleanup(func() { serviceManagerDetector = oldDetector })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "")
	unit := filepath.Join(home, ".config", "systemd", "user", "jokes.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	if command, ok := StartCommand(); !ok || command != "systemctl --user start jokes" {
		t.Fatalf("StartCommand() = %q, %t; want user systemd command", command, ok)
	}
}

func TestDetectLinuxManagerPrecedence(t *testing.T) {
	oldRoot, oldStat, oldLook, oldS6 := serviceRoot, serviceStat, serviceLookPath, s6ScanRunningFunc
	t.Cleanup(func() {
		serviceRoot, serviceStat, serviceLookPath, s6ScanRunningFunc = oldRoot, oldStat, oldLook, oldS6
	})
	serviceRoot = t.TempDir()
	for _, path := range []string{"/run/systemd/system", "/sbin/openrc-run", "/run/openrc", "/etc/runit", "/etc/init.d"} {
		if err := os.MkdirAll(servicePath(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	serviceLookPath = func(name string) (string, error) {
		if name == "update-rc.d" || name == "s6-svc" || name == "sv" {
			return "/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	serviceStat = os.Stat
	s6ScanRunningFunc = func() bool { return true }
	if got := detectLinuxServiceManager(); got != ServiceSystemd {
		t.Fatalf("systemd precedence = %v", got)
	}
	_ = os.RemoveAll(servicePath("/run/systemd/system"))
	if got := detectLinuxServiceManager(); got != ServiceOpenRC {
		t.Fatalf("OpenRC precedence = %v", got)
	}
	_ = os.RemoveAll(servicePath("/sbin/openrc-run"))
	if got := detectLinuxServiceManager(); got != ServiceRunit {
		t.Fatalf("runit precedence = %v", got)
	}
	_ = os.RemoveAll(servicePath("/etc/runit"))
	serviceLookPath = func(name string) (string, error) {
		if name == "s6-svc" || name == "chkconfig" {
			return "/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	if got := detectLinuxServiceManager(); got != ServiceS6 {
		t.Fatalf("s6 detection = %v", got)
	}
	s6ScanRunningFunc = func() bool { return false }
	if got := detectLinuxServiceManager(); got != ServiceSysV {
		t.Fatalf("SysV detection = %v", got)
	}
	serviceLookPath = func(name string) (string, error) {
		if name == "systemctl" || name == "update-rc.d" {
			return "/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	if got := detectLinuxServiceManager(); got != ServiceSysV {
		t.Fatalf("SysV detection with installed but inactive systemctl = %v", got)
	}
}

func TestGetStatusReportsSystemdStateAndPID(t *testing.T) {
	oldRoot, oldDetector, oldCommand := serviceRoot, serviceManagerDetector, serviceStatusCommand
	t.Cleanup(func() {
		serviceRoot, serviceManagerDetector, serviceStatusCommand = oldRoot, oldDetector, oldCommand
	})
	serviceRoot = t.TempDir()
	unit := servicePath("/etc/systemd/system/jokes.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	serviceStatusCommand = func(name string, args ...string) ([]byte, error) {
		return []byte("loaded\nactive\nenabled\n1234\n"), nil
	}
	status, err := GetStatus()
	if err != nil {
		t.Fatal(err)
	}
	if status.Manager != "systemd" || !status.Installed || !status.Running || !status.Enabled || status.PID != 1234 || status.State != "running" {
		t.Fatalf("GetStatus() = %+v", status)
	}
}

func TestGetStatusReportsDisabledSystemdUnit(t *testing.T) {
	oldRoot, oldDetector, oldCommand := serviceRoot, serviceManagerDetector, serviceStatusCommand
	t.Cleanup(func() {
		serviceRoot, serviceManagerDetector, serviceStatusCommand = oldRoot, oldDetector, oldCommand
	})
	serviceRoot = t.TempDir()
	unit := servicePath("/etc/systemd/system/jokes.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	serviceStatusCommand = func(name string, args ...string) ([]byte, error) {
		return []byte("loaded\ninactive\ndisabled\n0\n"), nil
	}
	status, err := GetStatus()
	if err != nil {
		t.Fatal(err)
	}
	if !status.Installed || status.Running || status.Enabled || status.State != "disabled" {
		t.Fatalf("GetStatus() = %+v, want installed and disabled", status)
	}
}

func TestGetBinaryPath(t *testing.T) {
	path := GetBinaryPath()
	if path == "" {
		t.Fatal("GetBinaryPath() returned empty string")
	}

	if runtime.GOOS == "windows" {
		if !strings.Contains(path, "jokes.exe") {
			t.Errorf("GetBinaryPath() = %q, want it to contain jokes.exe", path)
		}
		return
	}

	if !filepath.IsAbs(path) {
		t.Errorf("GetBinaryPath() = %q, want an absolute path", path)
	}
	if !strings.HasSuffix(path, "/jokes") {
		t.Errorf("GetBinaryPath() = %q, want it to end with /jokes", path)
	}
}

func TestCopyBinary(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src-binary")
	dst := filepath.Join(dir, "nested", "dst-binary")
	content := []byte("fake binary contents")

	if err := os.WriteFile(src, content, 0o755); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	if err := copyBinary(src, dst); err != nil {
		t.Fatalf("copyBinary() error = %v", err)
	}

	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile(dst) error = %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("copied content = %q, want %q", got, content)
	}

	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("Stat(dst) error = %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("copied file mode = %v, want executable bit set", info.Mode())
	}
}

func TestCopyBinaryMissingSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "does-not-exist")
	dst := filepath.Join(dir, "dst")

	if err := copyBinary(src, dst); err == nil {
		t.Fatal("copyBinary() error = nil, want error for missing source file")
	}
}

func TestInstallUninstallUnsupportedManager(t *testing.T) {
	originalDetector := serviceManagerDetector
	serviceManagerDetector = func() ServiceType { return ServiceUnknown }
	t.Cleanup(func() { serviceManagerDetector = originalDetector })

	if err := Install(); err == nil {
		t.Error("Install() error = nil, want error for unsupported service manager")
	}
	if err := Uninstall(); err == nil {
		t.Error("Uninstall() error = nil, want error for unsupported service manager")
	}
}

func TestServiceAccountIDSelectionAndUserInstall(t *testing.T) {
	id, err := availableServiceID()
	if err == nil {
		if id < 200 || id > 899 {
			t.Fatalf("availableServiceID() = %d, want a value in 200-899", id)
		}
		if _, reserved := reservedServiceIDs[id]; reserved {
			t.Fatalf("availableServiceID() selected reserved ID %d", id)
		}
	} else if !strings.Contains(err.Error(), "no available system UID/GID") {
		t.Fatalf("availableServiceID() error = %v", err)
	}

	oldRoot := serviceRoot
	serviceRoot = t.TempDir()
	t.Cleanup(func() { serviceRoot = oldRoot })
	if err := ensureServiceAccount(); err != nil {
		t.Fatalf("ensureServiceAccount() for isolated user install = %v", err)
	}
	if err := prepareServiceDirectories(); err != nil {
		t.Fatalf("prepareServiceDirectories() for isolated user install = %v", err)
	}
}

func TestServiceAccountCommandFailureIsReported(t *testing.T) {
	if err := runAccountCommand("go", "version"); err != nil {
		t.Fatalf("runAccountCommand() success = %v", err)
	}
	err := runAccountCommand("go", "this-is-not-a-go-subcommand")
	if err == nil || !strings.Contains(err.Error(), "manage service account") {
		t.Fatalf("runAccountCommand() output failure = %v, want a contextual command failure", err)
	}
	err = runAccountCommand("jokes-test-command-that-does-not-exist")
	if err == nil || !strings.Contains(err.Error(), "manage service account") {
		t.Fatalf("runAccountCommand() error = %v, want a contextual command failure", err)
	}
}

func TestEnsureServiceAccountCreatesReservedRangeIdentity(t *testing.T) {
	old := struct {
		root          string
		current       func() (*user.User, error)
		lookupUser    func(string) (*user.User, error)
		lookupGroup   func(string) (*user.Group, error)
		lookupID      func(string) (*user.User, error)
		lookupGroupID func(string) (*user.Group, error)
		lookPath      func(string) (string, error)
		command       func(string, ...string) ([]byte, error)
	}{serviceRoot, serviceCurrentUser, serviceLookupUser, serviceLookupGroup, serviceLookupID, serviceLookupGroupID, serviceAccountLookPath, serviceAccountCommandRun}
	t.Cleanup(func() {
		serviceRoot = old.root
		serviceCurrentUser = old.current
		serviceLookupUser = old.lookupUser
		serviceLookupGroup = old.lookupGroup
		serviceLookupID = old.lookupID
		serviceLookupGroupID = old.lookupGroupID
		serviceAccountLookPath = old.lookPath
		serviceAccountCommandRun = old.command
	})
	serviceRoot = "/"
	serviceCurrentUser = func() (*user.User, error) { return &user.User{Uid: "0"}, nil }
	serviceLookupUser = func(string) (*user.User, error) { return nil, user.UnknownUserError(appName) }
	serviceLookupGroup = func(string) (*user.Group, error) { return nil, user.UnknownGroupError(appName) }
	serviceLookupID = func(string) (*user.User, error) { return nil, user.UnknownUserIdError(898) }
	serviceLookupGroupID = func(string) (*user.Group, error) { return nil, user.UnknownGroupIdError("898") }
	serviceAccountLookPath = func(name string) (string, error) {
		if name == "groupadd" {
			return "/usr/sbin/groupadd", nil
		}
		return "", errors.New("not found")
	}
	var commands [][]string
	serviceAccountCommandRun = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return nil, nil
	}
	if err := ensureServiceAccount(); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 2 || commands[0][0] != "groupadd" || commands[1][0] != "useradd" {
		t.Fatalf("account creation commands = %v", commands)
	}
	if !reflect.DeepEqual(commands[0][1:], []string{"--system", "--gid", "899", appName}) {
		t.Fatalf("group creation arguments = %v", commands[0])
	}
	if !strings.Contains(strings.Join(commands[1], " "), "--no-create-home") {
		t.Fatalf("user creation did not disable home creation: %v", commands[1])
	}
}

func TestRemoveServiceAccountOnlyRemovesInstallerAccount(t *testing.T) {
	old := struct {
		root     string
		current  func() (*user.User, error)
		lookup   func(string) (*user.User, error)
		group    func(string) (*user.Group, error)
		shell    func(string) (string, error)
		lookPath func(string) (string, error)
		command  func(string, ...string) ([]byte, error)
	}{serviceRoot, serviceCurrentUser, serviceLookupUser, serviceLookupGroup, serviceAccountShellLookup, serviceAccountLookPath, serviceAccountCommandRun}
	t.Cleanup(func() {
		serviceRoot = old.root
		serviceCurrentUser = old.current
		serviceLookupUser = old.lookup
		serviceLookupGroup = old.group
		serviceAccountShellLookup = old.shell
		serviceAccountLookPath = old.lookPath
		serviceAccountCommandRun = old.command
	})
	serviceRoot = "/"
	serviceCurrentUser = func() (*user.User, error) { return &user.User{Uid: "0"}, nil }
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "899", Gid: "899", Username: appName, Name: appName + " service account"}, nil
	}
	serviceLookupGroup = func(string) (*user.Group, error) { return &user.Group{Gid: "899"}, nil }
	serviceAccountShellLookup = func(string) (string, error) { return "/sbin/nologin", nil }
	var commands []string
	serviceAccountCommandRun = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	if err := RemoveAccount(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(commands, []string{"userdel jokes", "groupdel jokes"}) {
		t.Fatalf("account deletion commands = %v", commands)
	}
	commands = nil
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "1000", Gid: "1000", Username: appName, Name: appName + " service account"}, nil
	}
	if err := RemoveAccount(); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 0 {
		t.Fatalf("pre-existing account deletion commands = %v, want none", commands)
	}
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "899", Gid: "899", Username: appName, Name: appName + " service account"}, nil
	}
	serviceAccountLookPath = func(name string) (string, error) {
		if name == "deluser" || name == "delgroup" {
			return "/usr/sbin/" + name, nil
		}
		return "", errors.New("not found")
	}
	if err := RemoveAccount(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(commands, []string{"deluser jokes", "delgroup jokes"}) {
		t.Fatalf("Alpine account deletion commands = %v", commands)
	}
}

func TestPrepareRuntimeCreatesAndAssignsServiceDirectories(t *testing.T) {
	old := struct {
		root    string
		home    string
		current func() (*user.User, error)
		lookup  func(string) (*user.User, error)
		group   func(string) (*user.Group, error)
		shell   func(string) (string, error)
		command func(string, ...string) ([]byte, error)
	}{serviceRoot, serviceAccountHome, serviceCurrentUser, serviceLookupUser, serviceLookupGroup, serviceAccountShellLookup, serviceAccountCommandRun}
	t.Cleanup(func() {
		serviceRoot = old.root
		serviceAccountHome = old.home
		serviceCurrentUser = old.current
		serviceLookupUser = old.lookup
		serviceLookupGroup = old.group
		serviceAccountShellLookup = old.shell
		serviceAccountCommandRun = old.command
	})
	serviceRoot = "/"
	serviceCurrentUser = func() (*user.User, error) { return &user.User{Uid: "0"}, nil }
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "899", Gid: "899", Username: appName}, nil
	}
	serviceLookupGroup = func(string) (*user.Group, error) { return &user.Group{Gid: "899"}, nil }
	serviceAccountShellLookup = func(string) (string, error) { return "/sbin/nologin", nil }
	var commands [][]string
	serviceAccountCommandRun = func(name string, args ...string) ([]byte, error) {
		commands = append(commands, append([]string{name}, args...))
		return nil, nil
	}
	root := t.TempDir()
	directories := []string{filepath.Join(root, "config"), filepath.Join(root, "data")}
	backup := filepath.Join(root, "backup")
	data := filepath.Join(root, "data")
	if err := PrepareRuntime(directories, backup, data); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 3 {
		t.Fatalf("ownership commands = %v, want two runtime paths and backup", commands)
	}
	if !reflect.DeepEqual(commands[0], []string{"chown", "-R", appName + ":" + appName, directories[0]}) || !reflect.DeepEqual(commands[1], []string{"chown", "-R", appName + ":" + appName, directories[1]}) {
		t.Fatalf("runtime ownership commands = %v", commands[:2])
	}
	if !reflect.DeepEqual(commands[2], []string{"chown", appName + ":" + appName, backup}) {
		t.Fatalf("backup ownership command = %v, want top-level-only chown", commands[2])
	}
	for _, directory := range append(directories, backup) {
		if info, err := os.Stat(directory); err != nil || !info.IsDir() {
			t.Fatalf("runtime directory %s: info=%v err=%v", directory, info, err)
		}
	}
}

func TestRuntimeDirectoryModesAndPrivateDescendants(t *testing.T) {
	root := t.TempDir()
	public := filepath.Join(root, "cache")
	assets := filepath.Join(root, "data", "assets")
	ssl := filepath.Join(root, "config", "ssl")
	sslChild := filepath.Join(ssl, "letsencrypt")
	security := filepath.Join(root, "data", "security")
	tor := filepath.Join(root, "data", "tor")
	torSite := filepath.Join(tor, "site")
	for _, directory := range []string{public, assets, ssl, sslChild, security, tor, torSite} {
		if err := os.MkdirAll(directory, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(directory, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	assetFile := filepath.Join(assets, "logo.svg")
	secretFile := filepath.Join(security, "key")
	torFile := filepath.Join(torSite, "hostname")
	for _, file := range []string{assetFile, secretFile, torFile} {
		if err := os.WriteFile(file, []byte("fixture"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(file, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	directories := []string{public, assets, ssl, sslChild, security, tor, torSite}
	if err := PrepareSystemRuntime(directories); err != nil {
		t.Fatal(err)
	}
	assertMode := func(path string, want os.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("mode for %s = %04o, want %04o", path, got, want)
		}
	}
	assertMode(public, 0o755)
	assertMode(assets, 0o700)
	assertMode(assetFile, 0o600)
	assertMode(sslChild, 0o700)
	assertMode(security, 0o700)
	assertMode(secretFile, 0o600)
	assertMode(torSite, 0o700)
	assertMode(torFile, 0o600)
	userDir := filepath.Join(root, "user-cache")
	if err := PrepareUserRuntime([]string{userDir}); err != nil {
		t.Fatal(err)
	}
	assertMode(userDir, 0o700)
	if err := VerifyRuntimeWritable([]string{public, assets, sslChild, security, torSite, userDir}); err != nil {
		t.Fatalf("VerifyRuntimeWritable() = %v", err)
	}
}

func TestRuntimeIdentityValidatesServiceAccount(t *testing.T) {
	oldLookup := serviceLookupUser
	t.Cleanup(func() { serviceLookupUser = oldLookup })
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "899", Gid: "899"}, nil
	}
	uid, gid, err := RuntimeIdentity()
	if err != nil || uid != 899 || gid != 899 {
		t.Fatalf("RuntimeIdentity() = %d, %d, %v", uid, gid, err)
	}
	serviceLookupUser = func(string) (*user.User, error) {
		return &user.User{Uid: "root", Gid: "root"}, nil
	}
	if _, _, err := RuntimeIdentity(); err == nil {
		t.Fatal("RuntimeIdentity() accepted nonnumeric identity")
	}
}

func TestServiceLifecycleDispatch(t *testing.T) {
	originalDetector := serviceManagerDetector
	originalRunner := serviceCommandRunner
	t.Cleanup(func() {
		serviceManagerDetector = originalDetector
		serviceCommandRunner = originalRunner
	})

	tests := []struct {
		name    string
		manager ServiceType
		call    func() error
		want    []string
	}{
		{"systemd start", ServiceSystemd, Start, []string{"systemctl start jokes"}},
		{"systemd stop", ServiceSystemd, Stop, []string{"systemctl stop jokes"}},
		{"systemd restart", ServiceSystemd, Restart, []string{"systemctl restart jokes"}},
		{"systemd reload", ServiceSystemd, Reload, []string{"systemctl reload jokes"}},
		{"runit start", ServiceRunit, Start, []string{"sv start jokes"}},
		{"runit reload", ServiceRunit, Reload, []string{"sv hup jokes"}},
		{"OpenRC start", ServiceOpenRC, Start, []string{"rc-service jokes start"}},
		{"OpenRC stop", ServiceOpenRC, Stop, []string{"rc-service jokes stop"}},
		{"OpenRC restart", ServiceOpenRC, Restart, []string{"rc-service jokes restart"}},
		{"SysV start", ServiceSysV, Start, []string{"/etc/init.d/jokes start"}},
		{"SysV stop", ServiceSysV, Stop, []string{"/etc/init.d/jokes stop"}},
		{"SysV restart", ServiceSysV, Restart, []string{"/etc/init.d/jokes restart"}},
		{"launchd restart", ServiceLaunchd, Restart, []string{"launchctl unload /Library/LaunchDaemons/io.github.apimgr.jokes.plist", "launchctl load /Library/LaunchDaemons/io.github.apimgr.jokes.plist"}},
		{"windows restart", ServiceWindows, Restart, []string{"sc.exe stop jokes", "sc.exe start jokes"}},
		{"bsd restart", ServiceBSDRC, Restart, []string{"service jokes restart"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serviceManagerDetector = func() ServiceType { return tt.manager }
			var got []string
			serviceCommandRunner = func(name string, args ...string) error {
				got = append(got, strings.Join(append([]string{name}, args...), " "))
				return nil
			}
			if err := tt.call(); err != nil {
				t.Fatalf("lifecycle command returned an error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("commands = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInstallOpenRCAndSysVTemplates(t *testing.T) {
	oldRoot, oldRunner, oldLook := serviceRoot, serviceCommandRunner, serviceLookPath
	t.Cleanup(func() { serviceRoot, serviceCommandRunner, serviceLookPath = oldRoot, oldRunner, oldLook })
	serviceRoot = t.TempDir()
	var commands []string
	serviceCommandRunner = func(name string, args ...string) error {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	serviceLookPath = func(name string) (string, error) {
		if name == "update-rc.d" {
			return "/usr/sbin/update-rc.d", nil
		}
		return "", errors.New("not found")
	}
	if err := installOpenRC(); err != nil {
		t.Fatalf("installOpenRC() error = %v", err)
	}
	openrc, err := os.ReadFile(servicePath("/etc/init.d/jokes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"#!/sbin/openrc-run", "command_background=true", "export CONFIG_DIR=\"/etc/apimgr/jokes\"", "export DATA_DIR=\"/var/lib/apimgr/jokes\"", "export HOME=\"/var/lib/apimgr/jokes\"", "export DATABASE_DIR=\"/var/lib/apimgr/jokes/db\"", "/var/run/apimgr/jokes/jokes.pid", "pidfile=\"/var/run/apimgr-jokes.pid\"", "checkpath -d -m 0755 /var/run/apimgr", "checkpath -d -m 0755 /var/log/apimgr", "checkpath -d -m 0755 -o jokes:jokes /var/run/apimgr/jokes", "checkpath -d -m 0755 -o jokes:jokes /var/log/apimgr/jokes"} {
		if !strings.Contains(string(openrc), required) {
			t.Errorf("OpenRC template missing %q", required)
		}
	}
	if strings.Contains(string(openrc), "command_user=") {
		t.Error("OpenRC template must start as root and drop privileges in the server")
	}
	if err := installSysV(); err != nil {
		t.Fatalf("installSysV() error = %v", err)
	}
	sysv, err := os.ReadFile(servicePath("/etc/init.d/jokes"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"### BEGIN INIT INFO", "start-stop-daemon", "DAEMON_USER=jokes", "PIDFILE=/var/run/apimgr-jokes.pid"} {
		if !strings.Contains(string(sysv), required) {
			t.Errorf("SysV template missing %q", required)
		}
	}
	wantCommands := []string{"rc-update add jokes default", "rc-service jokes start", "update-rc.d jokes defaults", strings.Join([]string{servicePath("/etc/init.d/jokes"), "start"}, " ")}
	if !reflect.DeepEqual(commands, wantCommands) {
		t.Errorf("install commands = %v, want %v", commands, wantCommands)
	}
}

func TestInstallSystemdTemplateAndStartsService(t *testing.T) {
	oldRoot, oldRunner := serviceRoot, serviceCommandRunner
	t.Cleanup(func() { serviceRoot, serviceCommandRunner = oldRoot, oldRunner })
	serviceRoot = t.TempDir()
	var commands []string
	serviceCommandRunner = func(name string, args ...string) error {
		commands = append(commands, strings.Join(append([]string{name}, args...), " "))
		return nil
	}
	if err := installSystemd(); err != nil {
		t.Fatalf("installSystemd() error = %v", err)
	}
	unit, err := os.ReadFile(servicePath("/etc/systemd/system/jokes.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{"ExecStart=/usr/local/bin/jokes", "Environment=CONFIG_DIR=/etc/apimgr/jokes", "Environment=DATA_DIR=/var/lib/apimgr/jokes", "Environment=\"HOME=/var/lib/apimgr/jokes\"", "Environment=DATABASE_DIR=/var/lib/apimgr/jokes/db", "Environment=PID_FILE=/var/run/apimgr/jokes/jokes.pid", "ProtectSystem=true", "ProtectHome=yes", "PrivateTmp=yes", "ExecStartPre=+", "ExecStartPre=+/usr/bin/chown -R jokes:jokes /etc/apimgr/jokes", "ExecStartPre=-+/usr/bin/chown jokes:jokes /mnt/Backups/apimgr/jokes", "ReadWritePaths=-/var/cache/apimgr/jokes", "ReadWritePaths=-/usr/local/bin", "Restart=on-failure"} {
		if !strings.Contains(string(unit), required) {
			t.Errorf("systemd unit missing %q", required)
		}
	}
	if strings.Contains(string(unit), "%!") {
		t.Fatalf("systemd unit contains an unresolved format placeholder: %q", unit)
	}
	for _, forbidden := range []string{"User=jokes", "Group=jokes", "User=root", "Group=root", "NoNewPrivileges=true", "ProtectSystem=strict"} {
		if strings.Contains(string(unit), forbidden) {
			t.Errorf("systemd unit contains incompatible setting %q", forbidden)
		}
	}
	want := []string{"systemctl daemon-reload", "systemctl enable jokes", "systemctl start jokes"}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("install commands = %v, want %v", commands, want)
	}
}

func TestServiceLifecycleReturnsCommandError(t *testing.T) {
	originalDetector := serviceManagerDetector
	originalRunner := serviceCommandRunner
	t.Cleanup(func() {
		serviceManagerDetector = originalDetector
		serviceCommandRunner = originalRunner
	})
	serviceManagerDetector = func() ServiceType { return ServiceSystemd }
	want := errors.New("systemctl unavailable")
	serviceCommandRunner = func(string, ...string) error { return want }
	if err := Start(); !errors.Is(err, want) {
		t.Fatalf("Start() error = %v, want %v", err, want)
	}
}

func TestStatusParsingAndManagerNames(t *testing.T) {
	for manager, want := range map[ServiceType]string{
		ServiceSystemd: "systemd", ServiceRunit: "runit", ServiceLaunchd: "launchd",
		ServiceWindows: "Windows Service Control Manager", ServiceBSDRC: "BSD rc.d",
		ServiceOpenRC: "OpenRC", ServiceS6: "s6", ServiceSysV: "SysV init", ServiceUnknown: "unknown",
	} {
		if got := managerName(manager); got != want {
			t.Errorf("managerName(%v) = %q, want %q", manager, got, want)
		}
	}
	for value, want := range map[string]bool{
		"enabled": true, "enabled-runtime": true, "linked": true, "linked-runtime": true, "alias": true,
		"disabled": false, "static": false, "": false,
	} {
		if got := isSystemdEnabled(value); got != want {
			t.Errorf("isSystemdEnabled(%q) = %t, want %t", value, got, want)
		}
	}
	if got := parseNamedPID("  MainPID: 1234\n", "MainPID"); got != 1234 {
		t.Errorf("parseNamedPID() = %d, want 1234", got)
	}
	for _, value := range []string{"MainPID: 0", "MainPID: invalid", "Other: 1234"} {
		if got := parseNamedPID(value, "MainPID"); got != 0 {
			t.Errorf("parseNamedPID(%q) = %d, want 0", value, got)
		}
	}
}

func TestServiceDefinitionDetectionUsesConfiguredRoot(t *testing.T) {
	oldRoot, oldCommand := serviceRoot, serviceStatusCommand
	t.Cleanup(func() { serviceRoot, serviceStatusCommand = oldRoot, oldCommand })
	serviceRoot = t.TempDir()
	serviceStatusCommand = func(string, ...string) ([]byte, error) { return []byte("RUNNING"), nil }
	for _, test := range []struct {
		manager ServiceType
		path    string
	}{
		{ServiceSystemd, "/etc/systemd/system/jokes.service"},
		{ServiceRunit, "/etc/sv/jokes/run"},
		{ServiceOpenRC, "/etc/init.d/jokes"},
		{ServiceS6, "/etc/s6/sv/jokes/run"},
		{ServiceBSDRC, "/usr/local/etc/rc.d/jokes"},
	} {
		if err := os.MkdirAll(filepath.Dir(servicePath(test.path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(servicePath(test.path), []byte("service"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !serviceDefinitionExists(test.manager) {
			t.Errorf("serviceDefinitionExists(%v) did not find %s", test.manager, test.path)
		}
	}
	if !serviceDefinitionExists(ServiceWindows) || serviceDefinitionExists(ServiceUnknown) {
		t.Fatal("service definition detection mishandled Windows or unknown managers")
	}
	if pathExists(servicePath("/missing/service")) {
		t.Fatal("pathExists() found a missing path")
	}
	serviceStatusCommand = func(string, ...string) ([]byte, error) { return nil, errors.New("service query failed") }
	if serviceDefinitionExists(ServiceWindows) {
		t.Fatal("Windows service detection reported a failed query as installed")
	}
}

func TestDisableStopsAndDeactivatesWithoutRemovingServiceDefinition(t *testing.T) {
	oldDetector, oldRunner, oldRoot := serviceManagerDetector, serviceCommandRunner, serviceRoot
	t.Cleanup(func() { serviceManagerDetector, serviceCommandRunner, serviceRoot = oldDetector, oldRunner, oldRoot })
	tests := []struct {
		manager ServiceType
		want    []string
	}{
		{ServiceSystemd, []string{"systemctl stop jokes", "systemctl disable jokes"}},
		{ServiceOpenRC, []string{"rc-service jokes stop", "rc-update del jokes default"}},
		{ServiceWindows, []string{"sc.exe stop jokes", "sc.exe config jokes start= disabled"}},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(int(tt.manager)), func(t *testing.T) {
			serviceManagerDetector = func() ServiceType { return tt.manager }
			var got []string
			serviceCommandRunner = func(name string, args ...string) error {
				got = append(got, strings.Join(append([]string{name}, args...), " "))
				return nil
			}
			if err := Disable(); err != nil {
				t.Fatalf("Disable() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("commands = %v, want %v", got, tt.want)
			}
		})
	}
}
