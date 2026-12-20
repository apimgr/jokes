package terminal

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
