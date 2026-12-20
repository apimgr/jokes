//go:build windows

package diskusage

import (
	"fmt"
	"path/filepath"
	"strings"
)

func filesystemIdentity(path string) (string, error) {
	volume := filepath.VolumeName(path)
	if volume == "" {
		return "", fmt.Errorf("filesystem volume is unavailable for %q", path)
	}
	return "volume:" + strings.ToLower(volume), nil
}
