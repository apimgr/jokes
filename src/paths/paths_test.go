package paths

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestGetDataDir(t *testing.T) {
	dir := GetDataDir()
	if dir == "" {
		t.Fatal("GetDataDir returned empty string")
	}
	if IsContainer() {
		if dir != filepath.Join("/data", appName) {
			t.Errorf("GetDataDir() in container = %q, want /data/%s", dir, appName)
		}
		return
	}
	if IsSystemMode() {
		want := filepath.Join(orgName, appName)
		if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
			want = filepath.Join(want, "data")
		}
		if !strings.HasSuffix(dir, want) {
			t.Errorf("GetDataDir() in system mode = %q, want suffix %q", dir, want)
		}
		return
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if !strings.HasSuffix(dir, filepath.Join(orgName, appName)) {
			t.Errorf("GetDataDir() = %q, want suffix %q", dir, filepath.Join(orgName, appName))
		}
		return
	}
	if !strings.HasSuffix(dir, filepath.Join(".local", "share", orgName, appName)) {
		t.Errorf("GetDataDir() = %q, want to contain .local/share/%s/%s", dir, orgName, appName)
	}
}

func TestGetProjectTempDir(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "scratch"))
	want := filepath.Join(os.Getenv("TMPDIR"), orgName, appName)
	if got := GetProjectTempDir(); got != want {
		t.Fatalf("GetProjectTempDir() = %q, want %q", got, want)
	}
	t.Setenv("TMPDIR", "")
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))
	want = filepath.Join(os.Getenv("HOME"), ".local", "tmp", orgName, appName)
	if got := GetProjectTempDir(); got != want {
		t.Fatalf("GetProjectTempDir() without TMPDIR = %q, want %q", got, want)
	}
}

func TestLinuxSystemBackupDirectorySelection(t *testing.T) {
	t.Setenv("container", "")
	t.Setenv("DATA_DIR", filepath.Join(t.TempDir(), "data"))
	preferred := filepath.Join("/mnt/Backups", orgName, appName)
	fallback := filepath.Join(os.Getenv("DATA_DIR"), "backup")
	if got := linuxSystemBackupDir(func(path string) bool { return path == preferred }); got != preferred {
		t.Errorf("writable preferred backup path = %q, want %q", got, preferred)
	}
	if got := linuxSystemBackupDir(func(string) bool { return false }); got != fallback {
		t.Errorf("unwritable preferred backup path = %q, want fallback %q", got, fallback)
	}
}

func TestGetConfigDir(t *testing.T) {
	dir := GetConfigDir()
	if dir == "" {
		t.Fatal("GetConfigDir returned empty string")
	}
	if IsContainer() {
		if dir != filepath.Join("/config", appName) {
			t.Errorf("GetConfigDir() in container = %q, want /config/%s", dir, appName)
		}
		return
	}
	if IsSystemMode() {
		want := filepath.Join(orgName, appName)
		if runtime.GOOS == "windows" {
			want = filepath.Join(want, "config")
		}
		if !strings.HasSuffix(dir, want) {
			t.Errorf("GetConfigDir() in system mode = %q, want suffix %q", dir, want)
		}
		return
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		if !strings.HasSuffix(dir, filepath.Join(orgName, appName)) {
			t.Errorf("GetConfigDir() = %q, want suffix %q", dir, filepath.Join(orgName, appName))
		}
		return
	}
	if !strings.HasSuffix(dir, filepath.Join(".config", orgName, appName)) {
		t.Errorf("GetConfigDir() = %q, want to contain .config/%s/%s", dir, orgName, appName)
	}
}

func TestGetLogDir(t *testing.T) {
	dir := GetLogDir()
	if dir == "" {
		t.Fatal("GetLogDir returned empty string")
	}
	if IsContainer() {
		if dir != filepath.Join("/data", "log", appName) {
			t.Errorf("GetLogDir() in container = %q", dir)
		}
		return
	}
	if IsSystemMode() {
		if runtime.GOOS == "linux" {
			preferred := filepath.Join("/mnt/Backups", orgName, appName)
			fallback := filepath.Join(GetDataDir(), "backup")
			if dir != preferred && dir != fallback {
				t.Errorf("GetBackupDir() in Linux system mode = %q, want preferred %q or fallback %q", dir, preferred, fallback)
			}
			return
		}
		want := filepath.Join(orgName, appName)
		if runtime.GOOS == "windows" {
			want = filepath.Join(want, "logs")
		}
		if !strings.HasSuffix(dir, want) {
			t.Errorf("GetLogDir() in system mode = %q, want suffix %q", dir, want)
		}
		return
	}
	want := filepath.Join(orgName, appName)
	if runtime.GOOS == "windows" {
		want = filepath.Join(want, "logs")
	}
	if !strings.HasSuffix(dir, want) {
		t.Errorf("GetLogDir() = %q, want suffix %q", dir, want)
	}
}

func TestGetPIDFilePath(t *testing.T) {
	path := GetPIDFilePath()
	if runtime.GOOS == "windows" {
		if path != "" {
			t.Fatalf("GetPIDFilePath() on Windows = %q, want no PID file", path)
		}
		return
	}
	if IsContainer() && os.Getenv("PID_FILE") == "" {
		if path != "" {
			t.Errorf("GetPIDFilePath() in container = %q, want no PID file", path)
		}
		return
	}
	if path == "" {
		t.Fatal("GetPIDFilePath returned empty string")
	}
	if !strings.HasSuffix(path, appName+".pid") {
		t.Errorf("GetPIDFilePath() = %q, want suffix %q", path, appName+".pid")
	}
}

func TestWindowsSystemPathLayout(t *testing.T) {
	base := filepath.Join(t.TempDir(), "ProgramData")
	wantRoot := filepath.Join(base, orgName, appName)
	if got, want := windowsSystemConfigDir(base), filepath.Join(wantRoot, "config"); got != want {
		t.Errorf("Windows system config dir = %q, want %q", got, want)
	}
	if got, want := windowsSystemSSLDir(base), filepath.Join(wantRoot, "ssl"); got != want {
		t.Errorf("Windows system SSL dir = %q, want %q", got, want)
	}
}

func TestWindowsPrivateACLCommands(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private")
	commands := windowsPrivateACLCommands(path, appName)
	want := [][]string{
		{path, "/reset", "/T"},
		{
			path, "/inheritance:r", "/grant:r",
			"NT SERVICE\\" + appName + ":(OI)(CI)F",
			"NT AUTHORITY\\SYSTEM:(OI)(CI)F",
			"BUILTIN\\Administrators:(OI)(CI)F",
		},
	}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("Windows private ACL commands = %#v, want %#v", commands, want)
	}
}

func TestGetBackupDir(t *testing.T) {
	t.Setenv("BACKUP_DIR", "")
	dir := GetBackupDir()
	if dir == "" {
		t.Fatal("GetBackupDir returned empty string")
	}
	if IsContainer() {
		want := filepath.Join("/data", "backups", appName)
		if dir != want {
			t.Errorf("GetBackupDir() in container = %q, want %q", dir, want)
		}
		return
	}
	if IsSystemMode() {
		if runtime.GOOS == "linux" {
			preferred := filepath.Join("/mnt/Backups", orgName, appName)
			fallback := filepath.Join(GetDataDir(), "backup")
			if dir != preferred && dir != fallback {
				t.Errorf("GetBackupDir() in Linux system mode = %q, want preferred %q or fallback %q", dir, preferred, fallback)
			}
			return
		}
		want := filepath.Join(orgName, appName)
		if runtime.GOOS == "windows" {
			want = filepath.Join("Backups", want)
		}
		if !strings.HasSuffix(dir, want) {
			t.Errorf("GetBackupDir() in system mode = %q, want suffix %q", dir, want)
		}
		return
	}
	if !strings.Contains(dir, filepath.Join(orgName, appName)) {
		t.Errorf("GetBackupDir() = %q, want to contain %s/%s", dir, orgName, appName)
	}
}

func TestExplicitPathOverrides(t *testing.T) {
	for _, tc := range []struct {
		env string
		get func() string
	}{
		{"DATA_DIR", GetDataDir},
		{"CONFIG_DIR", GetConfigDir},
		{"CACHE_DIR", GetCacheDir},
		{"LOG_DIR", GetLogDir},
		{"DATABASE_DIR", GetDatabaseDir},
		{"BACKUP_DIR", GetBackupDir},
		{"PID_FILE", GetPIDFilePath},
	} {
		if runtime.GOOS == "windows" && tc.env == "PID_FILE" {
			continue
		}
		t.Run(tc.env, func(t *testing.T) {
			want := filepath.Join(t.TempDir(), "custom")
			t.Setenv(tc.env, want)
			if got := tc.get(); got != want {
				t.Errorf("%s override = %q, want %q", tc.env, got, want)
			}
		})
	}
}

func TestDerivedPaths(t *testing.T) {
	configDir := filepath.Join(t.TempDir(), "config")
	dataDir := filepath.Join(t.TempDir(), "data")
	logDir := filepath.Join(t.TempDir(), "logs")
	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("LOG_DIR", logDir)
	if got, want := GetLogFilePath(), filepath.Join(logDir, "server.log"); got != want {
		t.Errorf("GetLogFilePath() = %q, want %q", got, want)
	}
	if got, want := GetSSLDir(), filepath.Join(configDir, "ssl"); got != want {
		t.Errorf("GetSSLDir() = %q, want %q", got, want)
	}
	if got, want := GetSecurityDir(), filepath.Join(dataDir, "security"); got != want {
		t.Errorf("GetSecurityDir() = %q, want %q", got, want)
	}
}

func TestContainerDerivedPaths(t *testing.T) {
	t.Setenv("container", "podman")
	t.Setenv("CACHE_DIR", "")
	t.Setenv("DATABASE_DIR", "")
	if got, want := GetCacheDir(), filepath.Join(GetDataDir(), "cache"); got != want {
		t.Errorf("GetCacheDir() = %q, want %q", got, want)
	}
	if got, want := GetDatabaseDir(), filepath.Join("/data", "db", "sqlite"); got != want {
		t.Errorf("GetDatabaseDir() = %q, want %q", got, want)
	}
	if got, want := GetBinaryPath(), filepath.Join("/usr/local/bin", appName); got != want {
		t.Errorf("GetBinaryPath() = %q, want %q", got, want)
	}
}

func TestDatabaseDirUsesPlatformDataDirOutsideContainers(t *testing.T) {
	if IsContainer() {
		t.Skip("container database path is defined separately")
	}
	t.Setenv("DATABASE_DIR", "")
	if got, want := GetDatabaseDir(), filepath.Join(GetDataDir(), "db"); got != want {
		t.Fatalf("GetDatabaseDir() = %q, want data directory database path %q", got, want)
	}
}

func TestEnsureDirRejectsFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureDir(filepath.Join(file, "child")); err == nil {
		t.Fatal("EnsureDir() succeeded below a regular file")
	}
}

func TestBinaryAndServicePaths(t *testing.T) {
	binary := GetBinaryPath()
	if binary == "" || filepath.Base(binary) != appName && filepath.Base(binary) != appName+".exe" {
		t.Errorf("GetBinaryPath() = %q, want a conventional project binary path", binary)
	}
	service := GetServiceFilePath()
	switch runtime.GOOS {
	case "darwin":
		if service == "" || filepath.Ext(service) != ".plist" || filepath.Base(service) != "io.github.apimgr.jokes.plist" {
			t.Errorf("GetServiceFilePath() = %q, want a launchd plist path", service)
		}
	case "linux":
		if IsSystemMode() && (service == "" || filepath.Ext(service) != ".service") {
			t.Errorf("GetServiceFilePath() = %q, want a systemd service path", service)
		}
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		if IsSystemMode() && filepath.Base(service) != appName {
			t.Errorf("GetServiceFilePath() = %q, want rc.d path", service)
		}
	case "windows":
		if service != "" {
			t.Errorf("GetServiceFilePath() = %q, want empty for Service Manager", service)
		}
	}
}

func TestGetDatabaseDirOverride(t *testing.T) {
	want := filepath.Join(t.TempDir(), "sqlite")
	t.Setenv("DATABASE_DIR", want)
	if got := GetDatabaseDir(); got != want {
		t.Errorf("GetDatabaseDir() = %q, want %q", got, want)
	}
}

func TestEnsurePrivateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private", "nested")
	if err := EnsurePrivateDir(dir); err != nil {
		t.Fatalf("EnsurePrivateDir() error = %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("directory mode = %04o, want 0700", got)
	}
}

func TestEnsureDir(t *testing.T) {
	base := t.TempDir()

	t.Run("creates new directory", func(t *testing.T) {
		target := filepath.Join(base, "sub", "nested")
		if err := EnsureDir(target); err != nil {
			t.Fatalf("EnsureDir() error = %v", err)
		}
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("directory was not created: %v", err)
		}
		if !info.IsDir() {
			t.Errorf("target exists but is not a directory")
		}
	})

	t.Run("idempotent on existing directory", func(t *testing.T) {
		target := filepath.Join(base, "already-exists")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		if err := EnsureDir(target); err != nil {
			t.Errorf("EnsureDir() on existing dir returned error: %v", err)
		}
	})
}

func TestWriteAndRemovePIDFile(t *testing.T) {
	skipPIDFileTests(t)
	pidFile := filepath.Join(t.TempDir(), "jokes.pid")
	t.Setenv("PID_FILE", pidFile)
	t.Cleanup(func() {
		if err := RemovePIDFile(pidFile); err != nil && !os.IsNotExist(err) {
			t.Errorf("RemovePIDFile() error = %v", err)
		}
	})

	if err := WritePIDFile(pidFile); err != nil {
		t.Fatalf("WritePIDFile(pidFile) error = %v", err)
	}

	pidPath := GetPIDFilePath()
	data, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatalf("PID file was not written: %v", err)
	}
	if len(data) == 0 {
		t.Error("PID file is empty")
	}

	if err := RemovePIDFile(pidPath); err != nil {
		t.Fatalf("RemovePIDFile() error = %v", err)
	}
	if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
		t.Errorf("PID file still exists after RemovePIDFile(), stat err = %v", err)
	}
}

func TestWritePIDFileUsesContextPermissions(t *testing.T) {
	skipPIDFileTests(t)
	oldLocked, oldValue := systemModeLocked, systemModeValue
	t.Cleanup(func() { systemModeLocked, systemModeValue = oldLocked, oldValue })
	for _, test := range []struct {
		name         string
		systemMode   bool
		wantDirMode  os.FileMode
		wantFileMode os.FileMode
	}{
		{name: "user", systemMode: false, wantDirMode: 0o700, wantFileMode: 0o600},
		{name: "system", systemMode: true, wantDirMode: 0o755, wantFileMode: 0o644},
	} {
		t.Run(test.name, func(t *testing.T) {
			systemModeLocked, systemModeValue = true, test.systemMode
			pidFile := filepath.Join(t.TempDir(), "runtime", "jokes.pid")
			if err := WritePIDFile(pidFile); err != nil {
				t.Fatalf("WritePIDFile() error = %v", err)
			}
			t.Cleanup(func() { _ = RemovePIDFile(pidFile) })
			directory, err := os.Stat(filepath.Dir(pidFile))
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.Stat(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			if got := directory.Mode().Perm(); got != test.wantDirMode {
				t.Errorf("PID directory mode = %04o, want %04o", got, test.wantDirMode)
			}
			if got := file.Mode().Perm(); got != test.wantFileMode {
				t.Errorf("PID file mode = %04o, want %04o", got, test.wantFileMode)
			}
		})
	}
}

func TestWritePIDFileDetectsRunningInstance(t *testing.T) {
	skipPIDFileTests(t)
	pidFile := filepath.Join(t.TempDir(), "jokes.pid")
	t.Setenv("PID_FILE", pidFile)

	if err := WritePIDFile(pidFile); err != nil {
		t.Fatalf("first WritePIDFile(pidFile) error = %v", err)
	}
	defer func() {
		if err := RemovePIDFile(pidFile); err != nil && !os.IsNotExist(err) {
			t.Errorf("RemovePIDFile() error = %v", err)
		}
	}()

	if err := WritePIDFile(pidFile); err == nil {
		t.Error("second WritePIDFile(pidFile) did not detect the running process")
	} else if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second WritePIDFile() error = %v, want ErrAlreadyRunning", err)
	}
}

func TestWritePIDFileReplacesMalformedPID(t *testing.T) {
	skipPIDFileTests(t)
	pidFile := filepath.Join(t.TempDir(), "jokes.pid")
	t.Setenv("PID_FILE", pidFile)
	if err := os.WriteFile(pidFile, []byte("not-a-pid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePIDFile(pidFile); err != nil {
		t.Fatalf("WritePIDFile(pidFile) did not replace malformed stale PID: %v", err)
	}
	defer func() {
		if err := RemovePIDFile(pidFile); err != nil && !os.IsNotExist(err) {
			t.Errorf("RemovePIDFile() error = %v", err)
		}
	}()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); got != strconv.Itoa(os.Getpid()) {
		t.Errorf("PID file = %q, want current process ID", got)
	}
}

func TestCheckPIDFileRemovesStaleProcess(t *testing.T) {
	skipPIDFileTests(t)
	pidFile := filepath.Join(t.TempDir(), "jokes.pid")
	if err := os.WriteFile(pidFile, []byte("2147483647"), 0o600); err != nil {
		t.Fatal(err)
	}
	running, pid, err := CheckPIDFile(pidFile)
	if err != nil {
		t.Fatalf("CheckPIDFile() error = %v", err)
	}
	if running || pid != 0 {
		t.Fatalf("CheckPIDFile() = (%t, %d), want no running instance", running, pid)
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("stale PID file remains, stat err = %v", err)
	}
}

func skipPIDFileTests(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" || IsContainer() {
		t.Skip("PID files are disabled on Windows and in containers")
	}
}

func TestIsContainerEnvironmentMarkers(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	if !IsContainer() {
		t.Fatal("IsContainer() = false with Kubernetes marker")
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("container", "podman")
	if !IsContainer() {
		t.Fatal("IsContainer() = false with container marker")
	}
}

func TestSystemInitOverridesContainerMarkers(t *testing.T) {
	oldStat := containerStat
	t.Cleanup(func() { containerStat = oldStat })
	t.Setenv("container", "lxc")
	containerStat = func(path string) (os.FileInfo, error) {
		if path == "/run/systemd/system" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	if IsContainer() {
		t.Fatal("IsContainer() classified a systemd system container as an application container")
	}
	containerStat = func(path string) (os.FileInfo, error) {
		if path == "/run/openrc" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	if IsContainer() {
		t.Fatal("IsContainer() classified an OpenRC system container as an application container")
	}
	containerStat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	if !IsContainer() {
		t.Fatal("IsContainer() did not recognize the generic container marker")
	}
}

func TestLockSystemMode(t *testing.T) {
	want := isElevated()
	LockSystemMode()
	if got := IsSystemMode(); got != want {
		t.Fatalf("IsSystemMode() after lock = %t, want startup mode %t", got, want)
	}
}
