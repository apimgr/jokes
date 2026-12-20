package display

import (
	"bytes"
	"testing"
)

func TestNewPlainOutputWriterKeepsNormalTerminalOutput(t *testing.T) {
	t.Setenv("TERM", "xterm")
	var output bytes.Buffer
	writer := NewPlainOutputWriter(&output)
	if _, err := writer.Write([]byte("✅ ready\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if got := output.String(); got != "✅ ready\n" {
		t.Fatalf("output = %q, want unchanged terminal output", got)
	}
}

func TestNewPlainOutputWriterRemovesDumbTerminalDecorations(t *testing.T) {
	t.Setenv("TERM", "dumb")
	var output bytes.Buffer
	writer := NewPlainOutputWriter(&output)
	if _, err := writer.Write([]byte("\x1b[31m✅ Ready ⚠️🚀\x1b[0m\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if got, want := output.String(), "[OK] Ready [WARN]\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}

func TestNewOutputFilterControlsColorAndEmojiIndependently(t *testing.T) {
	var output bytes.Buffer
	writer := NewOutputFilter(&output, true, false)
	if _, err := writer.Write([]byte("\x1b[31m✅ Ready\x1b[0m\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if got, want := output.String(), "✅ Ready\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
	output.Reset()
	writer = NewOutputFilter(&output, false, true)
	if _, err := writer.Write([]byte("\x1b[31m✅ Ready\x1b[0m\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if got, want := output.String(), "\x1b[31m[OK] Ready\x1b[0m\n"; got != want {
		t.Fatalf("output = %q, want %q", got, want)
	}
}
