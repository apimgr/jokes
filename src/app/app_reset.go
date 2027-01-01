package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	database "github.com/apimgr/jokes/src/server/store"
)

const (
	AppReset       = true
	AppResetCutoff = "202612311951"
	AppResetFloor  = ""
)

type resetDatabaseState struct {
	store             *database.Store
	local             bool
	localFileExists   bool
	localDatabasePath string
	remote            bool
	version           string
	versionFound      bool
	hasTables         bool
}

func runAppReset(lock *startupInstanceLock) (bool, error) {
	configuration, err := config.LoadConfigReadOnly()
	if err != nil {
		return false, fmt.Errorf("read reset configuration: %w", err)
	}
	nodeVersion, nodeVersionFound, err := config.ReadSpecVersion()
	if err != nil {
		return false, fmt.Errorf("read node specification version: %w", err)
	}
	databaseState, unavailable, err := readResetDatabaseState(configuration)
	if err != nil {
		return false, err
	}
	if unavailable {
		log.Printf("WARN app reset skipped because the configured remote database is unavailable")
		return false, nil
	}
	if databaseState.store != nil {
		defer func() {
			if closeErr := databaseState.store.Close(); closeErr != nil {
				log.Printf("WARN close reset database reader failed: %v", closeErr)
			}
		}()
	}
	cutoff := effectiveSpecVersion()
	dataFilesExist, err := dataDirectoryHasFiles()
	if err != nil {
		return false, err
	}
	nodeStale := nodeVersionFound && specVersionIsStale(nodeVersion, cutoff)
	databaseStale := false
	if databaseState.localFileExists {
		databaseStale = !databaseState.versionFound || specVersionIsStale(databaseState.version, cutoff)
	}
	if databaseState.remote && databaseState.hasTables {
		databaseStale = !databaseState.versionFound || specVersionIsStale(databaseState.version, cutoff)
	}
	if !nodeVersionFound && (databaseState.versionFound || databaseState.hasTables || databaseState.localFileExists || dataFilesExist) {
		nodeStale = true
	}
	if databaseStale && databaseState.local {
		nodeStale = true
	}
	if !nodeStale && !databaseStale {
		return false, nil
	}
	if !AppReset && AppResetFloor == "" {
		log.Printf("WARN install is older than reset cutoff %s and app_reset is not set; no data was deleted", cutoff)
		return false, nil
	}
	if err := lock.tryExclusive(); err != nil {
		return false, fmt.Errorf("startup reset requires the exclusive instance lock: %w", err)
	}
	if databaseStale {
		resetRemoteCache(configuration)
		resetStore := databaseState.store
		closeResetStore := false
		if databaseState.local {
			resetStore, err = openConfiguredDatabase(configuration)
			if err != nil {
				return false, fmt.Errorf("open stale local database for reset: %w", err)
			}
			closeResetStore = true
		}
		if resetStore != nil {
			if err := resetStore.DropApplicationTables(context.Background()); err != nil {
				if closeResetStore {
					_ = resetStore.Close()
				}
				return false, fmt.Errorf("reset application database: %w", err)
			}
			if closeResetStore {
				if err := resetStore.Close(); err != nil {
					return false, fmt.Errorf("close reset database: %w", err)
				}
			}
		}
	}
	if nodeStale {
		if err := config.ResetConfigFiles(); err != nil {
			return false, err
		}
		if err := wipeResetDirectories(databaseStale, databaseState.localDatabasePath); err != nil {
			return false, err
		}
		if err := config.CompleteConfigReset(); err != nil {
			return false, err
		}
	}
	if err := lock.downgrade(); err != nil {
		return false, fmt.Errorf("downgrade startup instance lock after reset: %w", err)
	}
	log.Printf("WARN application reset completed recorded_version=%q required_version=%s; operator configuration is required", nodeVersion, effectiveSpecVersion())
	return true, nil
}

func resetConnectedDatabase(ctx context.Context, candidate *database.Store, configuration *config.ServerConfig, lock *startupInstanceLock) (bool, error) {
	if (!AppReset && AppResetFloor == "") || candidate == nil || candidate.IsRemoteFallback() {
		return false, nil
	}
	hasTables, err := candidate.HasApplicationTables(ctx)
	if err != nil || !hasTables {
		return false, err
	}
	version, found, err := candidate.SpecVersion(ctx)
	if err != nil {
		return false, err
	}
	if found && !specVersionIsStale(version, effectiveSpecVersion()) {
		return false, nil
	}
	if err := lock.tryExclusive(); err != nil {
		return false, fmt.Errorf("exclusive instance lock required to reset connected database: %w", err)
	}
	resetRemoteCache(configuration)
	if err := candidate.DropApplicationTables(ctx); err != nil {
		return false, fmt.Errorf("reset newly connected application database: %w", err)
	}
	if err := lock.downgrade(); err != nil {
		return false, fmt.Errorf("downgrade instance lock after connected database reset: %w", err)
	}
	return true, nil
}

func detectFirstRun() (bool, error) {
	_, nodeVersionFound, err := config.ReadSpecVersion()
	if err != nil {
		return false, fmt.Errorf("read first-run specification version: %w", err)
	}
	if nodeVersionFound {
		return false, nil
	}
	configuration, err := config.LoadConfigReadOnly()
	if err != nil {
		return false, fmt.Errorf("read first-run database configuration: %w", err)
	}
	databaseState, unavailable, err := readResetDatabaseState(configuration)
	if err != nil {
		return false, err
	}
	if databaseState.store != nil {
		if err := databaseState.store.Close(); err != nil {
			return false, fmt.Errorf("close first-run database reader: %w", err)
		}
	}
	if unavailable || databaseState.localFileExists || databaseState.hasTables || databaseState.versionFound {
		return false, nil
	}
	dataFilesExist, err := dataDirectoryHasFiles()
	if err != nil {
		return false, err
	}
	return !dataFilesExist, nil
}

func dataDirectoryHasFiles() (bool, error) {
	root := paths.GetDataDir()
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect application data directory: %w", err)
	}
	if !info.IsDir() {
		return true, nil
	}
	found := false
	err = filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path != root && !entry.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("inspect application data files: %w", err)
	}
	return found, nil
}

func effectiveSpecVersion() string {
	return effectiveSpecVersionAt(time.Now().UTC())
}

func effectiveSpecVersionAt(now time.Time) string {
	current, err := time.Parse("200601021504", config.CurrentSpecVersion)
	if err != nil {
		return config.CurrentSpecVersion
	}
	result := current
	if AppReset {
		if cutoff, parseErr := time.Parse("200601021504", AppResetCutoff); parseErr == nil && !cutoff.After(now) && cutoff.After(result) {
			result = cutoff
		}
	}
	if AppResetFloor != "" {
		if floor, parseErr := time.Parse("200601021504", AppResetFloor); parseErr == nil && floor.After(result) {
			result = floor
		}
	}
	return result.Format("200601021504")
}

func readResetDatabaseState(configuration *config.ServerConfig) (resetDatabaseState, bool, error) {
	var state resetDatabaseState
	if configuration == nil {
		return state, false, errors.New("reset configuration is unavailable")
	}
	driver := strings.ToLower(strings.TrimSpace(configuration.Server.Database.Driver))
	if driver == "sqlite" {
		connectionString, err := configuration.Server.Database.ConnectionString()
		if err != nil {
			return state, false, fmt.Errorf("resolve reset SQLite connection: %w", err)
		}
		filename, err := sqlitePath(connectionString)
		if err != nil {
			return state, false, err
		}
		if _, err := os.Lstat(filename); os.IsNotExist(err) {
			return state, false, nil
		} else if err != nil {
			return state, false, fmt.Errorf("inspect reset SQLite database: %w", err)
		}
		store, err := database.OpenSQLiteReadOnly(filename, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
		if err != nil {
			return state, false, fmt.Errorf("open reset SQLite database read-only: %w", err)
		}
		state.store, state.local, state.localFileExists, state.localDatabasePath = store, true, true, filename
	} else {
		store, err := openConfiguredDatabase(configuration)
		if err != nil {
			return state, true, nil
		}
		state.store, state.remote = store, true
	}
	version, found, err := state.store.SpecVersion(context.Background())
	if err != nil {
		_ = state.store.Close()
		return resetDatabaseState{}, false, fmt.Errorf("read reset database version: %w", err)
	}
	hasTables, err := state.store.HasApplicationTables(context.Background())
	if err != nil {
		_ = state.store.Close()
		return resetDatabaseState{}, false, fmt.Errorf("inspect reset database tables: %w", err)
	}
	state.version, state.versionFound, state.hasTables = version, found, hasTables
	return state, false, nil
}

func specVersionIsStale(value, cutoff string) bool {
	parsed, err := time.Parse("200601021504", strings.TrimSpace(value))
	if err != nil {
		return true
	}
	cutoffTime, err := time.Parse("200601021504", cutoff)
	return err != nil || parsed.Before(cutoffTime)
}

func resetRemoteCache(configuration *config.ServerConfig) {
	if configuration == nil {
		return
	}
	cacheType := strings.ToLower(strings.TrimSpace(configuration.Server.Cache.Type))
	if cacheType != "redis" && cacheType != "valkey" {
		return
	}
	counter, err := cache.NewRedisCounter(configuration.Server.Cache, paths.GetConfigDir())
	if err == nil {
		err = counter.ResetApplicationKeys(context.Background())
		if closeErr := counter.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		log.Printf("WARN application cache keys could not be cleared during reset: %v", err)
	}
}

type resetDirectory struct {
	path       string
	preserve   map[string]bool
	remove     map[string]bool
	removeGlob []string
}

func wipeResetDirectories(databaseStale bool, databasePath string) error {
	entries := []resetDirectory{
		{path: paths.GetConfigDir(), preserve: setOf("server.yml", "secrets.yml", "instance.lock", "ssl", "tor", "i2p"), remove: setOf("server.d", "security", "template")},
		{path: paths.GetDataDir(), preserve: setOf("tor", "i2p"), remove: setOf("assets", "backup.state", "backup", "cli", "db", "maintenance-state.json", "security", "update", "web", paths.GetInternalName()+".pid")},
		{path: paths.GetDatabaseDir(), preserve: setOf(), remove: setOf("cache.db", "server.db")},
		{path: paths.GetCacheDir(), preserve: setOf(), remove: setOf("http", "tmp")},
		{path: paths.GetLogDir(), preserve: setOf("audit.log", "audit.log.anchor", "audit"), remove: setOf("access.log", "debug.log", "error.log", "server.log", "security.log", "tor.log", "i2pd.log", "old")},
		{path: paths.GetBackupDir(), preserve: setOf(), removeGlob: []string{paths.GetInternalName() + "_backup_*.tar.gz*"}},
	}
	for left := range entries {
		leftPath, err := filepath.Abs(filepath.Clean(entries[left].path))
		if err != nil {
			return err
		}
		for right := range entries {
			if left == right {
				continue
			}
			rightPath, err := filepath.Abs(filepath.Clean(entries[right].path))
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(leftPath, rightPath)
			if err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
				entries[left].preserve[strings.Split(relative, string(os.PathSeparator))[0]] = true
			}
		}
	}
	addDatabaseResetPaths(entries, databasePath, databaseStale)
	var external []string
	var preserved []string
	seen := make(map[string]bool)
	for _, entry := range entries {
		path := filepath.Clean(entry.path)
		if seen[path] {
			continue
		}
		seen[path] = true
		if !appOwnedPath(path) {
			external = append(external, path)
			continue
		}
		unrelated, err := wipeDirectoryContents(path, entry.preserve, entry.remove, entry.removeGlob)
		if err != nil {
			return err
		}
		preserved = append(preserved, unrelated...)
	}
	if len(external)+len(preserved) > 0 {
		warnings := append(external, preserved...)
		sort.Strings(warnings)
		log.Printf("WARN app reset left paths untouched: %s", strings.Join(warnings, ", "))
	}
	return nil
}

func addDatabaseResetPaths(entries []resetDirectory, databasePath string, databaseStale bool) {
	if strings.TrimSpace(databasePath) == "" {
		return
	}
	databasePath, err := filepath.Abs(filepath.Clean(databasePath))
	if err != nil {
		return
	}
	suffixes := []string{"-journal", "-wal", "-shm"}
	for index := range entries {
		base, err := filepath.Abs(filepath.Clean(entries[index].path))
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(base, databasePath)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			continue
		}
		first := strings.Split(relative, string(os.PathSeparator))[0]
		if databaseStale {
			entries[index].remove[first] = true
		} else {
			entries[index].preserve[first] = true
		}
		if filepath.Dir(relative) != "." {
			continue
		}
		for _, suffix := range suffixes {
			name := filepath.Base(relative) + suffix
			if databaseStale {
				entries[index].remove[name] = true
			} else {
				entries[index].preserve[name] = true
			}
		}
	}
}

func wipeDirectoryContents(path string, preserve, remove map[string]bool, removeGlob []string) ([]string, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect reset directory %q: %w", path, err)
	}
	target := path
	linked := info.Mode()&os.ModeSymlink != 0
	if linked {
		target, err = filepath.EvalSymlinks(path)
		if err != nil {
			return nil, fmt.Errorf("resolve reset directory symlink %q: %w", path, err)
		}
		info, err = os.Stat(target)
		if err != nil {
			return nil, fmt.Errorf("inspect reset directory target %q: %w", target, err)
		}
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("reset path %q is not a directory", path)
	}
	items, err := os.ReadDir(target)
	if err != nil {
		return nil, fmt.Errorf("read reset directory %q: %w", target, err)
	}
	var unrelated []string
	for _, item := range items {
		if preserve[item.Name()] {
			continue
		}
		if linked && !resetEntryNamed(item.Name(), remove, removeGlob) {
			unrelated = append(unrelated, filepath.Join(target, item.Name()))
			continue
		}
		itemPath := filepath.Join(target, item.Name())
		if err := os.RemoveAll(itemPath); err != nil {
			return nil, fmt.Errorf("remove reset path %q: %w", itemPath, err)
		}
	}
	return unrelated, nil
}

func resetEntryNamed(name string, remove map[string]bool, removeGlob []string) bool {
	if remove[name] {
		return true
	}
	for _, pattern := range removeGlob {
		if matched, err := filepath.Match(pattern, name); err == nil && matched {
			return true
		}
	}
	return false
}

func setOf(values ...string) map[string]bool {
	result := make(map[string]bool, len(values))
	for _, value := range values {
		result[value] = true
	}
	return result
}

func appOwnedPath(path string) bool {
	clean := filepath.Clean(path)
	parts := strings.Split(clean, string(os.PathSeparator))
	for index := 0; index+1 < len(parts); index++ {
		if parts[index] == paths.GetInternalOrg() && parts[index+1] == paths.GetInternalName() {
			return true
		}
	}
	if runtime.GOOS != "windows" && (clean == filepath.Join("/config", paths.GetInternalName()) || clean == filepath.Join("/data", paths.GetInternalName())) {
		return true
	}
	return false
}
