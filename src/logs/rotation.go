package logs

import (
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/config"
)

var rotationMu sync.Mutex

// RotateConfigured applies the configured policy to each enabled built-in log.
func RotateConfigured(logDir string, cfg config.LogsConfig, now time.Time) error {
	rotationMu.Lock()
	defer rotationMu.Unlock()
	var failures []error
	for _, kind := range []string{"access", "server", "error", "security", "debug"} {
		policy := cfg.Effective(kind)
		if policy.Enabled != nil && !*policy.Enabled {
			continue
		}
		name := policy.Filename
		if name == "" {
			name = kind + ".log"
		}
		if filepath.Base(name) != name || name == "." || name == ".." {
			failures = append(failures, fmt.Errorf("invalid %s log filename %q", kind, name))
			continue
		}
		if _, err := rotateLog(filepath.Join(logDir, name), policy, now); err != nil {
			failures = append(failures, fmt.Errorf("rotate %s log: %w", kind, err))
		}
	}
	return errors.Join(failures...)
}

// ShouldRotate reports whether a regular log file matches its configured trigger.
func ShouldRotate(path string, policy config.LogKindConfig, now time.Time) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("log path is not a regular file")
	}
	return shouldRotate(info, policy.Rotate, now.UTC())
}

// RotateLog rotates one log file using a resolved per-kind policy.
func RotateLog(path string, policy config.LogKindConfig, now time.Time) (bool, error) {
	rotationMu.Lock()
	defer rotationMu.Unlock()
	return rotateLog(path, policy, now)
}

func rotateLog(path string, policy config.LogKindConfig, now time.Time) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("log path is not a regular file")
	}
	trigger, err := shouldRotate(info, policy.Rotate, now)
	if err != nil || !trigger {
		return false, err
	}
	archive, err := nextArchivePath(path, now.UTC())
	if err != nil {
		return false, err
	}
	mode := logFileMode(policy)
	if policy.GroupRestricted {
		if err := os.Chmod(path, mode); err != nil {
			return false, err
		}
	}
	if err := os.Rename(path, archive); err != nil {
		return false, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, mode)
	if err != nil {
		_ = os.Rename(archive, path)
		return false, err
	}
	if err = file.Close(); err != nil {
		return false, err
	}
	if policy.Compress {
		if _, err := compressArchive(archive, mode); err != nil {
			return true, err
		}
	}
	if err := applyRetention(path, policy.Keep, now.UTC()); err != nil {
		return true, err
	}
	return true, nil
}

func shouldRotate(info os.FileInfo, expression string, now time.Time) (bool, error) {
	parts := strings.Split(expression, ",")
	if len(parts) == 0 || strings.TrimSpace(expression) == "" {
		return false, fmt.Errorf("empty rotation policy")
	}
	for _, raw := range parts {
		part := strings.ToLower(strings.TrimSpace(raw))
		if part == "never" {
			continue
		}
		if threshold, ok, err := parseSize(part); ok || err != nil {
			if err != nil {
				return false, err
			}
			if info.Size() >= threshold {
				return true, nil
			}
			continue
		}
		period, ok := periodStart(part, now.UTC())
		if !ok {
			return false, fmt.Errorf("unsupported rotation period %q", raw)
		}
		if info.ModTime().Before(period) {
			return true, nil
		}
	}
	return false, nil
}

func parseSize(value string) (int64, bool, error) {
	unit := int64(0)
	switch {
	case strings.HasSuffix(value, "mb"):
		unit = 1024 * 1024
		value = strings.TrimSuffix(value, "mb")
	case strings.HasSuffix(value, "gb"):
		unit = 1024 * 1024 * 1024
		value = strings.TrimSuffix(value, "gb")
	default:
		return 0, false, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n <= 0 || n > (1<<63-1)/unit {
		return 0, true, fmt.Errorf("invalid rotation size")
	}
	return n * unit, true, nil
}

func periodStart(period string, now time.Time) (time.Time, bool) {
	y, m, d := now.Date()
	switch period {
	case "daily":
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), true
	case "weekly":
		midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
		return midnight.AddDate(0, 0, -int(midnight.Weekday())), true
	case "monthly":
		return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC), true
	case "yearly", "annual":
		return time.Date(y, time.January, 1, 0, 0, 0, 0, time.UTC), true
	default:
		return time.Time{}, false
	}
}

func nextArchivePath(path string, now time.Time) (string, error) {
	base := path + "." + now.Format("2006-01-02")
	for i := 0; i < 1000; i++ {
		candidate := base
		if i > 0 {
			candidate += "." + now.Format("150405") + fmt.Sprintf(".%d", i)
		}
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("could not choose unique archive name")
}

func compressArchive(path string, mode os.FileMode) (string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", err
	}
	target := path + ".gz"
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		_ = source.Close()
		return "", err
	}
	zipper := gzip.NewWriter(output)
	_, copyErr := io.Copy(zipper, source)
	closeZipErr := zipper.Close()
	closeOutErr := output.Close()
	closeInErr := source.Close()
	if err := errors.Join(copyErr, closeZipErr, closeOutErr, closeInErr); err != nil {
		_ = os.Remove(target)
		return "", err
	}
	if err := os.Remove(path); err != nil {
		_ = os.Remove(target)
		return "", err
	}
	return target, nil
}

func applyRetention(currentPath, retention string, now time.Time) error {
	retention = strings.ToLower(strings.TrimSpace(retention))
	if retention == "" {
		retention = "none"
	}
	if retention == "forever" {
		return nil
	}
	dir, base := filepath.Dir(currentPath), filepath.Base(currentPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type archiveEntry struct {
		path string
		info os.FileInfo
	}
	var archives []archiveEntry
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, base+".") || name == base+".gz" {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			archives = append(archives, archiveEntry{filepath.Join(dir, name), info})
		}
	}
	sort.Slice(archives, func(i, j int) bool { return archives[i].info.ModTime().After(archives[j].info.ModTime()) })
	if retention == "none" {
		for _, archive := range archives {
			if err := os.Remove(archive.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}
	if n, err := strconv.Atoi(retention); err == nil {
		if n < 0 {
			return fmt.Errorf("invalid retention count")
		}
		for i := n; i < len(archives); i++ {
			if err := os.Remove(archives[i].path); err != nil {
				return err
			}
		}
		return nil
	}
	if strings.HasPrefix(retention, "weekly:") || strings.HasPrefix(retention, "monthly:") {
		parts := strings.SplitN(retention, ":", 2)
		count, err := strconv.Atoi(parts[1])
		if err != nil || count < 0 {
			return fmt.Errorf("invalid retention policy %q", retention)
		}
		seen := make(map[string]bool)
		keptBuckets := make(map[string]bool)
		for _, archive := range archives {
			bucket := archive.info.ModTime().UTC().Format("2006-01")
			if parts[0] == "weekly" {
				year, week := archive.info.ModTime().UTC().ISOWeek()
				bucket = fmt.Sprintf("%04d-W%02d", year, week)
			}
			if !seen[bucket] {
				seen[bucket] = true
				if len(keptBuckets) < count {
					keptBuckets[bucket] = true
				}
			}
			if !keptBuckets[bucket] {
				if err := os.Remove(archive.path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	cutoff, err := retentionCutoff(now.UTC(), retention)
	if err != nil {
		return err
	}
	for _, archive := range archives {
		if archive.info.ModTime().Before(cutoff) {
			if err := os.Remove(archive.path); err != nil {
				return err
			}
		}
	}
	return nil
}

func retentionCutoff(now time.Time, value string) (time.Time, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) < 2 {
		return time.Time{}, fmt.Errorf("invalid retention policy %q", value)
	}
	n, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || n < 0 {
		return time.Time{}, fmt.Errorf("invalid retention policy %q", value)
	}
	if value[len(value)-1] == 'm' {
		year, month, day := now.Date()
		monthStart := time.Date(year, month, 1, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location()).AddDate(0, -n, 0)
		lastDay := time.Date(monthStart.Year(), monthStart.Month()+1, 0, 0, 0, 0, 0, now.Location()).Day()
		if day > lastDay {
			day = lastDay
		}
		return time.Date(monthStart.Year(), monthStart.Month(), day, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location()), nil
	}
	duration, err := retentionDuration(value)
	if err != nil {
		return time.Time{}, err
	}
	return now.Add(-duration), nil
}

func retentionDuration(value string) (time.Duration, error) {
	if len(value) < 2 {
		return 0, fmt.Errorf("invalid retention policy %q", value)
	}
	n, err := strconv.ParseInt(value[:len(value)-1], 10, 32)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid retention policy %q", value)
	}
	switch value[len(value)-1] {
	case 'd':
		return time.Duration(n) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(n) * 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("invalid retention policy %q", value)
	}
}
