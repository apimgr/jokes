package theme

import (
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// GetThemePalette resolves a configured theme mode to its shared palette.
func GetThemePalette(themeMode string) ThemePalette {
	switch strings.ToLower(strings.TrimSpace(themeMode)) {
	case "light":
		return ThemePaletteLight
	case "auto":
		if IsSystemDarkTheme() {
			return ThemePaletteDark
		}
		return ThemePaletteLight
	default:
		return ThemePaletteDark
	}
}

// IsSystemDarkTheme detects the current desktop or terminal color preference.
// Detection failures deliberately fall back to dark, matching the project default.
func IsSystemDarkTheme() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var command *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		command = exec.CommandContext(ctx, "gsettings", "get", "org.gnome.desktop.interface", "color-scheme")
	case "darwin":
		command = exec.CommandContext(ctx, "defaults", "read", "-g", "AppleInterfaceStyle")
	case "windows":
		command = exec.CommandContext(ctx, "reg", "query", `HKCU\Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`, "/v", "AppsUseLightTheme")
	default:
		return true
	}
	output, err := command.Output()
	if err != nil {
		return true
	}
	value := strings.ToLower(strings.TrimSpace(string(output)))
	switch runtime.GOOS {
	case "linux":
		return strings.Contains(value, "prefer-dark")
	case "darwin":
		return value == "dark"
	case "windows":
		fields := strings.Fields(value)
		if len(fields) > 0 {
			if n, parseErr := strconv.ParseUint(fields[len(fields)-1], 0, 32); parseErr == nil {
				return n == 0
			}
		}
	}
	return true
}
