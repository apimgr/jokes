// Package graphql generates the third-party GraphiQL palette overrides.
package graphql

import (
	"fmt"
	"strings"

	"github.com/apimgr/jokes/src/common/theme"
)

// ThemeCSS renders the GraphiQL theme from the shared application palettes.
// It is intentionally unlayered so it can override the vendored editor CSS.
func ThemeCSS() []byte {
	var output strings.Builder
	output.WriteString("#graphiql { min-block-size: var(--container-sm); block-size: 70dvh; }\n")
	output.WriteString("#graphiql .graphiql-container { block-size: 100%; }\n")
	var darkCSS, lightCSS string
	for _, entry := range []struct {
		name    string
		palette theme.ThemePalette
	}{{"dark", theme.ThemePaletteDark}, {"light", theme.ThemePaletteLight}} {
		p := entry.palette
		var block strings.Builder
		fmt.Fprintf(&block, `#graphiql.theme-%s .graphiql-container,
#graphiql.theme-%s .graphiql-container .CodeMirror,
#graphiql.theme-%s .graphiql-container .cm-editor,
#graphiql.theme-%s .graphiql-container .result-window {
  background: %s;
  color: %s;
}
#graphiql.theme-%s .graphiql-container .CodeMirror-gutters,
#graphiql.theme-%s .graphiql-container .graphiql-sidebar,
#graphiql.theme-%s .graphiql-container .toolbar,
#graphiql.theme-%s .graphiql-container .result-window-header {
  background: %s;
  border-color: %s;
  color: %s;
}
#graphiql.theme-%s .graphiql-container .execute-button {
  background: %s;
  color: %s;
}
#graphiql.theme-%s .graphiql-container button {
  color: %s;
  border-color: %s;
}
#graphiql.theme-%s .graphiql-container :focus-visible {
  outline: 2px solid %s;
  outline-offset: 2px;
}
`,
			entry.name, entry.name, entry.name, entry.name, p.Background, p.Foreground,
			entry.name, entry.name, entry.name, entry.name, p.SurfaceAlt, p.Border, p.Foreground,
			entry.name, p.Success, p.Background,
			entry.name, p.Surface, p.BorderStrong,
			entry.name, p.Info)
		rendered := block.String()
		output.WriteString(rendered)
		if entry.name == "dark" {
			darkCSS = rendered
		} else {
			lightCSS = rendered
		}
	}
	output.WriteString(strings.ReplaceAll(darkCSS, "theme-dark", "theme-auto"))
	output.WriteString("@media (prefers-color-scheme: light) {\n")
	output.WriteString(strings.ReplaceAll(lightCSS, "theme-light", "theme-auto"))
	output.WriteString("}\n")
	return []byte(output.String())
}
