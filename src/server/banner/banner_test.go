package banner

import (
	"strings"
	"testing"
)

func TestRenderServerStartupBannerLayouts(t *testing.T) {
	info := ServerBannerInfo{
		AppName: "Jokes API", Version: "1.2.3", AppMode: "production",
		RunningAs: "jokes jokes", GlobalIP: "203.0.113.10", ListenPort: "8080",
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
		{name: "boxed", width: 120, emojis: true, want: []string{"🚀 📦 Jokes API: 1.2.3", "running as: jokes jokes", "203.0.113.10:8080", "http://example.onion", "started on January 05"}, unwant: []string{"_  _  ___"}, maxLineLen: 120},
		{name: "large", width: 70, emojis: true, want: []string{"Jokes API: 1.2.3", "running as:", "203.0.113.10:8080", "http://example.onion", "started on January 05"}, maxLineLen: 70},
		{name: "medium", width: 50, emojis: true, want: []string{"Jokes API: 1.2.3", "running as:", "203.0.113.10:8080", "http://example.onion", "started on January 05"}, maxLineLen: 50},
		{name: "small", width: 30, emojis: true, want: []string{"Jokes API", "https://jokes"}, unwant: []string{"example.onion", "January"}, maxLineLen: 30},
		{name: "plain", width: 80, emojis: false, want: []string{"Jokes API: 1.2.3", "mode: production", "running as: jokes jokes", "listening on: 203.0.113.10:8080", "http://example.onion", "started on January 05"}, unwant: []string{"🚀", "🌐"}, maxLineLen: 80},
		{name: "plain overrides small width", width: 20, emojis: false, want: []string{"Jokes API: 1.2.3", "mode: production", "started on"}, unwant: []string{"[SETUP]", "🚀"}, maxLineLen: 20},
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
	for _, test := range []struct {
		width  int
		emojis bool
		want   string
	}{
		{width: 120, emojis: true, want: "token: adm_secret (shown once)"},
		{width: 70, emojis: true, want: "token: adm_secret (shown once)"},
		{width: 50, emojis: true, want: "token: adm_secret (shown once)"},
		{width: 30, emojis: true, want: "adm_secret"},
		{width: 80, emojis: false, want: "token: adm_secret (shown once)"},
	} {
		output := RenderServerStartupBanner(info, test.width, test.emojis, false)
		if !strings.Contains(output, test.want) || strings.Count(output, "adm_secret") != 1 {
			t.Fatalf("banner token disclosure at width %d = %q; want one %q", test.width, output, test.want)
		}
	}
	info.SetupRequired = false
	if output := RenderServerStartupBanner(info, 80, false, false); strings.Contains(output, "adm_secret") {
		t.Fatalf("banner disclosed a token not generated on this start: %s", output)
	}
}
