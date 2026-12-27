package main

import (
	"os"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/theme"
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

func stylesFromTerminalPalette(palette theme.TerminalPalette, colorEnabled bool) tuiStyles {
	style := func(color string) lipgloss.Style {
		result := lipgloss.NewStyle()
		if colorEnabled {
			result = result.Foreground(lipgloss.Color(color))
		}
		return result
	}
	border := lipgloss.NewStyle()
	if colorEnabled {
		border = border.BorderForeground(lipgloss.Color(palette.Border))
	}
	return tuiStyles{
		Base:     style(palette.Foreground),
		Title:    style(palette.Primary).Bold(true),
		Selected: style(palette.Primary).Bold(true),
		Error:    style(palette.Error),
		Success:  style(palette.Success),
		Warning:  style(palette.Warning),
		Muted:    style(palette.Muted),
		Border:   border,
	}
}

func clientTUIColorEnabled(mode string) bool {
	return shouldUseClientColor(mode, display.DetectDisplayEnv(), os.Getenv("NO_COLOR") != "")
}

func shouldUseClientColor(mode string, environment display.DisplayEnv, noColor bool) bool {
	if !environment.IsTerminal || noColor {
		return false
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "auto" {
		return !environment.IsDumbTerminal()
	}
	enabled, err := parseClientColor(mode)
	return err == nil && enabled
}

func terminalPaletteForClient(cfg clientConfig) theme.TerminalPalette {
	return terminalPaletteForTheme(cfg.TUI.Theme, os.Getenv("COLORFGBG"))
}

func terminalPaletteForTheme(configuredTheme, colorfgbg string) theme.TerminalPalette {
	switch strings.ToLower(strings.TrimSpace(configuredTheme)) {
	case "light":
		return theme.TerminalPaletteLight
	case "system":
		fields := strings.Split(colorfgbg, ";")
		background := strings.TrimSpace(fields[len(fields)-1])
		index, err := strconv.Atoi(background)
		if err == nil && index >= 7 && index <= 15 {
			return theme.TerminalPaletteLight
		}
	}
	return theme.TerminalPaletteDark
}
