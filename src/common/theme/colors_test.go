package theme

import "testing"

func TestTerminalPalettesUseANSIIndices(t *testing.T) {
	if TerminalPaletteDark.Foreground != "15" || TerminalPaletteDark.Primary != "13" || TerminalPaletteDark.Error != "9" {
		t.Fatalf("dark terminal palette = %+v", TerminalPaletteDark)
	}
	if TerminalPaletteLight.Foreground != "0" || TerminalPaletteLight.Primary != "4" || TerminalPaletteLight.Error != "1" {
		t.Fatalf("light terminal palette = %+v", TerminalPaletteLight)
	}
}

func TestGetThemePaletteModes(t *testing.T) {
	if GetThemePalette("light") != ThemePaletteLight {
		t.Fatal("light mode did not select the light palette")
	}
	if GetThemePalette("dark") != ThemePaletteDark || GetThemePalette("unknown") != ThemePaletteDark {
		t.Fatal("dark and unknown modes must select the dark palette")
	}
}

func TestThemePalettesExposeRequiredSemanticRoles(t *testing.T) {
	if ThemePaletteDark.Background != "#282a36" || ThemePaletteDark.Primary != "#e0c7ff" || ThemePaletteDark.Accent != "#ffb3d9" || ThemePaletteDark.Error != "#ffb3b3" || ThemePaletteDark.Muted != "#b8c0e0" || ThemePaletteDark.Border != "#959bad" || ThemePaletteDark.BorderStrong != "#abb3c8" {
		t.Fatalf("dark theme palette = %+v", ThemePaletteDark)
	}
	if ThemePaletteLight.Background != "#ffffff" || ThemePaletteLight.Primary != "#0969da" || ThemePaletteLight.Error != "#d1242f" || ThemePaletteLight.Success != "#1a7f37" || ThemePaletteLight.Warning != "#7d4e00" || ThemePaletteLight.Accent != "#8250df" || ThemePaletteLight.Border != "#818b98" || ThemePaletteLight.BorderStrong != "#59636e" {
		t.Fatalf("light theme palette = %+v", ThemePaletteLight)
	}
}
