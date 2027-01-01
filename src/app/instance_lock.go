package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

var errInstanceAlreadyRunning = errors.New("another server instance is running")

type startupInstanceLock struct {
	file      *flock.Flock
	exclusive bool
}

func acquireStartupInstanceLock(configDir string) (*startupInstanceLock, error) {
	if configDir == "" {
		return nil, errors.New("configuration directory is empty")
	}
	configDir = filepath.Clean(configDir)
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create configuration directory for instance lock: %w", err)
	}
	path := filepath.Join(configDir, "instance.lock")
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("instance lock is not a regular file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect instance lock: %w", err)
	}

	file := flock.New(path, flock.SetFlag(os.O_CREATE|os.O_RDWR), flock.SetPermissions(0o600))
	acquired, err := file.TryRLock()
	if err != nil {
		_ = file.Unlock()
		return nil, fmt.Errorf("lock instance file for shared startup: %w", err)
	}
	if !acquired {
		_ = file.Unlock()
		return nil, errInstanceAlreadyRunning
	}
	opened, err := file.Stat()
	if err != nil {
		_ = file.Unlock()
		return nil, fmt.Errorf("inspect opened instance lock: %w", err)
	}
	current, err := os.Lstat(path)
	if err != nil {
		_ = file.Unlock()
		return nil, fmt.Errorf("recheck instance lock: %w", err)
	}
	if !current.Mode().IsRegular() || current.Mode()&os.ModeSymlink != 0 || !os.SameFile(opened, current) {
		_ = file.Unlock()
		return nil, errors.New("instance lock changed while opening")
	}
	return &startupInstanceLock{file: file}, nil
}

func (lock *startupInstanceLock) tryExclusive() error {
	if lock == nil || lock.file == nil {
		return errors.New("instance lock is unavailable")
	}
	if lock.exclusive {
		return nil
	}
	acquired, err := lock.file.TryLock()
	if err != nil {
		return fmt.Errorf("upgrade instance lock: %w", err)
	}
	if !acquired {
		return errInstanceAlreadyRunning
	}
	lock.exclusive = true
	return nil
}

func (lock *startupInstanceLock) downgrade() error {
	if lock == nil || lock.file == nil {
		return errors.New("instance lock is unavailable")
	}
	if !lock.exclusive {
		return nil
	}
	if err := lock.file.Unlock(); err != nil {
		return fmt.Errorf("release exclusive instance lock: %w", err)
	}
	acquired, err := lock.file.TryRLock()
	if err != nil {
		return fmt.Errorf("reacquire shared instance lock: %w", err)
	}
	if !acquired {
		return errInstanceAlreadyRunning
	}
	lock.exclusive = false
	return nil
}

func (lock *startupInstanceLock) close() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	err := lock.file.Unlock()
	lock.file = nil
	lock.exclusive = false
	return err
}
