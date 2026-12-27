package apisnapshot

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCompareAcceptsMatchingSnapshotAndRemovesCandidate(t *testing.T) {
	tempRoot := t.TempDir()
	snapshotPath := filepath.Join(t.TempDir(), "schema.graphql")
	content := []byte("type Query { health: String! }\n")
	if err := os.WriteFile(snapshotPath, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Compare(tempRoot, "apimgr", "jokes", snapshotPath, "schema.graphql", content); err != nil {
		t.Fatalf("Compare() error = %v", err)
	}
	runsPath := filepath.Join(tempRoot, "apimgr", "jokes", "runs")
	entries, err := os.ReadDir(runsPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary run entries = %d, want none", len(entries))
	}
}

func TestCompareRejectsSnapshotDrift(t *testing.T) {
	tempRoot := t.TempDir()
	snapshotPath := filepath.Join(t.TempDir(), "schema.graphql")
	if err := os.WriteFile(snapshotPath, []byte("type Query { health: String! }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Compare(tempRoot, "apimgr", "jokes", snapshotPath, "schema.graphql", []byte("type Query { health: String }\n"))
	if err == nil {
		t.Fatal("Compare() error = nil, want snapshot drift")
	}
}
