// Package banner renders the server's startup banner without writing to logs.
package banner

import (
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/apimgr/jokes/src/common/i18n"
)

// ServerBannerInfo contains values resolved by the startup flow.
type ServerBannerInfo struct {
	AppName         string
	Version         string
	AppMode         string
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
	if !emojis {
		return renderPlain(info, name, version, urls, width)
	}
	switch {
	case width >= 80:
		return renderFull(info, name, version, urls, width, colors)
	case width >= 60:
		return renderCompact(info, name, version, urls, width, colors)
	case width >= 40:
		return renderMinimal(info, name, version, urls, width)
	default:
		return renderMicro(info, name, urls, width)
	}
}

func renderPlain(info ServerBannerInfo, name, version string, urls []string, width int) string {
	lines := []string{fitLine(name+" v"+version, width), fitLine(label(info.Lang, "mode")+": "+cleanLine(info.AppMode), width)}
	for _, address := range urls {
		lines = append(lines, wrapLine(label(info.Lang, "listening")+": "+address, width))
	}
	return strings.Join(lines, "\n") + "\n\n"
}

func renderFull(info ServerBannerInfo, name, version string, urls []string, width int, colors bool) string {
	lines := []string{
		fitLine("  _  _  ___  _  _____ ___", width),
		fitLine(" | || |/ _ \\| |/ / __| __|", width),
		fitLine(" | __ | (_) | ' <\\__ \\ _|", width),
		fitLine(" |_||_|\\___/|_|\\_\\___/___|", width),
		"",
	}
	title := "🚀 " + name + " v" + version
	if colors {
		title = "\x1b[1;36m" + title + "\x1b[0m"
	}
	lines = append(lines, wrapLine(title, width))
	lines = append(lines, wrapLine("🔒 "+label(info.Lang, "mode")+": "+cleanLine(info.AppMode), width))
	for _, address := range urls {
		lines = append(lines, wrapLine("📡 "+label(info.Lang, "listening")+": "+address, width))
	}
	lines = append(lines, renderExtras(info, width)...)
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

func renderCompact(info ServerBannerInfo, name, version string, urls []string, width int, colors bool) string {
	title := "🚀 " + name + " v" + version
	if colors {
		title = "\x1b[1;36m" + title + "\x1b[0m"
	}
	lines := []string{wrapLine(title, width), wrapLine("🔒 "+label(info.Lang, "mode")+": "+cleanLine(info.AppMode), width)}
	for _, address := range urls {
		lines = append(lines, wrapLine("📡 "+label(info.Lang, "listening")+": "+address, width))
	}
	lines = append(lines, renderExtras(info, width)...)
	return strings.Join(lines, "\n") + "\n"
}

func renderMinimal(info ServerBannerInfo, name, version string, urls []string, width int) string {
	lines := []string{fitLine(name+" "+version, width), fitLine(cleanLine(info.AppMode), width)}
	for _, address := range urls {
		lines = append(lines, fitLine(hostPort(address), width))
	}
	return strings.Join(lines, "\n") + "\n"
}

func renderMicro(info ServerBannerInfo, name string, urls []string, width int) string {
	line := name
	if len(urls) > 0 {
		parsed, err := url.Parse(urls[0])
		if err == nil && parsed.Port() != "" {
			line += " :" + parsed.Port()
		}
	}
	if info.SetupRequired {
		line += " [SETUP]"
	}
	return fitLine(line, width) + "\n"
}

func renderExtras(info ServerBannerInfo, width int) []string {
	extras := []struct{ key, value string }{
		{"started", info.StartupDatetime},
		{"onion", info.OnionAddress},
		{"i2p", info.I2PAddress},
		{"smtp", info.SMTPAddress},
		{"setup_token", info.SetupToken},
	}
	lines := make([]string, 0, len(extras))
	for _, extra := range extras {
		value := cleanLine(extra.value)
		if value != "" {
			lines = append(lines, wrapLine("  "+label(info.Lang, extra.key)+": "+value, width))
		}
	}
	return lines
}

func label(language, key string) string {
	return i18n.T(language, "server_cli.banner."+key)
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

func hostPort(value string) string {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return cleanLine(value)
	}
	if parsed.Port() != "" {
		return parsed.Host
	}
	return parsed.Hostname()
}

func fitLine(value string, width int) string {
	if width < 1 {
		return ""
	}
	if utf8.RuneCountInString(value) <= width {
		return value
	}
	runes := []rune(value)
	return string(runes[:width])
}

func wrapLine(value string, width int) string {
	if width < 1 {
		return ""
	}
	var lines []string
	for utf8.RuneCountInString(value) > width {
		runes := []rune(value)
		cut := width
		for cut > 1 && runes[cut] != ' ' {
			cut--
		}
		if cut <= 1 {
			cut = width
		}
		lines = append(lines, strings.TrimRight(string(runes[:cut]), " "))
		value = strings.TrimLeft(string(runes[cut:]), " ")
	}
	lines = append(lines, value)
	return strings.Join(lines, "\n")
}
