package diskusage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMeasureDeduplicatesFilesystemAndResolvesMissingDirectories(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	logs := filepath.Join(root, "logs")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(logs, 0o700); err != nil {
		t.Fatal(err)
	}
	missingBackup := filepath.Join(root, "backups", "daily")
	volumes, err := Measure([]string{data, logs, missingBackup})
	if err != nil {
		t.Fatal(err)
	}
	if len(volumes) != 1 {
		t.Fatalf("Measure() returned %d volumes for one filesystem: %+v", len(volumes), volumes)
	}
	if volumes[0].Path != data || volumes[0].TotalBytes <= 0 || volumes[0].FreeBytes < 0 || volumes[0].UsedPercent < 0 || volumes[0].UsedPercent > 100 {
		t.Fatalf("unexpected volume metrics: %+v", volumes[0])
	}
}

func TestMeasureIgnoresBlankPaths(t *testing.T) {
	volumes, err := Measure([]string{"", "  "})
	if err != nil || len(volumes) != 0 {
		t.Fatalf("Measure(blank paths) = %+v, %v", volumes, err)
	}
}
