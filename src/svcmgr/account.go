package svcmgr

import (
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/apimgr/jokes/src/paths"
)

var ErrNoServiceAccountTools = errors.New("no supported service account tools found")

var reservedServiceIDs = map[int]struct{}{
	101: {}, 102: {}, 103: {}, 104: {}, 105: {}, 106: {}, 107: {}, 108: {}, 109: {}, 110: {},
	170: {}, 171: {}, 172: {}, 173: {}, 174: {}, 175: {}, 176: {}, 177: {}, 178: {}, 179: {},
	980: {}, 981: {}, 982: {}, 983: {}, 984: {}, 985: {}, 986: {}, 987: {}, 988: {}, 989: {},
	990: {}, 991: {}, 992: {}, 993: {}, 994: {}, 995: {}, 996: {}, 997: {}, 998: {}, 999: {}, 65534: {},
}

var (
	serviceCurrentUser        = user.Current
	serviceLookupUser         = user.Lookup
	serviceLookupGroup        = user.LookupGroup
	serviceLookupID           = user.LookupId
	serviceLookupGroupID      = user.LookupGroupId
	serviceAccountLookPath    = exec.LookPath
	serviceAccountShellLookup = lookupServiceAccountShell
	serviceAccountCommandRun  = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
	serviceAccountHome = "/var/lib/apimgr/jokes"
)

// PrepareRuntime creates the dedicated service identity and assigns owned paths before startup.
func PrepareRuntime(directories []string, backupDirectory, dataDirectory string) error {
	if !supportsDedicatedServiceAccount(runtime.GOOS) || serviceRoot != "/" {
		return nil
	}
	serviceAccountHome = dataDirectory
	if err := ensureServiceAccountFor(runtime.GOOS); err != nil {
		return err
	}
	privateRoots := privateRuntimeRoots(directories)
	for _, directory := range directories {
		if err := createRuntimeDirectory(directory, 0o755); err != nil {
			return fmt.Errorf("create service directory %s: %w", directory, err)
		}
		mode := os.FileMode(0o755)
		if isWithinPrivateRuntimeRoot(directory, privateRoots) {
			if err := securePrivateTree(directory); err != nil {
				return err
			}
		} else if err := os.Chmod(directory, mode); err != nil {
			return fmt.Errorf("set service directory mode %s: %w", directory, err)
		}
		if err := runAccountCommand("chown", "-R", appName+":"+appName, directory); err != nil {
			return err
		}
	}
	if backupDirectory != "" {
		if err := createRuntimeDirectory(backupDirectory, 0o755); err != nil {
			log.Printf("WARN could not create backup directory %s: %v", backupDirectory, err)
		} else {
			if err := os.Chmod(backupDirectory, 0o755); err != nil {
				log.Printf("WARN could not set backup directory mode %s: %v", backupDirectory, err)
			}
			if err := runAccountCommand("chown", appName+":"+appName, backupDirectory); err != nil {
				log.Printf("WARN could not set backup directory ownership %s: %v", backupDirectory, err)
			}
		}
	}
	return nil
}

// PrepareUserRuntime creates runtime directories with user-only permissions.
func PrepareUserRuntime(directories []string) error {
	return prepareRuntimeDirectories(directories, 0o700)
}

// PrepareSystemRuntime creates runtime directories with system-wide permissions.
func PrepareSystemRuntime(directories []string) error {
	return prepareRuntimeDirectories(directories, 0o755)
}

func prepareRuntimeDirectories(directories []string, generalMode os.FileMode) error {
	privateRoots := privateRuntimeRoots(directories)
	for _, directory := range directories {
		if err := createRuntimeDirectory(directory, generalMode); err != nil {
			return fmt.Errorf("create application directory %s: %w", directory, err)
		}
		if isWithinPrivateRuntimeRoot(directory, privateRoots) {
			if err := securePrivateTree(directory); err != nil {
				return err
			}
			continue
		}
		if err := os.Chmod(directory, generalMode); err != nil {
			return fmt.Errorf("set application directory mode %s: %w", directory, err)
		}
	}
	return nil
}

func createRuntimeDirectory(directory string, mode os.FileMode) error {
	_, statErr := os.Stat(directory)
	if err := os.MkdirAll(directory, mode); err != nil {
		return err
	}
	if os.IsNotExist(statErr) {
		log.Printf("INFO created application directory path=%q", directory)
	}
	return nil
}

// VerifyRuntimeWritable checks that the service identity can write its runtime directories.
func VerifyRuntimeWritable(directories []string) error {
	for _, directory := range directories {
		file, err := os.CreateTemp(directory, ".jokes-write-check-*")
		if err != nil {
			return fmt.Errorf("%s is not writable: %w", directory, err)
		}
		name := file.Name()
		if err := file.Close(); err != nil {
			_ = os.Remove(name)
			return fmt.Errorf("close write check in %s: %w", directory, err)
		}
		if err := os.Remove(name); err != nil {
			return fmt.Errorf("remove write check in %s: %w", directory, err)
		}
	}
	return nil
}

func ensureServiceAccount() error {
	return ensureServiceAccountFor(runtime.GOOS)
}

func supportsDedicatedServiceAccount(goos string) bool {
	return goos == "linux" || goos == "darwin" || goos == "freebsd"
}

func privateServiceDirectory(directory string) bool {
	switch strings.ToLower(filepath.Base(filepath.Clean(directory))) {
	case "assets", "security", "ssl", "tor", "i2p", "server.d":
		return true
	default:
		return false
	}
}

func privateRuntimeRoots(directories []string) []string {
	var roots []string
	for _, directory := range directories {
		if privateServiceDirectory(directory) {
			roots = append(roots, filepath.Clean(directory))
		}
	}
	return roots
}

func isWithinPrivateRuntimeRoot(directory string, roots []string) bool {
	cleanDirectory := filepath.Clean(directory)
	for _, root := range roots {
		relative, err := filepath.Rel(root, cleanDirectory)
		if err == nil && (relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))) {
			return true
		}
	}
	return false
}

func securePrivateTree(root string) error {
	if runtime.GOOS == "windows" {
		return paths.SecurePrivateDirectory(root, 0o700)
	}
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("inspect private path %s: %w", path, walkErr)
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect private path %s: %w", path, err)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("private path is not a regular file or directory: %s", path)
		}
		mode := os.FileMode(0o600)
		if info.IsDir() {
			mode = 0o700
		}
		if err := os.Chmod(path, mode); err != nil {
			return fmt.Errorf("secure private path %s: %w", path, err)
		}
		return nil
	})
}

func ensureServiceAccountFor(goos string) error {
	if !supportsDedicatedServiceAccount(goos) || serviceRoot != "/" {
		return nil
	}
	if serviceAccountHome == "" || serviceAccountHome == "/var/lib/"+orgName+"/"+appName {
		serviceAccountHome = serviceHomeFor(goos)
	}
	current, err := serviceCurrentUser()
	if err != nil {
		return fmt.Errorf("identify installer account: %w", err)
	}
	if current.Uid != "0" {
		return nil
	}

	if goos == "darwin" {
		if legacy, legacyErr := serviceLookupUser("_" + appName); legacyErr == nil && legacy != nil {
			log.Printf("WARN legacy macOS service account _%s remains installed; canonical account %s will be used", appName, appName)
		} else if legacyErr != nil && legacyErr != user.UnknownUserError("_"+appName) {
			return fmt.Errorf("look up legacy macOS service account: %w", legacyErr)
		}
	}
	account, accountErr := serviceLookupUser(appName)
	group, groupErr := serviceLookupGroup(appName)
	if accountErr == nil && groupErr == nil {
		shell, shellErr := serviceAccountShellLookup(account.Username)
		if shellErr != nil {
			return fmt.Errorf("look up service account shell: %w", shellErr)
		}
		if err := validateReusableServiceAccount(account, group, shell); err != nil {
			return err
		}
		return nil
	}
	if accountErr != nil && accountErr != user.UnknownUserError(appName) {
		return fmt.Errorf("look up service account: %w", accountErr)
	}
	if groupErr != nil && groupErr != user.UnknownGroupError(appName) {
		return fmt.Errorf("look up service group: %w", groupErr)
	}
	if accountErr == nil || groupErr == nil {
		return fmt.Errorf("service account %s or its group already exists without a matching pair", appName)
	}
	id, err := availableServiceIDFor(goos)
	if err != nil {
		return err
	}
	if goos == "darwin" {
		return createMacOSServiceAccount(appName, id, serviceAccountHome)
	}
	if goos == "freebsd" {
		return createFreeBSDServiceAccount(appName, id, serviceAccountHome)
	}
	return createLinuxServiceAccount(id)
}

func validateReusableServiceAccount(account *user.User, group *user.Group, shellPath string) error {
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	groupGID, groupErr := strconv.Atoi(group.Gid)
	shell := strings.ToLower(filepath.Base(strings.TrimSpace(shellPath)))
	if uidErr != nil || gidErr != nil || groupErr != nil || uid < 1 || uid > 999 || gid < 1 || gid > 999 || groupGID < 1 || groupGID > 999 || (shell != "nologin" && shell != "false") {
		return fmt.Errorf("service account %s is not a reusable system account", appName)
	}
	return nil
}

func lookupServiceAccountShell(username string) (string, error) {
	switch runtime.GOOS {
	case "linux":
		contents, err := os.ReadFile("/etc/passwd")
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(string(contents), "\n") {
			fields := strings.Split(line, ":")
			if len(fields) == 7 && fields[0] == username {
				return fields[6], nil
			}
		}
		return "", fmt.Errorf("service account %s is absent from /etc/passwd", username)
	case "darwin":
		output, err := serviceAccountCommandRun("dscl", ".", "-read", "/Users/"+username, "UserShell")
		if err != nil {
			return "", fmt.Errorf("query directory service: %w", err)
		}
		_, shell, found := strings.Cut(string(output), "UserShell:")
		if !found || strings.TrimSpace(shell) == "" {
			return "", fmt.Errorf("directory service returned no shell for %s", username)
		}
		return strings.TrimSpace(shell), nil
	case "freebsd":
		output, err := serviceAccountCommandRun("pw", "usershow", username)
		if err != nil {
			return "", fmt.Errorf("query passwd database: %w", err)
		}
		fields := strings.Split(strings.TrimSpace(string(output)), ":")
		if len(fields) < 10 || fields[0] != username {
			return "", fmt.Errorf("passwd database returned no shell for %s", username)
		}
		return fields[9], nil
	default:
		return "", fmt.Errorf("service account shell lookup is unsupported on %s", runtime.GOOS)
	}
}

func createLinuxServiceAccount(id int) error {
	idText := strconv.Itoa(id)
	if _, err := serviceAccountLookPath("groupadd"); err == nil {
		if err := runAccountCommand("groupadd", "--system", "--gid", idText, appName); err != nil {
			return err
		}
		return runAccountCommand("useradd", "--system", "--uid", idText, "--gid", idText, "--home-dir", serviceAccountHome, "--no-create-home", "--shell", "/sbin/nologin", "--comment", appName+" service account", appName)
	}
	if _, err := serviceAccountLookPath("addgroup"); err == nil {
		if err := runAccountCommand("addgroup", "-S", "-g", idText, appName); err != nil {
			return err
		}
		return runAccountCommand("adduser", "-S", "-D", "-H", "-u", idText, "-G", appName, "-h", serviceAccountHome, "-s", "/sbin/nologin", "-g", appName+" service account", appName)
	}
	return fmt.Errorf("%w (groupadd/useradd or addgroup/adduser)", ErrNoServiceAccountTools)
}

func createMacOSServiceAccount(name string, id int, homeDirectory string) error {
	if _, err := serviceAccountLookPath("dscl"); err != nil {
		return fmt.Errorf("%w: dscl", ErrNoServiceAccountTools)
	}
	idText := strconv.Itoa(id)
	commands := [][]string{
		{".", "-create", "/Groups/" + name},
		{".", "-create", "/Groups/" + name, "PrimaryGroupID", idText},
		{".", "-create", "/Groups/" + name, "Password", "*"},
		{".", "-create", "/Users/" + name},
		{".", "-create", "/Users/" + name, "UniqueID", idText},
		{".", "-create", "/Users/" + name, "PrimaryGroupID", idText},
		{".", "-create", "/Users/" + name, "UserShell", "/usr/bin/false"},
		{".", "-create", "/Users/" + name, "RealName", name + " service account"},
		{".", "-create", "/Users/" + name, "NFSHomeDirectory", homeDirectory},
		{".", "-create", "/Users/" + name, "Password", "*"},
		{".", "-create", "/Users/" + name, "IsHidden", "1"},
	}
	for _, args := range commands {
		if err := runAccountCommand("dscl", args...); err != nil {
			return err
		}
	}
	return nil
}

func createFreeBSDServiceAccount(name string, id int, homeDirectory string) error {
	if _, err := serviceAccountLookPath("pw"); err != nil {
		return fmt.Errorf("%w: pw", ErrNoServiceAccountTools)
	}
	idText := strconv.Itoa(id)
	if err := runAccountCommand("pw", "groupadd", "-n", name, "-g", idText); err != nil {
		return err
	}
	return runAccountCommand("pw", "useradd", "-n", name, "-u", idText, "-g", idText, "-d", homeDirectory, "-s", "/usr/sbin/nologin", "-c", name+" service account")
}

func removeServiceAccountFor(goos string) error {
	if !supportsDedicatedServiceAccount(goos) || serviceRoot != "/" {
		return nil
	}
	current, err := serviceCurrentUser()
	if err != nil {
		return fmt.Errorf("identify installer account: %w", err)
	}
	if current.Uid != "0" {
		return nil
	}
	account, err := serviceLookupUser(appName)
	if err != nil {
		if err == user.UnknownUserError(appName) {
			return nil
		}
		return fmt.Errorf("look up service account: %w", err)
	}
	group, err := serviceLookupGroup(appName)
	if err != nil {
		if err == user.UnknownGroupError(appName) {
			return nil
		}
		return fmt.Errorf("look up service group: %w", err)
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	maximum := 899
	if goos == "darwin" {
		maximum = 399
	}
	if uidErr != nil || gidErr != nil || uid < 200 || uid > maximum || gid != uid || account.Gid != group.Gid || account.Name != appName+" service account" {
		return nil
	}
	if goos == "darwin" {
		if err := runAccountCommand("dscl", ".", "-delete", "/Users/"+appName); err != nil {
			return err
		}
		return runAccountCommand("dscl", ".", "-delete", "/Groups/"+appName)
	}
	if goos == "freebsd" {
		if err := runAccountCommand("pw", "userdel", "-n", appName); err != nil {
			return err
		}
		return runAccountCommand("pw", "groupdel", "-n", appName)
	}
	return removeLinuxServiceAccount()
}

// removeServiceAccount removes only the matching system account created by this server.
func removeServiceAccount() error {
	return removeServiceAccountFor(runtime.GOOS)
}

func removeLinuxServiceAccount() error {
	userDeleteCommand := "userdel"
	if _, err := serviceAccountLookPath(userDeleteCommand); err != nil {
		userDeleteCommand = "deluser"
		if _, err := serviceAccountLookPath(userDeleteCommand); err != nil {
			return fmt.Errorf("no supported service account removal tool found (userdel or deluser)")
		}
	}
	if err := runAccountCommand(userDeleteCommand, appName); err != nil {
		return err
	}
	if _, err := serviceLookupGroup(appName); err != nil {
		if err == user.UnknownGroupError(appName) {
			return nil
		}
		return fmt.Errorf("check service group after deleting user: %w", err)
	}
	groupDeleteCommand := "groupdel"
	if _, err := serviceAccountLookPath(groupDeleteCommand); err != nil {
		groupDeleteCommand = "delgroup"
		if _, err := serviceAccountLookPath(groupDeleteCommand); err != nil {
			return fmt.Errorf("no supported service group removal tool found (groupdel or delgroup)")
		}
	}
	return runAccountCommand(groupDeleteCommand, appName)
}

// RemoveAccount removes this server's system account when this installation created it.
func RemoveAccount() error {
	return removeServiceAccount()
}

// RuntimeIdentity returns the UID and GID assigned to this server's system account.
func RuntimeIdentity() (uint32, uint32, error) {
	account, err := serviceLookupUser(appName)
	if err != nil {
		return 0, 0, fmt.Errorf("look up service account: %w", err)
	}
	uid, uidErr := strconv.ParseUint(account.Uid, 10, 32)
	gid, gidErr := strconv.ParseUint(account.Gid, 10, 32)
	if uidErr != nil || gidErr != nil || uid == 0 || gid == 0 {
		return 0, 0, fmt.Errorf("invalid service account identity uid=%q gid=%q", account.Uid, account.Gid)
	}
	return uint32(uid), uint32(gid), nil
}

func prepareServiceDirectories() error {
	if !supportsDedicatedServiceAccount(runtime.GOOS) || serviceRoot != "/" {
		return nil
	}
	current, err := serviceCurrentUser()
	if err != nil || current.Uid != "0" {
		return nil
	}
	directories, backup := systemServiceDirectories(runtime.GOOS)
	for _, directory := range directories {
		path := servicePath(directory)
		mode := "0755"
		if privateServiceDirectory(directory) {
			mode = "0700"
		}
		if err := runAccountCommand("install", "-d", "-m", mode, path); err != nil {
			return fmt.Errorf("create service directory %s: %w", directory, err)
		}
	}
	chownArgs := []string{"-R", appName + ":" + appName}
	for _, directory := range directories {
		chownArgs = append(chownArgs, servicePath(directory))
	}
	if err := runAccountCommand("chown", chownArgs...); err != nil {
		return err
	}
	backup = servicePath(backup)
	if err := runAccountCommand("install", "-d", "-m", "0755", backup); err != nil {
		log.Printf("WARN could not create backup directory %s; backups will be unavailable", backup)
		return nil
	}
	if err := runAccountCommand("chown", appName+":"+appName, backup); err != nil {
		log.Printf("WARN could not set backup directory ownership %s; backups will be unavailable", backup)
	}
	return nil
}

func systemServiceDirectories(goos string) ([]string, string) {
	switch goos {
	case "darwin":
		base := "/Library/Application Support/" + orgName + "/" + appName
		data := filepath.Join(base, "data")
		return []string{
			base, data, filepath.Join(data, "db"), filepath.Join(data, "security"), filepath.Join(data, "tor"), filepath.Join(data, "tor", "site"),
			filepath.Join(base, "tor"), filepath.Join(base, "i2p"), filepath.Join(data, "i2p"), filepath.Join(data, "i2p", "site"), filepath.Join(base, "ssl"), filepath.Join(base, "ssl", "letsencrypt"), filepath.Join(base, "ssl", "local"),
			"/Library/Caches/" + orgName + "/" + appName, "/Library/Logs/" + orgName + "/" + appName,
			"/var/run/" + orgName + "/" + appName,
		}, "/Library/Backups/" + orgName + "/" + appName
	case "freebsd":
		config := "/usr/local/etc/" + orgName + "/" + appName
		data := "/var/db/" + orgName + "/" + appName
		return []string{
			config, filepath.Join(config, "ssl"), filepath.Join(config, "ssl", "letsencrypt"), filepath.Join(config, "ssl", "local"), filepath.Join(config, "tor"), filepath.Join(config, "i2p"),
			data, filepath.Join(data, "db"), filepath.Join(data, "security"), filepath.Join(data, "tor"), filepath.Join(data, "tor", "site"), filepath.Join(data, "i2p"), filepath.Join(data, "i2p", "site"),
			"/var/cache/" + orgName + "/" + appName, "/var/log/" + orgName + "/" + appName, "/var/run/" + orgName + "/" + appName,
		}, "/var/backups/" + orgName + "/" + appName
	default:
		data := "/var/lib/" + orgName + "/" + appName
		config := "/etc/" + orgName + "/" + appName
		return []string{
			config, filepath.Join(config, "ssl"), filepath.Join(config, "ssl", "letsencrypt"), filepath.Join(config, "ssl", "local"), filepath.Join(config, "tor"), filepath.Join(config, "i2p"),
			data, filepath.Join(data, "db"), filepath.Join(data, "security"), filepath.Join(data, "tor"), filepath.Join(data, "tor", "site"), filepath.Join(data, "i2p"), filepath.Join(data, "i2p", "site"),
			"/var/cache/" + orgName + "/" + appName, "/var/log/" + orgName + "/" + appName, "/var/run/" + orgName + "/" + appName,
		}, "/mnt/Backups/" + orgName + "/" + appName
	}
}

func serviceHomeFor(goos string) string {
	switch goos {
	case "darwin":
		return filepath.Join("/Library/Application Support", orgName, appName, "data")
	case "freebsd":
		return filepath.Join("/var/db", orgName, appName)
	default:
		return filepath.Join("/var/lib", orgName, appName)
	}
}

func availableServiceID() (int, error) {
	return availableServiceIDFor(runtime.GOOS)
}

func availableServiceIDFor(goos string) (int, error) {
	if !supportsDedicatedServiceAccount(goos) {
		return 0, fmt.Errorf("dedicated service accounts are not supported on %s", goos)
	}
	minimum, maximum := 200, 899
	if goos == "darwin" {
		maximum = 399
	}
	for id := maximum; id >= minimum; id-- {
		if _, reserved := reservedServiceIDs[id]; reserved {
			continue
		}
		if _, err := serviceLookupID(strconv.Itoa(id)); err == nil {
			continue
		} else {
			var unknown user.UnknownUserIdError
			if !errors.As(err, &unknown) {
				return 0, fmt.Errorf("check system UID %d: %w", id, err)
			}
		}
		if _, err := serviceLookupGroupID(strconv.Itoa(id)); err == nil {
			continue
		} else {
			var unknown user.UnknownGroupIdError
			if !errors.As(err, &unknown) {
				return 0, fmt.Errorf("check system GID %d: %w", id, err)
			}
		}
		return id, nil
	}
	return 0, fmt.Errorf("no available UID/GID in safe range %d-%d", minimum, maximum)
}

func runAccountCommand(name string, args ...string) error {
	output, err := serviceAccountCommandRun(name, args...)
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail != "" {
			return fmt.Errorf("manage service account: %s: %s", name, detail)
		}
		return fmt.Errorf("manage service account: %s: %w", name, err)
	}
	return nil
}
