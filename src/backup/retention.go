package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RetentionPolicy describes how many full backups to keep in each calendar
// category. Incremental archives are intentionally outside this policy.
type RetentionPolicy struct {
	MaxBackups   int
	KeepWeekly   int
	KeepMonthly  int
	KeepYearly   int
	MaxTotalSize string
}

// RetentionOptions identifies the application's backup files and protects
// full archives that are still required by a retained incremental.
type RetentionOptions struct {
	Directory            string
	ProjectName          string
	Policy               RetentionPolicy
	ProtectedBaseBackups []string
	VolumeCapacityBytes  int64
}

// DeletedBackup describes a file removed by ApplyRetention.
type DeletedBackup struct {
	Name   string
	Size   int64
	Reason string
}

// RetentionResult summarizes the full archives remaining after cleanup.
type RetentionResult struct {
	Deleted       []DeletedBackup
	Retained      int
	TotalBytes    int64
	MaxTotalBytes int64
}

type retentionCandidate struct {
	name string
	path string
	size int64
	date time.Time
}

// ApplyRetention applies calendar-count retention and then the optional hard
// size cap. It only considers regular full-backup files whose names start with
// {project_name}_backup_ and end in .tar.gz or .tar.gz.enc. It never follows
// symlinks or removes incremental archives.
func ApplyRetention(options RetentionOptions) (RetentionResult, error) {
	var result RetentionResult
	directory := strings.TrimSpace(options.Directory)
	projectName := strings.TrimSpace(options.ProjectName)
	if directory == "" || projectName == "" || projectName == "." || projectName == ".." ||
		filepath.Base(projectName) != projectName || strings.ContainsAny(projectName, `/\`) {
		return result, errors.New("backup retention requires a directory and safe project name")
	}
	policy := options.Policy
	if policy.MaxBackups <= 0 {
		policy.MaxBackups = 1
	}
	if policy.KeepWeekly < 0 {
		policy.KeepWeekly = 0
	}
	if policy.KeepMonthly < 0 {
		policy.KeepMonthly = 0
	}
	if policy.KeepYearly < 0 {
		policy.KeepYearly = 0
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return result, fmt.Errorf("read backup directory: %w", err)
	}
	prefix := projectName + "_backup_"
	candidates := make([]retentionCandidate, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, prefix) || !isFullBackupName(name, prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return result, fmt.Errorf("inspect backup %q: %w", name, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		backupDate := backupDateFromName(name, prefix)
		if backupDate.IsZero() {
			backupDate = info.ModTime()
		}
		candidates = append(candidates, retentionCandidate{
			name: name, path: filepath.Join(directory, name), size: info.Size(), date: backupDate,
		})
	}
	sortRetentionCandidates(candidates)
	if len(candidates) == 0 {
		return result, nil
	}

	protected := make(map[string]struct{}, len(options.ProtectedBaseBackups))
	for _, name := range options.ProtectedBaseBackups {
		if filepath.Base(name) == name {
			protected[name] = struct{}{}
		}
	}
	keep := make(map[string]string, len(candidates))
	categoryByName := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		categoryByName[candidate.name] = retentionCategory(candidate.date)
	}
	markLatestCategory(candidates, keep, "yearly", policy.KeepYearly, categoryByName)
	markLatestCategory(candidates, keep, "monthly", policy.KeepMonthly, categoryByName)
	markLatestCategory(candidates, keep, "weekly", policy.KeepWeekly, categoryByName)
	markLatestCategory(candidates, keep, "daily", policy.MaxBackups, categoryByName)
	for name := range protected {
		for _, candidate := range candidates {
			if candidate.name == name {
				keep[name] = "incremental base"
				break
			}
		}
	}

	maxBytes, enabled, err := retentionSizeLimit(policy.MaxTotalSize, options.VolumeCapacityBytes)
	if err != nil {
		return result, err
	}
	result.MaxTotalBytes = maxBytes
	if enabled {
		result.Deleted, result.TotalBytes, err = deleteUnretainedBackups(candidates, keep, maxBytes)
	} else {
		result.Deleted, result.TotalBytes, err = deleteUnretainedBackups(candidates, keep, 0)
	}
	if err != nil {
		return result, err
	}
	result.Retained = len(candidates) - len(result.Deleted)
	return result, nil
}

func isFullBackupName(name, prefix string) bool {
	if !strings.HasSuffix(name, ".tar.gz") && !strings.HasSuffix(name, ".tar.gz.enc") {
		return false
	}
	return len(strings.TrimSuffix(strings.TrimSuffix(name, ".enc"), ".tar.gz")) > len(prefix)
}

func backupDateFromName(name, prefix string) time.Time {
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".enc"), ".tar.gz")
	stamp := strings.TrimPrefix(base, prefix)
	if len(stamp) >= len("2006-01-02_150405") {
		if parsed, err := time.ParseInLocation("2006-01-02_150405", stamp, time.UTC); err == nil {
			return parsed
		}
	}
	if len(stamp) >= len("2006-01-02") {
		if parsed, err := time.ParseInLocation("2006-01-02", stamp[:len("2006-01-02")], time.UTC); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func sortRetentionCandidates(candidates []retentionCandidate) {
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].date.Equal(candidates[j].date) {
			return candidates[i].name < candidates[j].name
		}
		return candidates[i].date.After(candidates[j].date)
	})
}

func retentionCategory(date time.Time) string {
	if date.Month() == time.January && date.Day() == 1 {
		return "yearly"
	}
	if date.Day() == 1 {
		return "monthly"
	}
	if date.Weekday() == time.Sunday {
		return "weekly"
	}
	return "daily"
}

func markLatestCategory(candidates []retentionCandidate, keep map[string]string, category string, limit int, categoryByName map[string]string) {
	if limit <= 0 {
		return
	}
	kept := 0
	for _, candidate := range candidates {
		if categoryByName[candidate.name] != category {
			continue
		}
		keep[candidate.name] = category
		kept++
		if kept == limit {
			return
		}
	}
}

func deleteUnretainedBackups(candidates []retentionCandidate, keep map[string]string, maxBytes int64) ([]DeletedBackup, int64, error) {
	var total int64
	for _, candidate := range candidates {
		if _, retained := keep[candidate.name]; retained {
			total += candidate.size
		}
	}
	deleted := make([]DeletedBackup, 0)
	for index := len(candidates) - 1; index >= 0; index-- {
		candidate := candidates[index]
		reason := "retention policy"
		_, retained := keep[candidate.name]
		if retained && (maxBytes <= 0 || total <= maxBytes) {
			continue
		}
		if retained {
			if _, protected := keep[candidate.name]; protected && keep[candidate.name] == "incremental base" {
				continue
			}
			reason = "maximum total size"
		}
		info, err := os.Lstat(candidate.path)
		if err != nil {
			return deleted, total, fmt.Errorf("inspect backup before deleting %q: %w", candidate.name, err)
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return deleted, total, fmt.Errorf("backup changed to a non-regular file before deletion: %q", candidate.name)
		}
		if err := os.Remove(candidate.path); err != nil {
			return deleted, total, fmt.Errorf("delete backup %q: %w", candidate.name, err)
		}
		if retained {
			total -= candidate.size
		}
		deleted = append(deleted, DeletedBackup{Name: candidate.name, Size: candidate.size, Reason: reason})
	}
	return deleted, total, nil
}

func retentionSizeLimit(value string, volumeCapacity int64) (int64, bool, error) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" || value == "0" || value == "false" || value == "no" || value == "none" || value == "disable" || value == "disabled" || value == "off" {
		return 0, false, nil
	}
	if strings.HasSuffix(value, "%") {
		percentage, err := strconv.ParseInt(strings.TrimSuffix(value, "%"), 10, 64)
		if err != nil || percentage <= 0 || percentage > 100 {
			return 0, false, fmt.Errorf("invalid backup max_total_size percentage %q", value)
		}
		if volumeCapacity <= 0 {
			return 0, false, errors.New("backup max_total_size percentage requires volume capacity")
		}
		limit := volumeCapacity/100*percentage + volumeCapacity%100*percentage/100
		return limit, true, nil
	}
	bytes, err := parseRetentionBytes(value)
	if err != nil || bytes <= 0 {
		return 0, false, fmt.Errorf("invalid backup max_total_size %q", value)
	}
	return bytes, true, nil
}

func parseRetentionBytes(value string) (int64, error) {
	units := []struct {
		suffix string
		factor int64
	}{
		{"kib", 1 << 10},
		{"kb", 1 << 10},
		{"k", 1 << 10},
		{"mib", 1 << 20},
		{"mb", 1 << 20},
		{"m", 1 << 20},
		{"gib", 1 << 30},
		{"gb", 1 << 30},
		{"g", 1 << 30},
		{"tib", 1 << 40},
		{"tb", 1 << 40},
		{"t", 1 << 40},
		{"b", 1},
	}
	for _, unit := range units {
		if strings.HasSuffix(value, unit.suffix) {
			number, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(value, unit.suffix)), 10, 64)
			if err != nil || number > int64(^uint64(0)>>1)/unit.factor {
				return 0, errors.New("invalid size")
			}
			return number * unit.factor, nil
		}
	}
	return strconv.ParseInt(value, 10, 64)
}
