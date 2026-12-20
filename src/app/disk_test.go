package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/diskusage"
)

func TestFormatDiskBytes(t *testing.T) {
	for _, test := range []struct {
		value int64
		want  string
	}{
		{value: -1, want: "0 bytes"},
		{value: 1, want: "1 byte"},
		{value: 1536, want: "1.5 kilobytes"},
		{value: 5 * 1024 * 1024, want: "5 megabytes"},
	} {
		if got := formatDiskBytes(test.value); got != test.want {
			t.Errorf("formatDiskBytes(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestProbeHealthDiskWritesAndRemovesDataDirProbe(t *testing.T) {
	directory := t.TempDir()
	if err := probeHealthDiskAt(directory); err != nil {
		t.Fatalf("probe health disk: %v", err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read probe directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("health disk probe left artifacts: %v", entries)
	}
	if err := probeHealthDiskAt(filepath.Join(directory, "missing")); err == nil {
		t.Fatal("health disk probe accepted a missing data directory")
	}
}

func TestDiskAlertTransitions(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	state := map[string]time.Time{}
	volume := diskusage.Volume{Path: "/data", UsedPercent: 86}
	alerts, recovered := diskAlertTransitions([]diskusage.Volume{volume}, 85, 24*time.Hour, now, state)
	if len(alerts) != 1 || len(recovered) != 0 {
		t.Fatalf("first high sample = alerts %d, recovered %d", len(alerts), len(recovered))
	}
	state[volume.Path] = now
	alerts, recovered = diskAlertTransitions([]diskusage.Volume{volume}, 85, 24*time.Hour, now.Add(time.Hour), state)
	if len(alerts) != 0 || len(recovered) != 0 {
		t.Fatalf("repeat before interval = alerts %d, recovered %d", len(alerts), len(recovered))
	}
	alerts, recovered = diskAlertTransitions([]diskusage.Volume{volume}, 85, 24*time.Hour, now.Add(24*time.Hour), state)
	if len(alerts) != 1 || len(recovered) != 0 {
		t.Fatalf("repeat at interval = alerts %d, recovered %d", len(alerts), len(recovered))
	}
	state[volume.Path] = now
	volume.UsedPercent = 80
	alerts, recovered = diskAlertTransitions([]diskusage.Volume{volume}, 85, 24*time.Hour, now.Add(25*time.Hour), state)
	if len(alerts) != 0 || len(recovered) != 1 || len(state) != 0 {
		t.Fatalf("recovery = alerts %d, recovered %d, state %v", len(alerts), len(recovered), state)
	}
}
