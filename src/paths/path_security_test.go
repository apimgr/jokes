package paths

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestSafePath(t *testing.T) {
	tests := []struct {
		input string
		want  string
		bad   error
	}{
		{input: "/my//admin/", want: "my/admin"},
		{input: "", want: ""},
		{input: "/../admin", bad: ErrPathTraversal},
		{input: "....", bad: ErrPathTraversal},
		{input: "/Admin", bad: ErrInvalidPath},
		{input: "/server/<script>", bad: ErrInvalidPath},
	}
	for _, test := range tests {
		got, err := SafePath(test.input)
		if test.bad != nil {
			if !errors.Is(err, test.bad) {
				t.Errorf("SafePath(%q) error = %v, want %v", test.input, err, test.bad)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Errorf("SafePath(%q) = %q, %v; want %q", test.input, got, err, test.want)
		}
	}
}

func TestSafeResourcePath(t *testing.T) {
	for _, test := range []struct {
		input string
		want  string
		bad   bool
	}{
		{input: "/static/css/main.css", want: "static/css/main.css"},
		{input: "Report_2024.pdf", want: "Report_2024.pdf"},
		{input: "report..pdf", want: "report..pdf"},
		{input: "../../etc/passwd", bad: true},
		{input: `static\\main.css`, bad: true},
		{input: ".hidden", bad: true},
		{input: "", bad: true},
	} {
		got, err := SafeResourcePath(test.input)
		if test.bad {
			if err == nil {
				t.Errorf("SafeResourcePath(%q) succeeded with %q", test.input, got)
			}
			continue
		}
		if err != nil || got != test.want {
			t.Errorf("SafeResourcePath(%q) = %q, %v; want %q", test.input, got, err, test.want)
		}
	}
}

func TestSafeDirPath(t *testing.T) {
	input := filepath.Join(string(filepath.Separator), "var", "lib", "jokes")
	if got, err := SafeDirPath(input); err != nil || got != filepath.Clean(input) {
		t.Fatalf("SafeDirPath(%q) = %q, %v", input, got, err)
	}
	for _, input := range []string{"", "../outside", "config/../../outside", "bad\x00path", "bad\npath"} {
		if _, err := SafeDirPath(input); err == nil {
			t.Errorf("SafeDirPath(%q) succeeded", input)
		}
	}
}

func TestSafeFilePathKeepsPathsWithinBase(t *testing.T) {
	base := t.TempDir()
	got, err := SafeFilePath(base, "css/main.css")
	if err != nil || got != filepath.Join(base, "css", "main.css") {
		t.Fatalf("SafeFilePath() = %q, %v", got, err)
	}
	if _, err := SafeFilePath(base, "../outside"); err == nil {
		t.Fatalf("SafeFilePath traversal error = %v", err)
	}
}
