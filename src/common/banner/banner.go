package banner

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/terminal"
)

// BannerConfig contains the client-facing startup information shared by the
// client, TUI, and GUI builds.
type BannerConfig struct {
	AppName string
	Version string
	AppMode string
	Debug   bool
	URLs    []string
}

// ResponsiveLine is one logical line in a shared responsive banner.
type ResponsiveLine struct {
	Icon string
	Text string
}

// ResponsiveConfig supplies ordered lines and the reduced small-terminal form.
type ResponsiveConfig struct {
	Lines  []ResponsiveLine
	Small  []string
	Colors bool
	Emojis bool
}

// PrintStartupBanner writes the responsive startup banner to stdout.
func PrintStartupBanner(configuration BannerConfig) {
	_, _ = io.WriteString(display.NewPlainOutputWriter(os.Stdout), RenderStartupBanner(configuration, terminal.GetTerminalSize())+"\n")
}

// RenderStartupBanner returns a banner sized for the supplied terminal.
func RenderStartupBanner(configuration BannerConfig, size terminal.TerminalSize) string {
	name := strings.TrimSpace(configuration.AppName)
	if name == "" {
		name = filepath.Base(os.Args[0])
	}
	version := strings.TrimSpace(configuration.Version)
	if version == "" {
		version = "dev"
	}
	mode := strings.TrimSpace(configuration.AppMode)
	if mode == "" {
		mode = "production"
	}
	urls := safeURLs(configuration.URLs)
	debugMode := mode
	if configuration.Debug {
		debugMode += " [debugging]"
	}
	lines := []ResponsiveLine{{Text: fmt.Sprintf("%s v%s", name, version)}, {Text: "Mode: " + debugMode}}
	for _, address := range urls {
		lines = append(lines, ResponsiveLine{Text: address})
	}
	small := []string{name}
	if len(urls) > 0 {
		firstLine := name + " " + urls[0]
		if lipgloss.Width(firstLine) <= size.Cols {
			small = []string{firstLine}
		} else {
			small = append(small, urls[0])
		}
	}
	return RenderResponsiveBanner(ResponsiveConfig{Lines: lines, Small: small, Emojis: true}, size)
}

// RenderResponsiveBanner renders ordered content with the shared four-width layout.
func RenderResponsiveBanner(configuration ResponsiveConfig, size terminal.TerminalSize) string {
	width := size.Cols
	if width < 1 {
		width = 80
	}
	plain := func() []string {
		result := make([]string, 0, len(configuration.Lines))
		for _, line := range configuration.Lines {
			result = append(result, strings.TrimSpace(line.Text))
		}
		return result
	}
	if !configuration.Emojis {
		return renderResponsiveLines(plain(), width, configuration.Colors)
	}
	if width < 40 {
		return renderResponsiveLines(configuration.Small, width, false)
	}
	if width < 60 {
		return renderResponsiveLines(plain(), width, configuration.Colors)
	}
	lines := make([]string, 0, len(configuration.Lines))
	for _, line := range configuration.Lines {
		text := strings.TrimSpace(line.Text)
		if line.Icon != "" {
			text = line.Icon + " " + text
		}
		lines = append(lines, text)
	}
	if width < 80 || !responsiveBoxFits(lines, width) {
		return renderResponsiveLines(lines, width, configuration.Colors)
	}
	return renderResponsiveBox(lines, width, configuration.Colors)
}

func renderResponsiveLines(lines []string, width int, colors bool) string {
	for index, line := range lines {
		lines[index] = wrapResponsiveLine(line, width)
	}
	if colors && len(lines) > 0 {
		lines[0] = "\x1b[1;36m" + lines[0] + "\x1b[0m"
	}
	return strings.Join(lines, "\n")
}

func responsiveBoxFits(lines []string, width int) bool {
	maxWidth := 0
	for _, line := range lines {
		if length := lipgloss.Width(line); length > maxWidth {
			maxWidth = length
		}
	}
	return maxWidth+4 <= width
}

func renderResponsiveBox(lines []string, width int, colors bool) string {
	maxWidth := 0
	for _, line := range lines {
		if length := lipgloss.Width(line); length > maxWidth {
			maxWidth = length
		}
	}
	boxWidth := maxWidth + 4
	if boxWidth > width {
		return renderResponsiveLines(lines, width, colors)
	}
	border := strings.Repeat("─", boxWidth-2)
	boxed := []string{"╭" + border + "╮"}
	for _, line := range lines {
		padding := boxWidth - 4 - lipgloss.Width(line)
		boxed = append(boxed, "│  "+line+strings.Repeat(" ", padding)+"  │")
	}
	boxed = append(boxed, "╰"+border+"╯")
	if colors {
		for index := range boxed {
			boxed[index] = "\x1b[1;36m" + boxed[index] + "\x1b[0m"
		}
	}
	return strings.Join(boxed, "\n")
}

func wrapResponsiveLine(value string, width int) string {
	if width < 1 {
		return ""
	}
	var lines []string
	for lipgloss.Width(value) > width {
		runes := []rune(value)
		cut, lastSpace := 0, -1
		for index := range runes {
			if lipgloss.Width(string(runes[:index+1])) > width {
				break
			}
			cut = index + 1
			if runes[index] == ' ' {
				lastSpace = index
			}
		}
		if cut == 0 {
			cut = 1
		} else if lastSpace > 0 {
			cut = lastSpace
		}
		lines = append(lines, strings.TrimRight(string(runes[:cut]), " "))
		value = strings.TrimLeft(string(runes[cut:]), " ")
	}
	lines = append(lines, value)
	return strings.Join(lines, "\n")
}

func safeURLs(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		parsed, err := url.Parse(strings.TrimSpace(value))
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			continue
		}
		parsed.User = nil
		query := parsed.Query()
		for key := range query {
			switch strings.ToLower(key) {
			case "token", "session", "code", "key", "password", "secret", "auth", "pwd", "api_key", "apikey", "access_token", "refresh_token":
				query.Set(key, "[redacted]")
			}
		}
		parsed.RawQuery = query.Encode()
		result = append(result, parsed.String())
	}
	return result
}
