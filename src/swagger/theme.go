// Package swagger generates the third-party Swagger UI palette overrides.
package swagger

import (
	"fmt"
	"strings"

	"github.com/apimgr/jokes/src/common/theme"
)

// ThemeCSS renders the Swagger UI theme from the shared application palettes.
// It is intentionally unlayered so it can override the vendored UI stylesheet.
func ThemeCSS() []byte {
	var output strings.Builder
	output.WriteString("#swagger-ui { min-block-size: var(--container-sm); }\n")
	output.WriteString("#swagger-ui .swagger-ui :is(button, [role=button]) { min-inline-size: 44px; min-block-size: 44px; }\n")
	output.WriteString("#swagger-ui .swagger-ui #download-url-input { min-block-size: 44px; }\n")
	var darkCSS, lightCSS string
	for _, entry := range []struct {
		name    string
		palette theme.ThemePalette
	}{{"dark", theme.ThemePaletteDark}, {"light", theme.ThemePaletteLight}} {
		p := entry.palette
		var block strings.Builder
		fmt.Fprintf(&block, `#swagger-ui.theme-%s .swagger-ui {
  background: %s;
  color: %s;
}
#swagger-ui.theme-%s .swagger-ui .topbar,
#swagger-ui.theme-%s .swagger-ui .scheme-container,
#swagger-ui.theme-%s .swagger-ui section.models {
  background: %s;
  border-color: %s;
  color: %s;
}
#swagger-ui.theme-%s .swagger-ui .info .title,
#swagger-ui.theme-%s .swagger-ui .opblock-tag,
#swagger-ui.theme-%s .swagger-ui .opblock-summary-description,
#swagger-ui.theme-%s .swagger-ui .opblock-summary-path,
#swagger-ui.theme-%s .swagger-ui .response-col_status,
#swagger-ui.theme-%s .swagger-ui .parameter__name {
  color: %s;
}
#swagger-ui.theme-%s .swagger-ui .opblock.opblock-get { background: %s; border-color: %s; }
#swagger-ui.theme-%s .swagger-ui .opblock.opblock-post { background: %s; border-color: %s; }
#swagger-ui.theme-%s .swagger-ui .opblock.opblock-put { background: %s; border-color: %s; }
#swagger-ui.theme-%s .swagger-ui .opblock.opblock-delete { background: %s; border-color: %s; }
#swagger-ui.theme-%s .swagger-ui input,
#swagger-ui.theme-%s .swagger-ui textarea,
#swagger-ui.theme-%s .swagger-ui select,
#swagger-ui.theme-%s .swagger-ui .model-box {
  background: %s;
  border-color: %s;
  color: %s;
}
#swagger-ui.theme-%s .swagger-ui a { color: %s; }
#swagger-ui.theme-%s .swagger-ui .btn { background: %s; border-color: %s; color: %s; }
#swagger-ui.theme-%s .swagger-ui .download-url-button { background: %s; border-color: %s; color: %s; }
`,
			entry.name, p.Background, p.Foreground,
			entry.name, entry.name, entry.name, p.SurfaceAlt, p.Border, p.Foreground,
			entry.name, entry.name, entry.name, entry.name, entry.name, entry.name, p.Foreground,
			entry.name, tint(p.Info), p.Info,
			entry.name, tint(p.Success), p.Success,
			entry.name, tint(p.Warning), p.Warning,
			entry.name, tint(p.Error), p.Error,
			entry.name, entry.name, entry.name, entry.name, p.Surface, p.BorderStrong, p.Foreground,
			entry.name, p.Info,
			entry.name, p.Primary, p.BorderStrong, p.Background,
			entry.name, p.Primary, p.BorderStrong, p.Background)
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

func tint(color string) string { return "color-mix(in srgb, " + color + " 10%, transparent)" }
