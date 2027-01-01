package main

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"

	"github.com/apimgr/jokes/src/common/boolparse"
	"gopkg.in/yaml.v3"
)

type clientBool bool

func (value *clientBool) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return errors.New("CLI boolean setting must be a scalar")
	}
	parsed, err := boolparse.Parse(node.Value, false)
	if err != nil {
		return err
	}
	*value = clientBool(parsed)
	return nil
}

type clientConfig struct {
	App struct {
		SpecVersion string `yaml:"spec_version,omitempty"`
	} `yaml:"app,omitempty"`
	Server struct {
		Primary    string `yaml:"url"`
		APIVersion string `yaml:"api_version"`
		Timeout    string `yaml:"timeout"`
		Retry      int    `yaml:"retry"`
		RetryDelay string `yaml:"retry_delay"`
	} `yaml:"server"`
	Auth struct {
		Token     string `yaml:"token"`
		TokenFile string `yaml:"token_file"`
	} `yaml:"auth"`
	Output struct {
		Format  string `yaml:"format"`
		Quiet   bool   `yaml:"quiet"`
		Verbose bool   `yaml:"verbose"`
	} `yaml:"output"`
	Terminal struct {
		Color string      `yaml:"color"`
		Emoji *clientBool `yaml:"emoji,omitempty"`
		Pager string      `yaml:"pager"`
	} `yaml:"terminal"`
	TUI struct {
		Enabled bool   `yaml:"enabled"`
		Theme   string `yaml:"theme"`
		Mouse   bool   `yaml:"mouse"`
		Unicode bool   `yaml:"unicode"`
	} `yaml:"tui"`
	Logging struct {
		Level     string `yaml:"level"`
		File      string `yaml:"file"`
		Rotate    string `yaml:"rotate"`
		Retention string `yaml:"retention"`
	} `yaml:"logging"`
	Cache struct {
		ResponseExpiry string `yaml:"response_expiry"`
		MaxSize        string `yaml:"max_size"`
	} `yaml:"cache"`
	Debug   bool `yaml:"debug"`
	Display struct {
		Mode string `yaml:"mode"`
	} `yaml:"display"`
	Update struct {
		Auto bool `yaml:"auto"`
	} `yaml:"update"`
	Defaults struct {
		Lang      string `yaml:"lang"`
		Category  string `yaml:"category"`
		LimitTo   string `yaml:"limit_to"`
		Exclude   string `yaml:"exclude"`
		FirstName string `yaml:"first_name"`
		LastName  string `yaml:"last_name"`
		Search    string `yaml:"search"`
		ID        string `yaml:"id"`
		Count     int    `yaml:"count"`
		Limit     int    `yaml:"limit"`
		Page      int    `yaml:"page"`
		Output    string `yaml:"output,omitempty"`
		Public    string `yaml:"public,omitempty"`
		Expire    string `yaml:"expire,omitempty"`
		Syntax    string `yaml:"syntax,omitempty"`
	} `yaml:"defaults"`
}

func defaultClientConfig() clientConfig {
	var cfg clientConfig
	cfg.Server.APIVersion = "v1"
	cfg.Server.Timeout = "30s"
	cfg.Server.Retry = 3
	cfg.Server.RetryDelay = "1s"
	cfg.Output.Format = "table"
	cfg.Terminal.Color = "auto"
	cfg.Terminal.Pager = "auto"
	cfg.TUI.Enabled = true
	cfg.TUI.Theme = "dark"
	cfg.TUI.Mouse = true
	cfg.TUI.Unicode = true
	cfg.Logging.Level = "warn"
	cfg.Logging.File = clientLogFile()
	cfg.Logging.Rotate = "weekly,50MB"
	cfg.Logging.Retention = "none"
	cfg.Cache.ResponseExpiry = "5m"
	cfg.Cache.MaxSize = "100MB"
	cfg.Display.Mode = "auto"
	cfg.Defaults.Lang = "auto"
	cfg.Defaults.Count = 1
	cfg.Defaults.Limit = 20
	cfg.Defaults.Page = 1
	return cfg
}

func clientConfigDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("APPDATA"), "apimgr", "jokes")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "apimgr", "jokes")
}

func resolveClientTokenFile(path string) string {
	if path == "" {
		return ""
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(clientConfigDir(), path)
}

func clientDataDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "apimgr", "jokes", "data")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "apimgr", "jokes")
}

func clientCacheDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "apimgr", "jokes", "cache")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "apimgr", "jokes")
}

func clientLogDir() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "apimgr", "jokes", "log")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "log", "apimgr", "jokes")
}

func clientLogFile() string { return filepath.Join(clientLogDir(), "cli.log") }

func ensureClientDirs() error {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return errors.New(clientT("error.home_unavailable"))
	}
	if runtime.GOOS == "windows" && (strings.TrimSpace(os.Getenv("APPDATA")) == "" || strings.TrimSpace(os.Getenv("LOCALAPPDATA")) == "") {
		return errors.New(clientT("error.windows_dirs"))
	}
	for _, dir := range []string{clientConfigDir(), clientDataDir(), clientCacheDir(), clientLogDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create CLI directory %s: %w", dir, err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(dir, 0o700); err != nil {
				return fmt.Errorf("secure CLI directory %s: %w", dir, err)
			}
		}
	}
	return nil
}

func resolveClientConfigPath(argument string) (string, error) {
	if strings.TrimSpace(argument) == "" {
		return filepath.Join(clientConfigDir(), "cli.yml"), nil
	}
	argument = strings.TrimSpace(argument)
	if strings.HasPrefix(argument, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		argument = filepath.Join(home, argument[2:])
	}
	if !filepath.IsAbs(argument) {
		argument = filepath.Join(clientConfigDir(), argument)
	}
	ext := filepath.Ext(argument)
	if ext == ".yml" || ext == ".yaml" {
		return filepath.Clean(argument), nil
	}
	if ext != "" {
		return filepath.Clean(argument), nil
	}
	base := argument
	if _, err := os.Stat(base + ".yml"); err == nil {
		return base + ".yml", nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect CLI config: %w", err)
	}
	if _, err := os.Stat(base + ".yaml"); err == nil {
		return base + ".yaml", nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("inspect CLI config: %w", err)
	}
	return base + ".yml", nil
}

func loadClientConfig(path string) (clientConfig, error) {
	cfg := defaultClientConfig()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, saveClientConfig(path, cfg)
	}
	if err != nil {
		return cfg, fmt.Errorf("read CLI config: %w", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return cfg, fmt.Errorf("parse CLI config: %w", err)
	}
	if filterClientConfigNode(&document, reflect.TypeOf(cfg)) {
		writeClientConfigCleanup(path, data, &document)
	}
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		return cfg, fmt.Errorf("normalize CLI config: %w", err)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(filtered)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("parse CLI config: %w", err)
	}
	defaults := defaultClientConfig()
	if cfg.Server.APIVersion == "" {
		cfg.Server.APIVersion = defaults.Server.APIVersion
	}
	if cfg.Server.Timeout == "" {
		cfg.Server.Timeout = defaults.Server.Timeout
	}
	if cfg.Server.Retry <= 0 {
		cfg.Server.Retry = defaults.Server.Retry
	}
	if cfg.Server.RetryDelay == "" {
		cfg.Server.RetryDelay = defaults.Server.RetryDelay
	}
	if cfg.Output.Format == "" {
		cfg.Output.Format = defaults.Output.Format
	}
	if cfg.Terminal.Color == "" {
		cfg.Terminal.Color = defaults.Terminal.Color
	}
	if cfg.Terminal.Pager == "" {
		cfg.Terminal.Pager = defaults.Terminal.Pager
	}
	if cfg.Logging.Level == "" {
		cfg.Logging.Level = defaults.Logging.Level
	}
	if cfg.Logging.File == "" {
		cfg.Logging.File = defaults.Logging.File
	}
	if cfg.Logging.Rotate == "" {
		cfg.Logging.Rotate = defaults.Logging.Rotate
	}
	if cfg.Logging.Retention == "" {
		cfg.Logging.Retention = defaults.Logging.Retention
	}
	if cfg.Cache.ResponseExpiry == "" {
		cfg.Cache.ResponseExpiry = defaults.Cache.ResponseExpiry
	}
	if cfg.Cache.MaxSize == "" {
		cfg.Cache.MaxSize = defaults.Cache.MaxSize
	}
	if cfg.Display.Mode == "" {
		cfg.Display.Mode = defaults.Display.Mode
	}
	if cfg.Defaults.Lang == "" {
		cfg.Defaults.Lang = defaults.Defaults.Lang
	}
	if cfg.Defaults.Count <= 0 {
		cfg.Defaults.Count = defaults.Defaults.Count
	}
	if cfg.Defaults.Limit <= 0 {
		cfg.Defaults.Limit = defaults.Defaults.Limit
	}
	if cfg.Defaults.Page <= 0 {
		cfg.Defaults.Page = defaults.Defaults.Page
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o600); err != nil {
			return cfg, fmt.Errorf("secure CLI config: %w", err)
		}
	}
	return cfg, nil
}

func filterClientConfigNode(node *yaml.Node, valueType reflect.Type) bool {
	if node == nil || valueType == nil {
		return false
	}
	if valueType.Kind() == reflect.Pointer {
		valueType = valueType.Elem()
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		return filterClientConfigNode(node.Content[0], valueType)
	}
	if valueType.Kind() != reflect.Struct || node.Kind != yaml.MappingNode {
		return false
	}
	fields := make(map[string]reflect.Type, valueType.NumField())
	for index := 0; index < valueType.NumField(); index++ {
		field := valueType.Field(index)
		name := strings.Split(field.Tag.Get("yaml"), ",")[0]
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		if name != "-" {
			fields[name] = field.Type
		}
	}
	filtered := make([]*yaml.Node, 0, len(node.Content))
	changed := false
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		fieldType, exists := fields[key.Value]
		if !exists {
			changed = true
			continue
		}
		if filterClientConfigNode(value, fieldType) {
			changed = true
		}
		filtered = append(filtered, key, value)
	}
	if changed {
		node.Content = filtered
	}
	return changed
}

func writeClientConfigCleanup(path string, original []byte, document *yaml.Node) {
	backup := path + ".bak"
	if err := writeClientConfigBackup(backup, original); err != nil {
		return
	}
	data, err := yaml.Marshal(document)
	if err != nil {
		return
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".cli-config-*.tmp")
	if err != nil {
		return
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return
	}
	if err := temporary.Close(); err != nil {
		return
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o600)
	}
}

func writeClientConfigBackup(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".cli-config-backup-*.tmp")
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
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(path, 0o600)
	}
	return nil
}

func saveClientConfig(path string, cfg clientConfig) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode CLI config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create CLI config directory: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cli-config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary CLI config: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secure temporary CLI config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write CLI config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync CLI config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close CLI config: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("publish CLI config: %w", err)
	}
	return nil
}

func validServerURL(value string) bool {
	parsed, err := urlParseServer(value)
	return err == nil && parsed != nil
}

func validAPIVersion(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func urlParseServer(value string) (*url.URL, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(value), "/"))
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" || base.User != nil {
		return nil, errors.New(clientT("error.url_must_be_absolute"))
	}
	if base.Scheme != "https" && base.Hostname() != "localhost" && base.Hostname() != "127.0.0.1" && base.Hostname() != "::1" {
		return nil, errors.New(clientT("error.https_required"))
	}
	return base, nil
}
