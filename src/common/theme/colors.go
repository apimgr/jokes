// Package theme contains the shared semantic color palettes used by web and terminal interfaces.
package theme

type ThemePalette struct {
	Background   string `json:"background"`
	Foreground   string `json:"foreground"`
	Primary      string `json:"primary"`
	Secondary    string `json:"secondary"`
	Accent       string `json:"accent"`
	Success      string `json:"success"`
	Warning      string `json:"warning"`
	Error        string `json:"error"`
	Info         string `json:"info"`
	Surface      string `json:"surface"`
	SurfaceAlt   string `json:"surface_alt"`
	Border       string `json:"border"`
	BorderStrong string `json:"border_strong"`
	Muted        string `json:"muted"`
}

var ThemePaletteDark = ThemePalette{
	Background: "#282a36", Foreground: "#f8f8f2",
	Primary: "#d0b2ff", Secondary: "#50fa7b", Accent: "#ff8bd0",
	Success: "#50fa7b", Warning: "#ffb86c", Error: "#ff6262", Info: "#8be9fd",
	Surface: "#2b2d3a", SurfaceAlt: "#21222c", Border: "#44475a", BorderStrong: "#9eacd9", Muted: "#a6b2e6",
}

var ThemePaletteLight = ThemePalette{
	Background: "#ffffff", Foreground: "#1f2328",
	Primary: "#0969da", Secondary: "#1a7f37", Accent: "#8250df",
	Success: "#1a7f37", Warning: "#9a6700", Error: "#d1242f", Info: "#0969da",
	Surface: "#ffffff", SurfaceAlt: "#f6f8fa", Border: "#d1d9e0", BorderStrong: "#707b88", Muted: "#59636e",
}

// TerminalPalette maps semantic roles to ANSI 16-color indices.
type TerminalPalette struct {
	Foreground string `json:"foreground"`
	Muted      string `json:"muted"`
	Primary    string `json:"primary"`
	Success    string `json:"success"`
	Warning    string `json:"warning"`
	Error      string `json:"error"`
	Info       string `json:"info"`
	Border     string `json:"border"`
}

var TerminalPaletteDark = TerminalPalette{
	Foreground: "15", Muted: "7", Primary: "13",
	Success: "10", Warning: "11", Error: "9", Info: "12", Border: "13",
}

var TerminalPaletteLight = TerminalPalette{
	Foreground: "0", Muted: "8", Primary: "4",
	Success: "2", Warning: "3", Error: "1", Info: "4", Border: "4",
}
