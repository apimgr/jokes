package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/common/theme"
)

var runtimeStyleState struct {
	sync.RWMutex
	settings RuntimeStyleSettings
}

// RuntimeStyleSettings contains the configuration values that affect runtime.css.
// The caller passes the effective, validated configuration so this package does
// not maintain a second copy of configuration defaults.
type RuntimeStyleSettings struct {
	Position        string
	Accent          string
	ToastDuration   int
	WarningDuration int
}

// SetRuntimeStyleSettings atomically updates the settings used to render runtime.css.
func SetRuntimeStyleSettings(settings RuntimeStyleSettings) {
	runtimeStyleState.Lock()
	runtimeStyleState.settings = settings
	runtimeStyleState.Unlock()
}

func currentRuntimeStyleSettings() RuntimeStyleSettings {
	runtimeStyleState.RLock()
	defer runtimeStyleState.RUnlock()
	return runtimeStyleState.settings
}

// RuntimeStyleStamp changes whenever a runtime stylesheet input changes.
func RuntimeStyleStamp() string {
	_, etag, ok := RenderRuntimeCSS(currentRuntimeStyleSettings())
	if !ok {
		return ""
	}
	return AssetStamp + "-" + strings.Trim(etag, `"`)
}

// ServeRuntimeCSS serves the current configuration-derived stylesheet.
func ServeRuntimeCSS(w http.ResponseWriter, request *http.Request) {
	content, etag, ok := RenderRuntimeCSS(currentRuntimeStyleSettings())
	if !ok {
		http.NotFound(w, request)
		return
	}
	serveGeneratedCSS(w, request, content, etag, AssetStamp+"-"+strings.Trim(etag, `"`))
}

// ServeGeneratedCSS serves a build-derived stylesheet with content validation.
func ServeGeneratedCSS(w http.ResponseWriter, request *http.Request, content []byte) {
	if len(content) == 0 {
		http.NotFound(w, request)
		return
	}
	digest := sha256.Sum256(content)
	etag := `"` + hex.EncodeToString(digest[:]) + `"`
	serveGeneratedCSS(w, request, content, etag, AssetStamp)
}

func serveGeneratedCSS(w http.ResponseWriter, request *http.Request, content []byte, etag, stamp string) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("ETag", etag)
	if request.URL.Query().Get("v") == stamp {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
		if requestMatchesETag(request, etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
}

func requestMatchesETag(request *http.Request, etag string) bool {
	for _, candidate := range strings.Split(request.Header.Get("If-None-Match"), ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

// RenderRuntimeCSS returns generated token overrides and their stable content
// tag. An empty accent means that the operator did not configure an override.
func RenderRuntimeCSS(settings RuntimeStyleSettings) ([]byte, string, bool) {
	accent, ok := parseAccent(settings.Accent)
	if !ok && settings.Position == "" && settings.ToastDuration == 0 && settings.WarningDuration == 0 {
		return nil, "", false
	}
	positionTokens := map[string][4]string{
		"top-right":    {"var(--space-4)", "auto", "auto", "var(--space-4)"},
		"top-left":     {"var(--space-4)", "var(--space-4)", "auto", "auto"},
		"bottom-right": {"auto", "auto", "var(--space-4)", "var(--space-4)"},
		"bottom-left":  {"auto", "var(--space-4)", "var(--space-4)", "auto"},
	}
	position, validPosition := positionTokens[settings.Position]
	if !validPosition {
		position = positionTokens["top-right"]
	}
	darkBackground, _ := parseAccent(theme.ThemePaletteDark.Background)
	lightBackground, _ := parseAccent(theme.ThemePaletteLight.Background)
	css := `@layer tokens {
:root {
  --toast-inset-block-start: %s;
  --toast-inset-inline-end: %s;
  --toast-inset-block-end: %s;
  --toast-inset-inline-start: %s;
  --toast-duration: %ds;
  --toast-duration-warning: %ds;
}
`
	if ok {
		dark := accessibleAccent(accent, darkBackground, true)
		light := accessibleAccent(accent, lightBackground, false)
		css += fmt.Sprintf(`:root {
  --color-primary: %s;
  --color-primary-bg: %s;
}
html.theme-light {
  --color-primary: %s;
  --color-primary-bg: %s;
}
@media (prefers-color-scheme: light) {
  html.theme-auto {
    --color-primary: %s;
    --color-primary-bg: %s;
  }
}
		`, dark.hex(), rgba(dark, 0.15), light.hex(), rgba(light, 0.12), light.hex(), rgba(light, 0.12))
	}
	css += "}\n"
	css = fmt.Sprintf(css, position[0], position[1], position[2], position[3], settings.ToastDuration, settings.WarningDuration)
	content := []byte(css)
	digest := sha256.Sum256(append(append([]byte(nil), content...), []byte(fmt.Sprintf("\x00%s\x00%d\x00%d", settings.Position, settings.ToastDuration, settings.WarningDuration))...))
	return content, `"` + hex.EncodeToString(digest[:]) + `"`, true
}

type rgb struct{ r, g, b uint8 }

func parseAccent(value string) (rgb, bool) {
	value = strings.TrimSpace(value)
	if len(value) != 7 || value[0] != '#' {
		return rgb{}, false
	}
	parsed, err := strconv.ParseUint(value[1:], 16, 24)
	if err != nil {
		return rgb{}, false
	}
	return rgb{uint8(parsed >> 16), uint8(parsed >> 8), uint8(parsed)}, true
}

func (color rgb) hex() string { return fmt.Sprintf("#%02x%02x%02x", color.r, color.g, color.b) }

func rgba(color rgb, alpha float64) string {
	return fmt.Sprintf("rgb(%d %d %d / %.2f)", color.r, color.g, color.b, alpha)
}

func accessibleAccent(original, background rgb, lighten bool) rgb {
	if contrastRatio(original, background) >= 4.5 {
		return original
	}
	h, s, l := rgbToHSL(original)
	for step := 1; step <= 100; step++ {
		next := l + float64(step)/100
		if !lighten {
			next = l - float64(step)/100
		}
		if next < 0 || next > 1 {
			break
		}
		candidate := hslToRGB(h, s, next)
		if contrastRatio(candidate, background) >= 4.5 {
			return candidate
		}
	}
	return original
}

func contrastRatio(foreground, background rgb) float64 {
	luminance := func(color rgb) float64 {
		channel := func(value uint8) float64 {
			v := float64(value) / 255
			if v <= 0.04045 {
				return v / 12.92
			}
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		return 0.2126*channel(color.r) + 0.7152*channel(color.g) + 0.0722*channel(color.b)
	}
	a, b := luminance(foreground), luminance(background)
	if a < b {
		a, b = b, a
	}
	return (a + 0.05) / (b + 0.05)
}

func rgbToHSL(color rgb) (float64, float64, float64) {
	r, g, b := float64(color.r)/255, float64(color.g)/255, float64(color.b)/255
	maxValue, minValue := math.Max(r, math.Max(g, b)), math.Min(r, math.Min(g, b))
	h, l := 0.0, (maxValue+minValue)/2
	if maxValue == minValue {
		return h, 0, l
	}
	delta := maxValue - minValue
	s := delta / (1 - math.Abs(2*l-1))
	switch maxValue {
	case r:
		h = math.Mod((g-b)/delta, 6)
	case g:
		h = (b-r)/delta + 2
	default:
		h = (r-g)/delta + 4
	}
	h *= 60
	if h < 0 {
		h += 360
	}
	return h, s, l
}

func hslToRGB(h, s, l float64) rgb {
	c := (1 - math.Abs(2*l-1)) * s
	x := c * (1 - math.Abs(math.Mod(h/60, 2)-1))
	m := l - c/2
	var r, g, b float64
	switch {
	case h < 60:
		r, g = c, x
	case h < 120:
		r, g = x, c
	case h < 180:
		g, b = c, x
	case h < 240:
		g, b = x, c
	case h < 300:
		r, b = x, c
	default:
		r, b = c, x
	}
	return rgb{uint8(math.Round((r + m) * 255)), uint8(math.Round((g + m) * 255)), uint8(math.Round((b + m) * 255))}
}
