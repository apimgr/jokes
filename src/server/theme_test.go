package server

import (
	"strings"
	"testing"
)

func TestRenderRuntimeCSSUsesValidatedAccentAndConfigurationStamp(t *testing.T) {
	content, firstTag, ok := RenderRuntimeCSS(RuntimeStyleSettings{Position: "bottom-left", Accent: "#808080", ToastDuration: 3, WarningDuration: 5})
	if !ok {
		t.Fatal("valid runtime settings did not produce CSS")
	}
	stylesheet := string(content)
	for _, required := range []string{"@layer tokens", "--toast-inset-block-start: auto", "--toast-inset-inline-end: var(--space-4)", "--toast-duration: 3s", "--toast-duration-warning: 5s", "html.theme-light", "html.theme-auto"} {
		if !strings.Contains(stylesheet, required) {
			t.Errorf("runtime stylesheet does not contain %q", required)
		}
	}
	_, changedTag, _ := RenderRuntimeCSS(RuntimeStyleSettings{Position: "bottom-left", Accent: "#808080", ToastDuration: 4, WarningDuration: 5})
	if firstTag == changedTag {
		t.Fatal("runtime content tag did not change when its configuration changed")
	}
}

func TestRenderRuntimeCSSOmitsInvalidAccent(t *testing.T) {
	content, _, ok := RenderRuntimeCSS(RuntimeStyleSettings{Accent: "not-a-color"})
	if ok || len(content) != 0 {
		t.Fatalf("invalid-only runtime accent generated CSS: %q", content)
	}
}

func TestAccentContrastAdjustmentMeetsThreshold(t *testing.T) {
	accent, ok := parseAccent("#808080")
	if !ok {
		t.Fatal("test accent did not parse")
	}
	darkBackground, _ := parseAccent("#282a36")
	lightBackground, _ := parseAccent("#ffffff")
	if ratio := contrastRatio(accessibleAccent(accent, darkBackground, true), darkBackground); ratio < 4.5 {
		t.Errorf("adjusted dark accent contrast = %.2f, want at least 4.5", ratio)
	}
	if ratio := contrastRatio(accessibleAccent(accent, lightBackground, false), lightBackground); ratio < 4.5 {
		t.Errorf("adjusted light accent contrast = %.2f, want at least 4.5", ratio)
	}
}
