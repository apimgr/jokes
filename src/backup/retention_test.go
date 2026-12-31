package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

func writeRetentionFile(t *testing.T, directory, name string, size int) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestApplyRetentionKeepsNewestDailyAndLeavesIncrementalsUntouched(t *testing.T) {
	directory := t.TempDir()
	old := "jokes_backup_2025-01-01.tar.gz"
	newest := "jokes_backup_2025-01-02.tar.gz.enc"
	writeRetentionFile(t, directory, old, 10)
	writeRetentionFile(t, directory, newest, 12)
	dailyIncremental := writeRetentionFile(t, directory, "jokes-daily.tar.gz", 4)
	hourlyIncremental := writeRetentionFile(t, directory, "jokes-hourly.tar.gz.enc", 5)
	unrelated := writeRetentionFile(t, directory, "other_backup_2025-01-01.tar.gz", 3)

	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, old)); !os.IsNotExist(err) {
		t.Fatalf("old full backup was not removed: %v", err)
	}
	for _, path := range []string{filepath.Join(directory, newest), dailyIncremental, hourlyIncremental, unrelated} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("retention removed a protected file %s: %v", filepath.Base(path), err)
		}
	}
	if result.Retained != 1 || len(result.Deleted) != 1 || result.Deleted[0].Name != old {
		t.Fatalf("unexpected retention result: %+v", result)
	}
}

func TestApplyRetentionAppliesExclusiveCalendarCounts(t *testing.T) {
	directory := t.TempDir()
	names := []string{
		"jokes_backup_2025-01-01.tar.gz",
		"jokes_backup_2025-01-05.tar.gz",
		"jokes_backup_2025-01-12.tar.gz",
		"jokes_backup_2025-01-13.tar.gz",
		"jokes_backup_2024-12-01.tar.gz",
		"jokes_backup_2024-12-08.tar.gz",
		"jokes_backup_2024-11-01.tar.gz",
		"jokes_backup_2024-01-01.tar.gz",
	}
	for _, name := range names {
		writeRetentionFile(t, directory, name, 1)
	}

	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 1, KeepWeekly: 1, KeepMonthly: 1, KeepYearly: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"jokes_backup_2025-01-01.tar.gz",
		"jokes_backup_2025-01-12.tar.gz",
		"jokes_backup_2025-01-13.tar.gz",
		"jokes_backup_2024-12-01.tar.gz",
	}
	sort.Strings(want)
	var got []string
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("remaining backups = %v, want %v (result %+v)", got, want, result)
	}
}

func TestApplyRetentionSizeCapDeletesOldestUnprotectedFullBackups(t *testing.T) {
	directory := t.TempDir()
	names := []string{
		"jokes_backup_2025-01-01.tar.gz",
		"jokes_backup_2025-01-02.tar.gz",
		"jokes_backup_2025-01-03.tar.gz",
	}
	for _, name := range names {
		writeRetentionFile(t, directory, name, 10)
	}
	writeRetentionFile(t, directory, "jokes-daily.tar.gz", 100)

	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 3, MaxTotalSize: "15B"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.TotalBytes != 10 || len(result.Deleted) != 2 {
		t.Fatalf("size cap result = %+v, want 10 bytes and two deletions", result)
	}
	if _, err := os.Stat(filepath.Join(directory, names[2])); err != nil {
		t.Fatalf("newest full backup was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "jokes-daily.tar.gz")); err != nil {
		t.Fatalf("size cap removed incremental archive: %v", err)
	}
}

func TestApplyRetentionProtectsIncrementalBase(t *testing.T) {
	directory := t.TempDir()
	old := "jokes_backup_2025-01-01.tar.gz"
	newest := "jokes_backup_2025-01-02.tar.gz"
	writeRetentionFile(t, directory, old, 10)
	writeRetentionFile(t, directory, newest, 10)

	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 1}, ProtectedBaseBackups: []string{old},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{old, newest} {
		if _, err := os.Stat(filepath.Join(directory, name)); err != nil {
			t.Errorf("backup %s should remain: %v", name, err)
		}
	}
	if result.Retained != 2 {
		t.Fatalf("retained count = %d, want 2", result.Retained)
	}
}

func TestApplyRetentionSupportsPercentageAndRejectsInvalidPolicyBeforeDeletion(t *testing.T) {
	directory := t.TempDir()
	old := "jokes_backup_2025-01-01.tar.gz"
	newest := "jokes_backup_2025-01-02.tar.gz"
	writeRetentionFile(t, directory, old, 10)
	writeRetentionFile(t, directory, newest, 10)
	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 2, MaxTotalSize: "1%"}, VolumeCapacityBytes: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.MaxTotalBytes != 10 || result.TotalBytes != 10 || len(result.Deleted) != 1 {
		t.Fatalf("percentage retention result = %+v", result)
	}

	if _, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 1, MaxTotalSize: "invalid"},
	}); err == nil {
		t.Fatal("invalid retention size was accepted")
	}
	if _, err := os.Stat(filepath.Join(directory, newest)); err != nil {
		t.Fatalf("invalid policy deleted a file before returning: %v", err)
	}
}

func TestRetentionSizeUsesCommonDecimalUnitsAndBareMegabytes(t *testing.T) {
	for value, want := range map[string]int64{"1": 1_000_000, "2K": 2_000, "3GB": 3_000_000_000, "4TB": 4_000_000_000_000} {
		got, err := parseRetentionBytes(value)
		if err != nil || got != want {
			t.Errorf("parseRetentionBytes(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
	if _, err := parseRetentionBytes("1MiB"); err == nil {
		t.Fatal("parseRetentionBytes(1MiB) succeeded")
	}
}

func TestApplyRetentionUsesManualBackupTimestampAndRejectsUnsafeProjectName(t *testing.T) {
	directory := t.TempDir()
	manualOld := "jokes_backup_2025-01-01_120000.tar.gz"
	manualNew := "jokes_backup_2025-01-02_120000.tar.gz.enc"
	writeRetentionFile(t, directory, manualOld, 1)
	writeRetentionFile(t, directory, manualNew, 1)
	result, err := ApplyRetention(RetentionOptions{
		Directory: directory, ProjectName: "jokes",
		Policy: RetentionPolicy{MaxBackups: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Deleted) != 1 || result.Deleted[0].Name != manualOld {
		t.Fatalf("manual backups were not ordered by timestamp: %+v", result)
	}
	if _, err := ApplyRetention(RetentionOptions{Directory: directory, ProjectName: "../jokes"}); err == nil {
		t.Fatal("unsafe project name was accepted")
	}
}

func TestBackupDateParsing(t *testing.T) {
	for name, want := range map[string]string{
		"jokes_backup_2025-01-02.tar.gz":            "2025-01-02",
		"jokes_backup_2025-01-02_120000.tar.gz.enc": "2025-01-02T12:00:00Z",
	} {
		got := backupDateFromName(name, "jokes_backup_")
		if got.IsZero() || got.UTC().Format(time.RFC3339) != func() string {
			if len(want) == len("2025-01-02") {
				return want + "T00:00:00Z"
			}
			return want
		}() {
			t.Errorf("backupDateFromName(%q) = %s, want %s", name, got.UTC().Format(time.RFC3339), want)
		}
	}
}
