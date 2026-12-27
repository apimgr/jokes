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
	output.WriteString("#graphiql { min-inline-size: 0; max-inline-size: 100%; min-block-size: var(--container-sm); block-size: 70dvh; contain: layout paint; overflow: hidden; }\n")
	output.WriteString("#graphiql .graphiql-editor.hidden { inset: 0; pointer-events: none; }\n")
	output.WriteString("#graphiql .graphiql-editor-tools { flex-wrap: wrap; min-inline-size: 0; }\n")
	output.WriteString("#graphiql .graphiql-editor-tools .graphiql-toggle-editor-tools { flex: 0 0 44px; margin: 0; }\n")
	output.WriteString("#graphiql-status { position: absolute; inline-size: 1px; block-size: 1px; overflow: hidden; clip-path: inset(50%); white-space: nowrap; }\n")
	output.WriteString("#graphiql .graphiql-container { block-size: 100%; }\n")
	output.WriteString("#graphiql .graphiql-session-header { position: relative; display: flex; flex-wrap: nowrap; align-items: center; min-inline-size: 0; overflow: hidden; gap: 4px; }\n")
	output.WriteString("#graphiql .graphiql-tabs { display: flex; flex-wrap: nowrap; align-items: center; min-inline-size: 0; inline-size: 0; padding-inline-end: 48px; overflow-x: auto; flex: 1 1 0; }\n")
	output.WriteString("#graphiql .graphiql-tab { flex: 0 1 140px; min-inline-size: 44px; }\n")
	output.WriteString("#graphiql .graphiql-tab { block-size: 44px; flex: 0 0 44px; }\n")
	output.WriteString("#graphiql .graphiql-tabs .graphiql-tab-button { box-sizing: border-box !important; inline-size: 44px !important; block-size: 44px !important; max-inline-size: 44px !important; min-inline-size: 44px !important; min-block-size: 44px !important; flex: 0 0 44px !important; padding-inline: 4px !important; overflow: hidden; }\n")
	output.WriteString("#graphiql .graphiql-logo { flex: 0 1 auto; min-inline-size: 0; overflow: hidden; }\n")
	output.WriteString("#graphiql .graphiql-tab-add { position: absolute; inset-inline-end: 0; inset-block-start: 50%; transform: translateY(-50%); box-sizing: border-box !important; inline-size: 44px !important; block-size: 44px !important; min-inline-size: 44px !important; min-block-size: 44px !important; flex: 0 0 44px !important; margin: 0; padding-inline: 0 !important; }\n")
	output.WriteString("#graphiql .graphiql-container :is(button, [role=button], [role=tab]) { min-inline-size: 44px; min-block-size: 44px; }\n")
	output.WriteString("#graphiql .CodeMirror textarea { min-inline-size: 44px !important; min-block-size: 44px !important; opacity: 0; }\n")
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
#graphiql.theme-%s .graphiql-container :is(.graphiql-logo-link, .cm-property) {
  color: %s;
}
#graphiql.theme-%s .graphiql-container :is(.cm-def, .cm-atom, .cm-attribute, .cm-meta) {
  color: %s;
}
#graphiql.theme-%s .graphiql-container .cm-string {
  color: %s;
}
#graphiql.theme-%s .graphiql-container :is(.cm-number, .cm-builtin) {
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
			entry.name, p.Info,
			entry.name, p.Info,
			entry.name, p.Warning,
			entry.name, p.Success,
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
