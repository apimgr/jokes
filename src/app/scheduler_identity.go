package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

func loadOrCreateSchedulerNodeID(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create scheduler identity directory: %w", err)
	}

	for attempt := 0; attempt < 2; attempt++ {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			id, idErr := uuid.NewRandom()
			if idErr != nil {
				_ = file.Close()
				_ = os.Remove(path)
				return "", fmt.Errorf("generate scheduler node identity: %w", idErr)
			}
			value := id.String() + "\n"
			if _, err := file.WriteString(value); err != nil {
				_ = file.Close()
				_ = os.Remove(path)
				return "", fmt.Errorf("write scheduler node identity: %w", err)
			}
			if err := file.Sync(); err != nil {
				_ = file.Close()
				return "", fmt.Errorf("sync scheduler node identity: %w", err)
			}
			if err := file.Close(); err != nil {
				return "", fmt.Errorf("close scheduler node identity: %w", err)
			}
			return id.String(), nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("open scheduler node identity: %w", err)
		}

		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			return "", errors.New("scheduler node identity is not a regular file")
		}
		if info.Mode().Perm()&0o077 != 0 {
			if err := os.Chmod(path, 0o600); err != nil {
				return "", fmt.Errorf("secure scheduler node identity: %w", err)
			}
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read scheduler node identity: %w", err)
		}
		id, err := uuid.Parse(strings.TrimSpace(string(contents)))
		if err != nil || id.Version() != 4 {
			return "", errors.New("scheduler node identity is invalid")
		}
		return id.String(), nil
	}
	return "", errors.New("scheduler node identity changed while loading")
}
