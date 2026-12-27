package backup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// InstallOptions maps a verified extraction tree into the application paths.
type InstallOptions struct {
	ConfigDir    string
	DataDir      string
	DatabasePath string
}

type installFile struct {
	source string
	target string
	root   string
	mode   os.FileMode
	prior  string
	staged string
	placed bool
}

// Install replaces only files present in a verified extraction tree. It stages
// every incoming file beside its destination and rolls back earlier renames if
// any later replacement fails.
func Install(extracted string, options InstallOptions) error {
	if strings.TrimSpace(options.ConfigDir) == "" {
		return errors.New("restore configuration directory is required")
	}
	root, err := filepath.Abs(filepath.Clean(extracted))
	if err != nil {
		return err
	}
	configDir, err := filepath.Abs(filepath.Clean(options.ConfigDir))
	if err != nil {
		return err
	}
	dataDir := options.DataDir
	if dataDir != "" {
		dataDir, err = filepath.Abs(filepath.Clean(dataDir))
		if err != nil {
			return err
		}
	}
	databasePath := options.DatabasePath
	if databasePath != "" {
		databasePath, err = filepath.Abs(filepath.Clean(databasePath))
		if err != nil {
			return err
		}
	}

	var files []installFile
	var externalNames []string
	err = filepath.WalkDir(root, func(source string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("restore extraction contains a non-regular file: %s", filepath.Base(source))
		}
		relative, err := filepath.Rel(root, source)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(relative)
		if name == manifestName {
			return nil
		}
		target, targetRoot, ok := installTarget(name, configDir, dataDir, databasePath)
		if !ok {
			return fmt.Errorf("unsupported restore content %q", name)
		}
		mode := restoreMode(name, info.Mode().Perm())
		files = append(files, installFile{source: source, target: target, root: targetRoot, mode: mode})
		if strings.HasPrefix(name, "ssl-external/") {
			externalNames = append(externalNames, filepath.Base(name))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("map restore contents: %w", err)
	}
	if len(files) == 0 {
		return errors.New("restore archive contains no installable files")
	}
	if len(externalNames) > 0 {
		if err := rewriteExternalTLSPaths(filepath.Join(root, "server.yml"), configDir, externalNames); err != nil {
			return err
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].target < files[j].target })
	for i := range files {
		if i > 0 && files[i-1].target == files[i].target {
			return fmt.Errorf("restore contents map to duplicate target %q", filepath.Base(files[i].target))
		}
	}

	createdDirs := make([]string, 0)
	cleanupDirs := func() {
		for i := len(createdDirs) - 1; i >= 0; i-- {
			_ = os.Remove(createdDirs[i])
		}
	}
	for i := range files {
		parent := filepath.Dir(files[i].target)
		created, err := makePrivateParents(parent)
		if err != nil {
			cleanupInstallFiles(files)
			cleanupDirs()
			return fmt.Errorf("prepare restore destination: %w", err)
		}
		createdDirs = append(createdDirs, created...)
		if err := rejectSymlinkPath(parent, files[i].root); err != nil {
			cleanupInstallFiles(files)
			cleanupDirs()
			return err
		}
		if info, err := os.Lstat(files[i].target); err == nil {
			if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
				cleanupInstallFiles(files)
				cleanupDirs()
				return fmt.Errorf("restore target is not a regular file: %s", filepath.Base(files[i].target))
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			cleanupInstallFiles(files)
			cleanupDirs()
			return err
		}
		stage, err := os.CreateTemp(parent, ".restore-stage-*")
		if err != nil {
			cleanupInstallFiles(files)
			cleanupDirs()
			return err
		}
		files[i].staged = stage.Name()
		if err := stage.Chmod(files[i].mode); err != nil {
			_ = stage.Close()
			cleanupInstallFiles(files)
			cleanupDirs()
			return err
		}
		input, err := os.Open(files[i].source)
		if err == nil {
			_, err = io.Copy(stage, input)
			_ = input.Close()
		}
		if err == nil {
			err = stage.Sync()
		}
		closeErr := stage.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			cleanupInstallFiles(files)
			cleanupDirs()
			return fmt.Errorf("stage restore file %s: %w", filepath.Base(files[i].target), err)
		}
	}

	rollback := func(last int) {
		for i := last; i >= 0; i-- {
			file := &files[i]
			if file.placed {
				_ = os.Remove(file.target)
			}
			if file.prior != "" {
				_ = os.Rename(file.prior, file.target)
			}
		}
		cleanupInstallFiles(files)
		cleanupDirs()
	}
	for i := range files {
		file := &files[i]
		if _, err := os.Lstat(file.target); err == nil {
			prior, err := os.CreateTemp(filepath.Dir(file.target), ".restore-prior-*")
			if err != nil {
				rollback(i - 1)
				return err
			}
			file.prior = prior.Name()
			if err := prior.Close(); err != nil {
				rollback(i - 1)
				return err
			}
			if err := os.Remove(file.prior); err != nil {
				rollback(i - 1)
				return err
			}
			if err := os.Rename(file.target, file.prior); err != nil {
				file.prior = ""
				rollback(i - 1)
				return fmt.Errorf("preserve existing restore target %s: %w", filepath.Base(file.target), err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			rollback(i - 1)
			return err
		}
		if err := os.Rename(file.staged, file.target); err != nil {
			rollback(i)
			return fmt.Errorf("install restored file %s: %w", filepath.Base(file.target), err)
		}
		file.staged = ""
		file.placed = true
	}
	for i := range files {
		if files[i].prior != "" {
			if err := os.Remove(files[i].prior); err != nil {
				return fmt.Errorf("remove replaced restore file %s: %w", filepath.Base(files[i].target), err)
			}
		}
	}
	cleanupDirs()
	return nil
}

func installTarget(name, configDir, dataDir, databasePath string) (string, string, bool) {
	switch {
	case name == "server.yml" || name == "secrets.yml" || strings.HasPrefix(name, "server.d/") || strings.HasPrefix(name, "yaml.d/") || strings.HasPrefix(name, "template/") || strings.HasPrefix(name, "ssl/"):
		return filepath.Join(configDir, filepath.FromSlash(name)), configDir, true
	case name == "server.db":
		return databasePath, filepath.Dir(databasePath), databasePath != ""
	case strings.HasPrefix(name, "data/"):
		return filepath.Join(dataDir, filepath.FromSlash(strings.TrimPrefix(name, "data/"))), dataDir, dataDir != ""
	case strings.HasPrefix(name, "assets/"):
		return filepath.Join(dataDir, filepath.FromSlash(name)), dataDir, dataDir != ""
	case strings.HasPrefix(name, "ssl-external/"):
		return filepath.Join(configDir, "ssl", filepath.Base(name)), configDir, true
	default:
		return "", "", false
	}
}

func restoreMode(name string, sourceMode os.FileMode) os.FileMode {
	if name == "server.yml" || name == "secrets.yml" || name == "server.db" || strings.HasPrefix(name, "server.d/") || strings.HasPrefix(name, "yaml.d/") || strings.HasPrefix(name, "assets/") || strings.HasPrefix(name, "ssl/") || strings.HasPrefix(name, "ssl-external/") || sensitiveName(name) {
		return 0o600
	}
	mode := sourceMode & 0o644
	if mode == 0 {
		return 0o600
	}
	return mode
}

func makePrivateParents(directory string) ([]string, error) {
	var missing []string
	for current := filepath.Clean(directory); ; current = filepath.Dir(current) {
		_, err := os.Lstat(current)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		missing = append(missing, current)
		parent := filepath.Dir(current)
		if parent == current {
			return nil, errors.New("no existing parent for restore destination")
		}
	}
	created := make([]string, 0, len(missing))
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o700); err != nil {
			for j := len(created) - 1; j >= 0; j-- {
				_ = os.Remove(created[j])
			}
			return nil, err
		}
		created = append(created, missing[i])
	}
	return created, nil
}

func rejectSymlinkPath(directory, root string) error {
	current := filepath.Clean(directory)
	root = filepath.Clean(root)
	for {
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("restore destination contains a symlink: %s", filepath.Base(current))
		}
		if current == root {
			return nil
		}
		relative, err := filepath.Rel(root, current)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return errors.New("restore destination escapes its configured root")
		}
		current = filepath.Dir(current)
	}
}

func cleanupInstallFiles(files []installFile) {
	for i := range files {
		if files[i].staged != "" {
			_ = os.Remove(files[i].staged)
		}
	}
}

func rewriteExternalTLSPaths(serverFile, configDir string, externalNames []string) error {
	data, err := os.ReadFile(serverFile)
	if err != nil {
		return fmt.Errorf("read restored server configuration: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse restored server configuration: %w", err)
	}
	server := yamlMapValue(documentRoot(&document), "server")
	ssl := yamlMapValue(server, "ssl")
	if ssl == nil {
		return errors.New("restored server configuration has no server.ssl mapping for external TLS files")
	}
	changed := false
	for _, field := range []string{"cert", "key"} {
		value := yamlMapValue(ssl, field)
		if value == nil || value.Kind != yaml.ScalarNode || strings.TrimSpace(value.Value) == "" {
			continue
		}
		base := filepath.Base(filepath.Clean(value.Value))
		for _, external := range externalNames {
			if base == external {
				value.Value = filepath.Join(configDir, "ssl", external)
				changed = true
				break
			}
		}
	}
	if !changed {
		return errors.New("backup contains external TLS files but server.ssl.cert/key do not reference them")
	}
	updated, err := yaml.Marshal(&document)
	if err != nil {
		return fmt.Errorf("encode restored server configuration: %w", err)
	}
	stage, err := os.CreateTemp(filepath.Dir(serverFile), ".server-restore-*")
	if err != nil {
		return err
	}
	stageName := stage.Name()
	defer func() { _ = os.Remove(stageName) }()
	if err := stage.Chmod(0o600); err != nil {
		_ = stage.Close()
		return err
	}
	if _, err := stage.Write(updated); err != nil {
		_ = stage.Close()
		return err
	}
	if err := stage.Sync(); err != nil {
		_ = stage.Close()
		return err
	}
	if err := stage.Close(); err != nil {
		return err
	}
	if err := os.Rename(stageName, serverFile); err != nil {
		return err
	}
	return nil
}

func documentRoot(document *yaml.Node) *yaml.Node {
	if document == nil || document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return nil
	}
	return document.Content[0]
}

func yamlMapValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(mapping.Content); index += 2 {
		if mapping.Content[index].Value == key {
			return mapping.Content[index+1]
		}
	}
	return nil
}
