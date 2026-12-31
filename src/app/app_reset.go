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
	AppResetCutoff = "202612311654"
)

type resetDatabaseState struct {
	store           *database.Store
	local           bool
	localFileExists bool
	remote          bool
	version         string
	versionFound    bool
	hasTables       bool
}

func runAppReset() (bool, error) {
	configuration, err := config.LoadConfigReadOnly()
	if err != nil {
		return false, fmt.Errorf("read reset configuration: %w", err)
	}
	nodeVersion, nodeVersionFound, err := config.ReadTemplateVersion()
	if err != nil {
		return false, fmt.Errorf("read node template version: %w", err)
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
	nodeStale := nodeVersionFound && templateVersionIsStale(nodeVersion, AppResetCutoff)
	databaseStale := false
	if databaseState.localFileExists {
		databaseStale = !databaseState.versionFound || templateVersionIsStale(databaseState.version, AppResetCutoff)
	}
	if databaseState.remote && databaseState.hasTables {
		databaseStale = !databaseState.versionFound || templateVersionIsStale(databaseState.version, AppResetCutoff)
	}
	if !nodeVersionFound && (databaseState.versionFound || databaseState.hasTables || databaseState.localFileExists) {
		nodeStale = true
	}
	if databaseStale && databaseState.local {
		nodeStale = true
	}
	if !nodeStale && !databaseStale {
		return false, nil
	}
	if !AppReset {
		log.Printf("WARN install is older than reset cutoff %s and app_reset is not set; no data was deleted", AppResetCutoff)
		return false, nil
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
		if err := wipeResetDirectories(); err != nil {
			return false, err
		}
		if err := config.CompleteConfigReset(); err != nil {
			return false, err
		}
	}
	log.Printf("WARN application reset completed recorded_version=%q required_version=%s; operator configuration is required", nodeVersion, config.CurrentTemplateVersion)
	return true, nil
}

func resetConnectedDatabase(ctx context.Context, candidate *database.Store, configuration *config.ServerConfig) error {
	if !AppReset || candidate == nil || candidate.IsRemoteFallback() {
		return nil
	}
	hasTables, err := candidate.HasApplicationTables(ctx)
	if err != nil || !hasTables {
		return err
	}
	version, found, err := candidate.TemplateVersion(ctx)
	if err != nil {
		return err
	}
	if found && !templateVersionIsStale(version, AppResetCutoff) {
		return nil
	}
	resetRemoteCache(configuration)
	if err := candidate.DropApplicationTables(ctx); err != nil {
		return fmt.Errorf("reset newly connected application database: %w", err)
	}
	return nil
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
		state.store, state.local, state.localFileExists = store, true, true
	} else {
		store, err := openConfiguredDatabase(configuration)
		if err != nil {
			return state, true, nil
		}
		state.store, state.remote = store, true
	}
	version, found, err := state.store.TemplateVersion(context.Background())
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

func templateVersionIsStale(value, cutoff string) bool {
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
	path     string
	preserve map[string]bool
}

func wipeResetDirectories() error {
	entries := []resetDirectory{
		{path: paths.GetConfigDir(), preserve: setOf("server.yml", "secrets.yml", "ssl", "tor", "i2p")},
		{path: paths.GetDataDir(), preserve: setOf("tor", "i2p")},
		{path: paths.GetDatabaseDir(), preserve: setOf()},
		{path: paths.GetCacheDir(), preserve: setOf()},
		{path: paths.GetLogDir(), preserve: setOf("audit.log", "audit.log.anchor", "audit")},
		{path: paths.GetBackupDir(), preserve: setOf()},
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
	var external []string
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
		if err := wipeDirectoryContents(path, entry.preserve); err != nil {
			return err
		}
	}
	if len(external) > 0 {
		sort.Strings(external)
		log.Printf("WARN app reset left configured paths outside the app-owned tree untouched: %s", strings.Join(external, ", "))
	}
	return nil
}

func wipeDirectoryContents(path string, preserve map[string]bool) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect reset directory %q: %w", path, err)
	}
	target := path
	if info.Mode()&os.ModeSymlink != 0 {
		target, err = filepath.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve reset directory symlink %q: %w", path, err)
		}
		info, err = os.Stat(target)
		if err != nil {
			return fmt.Errorf("inspect reset directory target %q: %w", target, err)
		}
	}
	if !info.IsDir() {
		return fmt.Errorf("reset path %q is not a directory", path)
	}
	items, err := os.ReadDir(target)
	if err != nil {
		return fmt.Errorf("read reset directory %q: %w", target, err)
	}
	for _, item := range items {
		if preserve[item.Name()] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(target, item.Name())); err != nil {
			return fmt.Errorf("remove reset path %q: %w", filepath.Join(target, item.Name()), err)
		}
	}
	return nil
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
