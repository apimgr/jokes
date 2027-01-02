package server

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/theme"
	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/css"
)

func cssTokenBlock(t *testing.T, stylesheet, pattern string) string {
	t.Helper()
	selector := regexp.MustCompile(pattern)
	match := selector.FindStringIndex(stylesheet)
	if match == nil {
		t.Fatalf("stylesheet does not contain CSS selector matching %q", pattern)
	}
	open := strings.IndexByte(stylesheet[match[0]:], '{')
	if open < 0 {
		t.Fatalf("CSS selector matching %q has no opening brace", pattern)
	}
	start := match[0] + open
	depth := 0
	for index := start; index < len(stylesheet); index++ {
		switch stylesheet[index] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return stylesheet[start+1 : index]
			}
		}
	}
	t.Fatalf("CSS selector matching %q has an unterminated block", pattern)
	return ""
}

func cssTokenValue(block, token string) string {
	declaration := regexp.MustCompile(`(?:^|\n)\s*` + regexp.QuoteMeta(token) + `\s*:\s*([^;]+);`)
	match := declaration.FindStringSubmatch(block)
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

func TestProjectStylesheetsUseRequiredCascadeLayers(t *testing.T) {
	stylesheets := []struct {
		path       string
		firstLine  string
		layerNames []string
	}{
		{path: "static/css/common.css", firstLine: "@layer reset, tokens, base, components, pages, utilities;", layerNames: []string{"reset", "tokens", "base", "utilities"}},
		{path: "static/css/components.css", firstLine: "@layer components {", layerNames: []string{"components"}},
		{path: "static/css/public.css", firstLine: "@layer pages {", layerNames: []string{"pages"}},
	}
	for _, stylesheet := range stylesheets {
		t.Run(stylesheet.path, func(t *testing.T) {
			content, err := EmbeddedFiles.ReadFile(stylesheet.path)
			if err != nil {
				t.Fatalf("read embedded stylesheet: %v", err)
			}
			if !strings.HasPrefix(string(content), stylesheet.firstLine) {
				t.Fatalf("stylesheet must start with %q", stylesheet.firstLine)
			}
			for _, name := range stylesheet.layerNames {
				if !strings.Contains(string(content), "@layer "+name+" {") {
					t.Errorf("stylesheet does not declare its %q layer", name)
				}
			}
			assertStylesheetConformance(t, stylesheet.path, string(content))
		})
	}
}

func TestProjectStylesheetsAvoidViewportWidthAndLegacyViewportHeight(t *testing.T) {
	for _, path := range []string{"static/css/common.css", "static/css/components.css", "static/css/public.css"} {
		content, err := EmbeddedFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read stylesheet %s: %v", path, err)
		}
		stylesheet := strings.ToLower(string(content))
		if strings.Contains(stylesheet, "100vw") {
			t.Errorf("%s uses 100vw, which can overflow mobile viewport width", path)
		}
		if strings.Contains(stylesheet, "100vh") {
			t.Errorf("%s uses legacy 100vh instead of dynamic viewport sizing", path)
		}
	}
}

func TestReducedMotionAndPrintOverridesHaveSingleUtilitiesBlocks(t *testing.T) {
	var reducedMotionBlocks, printBlocks int
	for _, path := range []string{"static/css/common.css", "static/css/components.css", "static/css/public.css"} {
		content, err := EmbeddedFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read stylesheet %s: %v", path, err)
		}
		reducedMotionBlocks += strings.Count(string(content), "@media (prefers-reduced-motion: reduce)")
		printBlocks += strings.Count(string(content), "@media print")
	}
	if reducedMotionBlocks != 1 {
		t.Errorf("project stylesheets define %d reduced-motion blocks, want one shared block", reducedMotionBlocks)
	}
	if printBlocks != 1 {
		t.Errorf("project stylesheets define %d print blocks, want one", printBlocks)
	}
}

func TestNamedResponsiveBreakpointsAreCommentedAndOrdered(t *testing.T) {
	breakpoints := map[string]int{"sm": 640, "md": 768, "lg": 1024, "xl": 1280}
	query := regexp.MustCompile(`^\s*@media\s+\(min-width:\s*(\d+)px\)\s*\{`)
	for _, path := range []string{"static/css/common.css", "static/css/components.css", "static/css/public.css"} {
		content, err := EmbeddedFiles.ReadFile(path)
		if err != nil {
			t.Fatalf("read stylesheet %s: %v", path, err)
		}
		lines := strings.Split(string(content), "\n")
		lastWidth := 0
		for index, line := range lines {
			match := query.FindStringSubmatch(line)
			if len(match) != 2 {
				continue
			}
			width, err := strconv.Atoi(match[1])
			if err != nil {
				t.Fatalf("parse breakpoint width %q in %s: %v", match[1], path, err)
			}
			name := ""
			for candidate, candidateWidth := range breakpoints {
				if candidateWidth == width {
					name = candidate
					break
				}
			}
			if name == "" {
				t.Errorf("%s:%d uses unnamed breakpoint width %dpx", path, index+1, width)
				continue
			}
			if index == 0 || strings.TrimSpace(lines[index-1]) != "/* "+name+" */" {
				t.Errorf("%s:%d %dpx breakpoint must have /* %s */ on the line above", path, index+1, width, name)
			}
			if width < lastWidth {
				t.Errorf("%s:%d breakpoint %s is out of ascending order", path, index+1, name)
			}
			lastWidth = width
		}
	}
}

func TestPageContainerUsesResponsiveWidthContract(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	stylesheet := string(content)
	base := cssTokenBlock(t, stylesheet, `(?m)^\.container\s*\{`)
	for _, declaration := range []string{"width: 100%", "margin-inline: auto", "padding-inline-start:", "padding-inline-end:"} {
		if !strings.Contains(base, declaration) {
			t.Errorf("base .container is missing %q", declaration)
		}
	}
	md := cssTokenBlock(t, stylesheet, `(?s)/\* md \*/\s*@media \(min-width: 768px\)\s*\{\s*\.container\s*\{`)
	for _, declaration := range []string{"width: 90%", "max-width: var(--container-xl)", "padding-inline: var(--space-0)"} {
		if !strings.Contains(md, declaration) {
			t.Errorf("md .container is missing %q", declaration)
		}
	}
}

func TestSectionCardUsesInlineSizeContainer(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	block := cssTokenBlock(t, string(content), `(?m)^\.section-card\s*\{`)
	if !strings.Contains(block, "container-type: inline-size") {
		t.Error("section card must retain its inline-size container query context")
	}
}

func TestModalContentHasMobileViewportGutters(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	block := cssTokenBlock(t, string(content), `(?m)^\.modal-content\s*\{`)
	if !strings.Contains(block, "width: min(calc(100% - var(--space-4)), var(--container-sm))") {
		t.Error("modal content must leave the required mobile viewport gutter")
	}
}

func TestInlineAndPreformattedCodeUseThemeTokens(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/common.css")
	if err != nil {
		t.Fatalf("read common stylesheet: %v", err)
	}
	stylesheet := string(content)
	for _, rule := range []struct {
		selector     string
		declarations []string
	}{
		{"code:not(.code-block-code)", []string{"font-family: var(--font-mono)", "font-size: var(--font-size-sm)", "background: var(--color-code-bg)", "overflow-wrap: break-word"}},
		{"pre", []string{"max-width: 100%", "overflow-x: auto"}},
		{"pre code:not(.code-block-code)", []string{"display: block", "background: transparent", "white-space: pre"}},
	} {
		block := cssTokenBlock(t, stylesheet, regexp.QuoteMeta(rule.selector)+`\s*\{`)
		for _, declaration := range rule.declarations {
			if !strings.Contains(block, declaration) {
				t.Errorf("CSS rule %s is missing %q", rule.selector, declaration)
			}
		}
	}
}

func TestCopyableLongValuesUseSingleLineScrollBoxes(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	stylesheet := string(content)
	for _, selector := range []string{".onion-address,\n.i2p-address,\n.api-token,\n.copy-value", ".health-address.cluster .code-content"} {
		block := cssTokenBlock(t, stylesheet, regexp.QuoteMeta(selector)+`\s*\{`)
		for _, declaration := range []string{"overflow-x: auto", "white-space: nowrap", "-webkit-overflow-scrolling: touch"} {
			if !strings.Contains(block, declaration) {
				t.Errorf("%s is missing %q", selector, declaration)
			}
		}
	}
	codeBlockAddress := cssTokenBlock(t, stylesheet, regexp.QuoteMeta(".code-block > .onion-address,\n.code-block > .i2p-address")+`\s*\{`)
	if !strings.Contains(codeBlockAddress, "max-width: calc(100% - var(--tap-target) - var(--space-2))") {
		t.Error("copyable overlay addresses do not reserve room for the adjacent copy button")
	}
}

func TestWebPaletteTokensMatchSharedGoPalettes(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/common.css")
	if err != nil {
		t.Fatalf("read common stylesheet: %v", err)
	}
	stylesheet := string(content)
	roles := []struct {
		name  string
		token string
		dark  string
		light string
	}{
		{"background", "--color-bg", theme.ThemePaletteDark.Background, theme.ThemePaletteLight.Background},
		{"foreground", "--color-text", theme.ThemePaletteDark.Foreground, theme.ThemePaletteLight.Foreground},
		{"primary", "--color-primary", theme.ThemePaletteDark.Primary, theme.ThemePaletteLight.Primary},
		{"secondary", "--color-secondary", theme.ThemePaletteDark.Secondary, theme.ThemePaletteLight.Secondary},
		{"accent", "--color-accent", theme.ThemePaletteDark.Accent, theme.ThemePaletteLight.Accent},
		{"success", "--color-success", theme.ThemePaletteDark.Success, theme.ThemePaletteLight.Success},
		{"warning", "--color-warning", theme.ThemePaletteDark.Warning, theme.ThemePaletteLight.Warning},
		{"error", "--color-error", theme.ThemePaletteDark.Error, theme.ThemePaletteLight.Error},
		{"info", "--color-info", theme.ThemePaletteDark.Info, theme.ThemePaletteLight.Info},
		{"surface", "--color-bg-card", theme.ThemePaletteDark.Surface, theme.ThemePaletteLight.Surface},
		{"alternate surface", "--color-bg-secondary", theme.ThemePaletteDark.SurfaceAlt, theme.ThemePaletteLight.SurfaceAlt},
		{"border", "--color-border", theme.ThemePaletteDark.Border, theme.ThemePaletteLight.Border},
		{"strong border", "--color-border-strong", theme.ThemePaletteDark.BorderStrong, theme.ThemePaletteLight.BorderStrong},
		{"muted", "--color-muted", theme.ThemePaletteDark.Muted, theme.ThemePaletteLight.Muted},
	}
	blocks := []struct {
		name    string
		pattern string
		palette string
	}{
		{"dark base", `:root\s*\{`, "dark"},
		{"dark gallery", `\[data-theme="dark"\]\s*\{`, "dark"},
		{"light explicit", `html\.theme-light\s*\{`, "light"},
		{"light gallery", `\[data-theme="light"\]\s*\{`, "light"},
		{"light automatic", `html\.theme-auto\s*\{`, "light"},
	}
	for _, block := range blocks {
		paletteBlock := cssTokenBlock(t, stylesheet, block.pattern)
		for _, role := range roles {
			want := role.dark
			if block.palette == "light" {
				want = role.light
			}
			if value := cssTokenValue(paletteBlock, role.token); value != want {
				t.Errorf("%s %s CSS token %s = %q, palette value %q", block.name, role.name, role.token, value, want)
			}
		}
	}
	textRoles := []struct {
		token string
		dark  string
		light string
	}{
		{"--color-error-text", "#ffb3b3", "#a40e26"},
		{"--color-success-text", "#50fa7b", "#116329"},
		{"--color-warning-text", "#ffb86c", "#7d4e00"},
		{"--color-info-text", "#8be9fd", "#0550ae"},
	}
	for _, block := range blocks {
		paletteBlock := cssTokenBlock(t, stylesheet, block.pattern)
		for _, role := range textRoles {
			want := role.dark
			if block.palette == "light" {
				want = role.light
			}
			if value := cssTokenValue(paletteBlock, role.token); value != want {
				t.Errorf("%s text token %s = %q, want %q", block.name, role.token, value, want)
			}
		}
	}
}

func TestWebPaletteContrastMeetsTextAndComponentThresholds(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/common.css")
	if err != nil {
		t.Fatalf("read common stylesheet: %v", err)
	}
	stylesheet := string(content)
	for _, palette := range []struct {
		name  string
		block string
	}{
		{"dark base", cssTokenBlock(t, stylesheet, `:root\s*\{`)},
		{"dark automatic default", cssTokenBlock(t, stylesheet, `:root\s*\{`)},
		{"dark gallery", cssTokenBlock(t, stylesheet, `\[data-theme="dark"\]\s*\{`)},
		{"light explicit", cssTokenBlock(t, stylesheet, `html\.theme-light\s*\{`)},
		{"light gallery", cssTokenBlock(t, stylesheet, `\[data-theme="light"\]\s*\{`)},
		{"light automatic", cssTokenBlock(t, stylesheet, `html\.theme-auto\s*\{`)},
	} {
		paletteName := "dark"
		if strings.HasPrefix(palette.name, "light") {
			paletteName = "light"
		}
		t.Run(palette.name, func(t *testing.T) {
			get := func(token string) colorRGB {
				t.Helper()
				value := cssTokenValue(palette.block, token)
				color, ok := parseCSSColor(value)
				if !ok {
					t.Fatalf("parse %s value %q", token, value)
				}
				return color
			}
			base := get("--color-bg")
			surfaces := map[string]colorRGB{
				"page":      base,
				"secondary": get("--color-bg-secondary"),
				"card":      get("--color-bg-card"),
				"hover":     get("--color-bg-hover"),
				"active":    get("--color-bg-active"),
				"code":      composite(get("--color-code-bg"), base),
			}
			textSurfaces := map[string]colorRGB{
				"page":      surfaces["page"],
				"secondary": surfaces["secondary"],
				"card":      surfaces["card"],
				"code":      surfaces["code"],
			}
			textTokens := []string{"--color-text", "--color-muted", "--color-primary", "--color-secondary", "--color-accent", "--color-success-text", "--color-warning-text", "--color-error-text", "--color-info-text"}
			componentTokens := []string{"--color-primary", "--color-secondary", "--color-accent", "--color-success", "--color-warning", "--color-error", "--color-info", "--color-border-strong"}
			for _, token := range textTokens {
				fg := get(token)
				for surfaceName, surface := range textSurfaces {
					if ratio := cssContrastRatio(fg, surface); ratio < 4.5 {
						t.Errorf("%s on %s surface contrast %.2f:1, want at least 4.5:1", token, surfaceName, ratio)
					}
				}
			}
			for _, token := range componentTokens {
				fg := get(token)
				for surfaceName, surface := range surfaces {
					if ratio := cssContrastRatio(fg, surface); ratio < 3 {
						t.Errorf("%s on %s surface contrast %.2f:1, want at least 3:1", token, surfaceName, ratio)
					}
				}
			}
			for _, status := range []string{"success", "error", "warning", "info"} {
				foreground := get("--color-" + status + "-text")
				background := composite(get("--color-"+status+"-bg"), base)
				if ratio := cssContrastRatio(foreground, background); ratio < 4.5 {
					t.Errorf("%s --color-%s-text on its tinted surface contrast %.2f:1, want at least 4.5:1", paletteName, status, ratio)
				}
			}
			primaryTint := composite(get("--color-primary-bg"), base)
			if ratio := cssContrastRatio(get("--color-primary"), primaryTint); ratio < 3 {
				t.Errorf("%s primary UI role on its tinted surface contrast %.2f:1, want at least 3:1", paletteName, ratio)
			}
			for _, pair := range []struct{ text, fill string }{
				{"--color-on-primary", "--color-primary"},
				{"--color-on-error", "--color-error"},
			} {
				if ratio := cssContrastRatio(get(pair.text), get(pair.fill)); ratio < 4.5 {
					t.Errorf("%s on %s fill contrast %.2f:1, want at least 4.5:1", pair.text, pair.fill, ratio)
				}
			}
		})
	}
}

type colorRGB struct{ r, g, b, a float64 }

func parseCSSColor(value string) (colorRGB, bool) {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "#") && len(value) == 7 {
		var red, green, blue uint8
		if _, err := fmt.Sscanf(value, "#%02x%02x%02x", &red, &green, &blue); err != nil {
			return colorRGB{}, false
		}
		return colorRGB{r: float64(red) / 255, g: float64(green) / 255, b: float64(blue) / 255, a: 1}, true
	}
	var red, green, blue int
	var alpha float64 = 100
	if _, err := fmt.Sscanf(value, "rgb(%d %d %d / %f%%)", &red, &green, &blue, &alpha); err != nil {
		return colorRGB{}, false
	}
	return colorRGB{r: float64(red) / 255, g: float64(green) / 255, b: float64(blue) / 255, a: alpha / 100}, true
}

func composite(foreground, background colorRGB) colorRGB {
	alpha := foreground.a
	return colorRGB{
		r: foreground.r*alpha + background.r*(1-alpha),
		g: foreground.g*alpha + background.g*(1-alpha),
		b: foreground.b*alpha + background.b*(1-alpha),
		a: 1,
	}
}

func cssContrastRatio(first, second colorRGB) float64 {
	luminance := func(color colorRGB) float64 {
		linear := func(channel float64) float64 {
			if channel <= 0.04045 {
				return channel / 12.92
			}
			return math.Pow((channel+0.055)/1.055, 2.4)
		}
		return 0.2126*linear(color.r) + 0.7152*linear(color.g) + 0.0722*linear(color.b)
	}
	firstLuminance, secondLuminance := luminance(first), luminance(second)
	if firstLuminance < secondLuminance {
		firstLuminance, secondLuminance = secondLuminance, firstLuminance
	}
	return (firstLuminance + 0.05) / (secondLuminance + 0.05)
}

func assertStylesheetConformance(t *testing.T, path, source string) {
	t.Helper()
	parser := css.NewParser(parse.NewInputString(source), false)
	type context struct {
		layer    string
		atRule   string
		selector string
	}
	var blocks []context
	for {
		grammar, _, data := parser.Next()
		if grammar == css.ErrorGrammar {
			if err := parser.Err(); err != io.EOF {
				t.Fatalf("parse stylesheet: %v", err)
			}
			break
		}
		switch grammar {
		case css.BeginAtRuleGrammar:
			var prelude strings.Builder
			prelude.Write(data)
			for _, token := range parser.Values() {
				prelude.Write(token.Data)
			}
			value := strings.ToLower(strings.TrimSpace(prelude.String()))
			value = strings.Join(strings.Fields(value), " ")
			value = regexp.MustCompile(`\s*([():])\s*`).ReplaceAllString(value, "$1")
			value = strings.Replace(value, "@media", "@media ", 1)
			current := context{}
			if len(blocks) != 0 {
				current = blocks[len(blocks)-1]
			}
			if strings.HasPrefix(value, "@layer") {
				current.layer = strings.TrimSpace(strings.TrimPrefix(value, "@layer"))
				if strings.Contains(current.layer, " ") {
					current.layer = strings.Fields(current.layer)[0]
				}
			} else {
				current.atRule = value
				checkCSSAtRule(t, path, value)
			}
			blocks = append(blocks, current)
		case css.BeginRulesetGrammar:
			selector := strings.Builder{}
			selector.Write(data)
			for _, token := range parser.Values() {
				selector.Write(token.Data)
			}
			current := context{selector: strings.TrimSpace(selector.String())}
			if len(blocks) != 0 {
				parent := blocks[len(blocks)-1]
				current.layer = parent.layer
				current.atRule = parent.atRule
			}
			if current.layer == "" {
				t.Errorf("%s: unlayered CSS rule: %s", path, current.selector)
			}
			checkCSSSelector(t, path, current.layer, current.selector)
			blocks = append(blocks, current)
		case css.DeclarationGrammar, css.CustomPropertyGrammar:
			if len(blocks) == 0 {
				continue
			}
			current := blocks[len(blocks)-1]
			property := strings.ToLower(strings.TrimSpace(string(data)))
			var value strings.Builder
			for _, token := range parser.Values() {
				value.Write(token.Data)
			}
			checkCSSDeclaration(t, path, current, property, value.String())
		case css.EndAtRuleGrammar, css.EndRulesetGrammar:
			if len(blocks) == 0 {
				t.Fatal("CSS parser closed a block that was never opened")
			}
			blocks = blocks[:len(blocks)-1]
		}
	}
	if len(blocks) != 0 {
		t.Errorf("CSS parser left %d blocks unclosed", len(blocks))
	}
	checkCSSCatalog(t, path, source)
}

var (
	cssIDSelector        = regexp.MustCompile(`#[-_a-zA-Z][-_a-zA-Z0-9]*`)
	cssClassSelector     = regexp.MustCompile(`\.([_a-zA-Z][-_a-zA-Z0-9]*)`)
	cssPseudoClass       = regexp.MustCompile(`:[_a-zA-Z][-_a-zA-Z0-9]*`)
	cssPseudoElement     = regexp.MustCompile(`::[_a-zA-Z][-_a-zA-Z0-9]*`)
	cssAttributeSelector = regexp.MustCompile(`\[[^\]]+\]`)
	cssTypeSelector      = regexp.MustCompile(`(?:^|[ >+~,])\s*([a-zA-Z][a-zA-Z0-9-]*)`)
	cssColorLiteral      = regexp.MustCompile(`(?i)(#[0-9a-f]{3,8}\b|(?:rgb|hsl)a?\s*\()`)
	cssLengthLiteral     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:-?\d*\.?\d+)(?:px|rem|em|ch)\b`)
	cssClassInMarkdown   = regexp.MustCompile(`\.([_a-zA-Z][-_a-zA-Z0-9]*)`)
)

func checkCSSSelector(t *testing.T, path, layer, selector string) {
	t.Helper()
	if cssIDSelector.MatchString(selector) {
		t.Errorf("%s: ID selector is forbidden: %s", path, selector)
	}
	for _, branch := range strings.Split(selector, ",") {
		classes := len(cssClassSelector.FindAllStringSubmatch(branch, -1))
		pseudoClasses := len(cssPseudoClass.FindAllString(branch, -1)) - len(cssPseudoElement.FindAllString(branch, -1)) - strings.Count(branch, ":not(") - strings.Count(branch, ":where(")
		attributes := len(cssAttributeSelector.FindAllString(branch, -1))
		ids := len(cssIDSelector.FindAllString(branch, -1))
		types := len(cssTypeSelector.FindAllStringSubmatch(branch, -1))
		if layer == "components" && !strings.HasPrefix(strings.TrimSpace(branch), ".") && !strings.HasPrefix(strings.TrimSpace(branch), ":where(") && !strings.HasPrefix(strings.TrimSpace(branch), ":is(") && !strings.HasPrefix(strings.TrimSpace(branch), ":not(") && !strings.HasPrefix(strings.TrimSpace(branch), "from") && !strings.HasPrefix(strings.TrimSpace(branch), "to") {
			t.Errorf("%s: component selectors must be rooted in a component class: %s", path, branch)
		}
		if layer == "components" && (ids > 0 || classes+pseudoClasses+attributes > 4 || types > 1) {
			t.Errorf("%s: component selector exceeds specificity (0,4,1): %s", path, branch)
		}
		if bareElementDescendant(branch) {
			t.Errorf("%s: descendant selector ends in a bare element under a component class: %s", path, branch)
		}
	}
}

func bareElementDescendant(selector string) bool {
	parts := strings.Fields(strings.TrimSpace(selector))
	if len(parts) < 2 {
		return false
	}
	subject := strings.TrimLeft(parts[len(parts)-1], ">+~")
	if subject == "" || strings.ContainsAny(subject, ".#[:*") {
		return false
	}
	if !regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*$`).MatchString(subject) {
		return false
	}
	parents := strings.Join(parts[:len(parts)-1], " ")
	if !cssClassSelector.MatchString(parents) {
		return false
	}
	owned := map[string]map[string]bool{
		"info-list":       {"dt": true, "dd": true},
		"stats-grid":      {"dt": true, "dd": true},
		"token-card-list": {"dt": true, "dd": true},
		"data-table":      {"th": true, "td": true},
		"data-table-sm":   {"th": true, "td": true},
		"toggle":          {"input": true, "label": true},
		"code-block":      {"pre": true},
	}
	for _, match := range cssClassSelector.FindAllStringSubmatch(parents, -1) {
		if owned[match[1]][subject] {
			return false
		}
	}
	return true
}

func checkCSSDeclaration(t *testing.T, path string, current struct {
	layer    string
	atRule   string
	selector string
}, property, value string) {
	t.Helper()
	lower := strings.ToLower(value)
	if strings.Contains(lower, "!important") && (current.layer != "utilities" || (!strings.Contains(current.atRule, "@media print") && !strings.Contains(current.atRule, "@media (prefers-reduced-motion:reduce)"))) {
		t.Errorf("%s: !important is only allowed in the print and reduced-motion utility blocks: %s", path, current.selector)
	}
	if current.layer == "tokens" {
		return
	}
	for _, logicalSizing := range []string{"inline-size", "block-size", "min-inline-size", "max-inline-size", "min-block-size", "max-block-size"} {
		if property == logicalSizing {
			t.Errorf("%s: sizing property %q must use physical width or height", path, property)
		}
	}
	for _, physical := range []string{"left", "right", "top", "bottom", "margin-left", "margin-right", "margin-top", "margin-bottom", "padding-left", "padding-right", "padding-top", "padding-bottom", "border-left", "border-right", "border-top", "border-bottom", "border-left-color", "border-right-color", "border-top-color", "border-bottom-color"} {
		if property == physical {
			t.Errorf("%s: physical property %q must use a logical property", path, property)
		}
	}
	if property == "float" && (strings.Contains(lower, "left") || strings.Contains(lower, "right")) {
		t.Errorf("%s: float must use inline-start/inline-end", path)
	}
	if property == "text-align" && (strings.Contains(lower, "left") || strings.Contains(lower, "right")) {
		t.Errorf("%s: text-align must use start/end", path)
	}
	if cssColorLiteral.MatchString(lower) || colorProperty(property) && namedColorLiteral(lower) {
		t.Errorf("%s: literal color outside tokens layer: %s: %s", path, property, value)
	}
	if cssLengthLiteral.MatchString(lower) && !allowedCSSSizeFallback(lower) {
		t.Errorf("%s: literal size outside tokens layer: %s: %s", path, property, value)
	}
}

func allowedCSSSizeFallback(value string) bool {
	for _, property := range []string{"--grid-min", "--stack-gap", "--cluster-gap", "--control-height", "--toast-duration", "--toast-duration-warning"} {
		if strings.Contains(value, "var("+property+",") {
			return true
		}
	}
	return false
}

func checkCSSAtRule(t *testing.T, path, rule string) {
	t.Helper()
	if !strings.HasPrefix(rule, "@media") || !strings.Contains(rule, "width") {
		return
	}
	allowed := map[string]bool{
		"@media (min-width:640px)":  true,
		"@media (min-width:768px)":  true,
		"@media (min-width:1024px)": true,
		"@media (min-width:1280px)": true,
	}
	if !allowed[rule] {
		t.Errorf("%s: use only named mobile-first breakpoints; found %s", path, rule)
	}
}

func colorProperty(property string) bool {
	return strings.Contains(property, "color") || property == "color" || property == "background" || property == "background-color" || property == "border" || strings.HasPrefix(property, "border-") || property == "outline"
}

func namedColorLiteral(value string) bool {
	for _, color := range []string{"black", "white", "red", "green", "blue", "gray", "grey", "orange", "purple", "yellow", "pink", "transparent"} {
		if regexp.MustCompile(`(^|\s)`+color+`($|\s|;)`).MatchString(value) && color != "transparent" {
			return true
		}
	}
	return false
}

func checkCSSCatalog(t *testing.T, path, source string) {
	t.Helper()
	allowed := map[string]bool{}
	for _, className := range strings.Fields(`theme-dark theme-light theme-auto btn btn-primary btn-secondary btn-danger btn-ghost btn-icon btn--block input input-sm input-lg form-group form-group-label form-group-help form-group-error toggle toggle-track toggle-thumb toggle-label toggle-help check check-box check-label tile tile-icon tile-label badge badge-ok badge-warning badge-error badge-info badge-neutral badge-production badge-development badge-debug alert alert-info alert-success alert-warning alert-error alert-title toast-container toast toast-success toast-info toast-warning toast-error toast-icon toast-message toast-progress toast-close toast-removing modal modal-header modal-body modal-actions panel-body table-wrapper table-wrapper-sm data-table data-table-sm nav-links nav-link nav-panel nav-toggle nav-overlay nav-checkbox nav-close site-header site-brand site-header-actions site-header-link site-footer footer-onion footer-i2p hub-list hub-item hub-link hub-title hub-desc info-list info-label info-value empty-state empty-state-lg empty-state-xl empty-state-icon empty-state-title empty-state-message site-banner site-banner-info site-banner-warning site-banner-error site-banner-success site-banner-icon site-banner-text site-banner-dismiss site-banner-close icon icon-sm icon-lg icon-xl container container-sm container-md container-lg stack stack-6 cluster grid section-card section-card--flush page-header breadcrumb form-actions visually-hidden text-start text-center text-end text-muted text-mono nowrap break-anywhere truncate mt-0 mt-1 mt-2 mt-3 mt-4 mt-6 mt-8 mb-0 mb-1 mb-2 mb-3 mb-4 mb-6 mb-8 gap-1 gap-2 gap-3 gap-4 gap-6 banner-dock cookie-banner cookie-banner-content cookie-message cookie-buttons policy-link btn-accept btn-decline status status-ok status-info status-warning status-error status-neutral status-banner status-text spinner code-block copy-btn copied copy-icon copy-text copy-value long-string onion-address i2p-address monospace-data ip-address api-token hash stats-grid feature-list feature-enabled feature-disabled node-list topbar sidebar admin-footer dropdown-item notification-bell profile-menu avatar theme-toggle-form theme-button skip-link search-form search-form-row filter-bar filter-bar-field filter-bar-toggle result-list result-list--grid result-item result-title result-meta result-desc result-actions pagination pagination-link pagination-info tag-list tag tag-link tag-form tag-meta tag-remove progress stat stat-label stat-value`) {
		allowed[className] = true
	}
	ideaPath := filepath.Clean(filepath.Join("..", "..", "IDEA.md"))
	if content, err := os.ReadFile(ideaPath); err == nil {
		lines := strings.Split(string(content), "\n")
		inComponents := false
		for _, line := range lines {
			if strings.HasPrefix(line, "### ") {
				inComponents = strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(line, "### ")), "UI components")
				continue
			}
			if inComponents {
				for _, match := range cssClassInMarkdown.FindAllStringSubmatch(line, -1) {
					allowed[match[1]] = true
				}
			}
		}
	}
	parser := css.NewParser(parse.NewInputString(source), false)
	for {
		grammar, _, data := parser.Next()
		if grammar == css.ErrorGrammar || grammar == css.BeginRulesetGrammar {
			if grammar == css.ErrorGrammar && parser.Err() != io.EOF {
				t.Fatalf("%s: parse stylesheet for class catalog: %v", path, parser.Err())
			}
			if grammar == css.ErrorGrammar {
				break
			}
			selector := strings.Builder{}
			selector.Write(data)
			for _, token := range parser.Values() {
				selector.Write(token.Data)
			}
			for _, match := range cssClassSelector.FindAllStringSubmatch(selector.String(), -1) {
				if !allowed[match[1]] && !strings.HasPrefix(match[1], "page-") {
					t.Errorf("%s: class .%s is not in the shared or IDEA component catalog", path, match[1])
				}
			}
		}
	}
}

func TestDefinedControlsUseStrongBorderToken(t *testing.T) {
	content, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	stylesheet := string(content)
	for _, control := range []struct {
		selector string
		border   string
	}{
		{".cookie-banner .btn-decline,\n.cookie-banner .btn-accept {", "border: var(--border-width) solid var(--color-border-strong);"},
		{".input {", "border: var(--border-width) solid var(--color-border-strong);"},
		{".check-box {", "border: var(--border-width) solid var(--color-border-strong);"},
		{".tile {", "border: var(--border-width) solid var(--color-border-strong);"},
		{".toggle-track {", "var(--color-border-strong)"},
	} {
		start := strings.Index(stylesheet, control.selector)
		if start < 0 {
			t.Errorf("component stylesheet is missing control selector %q", control.selector)
			continue
		}
		end := strings.Index(stylesheet[start:], "}")
		if end < 0 || !strings.Contains(stylesheet[start:start+end], control.border) {
			t.Errorf("%s does not use the strong control border token", strings.TrimSpace(control.selector))
		}
	}
}

func TestPublicPageStylesheetLinksMatchLayerOrder(t *testing.T) {
	base, err := EmbeddedFiles.ReadFile("template/layout/base.tmpl")
	if err != nil {
		t.Fatalf("read base template: %v", err)
	}
	baseText := string(base)
	assets := []string{"/static/css/common.css", "/static/css/runtime.css", "/static/css/components.css", "/static/css/public.css"}
	last := -1
	for _, asset := range assets {
		position := strings.Index(baseText, asset)
		if position < 0 {
			t.Fatalf("base template does not link %s", asset)
		}
		if position <= last {
			t.Fatalf("stylesheet %s is out of cascade order", asset)
		}
		last = position
	}
	worker, err := EmbeddedFiles.ReadFile("static/sw.js")
	if err != nil {
		t.Fatalf("read service worker: %v", err)
	}
	workerText := string(worker)
	for _, asset := range []string{assets[0], assets[2], assets[3]} {
		cacheEntry := "${appPath('" + asset + "')}?v=${CACHE_VERSION}"
		if !strings.Contains(workerText, cacheEntry) {
			t.Errorf("service worker does not precache %s", asset)
		}
	}
	for _, generated := range []string{"runtime.css", "swagger-theme.css", "graphql-theme.css"} {
		if strings.Contains(workerText, generated) {
			t.Errorf("service worker must not precache generated stylesheet %s", generated)
		}
	}
	if strings.Contains(baseText, "docs-tools.css") {
		t.Error("base template still links the hand-written docs-tools stylesheet")
	}
	for _, check := range []struct {
		page, vendor, generated string
	}{
		{"template/page/api-docs.tmpl", "/static/vendor/swagger-ui/5.34.1/swagger-ui.css", "/static/css/swagger-theme.css"},
		{"template/page/graphql-docs.tmpl", "/static/vendor/graphiql/4.0.0/graphiql.min.css", "/static/css/graphql-theme.css"},
	} {
		vendorAt := strings.Index(baseText, check.vendor)
		generatedAt := strings.Index(baseText, check.generated)
		if vendorAt < 0 || generatedAt < 0 || generatedAt <= vendorAt {
			t.Errorf("%s stylesheet must load its generated theme after its vendor stylesheet", check.page)
		}
		page, err := EmbeddedFiles.ReadFile(check.page)
		if err != nil {
			t.Fatalf("read page template %s: %v", check.page, err)
		}
		if strings.Contains(string(page), `class="docs-tool"`) || !strings.Contains(string(page), `class="theme-{{.Theme}}"`) || !strings.Contains(string(page), `class="section-card"`) {
			t.Errorf("%s must use the shared section-card and server-rendered theme class", check.page)
		}
	}
}
