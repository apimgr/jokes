package banner

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/apimgr/jokes/src/common/terminal"
)

func TestRenderStartupBannerRespondsToTerminalSize(t *testing.T) {
	configuration := BannerConfig{AppName: "jokes-cli", Version: "1.2.3", AppMode: "production", URLs: []string{"https://jokes.example.test"}}
	for _, test := range []struct {
		name string
		size terminal.TerminalSize
		want string
	}{
		{name: "standard", size: terminal.TerminalSize{Cols: 80, Rows: 24, Mode: terminal.SizeModeStandard}, want: "https://jokes.example.test"},
		{name: "compact", size: terminal.TerminalSize{Cols: 60, Rows: 20, Mode: terminal.SizeModeCompact}, want: "https://jokes.example.test"},
		{name: "minimal", size: terminal.TerminalSize{Cols: 40, Rows: 12, Mode: terminal.SizeModeMinimal}, want: "https://jokes.example.test"},
		{name: "micro", size: terminal.TerminalSize{Cols: 39, Rows: 9, Mode: terminal.SizeModeMicro}, want: "jokes-cli https://jokes.example.test"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := RenderStartupBanner(configuration, test.size)
			if !strings.Contains(got, test.want) {
				t.Fatalf("banner = %q, want it to include %q", got, test.want)
			}
			if strings.Contains(got, "+-") || strings.Contains(got, "Diagnostics:") {
				t.Fatalf("banner contains a forbidden ASCII logo or separate debug line: %q", got)
			}
		})
	}
}

func TestResponsiveBannerUsesTerminalCellWidth(t *testing.T) {
	output := RenderResponsiveBanner(ResponsiveConfig{
		Lines:  []ResponsiveLine{{Icon: "🚀", Text: strings.Repeat("界", 38)}},
		Emojis: true,
	}, terminal.TerminalSize{Cols: 80, Rows: 24, Mode: terminal.SizeModeStandard})
	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if got := lipgloss.Width(line); got > 80 {
			t.Fatalf("banner line uses %d terminal cells, want at most 80: %q", got, line)
		}
	}
}

func TestRenderStartupBannerRedactsURLCredentials(t *testing.T) {
	configuration := BannerConfig{AppName: "jokes-cli", Version: "1.2.3", URLs: []string{"https://user:secret@example.test/?token=secret-value"}}
	got := RenderStartupBanner(configuration, terminal.TerminalSize{Cols: 80, Rows: 24, Mode: terminal.SizeModeStandard})
	if strings.Contains(got, "secret") || strings.Contains(got, "secret-value") || !strings.Contains(got, "token=%5Bredacted%5D") {
		t.Fatalf("banner URL was not safely redacted: %q", got)
	}
}
