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

// AppMode identifies the application's operational mode.
type AppMode string

const (
	// AppModeProduction is the secure, optimized deployment mode.
	AppModeProduction AppMode = "production"
	// AppModeDevelopment enables local-development defaults without enabling debug endpoints.
	AppModeDevelopment AppMode = "development"
	// AppModeDebug is an explicit diagnostics mode that enables diagnostics by default.
	AppModeDebug AppMode = "debug"
)

var (
	mu            sync.RWMutex
	currentMode   AppMode = AppModeProduction
	debugEnabled  bool
	debugExplicit bool
)

// GetCurrentAppMode returns the current application mode.
func GetCurrentAppMode() AppMode {
	mu.RLock()
	defer mu.RUnlock()
	return currentMode
}

// SetAppMode selects an application mode and applies that mode's debug default.
func SetAppMode(value string) error {
	parsed, err := ParseAppMode(value)
	if err != nil {
		return err
	}
	mu.Lock()
	currentMode = parsed
	if !debugExplicit {
		debugEnabled = parsed == AppModeDebug
	}
	enabled := debugEnabled
	mu.Unlock()
	updateProfilingSettings(enabled)
	return nil
}

// ParseAppMode accepts only canonical persisted application modes.
func ParseAppMode(value string) (AppMode, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "production":
		return AppModeProduction, nil
	case "development":
		return AppModeDevelopment, nil
	case "debug":
		return AppModeDebug, nil
	default:
		return "", fmt.Errorf("invalid mode: %q (expected production, development, or debug)", value)
	}
}

// IsAppModeDev reports whether development defaults apply to the active mode.
func IsAppModeDev() bool { return GetCurrentAppMode() == AppModeDevelopment || IsAppModeDebug() }

// IsAppModeProd reports whether production mode is active.
func IsAppModeProd() bool { return GetCurrentAppMode() == AppModeProduction }

// IsAppModeDebug reports whether explicit debug mode is active.
func IsAppModeDebug() bool { return GetCurrentAppMode() == AppModeDebug }

// GetAppModeString returns the selected mode with the active diagnostics state.
func GetAppModeString() string {
	selected := GetCurrentAppMode().String()
	if IsDebugEnabled() {
		return selected + " [debugging]"
	}
	return selected
}

// SetDebugEnabled enables or disables diagnostics independently of the mode.
func SetDebugEnabled(enabled bool) {
	mu.Lock()
	debugEnabled = enabled
	debugExplicit = true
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
	mu.Lock()
	debugExplicit = false
	debugEnabled = false
	mu.Unlock()
	updateProfilingSettings(false)

	if cliMode != "" {
		normalized, err := config.NormalizeMode(cliMode)
		if err != nil {
			return err
		}
		if err := SetAppMode(normalized); err != nil {
			return err
		}
	} else if value := os.Getenv("MODE"); value != "" {
		normalized, err := config.NormalizeMode(value)
		if err != nil {
			return err
		}
		if err := SetAppMode(normalized); err != nil {
			return err
		}
	} else if err := SetAppMode(string(AppModeProduction)); err != nil {
		return err
	}
	if value, exists := os.LookupEnv("DEBUG"); exists && value != "" {
		SetDebugEnabled(config.ParseBoolOrDefault("DEBUG", value, IsDebugEnabled()))
	}
	return nil
}

// GetErrorDetail returns a generic message so internal errors never enter HTTP responses.
func GetErrorDetail(err error) string {
	if err == nil {
		return ""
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
	if IsAppModeDev() {
		return CacheHeaders{CacheControl: "no-cache, no-store, must-revalidate", Pragma: "no-cache", Expires: "0"}
	}
	return CacheHeaders{CacheControl: "public, max-age=31536000, immutable"}
}

// GetLogLevel returns the recommended level for the current mode and debug flag.
func GetLogLevel() string {
	if IsAppModeDev() || IsDebugEnabled() {
		return "debug"
	}
	return "info"
}

// ShouldCacheTemplates reports whether the mode-derived default caches templates.
func ShouldCacheTemplates() bool { return IsAppModeProd() }

// ShouldEnableAutoReload reports whether local template reload is the mode default.
func ShouldEnableAutoReload() bool { return IsAppModeDev() }

// ShouldEnableProfiling reports whether the explicit debug flag enables profiling.
func ShouldEnableProfiling() bool { return IsDebugEnabled() }

// GetPanicRecoveryMode returns the mode-derived panic recovery policy.
func GetPanicRecoveryMode() string {
	if IsAppModeDev() {
		return "verbose"
	}
	return "graceful"
}

// String returns the canonical mode name.
func (value AppMode) String() string { return string(value) }

// Validate checks whether the mode is supported.

func (value AppMode) Validate() error {
	switch value {
	case AppModeProduction, AppModeDevelopment, AppModeDebug:
		return nil
	default:
		return errors.New("invalid mode")
	}
}
