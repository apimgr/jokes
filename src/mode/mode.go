package mode

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/config"
)

// Mode identifies the application's operational mode.
type Mode string

const (
	// Production is the secure, optimized deployment mode.
	Production Mode = "production"
	// Development enables local-development defaults without enabling debug endpoints.
	Development Mode = "development"
	// Debug is an explicit diagnostics mode that enables diagnostics by default.
	Debug Mode = "debug"
)

var (
	mu           sync.RWMutex
	currentMode  Mode = Production
	debugEnabled bool
)

// Get returns the current application mode.
func Get() Mode {
	mu.RLock()
	defer mu.RUnlock()
	return currentMode
}

// Set selects an application mode and applies that mode's debug default.
func Set(value string) error {
	parsed, err := ParseMode(value)
	if err != nil {
		return err
	}
	mu.Lock()
	currentMode = parsed
	debugEnabled = parsed == Debug
	enabled := debugEnabled
	mu.Unlock()
	updateProfilingSettings(enabled)
	return nil
}

// ParseMode accepts the canonical modes and documented CLI shortcuts.
func ParseMode(value string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "production", "prod":
		return Production, nil
	case "development", "dev", "devel":
		return Development, nil
	case "debug":
		return Debug, nil
	default:
		return "", fmt.Errorf("invalid mode: %q (expected production, development, or debug)", value)
	}
}

// IsDevelopment reports whether development mode is active.
func IsDevelopment() bool { return Get() == Development }

// IsProduction reports whether production mode is active.
func IsProduction() bool { return Get() == Production }

// IsDebugMode reports whether explicit debug mode is active.
func IsDebugMode() bool { return Get() == Debug }

// GetAppModeString returns the selected mode with the active diagnostics state.
func GetAppModeString() string {
	selected := Get().String()
	if IsDebugEnabled() {
		return selected + " [debugging]"
	}
	return selected
}

// SetDebugEnabled enables or disables diagnostics independently of the mode.
func SetDebugEnabled(enabled bool) {
	mu.Lock()
	debugEnabled = enabled
	mu.Unlock()
	updateProfilingSettings(enabled)
}

// IsDebugEnabled reports whether diagnostics are enabled for this run.
func IsDebugEnabled() bool {
	mu.RLock()
	defer mu.RUnlock()
	return debugEnabled
}

func updateProfilingSettings(enabled bool) {
	if enabled {
		runtime.SetBlockProfileRate(1)
		runtime.SetMutexProfileFraction(1)
		return
	}
	runtime.SetBlockProfileRate(0)
	runtime.SetMutexProfileFraction(0)
}

// Initialize applies CLI mode, MODE environment, then production defaults.
func Initialize(cliMode string) error {
	if cliMode != "" {
		if err := Set(cliMode); err != nil {
			return err
		}
	} else if value := os.Getenv("MODE"); value != "" {
		if err := Set(value); err != nil {
			return err
		}
	} else if err := Set(string(Production)); err != nil {
		return err
	}
	if value, exists := os.LookupEnv("DEBUG"); exists && value != "" {
		SetDebugEnabled(config.ParseBoolOrDefault("DEBUG", value, IsDebugEnabled()))
	}
	return nil
}

// GetErrorDetail returns detailed errors only in development and debug modes.
func GetErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	if IsDevelopment() || IsDebugMode() {
		return err.Error()
	}
	return "An internal error occurred. Please contact support if the problem persists."
}

// ShouldShowDebugEndpoints reports whether the run explicitly enabled diagnostics.
func ShouldShowDebugEndpoints() bool { return IsDebugEnabled() }

// CacheHeaders contains the HTTP caching policy for mode-derived defaults.
type CacheHeaders struct {
	CacheControl string
	Pragma       string
	Expires      string
}

// GetCacheHeaders returns mode-derived cache headers.
func GetCacheHeaders() CacheHeaders {
	if IsDevelopment() || IsDebugMode() {
		return CacheHeaders{CacheControl: "no-cache, no-store, must-revalidate", Pragma: "no-cache", Expires: "0"}
	}
	return CacheHeaders{CacheControl: "public, max-age=31536000, immutable"}
}

// GetLogLevel returns the recommended level for the current mode and debug flag.
func GetLogLevel() string {
	if IsDevelopment() || IsDebugMode() || IsDebugEnabled() {
		return "debug"
	}
	return "info"
}

// ShouldCacheTemplates reports whether the mode-derived default caches templates.
func ShouldCacheTemplates() bool { return IsProduction() }

// ShouldEnableAutoReload reports whether local template reload is the mode default.
func ShouldEnableAutoReload() bool { return IsDevelopment() || IsDebugMode() }

// ShouldEnableProfiling reports whether the explicit debug flag enables profiling.
func ShouldEnableProfiling() bool { return IsDebugEnabled() }

// GetPanicRecoveryMode returns the mode-derived panic recovery policy.
func GetPanicRecoveryMode() string {
	if IsDevelopment() || IsDebugMode() {
		return "verbose"
	}
	return "graceful"
}

// String returns the canonical mode name.
func (value Mode) String() string { return string(value) }

// Validate checks whether the mode is supported.
func (value Mode) Validate() error {
	switch value {
	case Production, Development, Debug:
		return nil
	default:
		return errors.New("invalid mode")
	}
}
