package diskusage

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/apimgr/jokes/src/backup"
)

// Volume reports capacity for one filesystem, identified by the first configured path on it.
type Volume struct {
	Path        string
	TotalBytes  int64
	FreeBytes   int64
	UsedPercent float64
}

// Measure returns one usage record for each distinct filesystem in paths.
// Paths that do not exist are measured using their nearest existing parent.
func Measure(paths []string) ([]Volume, error) {
	volumes := make([]Volume, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, configuredPath := range paths {
		path := strings.TrimSpace(configuredPath)
		if path == "" {
			continue
		}
		probePath, err := existingParent(path)
		if err != nil {
			return nil, fmt.Errorf("resolve disk path %q: %w", path, err)
		}
		identity, err := filesystemIdentity(probePath)
		if err != nil {
			return nil, fmt.Errorf("identify disk volume for %q: %w", path, err)
		}
		if _, ok := seen[identity]; ok {
			continue
		}
		seen[identity] = struct{}{}
		total, err := backup.VolumeCapacity(probePath)
		if err != nil {
			return nil, fmt.Errorf("read disk capacity for %q: %w", path, err)
		}
		free, err := backup.VolumeAvailable(probePath)
		if err != nil {
			return nil, fmt.Errorf("read disk free space for %q: %w", path, err)
		}
		if total <= 0 || free < 0 {
			return nil, fmt.Errorf("invalid disk usage values for %q", path)
		}
		used := 100 * (1 - float64(free)/float64(total))
		if used < 0 {
			used = 0
		} else if used > 100 {
			used = 100
		}
		volumes = append(volumes, Volume{Path: path, TotalBytes: total, FreeBytes: free, UsedPercent: used})
	}
	sort.SliceStable(volumes, func(i, j int) bool { return volumes[i].Path < volumes[j].Path })
	return volumes, nil
}

func existingParent(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for current := filepath.Clean(abs); ; current = filepath.Dir(current) {
		info, err := os.Stat(current)
		if err == nil {
			if info.IsDir() {
				return current, nil
			}
			return filepath.Dir(current), nil
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
	}
}
