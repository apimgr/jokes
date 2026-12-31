package config

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	paths "github.com/apimgr/jokes/src/paths"
	"gopkg.in/yaml.v3"
)

const (
	defaultWatchPoll     = 250 * time.Millisecond
	defaultWatchDebounce = 500 * time.Millisecond
)

// WatchOptions configures the file-backed configuration watcher. Directory and
// Load are primarily useful to isolated callers; production callers use the
// canonical config directory and LoadConfig by leaving both unset.
type WatchOptions struct {
	Directory      string
	AssetDirectory string
	PollInterval   time.Duration
	Debounce       time.Duration
	Load           func() (*ServerConfig, error)
	OnStart        func()
	OnReload       func(*ServerConfig)
	OnError        func(error)
}

// ReloadRejectedError identifies a rejected config file and only its safely
// parsed key paths; file values are never retained in the error.
type ReloadRejectedError struct {
	Filename string
	Keys     []string
}

func (err *ReloadRejectedError) Error() string {
	if err == nil || err.Filename == "" {
		return "configuration reload rejected; retaining last good configuration"
	}
	return fmt.Sprintf("configuration reload rejected: invalid settings in %s; retaining last good configuration", filepath.Base(err.Filename))
}

type watchedFile struct {
	mode    fs.FileMode
	size    int64
	modTime int64
	digest  [32]byte
}

type watchedSnapshot map[string]watchedFile

// WatchConfig blocks until ctx is cancelled. It detects additions, changes,
// and removals under server.yml, secrets.yml, server.d/, and assets/. Changes
// are debounced before LoadConfig is called. Malformed files are reported,
// while LoadConfig uses the process cache for those files and can still apply
// valid sibling changes.
func WatchConfig(ctx context.Context, options WatchOptions) error {
	if options.OnReload == nil {
		return errors.New("configuration watcher requires an OnReload callback")
	}
	directory := options.Directory
	if directory == "" {
		directory = paths.GetConfigDir()
	} else if options.Load == nil && filepath.Clean(directory) != filepath.Clean(paths.GetConfigDir()) {
		return errors.New("a custom configuration directory requires a matching Load function")
	}
	if options.Load == nil {
		options.Load = LoadConfig
	}
	if options.OnError == nil {
		options.OnError = func(err error) { log.Printf("configuration watcher: %v", err) }
	}
	if options.PollInterval <= 0 {
		options.PollInterval = defaultWatchPoll
	}
	if options.Debounce <= 0 {
		options.Debounce = defaultWatchDebounce
	}

	assetDirectory := options.AssetDirectory
	if assetDirectory == "" {
		assetDirectory = paths.GetDataDir()
	}
	observed, err := snapshotConfigTree(directory, assetDirectory)
	if err != nil {
		return fmt.Errorf("start configuration watcher: %w", err)
	}
	if options.OnStart != nil {
		options.OnStart()
	}
	ticker := time.NewTicker(options.PollInterval)
	defer ticker.Stop()
	var changedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			current, snapshotErr := snapshotConfigTree(directory, assetDirectory)
			if snapshotErr != nil {
				options.OnError(snapshotErr)
				continue
			}
			if !sameSnapshot(observed, current) {
				observed = current
				changedAt = now
			}
			if changedAt.IsZero() || now.Sub(changedAt) < options.Debounce {
				continue
			}
			changedAt = time.Time{}
			if err := validateConfigPermissionsForReload(directory); err != nil {
				options.OnError(err)
				continue
			}
			next, loadErr := options.Load()
			if loadErr != nil {
				var rejected *ReloadRejectedError
				if errors.As(loadErr, &rejected) {
					options.OnError(rejected)
				} else {
					options.OnError(&ReloadRejectedError{})
				}
				continue
			}
			if next == nil {
				options.OnError(&ReloadRejectedError{})
				continue
			}
			// LoadConfig may atomically persist generated or relocated values. Treat
			// those writes as part of this reload before exposing it to the callback.
			if afterLoad, snapshotErr := snapshotConfigTree(directory, assetDirectory); snapshotErr == nil {
				observed = afterLoad
			}
			options.OnReload(next)
		}
	}
}

func validateConfigPermissionsForReload(directory string) error {
	dropInDir, err := configDropInDir(directory)
	if err != nil {
		return &ReloadRejectedError{Filename: filepath.Base(dropInDir)}
	}
	if info, statErr := os.Stat(dropInDir); statErr == nil {
		if info.Mode().Perm() != 0o700 {
			return &ReloadRejectedError{Filename: filepath.Base(dropInDir)}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return &ReloadRejectedError{Filename: filepath.Base(dropInDir)}
	}

	primary := filepath.Join(directory, "server.yml")
	secrets := filepath.Join(directory, "secrets.yml")
	dropIns, err := configYAMLDropInPaths(dropInDir)
	if err != nil {
		return &ReloadRejectedError{Filename: filepath.Base(dropInDir)}
	}
	files := append([]string{primary, secrets}, dropIns...)
	for _, name := range files {
		info, statErr := os.Lstat(name)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil || (filepath.Dir(name) == directory && info.Mode()&os.ModeSymlink != 0) {
			return &ReloadRejectedError{Filename: filepath.Base(name)}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			info, statErr = os.Stat(name)
		}
		if statErr != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
			return &ReloadRejectedError{Filename: filepath.Base(name)}
		}
	}
	return nil
}

func snapshotConfigTree(directory, assetDirectory string) (watchedSnapshot, error) {
	root, err := filepath.Abs(filepath.Clean(directory))
	if err != nil {
		return nil, err
	}
	snapshot := make(watchedSnapshot)
	for _, file := range []string{"server.yml", "secrets.yml"} {
		if err := addWatchedFile(snapshot, filepath.Join(root, file), root, false); err != nil {
			return nil, err
		}
	}
	dropInDir, err := configDropInDir(root)
	if err != nil {
		return nil, err
	}
	if err := addYAMLDropIns(snapshot, dropInDir, root); err != nil {
		return nil, err
	}
	assetsRoot, err := filepath.Abs(filepath.Clean(filepath.Join(assetDirectory, "assets")))
	if err != nil {
		return nil, err
	}
	if err := addAssetFiles(snapshot, assetsRoot, assetsRoot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func addYAMLDropIns(snapshot watchedSnapshot, directory, root string) error {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read server.d directory: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, "~") || strings.HasSuffix(name, ".orig") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		if err := addWatchedFile(snapshot, filepath.Join(directory, entry.Name()), root, true); err != nil {
			return err
		}
	}
	return nil
}

func addAssetFiles(snapshot watchedSnapshot, directory, root string) error {
	if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect assets directory: %w", err)
	}
	err := filepath.WalkDir(directory, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		return addWatchedFile(snapshot, name, root, false)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read assets directory: %w", err)
	}
	return nil
}

func addWatchedFile(snapshot watchedSnapshot, name, root string, allowInternalSymlink bool) error {
	info, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect watched configuration file %s: %w", filepath.Base(name), err)
	}
	readName := name
	if info.Mode()&fs.ModeSymlink != 0 {
		if !allowInternalSymlink {
			return nil
		}
		readName, err = filepath.EvalSymlinks(name)
		if err != nil || !isWithin(filepath.Dir(name), readName) {
			return nil
		}
		info, err = os.Stat(readName)
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
	} else if !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(readName)
	if err != nil {
		return fmt.Errorf("read watched file %s: %w", filepath.Base(name), err)
	}
	relative, err := filepath.Rel(root, name)
	if err != nil {
		return err
	}
	snapshot[filepath.ToSlash(relative)] = watchedFile{
		mode: info.Mode(), size: info.Size(), modTime: info.ModTime().UnixNano(), digest: sha256.Sum256(data),
	}
	return nil
}

func isWithin(directory, candidate string) bool {
	absoluteDirectory, err := filepath.Abs(directory)
	if err != nil {
		return false
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(absoluteDirectory, absCandidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) && !filepath.IsAbs(relative)
}

func sameSnapshot(left, right watchedSnapshot) bool {
	if len(left) != len(right) {
		return false
	}
	for name, value := range left {
		if right[name] != value {
			return false
		}
	}
	return true
}

func validateConfigYAML(directory string) error {
	if err := validatePrimaryConfigYAML(directory); err != nil {
		return err
	}
	if failures := validateDropInConfigYAML(directory); len(failures) > 0 {
		return failures[0]
	}
	return nil
}

func validatePrimaryConfigYAML(directory string) error {
	for _, name := range []string{filepath.Join(directory, "server.yml"), filepath.Join(directory, "secrets.yml")} {
		if err := validateYAMLFile(name); err != nil {
			return err
		}
	}
	return nil
}

func validateDropInConfigYAML(directory string) []error {
	dropInDir, err := configDropInDir(directory)
	if err != nil {
		return []error{err}
	}
	dropIns, err := configYAMLDropInPaths(dropInDir)
	if err != nil {
		return []error{err}
	}
	var failures []error
	for _, name := range dropIns {
		if err := validateYAMLFile(name); err != nil {
			failures = append(failures, err)
		}
	}
	return failures
}

func validateYAMLFile(name string) error {
	data, err := os.ReadFile(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &ReloadRejectedError{Filename: filepath.Base(name)}
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return &ReloadRejectedError{Filename: filepath.Base(name), Keys: safeYAMLKeyPaths(&document)}
	}
	if err := validatePrivacyConfigContainerTypes(&document); err != nil {
		var containerErr *privacyContainerTypeError
		if errors.As(err, &containerErr) {
			return &ReloadRejectedError{Filename: filepath.Base(name), Keys: []string{containerErr.Key}}
		}
		return &ReloadRejectedError{Filename: filepath.Base(name)}
	}
	return nil
}

func safeYAMLKeyPaths(document *yaml.Node) []string {
	if document == nil {
		return nil
	}
	keys := make(map[string]struct{})
	var walk func(*yaml.Node, string)
	walk = func(node *yaml.Node, prefix string) {
		if node == nil {
			return
		}
		switch node.Kind {
		case yaml.DocumentNode, yaml.SequenceNode:
			for _, child := range node.Content {
				walk(child, prefix)
			}
		case yaml.MappingNode:
			for index := 0; index+1 < len(node.Content); index += 2 {
				key := safeYAMLKeyPart(node.Content[index].Value)
				if key == "" {
					continue
				}
				path := key
				if prefix != "" {
					path = prefix + "." + key
				}
				keys[path] = struct{}{}
				walk(node.Content[index+1], path)
			}
		}
	}
	walk(document, "")
	result := make([]string, 0, len(keys))
	for key := range keys {
		result = append(result, key)
	}
	sort.Strings(result)
	if len(result) > 256 {
		result = result[:256]
	}
	return result
}

func safeYAMLKeyPart(value string) string {
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 128 {
		return ""
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') && character != '_' && character != '-' {
			return ""
		}
	}
	return value
}

func configYAMLDropInPaths(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read server.d directory: %w", err)
	}
	var result []string
	for _, entry := range entries {
		name := strings.ToLower(entry.Name())
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".bak") || strings.HasSuffix(name, "~") || strings.HasSuffix(name, ".orig") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			target, err := filepath.EvalSymlinks(path)
			if err != nil || !isWithin(directory, target) {
				continue
			}
			info, err = os.Stat(target)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			path = target
		} else if !info.Mode().IsRegular() {
			continue
		}
		result = append(result, path)
	}
	sort.Strings(result)
	return result, nil
}
