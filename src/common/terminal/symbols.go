package terminal

import (
	"os"
	"runtime"
	"strings"

	"golang.org/x/term"
)

// SymbolSet contains equivalent Unicode or ASCII symbols for TUI feedback.
type SymbolSet struct {
	Success string
	Error   string
	Warning string
	Info    string
	Arrow   string
	Check   string
	Cross   string
	Bullet  string
	Spinner []string
}

// TUISymbols contains Unicode symbols for terminals that support them.
var TUISymbols = SymbolSet{
	Success: "✓",
	Error:   "✗",
	Warning: "⚠",
	Info:    "ℹ",
	Arrow:   "→",
	Check:   "☑",
	Cross:   "☒",
	Bullet:  "•",
	Spinner: []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"},
}

// TUISymbolsASCII contains plain-text alternatives for limited terminals.
var TUISymbolsASCII = SymbolSet{
	Success: "[OK]",
	Error:   "[ERR]",
	Warning: "[WARN]",
	Info:    "[INFO]",
	Arrow:   "->",
	Check:   "[x]",
	Cross:   "[ ]",
	Bullet:  "*",
	Spinner: []string{"|", "/", "-", "\\"},
}

// DisplayEnv contains the terminal capabilities that affect TUI symbols.
type DisplayEnv struct {
	Enabled    bool
	StdoutTTY  bool
	Terminal   string
	Locale     string
	Windows    bool
	OutputCode uint32
}

// SupportsUnicode reports whether Unicode symbols can be rendered reliably.
func (env DisplayEnv) SupportsUnicode() bool {
	if !env.Enabled || !env.StdoutTTY || strings.EqualFold(strings.TrimSpace(env.Terminal), "dumb") {
		return false
	}
	if env.Windows {
		return env.OutputCode == 65001
	}
	locale := strings.ToUpper(strings.TrimSpace(env.Locale))
	locale, _, _ = strings.Cut(locale, "@")
	return strings.HasSuffix(locale, "UTF-8") || strings.HasSuffix(locale, "UTF8")
}

// DetectDisplayEnv reads the current stdout terminal and output encoding.
func DetectDisplayEnv(enabled bool) DisplayEnv {
	env := DisplayEnv{
		Enabled:   enabled,
		StdoutTTY: term.IsTerminal(int(os.Stdout.Fd())),
		Terminal:  os.Getenv("TERM"),
		Windows:   runtime.GOOS == "windows",
	}
	if env.Windows {
		env.OutputCode = consoleOutputCodePage()
	} else {
		for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
			if value := strings.TrimSpace(os.Getenv(name)); value != "" {
				env.Locale = value
				break
			}
		}
	}
	return env
}

// GetTUISymbols selects Unicode only when the terminal encoding can display it.
func GetTUISymbols(env DisplayEnv) SymbolSet {
	if env.SupportsUnicode() {
		return TUISymbols
	}
	return TUISymbolsASCII
}
