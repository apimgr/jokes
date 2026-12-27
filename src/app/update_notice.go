package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	updateclient "github.com/apimgr/jokes/src/update"
)

const updateNoticeFile = "update-notice.json"

type updateInstalledNotice struct {
	PreviousVersion string `json:"previous_version"`
	NewVersion      string `json:"new_version"`
	Event           string `json:"event"`
	Error           string `json:"error,omitempty"`
}

func saveUpdateInstalledNotice(dataDir, previousVersion, newVersion string) error {
	return saveUpdateNotice(dataDir, updateInstalledNotice{
		Event: "update.installed", PreviousVersion: previousVersion, NewVersion: newVersion,
	})
}

func saveUpdateFailedNotice(dataDir, previousVersion, newVersion, failure string) error {
	failure = strings.Map(func(character rune) rune {
		if character < 0x20 || character == 0x7f {
			return ' '
		}
		return character
	}, failure)
	if runes := []rune(failure); len(runes) > 512 {
		failure = string(runes[:512])
	}
	failure = strings.TrimSpace(failure)
	return saveUpdateNotice(dataDir, updateInstalledNotice{
		Event: "update.failed", PreviousVersion: previousVersion, NewVersion: newVersion, Error: failure,
	})
}

func saveUpdateNotice(dataDir string, notice updateInstalledNotice) error {
	if strings.TrimSpace(dataDir) == "" || !validUpdateNoticeVersion(notice.PreviousVersion) || !validUpdateNoticeVersion(notice.NewVersion) ||
		(notice.Event != "update.installed" && notice.Event != "update.failed") || notice.Event == "update.failed" && !validUpdateNoticeError(notice.Error) {
		return errors.New("invalid update-installed notice")
	}
	info, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("inspect update notice directory: %w", err)
	}
	if !info.IsDir() {
		return errors.New("update notice path is not a directory")
	}
	path := filepath.Join(dataDir, updateNoticeFile)
	if _, err := os.Lstat(path); err == nil {
		return errors.New("an update-installed notice is already pending")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect pending update notice: %w", err)
	}
	contents, err := json.Marshal(notice)
	if err != nil {
		return fmt.Errorf("encode update-installed notice: %w", err)
	}
	temporary, err := os.CreateTemp(dataDir, ".update-installed-*")
	if err != nil {
		return fmt.Errorf("create update-installed notice: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("secure update-installed notice: %w", err)
	}
	if _, err := temporary.Write(contents); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("write update-installed notice: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return fmt.Errorf("sync update-installed notice: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close update-installed notice: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("publish update-installed notice: %w", err)
	}
	if directory, err := os.Open(dataDir); err == nil {
		_ = directory.Sync()
		_ = directory.Close()
	}
	return nil
}

func takeUpdateInstalledNotice(dataDir string) (updateInstalledNotice, bool, error) {
	path := filepath.Join(dataDir, updateNoticeFile)
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return updateInstalledNotice{}, false, nil
	}
	if err != nil {
		return updateInstalledNotice{}, false, fmt.Errorf("inspect update-installed notice: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 4096 {
		_ = os.Remove(path)
		return updateInstalledNotice{}, false, errors.New("invalid update-installed notice file")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return updateInstalledNotice{}, false, fmt.Errorf("read update-installed notice: %w", err)
	}
	var notice updateInstalledNotice
	if err := json.Unmarshal(contents, &notice); err != nil || !validUpdateNoticeVersion(notice.PreviousVersion) || !validUpdateNoticeVersion(notice.NewVersion) ||
		(notice.Event != "update.installed" && notice.Event != "update.failed") || notice.Event == "update.failed" && !validUpdateNoticeError(notice.Error) {
		_ = os.Remove(path)
		return updateInstalledNotice{}, false, errors.New("invalid update-installed notice content")
	}
	if err := os.Remove(path); err != nil {
		return updateInstalledNotice{}, false, fmt.Errorf("consume update-installed notice: %w", err)
	}
	return notice, true, nil
}

func validUpdateNoticeVersion(value string) bool {
	if value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x21 || character > 0x7e {
			return false
		}
	}
	return true
}

func validUpdateNoticeError(value string) bool {
	if value == "" || len([]rune(value)) > 512 {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func notifyUpdateNotice(dataDir string) {
	if runtime.GOOS == "windows" {
		notice, pending, err := updateclient.ConsumeRollbackNotice(dataDir, "")
		if err != nil {
			log.Printf("WARN update rollback notice could not be read: %v", err)
			return
		}
		if pending {
			message := fmt.Sprintf("Update %s failed during %s (%s); version %s was restored.", notice.AttemptedVersion, notice.FailureStage, notice.Reason, notice.PreviousVersion)
			log.Printf("ERROR update.rolled_back previous_version=%q attempted_version=%q failure_stage=%q reason=%q", notice.PreviousVersion, notice.AttemptedVersion, notice.FailureStage, notice.Reason)
			notifyOperatorEventWithDetails("update.failed", "Update failed", message, "critical", map[string]any{
				"previous_version": notice.PreviousVersion, "attempted_version": notice.AttemptedVersion,
				"failure_stage": notice.FailureStage, "reason": notice.Reason,
			})
			return
		}
	}
	notice, pending, err := takeUpdateInstalledNotice(dataDir)
	if err != nil {
		log.Printf("WARN update installed notice could not be read: %v", err)
		return
	}
	if !pending {
		return
	}
	if notice.Event == "update.installed" {
		log.Printf("INFO update.installed previous_version=%q new_version=%q", notice.PreviousVersion, notice.NewVersion)
		notifyOperatorEventWithDetails(notice.Event, "Update installed", "The server update was installed successfully.", "info", map[string]any{
			"previous_version": notice.PreviousVersion, "new_version": notice.NewVersion,
		})
		return
	}
	log.Printf("ERROR update.failed version=%q error=%q", notice.NewVersion, notice.Error)
	notifyOperatorEventWithDetails(notice.Event, "Update failed", notice.Error, "critical", map[string]any{
		"version": notice.NewVersion, "error": notice.Error,
	})
}
