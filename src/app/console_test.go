package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConsoleOutputUsesPlainTextForDumbTerminal(t *testing.T) {
	t.Setenv("TERM", "dumb")
	path := filepath.Join(t.TempDir(), "stdout.txt")
	output, err := os.Create(path)
	if err != nil {
		t.Fatalf("create output capture: %v", err)
	}
	previous := os.Stdout
	os.Stdout = output
	t.Cleanup(func() {
		os.Stdout = previous
		if err := output.Close(); err != nil {
			t.Errorf("close output capture: %v", err)
		}
	})
	if _, err := consolePrintln("✅ Ready ⚠️🚀"); err != nil {
		t.Fatalf("consolePrintln() error = %v", err)
	}
	if err := output.Sync(); err != nil {
		t.Fatalf("sync output capture: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read output capture: %v", err)
	}
	if got, want := string(data), "[OK] Ready [WARN]\n"; got != want {
		t.Fatalf("console output = %q, want %q", got, want)
	}
}

func TestConsoleWriterLeavesPersistentLogWriterUntouched(t *testing.T) {
	t.Setenv("TERM", "dumb")
	var persistedLog strings.Builder
	writer := consoleWriter(&persistedLog)
	if _, err := writer.Write([]byte("✅ log entry\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if got, want := persistedLog.String(), "✅ log entry\n"; got != want {
		t.Fatalf("persistent log output = %q, want %q", got, want)
	}
}
