// Package banner renders the server's startup banner without writing to logs.
package banner

import (
	"strings"

	"charm.land/lipgloss/v2"
	commonbanner "github.com/apimgr/jokes/src/common/banner"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/common/terminal"
)

// ServerBannerInfo contains values resolved by the startup flow.
type ServerBannerInfo struct {
	AppName         string
	Version         string
	AppMode         string
	RunningAs       string
	GlobalIP        string
	ListenPort      string
	StartupDatetime string
	URLs            []string
	OnionAddress    string
	I2PAddress      string
	SMTPAddress     string
	SetupToken      string
	SetupRequired   bool
	Lang            string
}

// RenderServerStartupBanner builds a complete banner as one string.
func RenderServerStartupBanner(info ServerBannerInfo, width int, emojis, colors bool) string {
	if width <= 0 {
		width = 80
	}
	name := cleanLine(info.AppName)
	version := cleanLine(info.Version)
	if name == "" {
		name = "Server"
	}
	if version == "" {
		version = "unknown"
	}
	urls := cleanURLs(info.URLs)
	lines := bannerLines(info, name, version, urls)
	small := []string{name}
	if len(urls) > 0 {
		firstLine := name + " " + urls[0]
		if lipgloss.Width(firstLine) <= width {
			small = []string{firstLine}
		} else {
			small = append(small, urls[0])
		}
	}
	if info.SetupRequired && info.SetupToken != "" {
		small = append(small, cleanLine(info.SetupToken))
	}
	sharedLines := make([]commonbanner.ResponsiveLine, 0, len(lines))
	for _, line := range lines {
		sharedLines = append(sharedLines, commonbanner.ResponsiveLine{Icon: line.icon, Text: line.text})
	}
	return commonbanner.RenderResponsiveBanner(commonbanner.ResponsiveConfig{
		Lines: sharedLines, Small: small, Emojis: emojis, Colors: colors,
	}, terminal.TerminalSize{Cols: width, Mode: terminal.ModeForSize(width, 24)}) + "\n"
}

type line struct{ icon, text string }

func bannerLines(info ServerBannerInfo, name, version string, urls []string) []line {
	lines := []line{{icon: "🚀 📦", text: name + ": " + version}}
	mode := label(info.Lang, "mode") + ": " + cleanLine(info.AppMode)
	modeIcon := "🔒"
	if strings.HasPrefix(strings.ToLower(info.AppMode), "development") || strings.HasPrefix(strings.ToLower(info.AppMode), "debug") {
		modeIcon = "🔧"
	}
	lines = append(lines, line{icon: modeIcon, text: mode})
	if info.RunningAs != "" {
		lines = append(lines, line{icon: "👤", text: label(info.Lang, "running_as") + ": " + cleanLine(info.RunningAs)})
	}
	if info.GlobalIP != "" && info.ListenPort != "" {
		address := netHostPort(info.GlobalIP, info.ListenPort)
		lines = append(lines, line{icon: "📡", text: label(info.Lang, "listening") + ": " + address})
	}
	if info.OnionAddress != "" {
		lines = append(lines, line{icon: "🧅", text: "http://" + cleanLine(info.OnionAddress)})
	}
	if info.I2PAddress != "" {
		lines = append(lines, line{icon: "🔗", text: "http://" + cleanLine(info.I2PAddress)})
	}
	if info.SMTPAddress != "" {
		lines = append(lines, line{icon: "📧", text: label(info.Lang, "smtp") + ": " + cleanLine(info.SMTPAddress)})
	}
	for _, address := range urls {
		lines = append(lines, line{icon: "🌐", text: address})
	}
	if token := setupTokenLine(info); token != "" {
		lines = append(lines, line{icon: "🔑", text: token})
	}
	if info.StartupDatetime != "" {
		lines = append(lines, line{icon: "✅", text: label(info.Lang, "started") + " " + cleanLine(info.StartupDatetime)})
	}
	return lines
}

func setupTokenLine(info ServerBannerInfo) string {
	if !info.SetupRequired || info.SetupToken == "" {
		return ""
	}
	return cliLabel(info.Lang, "banner_admin_token_label") + ": " + cleanLine(info.SetupToken) + " (" + cliLabel(info.Lang, "banner_shown_once") + ")"
}

func label(language, key string) string {
	keys := map[string]string{
		"mode":       "running_in_mode_label",
		"running_as": "banner_running_as_label",
		"listening":  "banner_listening_label",
		"smtp":       "banner_smtp_label",
		"started":    "banner_started_label",
	}
	if messageKey := keys[key]; messageKey != "" {
		return cliLabel(language, messageKey)
	}
	return i18n.T(language, "server_cli.banner."+key)
}

func cliLabel(language, key string) string {
	return i18n.T(language, "cli."+key)
}

func cleanURLs(values []string) []string {
	cleaned := make([]string, 0, len(values))
	for _, value := range values {
		value = cleanLine(value)
		if value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return cleaned
}

func cleanLine(value string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(strings.ReplaceAll(value, "\r", " "), "\n", " ")), " ")
}

func netHostPort(host, port string) string {
	host = strings.TrimSpace(host)
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	return host + ":" + strings.TrimSpace(port)
}
