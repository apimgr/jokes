package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ClientReset       = true
	ClientResetCutoff = "202612311951"
	ClientResetFloor  = ""
	ClientSpecVersion = "202701010244"
)

type clientResetRoots struct {
	config string
	data   string
	cache  string
	logs   string
}

func defaultClientResetRoots() clientResetRoots {
	return clientResetRoots{
		config: clientConfigDir(),
		data:   clientDataDir(),
		cache:  clientCacheDir(),
		logs:   clientLogDir(),
	}
}

func runClientReset(now time.Time) (bool, bool, string, error) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return false, false, "", errors.New("client home directory is unavailable")
	}
	if runtime.GOOS == "windows" && (strings.TrimSpace(os.Getenv("APPDATA")) == "" || strings.TrimSpace(os.Getenv("LOCALAPPDATA")) == "") {
		return false, false, "", errors.New("windows client configuration directories are unavailable")
	}
	return resetClientState(defaultClientResetRoots(), now.UTC())
}

func resetClientState(roots clientResetRoots, now time.Time) (bool, bool, string, error) {
	marker := filepath.Join(roots.config, "cli.yml")
	version, found, err := readClientSpecVersion(marker)
	if err != nil {
		return false, false, "", err
	}
	effective, err := effectiveClientSpecVersionAt(now)
	if err != nil {
		return false, false, "", err
	}
	if !found {
		stored, err := clientHasStoredFiles(roots)
		if err != nil {
			return false, false, "", err
		}
		if !stored {
			return false, true, "", nil
		}
	}
	if found && !clientVersionIsStale(version, effective) {
		return false, false, version, nil
	}
	if !ClientReset && ClientResetFloor == "" {
		return false, false, version, nil
	}
	for _, target := range []struct {
		path     string
		preserve map[string]struct{}
	}{
		{path: roots.config, preserve: clientNameSet("ssl", "tor", "i2p", "cli.yml")},
		{path: roots.data, preserve: clientNameSet("ssl", "tor", "i2p")},
		{path: roots.cache, preserve: clientNameSet("ssl", "tor", "i2p")},
		{path: roots.logs, preserve: clientNameSet("ssl", "tor", "i2p", "cli.log", "audit")},
	} {
		if err := wipeClientDirectory(target.path, target.preserve); err != nil {
			return false, false, version, err
		}
	}
	if err := removeClientPath(marker); err != nil {
		return false, false, version, fmt.Errorf("remove client specification record last: %w", err)
	}
	return true, false, version, nil
}

func effectiveClientSpecVersionAt(now time.Time) (string, error) {
	current, err := time.Parse("200601021504", ClientSpecVersion)
	if err != nil {
		return "", fmt.Errorf("parse client specification version: %w", err)
	}
	result := current
	if ClientReset {
		cutoff, parseErr := time.Parse("200601021504", ClientResetCutoff)
		if parseErr != nil {
			return "", fmt.Errorf("parse client reset cutoff: %w", parseErr)
		}
		if !cutoff.After(now) && cutoff.After(result) {
			result = cutoff
		}
	}
	if ClientResetFloor != "" {
		floor, parseErr := time.Parse("200601021504", ClientResetFloor)
		if parseErr != nil {
			return "", fmt.Errorf("parse client reset floor: %w", parseErr)
		}
		if floor.After(result) {
			result = floor
		}
	}
	return result.Format("200601021504"), nil
}

func readClientSpecVersion(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read client specification record: %w", err)
	}
	var document struct {
		App struct {
			SpecVersion string `yaml:"spec_version"`
		} `yaml:"app"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return "", false, fmt.Errorf("parse client specification record: %w", err)
	}
	if strings.TrimSpace(document.App.SpecVersion) == "" {
		return "", false, nil
	}
	return strings.TrimSpace(document.App.SpecVersion), true, nil
}

func clientVersionIsStale(version, cutoff string) bool {
	stored, storedErr := time.Parse("200601021504", version)
	required, requiredErr := time.Parse("200601021504", cutoff)
	return storedErr != nil || requiredErr != nil || stored.Before(required)
}

func clientHasStoredFiles(roots clientResetRoots) (bool, error) {
	for _, item := range []struct {
		path     string
		preserve map[string]struct{}
	}{
		{path: roots.data, preserve: clientNameSet("ssl", "tor", "i2p")},
		{path: roots.cache, preserve: clientNameSet("ssl", "tor", "i2p")},
		{path: roots.logs, preserve: clientNameSet("ssl", "tor", "i2p", "cli.log", "audit")},
	} {
		entries, err := os.ReadDir(item.path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect client state directory %s: %w", item.path, err)
		}
		for _, entry := range entries {
			if _, kept := item.preserve[entry.Name()]; !kept {
				return true, nil
			}
		}
	}
	return false, nil
}

func wipeClientDirectory(path string, preserve map[string]struct{}) error {
	entries, err := os.ReadDir(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read client reset directory %s: %w", path, err)
	}
	for _, entry := range entries {
		if _, kept := preserve[entry.Name()]; kept {
			continue
		}
		if err := removeClientPath(filepath.Join(path, entry.Name())); err != nil {
			return fmt.Errorf("remove client reset entry %s: %w", filepath.Join(path, entry.Name()), err)
		}
	}
	return nil
}

func removeClientPath(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

func clientNameSet(names ...string) map[string]struct{} {
	result := make(map[string]struct{}, len(names))
	for _, name := range names {
		result[name] = struct{}{}
	}
	return result
}
