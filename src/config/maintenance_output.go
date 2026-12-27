package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaintenanceConfigReport formats the effective configuration with its supplying layer.
func MaintenanceConfigReport(configuration *ServerConfig, overrides map[string]string) ([]string, error) {
	if configuration == nil {
		return nil, fmt.Errorf("configuration is nil")
	}
	data, err := yaml.Marshal(configuration)
	if err != nil {
		return nil, fmt.Errorf("marshal configuration: %w", err)
	}
	data, err = canonicalizeConfigYAML(data)
	if err != nil {
		return nil, fmt.Errorf("canonicalize configuration: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("read canonical configuration: %w", err)
	}
	if len(document.Content) == 0 {
		return nil, fmt.Errorf("canonical configuration is empty")
	}
	entries := make([]maintenanceConfigEntry, 0, 256)
	flattenMaintenanceConfig(document.Content[0], nil, &entries)
	sources, err := maintenanceConfigSources(&document)
	if err != nil {
		return nil, err
	}
	lines := make([]string, 0, len(entries)+1)
	for _, entry := range entries {
		key := strings.Join(entry.path, ".")
		value := maintenanceConfigValue(entry.path, entry.node)
		source := sources[key]
		if override := overrides[key]; override != "" {
			source = override
		}
		if source == "" {
			source = "default"
		}
		lines = append(lines, fmt.Sprintf("%s = %s (source: %s)", key, value, source))
	}
	for key := range overrides {
		if !strings.HasPrefix(key, "environment.") {
			continue
		}
		name := strings.TrimPrefix(key, "environment.")
		value, err := yaml.Marshal(os.Getenv(name))
		if err != nil {
			return nil, fmt.Errorf("format environment value %s: %w", name, err)
		}
		lines = append(lines, fmt.Sprintf("%s = %s (source: environment)", key, strings.TrimSpace(string(value))))
	}
	enabled := "false"
	if configuration.Server.Backup.EncryptionEnabled() {
		enabled = "true"
	}
	source := "derived"
	if override := overrides["backup.encryption.enabled"]; override != "" {
		source = override
	}
	lines = append(lines, "backup.encryption.enabled = "+enabled+" (source: "+source+")")
	sort.Strings(lines)
	return lines, nil
}

type maintenanceConfigEntry struct {
	path []string
	node *yaml.Node
}

func appendPath(prefix []string, key string) []string {
	path := make([]string, len(prefix)+1)
	copy(path, prefix)
	path[len(prefix)] = key
	return path
}

func flattenMaintenanceConfig(node *yaml.Node, prefix []string, entries *[]maintenanceConfigEntry) {
	if node == nil {
		return
	}
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			flattenMaintenanceConfig(child, prefix, entries)
		}
		return
	}
	if node.Kind == yaml.MappingNode && len(node.Content) > 0 {
		for index := 0; index+1 < len(node.Content); index += 2 {
			flattenMaintenanceConfig(node.Content[index+1], appendPath(prefix, node.Content[index].Value), entries)
		}
		return
	}
	if len(prefix) == 0 {
		return
	}
	*entries = append(*entries, maintenanceConfigEntry{path: append([]string(nil), prefix...), node: node})
}

func maintenanceConfigSources(effective *yaml.Node) (map[string]string, error) {
	configPath := getConfigPath()
	configPaths, err := readOnlyConfigPaths(configPath)
	if err != nil {
		return nil, fmt.Errorf("resolve configuration sources: %w", err)
	}
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	sources := make(map[string]string)
	for _, source := range configPaths {
		data, readErr := readConfigFile(source)
		if readErr != nil {
			continue
		}
		canonical, canonicalErr := canonicalizeConfigYAML(data)
		if canonicalErr != nil {
			continue
		}
		var document yaml.Node
		if yaml.Unmarshal(canonical, &document) != nil || len(document.Content) == 0 {
			continue
		}
		isSecretFile := filepath.Clean(source) == filepath.Clean(secretPath)
		backupUsable := isSecretFile || maintenanceBackupSourceUsable(&document)
		var entries []maintenanceConfigEntry
		flattenMaintenanceConfig(document.Content[0], nil, &entries)
		for _, entry := range entries {
			key := strings.Join(entry.path, ".")
			if strings.HasPrefix(key, "backup.") && !backupUsable {
				continue
			}
			current := configNodeAt(effective, entry.path...)
			if current == nil || !configNodeHasUsableValue(entry.node) {
				continue
			}
			if isSecretFile && !isCredentialSecretPath(entry.path, entry.node) {
				continue
			}
			if !isSecretFile && !maintenanceNodesEqual(entry.node, current) {
				continue
			}
			switch {
			case isSecretFile:
				sources[key] = "secrets.yml"
			case filepath.Clean(source) == filepath.Clean(configPath):
				sources[key] = "file (" + filepath.Base(source) + ")"
			default:
				sources[key] = "drop-in (" + filepath.Base(source) + ")"
			}
		}
	}
	return sources, nil
}

func maintenanceBackupSourceUsable(document *yaml.Node) bool {
	if document == nil || len(document.Content) == 0 {
		return true
	}
	backup := mappingValue(document.Content[0], "backup")
	if backup == nil {
		return true
	}
	var settings BackupConfig
	return backup.Decode(&settings) == nil
}

func readOnlyConfigPaths(configPath string) ([]string, error) {
	configDir := filepath.Dir(configPath)
	currentDropIn := filepath.Join(configDir, configDropInDirectory)
	legacyDropIn := filepath.Join(configDir, legacyConfigDropInDirectory)
	dropIn := currentDropIn
	if _, err := os.Lstat(currentDropIn); os.IsNotExist(err) {
		if _, legacyErr := os.Lstat(legacyDropIn); legacyErr == nil {
			dropIn = legacyDropIn
			warnDropInLayout(configDir, "configuration directory is read-only; reading yaml.d as server.d")
		} else if legacyErr != nil && !os.IsNotExist(legacyErr) {
			return nil, legacyErr
		}
	} else if err != nil {
		return nil, err
	} else if _, legacyErr := os.Lstat(legacyDropIn); legacyErr == nil {
		warnDropInLayout(configDir, "both server.d and yaml.d exist; using server.d")
	}

	if info, err := os.Stat(dropIn); err == nil {
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			return nil, &PrivateConfigError{Path: dropIn, Err: fmt.Errorf("drop-in directory must have mode 0700")}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if err := checkReadOnlyConfigFile(configPath, false); err != nil {
		return nil, err
	}
	files, err := configYAMLDropInPaths(dropIn)
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		if err := checkReadOnlyConfigFile(path, true); err != nil {
			return nil, err
		}
	}
	secretPath := filepath.Join(configDir, "secrets.yml")
	if err := checkReadOnlyConfigFile(secretPath, false); err != nil {
		return nil, err
	}
	result := append([]string{configPath}, files...)
	return append(result, secretPath), nil
}

func checkReadOnlyConfigFile(path string, allowSymlink bool) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if !allowSymlink {
			return &PrivateConfigError{Path: path, Err: fmt.Errorf("configuration file must not be a symlink")}
		}
		info, err = os.Stat(path)
		if err != nil {
			return &PrivateConfigError{Path: path, Err: err}
		}
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return &PrivateConfigError{Path: path, Err: fmt.Errorf("configuration file must be a regular file with mode 0600")}
	}
	return nil
}

func maintenanceNodesEqual(left, right *yaml.Node) bool {
	leftData, leftErr := yaml.Marshal(left)
	rightData, rightErr := yaml.Marshal(right)
	return leftErr == nil && rightErr == nil && strings.TrimSpace(string(leftData)) == strings.TrimSpace(string(rightData))
}

func maintenanceConfigValue(path []string, node *yaml.Node) string {
	if isCredentialSecretPath(path, node) {
		if (strings.Join(path, ".") == "db.url" || strings.Join(path, ".") == "cache.url") && node.Kind == yaml.ScalarNode {
			return redactMaintenanceURL(node.Value)
		}
		return "********"
	}
	copyNode := *node
	if copyNode.Kind == yaml.SequenceNode || copyNode.Kind == yaml.MappingNode {
		copyNode.Style |= yaml.FlowStyle
	}
	data, err := yaml.Marshal(&copyNode)
	if err != nil {
		return "[unavailable]"
	}
	return strings.TrimSpace(string(data))
}

func redactMaintenanceURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" {
		return "[redacted]"
	}
	if parsed.User != nil {
		username := parsed.User.Username()
		parsed.User = url.UserPassword(username, "********")
	}
	query := parsed.Query()
	for key := range query {
		lower := strings.ToLower(key)
		if strings.Contains(lower, "token") || strings.Contains(lower, "password") || strings.Contains(lower, "secret") || lower == "auth" || lower == "authorization" {
			query[key] = []string{"********"}
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
