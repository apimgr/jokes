package app

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/config"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/google/uuid"
)

type maintenanceEpisodeState struct {
	EpisodeID string `json:"episode_id"`
	Reason    string `json:"reason"`
	Since     string `json:"since"`
	Phase     string `json:"phase"`
}

func newMaintenanceEpisodeState(reason string, since time.Time) (maintenanceEpisodeState, error) {
	episodeID, err := uuid.NewV7()
	if err != nil {
		return maintenanceEpisodeState{}, err
	}
	return maintenanceEpisodeState{
		EpisodeID: episodeID.String(), Reason: reason,
		Since: since.UTC().Format(time.RFC3339), Phase: "open",
	}, nil
}

func readMaintenanceEpisodeState(path string) (maintenanceEpisodeState, error) {
	var state maintenanceEpisodeState
	info, err := os.Lstat(path)
	if err != nil {
		return state, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return state, errors.New("maintenance state is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return state, err
	}
	contents, readErr := io.ReadAll(io.LimitReader(file, 4097))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || len(contents) > 4096 {
		return maintenanceEpisodeState{}, errors.New("maintenance state is invalid")
	}
	if err := json.Unmarshal(contents, &state); err != nil {
		return maintenanceEpisodeState{}, errors.New("maintenance state is invalid")
	}
	id, err := uuid.Parse(state.EpisodeID)
	if err != nil || id.Version() != 7 || !validMaintenanceReason(state.Reason) {
		return maintenanceEpisodeState{}, errors.New("maintenance state is invalid")
	}
	if _, err := time.Parse(time.RFC3339, state.Since); err != nil {
		return maintenanceEpisodeState{}, errors.New("maintenance state is invalid")
	}
	if state.Phase != "open" && state.Phase != "notification_suppressed" && state.Phase != "notification_attempted" {
		return maintenanceEpisodeState{}, errors.New("maintenance state is invalid")
	}
	return state, nil
}

func validMaintenanceReason(reason string) bool {
	switch reason {
	case "database_connection", "disk_full", "file_write", "operator_maintenance":
		return true
	default:
		return false
	}
}

func writeMaintenanceEpisodeState(path string, state maintenanceEpisodeState) error {
	if !validMaintenanceReason(state.Reason) || state.Phase == "" {
		return errors.New("maintenance state is invalid")
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	contents, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(directory, ".maintenance-state-*.tmp")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return syncMaintenanceDirectory(directory)
}

func removeMaintenanceEpisodeState(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncMaintenanceDirectory(filepath.Dir(path))
}

func maintenanceAuditPath(configuration *config.ServerConfig) string {
	filename := "audit.log"
	if configuration != nil {
		if configured := strings.TrimSpace(configuration.Server.Logs.Effective("audit").Filename); configured != "" {
			filename = configured
		}
	}
	return filepath.Join(paths.GetLogDir(), filename)
}

func syncMaintenanceDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	syncErr := directory.Sync()
	closeErr := directory.Close()
	return errors.Join(syncErr, closeErr)
}

func maintenanceExitEventExists(path, episodeID string) (bool, error) {
	directory := filepath.Dir(path)
	base := filepath.Base(path)
	entries, err := os.ReadDir(directory)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != base && !strings.HasPrefix(name, base+".") {
			continue
		}
		candidate := filepath.Join(directory, name)
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		file, err := os.Open(candidate)
		if err != nil {
			return false, err
		}
		var reader io.Reader = file
		if strings.HasSuffix(name, ".gz") {
			compressed, gzipErr := gzip.NewReader(file)
			if gzipErr != nil {
				_ = file.Close()
				continue
			}
			reader = compressed
		}
		decoder := json.NewDecoder(io.LimitReader(reader, 64<<20))
		for {
			var event struct {
				Event   string         `json:"event"`
				Details map[string]any `json:"details"`
			}
			if decodeErr := decoder.Decode(&event); decodeErr != nil {
				break
			}
			if event.Event == "server.maintenance_exited" && fmt.Sprint(event.Details["episode_id"]) == episodeID {
				if closer, ok := reader.(io.Closer); ok {
					_ = closer.Close()
				}
				_ = file.Close()
				return true, nil
			}
		}
		if closer, ok := reader.(io.Closer); ok {
			_ = closer.Close()
		}
		_ = file.Close()
	}
	return false, nil
}
