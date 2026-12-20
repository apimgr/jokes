package main

import "testing"

func TestTerminalPaletteFollowsConfiguredTheme(t *testing.T) {
	config := clientConfig{}
	config.Theme.Mode = "dark"
	dark := terminalPaletteForClient(config)
	if dark.Foreground != "15" || dark.Primary != "13" {
		t.Fatalf("dark terminal palette = %+v", dark)
	}
	config.Theme.Mode = "light"
	light := terminalPaletteForClient(config)
	if light.Foreground != "0" || light.Primary != "4" {
		t.Fatalf("light terminal palette = %+v", light)
	}
	config.Theme.Mode = "auto"
	automatic := terminalPaletteForClient(config)
	if automatic.Foreground != "15" || automatic.Primary != "13" {
		t.Fatalf("unresolved auto terminal palette must use dark fallback, got %+v", automatic)
	}
}
