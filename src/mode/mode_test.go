package mode

import (
	"errors"
	"testing"
)

func resetMode(t *testing.T) {
	t.Helper()
	orig := GetCurrentAppMode()
	origDebug := IsDebugEnabled()
	mu.RLock()
	origDebugExplicit := debugExplicit
	mu.RUnlock()
	t.Cleanup(func() {
		mu.Lock()
		currentMode = orig
		debugEnabled = origDebug
		debugExplicit = origDebugExplicit
		mu.Unlock()
		updateProfilingSettings(origDebug)
	})
}

func TestParseAppMode(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    AppMode
		wantErr bool
	}{
		{"development lowercase", "development", AppModeDevelopment, false},
		{"production lowercase", "production", AppModeProduction, false},
		{"uppercase normalized", "PRODUCTION", AppModeProduction, false},
		{"debug mode", "debug", AppModeDebug, false},
		{"mixed case with whitespace", "  Development  ", AppModeDevelopment, false},
		{"dev shorthand rejected", "dev", "", true},
		{"devel shorthand rejected", "devel", "", true},
		{"prod shorthand rejected", "prod", "", true},
		{"invalid value", "staging", "", true},
		{"empty string", "", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseAppMode(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseAppMode(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("ParseAppMode(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSetAndGet(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode(\"development\") error = %v", err)
	}
	if GetCurrentAppMode() != AppModeDevelopment {
		t.Errorf("GetCurrentAppMode() = %q, want %q", GetCurrentAppMode(), AppModeDevelopment)
	}

	if err := SetAppMode("invalid"); err == nil {
		t.Error("SetAppMode(\"invalid\") should return an error")
	}
	if GetCurrentAppMode() != AppModeDevelopment {
		t.Errorf("GetCurrentAppMode() after failed SetAppMode() = %q, want unchanged %q", GetCurrentAppMode(), AppModeDevelopment)
	}
}

func TestExplicitDebugSettingWinsAcrossModeChanges(t *testing.T) {
	tests := []struct {
		name  string
		mode  string
		debug bool
	}{
		{name: "explicit on survives debug mode selection", mode: "debug", debug: true},
		{name: "explicit off survives debug mode selection", mode: "debug", debug: false},
		{name: "explicit on survives production mode selection", mode: "production", debug: true},
		{name: "explicit off survives development mode selection", mode: "development", debug: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetMode(t)
			SetDebugEnabled(tt.debug)
			if err := SetAppMode(tt.mode); err != nil {
				t.Fatalf("SetAppMode(%q): %v", tt.mode, err)
			}
			if got := IsDebugEnabled(); got != tt.debug {
				t.Errorf("IsDebugEnabled() = %v, want %v", got, tt.debug)
			}
		})
	}
}

func TestGetAppModeString(t *testing.T) {
	resetMode(t)
	if err := SetAppMode("debug"); err != nil {
		t.Fatalf("SetAppMode(debug): %v", err)
	}
	if got := GetAppModeString(); got != "debug [debugging]" {
		t.Fatalf("GetAppModeString() = %q, want %q", got, "debug [debugging]")
	}
	SetDebugEnabled(false)
	if got := GetAppModeString(); got != "debug" {
		t.Fatalf("GetAppModeString() with diagnostics disabled = %q, want %q", got, "debug")
	}
}

func TestIsAppModeDevAndProd(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if !IsAppModeProd() || IsAppModeDev() {
		t.Errorf("after SetAppMode(production): IsAppModeProd()=%v IsAppModeDev()=%v", IsAppModeProd(), IsAppModeDev())
	}

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if IsAppModeProd() || !IsAppModeDev() {
		t.Errorf("after SetAppMode(development): IsAppModeProd()=%v IsAppModeDev()=%v", IsAppModeProd(), IsAppModeDev())
	}
	if err := SetAppMode("debug"); err != nil {
		t.Fatalf("SetAppMode(debug): %v", err)
	}
	if !IsAppModeDev() || !IsAppModeDebug() {
		t.Error("debug mode does not report app development defaults and debug mode")
	}
	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode(production): %v", err)
	}
	if IsAppModeDev() {
		t.Error("IsAppModeDev() in production = true, want false")
	}
}

func TestInitialize(t *testing.T) {
	resetMode(t)

	t.Run("CLI flag takes priority", func(t *testing.T) {
		t.Setenv("MODE", "production")
		if err := Initialize("development"); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if GetCurrentAppMode() != AppModeDevelopment {
			t.Errorf("GetCurrentAppMode() = %q, want %q (CLI flag should win)", GetCurrentAppMode(), AppModeDevelopment)
		}
	})

	t.Run("documented CLI shortcut is normalized before mode parsing", func(t *testing.T) {
		if err := Initialize("dev"); err != nil {
			t.Fatalf("Initialize(dev): %v", err)
		}
		if GetCurrentAppMode() != AppModeDevelopment {
			t.Fatalf("GetCurrentAppMode() = %q, want development", GetCurrentAppMode())
		}
	})

	t.Run("env var used when no CLI flag", func(t *testing.T) {
		t.Setenv("MODE", "development")
		if err := Initialize(""); err != nil {
			t.Fatalf("Initialize() error = %v", err)
		}
		if GetCurrentAppMode() != AppModeDevelopment {
			t.Errorf("GetCurrentAppMode() = %q, want %q (env var should apply)", GetCurrentAppMode(), AppModeDevelopment)
		}
	})

	t.Run("documented MODE shortcut is normalized before mode parsing", func(t *testing.T) {
		t.Setenv("MODE", "devel")
		if err := Initialize(""); err != nil {
			t.Fatalf("Initialize() with MODE=devel: %v", err)
		}
		if GetCurrentAppMode() != AppModeDevelopment {
			t.Fatalf("GetCurrentAppMode() = %q, want development", GetCurrentAppMode())
		}
	})

	t.Run("invalid CLI flag returns error", func(t *testing.T) {
		if err := Initialize("nonsense"); err == nil {
			t.Error("Initialize(\"nonsense\") should return an error")
		}
	})

	t.Run("debug mode defaults diagnostics on", func(t *testing.T) {
		t.Setenv("DEBUG", "")
		if err := Initialize("debug"); err != nil {
			t.Fatalf("Initialize(debug): %v", err)
		}
		if !IsDebugEnabled() {
			t.Error("debug mode did not default diagnostics on")
		}
	})

	t.Run("nonempty DEBUG false overrides debug mode default", func(t *testing.T) {
		t.Setenv("DEBUG", "false")
		if err := Initialize("debug"); err != nil {
			t.Fatalf("Initialize(debug): %v", err)
		}
		if IsDebugEnabled() {
			t.Error("DEBUG=false did not disable debug endpoints")
		}
	})
}

func TestGetErrorDetail(t *testing.T) {
	resetMode(t)

	if got := GetErrorDetail(nil); got != "" {
		t.Errorf("GetErrorDetail(nil) = %q, want empty string", got)
	}

	testErr := errors.New("boom: internal db failure")

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	got := GetErrorDetail(testErr)
	if got == testErr.Error() || got == "" {
		t.Errorf("GetErrorDetail() in dev exposed or omitted the generic message: %q", got)
	}

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	got = GetErrorDetail(testErr)
	if got == testErr.Error() {
		t.Error("GetErrorDetail() in production should not leak internal error details")
	}
	if got == "" {
		t.Error("GetErrorDetail() in production should return a generic message, not empty")
	}
	if err := SetAppMode("debug"); err != nil {
		t.Fatalf("SetAppMode(debug): %v", err)
	}
	got = GetErrorDetail(testErr)
	if got == testErr.Error() || got == "" {
		t.Errorf("GetErrorDetail() in debug exposed or omitted the generic message: %q", got)
	}
}

func TestShouldShowDebugEndpoints(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if ShouldShowDebugEndpoints() {
		t.Error("ShouldShowDebugEndpoints() in development = true, want false")
	}

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	SetDebugEnabled(true)
	if !ShouldShowDebugEndpoints() {
		t.Error("ShouldShowDebugEndpoints() in production with debug enabled = false, want true")
	}
	SetDebugEnabled(false)
	if ShouldShowDebugEndpoints() {
		t.Error("ShouldShowDebugEndpoints() in production = true, want false")
	}
}

func TestGetCacheHeaders(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	devHeaders := GetCacheHeaders()
	if devHeaders.CacheControl != "no-cache, no-store, must-revalidate" {
		t.Errorf("dev CacheControl = %q, unexpected", devHeaders.CacheControl)
	}

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	prodHeaders := GetCacheHeaders()
	if prodHeaders.CacheControl != "public, max-age=31536000, immutable" {
		t.Errorf("prod CacheControl = %q, unexpected", prodHeaders.CacheControl)
	}
	if prodHeaders.Pragma != "" || prodHeaders.Expires != "" {
		t.Errorf("prod headers should not set Pragma/Expires, got %+v", prodHeaders)
	}
}

func TestGetLogLevel(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if GetLogLevel() != "debug" {
		t.Errorf("GetLogLevel() in dev = %q, want debug", GetLogLevel())
	}

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if GetLogLevel() != "info" {
		t.Errorf("GetLogLevel() in prod = %q, want info", GetLogLevel())
	}
}

func TestModeBehaviorFlags(t *testing.T) {
	resetMode(t)

	if err := SetAppMode("production"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if !ShouldCacheTemplates() {
		t.Error("ShouldCacheTemplates() in production = false, want true")
	}
	if ShouldEnableAutoReload() {
		t.Error("ShouldEnableAutoReload() in production = true, want false")
	}
	if ShouldEnableProfiling() {
		t.Error("ShouldEnableProfiling() in production = true, want false")
	}
	if GetPanicRecoveryMode() != "graceful" {
		t.Errorf("GetPanicRecoveryMode() in production = %q, want graceful", GetPanicRecoveryMode())
	}

	if err := SetAppMode("development"); err != nil {
		t.Fatalf("SetAppMode() error = %v", err)
	}
	if ShouldCacheTemplates() {
		t.Error("ShouldCacheTemplates() in development = true, want false")
	}
	if !ShouldEnableAutoReload() {
		t.Error("ShouldEnableAutoReload() in development = false, want true")
	}
	if ShouldEnableProfiling() {
		t.Error("ShouldEnableProfiling() in development = true, want false")
	}
	if GetPanicRecoveryMode() != "verbose" {
		t.Errorf("GetPanicRecoveryMode() in development = %q, want verbose", GetPanicRecoveryMode())
	}
	if err := SetAppMode("debug"); err != nil {
		t.Fatalf("SetAppMode(debug): %v", err)
	}
	if !IsAppModeDebug() || !IsDebugEnabled() || !ShouldEnableProfiling() || ShouldCacheTemplates() {
		t.Error("debug mode did not enable diagnostics or did not use development cache defaults")
	}
}

func TestModeStringAndValidate(t *testing.T) {
	if AppModeProduction.String() != "production" {
		t.Errorf("AppModeProduction.String() = %q, want production", AppModeProduction.String())
	}
	if AppModeDevelopment.String() != "development" {
		t.Errorf("AppModeDevelopment.String() = %q, want development", AppModeDevelopment.String())
	}

	if err := AppModeProduction.Validate(); err != nil {
		t.Errorf("AppModeProduction.Validate() error = %v", err)
	}
	if err := AppModeDevelopment.Validate(); err != nil {
		t.Errorf("AppModeDevelopment.Validate() error = %v", err)
	}
	if err := AppMode("bogus").Validate(); err == nil {
		t.Error("AppMode(\"bogus\").Validate() should return an error")
	}
}
