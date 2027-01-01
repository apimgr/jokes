package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

type migrationStep struct {
	SpecVersion string
	Apply       func(context.Context, *Store) error
}

var migrationSteps = []migrationStep{}

// RunMigrations applies ordered specification steps newer than the recorded
// specification version. An empty registry performs no database reads or writes.
func (s *Store) RunMigrations(ctx context.Context) error {
	if len(migrationSteps) == 0 {
		return nil
	}
	if s == nil {
		return errors.New("database store is unavailable")
	}
	installed, found, err := s.SpecVersion(ctx)
	if err != nil {
		return fmt.Errorf("read installed specification version: %w", err)
	}
	if !found {
		installed = ""
	}
	return runMigrationSteps(ctx, s, installed, migrationSteps)
}

func runMigrationSteps(ctx context.Context, s *Store, installed string, steps []migrationStep) error {
	if s == nil {
		return errors.New("database store is unavailable")
	}
	if installed != "" {
		if _, err := time.Parse("200601021504", strings.TrimSpace(installed)); err != nil {
			return fmt.Errorf("installed specification version %q is invalid", installed)
		}
	}
	previous := ""
	for index, step := range steps {
		version := strings.TrimSpace(step.SpecVersion)
		if _, err := time.Parse("200601021504", version); err != nil {
			return fmt.Errorf("migration step %d has invalid specification version %q", index, step.SpecVersion)
		}
		if previous != "" && version <= previous {
			return errors.New("migration steps are not in strictly increasing specification version order")
		}
		previous = version
		if installed != "" && version <= installed {
			continue
		}
		if step.Apply == nil {
			return fmt.Errorf("migration step %s has no implementation", version)
		}
		if err := step.Apply(ctx, s); err != nil {
			return fmt.Errorf("apply migration step %s: %w", version, err)
		}
		if err := s.setSpecVersion(ctx, version); err != nil {
			return fmt.Errorf("record migration step %s: %w", version, err)
		}
		installed = version
	}
	return nil
}
