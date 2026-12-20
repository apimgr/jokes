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
	if ThemePaletteDark.Background != "#282a36" || ThemePaletteDark.Primary != "#d0b2ff" || ThemePaletteDark.Accent != "#ff8bd0" || ThemePaletteDark.Error != "#ff6262" || ThemePaletteDark.Muted != "#a6b2e6" || ThemePaletteDark.BorderStrong != "#9eacd9" {
		t.Fatalf("dark theme palette = %+v", ThemePaletteDark)
	}
	if ThemePaletteLight.Background != "#ffffff" || ThemePaletteLight.Primary != "#0969da" || ThemePaletteLight.Error != "#d1242f" || ThemePaletteLight.Success != "#1a7f37" || ThemePaletteLight.Warning != "#9a6700" || ThemePaletteLight.Accent != "#8250df" || ThemePaletteLight.BorderStrong != "#707b88" {
		t.Fatalf("light theme palette = %+v", ThemePaletteLight)
	}
}
