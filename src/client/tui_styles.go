package main

import (
	"strings"

	"github.com/apimgr/jokes/src/common/theme"
	"github.com/charmbracelet/lipgloss"
)

type tuiStyles struct {
	Base     lipgloss.Style
	Title    lipgloss.Style
	Selected lipgloss.Style
	Error    lipgloss.Style
	Success  lipgloss.Style
	Warning  lipgloss.Style
	Muted    lipgloss.Style
	Border   lipgloss.Style
}

func stylesFromTerminalPalette(palette theme.TerminalPalette) tuiStyles {
	return tuiStyles{
		Base:     lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Foreground)),
		Title:    lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Primary)).Bold(true),
		Selected: lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Primary)).Bold(true),
		Error:    lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Error)),
		Success:  lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Success)),
		Warning:  lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Warning)),
		Muted:    lipgloss.NewStyle().Foreground(lipgloss.Color(palette.Muted)),
		Border:   lipgloss.NewStyle().BorderForeground(lipgloss.Color(palette.Border)),
	}
}

func terminalPaletteForClient(cfg clientConfig) theme.TerminalPalette {
	mode := strings.ToLower(strings.TrimSpace(cfg.Theme.Mode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(cfg.TUI.Theme))
	}
	if mode == "light" {
		return theme.TerminalPaletteLight
	}
	if mode == "auto" {
		return theme.TerminalPaletteDark
	}
	return theme.TerminalPaletteDark
}
