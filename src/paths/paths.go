package paths

import (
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

// ErrAlreadyRunning indicates that the PID file belongs to another running copy of this binary.
var ErrAlreadyRunning = errors.New("another instance is already running")

// These values are linker-overridable from IDEA.md-derived build metadata.
var (
	appName          = "jokes"
	orgName          = "apimgr"
	systemModeLocked bool
	systemModeValue  bool
	containerStat    = os.Stat
)

func GetInternalName() string { return appName }
func GetInternalOrg() string  { return orgName }

// GetProjectTempDir returns the stable project-scoped temporary root.
func GetProjectTempDir() string {
	root := os.Getenv("TMPDIR")
	if root == "" {
		root = filepath.Join(homeDir(), ".local", "tmp")
	}
	return filepath.Join(root, orgName, appName)
}

// GetLaunchdLabel returns the stable macOS service identifier.
func GetLaunchdLabel() string { return "io.github." + orgName + "." + appName }

func LockSystemMode() {
	if !systemModeLocked {
		systemModeValue = isElevated()
		systemModeLocked = true
	}
}

// LockSystemModeForService selects host-wide paths for an SCM-managed service.
func LockSystemModeForService() {
	if !systemModeLocked {
		systemModeValue = true
		systemModeLocked = true
	}
}

// IsElevated reports the process's actual operating-system elevation state.
func IsElevated() bool { return isElevated() }

func IsSystemMode() bool {
	if !systemModeLocked {
		return isElevated()
	}
	return systemModeValue
}

func IsContainer() bool {
	// Systemd and OpenRC system containers use host service paths and lifecycle behavior.
	if os.Getenv("INVOCATION_ID") != "" || os.Getenv("RC_SVCNAME") != "" {
		return false
	}
	if _, err := containerStat("/run/systemd/system"); err == nil {
		return false
	}
	if _, err := containerStat("/run/openrc"); err == nil {
		return false
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" || os.Getenv("container") != "" {
		return true
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv", "/dev/lxc"} {
		if _, err := containerStat(marker); err == nil {
			return true
		}
	}
	parentName := parentProcessName()
	switch parentName {
	case "tini", "dumb-init", "s6-svscan", "runsv", "runsvdir", "catatonit", appName:
		return true
	}
	if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		for _, marker := range []string{"docker", "containerd", "kubepods", "libpod", "lxc"} {
			if strings.Contains(string(data), marker) {
				return true
			}
		}
	}
	return false
}

func parentProcessName() string {
	parentPID := os.Getppid()
	if data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(parentPID), "comm")); err == nil {
		return strings.TrimSpace(string(data))
	}
	output, err := exec.Command("ps", "-p", strconv.Itoa(parentPID), "-o", "comm=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func homeDir() string {
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	if home := os.Getenv("USERPROFILE"); home != "" {
		return home
	}
	if current, err := user.Current(); err == nil {
		return current.HomeDir
	}
	return "."
}

func windowsBase(envName, fallback string) string {
	if value := os.Getenv(envName); value != "" {
		return value
	}
	return filepath.Join(homeDir(), fallback)
}

func windowsSystemConfigDir(base string) string {
	return filepath.Join(base, orgName, appName, "config")
}

func windowsSystemSSLDir(base string) string {
	return filepath.Join(base, orgName, appName, "ssl")
}

func GetDataDir() string {
	if value := os.Getenv("DATA_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join("/data", appName)
	}
	switch runtime.GOOS {
	case "windows":
		if IsSystemMode() {
			return filepath.Join(windowsBase("ProgramData", "AppData"), orgName, appName, "data")
		}
		return filepath.Join(windowsBase("LOCALAPPDATA", filepath.Join("AppData", "Local")), orgName, appName)
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/Library/Application Support", orgName, appName, "data")
		}
		return filepath.Join(homeDir(), "Library", "Application Support", orgName, appName)
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		if IsSystemMode() {
			return filepath.Join("/var/db", orgName, appName)
		}
		return filepath.Join(homeDir(), ".local", "share", orgName, appName)
	default:
		if IsSystemMode() {
			return filepath.Join("/var/lib", orgName, appName)
		}
		return filepath.Join(homeDir(), ".local", "share", orgName, appName)
	}
}

func GetConfigDir() string {
	if value := os.Getenv("CONFIG_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join("/config", appName)
	}
	switch runtime.GOOS {
	case "windows":
		if IsSystemMode() {
			return windowsSystemConfigDir(windowsBase("ProgramData", "AppData"))
		}
		return filepath.Join(windowsBase("APPDATA", filepath.Join("AppData", "Roaming")), orgName, appName)
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/Library/Application Support", orgName, appName)
		}
		return filepath.Join(homeDir(), "Library", "Application Support", orgName, appName)
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		if IsSystemMode() {
			return filepath.Join("/usr/local/etc", orgName, appName)
		}
		return filepath.Join(homeDir(), ".config", orgName, appName)
	default:
		if IsSystemMode() {
			return filepath.Join("/etc", orgName, appName)
		}
		return filepath.Join(homeDir(), ".config", orgName, appName)
	}
}

func GetCacheDir() string {
	if value := os.Getenv("CACHE_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join(GetDataDir(), "cache")
	}
	switch runtime.GOOS {
	case "windows":
		base := windowsBase("LOCALAPPDATA", filepath.Join("AppData", "Local"))
		if IsSystemMode() {
			base = windowsBase("ProgramData", "AppData")
		}
		return filepath.Join(base, orgName, appName, "cache")
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/Library/Caches", orgName, appName)
		}
		return filepath.Join(homeDir(), "Library", "Caches", orgName, appName)
	default:
		if IsSystemMode() {
			return filepath.Join("/var/cache", orgName, appName)
		}
		return filepath.Join(homeDir(), ".cache", orgName, appName)
	}
}

func GetLogDir() string {
	if value := os.Getenv("LOG_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join("/data", "log", appName)
	}
	switch runtime.GOOS {
	case "windows":
		base := windowsBase("LOCALAPPDATA", filepath.Join("AppData", "Local"))
		if IsSystemMode() {
			base = windowsBase("ProgramData", "AppData")
		}
		return filepath.Join(base, orgName, appName, "logs")
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/Library/Logs", orgName, appName)
		}
		return filepath.Join(homeDir(), "Library", "Logs", orgName, appName)
	default:
		if IsSystemMode() {
			return filepath.Join("/var/log", orgName, appName)
		}
		return filepath.Join(homeDir(), ".local", "log", orgName, appName)
	}
}

func GetLogFilePath() string { return filepath.Join(GetLogDir(), "server.log") }
func GetSSLDir() string {
	if runtime.GOOS == "windows" && IsSystemMode() {
		return windowsSystemSSLDir(windowsBase("ProgramData", "AppData"))
	}
	return filepath.Join(GetConfigDir(), "ssl")
}
func GetSecurityDir() string { return filepath.Join(GetDataDir(), "security") }
func GetDatabaseDir() string {
	if value := os.Getenv("DATABASE_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join("/data", "db", "sqlite")
	}
	return filepath.Join(GetDataDir(), "db")
}

// GetBinaryPath returns the platform's conventional installation path for the server binary.
func GetBinaryPath() string {
	name := appName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if IsContainer() {
		return filepath.Join("/usr/local/bin", name)
	}
	switch runtime.GOOS {
	case "windows":
		if IsSystemMode() {
			return filepath.Join(windowsBase("ProgramFiles", `C:\Program Files`), orgName, appName, name)
		}
		return filepath.Join(windowsBase("LOCALAPPDATA", filepath.Join("AppData", "Local")), orgName, appName, name)
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/usr/local/bin", name)
		}
		return filepath.Join(homeDir(), "bin", name)
	default:
		if IsSystemMode() {
			return filepath.Join("/usr/local/bin", name)
		}
		return filepath.Join(homeDir(), ".local", "bin", name)
	}
}

// GetServiceFilePath returns the native service definition path for supported service managers.
func GetServiceFilePath() string {
	switch runtime.GOOS {
	case "linux":
		if IsSystemMode() {
			return filepath.Join("/etc/systemd/system", appName+".service")
		}
	case "darwin":
		plist := GetLaunchdLabel() + ".plist"
		if IsSystemMode() {
			return filepath.Join("/Library/LaunchDaemons", plist)
		}
		return filepath.Join(homeDir(), "Library", "LaunchAgents", plist)
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		if IsSystemMode() {
			return filepath.Join("/usr/local/etc/rc.d", appName)
		}
	}
	return ""
}

func GetPIDFilePath() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	if file := os.Getenv("PID_FILE"); file != "" {
		return filepath.Clean(file)
	}
	if IsContainer() {
		return ""
	}
	if IsSystemMode() {
		return filepath.Join("/var/run", orgName, appName, appName+".pid")
	}
	return filepath.Join(GetDataDir(), appName+".pid")
}

func GetBackupDir() string {
	if value := os.Getenv("BACKUP_DIR"); value != "" {
		return filepath.Clean(value)
	}
	if IsContainer() {
		return filepath.Join("/data", "backups", appName)
	}
	switch runtime.GOOS {
	case "windows":
		base := windowsBase("LOCALAPPDATA", filepath.Join("AppData", "Local"))
		if IsSystemMode() {
			base = filepath.Join(windowsBase("ProgramData", "AppData"), "Backups")
		} else {
			base = filepath.Join(base, "Backups")
		}
		return filepath.Join(base, orgName, appName)
	case "darwin":
		if IsSystemMode() {
			return filepath.Join("/Library/Backups", orgName, appName)
		}
		system := filepath.Join("/Library/Backups", orgName, appName)
		if directoryWritable(system) {
			return system
		}
		return filepath.Join(homeDir(), "Library", "Backups", orgName, appName)
	case "freebsd", "openbsd", "netbsd", "dragonfly":
		if IsSystemMode() {
			return filepath.Join("/var/backups", orgName, appName)
		}
		system := filepath.Join("/var/backups", orgName, appName)
		if directoryWritable(system) {
			return system
		}
	case "linux":
		if IsSystemMode() {
			return linuxSystemBackupDir(directoryWritable)
		}
		system := filepath.Join("/mnt/Backups", orgName, appName)
		if directoryWritable(system) {
			return system
		}
	default:
		if IsSystemMode() {
			return filepath.Join("/mnt/Backups", orgName, appName)
		}
		system := filepath.Join("/mnt/Backups", orgName, appName)
		if directoryWritable(system) {
			return system
		}
	}
	return filepath.Join(homeDir(), ".local", "share", "Backups", orgName, appName)
}

func linuxSystemBackupDir(isWritable func(string) bool) string {
	preferred := filepath.Join("/mnt/Backups", orgName, appName)
	if isWritable(preferred) {
		return preferred
	}
	return filepath.Join(GetDataDir(), "backup")
}

func directoryWritable(path string) bool {
	for current := filepath.Clean(path); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return false
			}
			probe, probeErr := os.CreateTemp(current, ".jokes-backup-probe-*")
			if probeErr != nil {
				return false
			}
			probeName := probe.Name()
			closeErr := probe.Close()
			removeErr := os.Remove(probeName)
			return closeErr == nil && removeErr == nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return false
		}
	}
}

func EnsureDir(path string) error { return os.MkdirAll(path, 0o755) }
func EnsurePrivateDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	return SecurePrivateDirectory(path, 0o700)
}

// SecurePrivateDirectory applies the platform's private-directory policy.
func SecurePrivateDirectory(path string, mode os.FileMode) error {
	return securePrivateDirectory(path, mode)
}

// SecurePrivateFile applies the platform's private-file policy.
func SecurePrivateFile(path string, mode os.FileMode) error {
	return securePrivateFile(path, mode)
}

// SecurePrivateTree applies private permissions without following nested symlinks.
func SecurePrivateTree(path string, mode os.FileMode) error {
	return securePrivateTree(path, mode)
}

func windowsPrivateACLCommands(path, serviceName string) [][]string {
	return [][]string{
		{path, "/reset", "/T"},
		{
			path, "/inheritance:r", "/grant:r",
			"NT SERVICE\\" + serviceName + ":(OI)(CI)F",
			"NT AUTHORITY\\SYSTEM:(OI)(CI)F",
			"BUILTIN\\Administrators:(OI)(CI)F",
		},
	}
}

// CheckPIDFile reports whether pidPath belongs to this running binary and removes stale entries.
func CheckPIDFile(pidPath string) (bool, int, error) {
	if runtime.GOOS == "windows" || IsContainer() || pidPath == "" {
		return false, 0, nil
	}
	data, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read PID file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid < 1 {
		if removeErr := removeStalePIDFile(pidPath); removeErr != nil {
			return false, 0, removeErr
		}
		return false, 0, nil
	}
	if !pidAlive(pid) {
		if removeErr := removeStalePIDFile(pidPath); removeErr != nil {
			return false, 0, removeErr
		}
		return false, 0, nil
	}
	matches, matchErr := pidExecutableMatches(pid)
	if matchErr != nil {
		return false, 0, fmt.Errorf("verify PID file process: %w", matchErr)
	}
	if !matches {
		if removeErr := removeStalePIDFile(pidPath); removeErr != nil {
			return false, 0, removeErr
		}
		return false, 0, nil
	}
	return true, pid, nil
}

func removeStalePIDFile(pidPath string) error {
	if err := os.Remove(pidPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale PID file: %w", err)
	}
	return nil
}

// WritePIDFile checks for a running instance and atomically claims the configured PID path.
func WritePIDFile(pidPath string) error {
	if runtime.GOOS == "windows" || IsContainer() || pidPath == "" {
		return nil
	}
	pidDirMode := os.FileMode(0o700)
	pidFileMode := os.FileMode(0o600)
	if IsSystemMode() {
		pidDirMode = 0o755
		pidFileMode = 0o644
	}
	if err := os.MkdirAll(filepath.Dir(pidPath), pidDirMode); err != nil {
		return fmt.Errorf("create PID directory: %w", err)
	}
	if running, oldPID, err := CheckPIDFile(pidPath); err != nil {
		return err
	} else if running {
		return fmt.Errorf("%w (PID %d)", ErrAlreadyRunning, oldPID)
	}
	file, err := os.OpenFile(pidPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, pidFileMode)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			if running, oldPID, checkErr := CheckPIDFile(pidPath); checkErr != nil {
				return checkErr
			} else if running {
				return fmt.Errorf("%w (PID %d)", ErrAlreadyRunning, oldPID)
			}
		}
		return fmt.Errorf("write PID file: %w", err)
	}
	pidText := strconv.Itoa(os.Getpid())
	written, writeErr := file.WriteString(pidText)
	if writeErr == nil && written != len(pidText) {
		writeErr = fmt.Errorf("short PID file write: wrote %d of %d bytes", written, len(pidText))
	}
	closeErr := file.Close()
	if writeErr != nil {
		return removePartialPIDFile(pidPath, fmt.Errorf("write PID file: %w", writeErr))
	}
	if closeErr != nil {
		return removePartialPIDFile(pidPath, fmt.Errorf("close PID file: %w", closeErr))
	}
	return nil
}

func removePartialPIDFile(pidPath string, cause error) error {
	if err := os.Remove(pidPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(cause, fmt.Errorf("remove partial PID file: %w", err))
	}
	return cause
}

// RemovePIDFile removes the PID file at pidPath.
func RemovePIDFile(pidPath string) error {
	return os.Remove(pidPath)
}
