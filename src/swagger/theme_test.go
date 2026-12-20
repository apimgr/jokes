package swagger

import (
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/theme"
)

func TestThemeCSSUsesBothSharedPalettes(t *testing.T) {
	stylesheet := string(ThemeCSS())
	for _, color := range []string{
		theme.ThemePaletteDark.Background, theme.ThemePaletteDark.Foreground, theme.ThemePaletteDark.Primary,
		theme.ThemePaletteDark.BorderStrong,
		theme.ThemePaletteDark.Success, theme.ThemePaletteDark.Warning, theme.ThemePaletteDark.Error,
		theme.ThemePaletteDark.Info, theme.ThemePaletteDark.Surface, theme.ThemePaletteDark.SurfaceAlt,
		theme.ThemePaletteDark.Border, theme.ThemePaletteLight.Background, theme.ThemePaletteLight.Foreground,
		theme.ThemePaletteLight.Primary, theme.ThemePaletteLight.Success, theme.ThemePaletteLight.Warning,
		theme.ThemePaletteLight.BorderStrong,
		theme.ThemePaletteLight.Error, theme.ThemePaletteLight.Info, theme.ThemePaletteLight.Surface,
		theme.ThemePaletteLight.SurfaceAlt, theme.ThemePaletteLight.Border,
	} {
		if !strings.Contains(stylesheet, color) {
			t.Errorf("generated Swagger theme omits palette color %s", color)
		}
	}
	for _, required := range []string{
		".swagger-ui select,", "border-color: " + theme.ThemePaletteDark.BorderStrong + ";",
		".swagger-ui .btn {", "color: " + theme.ThemePaletteLight.Background + ";",
	} {
		if !strings.Contains(stylesheet, required) {
			t.Errorf("generated Swagger theme omits control contrast rule %q", required)
		}
	}
	for _, required := range []string{"theme-dark", "theme-light", "theme-auto", "prefers-color-scheme: light", "opblock-get", "opblock-post", "opblock-put", "opblock-delete", ".btn"} {
		if !strings.Contains(stylesheet, required) {
			t.Errorf("generated Swagger theme omits %q", required)
		}
	}
}
