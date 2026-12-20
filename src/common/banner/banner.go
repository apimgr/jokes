package banner

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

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
	if size.Mode >= terminal.SizeModeStandard {
		lines := []string{startupASCII(name), fmt.Sprintf("%s v%s", name, version), "Mode: " + mode}
		if configuration.Debug {
			lines = append(lines, "Diagnostics: enabled")
		}
		for _, address := range urls {
			lines = append(lines, "Server: "+address)
		}
		return strings.Join(lines, "\n")
	}
	if size.Mode >= terminal.SizeModeCompact {
		line := name + " v" + version + "  " + mode
		if configuration.Debug {
			line += "  debug"
		}
		if len(urls) > 0 {
			line += "\n" + urls[0]
		}
		return line
	}
	line := name + " v" + version
	if size.Mode >= terminal.SizeModeMinimal && len(urls) > 0 {
		line += "\n" + urls[0]
	}
	return line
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
