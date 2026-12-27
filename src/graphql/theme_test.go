package graphql

import (
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/theme"
)

func TestThemeCSSUsesSharedPalettesAndBothModes(t *testing.T) {
	stylesheet := string(ThemeCSS())
	for _, color := range []string{
		theme.ThemePaletteDark.Background, theme.ThemePaletteDark.Foreground, theme.ThemePaletteDark.Success,
		theme.ThemePaletteDark.Info, theme.ThemePaletteDark.SurfaceAlt, theme.ThemePaletteDark.Border, theme.ThemePaletteDark.BorderStrong,
		theme.ThemePaletteLight.Background, theme.ThemePaletteLight.Foreground, theme.ThemePaletteLight.Success,
		theme.ThemePaletteLight.Info, theme.ThemePaletteLight.SurfaceAlt, theme.ThemePaletteLight.Border, theme.ThemePaletteLight.BorderStrong,
	} {
		if !strings.Contains(stylesheet, color) {
			t.Errorf("generated GraphiQL theme omits palette color %s", color)
		}
	}
	for _, required := range []string{
		"#graphiql .graphiql-editor.hidden { inset: 0; pointer-events: none; }",
		"#graphiql .graphiql-editor-tools { flex-wrap: wrap; min-inline-size: 0; }",
		"#graphiql .graphiql-editor-tools .graphiql-toggle-editor-tools { flex: 0 0 44px; margin: 0; }",
		"#graphiql.theme-dark .graphiql-container button {",
		"#graphiql.theme-dark .graphiql-container :is(.cm-def, .cm-atom, .cm-attribute, .cm-meta) {\n  color: " + theme.ThemePaletteDark.Info + ";",
		"#graphiql.theme-light .graphiql-container .cm-string {\n  color: " + theme.ThemePaletteLight.Warning + ";",
		"border-color: " + theme.ThemePaletteDark.BorderStrong + ";",
		"border-color: " + theme.ThemePaletteLight.BorderStrong + ";",
	} {
		if !strings.Contains(stylesheet, required) {
			t.Errorf("generated GraphiQL theme omits control contrast rule %q", required)
		}
	}
	for _, required := range []string{"theme-dark", "theme-light", "theme-auto", "prefers-color-scheme: light", ".CodeMirror", ".result-window", ":focus-visible"} {
		if !strings.Contains(stylesheet, required) {
			t.Errorf("generated GraphiQL theme omits %q", required)
		}
	}
}
