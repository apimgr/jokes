package banner

import (
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/terminal"
)

func TestRenderStartupBannerRespondsToTerminalSize(t *testing.T) {
	configuration := BannerConfig{AppName: "jokes-cli", Version: "1.2.3", AppMode: "production", URLs: []string{"https://jokes.example.test"}}
	for _, test := range []struct {
		name string
		size terminal.TerminalSize
		want string
	}{
		{name: "standard", size: terminal.TerminalSize{Cols: 80, Rows: 24, Mode: terminal.SizeModeStandard}, want: "Server: https://jokes.example.test"},
		{name: "compact", size: terminal.TerminalSize{Cols: 60, Rows: 20, Mode: terminal.SizeModeCompact}, want: "https://jokes.example.test"},
		{name: "minimal", size: terminal.TerminalSize{Cols: 40, Rows: 12, Mode: terminal.SizeModeMinimal}, want: "https://jokes.example.test"},
		{name: "micro", size: terminal.TerminalSize{Cols: 39, Rows: 9, Mode: terminal.SizeModeMicro}, want: "jokes-cli v1.2.3"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := RenderStartupBanner(configuration, test.size)
			if !strings.Contains(got, test.want) {
				t.Fatalf("banner = %q, want it to include %q", got, test.want)
			}
		})
	}
}

func TestRenderStartupBannerRedactsURLCredentials(t *testing.T) {
	configuration := BannerConfig{AppName: "jokes-cli", Version: "1.2.3", URLs: []string{"https://user:secret@example.test/?token=secret-value"}}
	got := RenderStartupBanner(configuration, terminal.TerminalSize{Cols: 80, Rows: 24, Mode: terminal.SizeModeStandard})
	if strings.Contains(got, "secret") || strings.Contains(got, "secret-value") || !strings.Contains(got, "token=%5Bredacted%5D") {
		t.Fatalf("banner URL was not safely redacted: %q", got)
	}
}
