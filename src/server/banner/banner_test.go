package banner

import (
	"strings"
	"testing"
)

func TestRenderServerStartupBannerLayouts(t *testing.T) {
	info := ServerBannerInfo{
		AppName: "Jokes API", Version: "1.2.3", AppMode: "production",
		StartupDatetime: "January 05, 2026 at 14:03:07 UTC",
		URLs:            []string{"https://jokes.example.test:8443/api/"},
		OnionAddress:    "example.onion", Lang: "en",
	}
	tests := []struct {
		name       string
		width      int
		emojis     bool
		want       []string
		unwant     []string
		maxLineLen int
	}{
		{name: "full", width: 80, emojis: true, want: []string{"Jokes API v1.2.3", "Listening on", "Started", "example.onion"}, maxLineLen: 80},
		{name: "compact", width: 60, emojis: true, want: []string{"Jokes API v1.2.3", "Listening on", "example.onion"}, maxLineLen: 60},
		{name: "minimal", width: 40, emojis: true, want: []string{"Jokes API 1.2.3", "production", "jokes.example.test:8443"}, unwant: []string{"example.onion", "January"}, maxLineLen: 40},
		{name: "micro", width: 20, emojis: true, want: []string{"Jokes API :8443"}, unwant: []string{"example.onion", "January"}, maxLineLen: 20},
		{name: "plain", width: 80, emojis: false, want: []string{"Jokes API v1.2.3", "Mode: production", "Listening on:", "https://jokes.example.test:8443/api/"}, unwant: []string{"🚀", "🌐", "Started", "example.onion", "┌"}, maxLineLen: 80},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			output := RenderServerStartupBanner(info, test.width, test.emojis, false)
			for _, value := range test.want {
				if !strings.Contains(output, value) {
					t.Errorf("banner does not contain %q: %s", value, output)
				}
			}
			for _, value := range test.unwant {
				if strings.Contains(output, value) {
					t.Errorf("banner unexpectedly contains %q: %s", value, output)
				}
			}
			for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
				if len([]rune(line)) > test.maxLineLen {
					t.Errorf("banner line exceeds %d columns: %q", test.maxLineLen, line)
				}
			}
		})
	}
}

func TestRenderServerStartupBannerSetupTokenLayout(t *testing.T) {
	info := ServerBannerInfo{AppName: "Jokes", Version: "test", SetupToken: "adm_secret", SetupRequired: true}
	for _, width := range []int{80, 60} {
		output := RenderServerStartupBanner(info, width, true, false)
		if !strings.Contains(output, "adm_secret") {
			t.Fatalf("full/compact banner omitted setup token at width %d", width)
		}
	}
	for _, width := range []int{40, 20} {
		output := RenderServerStartupBanner(info, width, true, false)
		if strings.Contains(output, "adm_secret") {
			t.Fatalf("minimal/micro banner included extras at width %d", width)
		}
		if width == 20 && !strings.Contains(output, "[SETUP]") {
			t.Fatalf("micro first-run banner omitted setup indicator: %s", output)
		}
	}
}
