package apisnapshot

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Compare checks a generated API candidate against its committed source asset.
func Compare(tempRoot, projectOrg, internalName, snapshotPath, candidateName string, content []byte) (resultErr error) {
	if strings.TrimSpace(tempRoot) == "" || strings.TrimSpace(projectOrg) == "" || strings.TrimSpace(internalName) == "" {
		return fmt.Errorf("temporary root and project identity are required")
	}
	if filepath.Base(candidateName) != candidateName || candidateName == "." || candidateName == ".." {
		return fmt.Errorf("invalid generated candidate name %q", candidateName)
	}
	runsDir := filepath.Join(tempRoot, projectOrg, internalName, "runs")
	if err := os.MkdirAll(runsDir, 0o700); err != nil {
		return fmt.Errorf("create project run directory: %w", err)
	}
	runDir, err := os.MkdirTemp(runsDir, internalName+"-")
	if err != nil {
		return fmt.Errorf("create API snapshot run directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(runDir); err != nil && resultErr == nil {
			resultErr = fmt.Errorf("remove API snapshot run directory: %w", err)
		}
	}()
	generatedDir := filepath.Join(runDir, "generated-api")
	if err := os.Mkdir(generatedDir, 0o700); err != nil {
		return fmt.Errorf("create generated API directory: %w", err)
	}
	candidatePath := filepath.Join(generatedDir, candidateName)
	if err := os.WriteFile(candidatePath, content, 0o600); err != nil {
		return fmt.Errorf("write generated candidate: %w", err)
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		return fmt.Errorf("read committed snapshot %q: %w", snapshotPath, err)
	}
	command := exec.Command("cmp", "-s", snapshotPath, candidatePath)
	if err := command.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return fmt.Errorf("generated candidate differs from committed snapshot %q", snapshotPath)
		}
		return fmt.Errorf("compare generated candidate with %q: %w", snapshotPath, err)
	}
	return nil
}

// TempRoot resolves the stable project-scoped temporary root.
func TempRoot() (string, error) {
	if root := strings.TrimSpace(os.Getenv("TMPDIR")); root != "" {
		return root, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory for project temp root: %w", err)
	}
	return filepath.Join(home, ".local", "tmp"), nil
}
