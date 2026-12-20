package terminal

import (
	"os"

	"golang.org/x/term"
)

// SizeMode describes the layout features that fit the current terminal.
type SizeMode int

const (
	SizeModeMicro SizeMode = iota
	SizeModeMinimal
	SizeModeCompact
	SizeModeStandard
	SizeModeWide
	SizeModeUltrawide
	SizeModeMassive
)

// TerminalSize contains terminal dimensions and the corresponding layout mode.
type TerminalSize struct {
	Cols int
	Rows int
	Mode SizeMode
}

// GetTerminalSize returns the current stdout terminal dimensions, with sane fallback dimensions.
func GetTerminalSize() TerminalSize {
	cols, rows, _ := term.GetSize(int(os.Stdout.Fd()))
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	return TerminalSize{Cols: cols, Rows: rows, Mode: ModeForSize(cols, rows)}
}

// ModeForSize applies the shared size thresholds to explicit terminal dimensions.
func ModeForSize(cols, rows int) SizeMode {
	switch {
	case cols < 40 || rows < 10:
		return SizeModeMicro
	case cols < 60 || rows < 16:
		return SizeModeMinimal
	case cols < 80 || rows < 24:
		return SizeModeCompact
	case cols < 120 || rows < 40:
		return SizeModeStandard
	case cols < 200 || rows < 60:
		return SizeModeWide
	case cols < 400 || rows < 80:
		return SizeModeUltrawide
	default:
		return SizeModeMassive
	}
}

func (s SizeMode) ShowASCIIArt() bool { return s >= SizeModeStandard }
func (s SizeMode) ShowBorders() bool  { return s >= SizeModeCompact }
func (s SizeMode) ShowSidebar() bool  { return s >= SizeModeWide }
func (s SizeMode) ShowIcons() bool    { return s >= SizeModeMinimal }
