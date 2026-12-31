package app

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/diskusage"
	paths "github.com/apimgr/jokes/src/paths"
)

const minimumHealthDiskFreeBytes = 64 * 1024 * 1024

var diskAlertState = struct {
	sync.Mutex
	lastNotified map[string]time.Time
}{lastNotified: make(map[string]time.Time)}

func checkDiskSpace(configuration *config.ServerConfig) error {
	if configuration == nil {
		return fmt.Errorf("configuration is unavailable for disk check")
	}
	settings := configuration.Server.Notifications.DiskLow
	if !settings.Enabled {
		return nil
	}
	threshold := settings.ThresholdPercent
	if threshold <= 0 || threshold > 100 {
		threshold = 85
	}
	repeat, err := units.ParseDuration(settings.Repeat, "")
	if err != nil || repeat <= 0 {
		repeat = 24 * time.Hour
	}
	volumes, err := diskusage.Measure([]string{paths.GetDataDir(), paths.GetLogDir(), paths.GetBackupDir()})
	if err != nil {
		return fmt.Errorf("measure disk usage: %w", err)
	}
	now := time.Now().UTC()
	diskAlertState.Lock()
	alerts, recovered := diskAlertTransitions(volumes, threshold, repeat, now, diskAlertState.lastNotified)
	for _, volume := range alerts {
		diskAlertState.lastNotified[volume.Path] = now
	}
	diskAlertState.Unlock()
	return sendDiskAlerts(alerts, recovered, threshold)
}

func probeHealthDisk() error {
	return probeHealthDiskAt(paths.GetDataDir())
}

func probeHealthDiskAt(dataDir string) error {
	file, err := os.CreateTemp(dataDir, ".healthz-probe-*")
	if err != nil {
		return fmt.Errorf("create health disk probe: %w", err)
	}
	filename := file.Name()
	if err := file.Close(); err != nil {
		removeErr := os.Remove(filename)
		return errors.Join(fmt.Errorf("close health disk probe: %w", err), removeErr)
	}
	if err := os.Remove(filename); err != nil {
		return fmt.Errorf("remove health disk probe: %w", err)
	}
	volumes, err := diskusage.Measure([]string{dataDir})
	if err != nil {
		return fmt.Errorf("measure health disk space: %w", err)
	}
	if len(volumes) != 1 {
		return fmt.Errorf("health disk probe could not identify the data volume")
	}
	if volumes[0].FreeBytes < minimumHealthDiskFreeBytes {
		return fmt.Errorf("health disk probe found less than 64 MiB free")
	}
	return nil
}

func diskAlertTransitions(volumes []diskusage.Volume, threshold int, repeat time.Duration, now time.Time, state map[string]time.Time) ([]diskusage.Volume, []string) {
	alerts := make([]diskusage.Volume, 0, len(volumes))
	recovered := make([]string, 0, len(volumes))
	for _, volume := range volumes {
		last, active := state[volume.Path]
		if volume.UsedPercent >= float64(threshold) {
			if !active || now.Sub(last) >= repeat {
				alerts = append(alerts, volume)
			}
			continue
		}
		if active && volume.UsedPercent <= float64(threshold-5) {
			delete(state, volume.Path)
			recovered = append(recovered, volume.Path)
		}
	}
	return alerts, recovered
}

func sendDiskAlerts(alerts []diskusage.Volume, recovered []string, threshold int) error {
	for _, volume := range recovered {
		log.Printf("INFO Disk space recovered path=%q", volume)
	}
	for _, volume := range alerts {
		free := formatDiskBytes(volume.FreeBytes)
		body := fmt.Sprintf("Disk usage is %.1f%% at %s. Free space: %s. Alert threshold: %d%%.", volume.UsedPercent, volume.Path, free, threshold)
		log.Printf("WARN disk space low path=%q used_percent=%.1f free_bytes=%d threshold_percent=%d", volume.Path, volume.UsedPercent, volume.FreeBytes, threshold)
		notifyOperatorEvent("disk_low", "Disk space low", body, "warning")
	}
	return nil
}

func formatDiskBytes(value int64) string {
	return commonformat.Size(value, emailNotificationLanguage(currentConfig()))
}
