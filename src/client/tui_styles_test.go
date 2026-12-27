package main

import (
	"testing"

	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/theme"
)

func TestTerminalPaletteFollowsConfiguredTheme(t *testing.T) {
	tests := []struct {
		name      string
		theme     string
		colorfgbg string
		wantLight bool
	}{
		{name: "dark is explicit", theme: "dark", colorfgbg: "15;15"},
		{name: "light is explicit", theme: "light", colorfgbg: "0;0", wantLight: true},
		{name: "system dark boundary", theme: "system", colorfgbg: "15;6"},
		{name: "system light boundary", theme: "system", colorfgbg: "0;7", wantLight: true},
		{name: "system light upper boundary", theme: "system", colorfgbg: "0;15", wantLight: true},
		{name: "system missing falls back dark", theme: "system"},
		{name: "system malformed falls back dark", theme: "system", colorfgbg: "dark;light"},
		{name: "system out of range falls back dark", theme: "system", colorfgbg: "15;16"},
		{name: "invalid theme falls back dark", theme: "invalid", colorfgbg: "0;15"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := terminalPaletteForTheme(test.theme, test.colorfgbg)
			if want := theme.TerminalPaletteLight; test.wantLight && got != want {
				t.Fatalf("terminalPaletteForTheme(%q, %q) = %+v, want light palette", test.theme, test.colorfgbg, got)
			}
			if want := theme.TerminalPaletteDark; !test.wantLight && got != want {
				t.Fatalf("terminalPaletteForTheme(%q, %q) = %+v, want dark palette", test.theme, test.colorfgbg, got)
			}
		})
	}
}

func TestClientTUIColorFollowsTerminalAndNoColorPriority(t *testing.T) {
	terminal := display.DisplayEnv{IsTerminal: true, TerminalType: "xterm"}
	dumb := display.DisplayEnv{IsTerminal: true, TerminalType: "dumb"}
	tests := []struct {
		name        string
		mode        string
		environment display.DisplayEnv
		noColor     bool
		want        bool
	}{
		{name: "auto on capable terminal", mode: "auto", environment: terminal, want: true},
		{name: "auto off on dumb terminal", mode: "auto", environment: dumb},
		{name: "explicit on on dumb terminal", mode: "yes", environment: dumb, want: true},
		{name: "explicit off", mode: "no", environment: terminal},
		{name: "pipe remains plain", mode: "yes", environment: display.DisplayEnv{IsTerminal: false}},
		{name: "NO_COLOR overrides explicit on", mode: "yes", environment: terminal, noColor: true},
	}
	for _, test := range tests {
		if got := shouldUseClientColor(test.mode, test.environment, test.noColor); got != test.want {
			t.Errorf("shouldUseClientColor(%q, %+v, %t) = %t, want %t", test.mode, test.environment, test.noColor, got, test.want)
		}
	}
}
