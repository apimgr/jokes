package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/config"
	applogs "github.com/apimgr/jokes/src/logs"
)

type clientLogger struct {
	mu     sync.Mutex
	file   *os.File
	path   string
	level  int
	rotate string
	keep   string
	stderr io.Writer
}

var activeClientLogger *clientLogger

func openClientLogger(cfg clientConfig, stderr io.Writer) (*clientLogger, error) {
	path := strings.TrimSpace(cfg.Logging.File)
	if path == "" {
		path = clientLogFile()
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New(clientT("error.log_absolute"))
	}
	if err := validateClientLogRotation(cfg.Logging.Rotate); err != nil {
		return nil, fmt.Errorf("logging.rotate in cli.yml: %w", err)
	}
	if err := validateClientLogRetention(cfg.Logging.Keep); err != nil {
		return nil, fmt.Errorf("logging.keep in cli.yml: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create CLI log directory: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("secure CLI log directory: %w", err)
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open CLI log: %w", err)
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("secure CLI log: %w", err)
		}
	}
	var level int
	switch strings.ToLower(strings.TrimSpace(cfg.Logging.Level)) {
	case "debug":
		level = 0
	case "info":
		level = 1
	case "warn", "warning", "":
		level = 2
	case "error":
		level = 3
	default:
		_ = file.Close()
		return nil, fmt.Errorf("logging.level must be debug, info, warn, or error")
	}
	return &clientLogger{file: file, path: path, level: level, rotate: cfg.Logging.Rotate, keep: cfg.Logging.Keep, stderr: stderr}, nil
}

func (logger *clientLogger) close() error {
	if logger == nil || logger.file == nil {
		return nil
	}
	logger.mu.Lock()
	defer logger.mu.Unlock()
	return logger.file.Close()
}

func (logger *clientLogger) write(level, event string, fields map[string]any, audit bool) {
	if logger == nil || logger.file == nil {
		return
	}
	entry := map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "level": level, "event": event}
	for key, value := range fields {
		entry[key] = value
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	line = append(line, '\n')
	logger.mu.Lock()
	defer logger.mu.Unlock()
	if !audit && clientLogLevel(level) < logger.level {
		return
	}
	if logger.shouldRotate() {
		if logger.rotateFile() != nil {
			return
		}
	}
	if _, err := logger.file.Write(line); err != nil {
		return
	}
	if audit && logger.stderr != nil {
		_, _ = fmt.Fprintf(logger.stderr, "Audit: %s\n", strings.TrimSpace(string(line)))
	}
}

func (logger *clientLogger) shouldRotate() bool {
	policy := config.LogKindConfig{Rotate: logger.rotate, Keep: logger.keep}
	rotate, err := applogs.ShouldRotate(logger.path, policy, time.Now().UTC())
	return err == nil && rotate
}

func (logger *clientLogger) rotateFile() error {
	if err := logger.file.Close(); err != nil {
		return err
	}
	logger.file = nil
	policy := config.LogKindConfig{Rotate: logger.rotate, Keep: logger.keep}
	_, rotateErr := applogs.RotateLog(logger.path, policy, time.Now().UTC())
	if rotateErr == nil && runtime.GOOS != "windows" {
		archives, err := filepath.Glob(logger.path + ".*")
		if err != nil {
			rotateErr = err
		} else {
			for _, archive := range archives {
				if err := os.Chmod(archive, 0o600); err != nil {
					rotateErr = errors.Join(rotateErr, err)
				}
			}
		}
	}
	file, err := os.OpenFile(logger.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Join(rotateErr, err)
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			return errors.Join(rotateErr, err)
		}
	}
	logger.file = file
	return rotateErr
}

func validateClientLogRotation(value string) error {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(value)), ",")
	if len(parts) == 0 {
		return errors.New("rotation policy is empty")
	}
	for _, raw := range parts {
		part := strings.TrimSpace(raw)
		switch part {
		case "daily", "weekly", "monthly", "yearly", "annual", "never":
			continue
		}
		if _, ok, err := parseClientRotationSize(part); !ok || err != nil {
			return fmt.Errorf("unsupported rotation trigger %q", part)
		}
	}
	return nil
}

func parseClientRotationSize(value string) (int64, bool, error) {
	text := strings.ToUpper(strings.TrimSpace(value))
	unit := int64(0)
	switch {
	case strings.HasSuffix(text, "MB"):
		unit = 1 << 20
		text = strings.TrimSpace(strings.TrimSuffix(text, "MB"))
	case strings.HasSuffix(text, "GB"):
		unit = 1 << 30
		text = strings.TrimSpace(strings.TrimSuffix(text, "GB"))
	default:
		return 0, false, nil
	}
	count, err := strconv.ParseInt(text, 10, 64)
	if err != nil || count < 1 || count > (1<<63-1)/unit {
		return 0, true, errors.New("rotation size must be a positive MB or GB value")
	}
	return count * unit, true, nil
}

func validateClientLogRetention(value string) error {
	text := strings.ToLower(strings.TrimSpace(value))
	if text == "none" || text == "forever" {
		return nil
	}
	if count, err := strconv.Atoi(text); err == nil {
		if count >= 0 {
			return nil
		}
		return errors.New("retention count cannot be negative")
	}
	parts := strings.SplitN(text, ":", 2)
	if len(parts) == 2 && (parts[0] == "weekly" || parts[0] == "monthly") {
		count, err := strconv.Atoi(parts[1])
		if err == nil && count >= 0 {
			return nil
		}
		return errors.New("retention bucket count must be a non-negative integer")
	}
	if len(text) >= 2 && strings.ContainsRune("dwm", rune(text[len(text)-1])) {
		count, err := strconv.Atoi(text[:len(text)-1])
		if err == nil && count >= 0 {
			return nil
		}
	}
	return fmt.Errorf("unsupported retention policy %q", value)
}

func clientLogLevel(level string) int {
	switch level {
	case "debug":
		return 0
	case "info":
		return 1
	case "warn":
		return 2
	default:
		return 3
	}
}

func logClient(level, event string, fields map[string]any) {
	activeClientLogger.write(level, event, fields, false)
}

func auditClient(event string, fields map[string]any) {
	activeClientLogger.write("info", event, fields, true)
}

func parseClientSize(value string) (int64, error) {
	text := strings.ToUpper(strings.TrimSpace(value))
	if text == "" {
		return 0, errors.New(clientT("error.size_empty"))
	}
	units := []struct {
		suffix string
		factor int64
	}{{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}}
	for _, unit := range units {
		if strings.HasSuffix(text, unit.suffix) {
			number := strings.TrimSpace(strings.TrimSuffix(text, unit.suffix))
			count, err := strconv.ParseInt(number, 10, 64)
			if err != nil || count < 1 || count > (1<<50)/unit.factor {
				return 0, errors.New(clientT("error.size_positive"))
			}
			return count * unit.factor, nil
		}
	}
	count, err := strconv.ParseInt(text, 10, 64)
	if err != nil || count < 1 {
		return 0, errors.New(clientT("error.size_positive"))
	}
	return count, nil
}
