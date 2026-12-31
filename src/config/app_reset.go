package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReadTemplateVersion reads the node-local version marker without applying
// defaults or modifying configuration files.
func ReadTemplateVersion() (string, bool, error) {
	path := getConfigPath()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return "", false, err
	}
	node := configNodeAt(&document, "server", "template_version")
	if node == nil || node.Tag == "!!null" || strings.TrimSpace(node.Value) == "" {
		return "", false, nil
	}
	if node.Kind != yaml.ScalarNode {
		return "", false, errors.New("server.template_version must be a scalar")
	}
	return strings.TrimSpace(node.Value), true, nil
}

// ResetConfigFiles atomically retains only database connection settings and
// clears the node's template marker so an interrupted reset runs again.
func ResetConfigFiles() error {
	configPath := getConfigPath()
	configPaths, err := readOnlyConfigPaths(configPath)
	if err != nil {
		return fmt.Errorf("read reset configuration paths: %w", err)
	}
	databaseNode := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, path := range configPaths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read reset configuration %q: %w", filepath.Base(path), err)
		}
		var document yaml.Node
		if err := yaml.Unmarshal(data, &document); err != nil {
			return fmt.Errorf("parse reset configuration %q: %w", filepath.Base(path), err)
		}
		root := configDocumentRoot(&document)
		if root == nil || root.Kind != yaml.MappingNode {
			return fmt.Errorf("reset configuration %q must have a mapping root", filepath.Base(path))
		}
		if node := mappingValue(root, "db"); node != nil {
			if node.Kind != yaml.MappingNode {
				return fmt.Errorf("reset configuration %q db section must be a mapping", filepath.Base(path))
			}
			mergeConfigMappings(databaseNode, node)
		}
	}
	seedResetConnectionEnvironment(databaseNode)
	serverDatabase, secretDatabase := splitResetDatabaseSettings(databaseNode)
	serverRoot := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	server := ensureMapping(serverRoot, "server")
	setMappingScalar(server, "template_version", "0")
	if len(serverDatabase.Content) > 0 {
		setMappingNode(serverRoot, "db", serverDatabase)
	}
	secretRoot := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(secretDatabase.Content) > 0 {
		setMappingNode(secretRoot, "db", secretDatabase)
	}
	orderCanonicalSections(serverRoot)
	orderCanonicalMappings(serverRoot, nil)
	serverData, err := yaml.Marshal(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{serverRoot}})
	if err != nil {
		return fmt.Errorf("encode reset server configuration: %w", err)
	}
	serverData = withServerConfigHeader(configPath, serverData)
	secretData, err := yaml.Marshal(&yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{secretRoot}})
	if err != nil {
		return fmt.Errorf("encode reset secrets configuration: %w", err)
	}
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	if err := writeResetConfigFile(secretPath, secretData); err != nil {
		return fmt.Errorf("rewrite reset secrets file: %w", err)
	}
	if err := writeResetConfigFile(configPath, serverData); err != nil {
		return fmt.Errorf("rewrite reset server file: %w", err)
	}
	return nil
}

// CompleteConfigReset removes the temporary node marker after the wipe is
// complete, so a crash before this write causes the reset to run again.
func CompleteConfigReset() error {
	path := getConfigPath()
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read reset marker configuration: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse reset marker configuration: %w", err)
	}
	root := configDocumentRoot(&document)
	server := mappingValue(root, "server")
	removeMappingKey(server, "template_version")
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return fmt.Errorf("encode reset marker configuration: %w", err)
	}
	return writeResetConfigFile(path, encoded)
}

func seedResetConnectionEnvironment(database *yaml.Node) {
	if len(database.Content) == 0 {
		if strings.TrimSpace(os.Getenv("DATABASE_URL")) != "" {
			setMappingScalar(database, "url", "${DATABASE_URL}")
		} else {
			for _, item := range []struct{ key, env string }{
				{"driver", "DB_TYPE"}, {"host", "DB_HOST"}, {"port", "DB_PORT"},
				{"name", "DB_NAME"}, {"username", "DB_USER"},
				{"password", "DB_PASSWORD"}, {"token", "DB_TOKEN"},
			} {
				if strings.TrimSpace(os.Getenv(item.env)) != "" {
					setMappingScalar(database, item.key, "${"+item.env+"}")
				}
			}
		}
	}
	cacheNode := mappingValue(database, "cache")
	if cacheNode == nil || cacheNode.Kind != yaml.MappingNode || len(cacheNode.Content) == 0 {
		cacheNode = ensureMapping(database, "cache")
		if strings.TrimSpace(os.Getenv("CACHE_URL")) != "" {
			setMappingScalar(cacheNode, "url", "${CACHE_URL}")
		} else {
			for _, item := range []struct{ key, env string }{
				{"type", "CACHE_TYPE"}, {"host", "CACHE_HOST"}, {"port", "CACHE_PORT"},
				{"db", "CACHE_DB"}, {"user", "CACHE_USER"}, {"password", "CACHE_PASSWORD"},
			} {
				if strings.TrimSpace(os.Getenv(item.env)) != "" {
					setMappingScalar(cacheNode, item.key, "${"+item.env+"}")
				}
			}
		}
		if len(cacheNode.Content) == 0 {
			removeMappingKey(database, "cache")
		}
	}
}

func splitResetDatabaseSettings(database *yaml.Node) (*yaml.Node, *yaml.Node) {
	server := cloneConfigNode(database)
	secret := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for _, key := range []string{"password", "token"} {
		if value := mappingValue(server, key); value != nil {
			setMappingNode(secret, key, cloneConfigNode(value))
			removeMappingKey(server, key)
		}
	}
	if value := mappingValue(server, "url"); value != nil && value.Kind == yaml.ScalarNode {
		expanded := os.Expand(value.Value, os.Getenv)
		if databaseConnectionHasCredentials(expanded) {
			setMappingNode(secret, "url", cloneConfigNode(value))
			removeMappingKey(server, "url")
		}
	}
	serverCache := mappingValue(server, "cache")
	if serverCache != nil && serverCache.Kind == yaml.MappingNode {
		secretCache := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if value := mappingValue(serverCache, "password"); value != nil {
			setMappingNode(secretCache, "password", cloneConfigNode(value))
			removeMappingKey(serverCache, "password")
		}
		if value := mappingValue(serverCache, "url"); value != nil && value.Kind == yaml.ScalarNode {
			expanded := os.Expand(value.Value, os.Getenv)
			if cacheURLHasCredentials(expanded) {
				setMappingNode(secretCache, "url", cloneConfigNode(value))
				removeMappingKey(serverCache, "url")
			}
		}
		if len(secretCache.Content) > 0 {
			setMappingNode(secret, "cache", secretCache)
		}
		if len(serverCache.Content) == 0 {
			removeMappingKey(server, "cache")
		}
	}
	return server, secret
}

func writeResetConfigFile(path string, data []byte) error {
	target, err := configFileWriteTarget(path)
	if err != nil {
		return err
	}
	directory := filepath.Dir(target)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".reset-config-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, target); err != nil {
		return err
	}
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func configFileWriteTarget(path string) (string, error) {
	current, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for range 40 {
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return current, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			if !info.Mode().IsRegular() {
				return "", fmt.Errorf("configuration path %q is not a regular file", path)
			}
			return current, nil
		}
		target, err := os.Readlink(current)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		current = filepath.Clean(target)
	}
	return "", fmt.Errorf("configuration symlink loop at %q", path)
}
