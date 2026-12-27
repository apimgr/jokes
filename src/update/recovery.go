package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
)

var ErrUpdateRolledBack = errors.New("pending update was rolled back")

type pendingUpdate struct {
	PreviousVersion  string `json:"previous_version"`
	AttemptedVersion string `json:"attempted_version"`
	InstallPath      string `json:"install_path"`
	Attempt          string `json:"attempt,omitempty"`
}

type RollbackNotice struct {
	PreviousVersion  string `json:"previous_version"`
	AttemptedVersion string `json:"attempted_version"`
	FailureStage     string `json:"failure_stage"`
	Reason           string `json:"reason"`
}

// WriteRollbackNotice publishes a one-shot service-owned update failure notice.
func WriteRollbackNotice(dataDir, version string, notice RollbackNotice, serviceUID int) error {
	if !validVersionSelector(version) || !validVersionSelector(notice.PreviousVersion) || !validVersionSelector(notice.AttemptedVersion) ||
		notice.AttemptedVersion != version || strings.TrimSpace(notice.FailureStage) == "" || strings.TrimSpace(notice.Reason) == "" ||
		len(notice.FailureStage) > 64 || len(notice.Reason) > 256 {
		return errors.New("invalid update rollback notice")
	}
	updateDir := filepath.Join(dataDir, "update")
	if info, err := os.Lstat(updateDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("update rollback notice directory is unavailable")
	}
	path := filepath.Join(updateDir, version+".rolled_back")
	if _, err := os.Lstat(path); err == nil {
		return errors.New("update rollback notice already exists")
	} else if !os.IsNotExist(err) {
		return err
	}
	body, err := json.Marshal(notice)
	if err != nil {
		return err
	}
	if err := writeAtomic(path, body, 0o600); err != nil {
		return err
	}
	return chownAttemptMarker(path, serviceUID)
}

// ConsumeRollbackNotice removes and returns the first valid rollback notice for a version.
func ConsumeRollbackNotice(dataDir, version string) (RollbackNotice, bool, error) {
	if version != "" && !validVersionSelector(version) {
		return RollbackNotice{}, false, errors.New("invalid update rollback notice version")
	}
	updateDir := filepath.Join(dataDir, "update")
	if version == "" {
		if info, err := os.Lstat(updateDir); err != nil {
			if os.IsNotExist(err) {
				return RollbackNotice{}, false, nil
			}
			return RollbackNotice{}, false, err
		} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return RollbackNotice{}, false, errors.New("update rollback notice directory is unavailable")
		}
		entries, err := os.ReadDir(updateDir)
		if os.IsNotExist(err) {
			return RollbackNotice{}, false, nil
		}
		if err != nil {
			return RollbackNotice{}, false, err
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasSuffix(name, ".rolled_back") {
				candidate := strings.TrimSuffix(name, ".rolled_back")
				if validVersionSelector(candidate) {
					version = candidate
					break
				}
			}
		}
		if version == "" {
			return RollbackNotice{}, false, nil
		}
	}
	if info, err := os.Lstat(updateDir); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return RollbackNotice{}, false, errors.New("update rollback notice directory is unavailable")
	}
	path := filepath.Join(updateDir, version+".rolled_back")
	body, err := readAttemptMarker(filepath.Dir(path), filepath.Base(path))
	if os.IsNotExist(err) {
		return RollbackNotice{}, false, nil
	}
	if err != nil {
		return RollbackNotice{}, false, err
	}
	var notice RollbackNotice
	if err := json.Unmarshal(body, &notice); err != nil || !validVersionSelector(notice.PreviousVersion) || notice.AttemptedVersion != version ||
		strings.TrimSpace(notice.FailureStage) == "" || strings.TrimSpace(notice.Reason) == "" || len(notice.FailureStage) > 64 || len(notice.Reason) > 256 {
		return RollbackNotice{}, false, errors.New("update rollback notice is invalid")
	}
	if err := os.Remove(path); err != nil {
		return RollbackNotice{}, false, err
	}
	return notice, true, nil
}

// PendingVersions reports the previous and attempted versions for an installed update.
func PendingVersions(currentPath string) (previous, attempted string, exists bool, err error) {
	body, err := readPendingRecord(currentPath)
	if os.IsNotExist(err) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	var record pendingUpdate
	if err := json.Unmarshal(body, &record); err != nil {
		return "", "", true, err
	}
	if record.InstallPath != currentPath || record.PreviousVersion == "" || record.AttemptedVersion == "" {
		return "", "", true, errors.New("pending update record is invalid")
	}
	return record.PreviousVersion, record.AttemptedVersion, true, nil
}

func pendingPath(currentPath string) string { return currentPath + ".update-pending.json" }

// WriteAttemptMarker creates the single-use service handoff marker for a pending candidate.
func WriteAttemptMarker(dataDir, currentPath, version string, serviceUID int) error {
	if !validVersionSelector(version) {
		return errors.New("invalid update attempt version")
	}
	previous, attempted, exists, err := PendingVersions(currentPath)
	if err != nil {
		return err
	}
	if !exists || attempted != version {
		return errors.New("update attempt does not match the pending update")
	}
	for _, suffix := range []string{".attempt", ".attempt.consumed"} {
		if _, err := os.Lstat(filepath.Join(dataDir, "update", version+suffix)); err == nil {
			return errors.New("update attempt marker already exists")
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	record := pendingUpdate{PreviousVersion: previous, AttemptedVersion: attempted, InstallPath: currentPath, Attempt: version}
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if err := writeAtomic(pendingPath(currentPath), body, 0o600); err != nil {
		return err
	}
	marker := filepath.Join(dataDir, "update", version+".attempt")
	if err := writeAtomic(marker, []byte(version+"\n"), 0o600); err != nil {
		return err
	}
	return chownAttemptMarker(marker, serviceUID)
}

// ConsumeAttemptMarker atomically consumes a one-shot service attempt handoff.
func ConsumeAttemptMarker(dataDir, currentPath string) (string, bool, error) {
	body, err := readPendingRecord(currentPath)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var record pendingUpdate
	if err := json.Unmarshal(body, &record); err != nil {
		return "", false, err
	}
	if record.InstallPath != currentPath || record.Attempt == "" || record.Attempt != record.AttemptedVersion {
		return "", false, errors.New("pending update attempt does not match its marker")
	}
	attempted := record.AttemptedVersion
	markerContents, err := readAttemptMarker(filepath.Join(dataDir, "update"), attempted+".attempt")
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(string(markerContents)) != attempted {
		return "", false, errors.New("update attempt marker does not match pending version")
	}
	if err := os.Rename(filepath.Join(dataDir, "update", attempted+".attempt"), filepath.Join(dataDir, "update", attempted+".attempt.consumed")); err != nil {
		return "", false, err
	}
	return attempted, true, nil
}

func beginPendingReplacement(currentPath, protectedPath, previousVersion, attemptedVersion string) error {
	info, err := os.Stat(currentPath)
	if err != nil {
		return fmt.Errorf("inspect installed executable: %w", err)
	}
	if !info.Mode().IsRegular() {
		return errors.New("installed executable is not a regular file")
	}
	previousPath := currentPath + ".previous"
	if _, err := os.Lstat(previousPath); err == nil {
		return errors.New("a previous update is still pending recovery")
	} else if !os.IsNotExist(err) {
		return err
	}
	previousTemp := previousPath + ".tmp"
	if err := copyFileExclusive(currentPath, previousTemp, info.Mode().Perm()); err != nil {
		return fmt.Errorf("preserve previous executable: %w", err)
	}
	if err := os.Rename(previousTemp, previousPath); err != nil {
		_ = os.Remove(previousTemp)
		return fmt.Errorf("publish previous executable: %w", err)
	}
	record := pendingUpdate{PreviousVersion: previousVersion, AttemptedVersion: attemptedVersion, InstallPath: currentPath}
	body, err := json.Marshal(record)
	if err != nil {
		_ = os.Remove(previousPath)
		return err
	}
	if err := writeAtomic(pendingPath(currentPath), body, 0o600); err != nil {
		_ = os.Remove(previousPath)
		return fmt.Errorf("write pending update record: %w", err)
	}
	if err := replaceBinary(currentPath, protectedPath); err != nil {
		_ = os.Remove(pendingPath(currentPath))
		_ = os.Remove(previousPath)
		return err
	}
	return nil
}

func copyFileExclusive(source, destination string, mode os.FileMode) (returnErr error) {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := input.Close(); returnErr == nil {
			returnErr = closeErr
		}
	}()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := input.Stat(); err != nil {
		_ = output.Close()
		_ = os.Remove(destination)
		return err
	}
	if _, err := output.ReadFrom(input); err != nil {
		_ = output.Close()
		_ = os.Remove(destination)
		return err
	}
	if err := output.Sync(); err != nil {
		_ = output.Close()
		_ = os.Remove(destination)
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(destination)
		return err
	}
	return nil
}

// RecoverPending finalizes a ready candidate or restores its previous binary.
func RecoverPending(currentPath, dataDir, runningVersion, attempt string) (bool, error) {
	return RecoverPendingAudited(currentPath, dataDir, runningVersion, attempt, "")
}

// RecoverPendingAudited performs recovery and durably appends rollback events when auditPath is set.
func RecoverPendingAudited(currentPath, dataDir, runningVersion, attempt, auditPath string) (bool, error) {
	recordPath := pendingPath(currentPath)
	body, err := readPendingRecord(currentPath)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read pending update record: %w", err)
	}
	var record pendingUpdate
	if err := json.Unmarshal(body, &record); err != nil {
		return true, fmt.Errorf("decode pending update record: %w", err)
	}
	if record.InstallPath != currentPath || record.AttemptedVersion == "" || record.PreviousVersion == "" {
		return true, errors.New("pending update record does not match the installed binary")
	}
	readyPath := filepath.Join(dataDir, "update", record.AttemptedVersion+".ready")
	if runningVersion == record.AttemptedVersion {
		if attempt == record.AttemptedVersion {
			return true, nil
		}
		if ready, err := validReadyMarker(filepath.Join(dataDir, "update"), readyPath); err != nil {
			return true, err
		} else if ready {
			if auditPath != "" {
				details := map[string]any{"previous_version": record.PreviousVersion, "attempted_version": record.AttemptedVersion}
				if err := appendUpdateAudit(auditPath, "update.installed", "info", "success", details); err != nil {
					return true, fmt.Errorf("record update installation: %w", err)
				}
			}
			_ = os.Remove(readyPath)
			_ = os.Remove(currentPath + ".previous")
			if err := os.Remove(recordPath); err != nil {
				return true, err
			}
			return true, nil
		}
	}
	previousPath := currentPath + ".previous"
	if _, err := os.Stat(previousPath); err != nil {
		return true, fmt.Errorf("pending update has no recoverable previous binary: %w", err)
	}
	rollbackDetails := map[string]any{"previous_version": record.PreviousVersion, "attempted_version": record.AttemptedVersion, "failure_stage": "readiness", "reason": "ready_marker_missing"}
	if auditPath != "" {
		if err := appendUpdateAudit(auditPath, "update.rollback_started", "warn", "success", rollbackDetails); err != nil {
			return true, fmt.Errorf("record update rollback start: %w", err)
		}
	}
	log.Printf("WARN update.rollback_started previous_version=%s attempted_version=%s failure_stage=readiness reason=ready_marker_missing", record.PreviousVersion, record.AttemptedVersion)
	if err := restorePrevious(currentPath, previousPath); err != nil {
		if auditPath != "" {
			failureDetails := map[string]any{"previous_version": record.PreviousVersion, "attempted_version": record.AttemptedVersion, "failure_stage": "restore", "reason": "restore_failed"}
			if auditErr := appendUpdateAudit(auditPath, "update.rollback_failed", "error", "failure", failureDetails); auditErr != nil {
				return true, fmt.Errorf("restore previous executable: %v; record rollback failure: %w", err, auditErr)
			}
		}
		log.Printf("ERROR update.rollback_failed previous_version=%s attempted_version=%s failure_stage=restore reason=restore_failed", record.PreviousVersion, record.AttemptedVersion)
		return true, fmt.Errorf("restore previous executable: %w", err)
	}
	if auditPath != "" {
		if err := appendUpdateAudit(auditPath, "update.rolled_back", "warn", "success", rollbackDetails); err != nil {
			return true, fmt.Errorf("record update rollback completion: %w", err)
		}
	}
	_ = os.Remove(recordPath)
	if err := os.Remove(previousPath); err != nil && !os.IsNotExist(err) {
		return true, fmt.Errorf("remove finalized previous executable: %w", err)
	}
	_ = os.Remove(readyPath)
	log.Printf("WARN update.rolled_back previous_version=%s attempted_version=%s failure_stage=readiness reason=ready_marker_missing", record.PreviousVersion, record.AttemptedVersion)
	return true, ErrUpdateRolledBack
}

func appendUpdateAudit(path, event, severity, result string, details map[string]any) error {
	writer, err := auditlog.Open(path, auditlog.AuditLogOptions{})
	if err != nil {
		return err
	}
	_, appendErr := writer.Append(auditlog.Event{Event: event, Category: "update", Severity: severity, Actor: auditlog.Actor{Type: "system"}, Details: details, Result: result})
	closeErr := writer.Close()
	if appendErr != nil {
		return appendErr
	}
	return closeErr
}

// MarkReady atomically publishes a readiness marker for an update candidate.
func MarkReady(dataDir, version string) error {
	if !validVersionSelector(version) {
		return errors.New("invalid update readiness version")
	}
	path := filepath.Join(dataDir, "update", version+".ready")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writeAtomic(path, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

// WaitReady waits for a candidate readiness marker up to the supplied deadline.
func WaitReady(dataDir, version string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	path := filepath.Join(dataDir, "update", version+".ready")
	for time.Now().Before(deadline) {
		ready, err := validReadyMarker(filepath.Dir(path), path)
		if err == nil && ready {
			return true
		}
		time.Sleep(250 * time.Millisecond)
	}
	return false
}

// FinalizeCandidate removes rollback state after an unelevated candidate is ready.
func FinalizeCandidate(currentPath, dataDir, version string) error {
	previous, attempted, exists, err := PendingVersions(currentPath)
	_ = previous
	if err != nil {
		return err
	}
	if !exists || attempted != version {
		return errors.New("ready update does not match pending recovery state")
	}
	readyPath := filepath.Join(dataDir, "update", version+".ready")
	ready, err := validReadyMarker(filepath.Dir(readyPath), readyPath)
	if err != nil {
		return err
	}
	if !ready {
		return errors.New("update candidate has no valid readiness marker")
	}
	if err := os.Remove(currentPath + ".previous"); err != nil {
		return err
	}
	if err := os.Remove(pendingPath(currentPath)); err != nil {
		return err
	}
	return os.Remove(readyPath)
}

func updateAttemptFromEnvironment() string {
	return strings.TrimSpace(os.Getenv("JOKES_UPDATE_ATTEMPT"))
}

// UpdateAttempt returns the internal self-update attempt marker, if present.
func UpdateAttempt() string { return updateAttemptFromEnvironment() }
