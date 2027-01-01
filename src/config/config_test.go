package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/common/i18n"
	paths "github.com/apimgr/jokes/src/paths"
	"gopkg.in/yaml.v3"
)

func TestDataConfigUsesFixedSecurityPathAndNVDFeeds(t *testing.T) {
	configuration := getDefaultConfig()
	if configuration.Data.CVE.Source != "https://nvd.nist.gov/feeds/json/cve/2.0" {
		t.Fatalf("default NVD source = %q", configuration.Data.CVE.Source)
	}
	data, err := yaml.Marshal(configuration.Data)
	if err != nil {
		t.Fatalf("marshal data config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode data config: %v", err)
	}
	if configNodeAt(&document, "security_dir") != nil || configNodeAt(&document, "cve", "api_key") != nil || configNodeAt(&document, "cve", "filter_by_cpe") != nil {
		t.Fatalf("data config includes removed NVD or security directory keys: %s", data)
	}
}

func TestDefaultConfigDoesNotRecordSpecVersion(t *testing.T) {
	configuration := getDefaultConfig()
	if configuration.Server.SpecVersion != "" {
		t.Fatalf("default configuration unexpectedly records a specification version: %q", configuration.Server.SpecVersion)
	}
	data, err := persistentConfigYAML(configuration)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	version := configNodeAt(&document, "server", "spec_version")
	if version != nil {
		t.Fatalf("default serialized configuration unexpectedly includes server.spec_version = %v", version)
	}
}

func TestProjectWithoutImportFeatureRejectsImportConfiguration(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  import:\n    max_archive_size: 1G\n"), &document); err != nil {
		t.Fatalf("decode import configuration: %v", err)
	}
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatalf("encode filtered configuration: %v", err)
	}
	if strings.Contains(string(filtered), "import:") || strings.Contains(string(filtered), "max_archive_size") {
		t.Fatalf("unsupported import settings remained active: %s", filtered)
	}
}

func TestRequestLimitsDefaultsAndParsers(t *testing.T) {
	configuration := getDefaultConfig()
	applyDefaults(configuration)
	limits := configuration.Server.Limits
	if limits.MaxBodySize != "10MB" || limits.MaxActiveRequests != 0 || limits.ReadTimeout != "30s" || limits.WriteTimeout != "30s" || limits.IdleTimeout != "120s" {
		t.Fatalf("request limits defaults = %+v", limits)
	}
	if limits.MaxBodyBytes() != 10_000_000 || limits.MaxActiveRequestsValue() < 32 || limits.MaxActiveRequestsValue() > 4096 || limits.ReadTimeoutDuration().String() != "30s" || limits.WriteTimeoutDuration().String() != "30s" || limits.IdleTimeoutDuration().String() != "2m0s" {
		t.Fatalf("request limits parsed values = %+v", limits)
	}
	data, err := yaml.Marshal(limits)
	if err != nil {
		t.Fatalf("marshal default request limits: %v", err)
	}
	if strings.Contains(string(data), "max_active_requests") {
		t.Fatalf("default request limits wrote an optional override: %s", data)
	}
	for _, value := range []string{"0MB", "bad", "-2MB", "1MiB", "999999999999999999999GB"} {
		if _, err := parseRequestBodySize(value); err == nil {
			t.Errorf("parseRequestBodySize(%q) unexpectedly succeeded", value)
		}
	}
	for value, want := range map[string]int64{"10": 10_000_000, "2K": 2_000, "1TB": 1_000_000_000_000} {
		if got, err := parseRequestBodySize(value); err != nil || got != want {
			t.Errorf("parseRequestBodySize(%q) = %d, %v; want %d", value, got, err, want)
		}
	}
}

func TestBrowserSecurityHeaderDefaults(t *testing.T) {
	configuration := getDefaultConfig()
	applyDefaults(configuration)
	if !configuration.Web.HSTS.Enabled || configuration.Web.HSTS.MaxAgeSeconds != 63072000 || !configuration.Web.HSTS.IncludeSubdomains || !configuration.Web.HSTS.Preload {
		t.Fatalf("HSTS defaults = %+v", configuration.Web.HSTS)
	}
	if configuration.Web.Reports.RateLimitPerMinute != 60 || configuration.Web.Reports.RateLimitIPBurst != 10 {
		t.Fatalf("browser report limits = %+v", configuration.Web.Reports)
	}
	if !configuration.Web.CSP.Enabled || !configuration.Web.CSP.ReportsEnabled || configuration.Web.CSP.ReportsSampleRate != 1 {
		t.Fatalf("CSP defaults = %+v", configuration.Web.CSP)
	}
	if configuration.Web.Headers.COOP != "unsafe-none" || configuration.Web.Headers.COEP != "unsafe-none" || configuration.Web.Headers.CORP != "cross-origin" || !configuration.Web.Headers.NEL.Enabled || configuration.Web.Headers.NEL.MaxAgeSeconds != 2592000 {
		t.Fatalf("browser headers defaults = %+v", configuration.Web.Headers)
	}
}

func TestLLMSConfigDefaultsAndYAML(t *testing.T) {
	configuration := getDefaultConfig()
	applyDefaults(configuration)
	if !configuration.Web.LLMS.IncludeEndpoints || configuration.Web.LLMS.IncludeSchemas || configuration.Web.LLMS.CustomSections == nil || len(configuration.Web.LLMS.CustomSections) != 0 {
		t.Fatalf("default web.llms config = %+v", configuration.Web.LLMS)
	}
	decoded := getDefaultConfig()
	if err := yaml.Unmarshal([]byte("web:\n  llms:\n    include_schemas: true\n    custom_sections:\n      - title: Usage\n        content: Use the public API.\n"), &decoded); err != nil {
		t.Fatalf("decode web.llms settings: %v", err)
	}
	applyDefaults(decoded)
	if !decoded.Web.LLMS.IncludeEndpoints || !decoded.Web.LLMS.IncludeSchemas || len(decoded.Web.LLMS.CustomSections) != 1 || decoded.Web.LLMS.CustomSections[0] != (LLMSSection{Title: "Usage", Content: "Use the public API."}) {
		t.Fatalf("decoded web.llms config = %+v", decoded.Web.LLMS)
	}
}

func TestCustomDomainsConfigDefaultsAndLayeredValidation(t *testing.T) {
	defaults := getDefaultConfig()
	if !defaults.Web.CustomDomains.Enabled || defaults.Web.CustomDomains.Max != 50 {
		t.Fatalf("default web.custom_domains config = %+v", defaults.Web.CustomDomains)
	}

	primary := filepath.Join(t.TempDir(), "server.yml")
	dropIn := filepath.Join(filepath.Dir(primary), "20-web.yml")
	if err := os.WriteFile(primary, []byte("web:\n  custom_domains:\n    enabled: false\n    max: 12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn, []byte("web:\n  custom_domains:\n    enabled: true\n    max: -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := defaults.Web
	for _, path := range []string{primary, dropIn} {
		if err := mergeWebConfigFile(path, &settings); err != nil {
			t.Fatalf("mergeWebConfigFile(%s): %v", filepath.Base(path), err)
		}
	}
	if !settings.CustomDomains.Enabled || settings.CustomDomains.Max != 12 {
		t.Fatalf("merged web.custom_domains config = %+v; negative max should preserve the lower layer", settings.CustomDomains)
	}
}

func TestServerLanguageDefaultAndConfigValue(t *testing.T) {
	configuration := getDefaultConfig()
	if configuration.Server.Lang != "auto" {
		t.Fatalf("default server.lang = %q, want auto", configuration.Server.Lang)
	}
	configuration.Server.Lang = ""
	applyDefaults(configuration)
	if configuration.Server.Lang != "auto" {
		t.Fatalf("empty server.lang default = %q, want auto", configuration.Server.Lang)
	}
	var decoded ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  lang: fr\n"), &decoded); err != nil {
		t.Fatalf("decode server.lang: %v", err)
	}
	applyDefaults(&decoded)
	if decoded.Server.Lang != "fr" {
		t.Fatalf("decoded server.lang = %q, want fr", decoded.Server.Lang)
	}
}

func TestOutputConfigModesAndEnvironmentOverride(t *testing.T) {
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("output:\n  color: no\n  emoji: true\n"), &configured); err != nil {
		t.Fatalf("decode output settings: %v", err)
	}
	if !configured.Output.ColorSet || configured.Output.Color || !configured.Output.EmojiSet || !configured.Output.Emoji {
		t.Fatalf("decoded output settings = %+v", configured.Output)
	}
	t.Setenv(strings.ToUpper(paths.GetInternalName())+"_OUTPUT_COLOR", "enable")
	if _, err := applyEnvironment(&configured); err != nil {
		t.Fatalf("apply output environment: %v", err)
	}
	if !configured.Output.ColorSet || !configured.Output.Color {
		t.Fatalf("environment color setting = %+v", configured.Output)
	}
	t.Setenv(strings.ToUpper(paths.GetInternalName())+"_OUTPUT_EMOJI", "false")
	if _, err := applyEnvironment(&configured); err != nil {
		t.Fatalf("apply emoji environment: %v", err)
	}
	if !configured.Output.EmojiSet || configured.Output.Emoji {
		t.Fatalf("environment emoji setting = %+v", configured.Output)
	}
	t.Setenv(strings.ToUpper(paths.GetInternalName())+"_OUTPUT_COLOR", "auto")
	if _, err := applyEnvironment(&configured); err != nil {
		t.Fatalf("apply automatic output environment: %v", err)
	}
	if configured.Output.ColorSet || configured.Output.Color {
		t.Fatalf("auto should defer color detection: %+v", configured.Output)
	}
	configured.Output.Color, configured.Output.ColorSet, configured.Output.ColorSpecified = true, true, true
	t.Setenv(strings.ToUpper(paths.GetInternalName())+"_OUTPUT_COLOR", "violet")
	if _, err := applyEnvironment(&configured); err != nil {
		t.Fatalf("invalid output color environment must not be fatal: %v", err)
	}
	if !configured.Output.ColorSet || !configured.Output.Color {
		t.Fatalf("invalid environment color should keep configured value: %+v", configured.Output)
	}
	configured.Output.Emoji, configured.Output.EmojiSet = true, true
	t.Setenv(strings.ToUpper(paths.GetInternalName())+"_OUTPUT_EMOJI", "maybe")
	if _, err := applyEnvironment(&configured); err != nil {
		t.Fatalf("invalid output emoji environment must not be fatal: %v", err)
	}
	if !configured.Output.EmojiSet || !configured.Output.Emoji {
		t.Fatalf("invalid environment emoji should keep configured value: %+v", configured.Output)
	}
}

func TestOutputConfigAcceptsSharedTruthyAndFalseyValues(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "true", want: true},
		{value: "enable", want: true},
		{value: "1", want: true},
		{value: "false", want: false},
		{value: "disable", want: false},
		{value: "0", want: false},
	} {
		var configured ServerConfig
		if err := yaml.Unmarshal([]byte("output:\n  color: "+test.value+"\n"), &configured); err != nil {
			t.Fatalf("decode output.color %q: %v", test.value, err)
		}
		if !configured.Output.ColorSet || configured.Output.Color != test.want {
			t.Errorf("output.color %q decoded as %+v, want enabled=%t", test.value, configured.Output, test.want)
		}
	}
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("output:\n  color: violet\n"), &configured); err == nil {
		t.Fatal("unsupported output.color value was accepted")
	}
}

func TestInvalidPrimaryConfigValueKeepsLowerLayerFields(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  port: [invalid]\n  mode: debug\n"), &document); err != nil {
		t.Fatalf("decode configuration document: %v", err)
	}
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filterInvalidConfigValues(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatalf("marshal filtered configuration: %v", err)
	}
	candidate := getDefaultConfig()
	if err := yaml.Unmarshal(filtered, candidate); err != nil {
		t.Fatalf("decode filtered configuration: %v", err)
	}
	if candidate.Server.Port != getDefaultConfig().Server.Port {
		t.Errorf("invalid port replaced lower-layer value: got %q, want default %q", candidate.Server.Port, getDefaultConfig().Server.Port)
	}
	if candidate.Server.Mode != "debug" {
		t.Errorf("valid sibling setting was discarded: mode = %q, want debug", candidate.Server.Mode)
	}
}

func TestConfiguredModeRejectsStartupShortcut(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  mode: dev\n"), &document); err != nil {
		t.Fatalf("decode configuration document: %v", err)
	}
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filterInvalidConfigValues(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatalf("marshal filtered configuration: %v", err)
	}
	candidate := getDefaultConfig()
	if err := yaml.Unmarshal(filtered, candidate); err != nil {
		t.Fatalf("decode filtered configuration: %v", err)
	}
	applyDefaults(candidate)
	if candidate.Server.Mode != "production" {
		t.Fatalf("startup shortcut was accepted as server.mode: got %q", candidate.Server.Mode)
	}
}

func TestNullPrimaryConfigValueIsUnsetWithoutWarning(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  mode: null\n  port: null\n"), &document); err != nil {
		t.Fatalf("decode configuration document: %v", err)
	}
	var output bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filterInvalidConfigValues(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatalf("marshal filtered configuration: %v", err)
	}
	candidate := getDefaultConfig()
	if err := yaml.Unmarshal(filtered, candidate); err != nil {
		t.Fatalf("decode filtered configuration: %v", err)
	}
	defaults := getDefaultConfig()
	if candidate.Server.Mode != defaults.Server.Mode || candidate.Server.Port != defaults.Server.Port {
		t.Fatalf("null fields replaced lower-layer values: mode=%q port=%q", candidate.Server.Mode, candidate.Server.Port)
	}
	if output.Len() != 0 {
		t.Fatalf("null values logged a warning: %s", output.String())
	}
}

func TestNullConfigValueDoesNotOverwriteEffectiveValue(t *testing.T) {
	var canonical, override yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  mode: debug\n  limits:\n    read_timeout: 2m\n"), &canonical); err != nil {
		t.Fatalf("decode canonical configuration: %v", err)
	}
	if err := yaml.Unmarshal([]byte("server:\n  mode: null\n  limits:\n    read_timeout: null\n"), &override); err != nil {
		t.Fatalf("decode overriding configuration: %v", err)
	}
	mergeConfigMappings(canonical.Content[0], override.Content[0])
	mode := configNodeAt(&canonical, "server", "mode")
	readTimeout := configNodeAt(&canonical, "server", "limits", "read_timeout")
	if mode == nil || mode.Value != "debug" || readTimeout == nil || readTimeout.Value != "2m" {
		t.Fatalf("null override values overwrote effective configuration: mode=%v read_timeout=%v", mode, readTimeout)
	}
}

func TestInvalidDropInFieldKeepsValidSiblingSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "20-web.yml")
	data := []byte("web:\n  hsts:\n    enabled: [invalid]\n    max_age_seconds: 86400\n  csp:\n    enabled: false\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	configuration := getDefaultConfig()
	applyDefaults(configuration)
	if err := mergeWebConfigFile(path, &configuration.Web); err != nil {
		t.Fatalf("mergeWebConfigFile() error = %v", err)
	}
	if !configuration.Web.HSTS.Enabled {
		t.Error("invalid web.hsts.enabled replaced the lower-layer value")
	}
	if configuration.Web.HSTS.MaxAgeSeconds != 86400 {
		t.Errorf("valid web.hsts.max_age_seconds = %d, want 86400", configuration.Web.HSTS.MaxAgeSeconds)
	}
	if configuration.Web.CSP.Enabled {
		t.Error("valid web.csp.enabled = true, want false")
	}
}

func TestOutputConfigBooleanYAMLValues(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "true", want: true},
		{value: "false", want: false},
	} {
		var configured ServerConfig
		if err := yaml.Unmarshal([]byte("output:\n  color: "+test.value+"\n"), &configured); err != nil {
			t.Fatalf("decode boolean output.color %q: %v", test.value, err)
		}
		if !configured.Output.ColorSet || configured.Output.Color != test.want {
			t.Errorf("output.color %q decoded as %+v, want enabled=%t", test.value, configured.Output, test.want)
		}
	}
}

func TestOutputConfigDropInOverridesColorAndEmoji(t *testing.T) {
	configuration := &ServerConfig{}
	configuration.Output.Color, configuration.Output.ColorSet, configuration.Output.ColorSpecified = true, true, true
	configuration.Output.Emoji, configuration.Output.EmojiSet = false, true
	path := filepath.Join(t.TempDir(), "10-output.yml")
	if err := os.WriteFile(path, []byte("output:\n  color: auto\n  emoji: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeOutputConfigFile(path, &configuration.Output); err != nil {
		t.Fatalf("merge output settings: %v", err)
	}
	if configuration.Output.ColorSet || configuration.Output.Color || !configuration.Output.EmojiSet || !configuration.Output.Emoji {
		t.Fatalf("merged output settings = %+v", configuration.Output)
	}
}

func TestOutputConfigRejectsUnknownAndInvalidValues(t *testing.T) {
	for _, value := range []string{"output:\n  color: purple\n", "output:\n  emoji: maybe\n", "output:\n  unknown: true\n"} {
		var configured ServerConfig
		if err := yaml.Unmarshal([]byte(value), &configured); err == nil {
			t.Errorf("yaml.Unmarshal(%q) unexpectedly succeeded", value)
		}
	}
}

func TestWebAnnouncementsConfiguration(t *testing.T) {
	var configured ServerConfig
	data := []byte("web:\n  announcements:\n    enabled: true\n    messages:\n      - id: maintenance-1\n        type: warning\n        title: Scheduled maintenance\n        message: Service restart planned.\n        start: 2026-11-27T00:00:00Z\n        end: 2026-11-28T00:00:00Z\n        dismissible: true\n")
	if err := yaml.Unmarshal(data, &configured); err != nil {
		t.Fatalf("decode web announcements: %v", err)
	}
	if !configured.Web.Announcements.Enabled || len(configured.Web.Announcements.Messages) != 1 {
		t.Fatalf("decoded announcements = %+v", configured.Web.Announcements)
	}
	message := configured.Web.Announcements.Messages[0]
	if message.ID != "maintenance-1" || message.Type != "warning" || message.Title != "Scheduled maintenance" || !message.Dismissible {
		t.Fatalf("decoded announcement = %+v", message)
	}
}

func TestCacheDefaultsAndDropInMerge(t *testing.T) {
	configuration := getDefaultConfig()
	if configuration.Server.Cache.Type != "memory" || configuration.Server.Cache.Prefix != "jokes:" {
		t.Fatalf("default server.cache = %+v", configuration.Server.Cache)
	}
	path := filepath.Join(t.TempDir(), "10-cache.yml")
	if err := os.WriteFile(path, []byte("db:\n  cache:\n    type: valkey\n    url: rediss://cache.example/2\n    key_prefix: 'jokes-test:'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeCacheConfigFile(path, &configuration.Server.Cache); err != nil {
		t.Fatalf("mergeCacheConfigFile() error = %v", err)
	}
	normalized, err := cache.Normalize(configuration.Server.Cache)
	if err != nil {
		t.Fatalf("cache.Normalize() error = %v", err)
	}
	if normalized.Type != "redis" || normalized.Host != "cache.example" || normalized.DB != 2 || !normalized.TLS || normalized.Prefix != "jokes-test:" {
		t.Fatalf("merged cache configuration = %+v", normalized)
	}
	previous := configuration.Server.Cache
	if err := os.WriteFile(path, []byte("db:\n  cache:\n    type: redis\n    unexpected: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeCacheConfigFile(path, &configuration.Server.Cache); err == nil {
		t.Fatal("mergeCacheConfigFile() accepted an unknown key")
	}
	if configuration.Server.Cache != previous {
		t.Fatalf("invalid cache drop-in changed configuration: %+v", configuration.Server.Cache)
	}
}

func TestCacheCredentialsMoveToSecretsFile(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets.yml")
	area := filepath.Join(dir, "cache.yml")
	if err := os.WriteFile(area, []byte("db:\n  cache:\n    password: private-value\n    url: rediss://user:private-value@cache.example/0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeCacheSecret(secrets, "url", "rediss://user:private-value@cache.example/0"); err != nil {
		t.Fatalf("writeCacheSecret(url) error = %v", err)
	}
	if err := removeCacheSecrets(area); err != nil {
		t.Fatalf("removeCacheSecrets() error = %v", err)
	}
	areaData, err := os.ReadFile(area)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(areaData), "private-value") || strings.Contains(string(areaData), "url:") {
		t.Fatalf("area file retained credentials: %s", areaData)
	}
	secretData, err := os.ReadFile(secrets)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretData), "private-value") || !strings.Contains(string(secretData), "url:") {
		t.Fatalf("secrets file missing cache URL credential: %s", secretData)
	}
}

func TestCacheURLCredentialDetectionHandlesRawReservedUserinfoAndQueries(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{name: "raw reserved userinfo", url: "valkey://user:space @:/?#[]@cache.internal:6379/0", want: true},
		{name: "invalid port with userinfo", url: "rediss://:secret@cache.internal:bad/0", want: true},
		{name: "password query", url: "rediss://cache.internal/0?password=private", want: true},
		{name: "encoded auth token query key", url: "redis://cache.internal/0?auth%54oken=private", want: true},
		{name: "malformed escaped query credential", url: "redis://cache.internal/0?token=private%ZZ", want: true},
		{name: "empty credential query", url: "redis://cache.internal/0?password=", want: false},
		{name: "public URL", url: "valkey://cache.internal:6379/0", want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := cacheURLHasCredentials(test.url); got != test.want {
				t.Errorf("cacheURLHasCredentials(%q) = %t, want %t", test.url, got, test.want)
			}
		})
	}
}

func TestWithoutDefaultSchedulerTasksDoesNotMutateInput(t *testing.T) {
	defaults := defaultSchedulerTasks()
	defaults["geoip_update"] = SchedulerTaskConfig{Schedule: "0 3 * * 0", Enabled: schedulerBoolPointer(true), RetryOnFail: schedulerBoolPointer(false), RetryDelay: "", Timeout: defaultSchedulerTaskTimeout("0 3 * * 0", "America/New_York")}
	defaults["custom_task"] = SchedulerTaskConfig{Schedule: "@daily", Enabled: schedulerBoolPointer(true)}
	filtered := withoutDefaultSchedulerTasks(defaults, "America/New_York")
	if _, exists := filtered["geoip_update"]; exists {
		t.Fatal("default built-in task was retained")
	}
	if _, exists := defaults["geoip_update"]; !exists {
		t.Fatal("filter mutated caller's task map")
	}
	if _, exists := filtered["custom_task"]; !exists {
		t.Fatal("custom task was removed")
	}
}

func TestDefaultSchedulerIncludesPublicIPRefresh(t *testing.T) {
	task, ok := defaultSchedulerTasks()["public_ip_refresh"]
	if !ok || task.Schedule != "@every 12h" || !task.IsEnabled(false) {
		t.Fatalf("public_ip_refresh default = %+v, present=%t; want enabled every 12h", task, ok)
	}
}

func TestCookieKeyRotationIsRequiredDailyTask(t *testing.T) {
	task, ok := defaultSchedulerTasks()["cookie_key_rotation"]
	if !ok || task.Schedule != "20 3 * * *" || !task.IsEnabled(false) {
		t.Fatalf("cookie_key_rotation default = %+v, present=%t; want enabled daily at 03:20", task, ok)
	}
	if !isCriticalSchedulerTask("cookie_key_rotation") {
		t.Fatal("cookie_key_rotation must not be disabled")
	}
}

func TestDefaultSchedulerTaskTimeoutFollowsRunInterval(t *testing.T) {
	tests := []struct {
		schedule string
		want     string
	}{
		{schedule: "@every 30s", want: "15s"},
		{schedule: "@every 10m", want: "300s"},
		{schedule: "@every 15m", want: "450s"},
		{schedule: "0 3 * * *", want: "3600s"},
		{schedule: "@every 10s", want: "10s"},
	}
	for _, test := range tests {
		t.Run(test.schedule, func(t *testing.T) {
			if got := defaultSchedulerTaskTimeout(test.schedule, "UTC"); got != test.want {
				t.Fatalf("defaultSchedulerTaskTimeout(%q) = %q, want %q", test.schedule, got, test.want)
			}
		})
	}
}

func TestMergeSchedulerConfigFileFromMaintenanceDropIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.yml")
	if err := os.WriteFile(path, []byte("scheduler:\n  timezone: Europe/Paris\n  backup_daily:\n    enabled: false\n    retry_delay: 15m\n    timeout: 45m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := ScheduleConfig{
		Timezone: "UTC", CatchUpWindow: "1h",
		Tasks: map[string]SchedulerTaskConfig{"backup_daily": {Schedule: "0 2 * * *", RetryOnFail: schedulerBoolPointer(true)}},
	}
	if err := mergeSchedulerConfigFile(path, &settings); err != nil {
		t.Fatalf("mergeSchedulerConfigFile() error = %v", err)
	}
	task := settings.Tasks["backup_daily"]
	if settings.Timezone != "Europe/Paris" || settings.CatchUpWindow != "1h" || task.Schedule != "0 2 * * *" || task.Enabled == nil || *task.Enabled || task.RetryOnFail == nil || !*task.RetryOnFail || task.RetryDelay != "15m" || task.Timeout != "45m" {
		t.Fatalf("merged scheduler = %+v, task = %+v", settings, task)
	}
}

func TestScheduleConfigRejectsNestedTasksAlias(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(path, []byte("scheduler:\n  tasks:\n    backup_daily:\n      enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeSchedulerConfigFile(path, &ScheduleConfig{}); err == nil {
		t.Fatal("nested scheduler.tasks alias was accepted")
	}
}

func schedulerBoolPointer(value bool) *bool { return &value }

func TestRequestLimitsDropInInvalidValuesPreserveLowerLayer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "security.yml")
	if err := os.WriteFile(path, []byte("limit:\n  max_body_size: invalid\n  max_active_requests: 0\n  read_timeout: 0s\n  write_timeout: 90s\n  idle_timeout: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	limits := RequestLimitsConfig{MaxBodySize: "20MB", MaxActiveRequests: 99, ReadTimeout: "2m", WriteTimeout: "30s", IdleTimeout: "4m"}
	if err := mergeRequestLimitsConfigFile(path, &limits); err != nil {
		t.Fatalf("mergeRequestLimitsConfigFile() error = %v", err)
	}
	if limits.MaxBodySize != "20MB" || limits.MaxActiveRequests != 99 || limits.ReadTimeout != "2m" || limits.WriteTimeout != "90s" || limits.IdleTimeout != "4m" {
		t.Fatalf("request limits after merge = %+v", limits)
	}
	for _, key := range []string{"limit.max_body_size", "limit.max_active_requests", "limit.read_timeout", "limit.idle_timeout"} {
		if !strings.Contains(output.String(), "key="+key+"; ignoring invalid layer value") {
			t.Errorf("warning for %s was not logged: %s", key, output.String())
		}
	}
	if err := os.WriteFile(path, []byte("limit:\n  max_active_requests: 17\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeRequestLimitsConfigFile(path, &limits); err != nil {
		t.Fatalf("mergeRequestLimitsConfigFile() valid override error = %v", err)
	}
	if limits.MaxActiveRequests != 17 {
		t.Fatalf("valid request limits override = %+v", limits)
	}
}

func TestRequestLimitsMalformedAndDuplicateDropInValuesPreserveLowerLayer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.yml")
	limits := RequestLimitsConfig{MaxBodySize: "20MB", MaxActiveRequests: 99, ReadTimeout: "2m", WriteTimeout: "3m", IdleTimeout: "4m"}
	for _, content := range []string{
		"limit: invalid\n",
		"limit:\n  read_timeout: 45s\n  read_timeout: 60s\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := mergeRequestLimitsConfigFile(path, &limits); err != nil {
			t.Fatalf("mergeRequestLimitsConfigFile(%q) error = %v", content, err)
		}
		if limits != (RequestLimitsConfig{MaxBodySize: "20MB", MaxActiveRequests: 99, ReadTimeout: "2m", WriteTimeout: "3m", IdleTimeout: "4m"}) {
			t.Fatalf("request limits after invalid layer %q = %+v", content, limits)
		}
	}
}

func TestNullDropInValuesPreserveLowerLayerSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nulls.yml")
	data := []byte("server:\n  port: null\n  address: null\n  base_path: null\ncompression:\n  enabled: null\n  level: null\n  types: null\nlimit:\n  max_body_size: null\n  max_active_requests: null\n  read_timeout: null\nmaintenance:\n  cleanup:\n    disk_threshold: null\n  notify:\n    on_enter: null\n  self_healing:\n    retry_interval: null\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	server := ServerSettings{Address: "127.0.0.1", Port: "8181", BaseURL: "/custom"}
	if err := mergeEarlyServerConfigFile(path, &server); err != nil {
		t.Fatalf("mergeEarlyServerConfigFile() error = %v", err)
	}
	if err := mergeBaseURLConfigFile(path, &server, server.BaseURL); err != nil {
		t.Fatalf("mergeBaseURLConfigFile() error = %v", err)
	}
	compression := CompressionConfig{Enabled: false, Level: 7, Types: []string{"application/custom"}}
	if err := mergeCompressionConfigFile(path, &compression); err != nil {
		t.Fatalf("mergeCompressionConfigFile() error = %v", err)
	}
	limits := RequestLimitsConfig{MaxBodySize: "20MB", MaxActiveRequests: 123, ReadTimeout: "2m", WriteTimeout: "3m", IdleTimeout: "4m"}
	if err := mergeRequestLimitsConfigFile(path, &limits); err != nil {
		t.Fatalf("mergeRequestLimitsConfigFile() error = %v", err)
	}
	maintenance := MaintenanceConfig{
		Cleanup:     MaintenanceCleanupConfig{DiskThreshold: 75, LogRetentionDays: 30},
		Notify:      MaintenanceNotifyConfig{OnEnter: false, OnExit: false},
		SelfHealing: SelfHealingConfig{RetryInterval: "45s", MaxAttempts: 5},
	}
	if err := mergeMaintenanceConfigFile(path, &maintenance); err != nil {
		t.Fatalf("mergeMaintenanceConfigFile() error = %v", err)
	}
	if server.Address != "127.0.0.1" || server.Port != "8181" || server.BaseURL != "/custom" {
		t.Errorf("null listener/base URL values replaced lower-layer values: %+v", server)
	}
	if compression.Enabled || compression.Level != 7 || !reflect.DeepEqual(compression.Types, []string{"application/custom"}) {
		t.Errorf("null compression values replaced lower-layer values: %+v", compression)
	}
	if limits.MaxBodySize != "20MB" || limits.MaxActiveRequests != 123 || limits.ReadTimeout != "2m" || limits.WriteTimeout != "3m" || limits.IdleTimeout != "4m" {
		t.Errorf("null request-limit values replaced lower-layer values: %+v", limits)
	}
	if maintenance.Cleanup.DiskThreshold != 75 || maintenance.Cleanup.LogRetentionDays != 30 || maintenance.Notify.OnEnter || maintenance.Notify.OnExit || maintenance.SelfHealing.RetryInterval != "45s" || maintenance.SelfHealing.MaxAttempts != 5 {
		t.Errorf("null maintenance values replaced lower-layer values: %+v", maintenance)
	}
	if output.Len() != 0 {
		t.Errorf("null values logged a warning: %s", output.String())
	}
}

func TestCompressionDropInInvalidValuesPreserveLowerLayerAndKeepValidSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "security.yml")
	input := "compression:\n  enabled: false\n  level: 10\n  types:\n    - application/json\n    - invalid-type\n"
	if err := os.WriteFile(path, []byte(input), 0o600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	previousOutput := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previousOutput) })
	settings := CompressionConfig{Enabled: true, Level: 7, Types: []string{"application/custom"}}
	if err := mergeCompressionConfigFile(path, &settings); err != nil {
		t.Fatalf("mergeCompressionConfigFile() error = %v", err)
	}
	if settings.Enabled || settings.Level != 7 || strings.Join(settings.Types, ",") != "application/custom" {
		t.Fatalf("compression settings after invalid merge = %+v", settings)
	}
	for _, key := range []string{"compression.level", "compression.types"} {
		if !strings.Contains(output.String(), "key="+key+"; ignoring invalid layer value") {
			t.Errorf("warning for %s was not logged: %s", key, output.String())
		}
	}
}

func TestNormalizeBaseURL(t *testing.T) {
	for input, want := range map[string]string{"": "/", "/": "/", "/myproject/": "/myproject", "/api/v2": "/api/v2", "/my//project/": "/my/project"} {
		got, ok := normalizeBaseURL(input)
		if !ok || got != want {
			t.Errorf("normalizeBaseURL(%q) = %q, %t; want %q, true", input, got, ok, want)
		}
	}
	for _, input := range []string{"myproject", "//host/path", "/../private", "/a/./b", "/path?query", "/path#fragment", "/path\\tail"} {
		if got, ok := normalizeBaseURL(input); ok {
			t.Errorf("normalizeBaseURL(%q) = %q, true; want invalid", input, got)
		}
	}
}

func TestValidClientIPHeader(t *testing.T) {
	for _, value := range []string{"auto", "X-Forwarded-For", "Forwarded", "CF-Connecting-IP", "True-Client-IP", "X-Real-IP", "X-Client-IP"} {
		if !validClientIPHeader(value) {
			t.Errorf("validClientIPHeader(%q) = false", value)
		}
	}
	for _, value := range []string{"X-Evil-Client-IP", "Authorization", "", "X Forwarded For"} {
		if validClientIPHeader(value) {
			t.Errorf("validClientIPHeader(%q) = true", value)
		}
	}
}

func TestRateLimitWindowsStayWithinSupportedRange(t *testing.T) {
	settings := RateLimitConfig{Read: RateLimitWindowConfig{Requests: 10, Window: 86401}}
	setRateLimitDefaults(&settings)
	if settings.Read.Window != 60 {
		t.Fatalf("Read.Window = %d; want default 60", settings.Read.Window)
	}
	settings.Write = RateLimitWindowConfig{Requests: 10, Window: 1}
	setRateLimitDefaults(&settings)
	if settings.Write.Window != 1 {
		t.Fatalf("Write.Window = %d; want 1", settings.Write.Window)
	}
}

func TestI18nAvailableLanguagesPreserveRequiredLocales(t *testing.T) {
	settings := I18nConfig{DefaultLanguage: "es", AvailableLanguages: []string{"en", "es"}}
	applyI18nDefaults(&settings)
	want := strings.Join(i18n.RequiredLanguages(), ",")
	got := strings.Join(settings.AvailableLanguages, ",")
	if got != want {
		t.Fatalf("available languages = %q, want required baseline %q", got, want)
	}
	settings = I18nConfig{DefaultLanguage: "en", AvailableLanguages: []string{"unsupported"}}
	applyI18nDefaults(&settings)
	got = strings.Join(settings.AvailableLanguages, ",")
	if got != want {
		t.Fatalf("unsupported language list normalized to %q, want required baseline %q", got, want)
	}
}

func TestServerAreaDropInsMergePART12Settings(t *testing.T) {
	directory := t.TempDir()
	webPath := filepath.Join(directory, "web.yml")
	if err := os.WriteFile(webPath, []byte("i18n:\n  default_language: es\n  available_languages: [en, es]\nlimit:\n  read:\n    requests: 80\n    window: 45\nweb:\n  hsts:\n    enabled: false\n  headers:\n    honor_sec_gpc: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	contactPath := filepath.Join(directory, "contact.yml")
	if err := os.WriteFile(contactPath, []byte("contact:\n    admin:\n      email: ops@example.test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	privacyPath := filepath.Join(directory, "privacy.yml")
	if err := os.WriteFile(privacyPath, []byte("compliance:\n  gdpr: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	settings := getDefaultConfig()
	settings.Web.UI.Theme = "light"
	if err := mergeI18nConfigFile(webPath, &settings.Server.I18n); err != nil {
		t.Fatal(err)
	}
	if err := mergeRateLimitConfigFile(webPath, &settings.Server.RateLimit); err != nil {
		t.Fatal(err)
	}
	if err := mergeWebConfigFile(webPath, &settings.Web); err != nil {
		t.Fatal(err)
	}
	if err := mergeContactConfigFile(contactPath, &settings.Contact); err != nil {
		t.Fatal(err)
	}
	if err := mergeComplianceConfigFile(privacyPath, &settings.Server.Compliance); err != nil {
		t.Fatal(err)
	}
	if settings.Server.I18n.DefaultLanguage != "es" || settings.Server.RateLimit.Read.Requests != 80 || settings.Server.RateLimit.Read.Window != 45 || settings.Web.HSTS.Enabled || settings.Web.Headers.HonorSecGPC || settings.Web.UI.Theme != "light" || settings.Contact.Admin.Email != "ops@example.test" || !settings.Server.Compliance.GDPR {
		t.Fatalf("merged area config incomplete: i18n=%+v rate=%+v web=%+v contact=%+v compliance=%+v", settings.Server.I18n, settings.Server.RateLimit, settings.Web, settings.Contact, settings.Server.Compliance)
	}
}

func TestNormalizeModeShortcuts(t *testing.T) {
	for input, want := range map[string]string{
		"dev": "development", "devel": "development", "development": "development",
		"prod": "production", "production": "production", "debug": "debug",
	} {
		got, err := NormalizeMode(input)
		if err != nil || got != want {
			t.Errorf("NormalizeMode(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := NormalizeMode("staging"); err == nil {
		t.Error("NormalizeMode(staging) succeeded, want invalid mode")
	}
	for _, input := range []string{"dev", "devel", "prod"} {
		if _, err := NormalizeConfigMode(input); err == nil {
			t.Errorf("NormalizeConfigMode(%q) succeeded, want invalid configured mode", input)
		}
	}
	for input, want := range map[string]string{"production": "production", "development": "development", "debug": "debug"} {
		if got, err := NormalizeConfigMode(input); err != nil || got != want {
			t.Errorf("NormalizeConfigMode(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
}

func TestApplyDefaultsRejectsModeShortcuts(t *testing.T) {
	for _, input := range []string{"dev", "devel", "prod"} {
		configuration := getDefaultConfig()
		configuration.Server.Mode = input
		applyDefaults(configuration)
		if configuration.Server.Mode != "production" {
			t.Errorf("applyDefaults(%q) mode = %q, want production", input, configuration.Server.Mode)
		}
	}
}

func TestMergeEarlyServerConfigRejectsModeShortcuts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "20-server.yml")
	if err := os.WriteFile(path, []byte("server:\n  mode: dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := ServerSettings{Mode: "debug"}
	if err := mergeEarlyServerConfigFile(path, &settings); err != nil {
		t.Fatalf("mergeEarlyServerConfigFile: %v", err)
	}
	if settings.Mode != "debug" {
		t.Fatalf("invalid drop-in mode replaced configured mode: got %q, want debug", settings.Mode)
	}
}

func TestConfiguredFilesystemPathsRejectTraversal(t *testing.T) {
	configuration := getDefaultConfig()
	configuration.CLI.BinaryDownload.Dir = "../outside"
	configuration.Server.Database.Cache.Path = "../../outside/cache.db"
	applyDefaults(configuration)
	if want := filepath.Join(paths.GetDataDir(), "cli"); configuration.CLI.BinaryDownload.Dir != want {
		t.Errorf("CLI binary directory = %q, want safe default %q", configuration.CLI.BinaryDownload.Dir, want)
	}
	if want := filepath.Join(paths.GetDatabaseDir(), "cache.db"); configuration.Server.Database.Cache.Path != want {
		t.Errorf("database cache path = %q, want safe default %q", configuration.Server.Database.Cache.Path, want)
	}
}

func TestBaseURLDropInMerge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  base_path: /myproject/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := ServerSettings{BaseURL: "/configured"}
	if err := mergeBaseURLConfigFile(path, &server, server.BaseURL); err != nil {
		t.Fatal(err)
	}
	if server.BaseURL != "/myproject" {
		t.Fatalf("merged baseurl = %q, want /myproject", server.BaseURL)
	}
	if err := os.WriteFile(path, []byte("server:\n  base_path: /../bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeBaseURLConfigFile(path, &server, server.BaseURL); err != nil {
		t.Fatal(err)
	}
	if server.BaseURL != "/myproject" {
		t.Fatalf("invalid baseurl fallback = %q, want lower-layer /myproject", server.BaseURL)
	}
}

func TestEarlyServerSettingsMergeFromDropIns(t *testing.T) {
	server := ServerSettings{Address: "127.0.0.1", Port: "8000"}
	first := filepath.Join(t.TempDir(), "10-listener.yml")
	second := filepath.Join(filepath.Dir(first), "20-listener.yml")
	for path, data := range map[string]string{
		first:  "server:\n  address: 0.0.0.0\n  port: 8080\n",
		second: "server:\n  port: 9090\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := mergeEarlyServerConfigFile(first, &server); err != nil {
		t.Fatal(err)
	}
	if err := mergeEarlyServerConfigFile(second, &server); err != nil {
		t.Fatal(err)
	}
	if server.Address != "0.0.0.0" || server.Port != "9090" {
		t.Fatalf("merged listener settings = %s:%s", server.Address, server.Port)
	}
}

func TestEarlyServerSettingsInvalidDropInPreservesLowerLayer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listener.yml")
	if err := os.WriteFile(path, []byte("server:\n  address: []\n  port: 9000\n  port: 9001\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := ServerSettings{Address: "0.0.0.0", Port: "8000"}
	if err := mergeEarlyServerConfigFile(path, &server); err != nil {
		t.Fatal(err)
	}
	if server.Address != "0.0.0.0" || server.Port != "8000" {
		t.Fatalf("invalid early listener values = %s:%s, want lower layer 0.0.0.0:8000", server.Address, server.Port)
	}
}

func TestEarlyServerDaemonSettingsMergeFromDropIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "listener.yml")
	if err := os.WriteFile(path, []byte("server:\n  daemonize: true\n  pid_file: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server := ServerSettings{Daemonize: false, PIDFile: true}
	if err := mergeEarlyServerConfigFile(path, &server); err != nil {
		t.Fatal(err)
	}
	if !server.Daemonize || server.PIDFile {
		t.Fatalf("early daemon settings = daemonize:%t pidfile:%t", server.Daemonize, server.PIDFile)
	}
}

func TestReadStartupDaemonizeMergesOrderedDropInsWithoutCreatingFiles(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	dropins := filepath.Join(root, "server.d")
	if err := os.Mkdir(dropins, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		configPath:                               "server:\n  daemonize: false\n",
		filepath.Join(dropins, "10-server.yml"):  "server:\n  daemonize: true\n",
		filepath.Join(dropins, "20-server.yaml"): "server:\n  daemonize: false\n",
		filepath.Join(dropins, "30-broken.yml"):  "server: [broken\n",
	}
	for path, contents := range files {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := readStartupDaemonize(configPath); got {
		t.Fatal("readStartupDaemonize() = true after later valid false drop-in")
	}
	if err := os.Remove(filepath.Join(dropins, "20-server.yaml")); err != nil {
		t.Fatal(err)
	}
	delete(files, filepath.Join(dropins, "20-server.yaml"))
	if got := readStartupDaemonize(configPath); !got {
		t.Fatal("readStartupDaemonize() = false, want true from ordered drop-in")
	}
	for path := range files {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("early daemon peek changed file selection for %s: %v", filepath.Base(path), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("early daemon peek changed permissions for %s: %o", filepath.Base(path), info.Mode().Perm())
		}
	}
}

func TestReadStatusSettingsMergesListenerValuesWithoutMutation(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	dropins := filepath.Join(root, "server.d")
	if err := os.Mkdir(dropins, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		configPath: "server:\n  address: 0.0.0.0\n  port: 8080\n  base_path: /api\n  ssl:\n    enabled: false\n",
		filepath.Join(dropins, "10-listener.yml"): "server:\n  address: '[::]'\n  port: 8443\n  ssl:\n    enabled: true\n",
		filepath.Join(dropins, "20-broken.yml"):   "server: [broken\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings := readStatusSettings(configPath)
	if settings.Address != "[::]" || settings.Port != "8443" || settings.BaseURL != "/api" || !settings.SSL {
		t.Fatalf("readStatusSettings() = %+v", settings)
	}
	for path := range files {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("status settings read changed file %s: %v", filepath.Base(path), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("status settings read changed %s permissions: %o", filepath.Base(path), info.Mode().Perm())
		}
	}
}

func TestReadStartupDaemonizeSkipsMalformedAndDefaultsFalse(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	if err := os.WriteFile(configPath, []byte("server:\n  daemonize: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readStartupDaemonize(configPath); !got {
		t.Fatal("readStartupDaemonize() = false, want true")
	}
	if err := os.WriteFile(configPath, []byte("server:\n  daemonize: not-a-bool\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readStartupDaemonize(configPath); got {
		t.Fatal("readStartupDaemonize() = true for invalid boolean")
	}
}

func TestReadStartupSettingsReadsOnlyAllowedValuesInDropInOrder(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	dropins := filepath.Join(root, "server.d")
	if err := os.Mkdir(dropins, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		configPath: "server:\n  address: 127.0.0.1\n  port: 8080\n  daemonize: true\n  pid_file: false\nupdate:\n  branch: beta\nlogging:\n  audit_log:\n    file: base-audit.log\nssl:\n  letsencrypt:\n    dns:\n      credentials:\n        DNSUPDATE_TSIG_FILE: /base/dns.conf\n",
		filepath.Join(dropins, "10-listener.yml"): "server:\n  address: '[::]'\n  port: 8443,9443\n  daemonize: false\n  pid_file: true\nupdate:\n  branch: devel\nlogging:\n  audit_log:\n    file: override-audit.log\nssl:\n  letsencrypt:\n    dns:\n      credentials:\n        DNSUPDATE_TSIG_FILE: /override/dns.conf\n",
		filepath.Join(dropins, "20-broken.yml"):   "server: [broken\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings := readStartupSettings(configPath)
	if settings.Address != "[::]" || settings.Port != "8443,9443" || settings.Branch != "devel" || settings.AuditFile != "override-audit.log" || settings.DNSUpdateTSIGFile != "/override/dns.conf" || settings.Daemonize || !settings.PIDFile {
		t.Fatalf("readStartupSettings() = %+v", settings)
	}
	for path := range files {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("startup settings read changed file %s: %v", filepath.Base(path), err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("startup settings read changed %s permissions: %o", filepath.Base(path), info.Mode().Perm())
		}
	}
}

func TestReadStartupSettingsReadsDirectoryOverridesWithLayerFallback(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	dropins := filepath.Join(root, "server.d")
	if err := os.Mkdir(dropins, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("data:\n  dir: /base/data\ncache:\n  dir: /base/cache\nlogging:\n  dir: /base/log\nbackup:\n  dir: /base/backup\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropIn := "data:\n  dir: /override/data\ncache:\n  dir: [invalid]\nlogging:\n  dir: /override/log\nbackup:\n  dir: /override/backup\n"
	if err := os.WriteFile(filepath.Join(dropins, "10-paths.yml"), []byte(dropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := readStartupSettings(configPath)
	if settings.DataDir != "/override/data" || settings.CacheDir != "/base/cache" || settings.LogDir != "/override/log" || settings.BackupDir != "/override/backup" {
		t.Fatalf("startup directory settings = %+v", settings)
	}
}

func TestStartupAuditFileValidation(t *testing.T) {
	for _, test := range []struct {
		value string
		want  string
	}{
		{"audit-2026.log", "audit-2026.log"},
		{"../audit.log", "audit.log"},
		{"server.log", "audit.log"},
		{strings.Repeat("a", 65), "audit.log"},
	} {
		path := filepath.Join(t.TempDir(), "server.yml")
		content := "logging:\n  audit_log:\n    file: " + test.value + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := readStartupSettings(path).AuditFile; got != test.want {
			t.Errorf("audit file %q normalized to %q, want %q", test.value, got, test.want)
		}
	}
}

func TestStartupAuditGroupIsSystemModeOnlyAndMerged(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "server.yml")
	dropins := filepath.Join(root, "server.d")
	if err := os.Mkdir(dropins, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("logging:\n  audit_log:\n    group: auditread\n    file: base-audit.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropins, "10-override.yml"), []byte("logging:\n  audit_log:\n    group: auditteam\n    file: override-audit.log\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	systemSettings := readStartupSettingsForMode(configPath, false, true)
	if systemSettings.AuditGroup != "auditteam" || systemSettings.AuditFile != "override-audit.log" {
		t.Fatalf("system-mode audit settings = %+v, want auditteam and override-audit.log", systemSettings)
	}
	userSettings := readStartupSettingsForMode(configPath, false, false)
	if userSettings.AuditGroup != "" || userSettings.AuditFile != "audit.log" {
		t.Fatalf("user-mode audit settings = %+v, want empty group and default file", userSettings)
	}
}

func TestAuditGroupConfigParsingAndMarshalling(t *testing.T) {
	var logs LogsConfig
	if err := yaml.Unmarshal([]byte("audit:\n  group: auditread\n  include_user_agent: false\n"), &logs); err != nil {
		t.Fatal(err)
	}
	policy := logs.Effective("audit")
	if policy.Group != "auditread" || policy.IncludeUserAgent == nil || *policy.IncludeUserAgent {
		t.Fatalf("audit policy = %+v", policy)
	}
	encoded, err := yaml.Marshal(logs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), "group: auditread") || !strings.Contains(string(encoded), "include_user_agent: false") {
		t.Fatalf("marshalled config omitted audit group: %s", encoded)
	}
}

func TestAuditUserAgentDefaultsToEnabled(t *testing.T) {
	policy := (LogsConfig{}).Effective("audit")
	if policy.IncludeUserAgent == nil || !*policy.IncludeUserAgent {
		t.Fatalf("audit include_user_agent default = %v, want true", policy.IncludeUserAgent)
	}
}

func TestMalformedAuditGroupFallsBackWithoutDroppingSiblingSettings(t *testing.T) {
	var logs LogsConfig
	input := []byte("audit:\n  group: [invalid]\n  rotate: weekly\n")
	if err := yaml.Unmarshal(input, &logs); err != nil {
		t.Fatalf("malformed audit group rejected full config: %v", err)
	}
	policy := logs.Effective("audit")
	if policy.Group != "" || policy.Rotate != "weekly" {
		t.Fatalf("malformed group fallback lost sibling setting: %+v", policy)
	}
}

func TestInvalidAuditGroupStringsFallBackToEmpty(t *testing.T) {
	for _, value := range []string{"bad/name", "'   '"} {
		var logs LogsConfig
		input := []byte("audit:\n  group: " + value + "\n  rotate: weekly\n")
		if err := yaml.Unmarshal(input, &logs); err != nil {
			t.Fatalf("invalid group %q rejected full config: %v", value, err)
		}
		policy := logs.Effective("audit")
		if policy.Group != "" || policy.Rotate != "weekly" {
			t.Fatalf("invalid group %q fallback lost sibling setting: %+v", value, policy)
		}
	}
}

func TestReadStartupSettingsInvalidUpdateBranchFallsBackToStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(path, []byte("server:\n  port: 64555\nupdate:\n  branch: invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readStartupSettings(path).Branch; got != "stable" {
		t.Fatalf("early update branch = %q, want stable", got)
	}
}

func TestParsePortsRejectsZero(t *testing.T) {
	if _, err := ParsePorts("0"); err == nil {
		t.Fatal("ParsePorts(0) accepted a port that cannot be bound")
	}
}

func TestGetConfigPath(t *testing.T) {
	if paths.IsContainer() {
		want := filepath.Join("/config", "jokes", "server.yml")
		if got := getConfigPath(); got != want {
			t.Errorf("getConfigPath() in container = %q, want %q", got, want)
		}
		return
	}
	if os.Geteuid() == 0 {
		want := filepath.Join("/etc", "apimgr", "jokes", "server.yml")
		if got := getConfigPath(); got != want {
			t.Errorf("getConfigPath() as root = %q, want %q", got, want)
		}
		if got := GetConfigPath(); got != want {
			t.Errorf("GetConfigPath() as root = %q, want %q", got, want)
		}
		return
	}

	home := t.TempDir()
	t.Setenv("HOME", home)

	want := filepath.Join(home, ".config", "apimgr", "jokes", "server.yml")
	if got := getConfigPath(); got != want {
		t.Errorf("getConfigPath() = %q, want %q", got, want)
	}
	if got := GetConfigPath(); got != want {
		t.Errorf("GetConfigPath() = %q, want %q", got, want)
	}
}

func TestDPOContactSettingsDecode(t *testing.T) {
	var cfg ServerConfig
	if err := yaml.Unmarshal([]byte("contact:\n    dpo:\n      name: Privacy Officer\n      email: privacy@example.org\n"), &cfg); err != nil {
		t.Fatalf("decode DPO config: %v", err)
	}
	if cfg.Contact.DPO.Name != "Privacy Officer" || cfg.Contact.DPO.Email != "privacy@example.org" {
		t.Fatalf("DPO config = %+v, want configured name and email", cfg.Contact.DPO)
	}
}

func TestContactConfigurationIsRootOnly(t *testing.T) {
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("contact:\n  admin:\n    email: ops@example.org\n"), &configured); err != nil {
		t.Fatalf("decode canonical contact config: %v", err)
	}
	if configured.Contact.Admin.Email != "ops@example.org" {
		t.Fatalf("root contact recipient = %q", configured.Contact.Admin.Email)
	}
	var nested ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  contact:\n    admin:\n      email: legacy@example.org\n"), &nested); err != nil {
		t.Fatalf("decode server settings: %v", err)
	}
	if nested.Contact.Admin.Email != "" {
		t.Fatalf("server.contact alias was accepted: %q", nested.Contact.Admin.Email)
	}
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  contact:\n    admin:\n      email: legacy@example.org\n"), &document); err != nil {
		t.Fatal(err)
	}
	if externalizeServerSections(&document, nil) {
		t.Fatal("server.contact was rewritten to root contact")
	}
	if configNodeAt(&document, "contact") != nil {
		t.Fatal("server.contact rewrite created a root contact section")
	}
	webhookYAML := []byte("contact:\n  admin:\n    webhooks_generic: https://hooks.example/generic\n    webhooks_mattermost: https://hooks.example/unknown\n    webhooks:\n      generic: https://hooks.example/nested\n")
	if err := yaml.Unmarshal(webhookYAML, &document); err != nil {
		t.Fatal(err)
	}
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	admin := configNodeAt(&document, "contact", "admin")
	if mappingValue(admin, "webhooks_generic") == nil || mappingValue(admin, "webhooks_mattermost") != nil || mappingValue(admin, "webhooks") != nil {
		t.Fatalf("contact schema filtering left unsupported fields: %+v", admin)
	}
	var filtered ServerConfig
	if err := yaml.Unmarshal(webhookYAML, &filtered); err != nil {
		t.Fatal(err)
	}
	if filtered.Contact.Admin.Webhooks["generic"] != "https://hooks.example/generic" || len(filtered.Contact.Admin.Webhooks) != 1 {
		t.Fatalf("contact webhook decoding retained unsupported transport: %+v", filtered.Contact.Admin.Webhooks)
	}
}

func TestContactConfigurationSchemaAndDefaults(t *testing.T) {
	var cfg ServerConfig
	input := []byte("server:\n  fqdn: api.example.org\ncontact:\n  admin:\n    email: ops@example.org\n    webhooks_discord: https://discord.example/hook\n  security:\n    email: ''\n  abuse:\n    webhooks_generic: https://hooks.example/custom\n  general:\n    email: hello@example.org\n  dpo:\n    name: Privacy Officer\n    email: dpo@example.org\n")
	if err := yaml.Unmarshal(input, &cfg); err != nil {
		t.Fatalf("decode contact config: %v", err)
	}
	applyDefaults(&cfg)
	contact := cfg.Contact
	if contact.Admin.Email != "ops@example.org" || contact.Security.Email != "" || contact.Abuse.Email != "" || contact.General.Email != "hello@example.org" {
		t.Fatalf("contact emails = %+v", contact)
	}
	if contact.DPO.Name != "Privacy Officer" || contact.DPO.Email != "dpo@example.org" {
		t.Fatalf("DPO config was not preserved: %+v", contact.DPO)
	}
	if contact.Admin.Webhooks["discord"] != "https://discord.example/hook" || contact.Abuse.Webhooks["generic"] != "https://hooks.example/custom" {
		t.Fatalf("contact webhooks = admin:%v abuse:%v", contact.Admin.Webhooks, contact.Abuse.Webhooks)
	}
	defaults := getDefaultConfig()
	if defaults.Contact.Admin.Email != "webmaster@{fqdn}" || defaults.Contact.Abuse.Email != "" || defaults.Contact.General.Email != "" {
		t.Fatalf("contact email defaults = %+v", defaults.Contact)
	}
	defaults.Server.FQDN = "mail.example.org"
	applyDefaults(defaults)
	if defaults.Contact.Admin.Email != "webmaster@mail.example.org" {
		t.Fatalf("default admin email = %q", defaults.Contact.Admin.Email)
	}
	if defaults.Contact.Security.Email != "security@mail.example.org" {
		t.Fatalf("default security email = %q", defaults.Contact.Security.Email)
	}
}

func TestOverlayConfigurationDefaults(t *testing.T) {
	defaults := &ServerConfig{}
	applyDefaults(defaults)
	if defaults.Server.Tor.MaxCircuits != 32 || defaults.Server.Tor.VirtualPort != 80 || defaults.Server.Tor.BandwidthRate != "1 MB" || defaults.Server.Tor.BandwidthBurst != "2 MB" {
		t.Fatalf("Tor defaults = %+v", defaults.Server.Tor)
	}
	if defaults.Server.I2P.Enabled == nil || *defaults.Server.I2P.Enabled != paths.IsContainer() || defaults.Server.I2P.SAMAddress != "127.0.0.1:7656" || defaults.Server.I2P.BootstrapTimeout != 300 {
		t.Fatalf("I2P defaults = %+v, container=%t", defaults.Server.I2P, paths.IsContainer())
	}
	validI2P := defaults.Server.I2P
	for _, timeout := range []int{29, 601} {
		invalidI2P := validI2P
		invalidI2P.BootstrapTimeout = timeout
		if err := validateOverlayConfig(defaults.Server.Tor, invalidI2P); err == nil {
			t.Errorf("validateOverlayConfig accepted I2P bootstrap_timeout=%d", timeout)
		}
	}
	disabled := false
	configured := &ServerConfig{Server: ServerSettings{I2P: I2PServerConfig{Enabled: &disabled}}}
	applyDefaults(configured)
	if configured.Server.I2P.Enabled == nil || *configured.Server.I2P.Enabled {
		t.Fatalf("explicit server.i2p.enabled=false was not preserved: %+v", configured.Server.I2P)
	}
}

func TestEmailSenderDoesNotUseLocalhostFallback(t *testing.T) {
	configuration := getDefaultConfig()
	configuration.Server.FQDN = "localhost"
	configuration.Server.Notifications.Email.From.Email = ""
	applyDefaults(configuration)
	if got := configuration.Server.Notifications.Email.From.Email; got != "" {
		t.Fatalf("sender address = %q, want no derived address for localhost", got)
	}
}

func TestOverlayDropInConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "50-i2p.yml")
	if err := os.WriteFile(path, []byte("i2p:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := getDefaultConfig()
	if err := mergeOverlayConfigFile(path, &cfg.Server); err != nil {
		t.Fatalf("merge I2P drop-in: %v", err)
	}
	if cfg.Server.I2P.Enabled == nil || !*cfg.Server.I2P.Enabled {
		t.Fatalf("I2P drop-in enabled value = %v, want true", cfg.Server.I2P.Enabled)
	}
}

func TestDNSCredentialsPersistEncryptedAndRemovePlaintext(t *testing.T) {
	root := t.TempDir()
	serverPath := filepath.Join(root, "server.yml")
	secretPath := filepath.Join(root, "secrets.yml")
	if err := os.WriteFile(serverPath, []byte("ssl:\n  letsencrypt:\n    dns:\n      credentials:\n        CF_DNS_API_TOKEN: plaintext-provider-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	settings := LetsEncryptConfig{DNSCredentials: map[string]string{"CF_DNS_API_TOKEN": "plaintext-provider-secret"}}
	if err := persistDNSCredentials(secretPath, []string{serverPath, secretPath}, &settings, key); err != nil {
		t.Fatal(err)
	}
	if settings.DNSCredentials["CF_DNS_API_TOKEN"] != "plaintext-provider-secret" {
		t.Fatal("runtime DNS credentials were not decrypted")
	}
	serverBytes, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverBytes), "plaintext-provider-secret") || strings.Contains(string(serverBytes), "dns_credentials") {
		t.Fatalf("server.yml still contains DNS credentials: %s", serverBytes)
	}
	secretBytes, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(secretBytes), "plaintext-provider-secret") || !strings.Contains(string(secretBytes), encryptedDNSCredentialPrefix) {
		t.Fatalf("secrets.yml did not store an encrypted credential: %s", secretBytes)
	}
	var persisted struct {
		SSL struct {
			LetsEncrypt struct {
				DNS struct {
					Credentials map[string]string `yaml:"credentials"`
				} `yaml:"dns"`
			} `yaml:"letsencrypt"`
		} `yaml:"ssl"`
	}
	if err := yaml.Unmarshal(secretBytes, &persisted); err != nil {
		t.Fatal(err)
	}
	decrypted, err := decryptDNSCredential(persisted.SSL.LetsEncrypt.DNS.Credentials["CF_DNS_API_TOKEN"], make([]byte, 32))
	if err != nil || decrypted != "plaintext-provider-secret" {
		t.Fatalf("decrypt relocated credential = %q, %v", decrypted, err)
	}
}

func TestDNSCredentialsPreserveCiphertextAndSecretEntries(t *testing.T) {
	directory := t.TempDir()
	serverPath := filepath.Join(directory, "server.yml")
	secretPath := filepath.Join(directory, "secrets.yml")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	ciphertext, err := encryptDNSCredential("provider-secret", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	serverContents := "ssl:\n  letsencrypt:\n    dns:\n      credentials:\n        CF_DNS_API_TOKEN: " + ciphertext + "\n"
	if err := os.WriteFile(serverPath, []byte(serverContents), 0o600); err != nil {
		t.Fatal(err)
	}
	secretContents := "ssl:\n  letsencrypt:\n    dns:\n      credentials:\n        EXISTING_PROVIDER: keep-this-ciphertext\n"
	if err := os.WriteFile(secretPath, []byte(secretContents), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := LetsEncryptConfig{DNSCredentials: map[string]string{"CF_DNS_API_TOKEN": ciphertext}}
	paths := []string{serverPath, secretPath}
	if err := persistDNSCredentials(secretPath, paths, &settings, key); err != nil {
		t.Fatalf("relocate encrypted DNS credential: %v", err)
	}
	if settings.DNSCredentials["CF_DNS_API_TOKEN"] != "provider-secret" {
		t.Fatalf("runtime credential = %q, want decrypted value", settings.DNSCredentials["CF_DNS_API_TOKEN"])
	}
	var persisted struct {
		SSL struct {
			LetsEncrypt struct {
				DNS struct {
					Credentials map[string]string `yaml:"credentials"`
				} `yaml:"dns"`
			} `yaml:"letsencrypt"`
		} `yaml:"ssl"`
	}
	secretBytes, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(secretBytes, &persisted); err != nil {
		t.Fatal(err)
	}
	credentials := persisted.SSL.LetsEncrypt.DNS.Credentials
	if credentials["CF_DNS_API_TOKEN"] != ciphertext || credentials["EXISTING_PROVIDER"] != "keep-this-ciphertext" {
		t.Fatalf("persisted DNS credentials = %#v; relocation must preserve ciphertext and unrelated entries", credentials)
	}
	if err := persistDNSCredentials(secretPath, paths, &settings, key); err != nil {
		t.Fatalf("repeat DNS credential relocation: %v", err)
	}
	secondSecretBytes, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(secondSecretBytes) != string(secretBytes) {
		t.Fatalf("repeat relocation changed secrets.yml:\n%s\nwant unchanged:\n%s", secondSecretBytes, secretBytes)
	}
	backup, err := os.ReadFile(serverPath + ".bak")
	if err != nil || string(backup) != serverContents {
		t.Fatalf("source backup = %q, %v; want original source", backup, err)
	}
}

func TestContactCaptchaSecretSourcePrecedence(t *testing.T) {
	directory := t.TempDir()
	primary := filepath.Join(directory, "server.yml")
	dropIn := filepath.Join(directory, "server.d", "50-contact.yml")
	secret := filepath.Join(directory, "secrets.yml")
	for path, contents := range map[string]string{
		primary: "page:\n  contact:\n    captcha:\n      secret_key: primary-secret\n",
		dropIn:  "page:\n  contact:\n    captcha:\n      secret_key: drop-in-secret\n",
		secret:  "server:\n  operator_token: existing-secret\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readContactCaptchaSecretFromSources([]string{primary, dropIn, secret}, secret)
	if err != nil {
		t.Fatal(err)
	}
	if got != "drop-in-secret" {
		t.Fatalf("effective CAPTCHA secret = %q, want last non-secret source value", got)
	}
	if err := os.WriteFile(secret, []byte("page:\n  contact:\n    captcha:\n      secret_key: secret-file-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = readContactCaptchaSecretFromSources([]string{primary, dropIn, secret}, secret)
	if err != nil || got != "secret-file-value" {
		t.Fatalf("secret-file CAPTCHA value = %q, %v; want secrets.yml value", got, err)
	}
	if err := removeContactCaptchaSecret(dropIn); err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(dropIn + ".bak")
	if err != nil || !strings.Contains(string(backup), "drop-in-secret") {
		t.Fatalf("drop-in source backup = %q, %v; want original secret-bearing bytes", backup, err)
	}
}

func TestSSLConfigDropInMergesDNSCredentialsByKey(t *testing.T) {
	directory := t.TempDir()
	firstPath := filepath.Join(directory, "10-ssl.yml")
	secondPath := filepath.Join(directory, "20-ssl.yml")
	secretPath := filepath.Join(directory, "secrets.yml")
	for path, contents := range map[string]string{
		firstPath:  "ssl:\n  enabled: true\n  letsencrypt:\n    dns:\n      provider: cloudflare\n      credentials:\n        FIRST: one\n        SHARED: first\n",
		secondPath: "ssl:\n  letsencrypt:\n    dns:\n      credentials:\n        SECOND: two\n        SHARED: second\n",
		secretPath: "ssl:\n  letsencrypt:\n    dns:\n      credentials:\n        SECRET: private\n",
	} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	settings := SSLConfig{}
	for _, path := range []string{firstPath, secondPath, secretPath} {
		if err := mergeSSLConfigFile(path, &settings); err != nil {
			t.Fatalf("merge %s: %v", filepath.Base(path), err)
		}
	}
	if !settings.Enabled || settings.LetsEncrypt.DNSProvider != "cloudflare" {
		t.Fatalf("merged SSL settings = %+v", settings)
	}
	want := map[string]string{"FIRST": "one", "SECOND": "two", "SHARED": "second", "SECRET": "private"}
	if !reflect.DeepEqual(settings.LetsEncrypt.DNSCredentials, want) {
		t.Fatalf("merged DNS credentials = %#v, want %#v", settings.LetsEncrypt.DNSCredentials, want)
	}
}

func TestSecretsConfigLoadsOnlyAllowedCredentialPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	contents := `server:
  operator_token: adm_secret
notify:
  email:
    smtp:
      password: smtp-secret
db:
  url: libsql://db.example.test?authToken=db-secret
  token: separate-db-token
  driver: sqlite
  cache:
    url: valkey://:cache-secret@cache.example.test:6379/0
    password: cache-password
    host: ignored-cache-host
page:
  contact:
    captcha:
      secret_key: captcha-secret
ssl:
  letsencrypt:
    dns:
      credentials:
        CF_DNS_API_TOKEN: enc:v1:encrypted-value
backup:
  encryption:
    password: backup-secret
metric:
  prometheus:
    token: metrics-secret
contact:
  admin:
    email: ignored@example.test
    webhooks_telegram: https://hooks.example.test/secret
    webhooks_discord_secret: webhook-signing-secret
security:
  encryption_key: encryption-secret
  encryption_key_version: 7
  allowlist: [198.51.100.1]
data:
  cve:
    source: https://nvd.nist.gov/feeds/json/cve/2.0
web:
  ui:
    theme: dark
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := getDefaultConfig()
	cfg.Server.Security.Allowlist = []SecurityIPEntry{{CIDR: "192.0.2.10"}}
	cfg.Server.Notifications.Email.Enabled = true
	cfg.Server.Cache.Host = "configured-cache-host"
	cfg.Server.Pages.Contact.Captcha = "simple"
	cfg.Server.SSL.Enabled = true
	cfg.Server.SSL.LetsEncrypt.Enabled = true
	cfg.Server.SSL.LetsEncrypt.DNSProvider = "configured-provider"
	cfg.Server.Backup.Retention.MaxBackups = 3
	cfg.Server.Metrics.Enabled = true
	cfg.Contact.Admin.Email = "configured@example.test"
	cfg.Data.CVE.Source = "configured-cve-source"
	cfg.Web.UI.Theme = "light"

	hasDatabaseURL, err := mergeSecretsConfigFile(path, cfg, []string{path})
	if err != nil {
		t.Fatalf("merge secrets: %v", err)
	}
	if !hasDatabaseURL || cfg.Server.Token != "adm_secret" || cfg.Server.Security.EncryptionKey != "encryption-secret" || cfg.Server.Security.EncryptionKeyVersion != 7 {
		t.Fatalf("allowed server secrets not merged: token=%q key=%q version=%d dbURL=%q hasURL=%v", cfg.Server.Token, cfg.Server.Security.EncryptionKey, cfg.Server.Security.EncryptionKeyVersion, cfg.Server.Database.URL, hasDatabaseURL)
	}
	if cfg.Server.Notifications.Email.SMTP.Password != "smtp-secret" || cfg.Server.Cache.Password != "cache-password" || cfg.Server.Cache.URL == "" || cfg.Server.Database.Token != "separate-db-token" {
		t.Fatalf("allowed connection secrets not merged: smtp=%q cache=%+v database=%+v", cfg.Server.Notifications.Email.SMTP.Password, cfg.Server.Cache, cfg.Server.Database)
	}
	if cfg.Server.Pages.Contact.CaptchaSecretKey != "captcha-secret" || cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "enc:v1:encrypted-value" || cfg.Server.Backup.EncryptionPassword != "backup-secret" {
		t.Fatalf("allowed service secrets not merged: captcha=%q dns=%#v backup=%q", cfg.Server.Pages.Contact.CaptchaSecretKey, cfg.Server.SSL.LetsEncrypt.DNSCredentials, cfg.Server.Backup.EncryptionPassword)
	}
	if cfg.Server.Metrics.Auth.Tokens["prometheus"] != "metrics-secret" || cfg.Server.Metrics.Auth.Tokens["custom"] != "" || cfg.Contact.Admin.Webhooks["telegram"] != "https://hooks.example.test/secret" || cfg.Contact.Admin.WebhookSecrets["discord"] != "webhook-signing-secret" {
		t.Fatalf("allowed monitoring/webhook secrets not merged: metrics=%#v contact=%+v", cfg.Server.Metrics.Auth.Tokens, cfg.Contact.Admin)
	}
	if cfg.Server.Security.Allowlist[0].CIDR != "192.0.2.10" || !cfg.Server.Notifications.Email.Enabled || cfg.Server.Cache.Host != "configured-cache-host" || cfg.Server.Pages.Contact.Captcha != "simple" || !cfg.Server.SSL.Enabled || !cfg.Server.SSL.LetsEncrypt.Enabled || cfg.Server.SSL.LetsEncrypt.DNSProvider != "configured-provider" || cfg.Server.Backup.Retention.MaxBackups != 3 || !cfg.Server.Metrics.Enabled || cfg.Contact.Admin.Email != "configured@example.test" || cfg.Data.CVE.Source != "configured-cve-source" || cfg.Web.UI.Theme != "light" {
		t.Fatalf("non-secret secrets.yml values overrode normal config: %+v", cfg)
	}
}

func TestSecretsConfigLoadsCanonicalCredentialPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	contents := `db:
  password: database-password
  token: database-token
  cache:
    password: cache-password
notify:
  email:
    smtp:
      password: smtp-password
page:
  contact:
    captcha:
      secret_key: captcha-secret
ssl:
  letsencrypt:
    dns:
      credentials:
        CF_DNS_API_TOKEN: dns-secret
metric:
  prometheus:
    token: prometheus-secret
  loki:
    push_token: loki-push-secret
    status_token: loki-status-secret
backup:
  encryption:
    password: backup-password
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := getDefaultConfig()
	cfg.Server.Database.Driver = "libsql"
	cfg.Server.Database.URL = "libsql://db.example.test"
	if _, err := mergeSecretsConfigFile(path, cfg, []string{path}); err != nil {
		t.Fatalf("merge canonical secrets: %v", err)
	}
	if cfg.Server.Database.Password != "database-password" || cfg.Server.Database.Token != "database-token" {
		t.Errorf("canonical database secrets = password %q, token %q", cfg.Server.Database.Password, cfg.Server.Database.Token)
	}
	if cfg.Server.Cache.Password != "cache-password" || cfg.Server.Notifications.Email.SMTP.Password != "smtp-password" {
		t.Errorf("canonical connection secrets = cache %q, SMTP %q", cfg.Server.Cache.Password, cfg.Server.Notifications.Email.SMTP.Password)
	}
	if cfg.Server.Pages.Contact.CaptchaSecretKey != "captcha-secret" || cfg.Server.SSL.LetsEncrypt.DNSCredentials["CF_DNS_API_TOKEN"] != "dns-secret" {
		t.Errorf("canonical service secrets = CAPTCHA %q, DNS %#v", cfg.Server.Pages.Contact.CaptchaSecretKey, cfg.Server.SSL.LetsEncrypt.DNSCredentials)
	}
	if cfg.Server.Metrics.Auth.Tokens["prometheus"] != "prometheus-secret" || cfg.Server.Metrics.Loki.Token.Push != "loki-push-secret" || cfg.Server.Metrics.Loki.Token.Pull != "loki-status-secret" {
		t.Errorf("canonical metrics secrets = tokens %#v, Loki %#v", cfg.Server.Metrics.Auth.Tokens, cfg.Server.Metrics.Loki.Token)
	}
	if cfg.Server.Backup.EncryptionPassword != "backup-password" {
		t.Errorf("canonical backup password = %q", cfg.Server.Backup.EncryptionPassword)
	}
	cfg.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	cfg.Server.Security.EncryptionKeyVersion = 1
	if err := persistConfigSecrets(path, cfg); err != nil {
		t.Fatalf("persist canonical secrets: %v", err)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var persisted yaml.Node
	if err := yaml.Unmarshal(stored, &persisted); err != nil {
		t.Fatalf("parse persisted secrets: %v", err)
	}
	database := mappingValue(&persisted, "db")
	if got := mappingValue(database, "password"); got == nil || got.Value != "database-password" {
		t.Fatalf("persisted database password = %#v, want canonical db.password", got)
	}
	serverConfig, err := persistentConfigYAML(cfg)
	if err != nil {
		t.Fatalf("marshal persistent server config: %v", err)
	}
	var persistent yaml.Node
	if err := yaml.Unmarshal(serverConfig, &persistent); err != nil {
		t.Fatalf("parse persistent server config: %v", err)
	}
	if strings.Contains(string(serverConfig), "database-password") || mappingValue(mappingValue(&persistent, "db"), "password") != nil {
		t.Fatalf("persistent server config contains a database password: %s", serverConfig)
	}
}

func TestSecretsConfigLoadsCanonicalMetricCredentials(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	contents := `metric:
  prometheus:
    token: prometheus-secret
  grafana:
    token: grafana-secret
  loki:
    user: loki-user
    password: loki-password
    push_token: loki-push-secret
    status_token: loki-status-secret
`
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := getDefaultConfig()
	if _, err := mergeSecretsConfigFile(path, cfg, []string{path}); err != nil {
		t.Fatalf("merge canonical metric secrets: %v", err)
	}
	if cfg.Server.Metrics.Auth.Tokens["prometheus"] != "prometheus-secret" || cfg.Server.Metrics.Auth.Tokens["grafana"] != "grafana-secret" || cfg.Server.Metrics.Auth.Tokens["loki"] != "loki-status-secret" {
		t.Fatalf("metric auth tokens = %#v", cfg.Server.Metrics.Auth.Tokens)
	}
	if got := cfg.Server.Metrics.Loki; got.Username != "loki-user" || got.Password != "loki-password" || got.Token.Push != "loki-push-secret" || got.Token.Pull != "loki-status-secret" {
		t.Fatalf("Loki secrets = %+v", got)
	}
}

func TestSecretsConfigIgnoresUncredentialedURLs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	if err := os.WriteFile(path, []byte("db:\n  url: libsql://db.example.test\n  cache:\n    url: valkey://cache.example.test:6379\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := getDefaultConfig()
	cfg.Server.Database.URL = "libsql://configured.example.test?authToken=configured"
	cfg.Server.Cache.URL = "valkey://:configured@cache.example.test:6379/0"
	hasDatabaseURL, err := mergeSecretsConfigFile(path, cfg, []string{path})
	if err != nil {
		t.Fatal(err)
	}
	if hasDatabaseURL || cfg.Server.Database.URL != "libsql://configured.example.test?authToken=configured" || cfg.Server.Cache.URL != "valkey://:configured@cache.example.test:6379/0" {
		t.Fatalf("uncredentialed secret URLs were accepted: hasDB=%v database=%q cache=%q", hasDatabaseURL, cfg.Server.Database.URL, cfg.Server.Cache.URL)
	}
}

func TestLoadConfigSecretsOnlyOverrideAllowedValues(t *testing.T) {
	directory := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(directory, "data"))
	dropIns := filepath.Join(directory, "server.d")
	if err := os.MkdirAll(dropIns, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(directory, "server.yml"):  "server:\n  port: \"64001\"\nssl:\n  enabled: true\n",
		filepath.Join(dropIns, "branding.yml"):  "web:\n  ui:\n    theme: light\n",
		filepath.Join(dropIns, "metrics.yml"):   "metric:\n  enabled: true\n  prometheus:\n    token: area-token\n",
		filepath.Join(directory, "secrets.yml"): "server:\n  operator_token: adm_secret\nssl:\n  enabled: false\nmetric:\n  enabled: false\n  prometheus:\n    token: mtr_secret\nweb:\n  ui:\n    theme: dark\n",
	}
	for path, contents := range files {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Token != "adm_secret" || cfg.Server.Metrics.Auth.Tokens["prometheus"] != "mtr_secret" {
		t.Fatalf("allowed secrets were not loaded: operator token=%q metrics token=%q", cfg.Server.Token, cfg.Server.Metrics.Auth.Tokens["prometheus"])
	}
	if !cfg.Server.SSL.Enabled || !cfg.Server.Metrics.Enabled || cfg.Web.UI.Theme != "light" {
		t.Fatalf("non-secret secrets.yml values overrode normal configuration: ssl=%v metrics=%v theme=%q", cfg.Server.SSL.Enabled, cfg.Server.Metrics.Enabled, cfg.Web.UI.Theme)
	}
	contents, err := os.ReadFile(filepath.Join(directory, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), "enabled: false") || !strings.Contains(string(contents), "theme: dark") {
		t.Fatal("ignored non-credential values were removed from secrets.yml")
	}
}

func TestWarnNonCredentialSecretsNamesKeysOnlyOnce(t *testing.T) {
	var document yaml.Node
	input := []byte("server:\n  operator_token: adm_secret\nssl:\n  enabled: false\n  enabled: true\nmetric:\n  prometheus:\n    token: mtr_secret\nweb:\n  ui:\n    theme: dark\n")
	if err := yaml.Unmarshal(input, &document); err != nil {
		t.Fatal(err)
	}
	original, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatal(err)
	}
	originalLogWriter := log.Writer()
	var logOutput bytes.Buffer
	log.SetOutput(&logOutput)
	warnNonCredentialSecrets("secrets.yml", &document)
	log.SetOutput(originalLogWriter)
	warnings := logOutput.String()
	for _, key := range []string{"ssl.enabled", "web.ui.theme"} {
		if count := strings.Count(warnings, "key="+key+";"); count != 1 {
			t.Errorf("non-credential key %q produced %d warnings, want one", key, count)
		}
	}
	if strings.Contains(warnings, "adm_secret") || strings.Contains(warnings, "mtr_secret") {
		t.Fatal("secrets.yml warning exposed a credential value")
	}
	updated, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(updated, original) {
		t.Fatal("warning scan changed secrets.yml content")
	}
}

func TestLoadConfigRemovesUnsupportedServerKeys(t *testing.T) {
	directory := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(directory, "data"))
	contents := "server:\n  port: \"64002\"\n  logging:\n    level: debug\n  database:\n    driver: mysql\n    url: mysql://legacy.example/jokes\n  pages:\n    about:\n      content: unsupported about text\n"
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with unsupported keys: %v", err)
	}
	if cfg.Server.Logs.Level == "debug" || cfg.Server.Database.Driver != "sqlite" {
		t.Fatalf("unsupported nested server keys affected active settings: logs=%+v database=%+v", cfg.Server.Logs, cfg.Server.Database)
	}
	entries, err := os.ReadDir(filepath.Join(directory, "server.d"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("unknown keys unexpectedly created drop-ins: %v", entries)
	}
	cleaned, err := os.ReadFile(filepath.Join(directory, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cleaned, []byte("logging:")) || bytes.Contains(cleaned, []byte("database:")) || bytes.Contains(cleaned, []byte("about:")) {
		t.Fatalf("unsupported nested server keys remain in server.yml: %s", cleaned)
	}
	backup, err := os.ReadFile(filepath.Join(directory, "server.yml.bak"))
	if err != nil || string(backup) != contents {
		t.Fatalf("unknown-key backup = %q, %v; want original source", backup, err)
	}
}

func TestLoadConfigIgnoresUnknownLegacyCORSOrigins(t *testing.T) {
	directory := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(directory, "data"))
	contents := "server:\n  port: \"64002\"\n  cors:\n    allowed_origins:\n      - https://one.example.test\n      - https://two.example.test\n"
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Web.CORS != "*" {
		t.Fatalf("web.cors = %q, want the configured default for an unknown legacy key", cfg.Web.CORS)
	}
}

func TestLoadConfigPreservesExplicitlyDisabledCORS(t *testing.T) {
	directory := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(directory, "data"))
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("server:\n  port: \"64002\"\nweb:\n  cors: \"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Web.CORS != "" {
		t.Fatalf("web.cors = %q, want explicitly disabled policy", cfg.Web.CORS)
	}
}

func TestMergeLogsConfigFilePreservesUnspecifiedValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.yml")
	if err := os.WriteFile(path, []byte("logging:\n  level: info\n  error_log:\n    enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serverEnabled := true
	errorEnabled := true
	current := LogsConfig{
		Level: "debug", LevelSet: true, FollowMode: false,
		Access: "custom-access.log", Server: "custom-server.log",
		ServerPolicy: LogKindConfig{Enabled: &serverEnabled, Format: "json"},
		Error:        LogKindConfig{Enabled: &errorEnabled, Format: "text"},
	}
	if err := mergeLogsConfigFile(path, &current); err != nil {
		t.Fatalf("mergeLogsConfigFile: %v", err)
	}
	if current.Level != "info" || current.LevelSet != true || current.Access != "custom-access.log" || current.Server != "custom-server.log" {
		t.Fatalf("partial logs merge lost existing values: %+v", current)
	}
	if current.ServerPolicy.Enabled == nil || !*current.ServerPolicy.Enabled || current.ServerPolicy.Format != "json" {
		t.Fatalf("partial logs merge lost server policy: %+v", current.ServerPolicy)
	}
	if current.Error.Enabled == nil || *current.Error.Enabled || current.Error.Format != "text" {
		t.Fatalf("partial logs merge did not preserve and override error policy: %+v", current.Error)
	}
}

func TestContactInternalRecipientFallbacks(t *testing.T) {
	contact := ContactConfig{
		Admin:    ContactRoleConfig{Email: "admin@example.org", Webhooks: map[string]string{"telegram": "admin-telegram", "discord": "admin-discord"}},
		Security: ContactRoleConfig{Email: "", Webhooks: map[string]string{"discord": ""}},
		Abuse:    ContactRoleConfig{Email: "", Webhooks: map[string]string{"telegram": ""}},
		General:  ContactRoleConfig{Email: "general@example.org", Webhooks: map[string]string{"telegram": "general-telegram"}},
	}
	for role, want := range map[string]string{"admin": "admin@example.org", "security": "admin@example.org", "abuse": "general@example.org", "general": "general@example.org", "unknown": ""} {
		if got := contact.ResolveContactEmail(role); got != want {
			t.Errorf("ResolveContactEmail(%q) = %q, want %q", role, got, want)
		}
	}
	if got := contact.ResolveContactEmail("abuse"); got != "general@example.org" {
		t.Fatalf("abuse fallback = %q", got)
	}
	webhooks := contact.ResolveContactWebhooks("abuse")
	if webhooks["telegram"] != "general-telegram" || webhooks["discord"] != "admin-discord" {
		t.Fatalf("abuse webhook fallback = %v", webhooks)
	}
	security := contact.ResolveContactWebhooks("security")
	if security["discord"] != "admin-discord" {
		t.Fatalf("security webhook fallback = %v", security)
	}
}

func TestContactWebhookFallbackKeepsURLAndSigningSecretTogether(t *testing.T) {
	contact := ContactConfig{
		Abuse:   ContactRoleConfig{Webhooks: map[string]string{"discord": ""}, WebhookSecrets: map[string]string{"discord": "abuse-secret"}},
		General: ContactRoleConfig{Webhooks: map[string]string{"discord": "https://general.example/hook"}, WebhookSecrets: map[string]string{"discord": "general-secret"}},
		Admin:   ContactRoleConfig{Webhooks: map[string]string{"slack": "https://admin.example/hook"}, WebhookSecrets: map[string]string{"slack": "admin-secret"}},
	}
	resolved := contact.ResolveContactWebhookEndpoints("abuse")
	if got := resolved["discord"]; got.URL != "https://general.example/hook" || got.Secret != "general-secret" {
		t.Fatalf("general webhook fallback = %+v", got)
	}
	if got := resolved["slack"]; got.URL != "https://admin.example/hook" || got.Secret != "admin-secret" {
		t.Fatalf("admin webhook fallback = %+v", got)
	}
}

func TestContactWebhookSecretRoundTripAndConfigRemoval(t *testing.T) {
	secretPath := filepath.Join(t.TempDir(), "secrets.yml")
	contact := ContactConfig{Admin: ContactRoleConfig{
		Webhooks:       map[string]string{"generic": "https://hooks.example/opaque", "slack": "https://hooks.example/slack"},
		WebhookSecrets: map[string]string{"slack": "operator-provided-key"},
	}}
	if err := persistContactWebhookSecrets(secretPath, &contact, true); err != nil {
		t.Fatalf("persist contact webhook secrets: %v", err)
	}
	if !contact.Admin.WebhookSecretsCreated["generic"] {
		t.Fatal("empty signing secret should be generated for a configured URL")
	}
	decodedSecret, err := base64.StdEncoding.DecodeString(contact.Admin.WebhookSecrets["generic"])
	if err != nil || len(decodedSecret) != 32 {
		t.Fatalf("generated signing secret length = %d, error = %v", len(decodedSecret), err)
	}
	var loaded ServerConfig
	if _, err := mergeSecretsConfigFile(secretPath, &loaded, nil); err != nil {
		t.Fatalf("load webhook secrets: %v", err)
	}
	if loaded.Contact.Admin.Webhooks["generic"] != "https://hooks.example/opaque" || loaded.Contact.Admin.WebhookSecrets["generic"] != contact.Admin.WebhookSecrets["generic"] || loaded.Contact.Admin.WebhookSecrets["slack"] != "operator-provided-key" {
		t.Fatalf("loaded webhook configuration = %+v", loaded.Contact.Admin)
	}
	legacyPath := filepath.Join(t.TempDir(), "server.yml")
	if err := os.WriteFile(legacyPath, []byte("contact:\n  admin:\n    email: ops@example.org\n    webhooks_generic: https://hooks.example/old\n    webhooks_generic_secret: old-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeContactWebhooks(legacyPath); err != nil {
		t.Fatalf("remove webhook values from config: %v", err)
	}
	data, err := os.ReadFile(legacyPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "hooks.example") || strings.Contains(string(data), "old-secret") {
		t.Fatalf("webhook values remain in config file: %s", data)
	}
	if !strings.Contains(string(data), "ops@example.org") {
		t.Fatalf("non-secret sibling setting was removed: %s", data)
	}
}

func TestTokenIdlePurgeDaysDefaultAndValidation(t *testing.T) {
	cfg := getDefaultConfig()
	if cfg.Server.Tokens.IdlePurgeDays != 0 {
		t.Fatalf("default idle purge days = %d, want 0", cfg.Server.Tokens.IdlePurgeDays)
	}
	cfg.Server.Tokens.IdlePurgeDays = -1
	applyDefaults(cfg)
	if cfg.Server.Tokens.IdlePurgeDays != 0 {
		t.Fatalf("negative idle purge days = %d, want fallback 0", cfg.Server.Tokens.IdlePurgeDays)
	}
	var decoded ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  tokens:\n    idle_purge_days: 30\n"), &decoded); err != nil {
		t.Fatalf("decode idle purge days: %v", err)
	}
	if decoded.Server.Tokens.IdlePurgeDays != 30 {
		t.Fatalf("decoded idle purge days = %d, want 30", decoded.Server.Tokens.IdlePurgeDays)
	}
}

func TestDatabaseCheckDefaultSchedulerTask(t *testing.T) {
	task, ok := defaultSchedulerTasks()["database_check"]
	if !ok || task.Schedule != "@every 1m" || !task.IsEnabled(false) {
		t.Fatalf("database_check task = %+v, present=%v", task, ok)
	}
}

func TestDiskCheckDefaultSchedulerTaskOwnsCadence(t *testing.T) {
	task, ok := defaultSchedulerTasks()["disk_check"]
	if !ok || task.Schedule != "@every 5m" || !task.IsEnabled(false) {
		t.Fatalf("disk_check task = %+v, present=%v", task, ok)
	}
}

func TestSelfHealthCheckDefaultSchedulerTask(t *testing.T) {
	task, ok := defaultSchedulerTasks()["healthcheck_self"]
	if !ok || task.Schedule != "@every 5m" || !task.IsEnabled(false) {
		t.Fatalf("healthcheck_self task = %+v, present=%v", task, ok)
	}
}

func TestEmailSMTPConfigDecodeRejectsLegacyBoolean(t *testing.T) {
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  notifications:\n    email:\n      smtp:\n        host: smtp.example.org\n        port: 465\n        username: relay\n        tls: tls\n      from:\n        name: Jokes\n        email: no-reply@example.org\n      reply_to: help@example.org\n      events:\n        startup: true\n        backup_failed: false\n"), &configured); err != nil {
		t.Fatalf("decode SMTP configuration: %v", err)
	}
	if configured.Server.Notifications.Email.SMTP.Host != "smtp.example.org" || configured.Server.Notifications.Email.SMTP.Port != 465 || configured.Server.Notifications.Email.SMTP.TLS != "tls" {
		t.Fatalf("SMTP config = %+v", configured.Server.Notifications.Email.SMTP)
	}
	if configured.Server.Notifications.Email.From.Name != "Jokes" || configured.Server.Notifications.Email.From.Email != "no-reply@example.org" || configured.Server.Notifications.Email.ReplyTo != "help@example.org" {
		t.Fatalf("email identity = %+v", configured.Server.Notifications.Email)
	}
	if !configured.Server.Notifications.Email.Events["startup"] || configured.Server.Notifications.Email.Events["backup_failed"] {
		t.Fatalf("email event preferences = %+v", configured.Server.Notifications.Email.Events)
	}
	var legacy ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  notifications:\n    email: true\n"), &legacy); err == nil {
		t.Fatal("legacy scalar email setting was accepted")
	}
}

func TestSMTPEnvironmentSeedsOnlyFirstRun(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "server.yml")
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	cfg := getDefaultConfig()
	t.Setenv("SMTP_HOST", "relay.example.org")
	t.Setenv("SMTP_PORT", "2465")
	t.Setenv("SMTP_USERNAME", "mailer")
	t.Setenv("SMTP_PASSWORD", "secret")
	t.Setenv("SMTP_TLS", "tls")
	t.Setenv("SMTP_FROM_NAME", "Example Mailer")
	t.Setenv("SMTP_FROM_EMAIL", "no-reply@example.org")
	if err := seedSMTPEnvironment([]string{configPath, secretPath}, secretPath, cfg); err != nil {
		t.Fatalf("seed SMTP environment: %v", err)
	}
	toWrite := *cfg
	toWrite.Server.Notifications.Email.SMTP.Password = ""
	if err := createDefaultConfig(configPath, &toWrite); err != nil {
		t.Fatalf("create default config: %v", err)
	}
	serverData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read seeded config: %v", err)
	}
	var serverDocument yaml.Node
	if err := yaml.Unmarshal(serverData, &serverDocument); err != nil {
		t.Fatalf("decode seeded config: %v", err)
	}
	if got := configNodeAt(&serverDocument, "notify", "email", "smtp", "host"); got == nil || got.Value != "relay.example.org" {
		t.Fatalf("persisted SMTP host = %#v", got)
	}
	if got := configNodeAt(&serverDocument, "notify", "email", "smtp", "password"); got != nil {
		t.Fatalf("SMTP password leaked into server config: %#v", got)
	}
	if password, err := readSMTPPasswordSecret(secretPath); err != nil || password != "secret" {
		t.Fatalf("SMTP password secret = %q, error = %v", password, err)
	}
	if cfg.Server.Notifications.Email.SMTP != (EmailSMTPConfig{Host: "relay.example.org", Port: 2465, Username: "mailer", Password: "secret", TLS: "tls"}) {
		t.Fatalf("first-run SMTP seed = %+v", cfg.Server.Notifications.Email.SMTP)
	}
	if cfg.Server.Notifications.Email.From.Name != "Example Mailer" || cfg.Server.Notifications.Email.From.Email != "no-reply@example.org" {
		t.Fatalf("email identity = %+v", cfg.Server.Notifications.Email.From)
	}
	t.Setenv("SMTP_HOST", "changed.example.org")
	t.Setenv("SMTP_PORT", "2525")
	t.Setenv("SMTP_PASSWORD", "changed")
	got, err := applyEnvironment(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got.Server.Notifications.Email.SMTP.Host != "relay.example.org" || got.Server.Notifications.Email.SMTP.Port != 2465 || got.Server.Notifications.Email.SMTP.Password != "secret" {
		t.Fatalf("later SMTP environment changed configuration: %+v", got.Server.Notifications.Email.SMTP)
	}
}

func TestCacheEnvironmentURLEnablesValkey(t *testing.T) {
	t.Setenv("CACHE_URL", "valkey://cache.internal:6379/2")
	settings := getDefaultConfig().Server.Cache
	if err := seedCacheEnvironment(filepath.Join(t.TempDir(), "server.yml"), filepath.Join(t.TempDir(), "secrets.yml"), &settings); err != nil {
		t.Fatalf("seedCacheEnvironment() error = %v", err)
	}
	if settings.Type != "valkey" || settings.Host != "cache.internal" || settings.Port != 6379 || settings.DB != 2 {
		t.Fatalf("CACHE_URL environment config = %+v", settings)
	}
}

func TestCacheEnvironmentURLPreservesRawReservedPasswordInSecrets(t *testing.T) {
	value := "valkey://user:one@two:/?#[] @cache.internal:6379/2"
	configPath := filepath.Join(t.TempDir(), "server.yml")
	secretPath := filepath.Join(t.TempDir(), "secrets.yml")
	t.Setenv("CACHE_URL", value)
	settings := getDefaultConfig().Server.Cache
	if err := seedCacheEnvironment(configPath, secretPath, &settings); err != nil {
		t.Fatalf("seedCacheEnvironment() error = %v", err)
	}
	if settings.Type != "valkey" || settings.Host != "cache.internal" || settings.Password != "one@two:/?#[] " {
		t.Fatalf("normalized CACHE_URL = %+v", settings)
	}
	secretBytes, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretBytes), value) {
		t.Fatalf("secrets.yml did not preserve the raw credential URL: %s", secretBytes)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("credentialed CACHE_URL unexpectedly created server.yml: %v", err)
	}
}

func TestRateLimitDefaultsFollowEndpointClasses(t *testing.T) {
	configuration := getDefaultConfig()
	applyDefaults(configuration)
	limits := configuration.Server.RateLimit
	if limits.Read != (RateLimitWindowConfig{Requests: 120, Window: 60}) ||
		limits.Write != (RateLimitWindowConfig{Requests: 10, Window: 60}) ||
		limits.Health != (RateLimitWindowConfig{Requests: 120, Window: 60}) ||
		limits.Strict != (RateLimitWindowConfig{Requests: 10, Window: 900}) ||
		limits.AuthFailures != (RateLimitWindowConfig{Requests: 5, Window: 900}) || limits.GlobalBurst != 240 {
		t.Fatalf("rate limit defaults = %+v", limits)
	}
}

func TestCanonicalLimitRateConfigurationIsInternalized(t *testing.T) {
	input := []byte("limit:\n  rate:\n    read:\n      requests: 10000\n    write:\n      requests: 10000\n    health:\n      requests: 10000\n    per_client_max: 20000\n  max_body_size: 10MB\n  timeout:\n    read: 10s\n    write: 20s\n")
	data := internalizeConfigData(input)
	var document struct {
		Server struct {
			RateLimit RateLimitConfig     `yaml:"rate_limit"`
			Limits    RequestLimitsConfig `yaml:"limits"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode internalized canonical limits: %v", err)
	}
	if document.Server.RateLimit.Read.Requests != 10000 || document.Server.RateLimit.Write.Requests != 10000 || document.Server.RateLimit.Health.Requests != 10000 || document.Server.RateLimit.GlobalBurst != 20000 {
		t.Fatalf("canonical rate limits were not preserved: %+v", document.Server.RateLimit)
	}
	if document.Server.Limits.MaxBodySize != "10MB" || document.Server.Limits.ReadTimeout != "10s" || document.Server.Limits.WriteTimeout != "20s" {
		t.Fatalf("canonical request limits were not preserved: %+v", document.Server.Limits)
	}
}

func TestInvalidCacheEnvironmentErrorDoesNotExposeURL(t *testing.T) {
	secretURL := "redis://:sensitive-password@cache.example:bad/0"
	t.Setenv("CACHE_URL", secretURL)
	settings := getDefaultConfig().Server.Cache
	err := seedCacheEnvironment(filepath.Join(t.TempDir(), "server.yml"), filepath.Join(t.TempDir(), "secrets.yml"), &settings)
	if err == nil || strings.Contains(err.Error(), "sensitive-password") || strings.Contains(err.Error(), "cache.example") {
		t.Fatalf("invalid CACHE_URL error leaked value or was accepted: %v", err)
	}
}

func TestSMTPPasswordSecretHelpers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	if err := writeSMTPPasswordSecret(path, "smtp-secret-value"); err != nil {
		t.Fatal(err)
	}
	password, err := readSMTPPasswordSecret(path)
	if err != nil || password != "smtp-secret-value" {
		t.Fatalf("read SMTP secret = %q, %v", password, err)
	}
	if err := removeSMTPPassword(path); err != nil {
		t.Fatal(err)
	}
	password, err = readSMTPPasswordSecret(path)
	if err != nil || password != "" {
		t.Fatalf("read removed SMTP secret = %q, %v", password, err)
	}
}

func TestDatabaseTokenSecretHelpers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	if err := writeDatabaseTokenSecret(path, "database-auth-token"); err != nil {
		t.Fatal(err)
	}
	token, err := readDatabaseToken(path)
	if err != nil || token != "database-auth-token" {
		t.Fatalf("read database token = %q, %v", token, err)
	}
	if err := removeDatabaseToken(path); err != nil {
		t.Fatal(err)
	}
	token, err = readDatabaseToken(path)
	if err != nil || token != "" {
		t.Fatalf("read removed database token = %q, %v", token, err)
	}
}

func TestBackupRetentionConfigDefaultsAndDecode(t *testing.T) {
	defaults := getDefaultConfig()
	applyDefaults(defaults)
	if defaults.Server.Backup.EncryptionEnabled() {
		t.Fatal("backup encryption must be disabled without a configured password")
	}
	if defaults.Server.Backup.Retention != (BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "10%"}) {
		t.Fatalf("backup retention defaults = %+v", defaults.Server.Backup.Retention)
	}
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  backup:\n    retention:\n      max_backups: 3\n      keep_weekly: 2\n      keep_monthly: 4\n      keep_yearly: 1\n      max_total_size: 50G\n"), &configured); err != nil {
		t.Fatalf("decode backup retention: %v", err)
	}
	applyDefaults(&configured)
	want := BackupRetentionConfig{MaxBackups: 3, KeepWeekly: 2, KeepMonthly: 4, KeepYearly: 1, MaxTotalSize: "50G"}
	if configured.Server.Backup.Retention != want {
		t.Fatalf("backup retention = %+v, want %+v", configured.Server.Backup.Retention, want)
	}
	for _, value := range []string{"5", "5M", "5TB"} {
		if !validBackupRetentionSize(value) {
			t.Errorf("validBackupRetentionSize(%q) = false", value)
		}
	}
	for _, value := range []string{"5KiB", "101%", "0MB"} {
		if validBackupRetentionSize(value) {
			t.Errorf("validBackupRetentionSize(%q) = true", value)
		}
	}
	configured.Server.Backup.EncryptionPassword = "configured-password"
	if !configured.Server.Backup.EncryptionEnabled() {
		t.Fatal("backup encryption must be enabled when a password is configured")
	}
	var invalid ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  backup:\n    retention:\n      max_backups: 0\n      keep_weekly: -1\n      max_total_size: invalid\n"), &invalid); err != nil {
		t.Fatalf("decode invalid retention values: %v", err)
	}
	applyDefaults(&invalid)
	if invalid.Server.Backup.Retention.MaxBackups != 1 || invalid.Server.Backup.Retention.KeepWeekly != 0 || invalid.Server.Backup.Retention.MaxTotalSize != "10%" {
		t.Fatalf("invalid retention values were not reset: %+v", invalid.Server.Backup.Retention)
	}
	var legacyBackup ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  backup:\n    encryption_password: old-secret\n"), &legacyBackup); err == nil {
		t.Fatal("flat backup encryption_password alias was accepted")
	}
}

func TestMaintenanceConfigReportAttributesSourcesAndMasksSecrets(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", directory)
	dropInDir := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(primary, []byte("server:\n  port: \"8081\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(dropInDir, "20-listener.yml")
	if err := os.WriteFile(dropIn, []byte("server:\n  port: \"8082\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secretPath := filepath.Join(directory, "secrets.yml")
	if err := os.WriteFile(secretPath, []byte("server:\n  operator_token: adm_0123456789abcdefghijklmnopqrstuv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration := getDefaultConfig()
	configuration.Server.Port = "8082"
	configuration.Server.Token = "adm_0123456789abcdefghijklmnopqrstuv"
	configuration.Server.Backup.EncryptionPassword = "backup-password-value"
	effectiveData, err := yaml.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	effectiveData, err = externalizeRuntimeConfigYAML(effectiveData)
	if err != nil {
		t.Fatal(err)
	}
	var effective yaml.Node
	if err := yaml.Unmarshal(effectiveData, &effective); err != nil {
		t.Fatal(err)
	}
	sourceMap, err := maintenanceConfigSources(&effective)
	if err != nil {
		t.Fatal(err)
	}
	if sourceMap["server.operator_token"] != "secrets.yml" {
		t.Fatalf("operator token source = %q, source map=%#v, effective=%s", sourceMap["server.operator_token"], sourceMap, effectiveData)
	}
	lines, err := MaintenanceConfigReport(configuration, nil)
	if err != nil {
		t.Fatalf("MaintenanceConfigReport() error = %v", err)
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{
		"server.port = \"8082\" (source: drop-in (20-listener.yml))",
		"server.operator_token = ******** (source: secrets.yml)",
		"backup.encryption.password = ********",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("maintenance config report does not contain %q:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "adm_0123456789") || strings.Contains(joined, "backup-password-value") {
		t.Fatal("maintenance config report exposed a secret")
	}
}

func TestMaintenanceConfigReportDoesNotAttributeRejectedBackupLayer(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", directory)
	dropInDirectory := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	primary := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(primary, []byte("backup:\n  dir: /var/lib/jokes/backups\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropInDirectory, "20-invalid.yml"), []byte("backup:\n  dir: /var/lib/jokes/backups\n  unknown: rejected\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration := getDefaultConfig()
	configuration.Server.Backup.Dir = "/var/lib/jokes/backups"
	data, err := yaml.Marshal(configuration)
	if err != nil {
		t.Fatal(err)
	}
	data, err = externalizeRuntimeConfigYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	var effective yaml.Node
	if err := yaml.Unmarshal(data, &effective); err != nil {
		t.Fatal(err)
	}
	sources, err := maintenanceConfigSources(&effective)
	if err != nil {
		t.Fatal(err)
	}
	if sources["backup.dir"] != "file (server.yml)" {
		t.Fatalf("backup.dir source = %q, want the accepted primary layer", sources["backup.dir"])
	}
}

func TestMergeBackupConfigUsesCanonicalLayeredKeys(t *testing.T) {
	primary := filepath.Join(t.TempDir(), "server.yml")
	dropIn := filepath.Join(filepath.Dir(primary), "20-backup.yml")
	if err := os.WriteFile(primary, []byte("backup:\n  dir: /var/lib/jokes/backups\n  encryption:\n    password: primary-password\n  retention:\n    max_backups: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dropIn, []byte("backup:\n  encryption:\n    password: drop-in-password\n  retention:\n    keep_weekly: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := BackupConfig{EncryptionPassword: "default-password"}
	for _, path := range []string{primary, dropIn} {
		if err := mergeBackupConfigFile(path, &settings); err != nil {
			t.Fatalf("mergeBackupConfigFile(%s): %v", filepath.Base(path), err)
		}
	}
	if settings.Dir != "/var/lib/jokes/backups" || settings.EncryptionPassword != "drop-in-password" || settings.Retention.MaxBackups != 3 || settings.Retention.KeepWeekly != 2 {
		t.Fatalf("merged backup settings = %+v", settings)
	}
}

func TestLoadConfigReadOnlyDoesNotCreateFiles(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", directory)
	configuration, err := LoadConfigReadOnly()
	if err != nil {
		t.Fatalf("LoadConfigReadOnly() error = %v", err)
	}
	if configuration == nil || configuration.Server.Token != "" || configuration.Server.Security.EncryptionKey != "" {
		t.Fatal("read-only load generated configuration secrets")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("read-only load created configuration files: %v", entries)
	}
}

func TestRestoreConfigDefaultsValidationAndDecode(t *testing.T) {
	defaults := getDefaultConfig()
	applyDefaults(defaults)
	wantDefaults := RestoreConfig{MaxArchiveSize: "20GB", MaxExpandedSize: "50GB", MaxFiles: 1_000_000, MaxPathLength: 4096}
	if defaults.Server.Restore != wantDefaults {
		t.Fatalf("restore defaults = %+v, want %+v", defaults.Server.Restore, wantDefaults)
	}
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  restore:\n    max_archive_size: 2GB\n    max_expanded_size: 8GB\n    max_files: 42\n    max_path_length: 2048\n"), &configured); err != nil {
		t.Fatalf("decode restore config: %v", err)
	}
	applyDefaults(&configured)
	want := RestoreConfig{MaxArchiveSize: "2GB", MaxExpandedSize: "8GB", MaxFiles: 42, MaxPathLength: 2048}
	if configured.Server.Restore != want {
		t.Fatalf("restore config = %+v, want %+v", configured.Server.Restore, want)
	}
	var invalid ServerConfig
	if err := yaml.Unmarshal([]byte("server:\n  restore:\n    max_archive_size: invalid\n    max_expanded_size: -1GB\n    max_files: -1\n    max_path_length: 0\n"), &invalid); err != nil {
		t.Fatalf("decode invalid restore config: %v", err)
	}
	applyDefaults(&invalid)
	if invalid.Server.Restore != wantDefaults {
		t.Fatalf("invalid restore config was not reset: %+v", invalid.Server.Restore)
	}
}

func TestWriteBackupPasswordSecretFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := writeEncryptionKeySecret(path, key, 1); err != nil {
		t.Fatalf("write encryption key fixture: %v", err)
	}
	if err := WriteBackupPasswordSecretFile(path, "scheduled-secret"); err != nil {
		t.Fatalf("WriteBackupPasswordSecretFile() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat secrets file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file mode = %v; want 0600", info.Mode().Perm())
	}
	var document struct {
		Backup struct {
			Encryption struct {
				Password string `yaml:"password"`
			} `yaml:"encryption"`
		} `yaml:"backup"`
	}
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatalf("decode written secrets file: %v", err)
	}
	if !strings.HasPrefix(document.Backup.Encryption.Password, encryptedDNSCredentialPrefix) {
		t.Fatal("stored scheduled-backup password was not encrypted")
	}
	decrypted, err := decryptConfigBackupPassword(document.Backup.Encryption.Password, key)
	if err != nil || decrypted != "scheduled-secret" {
		t.Fatal("stored scheduled-backup password did not decrypt to the requested value")
	}
	if err := WriteBackupPasswordSecretFile(path, " "); err == nil {
		t.Fatal("WriteBackupPasswordSecretFile accepted an empty password")
	}
}

func TestPrivacyDataSoldDecode(t *testing.T) {
	var cfg ServerConfig
	if err := yaml.Unmarshal([]byte("privacy:\n    data:\n      sold: true\n"), &cfg); err != nil {
		t.Fatalf("decode privacy config: %v", err)
	}
	if !cfg.Privacy.Data.Sold {
		t.Fatal("privacy.data.sold was not decoded")
	}
}

func TestComplianceStandardsDefaultDisabledAndDecodeFromPrivacyDropIn(t *testing.T) {
	defaults := getDefaultConfig().Server.Compliance
	if defaults.GDPR || defaults.CCPA || defaults.HIPAA || defaults.SOC2 || defaults.PCIDSS || defaults.ISO27001 || defaults.FedRAMP || defaults.LGPD || defaults.PIPEDA || defaults.APPI || defaults.PDPA {
		t.Fatalf("compliance standards must default disabled: %+v", defaults)
	}
	input := []byte("server:\n  compliance:\n    gdpr: true\n    hipaa: true\n")
	sanitized, err := sanitizePrivacyConfigData("server.d/privacy.yml", input)
	if err != nil {
		t.Fatalf("sanitize privacy drop-in: %v", err)
	}
	var configured ServerConfig
	decoder := yaml.NewDecoder(strings.NewReader(string(sanitized)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&configured); err != nil {
		t.Fatalf("decode compliance settings: %v", err)
	}
	if !configured.Server.Compliance.GDPR || !configured.Server.Compliance.HIPAA || configured.Server.Compliance.CCPA {
		t.Fatalf("decoded compliance settings = %+v", configured.Server.Compliance)
	}
}

func TestComplianceAuditRetentionUsesStrictestEnabledMinimum(t *testing.T) {
	configuration := getDefaultConfig()
	configuration.Server.Compliance.GDPR = true
	configuration.Server.Compliance.HIPAA = true
	applyComplianceAuditRetention(configuration)
	if got := configuration.Server.Logs.Effective("audit").Keep; got != "72m" {
		t.Fatalf("effective HIPAA audit retention = %q, want 72m", got)
	}

	configuration.Server.Logs.Audit.Keep = "84m"
	applyComplianceAuditRetention(configuration)
	if got := configuration.Server.Logs.Effective("audit").Keep; got != "84m" {
		t.Fatalf("longer configured retention = %q, want 84m", got)
	}

	configuration.Server.Logs.Audit.Keep = "forever"
	applyComplianceAuditRetention(configuration)
	if got := configuration.Server.Logs.Effective("audit").Keep; got != "forever" {
		t.Fatalf("forever retention = %q, want forever", got)
	}

	configuration = getDefaultConfig()
	configuration.Server.Compliance.GDPR = true
	configuration.Server.Logs.Audit.Keep = "365d"
	applyComplianceAuditRetention(configuration)
	if got := configuration.Server.Logs.Effective("audit").Keep; got != "365d" {
		t.Fatalf("365d must satisfy the one-year minimum: %q", got)
	}
	configuration.Server.Logs.Audit.Keep = "360d"
	applyComplianceAuditRetention(configuration)
	if got := configuration.Server.Logs.Effective("audit").Keep; got != "12m" {
		t.Fatalf("shorter-than-one-year retention = %q, want 12m", got)
	}
}

func TestHealthzRootAliasConfigDefaultsDisabled(t *testing.T) {
	var defaults ServerConfig
	if defaults.Healthz.RootAlias {
		t.Fatal("root health alias must default to disabled")
	}
	var configured ServerConfig
	if err := yaml.Unmarshal([]byte("healthz:\n  root_alias: true\n"), &configured); err != nil {
		t.Fatalf("decode root health alias setting: %v", err)
	}
	if !configured.Healthz.RootAlias {
		t.Fatal("explicit root health alias setting was not decoded")
	}
}

func TestLoadConfigReadsTopLevelHealthzRootAlias(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	contents := "healthz:\n  root_alias: true\n"
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte(contents), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if !loaded.Healthz.RootAlias {
		t.Fatal("top-level healthz.root_alias was not loaded")
	}
}

func TestPrivacyDefaultsAndRetentionLanguageMap(t *testing.T) {
	var cfg ServerConfig
	if err := yaml.Unmarshal([]byte("privacy:\n    retention:\n      period:\n        en: English retention\n        fr: Rétention française\n        default: General retention\n    cookies:\n      analytics_enabled: false\n"), &cfg); err != nil {
		t.Fatalf("decode privacy config: %v", err)
	}
	applyPrivacyDefaults(&cfg.Privacy)
	periods, ok := cfg.Privacy.Retention.Period.(map[string]interface{})
	if !ok || periods["fr"] != "Rétention française" || periods["default"] != "General retention" {
		t.Fatalf("retention period = %#v, want preserved language map", cfg.Privacy.Retention.Period)
	}
	if cfg.Privacy.Consent.PolicyURL != "/server/privacy" || cfg.Privacy.Consent.ButtonsDecline != "Decline" {
		t.Fatalf("privacy consent defaults not applied: %+v", cfg.Privacy.Consent)
	}
	if cfg.Privacy.Cookies.AnalyticsEnabled == nil || *cfg.Privacy.Cookies.AnalyticsEnabled {
		t.Fatal("explicit analytics category disable was not preserved")
	}
}

func TestPrivacyInvalidFieldsFallBackIndependently(t *testing.T) {
	input := []byte("privacy:\n  data:\n    sold: true\n    sold: false\n    stored_on_server: null\n    unknown_field: ignored\n  retention:\n    period:\n      en: 30\n      fr: French retention\n  consent:\n    buttons_decline: null\n    buttons_accept: Continue\n  cookies:\n    analytics_enabled: yes\n")
	sanitized, err := sanitizePrivacyConfigData("server.yml", input)
	if err != nil {
		t.Fatalf("sanitize privacy config: %v", err)
	}
	var cfg ServerConfig
	applyPrivacyDefaults(&cfg.Privacy)
	decoder := yaml.NewDecoder(strings.NewReader(string(sanitized)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		t.Fatalf("decode sanitized config: %v", err)
	}
	applyPrivacyDefaults(&cfg.Privacy)
	privacy := cfg.Privacy
	if privacy.Data.Sold {
		t.Fatal("duplicate sold setting should use the default false")
	}
	if privacy.Data.StoredOnServer == nil || !*privacy.Data.StoredOnServer {
		t.Fatal("null stored_on_server should use the default true")
	}
	if privacy.Consent.ButtonsDecline != "Decline" || privacy.Consent.ButtonsAccept != "Continue" {
		t.Fatalf("consent fallback/valid sibling merge = %+v", privacy.Consent)
	}
	if privacy.Cookies.AnalyticsEnabled == nil || !*privacy.Cookies.AnalyticsEnabled {
		t.Fatal("invalid analytics boolean should use default true")
	}
	periods, ok := privacy.Retention.Period.(map[string]interface{})
	if !ok || periods["fr"] != "French retention" {
		t.Fatalf("retention map = %#v, want the valid language entry", privacy.Retention.Period)
	}
}

func TestPrivacyConsentCannotDisableAcknowledgmentBanner(t *testing.T) {
	privacy := PrivacyConfig{Consent: PrivacyConsentConfig{ShowUntilAcknowledged: boolSetting(false)}}
	applyPrivacyDefaults(&privacy)
	if privacy.Consent.ShowUntilAcknowledged == nil || !*privacy.Consent.ShowUntilAcknowledged {
		t.Fatal("show_until_acknowledged=false must fall back to true")
	}
}

func TestLoadConfigFallsBackFromPrivacyDropInWithWrongContainerType(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("privacy:\n    data:\n      sold: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "server.d", "10-invalid-privacy.yml")
	if err := os.WriteFile(path, []byte("privacy: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v, want invalid drop-in field to fall back", err)
	}
	if !configuration.Privacy.Data.Sold {
		t.Fatal("invalid drop-in privacy container did not fall back to the valid primary setting")
	}
}

func TestLoadConfigFallsBackFromNestedPrivacyDropInWithWrongContainerType(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("privacy:\n    data:\n      sold: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "server.d", "10-invalid-privacy.yml")
	if err := os.WriteFile(path, []byte("privacy:\n    data: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v, want invalid drop-in field to fall back", err)
	}
	if !configuration.Privacy.Data.Sold {
		t.Fatal("invalid nested drop-in container did not fall back to the valid primary setting")
	}
}

func TestPrivacyDropInKeepsValidSiblingSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "privacy.yml")
	if err := os.WriteFile(path, []byte("privacy:\n  data:\n    sold: invalid\n  consent:\n    policy_text: Custom policy\n    unknown: ignored\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	privacy := PrivacyConfig{}
	applyPrivacyDefaults(&privacy)
	if err := mergePrivacyConfigFile(path, &privacy); err != nil {
		t.Fatalf("merge privacy drop-in: %v", err)
	}
	if privacy.Data.Sold {
		t.Fatal("invalid sold value should preserve default false")
	}
	if privacy.Consent.PolicyText != "Custom policy" {
		t.Fatalf("valid sibling was lost: %q", privacy.Consent.PolicyText)
	}
}

func TestPageAndBrandingDropInConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "branding.yml")
	content := "page:\n  help:\n    content: '# Configured help'\nbranding:\n  content:\n    about:\n      format: md\n      body:\n        default: 'Operator about'\n        fr: 'À propos'\n    footer:\n      format: html\n      body: '<p>Footer</p>'\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var server ServerSettings
	if err := mergePagesAndBrandingConfigFile(path, &server); err != nil {
		t.Fatal(err)
	}
	if server.Pages.Help.Content != "# Configured help" {
		t.Fatalf("help content = %q", server.Pages.Help.Content)
	}
	if server.Branding.Content.About.Format != "md" {
		t.Fatalf("about entry = %+v", server.Branding.Content.About)
	}
	body, ok := server.Branding.Content.About.Body.(map[string]interface{})
	if !ok || body["default"] != "Operator about" || body["fr"] != "À propos" {
		t.Fatalf("about body = %#v", server.Branding.Content.About.Body)
	}
	if server.Branding.Content.Footer.Format != "html" {
		t.Fatalf("footer format = %q", server.Branding.Content.Footer.Format)
	}
}

func TestWebUISettingsComeFromBrandingDropIn(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "branding.yml")
	if err := os.WriteFile(path, []byte("web:\n  ui:\n    theme: auto\n    accent: '#123abc'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := WebUIConfig{Theme: "dark"}
	if err := mergeWebUIConfigFile(path, &settings); err != nil {
		t.Fatalf("merge web UI branding settings: %v", err)
	}
	if settings != (WebUIConfig{Theme: "auto", Accent: "#123abc"}) {
		t.Fatalf("web UI settings = %+v", settings)
	}

	other := filepath.Join(dir, "security.yml")
	if err := os.WriteFile(other, []byte("web:\n  ui:\n    theme: light\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeWebUIConfigFile(other, &settings); err != nil {
		t.Fatalf("merge unrelated drop-in: %v", err)
	}
	if settings.Theme != "auto" {
		t.Fatalf("unrelated drop-in changed theme to %q", settings.Theme)
	}
}

func TestApplyDefaultsValidatesWebUIAndToastSettings(t *testing.T) {
	cfg := &ServerConfig{}
	cfg.Web.UI = WebUIConfig{Theme: "sepia", Accent: "red"}
	cfg.Server.Notifications.WebUI = WebUINotificationsConfig{Position: "center", Duration: -1, WarningDuration: -1}
	applyDefaults(cfg)
	if cfg.Web.UI != (WebUIConfig{Theme: "dark"}) {
		t.Fatalf("invalid web UI settings = %+v, want built-in defaults", cfg.Web.UI)
	}
	if cfg.Server.Notifications.WebUI != (WebUINotificationsConfig{Position: "top-right", Duration: 3, WarningDuration: 5}) {
		t.Fatalf("invalid toast settings = %+v, want defaults", cfg.Server.Notifications.WebUI)
	}
	manual := &ServerConfig{Server: ServerSettings{Notifications: NotificationsConfig{WebUI: WebUINotificationsConfig{Duration: 0, WarningDuration: 0, durationSet: true, warningSet: true}}}}
	applyDefaults(manual)
	if manual.Server.Notifications.WebUI.Duration != 0 || manual.Server.Notifications.WebUI.WarningDuration != 0 {
		t.Fatalf("zero toast durations should mean manual dismissal: %+v", manual.Server.Notifications.WebUI)
	}
}

func TestHelpPageContentAcceptsLanguageMapAndRejectsInvalidMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "help.yml")
	if err := os.WriteFile(path, []byte("page:\n  help:\n    content:\n      default: 'Default help'\n      fr: 'Aide'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var server ServerSettings
	if err := mergePagesAndBrandingConfigFile(path, &server); err != nil {
		t.Fatal(err)
	}
	content, ok := server.Pages.Help.Content.(map[string]interface{})
	if !ok || content["default"] != "Default help" || content["fr"] != "Aide" {
		t.Fatalf("help content = %#v, want localized Markdown map", server.Pages.Help.Content)
	}
	server.Pages.Help.Content = map[string]any{"unknown language!": "bad"}
	if validPageContentBody(server.Pages.Help.Content) {
		t.Fatal("invalid language key should be rejected")
	}
	if validPageContentBody(map[string]any{"fr": 42}) {
		t.Fatal("non-string language value should be rejected")
	}
}

func TestContactAntispamDropInMergesWithDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contact.yml")
	content := "page:\n  contact:\n    antispam:\n      max_links: 0\n      blocked_words: [spam, Scam]\n      blocked_email_domains: [Example.org]\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	server := getDefaultConfig().Server
	if err := mergePagesAndBrandingConfigFile(path, &server); err != nil {
		t.Fatalf("merge contact antispam drop-in: %v", err)
	}
	validateContactAntispamConfig(&server.Pages.Contact.Antispam)
	settings := server.Pages.Contact.Antispam
	if settings.PerIP != 5 || settings.PerEmail != 3 || settings.MaxLinks != 0 {
		t.Fatalf("contact antispam defaults/override = %+v", settings)
	}
	if len(settings.BlockedWords) != 2 || settings.BlockedWords[0] != "spam" || settings.BlockedWords[1] != "Scam" {
		t.Fatalf("blocked words = %#v", settings.BlockedWords)
	}
	if len(settings.BlockedEmailDomains) != 1 || settings.BlockedEmailDomains[0] != "example.org" {
		t.Fatalf("blocked email domains = %#v", settings.BlockedEmailDomains)
	}
}

func TestPageContentValidationResetsInvalidEntries(t *testing.T) {
	content := BrandingContentConfig{
		Header: PageContentEntry{Format: "md", Body: "<p>invalid header format</p>"},
		About:  PageContentEntry{Format: "md", Body: strings.Repeat("x", 256*1024+1)},
	}
	validatePageContent(&content)
	if content.Header.Body != nil || content.Header.Format != "" {
		t.Fatalf("invalid header was retained: %+v", content.Header)
	}
	if content.About.Body != nil || content.About.Format != "" {
		t.Fatalf("oversized about content was retained: %+v", content.About)
	}
}

func TestGeoIPDefaultsAndCountryNormalization(t *testing.T) {
	cfg := getDefaultConfig()
	applyDefaults(cfg)
	if cfg.Server.GeoIP.UnknownBehavior != "allow" {
		t.Fatalf("GeoIP unknown default = %q, want allow", cfg.Server.GeoIP.UnknownBehavior)
	}
	if cfg.Server.GeoIP.TorBehavior != "allow" {
		t.Fatalf("GeoIP Tor default = %q, want allow", cfg.Server.GeoIP.TorBehavior)
	}
	if cfg.Server.GeoIP.ContentRestrictions == nil || len(cfg.Server.GeoIP.ContentRestrictions) != 0 {
		t.Fatalf("GeoIP content restrictions default = %#v, want empty map", cfg.Server.GeoIP.ContentRestrictions)
	}
	cfg.Server.GeoIP.UnknownBehavior = "block"
	cfg.Server.GeoIP.TorBehavior = "block"
	cfg.Server.GeoIP.DenyCountries = []string{" cn ", "CN", "uS", "invalid"}
	cfg.Server.GeoIP.AllowCountries = []string{"ca"}
	applyDefaults(cfg)
	if cfg.Server.GeoIP.UnknownBehavior != "block" {
		t.Fatalf("GeoIP unknown behavior = %q, want block", cfg.Server.GeoIP.UnknownBehavior)
	}
	if cfg.Server.GeoIP.TorBehavior != "block" {
		t.Fatalf("GeoIP Tor behavior = %q, want block", cfg.Server.GeoIP.TorBehavior)
	}
	if got := strings.Join(cfg.Server.GeoIP.DenyCountries, ","); got != "CN,US" {
		t.Fatalf("deny countries = %q, want CN,US", got)
	}
	if got := strings.Join(cfg.Server.GeoIP.AllowCountries, ","); got != "CA" {
		t.Fatalf("allow countries = %q, want CA", got)
	}
}

func TestGeoIPContentRestrictionsNormalizeSelectorsAndStableJokeIDs(t *testing.T) {
	validID := "joke:00000000-0000-4000-8000-000000000001"
	configuration := &ServerConfig{Server: ServerSettings{GeoIP: GeoIPConfig{ContentRestrictions: map[string][]string{
		" us ":    {validID, validID, "joke:00000000-0000-4000-8000-00000000000A"},
		"tor":     {"joke:00000000-0000-4000-8000-000000000002"},
		"UNKNOWN": {"joke:00000000-0000-4000-8000-000000000003"},
		"US-east": {validID},
		"jokes":   {"joke:00000000-0000-4000-8000-000000000004"},
	}}}}
	applyDefaults(configuration)
	got := configuration.Server.GeoIP.ContentRestrictions
	if len(got) != 3 {
		t.Fatalf("normalized selectors = %#v, want US, TOR, and UNKNOWN", got)
	}
	if values := got["US"]; len(values) != 1 || values[0] != validID {
		t.Fatalf("normalized US restrictions = %#v, want one lowercase canonical UUID", values)
	}
	if len(got["TOR"]) != 1 || len(got["UNKNOWN"]) != 1 {
		t.Fatalf("reserved selector restrictions = %#v", got)
	}
}

func TestGeoIPDropInConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "security.yml")
	content := "geoip:\n  deny_countries: [cn, RU]\n  presets:\n    reviewed: [us, ca]\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	geoipConfig := GeoIPConfig{Presets: map[string][]string{"existing": {"GB"}}}
	if err := mergeGeoIPConfigFile(path, &geoipConfig); err != nil {
		t.Fatalf("merge GeoIP drop-in: %v", err)
	}
	if got := strings.Join(geoipConfig.DenyCountries, ","); got != "cn,RU" {
		t.Fatalf("deny countries = %q, want cn,RU before validation", got)
	}
	applyDefaults(&ServerConfig{Server: ServerSettings{GeoIP: geoipConfig}})
	if got := strings.Join(geoipConfig.Presets["reviewed"], ","); got != "US,CA" {
		t.Fatalf("reviewed preset = %q, want US,CA", got)
	}
	if got := strings.Join(geoipConfig.Presets["existing"], ","); got != "GB" {
		t.Fatalf("existing preset = %q, want GB", got)
	}
}

func TestSecurityIPEntryValidation(t *testing.T) {
	entries := []SecurityIPEntry{
		{CIDR: "10.0.0.1", Description: "CI runner"},
		{CIDR: "192.0.2.8"},
		{CIDR: "0.0.0.0/0", Description: "Too broad"},
		{CIDR: "not-an-ip", Description: "Invalid"},
		{CIDR: "2001:db8::/32"},
		{CIDR: "fd00::/8"},
	}
	valid := normalizeSecurityIPEntries(entries, "security.allowlist", true)
	if len(valid) != 4 || valid[0].CIDR != "10.0.0.1/32" || valid[1].CIDR != "192.0.2.8/32" || valid[2].CIDR != "2001:db8::/32" || valid[3].CIDR != "fd00::/8" {
		t.Fatalf("validated allowlist = %+v, want valid single-IP and IPv6 CIDR entries", valid)
	}
	blocked := normalizeSecurityIPEntries([]SecurityIPEntry{{CIDR: "0.0.0.0/0"}}, "security.blocked_ips", false)
	if len(blocked) != 1 || blocked[0].CIDR != "0.0.0.0/0" {
		t.Fatalf("validated permanent block = %+v, want configured broad CIDR", blocked)
	}
}

func TestSecurityConfigurationUsesRootSection(t *testing.T) {
	var configuration ServerConfig
	input := []byte("security:\n  allowlist:\n    - cidr: 192.0.2.10\n  blocklists:\n    enabled: false\nserver:\n  security:\n    allowlist:\n      - cidr: 198.51.100.20\n")
	if err := yaml.Unmarshal(input, &configuration); err != nil {
		t.Fatalf("decode root security section: %v", err)
	}
	if len(configuration.Security.Allowlist) != 1 || configuration.Security.Allowlist[0].CIDR != "192.0.2.10" {
		t.Fatalf("root security allowlist = %+v, want canonical root entry", configuration.Security.Allowlist)
	}
	if configuration.Security.Blocklists.Enabled {
		t.Fatal("root security blocklists.enabled = true, want false")
	}
	encoded, err := yaml.Marshal(&configuration)
	if err != nil {
		t.Fatalf("encode root security section: %v", err)
	}
	var encodedDocument yaml.Node
	if err := yaml.Unmarshal(encoded, &encodedDocument); err != nil {
		t.Fatalf("decode encoded root security section: %v", err)
	}
	if mappingValue(&encodedDocument, "security") == nil || mappingValue(mappingValue(&encodedDocument, "server"), "security") != nil {
		t.Fatalf("encoded config did not keep security at the root: %s", encoded)
	}
}

func TestCanonicalSecuritySecretsLoadFromRootSection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	if err := os.WriteFile(path, []byte("security:\n  encryption_key: canonical-key-material\n  encryption_key_version: 4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration := getDefaultConfig()
	if _, err := mergeSecretsConfigFile(path, configuration, []string{path}); err != nil {
		t.Fatalf("read canonical security credentials: %v", err)
	}
	if configuration.Server.Security.EncryptionKey != "canonical-key-material" || configuration.Server.Security.EncryptionKeyVersion != 4 {
		t.Fatalf("canonical security secret = key %q version %d", configuration.Server.Security.EncryptionKey, configuration.Server.Security.EncryptionKeyVersion)
	}
}

func TestSecurityIPEntryValidationNormalizesIPv4MappedCIDRs(t *testing.T) {
	entries := normalizeSecurityIPEntries([]SecurityIPEntry{
		{CIDR: "::ffff:192.0.2.0/120"},
		{CIDR: "::ffff:0:0/96"},
	}, "security.allowlist", true)
	if len(entries) != 1 || entries[0].CIDR != "192.0.2.0/24" {
		t.Fatalf("normalized mapped allowlist entries = %+v, want only 192.0.2.0/24", entries)
	}
}

func TestManualTLSCertificateAndKeyDecode(t *testing.T) {
	var cfg ServerConfig
	data := []byte("server:\n  ssl:\n    cert: /etc/ssl/example.crt\n    key: /etc/ssl/example.key\n")
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		t.Fatalf("decode manual TLS configuration: %v", err)
	}
	if cfg.Server.SSL.Cert != "/etc/ssl/example.crt" || cfg.Server.SSL.Key != "/etc/ssl/example.key" {
		t.Fatalf("manual TLS config = cert %q, key %q", cfg.Server.SSL.Cert, cfg.Server.SSL.Key)
	}
}

func TestDPOContactSettingsMergeFromDropIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contact.yml")
	if err := os.WriteFile(path, []byte("contact:\n    general:\n      email: hello@example.org\n    dpo:\n      name: Privacy Officer\n      email: privacy@example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var configuration ServerConfig
	if err := mergeContactConfigFile(path, &configuration.Contact); err != nil {
		t.Fatalf("merge contact drop-in: %v", err)
	}
	if configuration.Contact.General.Email != "hello@example.org" || configuration.Contact.DPO.Name != "Privacy Officer" || configuration.Contact.DPO.Email != "privacy@example.org" {
		t.Fatalf("merged contact config = %+v", configuration.Contact)
	}
}

func TestAbuseDetectionSettingsAreUnknown(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("security:\n  abuse_detection:\n    request_flood:\n      multiplier: 6\n"), &document); err != nil {
		t.Fatalf("decode configuration document: %v", err)
	}
	filterUnknownConfigFields(&document, reflect.TypeOf(ServerConfig{}), "server.yml", "")
	filtered, err := yaml.Marshal(&document)
	if err != nil {
		t.Fatalf("encode filtered configuration: %v", err)
	}
	if strings.Contains(string(filtered), "abuse_detection") || strings.Contains(string(filtered), "multiplier") {
		t.Fatalf("fixed abuse settings remained configurable: %s", filtered)
	}
}

func TestLoadConfigMergesRootSecurityFromPrimaryAndDropIn(t *testing.T) {
	directory := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(directory, "data"))
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("server:\n  port: 64001\nsecurity:\n  allowlist:\n    - cidr: 192.0.2.10\n  blocklists:\n    enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropIns := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropIns, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dropIns, "20-security.yml"), []byte("security:\n  allowlist:\n    - cidr: 198.51.100.20\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("load root security config: %v", err)
	}
	if len(configuration.Security.Allowlist) != 1 || configuration.Security.Allowlist[0].CIDR != "198.51.100.20/32" {
		t.Fatalf("effective root allowlist = %+v, want drop-in entry", configuration.Security.Allowlist)
	}
	if configuration.Security.Blocklists.Enabled {
		t.Fatal("effective root security.blocklists.enabled = true, want primary false")
	}
	if len(configuration.Server.Security.Allowlist) != 1 || configuration.Server.Security.Allowlist[0].CIDR != "198.51.100.20/32" {
		t.Fatalf("runtime security configuration = %+v, want root security drop-in values", configuration.Server.Security)
	}
}

func TestCLIBinaryDownloadSettingsMergeFromMaintenanceDropIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "maintenance.yml")
	if err := os.WriteFile(path, []byte("cli:\n  binary_download:\n    dir: /var/lib/apimgr/jokes/cli-releases\n    require_auth: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cli CLIConfig
	if err := mergeCLIConfigFile(path, &cli); err != nil {
		t.Fatalf("merge CLI settings: %v", err)
	}
	if cli.BinaryDownload.Dir != "/var/lib/apimgr/jokes/cli-releases" || !cli.BinaryDownload.RequireAuth {
		t.Fatalf("merged CLI settings = %+v", cli.BinaryDownload)
	}

	if err := os.WriteFile(path, []byte("cli:\n  binary_download:\n    dir: /var/lib/apimgr/jokes/next-releases\n    require_auth: [invalid]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli = CLIConfig{BinaryDownload: CLIBinaryDownloadConfig{Dir: "/default"}}
	if err := mergeCLIConfigFile(path, &cli); err != nil {
		t.Fatalf("merge CLI settings with invalid sibling: %v", err)
	}
	if cli.BinaryDownload.Dir != "/var/lib/apimgr/jokes/next-releases" || cli.BinaryDownload.RequireAuth {
		t.Fatalf("invalid CLI field discarded valid sibling or replaced default: %+v", cli.BinaryDownload)
	}
}

func TestResolveListenerPorts(t *testing.T) {
	tests := []struct {
		name    string
		port    string
		ssl     bool
		want    ListenerPorts
		wantErr bool
	}{
		{name: "default http", port: "8080", want: ListenerPorts{HTTP: "8080"}},
		{name: "standard https", port: "443", want: ListenerPorts{HTTPS: "443"}},
		{name: "ssl on custom port", port: "8443", ssl: true, want: ListenerPorts{HTTPS: "8443"}},
		{name: "dual listeners", port: "80,443", want: ListenerPorts{HTTP: "80", HTTPS: "443"}},
		{name: "invalid extra port", port: "80,443,8443", wantErr: true},
		{name: "invalid range", port: "65536", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveListenerPorts(test.port, test.ssl)
			if (err != nil) != test.wantErr {
				t.Fatalf("ResolveListenerPorts(%q) error = %v", test.port, err)
			}
			if err == nil && got != test.want {
				t.Errorf("ResolveListenerPorts(%q) = %+v, want %+v", test.port, got, test.want)
			}
		})
	}
}

func TestApplyDefaults(t *testing.T) {
	t.Run("fills every empty field", func(t *testing.T) {
		cfg := &ServerConfig{}
		applyDefaults(cfg)

		if cfg.Server.Address != "[::]" {
			t.Errorf("Server.Address = %q, want [::]", cfg.Server.Address)
		}
		if cfg.Server.Port == "" {
			t.Error("Server.Port should be assigned a non-zero default")
		}
		if cfg.Server.FQDN == "" {
			t.Error("Server.FQDN should default to hostname or localhost")
		}
		if cfg.Server.Mode != "production" {
			t.Errorf("Server.Mode = %q, want production", cfg.Server.Mode)
		}
		if cfg.Server.Update.Branch != "stable" {
			t.Errorf("Server.Update.Branch = %q, want stable", cfg.Server.Update.Branch)
		}
		if cfg.Server.Database.Driver != "sqlite" {
			t.Errorf("Server.Database.Driver = %q, want sqlite", cfg.Server.Database.Driver)
		}
		if cfg.Server.Database.URL != filepath.Join(paths.GetDatabaseDir(), "server.db") {
			t.Errorf("Server.Database.URL = %q, want the local server.db path", cfg.Server.Database.URL)
		}
		if cfg.Server.Database.Pool.MaxOpen != 25 || cfg.Server.Database.Pool.MaxIdle != 5 {
			t.Errorf("Server.Database.Pool = %+v, want 25 open and 5 idle", cfg.Server.Database.Pool)
		}
		if cfg.Server.RateLimit.Read.Requests != 120 {
			t.Errorf("Server.RateLimit.Read.Requests = %d, want 120", cfg.Server.RateLimit.Read.Requests)
		}
		if cfg.Server.RateLimit.Read.Window != 60 {
			t.Errorf("Server.RateLimit.Read.Window = %d, want 60", cfg.Server.RateLimit.Read.Window)
		}
		if cfg.Server.Logs.Level != "info" {
			t.Errorf("Server.Logs.Level = %q, want info", cfg.Server.Logs.Level)
		}
		if cfg.Server.Logs.Access != "access.log" {
			t.Errorf("Server.Logs.Access = %q, want access.log", cfg.Server.Logs.Access)
		}
		if cfg.Server.Logs.Server != "server.log" {
			t.Errorf("Server.Logs.Server = %q, want server.log", cfg.Server.Logs.Server)
		}
		if cfg.Server.SSL.LetsEncrypt.Email != cfg.Contact.Admin.Email {
			t.Errorf("Server.SSL.LetsEncrypt.Email = %q, want %q", cfg.Server.SSL.LetsEncrypt.Email, cfg.Contact.Admin.Email)
		}
		if cfg.Server.SSL.LetsEncrypt.Challenge != "http-01" {
			t.Errorf("Server.SSL.LetsEncrypt.Challenge = %q, want http-01", cfg.Server.SSL.LetsEncrypt.Challenge)
		}
		if cfg.Server.Schedule.Timezone != "America/New_York" {
			t.Errorf("Server.Schedule.Timezone = %q, want America/New_York", cfg.Server.Schedule.Timezone)
		}
		if cfg.Server.Schedule.CatchUpWindow != "1h" {
			t.Errorf("Server.Schedule.CatchUpWindow = %q, want 1h", cfg.Server.Schedule.CatchUpWindow)
		}
		if task := cfg.Server.Schedule.Tasks["security_cleanup"]; task.Schedule != "30 3 * * *" || !task.IsEnabled(false) || task.Timeout != "3600s" {
			t.Errorf("security_cleanup default = %+v, want enabled at 03:30", task)
		}
		if task := cfg.Server.Schedule.Tasks["ip_block_cleanup"]; task.Schedule != "@every 1m" || !task.IsEnabled(false) {
			t.Errorf("ip_block_cleanup default = %+v, want mandatory every-minute task", task)
		}
		if !cfg.Server.Metrics.RootAliasEnabled() || cfg.Server.Metrics.Loki.Enabled || cfg.Server.Metrics.Loki.URL != "" {
			t.Errorf("metrics defaults = %+v, want root alias enabled and Loki forwarding disabled", cfg.Server.Metrics)
		}
		if cfg.Web.UI.Theme != "dark" {
			t.Errorf("Web.UI.Theme = %q, want dark", cfg.Web.UI.Theme)
		}
		if cfg.Server.Notifications.WebUI != (WebUINotificationsConfig{Position: "top-right", Duration: 3, WarningDuration: 5}) {
			t.Errorf("WebUI notifications defaults = %+v", cfg.Server.Notifications.WebUI)
		}
		if cfg.Web.CORS != "*" {
			t.Errorf("Web.CORS = %q, want *", cfg.Web.CORS)
		}
		if !cfg.Server.Debug.IsPprofEnabled() || !cfg.Server.Debug.IsQueryLoggingEnabled() || !cfg.Server.Debug.IsCacheLoggingEnabled() || cfg.Server.Debug.IsBodyLoggingEnabled() || cfg.Server.Debug.MaxBodyLogBytes() != 10_000 || cfg.Server.Debug.BlockProfileRate != 1 || cfg.Server.Debug.MutexProfileFraction != 1 || !cfg.Server.Debug.IsRuntimeEndpointsEnabled() {
			t.Errorf("debug defaults = %+v (pprof=%t queries=%t cache=%t bodies=%t bytes=%d runtime=%t), want pprof/query/cache/runtime on, body logging off, 10KB cap, profile rates 1", cfg.Server.Debug, cfg.Server.Debug.IsPprofEnabled(), cfg.Server.Debug.IsQueryLoggingEnabled(), cfg.Server.Debug.IsCacheLoggingEnabled(), cfg.Server.Debug.IsBodyLoggingEnabled(), cfg.Server.Debug.MaxBodyLogBytes(), cfg.Server.Debug.IsRuntimeEndpointsEnabled())
		}
	})

	t.Run("does not override explicitly set values", func(t *testing.T) {
		cfg := &ServerConfig{
			Server: ServerSettings{
				Address: "127.0.0.1",
				Port:    "8080",
				FQDN:    "example.com",
				Mode:    "development",
			},
		}
		applyDefaults(cfg)

		if cfg.Server.Address != "127.0.0.1" {
			t.Errorf("Server.Address was overridden: got %q", cfg.Server.Address)
		}
		if cfg.Server.Port != "8080" {
			t.Errorf("Server.Port was overridden: got %q", cfg.Server.Port)
		}
		if cfg.Server.FQDN != "example.com" {
			t.Errorf("Server.FQDN was overridden: got %q", cfg.Server.FQDN)
		}
		if cfg.Server.Mode != "development" {
			t.Errorf("Server.Mode was overridden: got %q", cfg.Server.Mode)
		}
	})
}

func TestCanonicalSyslogConfigInternalizesAndDefaultsPeerVerification(t *testing.T) {
	data := internalizeConfigData([]byte("logging:\n  syslog:\n    address: logs.example.test\n    transport: tls\n    app_name: jokes-api\n    facility: local3\n    tls:\n      verify: false\n"))
	var configuration ServerConfig
	if err := yaml.Unmarshal(data, &configuration); err != nil {
		t.Fatalf("decode canonical log.syslog settings: %v", err)
	}
	applyDefaults(&configuration)
	syslog := configuration.Server.Logs.Syslog
	if !syslog.Enabled || syslog.Address != "logs.example.test" || syslog.Transport != "tls" || syslog.AppName != "jokes-api" || syslog.Facility != "local3" || syslog.TLSVerifyPeer == nil || *syslog.TLSVerifyPeer {
		t.Fatalf("canonical syslog settings = %+v", syslog)
	}
	defaults := getDefaultConfig()
	applyDefaults(defaults)
	if defaults.Server.Logs.Syslog.Transport != "udp" || defaults.Server.Logs.Syslog.Facility != "user" || defaults.Server.Logs.Syslog.TLSVerifyPeer == nil || !*defaults.Server.Logs.Syslog.TLSVerifyPeer {
		t.Fatalf("syslog defaults = %+v", defaults.Server.Logs.Syslog)
	}
}

func TestBackupEncryptionPasswordUsesSecretsFile(t *testing.T) {
	root := t.TempDir()
	secretPath := filepath.Join(root, "secrets.yml")
	primaryPath := filepath.Join(root, "server.yml")
	if err := os.WriteFile(primaryPath, []byte("backup:\n  encryption:\n    password: sample-secret\n  retention: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths := []string{primaryPath, secretPath}
	cfg := &ServerConfig{}
	if err := mergeBackupConfigFile(primaryPath, &cfg.Server.Backup); err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Backup.EncryptionPassword != "sample-secret" {
		t.Fatalf("merged backup password = %q", cfg.Server.Backup.EncryptionPassword)
	}
	if backupPasswordIsFromSecrets(paths, secretPath) {
		t.Fatal("password unexpectedly reported in secrets before credential relocation")
	}
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if err := writeEncryptionKeySecret(secretPath, key, 1); err != nil {
		t.Fatalf("write encryption key fixture: %v", err)
	}
	if err := writeBackupPasswordSecret(secretPath, cfg.Server.Backup.EncryptionPassword); err != nil {
		t.Fatal(err)
	}
	if err := removeBackupPassword(primaryPath); err != nil {
		t.Fatal(err)
	}
	if !backupPasswordIsFromSecrets(paths, secretPath) {
		t.Fatal("password was not recorded in secrets.yml")
	}
	primary, err := os.ReadFile(primaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(primary), "sample-secret") {
		t.Fatal("backup password remains in the non-secret config file")
	}
	var restored ServerConfig
	if _, err := mergeSecretsConfigFile(secretPath, &restored, paths); err != nil {
		t.Fatal(err)
	}
	if restored.Server.Backup.EncryptionPassword != "sample-secret" {
		t.Fatalf("secret backup password = %q", restored.Server.Backup.EncryptionPassword)
	}
}

func TestUpdateBranchRejectsLegacyValue(t *testing.T) {
	cfg := &ServerConfig{Server: ServerSettings{Update: UpdateConfig{Branch: "daily"}}}
	applyDefaults(cfg)
	if cfg.Server.Update.Branch != "stable" {
		t.Fatalf("legacy daily update branch normalized to %q, want stable", cfg.Server.Update.Branch)
	}
	if cfg.Server.Update.Defer != "0" || cfg.Server.Update.DeferDuration() != 0 {
		t.Fatalf("default update.defer = %q (%s), want 0", cfg.Server.Update.Defer, cfg.Server.Update.DeferDuration())
	}
}

func TestSaveConfigOmitsSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	cfg := getDefaultConfig()
	cfg.Server.Database.URL = "libsql://db.example.test?authToken=db-secret"
	cfg.Server.Token = "operator-secret"
	cfg.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	cfg.Server.Backup.EncryptionPassword = "backup-secret"
	cfg.Server.Metrics.Auth.Tokens = map[string]string{"prometheus": "metrics-secret"}
	cfg.Server.Pages.Contact.CaptchaSecretKey = "captcha-secret"
	if err := SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), serverConfigHeader+"\n") {
		t.Fatal("SaveConfig did not write the required server.yml ownership header")
	}
	var saved yaml.Node
	if err := yaml.Unmarshal(data, &saved); err != nil {
		t.Fatalf("decode saved config: %v", err)
	}
	if configNodeAt(&saved, "db", "driver") == nil || configNodeAt(&saved, "server", "database") != nil || configNodeAt(&saved, "server", "metrics") != nil {
		t.Fatalf("SaveConfig did not emit canonical top-level sections: %s", data)
	}
	for _, secret := range []string{"db-secret", "operator-secret", "encryption-secret", "backup-secret", "metrics-secret", "captcha-secret"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("saved server.yml contains secret %q", secret)
		}
	}
	secretData, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretData), "captcha-secret") {
		t.Fatal("SaveConfig did not persist the CAPTCHA secret")
	}

}

func TestCanonicalConfigReadAndWriteMapping(t *testing.T) {
	canonical := []byte("server:\n  port: 64555\n  api_version: v1\ndb:\n  driver: postgres\n  url: postgres://db.example/app\nlogging:\n  access_log:\n    format: json\n    file: access.log\n")
	internal := internalizeConfigData(canonical)
	var internalDocument yaml.Node
	if err := yaml.Unmarshal(internal, &internalDocument); err != nil {
		t.Fatalf("decode internal config: %v", err)
	}
	if configNodeAt(&internalDocument, "server", "database", "driver") == nil || configNodeAt(&internalDocument, "server", "port").Value != "64555" || configNodeAt(&internalDocument, "server", "api_version").Value != "v1" || configNodeAt(&internalDocument, "server", "logs", "access", "format") == nil {
		t.Fatalf("canonical values did not map to runtime paths: %s", internal)
	}
	encoded, err := externalizeRuntimeConfigYAML(internal)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip yaml.Node
	if err := yaml.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if configNodeAt(&roundTrip, "db", "driver") == nil || configNodeAt(&roundTrip, "server", "database") != nil || configNodeAt(&roundTrip, "logging", "access_log", "format") == nil {
		t.Fatalf("runtime serialization did not return canonical YAML: %s", encoded)
	}
}

func TestCanonicalConfigWritesCacheDirectoryAndBackendToSpecKeys(t *testing.T) {
	input := []byte("server:\n  cache:\n    dir: /cache/files\n    type: redis\n    username: cache-user\n    password: cache-secret\n    tls: true\n    tls_skip_verify: false\n    tls_ca: /etc/cache/ca.pem\n    pool_size: 14\n    timeout: 8s\n    prefix: 'app:'\ndb:\n  cache:\n    path: /legacy/mirror.db\n    sync_interval: 30s\n    max_age: 1h\n")
	encoded, err := externalizeRuntimeConfigYAML(input)
	if err != nil {
		t.Fatalf("canonicalize config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode canonical config: %v", err)
	}
	if got := configNodeAt(&document, "cache", "dir"); got == nil || got.Value != "/cache/files" {
		t.Fatalf("cache directory = %v, want root cache.dir", got)
	}
	if configNodeAt(&document, "server", "cache") != nil {
		t.Fatalf("runtime cache section remains in server config: %s", encoded)
	}
	for path, want := range map[string]string{
		"type": "redis", "user": "cache-user", "pool_size": "14", "timeout": "8s", "key_prefix": "app:",
	} {
		if got := configNodeAt(&document, "db", "cache", path); got == nil || got.Value != want {
			t.Errorf("db.cache.%s = %v, want %q", path, got, want)
		}
	}
	if got := configNodeAt(&document, "db", "cache", "password"); got == nil || got.Value != "cache-secret" {
		t.Fatalf("cache password did not move to canonical secret key: %v", got)
	}
	if got := configNodeAt(&document, "db", "cache", "tls", "mode"); got == nil || got.Value != "verify-full" {
		t.Errorf("db.cache.tls.mode = %v, want verify-full", got)
	}
	if got := configNodeAt(&document, "db", "cache", "tls", "ca"); got == nil || got.Value != "/etc/cache/ca.pem" {
		t.Errorf("db.cache.tls.ca = %v", got)
	}
	for _, key := range []string{"path", "sync_interval", "max_age"} {
		if got := configNodeAt(&document, "db", "cache", key); got != nil {
			t.Errorf("internal mirror key db.cache.%s was serialized: %s", key, encoded)
		}
	}
}

func TestCanonicalConfigWritesNestedSMTPKeys(t *testing.T) {
	input := []byte("server:\n  notifications:\n    email:\n      smtp:\n        host: mail.example.test\n        port: 587\n        username: relay-user\n        password: secret-value\n        tls: starttls\n      from:\n        name: Jokes\n        email: no-reply@example.test\n      reply_to: help@example.test\n")
	encoded, err := externalizeRuntimeConfigYAML(input)
	if err != nil {
		t.Fatalf("canonicalize config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode canonical config: %v", err)
	}
	for path, want := range map[string]string{"host": "mail.example.test", "user": "relay-user", "password": "secret-value"} {
		if got := configNodeAt(&document, "notify", "email", "smtp", path); got == nil || got.Value != want {
			t.Errorf("SMTP %s = %v, want %q", path, got, want)
		}
	}
	if got := configNodeAt(&document, "notify", "email", "smtp", "tls", "mode"); got == nil || got.Value != "starttls" {
		t.Errorf("SMTP TLS mode = %v, want starttls", got)
	}
	if got := configNodeAt(&document, "notify", "email", "from", "address"); got == nil || got.Value != "no-reply@example.test" {
		t.Errorf("sender address = %v", got)
	}
	for _, key := range []string{"smtp_host", "smtp_port", "smtp_username", "smtp_password", "smtp_tls", "from_name", "from_email"} {
		if got := configNodeAt(&document, "notify", "email", key); got != nil {
			t.Errorf("legacy flattened notify.email.%s remains", key)
		}
	}
}

func TestCanonicalConfigWritesNestedDNSProviderKeys(t *testing.T) {
	internal := internalizeConfigData([]byte("ssl:\n  letsencrypt:\n    dns:\n      provider: rfc2136\n      credentials:\n        DNSUPDATE_TSIG_KEY: acme\n"))
	var internalDocument yaml.Node
	if err := yaml.Unmarshal(internal, &internalDocument); err != nil {
		t.Fatalf("decode internal config: %v", err)
	}
	if got := configNodeAt(&internalDocument, "server", "ssl", "letsencrypt", "dns_provider"); got == nil || got.Value != "rfc2136" {
		t.Fatalf("internal DNS provider = %v, want rfc2136", got)
	}
	if got := configNodeAt(&internalDocument, "server", "ssl", "letsencrypt", "dns_credentials", "DNSUPDATE_TSIG_KEY"); got == nil || got.Value != "acme" {
		t.Fatalf("internal DNS credential = %v, want acme", got)
	}
	input := []byte("server:\n  ssl:\n    letsencrypt:\n      enabled: true\n      dns_provider: rfc2136\n      dns_credentials:\n        DNSUPDATE_TSIG_KEY: acme\n")
	encoded, err := externalizeRuntimeConfigYAML(input)
	if err != nil {
		t.Fatalf("canonicalize config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode canonical config: %v", err)
	}
	if got := configNodeAt(&document, "ssl", "letsencrypt", "dns", "provider"); got == nil || got.Value != "rfc2136" {
		t.Errorf("DNS provider = %v, want rfc2136", got)
	}
	if got := configNodeAt(&document, "ssl", "letsencrypt", "dns", "credentials", "DNSUPDATE_TSIG_KEY"); got == nil || got.Value != "acme" {
		t.Errorf("DNS credential = %v", got)
	}
	if configNodeAt(&document, "ssl", "letsencrypt", "dns_provider") != nil || configNodeAt(&document, "ssl", "letsencrypt", "dns_credentials") != nil {
		t.Fatalf("flat DNS keys remain: %s", encoded)
	}
}

func TestCanonicalConfigWritesDurationDeferAndNestedClientMinimum(t *testing.T) {
	input := []byte("server:\n  update:\n    branch: stable\n    auto_install: false\n    defer: 30d\n    cli_min_version: v1.2.3\n")
	encoded, err := externalizeRuntimeConfigYAML(input)
	if err != nil {
		t.Fatalf("canonicalize config: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode canonical config: %v", err)
	}
	if got := configNodeAt(&document, "update", "defer"); got == nil || got.Value != "30d" {
		t.Errorf("update.defer = %v, want 30d", got)
	}
	if got := configNodeAt(&document, "update", "min_version", "cli"); got == nil || got.Value != "v1.2.3" {
		t.Errorf("update.min_version.cli = %v, want v1.2.3", got)
	}
	if configNodeAt(&document, "update", "defer_days") != nil || configNodeAt(&document, "update", "cli_min_version") != nil {
		t.Fatalf("legacy update keys remain: %s", encoded)
	}
	internal := internalizeConfigData(encoded)
	var runtimeDocument yaml.Node
	if err := yaml.Unmarshal(internal, &runtimeDocument); err != nil {
		t.Fatalf("decode runtime config: %v", err)
	}
	if got := configNodeAt(&runtimeDocument, "server", "update", "cli_min_version"); got == nil || got.Value != "v1.2.3" {
		t.Errorf("runtime CLI minimum = %v, want v1.2.3", got)
	}
}

func TestGeneratedCanonicalConfigOrdersNestedKeysDeterministically(t *testing.T) {
	input := []byte("scheduler:\n  healthcheck_self:\n    timeout: 1h\n    schedule: '@every 5m'\n    enabled: true\n    retry_delay: 5m\n    retry_on_fail: false\nmetric:\n  loki:\n    push_token: push-token\n    status_token: pull-token\n    url: https://logs.example.test/loki/api/v1/push\n    enabled: true\n    debug: false\n    environment: prod\n    tenant: jokes\nweb:\n  hsts:\n    preload: false\n    enabled: true\n    include_subdomains: true\n    max_age_seconds: 31536000\ndb:\n  pool:\n    max_idle_time: 1m\n    max_lifetime: 5m\n    max_idle: 5\n    max_open: 25\n")
	encoded, err := externalizeRuntimeConfigYAML(input)
	if err != nil {
		t.Fatalf("canonicalize generated configuration: %v", err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode canonical configuration: %v", err)
	}
	assertKeyOrder := func(path []string, want []string) {
		t.Helper()
		node := configNodeAt(&document, path...)
		if node == nil || node.Kind != yaml.MappingNode {
			t.Fatalf("%v is not a mapping", path)
		}
		got := make([]string, 0, len(node.Content)/2)
		for index := 0; index+1 < len(node.Content); index += 2 {
			got = append(got, node.Content[index].Value)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("key order at %v = %v, want %v", path, got, want)
		}
	}
	assertKeyOrder([]string{"web", "hsts"}, []string{"enabled", "max_age_seconds", "include_subdomains", "preload"})
	assertKeyOrder([]string{"metric", "loki"}, []string{"enabled", "url", "debug", "tenant", "environment", "push_token", "status_token"})
	assertKeyOrder([]string{"scheduler", "healthcheck_self"}, []string{"enabled", "schedule", "retry_on_fail", "retry_delay", "timeout"})
	assertKeyOrder([]string{"db", "pool"}, []string{"max_open", "max_idle", "max_lifetime", "max_idle_time"})
}

func TestMoveConfigMapWithPrecedenceSupportsRootDestination(t *testing.T) {
	var document yaml.Node
	if err := yaml.Unmarshal([]byte("server:\n  cache:\n    type: memory\n    prefix: 'jokes:'\n"), &document); err != nil {
		t.Fatalf("decode config document: %v", err)
	}
	if !moveConfigMapWithPrecedence(&document, []string{"server", "cache"}, []string{"cache"}, nil, nil) {
		t.Fatal("runtime section mapping did not report a change")
	}
	if got := configNodeAt(&document, "cache", "type"); got == nil || got.Value != "memory" {
		t.Fatalf("serialized root cache type = %#v", got)
	}
	if configNodeAt(&document, "server", "cache") != nil {
		t.Fatal("source server.cache section remains after serialization")
	}
	if moveConfigMapWithPrecedence(nil, []string{"server", "cache"}, []string{"cache"}, nil, nil) {
		t.Fatal("nil document unexpectedly reported a mapping")
	}
}

func TestGeneratedConfigUsesCanonicalSectionOrder(t *testing.T) {
	data, err := yaml.Marshal(&ServerConfig{
		Server: ServerSettings{Port: "64555", Database: DatabaseConfig{Driver: "sqlite"}, Metrics: MetricsConfig{Enabled: true}},
		Web:    WebConfig{},
		Output: OutputConfig{},
		Data:   DataConfig{},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err = externalizeRuntimeConfigYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	root := document.Content[0]
	var names []string
	for index := 0; index+1 < len(root.Content); index += 2 {
		names = append(names, root.Content[index].Value)
	}
	positions := make(map[string]int, len(names))
	for index, name := range names {
		positions[name] = index
	}
	for _, pair := range [][2]string{{"server", "data"}, {"data", "db"}, {"db", "output"}, {"output", "metric"}, {"metric", "web"}} {
		if positions[pair[0]] >= positions[pair[1]] {
			t.Fatalf("generated section order = %v, want %s before %s", names, pair[0], pair[1])
		}
	}
}

func TestConfigNodeWriteKeepsExistingCommentsAndRelativeOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	original := "# first heading\nserver:\n  port: 64555\n# tor comment\ntor:\n  expose: false\nweb:\n  cors: fqdn\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	document, err := readConfigNode(path)
	if err != nil {
		t.Fatal(err)
	}
	setMappingScalar(ensureMapping(document.Content[0], "server"), "mode", "development")
	if err := writeConfigNode(path, &document); err != nil {
		t.Fatal(err)
	}
	updated, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(updated), "# first heading") || !strings.Contains(string(updated), "# tor comment") {
		t.Fatalf("comments were lost during config update: %s", updated)
	}
	serverIndex := strings.Index(string(updated), "server:")
	torIndex := strings.Index(string(updated), "tor:")
	webIndex := strings.Index(string(updated), "web:")
	if serverIndex < 0 || torIndex < serverIndex || webIndex < torIndex {
		t.Fatalf("existing section order changed: %s", updated)
	}
}

func TestSaveConfigWritesChangedSettingToSupplyingDropIn(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	primary := filepath.Join(directory, "server.yml")
	if err := os.WriteFile(primary, []byte("server:\n  port: 64555\n  mode: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInDir := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dropIn := filepath.Join(dropInDir, "20-mode.yml")
	if err := os.WriteFile(dropIn, []byte("server:\n  mode: production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("load layered config: %v", err)
	}
	cfg.Server.Mode = "development"
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("save layered config: %v", err)
	}
	primaryData, err := os.ReadFile(primary)
	if err != nil {
		t.Fatal(err)
	}
	dropInData, err := os.ReadFile(dropIn)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(primaryData), "mode: development") || !strings.Contains(string(dropInData), "mode: development") {
		t.Fatalf("setting was not written to its supplying layer; primary=%s drop-in=%s", primaryData, dropInData)
	}
}

func TestCreateDefaultConfigWritesOwnershipHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "server.yml")
	if err := createDefaultConfig(path, getDefaultConfig()); err != nil {
		t.Fatalf("createDefaultConfig: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), serverConfigHeader+"\n") {
		t.Fatal("createDefaultConfig did not write the required server.yml ownership header")
	}

}

func TestFirstRunBrandingEnvironmentWritesBaseFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("APPLICATION_NAME", "Jokes from Env")
	t.Setenv("APPLICATION_TAGLINE", "A seeded description")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Branding.Title != "Jokes from Env" || cfg.Server.Branding.Tagline != "A seeded description" {
		t.Fatalf("first-run branding = title %q tagline %q", cfg.Server.Branding.Title, cfg.Server.Branding.Tagline)
	}
	brandingPath := filepath.Join(dir, "server.yml")
	data, err := os.ReadFile(brandingPath)
	if err != nil {
		t.Fatal(err)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	branding := mappingValue(&document, "branding")
	if mappingValue(branding, "title").Value != "Jokes from Env" || mappingValue(branding, "tagline").Value != "A seeded description" {
		t.Fatalf("base file does not contain first-run values: %s", data)
	}
	serverData, err := os.ReadFile(filepath.Join(dir, "server.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serverData), "branding:") || !strings.Contains(string(serverData), "Jokes from Env") {
		t.Fatal("first-run branding was not written into server.yml")
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "server.d")); err == nil && len(entries) != 0 {
		t.Fatalf("first run created drop-in files: %v", entries)
	}
}

func TestFirstRunBrandingEnvironmentDoesNotOverrideSavedValues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("APPLICATION_NAME", "Environment title")
	if err := os.MkdirAll(filepath.Join(dir, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.d", "branding.yml"), []byte("branding:\n  title: Saved title\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Server.Branding.Title != "Saved title" {
		t.Fatalf("saved branding title was overridden: %q", cfg.Server.Branding.Title)
	}
}

func TestI2PEnvironmentSeedsOnlyFirstRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("I2P_ENABLED", "true")
	first, err := LoadConfig()
	if err != nil {
		t.Fatalf("first LoadConfig: %v", err)
	}
	if first.Server.I2P.Enabled == nil || !*first.Server.I2P.Enabled {
		t.Fatalf("first-run I2P setting = %v, want true", first.Server.I2P.Enabled)
	}
	t.Setenv("I2P_ENABLED", "false")
	second, err := LoadConfig()
	if err != nil {
		t.Fatalf("second LoadConfig: %v", err)
	}
	if second.Server.I2P.Enabled == nil || !*second.Server.I2P.Enabled {
		t.Fatalf("saved I2P setting was overridden after first run: %v", second.Server.I2P.Enabled)
	}
}

func TestI2PEnvironmentDoesNotOverrideDropIn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("I2P_ENABLED", "true")
	if err := os.MkdirAll(filepath.Join(dir, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.d", "i2p.yml"), []byte("i2p:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if configuration.Server.I2P.Enabled == nil || *configuration.Server.I2P.Enabled {
		t.Fatalf("I2P drop-in setting was overridden: %v", configuration.Server.I2P.Enabled)
	}
}

func TestConfigDropInDirDoesNotMigrateLegacyDirectory(t *testing.T) {
	directory := t.TempDir()
	legacy := filepath.Join(directory, "yaml.d")
	if err := os.Mkdir(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	contents := []byte("web:\n  theme: dark\n")
	if err := os.WriteFile(filepath.Join(legacy, "operator.yml"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := configDropInDir(directory)
	if err != nil {
		t.Fatalf("configDropInDir: %v", err)
	}
	if resolved != filepath.Join(directory, "server.d") {
		t.Fatalf("drop-in path = %q, want server.d", resolved)
	}
	if _, err := os.Stat(filepath.Join(resolved, "operator.yml")); !os.IsNotExist(err) {
		t.Fatalf("legacy drop-in was loaded under the current directory: %v", err)
	}
	unchanged, err := os.ReadFile(filepath.Join(legacy, "operator.yml"))
	if err != nil || string(unchanged) != string(contents) {
		t.Fatalf("legacy drop-in changed: %q, err=%v", unchanged, err)
	}
}

func TestConfigDropInDirPrefersServerDirectoryWhenBothExist(t *testing.T) {
	directory := t.TempDir()
	if err := os.Mkdir(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "yaml.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	resolved, err := configDropInDir(directory)
	if err != nil {
		t.Fatalf("configDropInDir: %v", err)
	}
	if resolved != filepath.Join(directory, "server.d") {
		t.Fatalf("drop-in path = %q, want server.d", resolved)
	}
	if _, err := os.Stat(filepath.Join(directory, "yaml.d")); err != nil {
		t.Fatalf("ignored legacy directory was changed: %v", err)
	}
}

func TestConfigLoadDoesNotSplitBaseConfiguration(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	configPath := filepath.Join(directory, "server.yml")
	contents := []byte("server:\n  port: 64123\n  address: 127.0.0.1\nnotify:\n  email:\n    smtp:\n      host: mail.example.test\n")
	if err := os.WriteFile(configPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(false, ""); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	actual, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(actual), "notifications:") || !strings.Contains(string(actual), "notify:") || !strings.Contains(string(actual), "host: mail.example.test") {
		t.Fatalf("canonical notify section was not preserved: %q", actual)
	}
	entries, err := os.ReadDir(filepath.Join(directory, "server.d"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("configuration load created drop-ins: %v", entries)
	}
}

func TestAreaSpecificConfigWritersPreserveUnrelatedValues(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	primaryPath := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(primaryPath, []byte("update:\n  branch: stable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dropinDir := filepath.Join(dir, "server.d")
	if err := os.Mkdir(dropinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	maintenancePath := filepath.Join(dropinDir, "operator-settings.yml")
	if err := os.WriteFile(maintenancePath, []byte("maintenance:\n  enabled: true\n  cleanup:\n    enabled: true\nupdate:\n  branch: stable\n  defer: 7d\n  min_version:\n    cli: v1.2.3\ncli:\n  lang: fr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	webPath := filepath.Join(dropinDir, "privacy-settings.yml")
	if err := os.WriteFile(webPath, []byte("web:\n  security:\n    contact: security@example.test\n    publish_pgp_key: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveMaintenanceEnabled(false); err != nil {
		t.Fatalf("SaveMaintenanceEnabled: %v", err)
	}
	if err := SaveUpdateBranch("beta"); err != nil {
		t.Fatalf("SaveUpdateBranch: %v", err)
	}
	if err := SaveUpdateBranch("daily"); err == nil {
		t.Fatal("SaveUpdateBranch accepted a legacy update channel")
	}
	if err := SavePublishPGPKey(false); err != nil {
		t.Fatalf("SavePublishPGPKey: %v", err)
	}
	var maintenance map[string]any
	data, err := os.ReadFile(maintenancePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &maintenance); err != nil {
		t.Fatal(err)
	}
	maintenanceSettings := maintenance["maintenance"].(map[string]any)
	if maintenanceSettings["enabled"] != false || maintenanceSettings["cleanup"].(map[string]any)["enabled"] != true {
		t.Fatalf("maintenance settings after update = %#v", maintenanceSettings)
	}
	update := maintenance["update"].(map[string]any)
	if update["branch"] != "beta" || update["defer"] != "7d" || update["min_version"].(map[string]any)["cli"] != "v1.2.3" {
		t.Fatalf("update settings after update = %#v", update)
	}
	if maintenance["cli"].(map[string]any)["lang"] != "fr" {
		t.Fatal("maintenance writer discarded unrelated CLI settings")
	}
	var primary map[string]any
	primaryData, err := os.ReadFile(primaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(primaryData, &primary); err != nil {
		t.Fatal(err)
	}
	if got := primary["update"].(map[string]any)["branch"]; got != "stable" {
		t.Fatalf("update.branch changed in non-supplying primary file: %v", got)
	}
	var web map[string]any
	data, err = os.ReadFile(webPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &web); err != nil {
		t.Fatal(err)
	}
	security := web["web"].(map[string]any)["security"].(map[string]any)
	if security["publish_pgp_key"] != false || security["contact"] != "security@example.test" {
		t.Fatalf("web security settings after update = %#v", security)
	}
}

func TestSaveServerModeUpdatesOnlyPrimaryMode(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	path := filepath.Join(dir, "server.yml")
	original := []byte("server:\n  address: 127.0.0.1\n  mode: production\nweb:\n  security:\n    contact: security@example.test\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveServerMode("development"); err != nil {
		t.Fatalf("SaveServerMode: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	server := got["server"].(map[string]any)
	web := got["web"].(map[string]any)
	if server["mode"] != "development" || server["address"] != "127.0.0.1" || web["security"].(map[string]any)["contact"] != "security@example.test" {
		t.Fatalf("SaveServerMode changed unexpected config: %#v", got)
	}
	if err := SaveServerMode("invalid"); err == nil {
		t.Fatal("SaveServerMode accepted an invalid mode")
	}
	if err := SaveServerMode("dev"); err == nil {
		t.Fatal("SaveServerMode accepted a CLI shortcut as a persisted mode")
	}
}

func TestApplyEnvironmentIgnoresDatabaseInitVariables(t *testing.T) {
	cfg := &ServerConfig{}
	t.Setenv("DATABASE_URL", "libsql://db.example.test")
	t.Setenv("DATABASE_DRIVER", "libsql")
	if _, err := applyEnvironment(cfg); err != nil {
		t.Fatalf("applyEnvironment() error = %v", err)
	}
	if cfg.Server.Database.Driver != "" {
		t.Errorf("Server.Database.Driver = %q, want unchanged", cfg.Server.Database.Driver)
	}
	if cfg.Server.Database.URL != "" {
		t.Errorf("Server.Database.URL = %q, want unchanged", cfg.Server.Database.URL)
	}
}

func TestSeedDatabaseEnvironmentRejectsLegacyDriverVariable(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_DRIVER", "postgres")
	for _, name := range []string{"DB_TYPE", "DB_PORT", "DB_NAME", "DB_USER", "DB_PASSWORD", "DB_TOKEN"} {
		t.Setenv(name, "")
	}
	t.Setenv("DB_HOST", "db.example.test")
	database := &DatabaseConfig{}
	configPath := filepath.Join(t.TempDir(), "server.yml")
	secretPath := filepath.Join(filepath.Dir(configPath), "secrets.yml")
	if err := seedDatabaseEnvironment(configPath, secretPath, database, false); err != nil {
		t.Fatalf("seedDatabaseEnvironment() error = %v", err)
	}
	if database.Driver != "" || database.ConnectionError == "" {
		t.Fatalf("legacy driver variable affected configuration: driver=%q error=%q", database.Driver, database.ConnectionError)
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("legacy driver variable wrote server.yml: %v", err)
	}
}

func TestDatabaseDriverAliasesAndURLSchemes(t *testing.T) {
	postgresURL := (&url.URL{Scheme: "postgres", User: url.UserPassword("user", "pass"), Host: "db.example.test", Path: "/app"}).String()
	postgresqlURL := (&url.URL{Scheme: "postgresql", User: url.UserPassword("user", "pass"), Host: "db.example.test", Path: "/app"}).String()
	for _, test := range []struct {
		rawDriver string
		rawURL    string
		want      string
	}{
		{rawDriver: "pgx", rawURL: postgresURL, want: "postgres"},
		{rawDriver: "pgsql", rawURL: postgresqlURL, want: "postgres"},
		{rawDriver: "mariadb", rawURL: "mysql://user:pass@db.example.test/app", want: "mysql"},
		{rawDriver: "sqlserver", rawURL: "sqlserver://user:pass@db.example.test?database=app", want: "mssql"},
	} {
		if got := normalizeDriver(test.rawDriver); got != test.want {
			t.Errorf("normalizeDriver(%q) = %q, want %q", test.rawDriver, got, test.want)
		}
		if got, err := driverForURL(test.rawURL); err != nil || got != test.want {
			t.Errorf("driverForURL(%q) = %q, %v; want %q", test.rawURL, got, err, test.want)
		}
	}
}

func TestNormalizeLibSQLConfigURLExtractsTokenAndDropsOptions(t *testing.T) {
	for _, tokenKey := range []string{"authToken", "auth_token", "jwt"} {
		t.Run(tokenKey, func(t *testing.T) {
			input := "libsql://db.example.test?" + tokenKey + "=secret&region=iad"
			clean, token, ignored, err := normalizeLibSQLConfigURL(input)
			if err != nil {
				t.Fatalf("normalizeLibSQLConfigURL() error = %v", err)
			}
			if clean != "libsql://db.example.test" || token != "secret" || len(ignored) != 1 || ignored[0] != "region" {
				t.Fatalf("normalizeLibSQLConfigURL() = %q, %q, %#v", clean, token, ignored)
			}
		})
	}
}

func TestSeedDatabaseEnvironmentNormalizesLibSQLURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "libsql://db.example.test?auth_token=environment-secret&region=iad")
	t.Setenv("DATABASE_DRIVER", "")
	t.Setenv("DB_TYPE", "")
	t.Setenv("DB_HOST", "")
	t.Setenv("DB_PORT", "")
	t.Setenv("DB_NAME", "")
	t.Setenv("DB_USER", "")
	t.Setenv("DB_PASSWORD", "")
	t.Setenv("DB_TOKEN", "")
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	secretPath := filepath.Join(dir, "secrets.yml")
	database := &DatabaseConfig{}
	if err := seedDatabaseEnvironment(configPath, secretPath, database, false); err != nil {
		t.Fatalf("seedDatabaseEnvironment() error = %v", err)
	}
	if database.URL != "libsql://db.example.test" || database.Token != "environment-secret" {
		t.Fatalf("seeded libSQL config = URL %q, token %q", database.URL, database.Token)
	}
	secretData, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatalf("read secrets.yml: %v", err)
	}
	if !strings.Contains(string(secretData), "token: environment-secret") || strings.Contains(string(secretData), "auth_token") || strings.Contains(string(secretData), "region") {
		t.Fatalf("secrets.yml did not persist only the extracted token: %s", secretData)
	}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read server.yml: %v", err)
	}
	if !strings.Contains(string(configData), "url: libsql://db.example.test") || strings.Contains(string(configData), "environment-secret") {
		t.Fatalf("server.yml did not persist the clean URL: %s", configData)
	}
}

func TestDatabaseTokenIsNotReadFromUndocumentedEnvironmentVariable(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_DRIVER", "")
	t.Setenv("DATABASE_TOKEN", "environment-secret")
	dir := t.TempDir()
	database := &DatabaseConfig{Driver: "libsql", Token: "configured-token"}
	if err := seedDatabaseEnvironment(filepath.Join(dir, "server.yml"), filepath.Join(dir, "secrets.yml"), database, true); err != nil {
		t.Fatalf("seedDatabaseEnvironment: %v", err)
	}
	if database.Token != "configured-token" {
		t.Fatalf("database token was changed from unsupported environment input: %q", database.Token)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets.yml")); !os.IsNotExist(err) {
		t.Fatalf("unsupported environment variable created secrets.yml: %v", err)
	}
}

func TestDatabaseSeparateEnvironmentSeedsFieldsAndSecret(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_DRIVER", "")
	t.Setenv("DB_TYPE", "postgresql")
	t.Setenv("DB_HOST", "unix:///run/postgresql")
	t.Setenv("DB_PORT", "")
	t.Setenv("DB_NAME", "jokes_test")
	t.Setenv("DB_USER", "jokes_user")
	t.Setenv("DB_PASSWORD", "separate-db-secret")
	t.Setenv("DB_TOKEN", "")
	dir := t.TempDir()
	configPath := filepath.Join(dir, "server.yml")
	secretPath := filepath.Join(dir, "secrets.yml")
	database := &DatabaseConfig{}
	if err := seedDatabaseEnvironment(configPath, secretPath, database, false); err != nil {
		t.Fatalf("seedDatabaseEnvironment: %v", err)
	}
	if database.Driver != "postgres" || database.Host != "unix:///run/postgresql" || database.Name != "jokes_test" || database.Username != "jokes_user" || database.Password != "separate-db-secret" {
		t.Fatal("seeded separate database fields are incomplete")
	}
	if got, err := database.ConnectionString(); err != nil || !strings.Contains(got, "host=%2Frun%2Fpostgresql") || strings.Contains(got, "sslmode=") {
		t.Fatalf("ConnectionString() = %q, %v", got, err)
	}
	configData, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read server config: %v", err)
	}
	if strings.Contains(string(configData), "separate-db-secret") || !strings.Contains(string(configData), "host: unix:///run/postgresql") {
		t.Fatalf("server config contains a secret or lacks the socket host: %s", configData)
	}
	secretData, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatalf("read secrets config: %v", err)
	}
	if !strings.Contains(string(secretData), "password: separate-db-secret") {
		t.Fatal("database password was not persisted under the canonical secret key")
	}
}

func TestSanitizedConfigYAMLRedactsCredentialFields(t *testing.T) {
	configuration := getDefaultConfig()
	configuration.Server.Token = "operator-secret"
	configuration.Server.Security.EncryptionKey = "encryption-secret"
	configuration.Server.Database.Password = "database-password-secret"
	configuration.Server.Database.Token = "database-token-secret"
	configuration.Server.Cache.Password = "cache-password-secret"
	configuration.Server.Backup.EncryptionPassword = "backup-password-secret"
	configuration.Server.Notifications.Email.SMTP.Password = "smtp-password-secret"
	configuration.Server.Pages.Contact.CaptchaSecretKey = "captcha-secret"
	configuration.Server.SSL.LetsEncrypt.DNSCredentials = map[string]string{"provider": "dns-secret"}
	configuration.Server.Metrics.Auth.Tokens = map[string]string{"prometheus": "metrics-secret"}
	configuration.Server.Metrics.Loki.Token.Push = "loki-push-secret"
	configuration.Server.Metrics.Loki.Token.Pull = "loki-pull-secret"
	configuration.Server.Metrics.Loki.Username = "loki-user-secret"
	configuration.Server.Metrics.Loki.Password = "loki-password-secret"

	data, err := configuration.SanitizedYAML()
	if err != nil {
		t.Fatalf("sanitize configuration: %v", err)
	}
	for _, secret := range []string{"operator-secret", "encryption-secret", "database-password-secret", "database-token-secret", "cache-password-secret", "backup-password-secret", "smtp-password-secret", "captcha-secret", "dns-secret", "metrics-secret", "loki-push-secret", "loki-pull-secret", "loki-user-secret", "loki-password-secret"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("sanitized configuration contains %q", secret)
		}
	}
}

func TestDatabaseSavedSeparateFieldsBlockEnvironmentReseeding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.yml")
	if err := os.WriteFile(path, []byte("db:\n  driver: mysql\n  host: db.example.test\n  port: '3306'\n  name: app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	database := &DatabaseConfig{}
	found, _, err := mergeDatabaseConfigFile(path, database)
	if err != nil || !found {
		t.Fatalf("mergeDatabaseConfigFile() = %v, %v; want saved separate connection", found, err)
	}
	t.Setenv("DATABASE_URL", "postgres://other.example.test/app")
	t.Setenv("DB_TYPE", "postgres")
	t.Setenv("DB_HOST", "other.example.test")
	if got, err := database.ConnectionString(); err != nil || !strings.Contains(got, "tcp(db.example.test:3306)/app") {
		t.Fatalf("saved separate settings lost precedence: ConnectionString() = %q, %v", got, err)
	}
}

func TestCredentialURL(t *testing.T) {
	for _, raw := range []string{
		"libsql://user:secret@db.example.test",
		"libsql://db.example.test?token=secret",
		"libsql://db.example.test?authToken=secret",
		"https://db.example.test?pwd=secret",
		"https://db.example.test?password=secret",
	} {
		if !credentialURL(raw) {
			t.Errorf("credentialURL(%q) = false, want true", raw)
		}
	}
	if credentialURL("libsql://db.example.test") {
		t.Error("credentialURL() treated a URL without a credential as secret")
	}
}

func TestTokenDefaults(t *testing.T) {
	cfg := &ServerConfig{}
	applyDefaults(cfg)
	if cfg.Server.Tokens.MaxLinked != 25 {
		t.Errorf("MaxLinked = %d, want 25", cfg.Server.Tokens.MaxLinked)
	}
	if cfg.Server.Tokens.CookieMaxAge != "1y" {
		t.Errorf("CookieMaxAge = %q, want 1y", cfg.Server.Tokens.CookieMaxAge)
	}
}

func TestGetDefaultConfig(t *testing.T) {
	cfg := getDefaultConfig()
	applyDefaults(cfg)

	if cfg.Server.Port == "" {
		t.Error("default config Port should not be zero")
	}
	if cfg.Server.Address != "[::]" {
		t.Errorf("default config Address = %q, want [::]", cfg.Server.Address)
	}
	if !cfg.Server.PIDFile {
		t.Error("default config PIDFile should be true")
	}
	if cfg.Server.Daemonize {
		t.Error("default config Daemonize should be false")
	}
	if cfg.Server.SSL.Enabled {
		t.Error("default config SSL.Enabled should be false")
	}
	if cfg.Server.Schedule.Timezone != "America/New_York" {
		t.Errorf("default config scheduler timezone = %q, want America/New_York", cfg.Server.Schedule.Timezone)
	}
	if !cfg.Server.Metrics.Enabled {
		t.Error("default config Metrics.Enabled should be true")
	}
	if !cfg.Server.Notifications.Enabled {
		t.Error("default config Notifications.Enabled should be true")
	}
	if cfg.Server.Database.Driver != "sqlite" {
		t.Errorf("default config Database.Driver = %q, want sqlite", cfg.Server.Database.Driver)
	}
	if cfg.Server.Database.URL != filepath.Join(paths.GetDatabaseDir(), "server.db") {
		t.Errorf("default config Database.URL = %q, want server.db under the data directory", cfg.Server.Database.URL)
	}
	if cfg.Web.UI.Theme != "dark" {
		t.Errorf("default config Web.UI.Theme = %q, want dark", cfg.Web.UI.Theme)
	}
	if strings.Join(cfg.Web.Robots.Allow, ",") != "/,/api" || len(cfg.Web.Robots.Deny) != 0 {
		t.Errorf("default robots rules = allow %v deny %v, want allow [/ /api] and no deny rules", cfg.Web.Robots.Allow, cfg.Web.Robots.Deny)
	}
	if cfg.Server.SEO.Sitemap.MaxURLs != 50000 || cfg.Server.SEO.Feed.MaxItems != 50 {
		t.Errorf("default SEO discovery limits = sitemap %d/feed %d, want 50000/50", cfg.Server.SEO.Sitemap.MaxURLs, cfg.Server.SEO.Feed.MaxItems)
	}
}

func TestValidateSEOConfigRejectsInvalidVerificationAndMetaTags(t *testing.T) {
	valid := SEOConfig{Verification: VerificationSEOConfig{
		Google: "AbC123", Bing: "abcdef12", Yandex: "abcdef12", Custom: map[string]string{"site-verification": "valid-code"},
	}, MetaTags: map[string]string{"theme-color": "#ffffff"}}
	if err := validateSEOConfig(valid); err != nil {
		t.Fatalf("valid SEO settings rejected: %v", err)
	}
	invalidCases := []SEOConfig{
		{Verification: VerificationSEOConfig{Google: `<script>`}},
		{Verification: VerificationSEOConfig{Bing: "not-hex"}},
		{Verification: VerificationSEOConfig{Yandex: "ABCDEF"}},
		{Verification: VerificationSEOConfig{Custom: map[string]string{"bad name": "value"}}},
		{MetaTags: map[string]string{"description": `<script>alert(1)</script>`}},
	}
	for index, value := range invalidCases {
		if err := validateSEOConfig(value); err == nil {
			t.Errorf("invalid SEO case %d was accepted", index)
		}
	}
}

func TestLoadConfigIgnoresInvalidSEOVerificationCode(t *testing.T) {
	directory := configTestDir(t)
	contents := "server:\n  seo:\n    verification:\n      google: '<script>'\n"
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v, invalid SEO values must not stop startup", err)
	}
	if configuration.Server.SEO.Verification.Google != "" {
		t.Fatalf("Google verification value = %q, want the default empty value", configuration.Server.SEO.Verification.Google)
	}
}

func TestLoadConfigSEOInvalidDropInValuesPreserveLowerLayer(t *testing.T) {
	directory := configTestDir(t)
	primary := `seo:
    canonical: https://primary.example.test
    verification:
      google: Primary123
    meta_tags:
      theme-color: '#112233'
`
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte(primary), 0o600); err != nil {
		t.Fatal(err)
	}
	dropInDir := filepath.Join(directory, "server.d")
	if err := os.Mkdir(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dropIn := `seo:
    canonical: not-a-url
    verification:
      google: '<script>'
      bing: abcdef12
    meta_tags:
      theme-color: '<script>'
      viewport: width=device-width
`
	if err := os.WriteFile(filepath.Join(dropInDir, "10-seo.yml"), []byte(dropIn), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v, invalid SEO values must fall through", err)
	}
	seo := configuration.Server.SEO
	if seo.Canonical != "https://primary.example.test" || seo.Verification.Google != "Primary123" {
		t.Fatalf("lower-layer SEO values were not preserved: canonical=%q google=%q", seo.Canonical, seo.Verification.Google)
	}
	if seo.Verification.Bing != "abcdef12" || seo.MetaTags["theme-color"] != "#112233" || seo.MetaTags["viewport"] != "width=device-width" {
		t.Fatalf("valid sibling SEO values were not merged: verification=%+v meta_tags=%v", seo.Verification, seo.MetaTags)
	}
}

// configTestDir returns an isolated directory used by LoadConfig in this test.
func configTestDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	return dir
}

func TestLoadConfig(t *testing.T) {
	t.Run("creates default config when file is missing", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		if cfg == nil {
			t.Fatal("LoadConfig() returned nil config")
		}

		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected default config to be written at %q: %v", path, err)
		} else if info, statErr := os.Stat(path); statErr == nil && info.Mode().Perm() != 0o600 {
			t.Errorf("default config mode = %04o, want 0600", info.Mode().Perm())
		}
		if contents, readErr := os.ReadFile(path); readErr == nil && strings.Contains(string(contents), "\n  ui:") {
			t.Error("generated server.yml must not contain web.ui settings")
		}
	})

	t.Run("loads and applies defaults on top of existing partial config", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		yamlContent := "server:\n  address: \"10.0.0.1\"\n  port: 9999\n"
		if err := os.WriteFile(path, []byte(yamlContent), 0o644); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		if cfg.Server.Address != "10.0.0.1" {
			t.Errorf("Server.Address = %q, want 10.0.0.1", cfg.Server.Address)
		}
		if cfg.Server.Port != "9999" {
			t.Errorf("Server.Port = %q, want 9999", cfg.Server.Port)
		}
		if cfg.Server.Mode != "production" {
			t.Errorf("Server.Mode = %q, want default production", cfg.Server.Mode)
		}
	})

	t.Run("malformed YAML uses defaults without aborting", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		if err := os.WriteFile(path, []byte(": not valid yaml : :"), 0o644); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() with malformed YAML error = %v", err)
		}
		if cfg == nil || cfg.Server.Port == "" || cfg.Server.Address == "" {
			t.Fatalf("LoadConfig() did not retain built-in defaults: %+v", cfg)
		}
	})

	t.Run("unknown keys use defaults and existing file permissions are secured", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		original := []byte("server:\n  address: 10.0.0.2\n  limits:\n    read_timeout: null\n  mode: null\n  mode: development\n  unknown_setting: true\nweb:\n  csrf:\n    enabled: false\n    secure: false\n")
		if err := os.WriteFile(path, original, 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() with an unknown key error = %v", err)
		}
		if cfg.Server.Address != "10.0.0.2" || cfg.Server.Port == "" || cfg.Server.Mode != "production" || cfg.Server.Limits.ReadTimeout != "30s" {
			t.Fatalf("valid setting or defaults were lost after invalid keys: address=%q port=%q mode=%q read_timeout=%q", cfg.Server.Address, cfg.Server.Port, cfg.Server.Mode, cfg.Server.Limits.ReadTimeout)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %04o, want 0600", info.Mode().Perm())
		}
		cleaned, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(cleaned), "unknown_setting") || strings.Contains(string(cleaned), "csrf:") {
			t.Errorf("unknown configuration keys remained after load: %s", cleaned)
		}
		backup, err := os.ReadFile(filepath.Join(dir, "server.yml.bak"))
		if err != nil {
			t.Fatalf("read configuration backup: %v", err)
		}
		if !bytes.Equal(backup, original) {
			t.Errorf("configuration backup = %q, want original %q", backup, original)
		}
	})

	t.Run("type-invalid primary field falls through without dropping valid siblings", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		if err := os.WriteFile(path, []byte("server:\n  port: 64122\n  mode: debug\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		first, err := LoadConfig()
		if err != nil || first.Server.Port != "64122" || first.Server.Mode != "debug" {
			t.Fatalf("initial LoadConfig() port=%q mode=%q err=%v", first.Server.Port, first.Server.Mode, err)
		}
		if err := os.WriteFile(path, []byte("server:\n  port: 64122\n  mode: [invalid]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reloaded, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() with invalid value error = %v", err)
		}
		if reloaded.Server.Port != "64122" || reloaded.Server.Mode != "production" {
			t.Fatalf("invalid field did not fall through independently: port=%q mode=%q", reloaded.Server.Port, reloaded.Server.Mode)
		}
		repeatedReload, err := LoadConfig()
		if err != nil || repeatedReload.Server.Port != "64122" || repeatedReload.Server.Mode != "production" {
			t.Fatalf("repeated invalid config reload port=%q mode=%q err=%v", repeatedReload.Server.Port, repeatedReload.Server.Mode, err)
		}
	})

	t.Run("semantically invalid settings fall back to defaults", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		contents := "server:\n  seo:\n    canonical: ftp://invalid.example\n  tracking:\n    type: unknown\n  cache:\n    type: redis\n    url: invalid-cache-url\n  tor:\n    max_circuits: 1000\nweb:\n  security:\n    report_url: http://invalid.example\n"
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() rejected invalid values instead of applying defaults: %v", err)
		}
		defaults := getDefaultConfig()
		applyDefaults(defaults)
		if got.Server.SEO.Canonical != defaults.Server.SEO.Canonical || got.Server.Tracking.Type != defaults.Server.Tracking.Type || got.Server.Cache.URL != defaults.Server.Cache.URL || got.Server.Tor.MaxCircuits != defaults.Server.Tor.MaxCircuits || got.Web.Security.ReportURL != defaults.Web.Security.ReportURL {
			t.Fatalf("invalid settings did not fall back: seo=%q tracking=%q cache=%q tor=%d security=%q", got.Server.SEO.Canonical, got.Server.Tracking.Type, got.Server.Cache.URL, got.Server.Tor.MaxCircuits, got.Web.Security.ReportURL)
		}
	})

	t.Run("does not upgrade a renamed .yaml file", func(t *testing.T) {
		dir := configTestDir(t)
		path := filepath.Join(dir, "server.yml")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		yamlPath := filepath.Join(dir, "server.yaml")
		if err := os.WriteFile(yamlPath, []byte("server:\n  port: 7777\n"), 0o644); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("LoadConfig() error = %v", err)
		}
		if cfg.Server.Port == "7777" {
			t.Errorf("Server.Port unexpectedly loaded from renamed file: %q", cfg.Server.Port)
		}

		ymlPath := filepath.Join(dir, "server.yml")
		generated, err := os.ReadFile(ymlPath)
		if err != nil {
			t.Errorf("first-run server.yml was not created: %v", err)
		} else if strings.Contains(string(generated), "7777") {
			t.Errorf("first-run config copied the renamed file contents: %s", generated)
		}
		if _, err := os.Stat(yamlPath); err != nil {
			t.Errorf("renamed file was changed or removed: %v", err)
		}
	})
}

func TestLoadConfigUsesLastGoodFilesAndReloadsValidSiblings(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	if err := os.MkdirAll(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("server:\n  port: 64123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	contactPath := filepath.Join(directory, "server.d", "10-contact.yml")
	if err := os.WriteFile(contactPath, []byte("contact:\n    general:\n      email: old@example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := LoadConfig()
	if err != nil {
		t.Fatalf("initial LoadConfig() error = %v", err)
	}
	if first.Server.Port != "64123" || first.Contact.General.Email != "old@example.org" {
		t.Fatalf("initial config did not load valid files: port=%q contact=%q", first.Server.Port, first.Contact.General.Email)
	}

	for path, content := range map[string]string{
		filepath.Join(directory, "server.yml"):             "server:\n  port: [broken\n",
		contactPath:                                        "contact: [broken\n",
		filepath.Join(directory, "server.d", "20-dpo.yml"): "contact:\n    dpo:\n      email: dpo@example.org\n",
		filepath.Join(directory, "secrets.yml"):            "server:\n  token: [broken\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", filepath.Base(path), err)
		}
	}
	second, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() with malformed files error = %v", err)
	}
	if second.Server.Port != "64123" || second.Contact.General.Email != "old@example.org" || second.Contact.DPO.Email != "dpo@example.org" {
		t.Fatalf("fallback/sibling merge = port %q, general %q, DPO %q", second.Server.Port, second.Contact.General.Email, second.Contact.DPO.Email)
	}
	if second.Server.Token != first.Server.Token {
		t.Fatal("malformed secrets.yml did not retain the last good operator token")
	}
}

func TestLoadConfigUsesDefaultsForNeverValidFiles(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	if err := os.MkdirAll(filepath.Join(directory, "server.d"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.yml"), []byte("server: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d", "10-broken.yml"), []byte("server: [broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "server.d", "20-contact.yml"), []byte("contact:\n    dpo:\n      email: dpo@example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() with never-valid files error = %v", err)
	}
	if cfg.Server.Port == "" || cfg.Server.Address == "" || cfg.Contact.DPO.Email != "dpo@example.org" {
		t.Fatalf("built-in defaults and valid sibling were not applied: %+v", cfg.Server)
	}
}

func TestLoadConfigKeepsUnreadableSecretsUnavailableWithoutGeneratingReplacement(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("CONFIG_DIR", directory)
	secretPath := filepath.Join(directory, "secrets.yml")
	malformed := []byte("server:\n  token: [broken\n")
	if err := os.WriteFile(secretPath, malformed, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() with unreadable secrets error = %v", err)
	}
	if !cfg.SecretsUnreadable || cfg.Server.Token != "" || cfg.Server.Security.EncryptionKey != "" {
		t.Fatalf("unreadable secrets state = unreadable %t, token set %t, key set %t", cfg.SecretsUnreadable, cfg.Server.Token != "", cfg.Server.Security.EncryptionKey != "")
	}
	stored, err := os.ReadFile(secretPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != string(malformed) {
		t.Fatal("unreadable secrets file was overwritten")
	}
}

func TestLoadConfigGeneratesAndPersistsOperatorToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CONFIG_DIR", dir)
	t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("first LoadConfig() error = %v", err)
	}
	if !cfg.Server.TokenCreated || !strings.HasPrefix(cfg.Server.Token, "adm_") || len(cfg.Server.Token) != 36 {
		t.Fatalf("generated operator token metadata = %q, created=%t", cfg.Server.Token, cfg.Server.TokenCreated)
	}
	secretData, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatalf("read secrets.yml: %v", err)
	}
	if !strings.Contains(string(secretData), cfg.Server.Token) {
		t.Fatal("generated operator token was not persisted in secrets.yml")
	}
	for _, service := range []string{"prometheus", "grafana", "loki"} {
		token := cfg.Server.Metrics.Auth.Tokens[service]
		if !strings.HasPrefix(token, "mtr_") || len(token) != 36 || !strings.Contains(string(secretData), token) {
			t.Errorf("generated %s metrics token is absent, malformed, or not persisted", service)
		}
	}
	serverData, err := os.ReadFile(filepath.Join(dir, "server.yml"))
	if err != nil {
		t.Fatalf("read server.yml: %v", err)
	}
	if strings.Contains(string(serverData), cfg.Server.Token) || strings.Contains(string(serverData), "mtr_") {
		t.Fatal("server.yml contains an operator or metrics secret")
	}

	second, err := LoadConfig()
	if err != nil {
		t.Fatalf("second LoadConfig() error = %v", err)
	}
	if second.Server.TokenCreated || second.Server.Token != cfg.Server.Token {
		t.Fatal("operator token was not stable after first-run persistence")
	}
}

func TestLoadConfigMigratesContactCaptchaSecret(t *testing.T) {
	dir := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
	serverPath := filepath.Join(dir, "server.yml")
	contents := "page:\n  contact:\n    captcha:\n      provider: recaptcha\n      site_key: public-site-key\n      secret_key: private-secret-key\n"
	if err := os.WriteFile(serverPath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	internalData, err := readConfigFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	var internalConfig ServerConfig
	if err := yaml.Unmarshal(internalData, &internalConfig); err != nil {
		t.Fatal(err)
	}
	if internalConfig.Server.Pages.Contact.Captcha != "recaptcha" {
		t.Fatalf("canonical CAPTCHA provider internalized as %q: %s", internalConfig.Server.Pages.Contact.Captcha, internalData)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.Server.Pages.Contact.Captcha != "recaptcha" || cfg.Server.Pages.Contact.CaptchaSiteKey != "public-site-key" || cfg.Server.Pages.Contact.CaptchaSecretKey != "private-secret-key" {
		t.Fatalf("contact CAPTCHA config = %+v", cfg.Server.Pages.Contact)
	}
	serverData, err := os.ReadFile(serverPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serverData), "private-secret-key") || strings.Contains(string(serverData), "captcha_secret_key") {
		t.Fatalf("server.yml contains contact CAPTCHA secret: %s", serverData)
	}
	secretData, err := os.ReadFile(filepath.Join(dir, "secrets.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(secretData), "private-secret-key") {
		t.Fatal("contact CAPTCHA secret was not relocated to secrets.yml")
	}
}

func TestContactCaptchaProviderValidation(t *testing.T) {
	for _, test := range []struct {
		name     string
		settings ContactPageConfig
		want     string
	}{
		{name: "default", settings: ContactPageConfig{}, want: "simple"},
		{name: "unknown provider", settings: ContactPageConfig{Captcha: "other"}, want: "simple"},
		{name: "missing site key", settings: ContactPageConfig{Captcha: "recaptcha", CaptchaSecretKey: "secret"}, want: "simple"},
		{name: "missing secret key", settings: ContactPageConfig{Captcha: "hcaptcha", CaptchaSiteKey: "site"}, want: "simple"},
		{name: "configured provider", settings: ContactPageConfig{Captcha: "hcaptcha", CaptchaSiteKey: "site", CaptchaSecretKey: "secret"}, want: "hcaptcha"},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := test.settings
			validateContactCaptchaConfig(&settings)
			if settings.Captcha != test.want {
				t.Fatalf("validated provider = %q, want %q", settings.Captcha, test.want)
			}
		})
	}
}

func TestContactAntispamDefaultsAndIndependentFallbacks(t *testing.T) {
	defaults := getDefaultConfig().Server.Pages.Contact.Antispam
	if !defaults.Honeypot || defaults.MinFillSeconds != 3 || defaults.MaxAgeSeconds != 43200 || defaults.PerIP != 5 || defaults.PerEmail != 3 || defaults.Global != 60 || defaults.Window != "1h" || defaults.MaxLinks != 10 || !defaults.RejectMarkup || len(defaults.BlockedWords) != 0 || len(defaults.BlockedEmailDomains) != 0 || defaults.Strikes != 3 || defaults.BanHours != 24 || defaults.ReviewMinSeconds != 2 || defaults.ReviewMaxSeconds != 900 || defaults.DuplicateWindowHours != 24 {
		t.Fatalf("contact antispam defaults = %+v", defaults)
	}

	settings := ContactAntispamConfig{
		Honeypot: false, MinFillSeconds: -1, MaxAgeSeconds: 0,
		PerIP: 0, PerEmail: -2, Global: 0, Window: "not-a-duration",
		MaxLinks: 0, RejectMarkup: false, BlockedWords: []string{"  spam ", ""},
		BlockedEmailDomains: []string{" Disposable.Example ", ""}, Strikes: -1,
		BanHours: 0, ReviewMinSeconds: 0, ReviewMaxSeconds: 0,
		DuplicateWindowHours: -3,
	}
	validateContactAntispamConfig(&settings)
	if settings.Honeypot || settings.MinFillSeconds != defaults.MinFillSeconds || settings.MaxAgeSeconds != 0 || settings.PerIP != 0 || settings.PerEmail != defaults.PerEmail || settings.Global != 0 || settings.Window != defaults.Window || settings.MaxLinks != 0 || settings.RejectMarkup || settings.Strikes != defaults.Strikes || settings.BanHours != 0 || settings.ReviewMinSeconds != 0 || settings.ReviewMaxSeconds != 0 || settings.DuplicateWindowHours != defaults.DuplicateWindowHours {
		t.Fatalf("contact antispam fallback/disable settings = %+v", settings)
	}
	if len(settings.BlockedWords) != 1 || settings.BlockedWords[0] != "spam" || len(settings.BlockedEmailDomains) != 1 || settings.BlockedEmailDomains[0] != "disposable.example" {
		t.Fatalf("normalized blocked lists = words %#v, domains %#v", settings.BlockedWords, settings.BlockedEmailDomains)
	}
}

func TestContactAntispamInvalidValuesFallbackIndependently(t *testing.T) {
	defaults := defaultContactAntispamConfig()
	settings := ContactAntispamConfig{
		MinFillSeconds: -1, MaxAgeSeconds: -1, PerIP: -1, PerEmail: -1,
		Global: -1, Window: "invalid", MaxLinks: -1, Strikes: -1,
		BanHours: -1, ReviewMinSeconds: -1, ReviewMaxSeconds: -1,
		DuplicateWindowHours: -1,
	}
	validateContactAntispamConfig(&settings)
	if settings.MinFillSeconds != defaults.MinFillSeconds || settings.MaxAgeSeconds != defaults.MaxAgeSeconds || settings.PerIP != defaults.PerIP || settings.PerEmail != defaults.PerEmail || settings.Global != defaults.Global || settings.Window != defaults.Window || settings.MaxLinks != defaults.MaxLinks || settings.Strikes != defaults.Strikes || settings.BanHours != defaults.BanHours || settings.ReviewMinSeconds != defaults.ReviewMinSeconds || settings.ReviewMaxSeconds != defaults.ReviewMaxSeconds || settings.DuplicateWindowHours != defaults.DuplicateWindowHours {
		t.Fatalf("invalid contact antispam values did not independently fall back: %+v", settings)
	}
}

func TestContactAntispamRejectsInvalidRelationshipsIndependently(t *testing.T) {
	defaults := defaultContactAntispamConfig()
	settings := ContactAntispamConfig{
		MinFillSeconds: 10, MaxAgeSeconds: 5,
		PerIP: 0, PerEmail: 2, Global: 0, Window: "0s",
		ReviewMinSeconds: 10, ReviewMaxSeconds: 5,
	}
	validateContactAntispamConfig(&settings)
	if settings.PerIP != 0 || settings.PerEmail != 2 || settings.Global != 0 || settings.Window != "0s" {
		t.Fatalf("unrelated valid/disabled rules changed: %+v", settings)
	}
	if settings.MaxAgeSeconds != 5 || settings.MinFillSeconds != defaults.MinFillSeconds {
		t.Fatalf("fill-time relationship fallback = min %d max %d", settings.MinFillSeconds, settings.MaxAgeSeconds)
	}
	if settings.ReviewMaxSeconds != 5 || settings.ReviewMinSeconds != defaults.ReviewMinSeconds {
		t.Fatalf("review-time relationship fallback = min %d max %d", settings.ReviewMinSeconds, settings.ReviewMaxSeconds)
	}
}

func TestTrackingDefaultsAndPlatformValidation(t *testing.T) {
	defaults := getDefaultConfig().Server.Tracking
	if defaults.Type != "" || defaults.ID != "" || defaults.URL != "" {
		t.Fatalf("tracking defaults = %+v, want disabled", defaults)
	}
	if err := ValidateTracking(&defaults); err != nil {
		t.Fatalf("ValidateTracking(disabled) error = %v", err)
	}
	if none := (TrackingConfig{Type: "none"}); ValidateTracking(&none) != nil || none.Type != "" {
		t.Fatalf("none tracking config = %+v", none)
	}

	for _, test := range []struct {
		name   string
		config TrackingConfig
	}{
		{name: "google ua", config: TrackingConfig{Type: "google", ID: "UA-12345-6"}},
		{name: "google ga4", config: TrackingConfig{Type: "google", ID: "G-ABC123"}},
		{name: "matomo", config: TrackingConfig{Type: "matomo", ID: "12", URL: "https://stats.example.org/"}},
		{name: "piwik", config: TrackingConfig{Type: "piwik", ID: "0", URL: "http://stats.example.org/"}},
		{name: "owa", config: TrackingConfig{Type: "owa", ID: "site-a", URL: "https://analytics.example.org/"}},
		{name: "fathom cloud", config: TrackingConfig{Type: "fathom", ID: "ABCDEFGH"}},
		{name: "fathom self-hosted", config: TrackingConfig{Type: "fathom", ID: "ABCDEFGH", URL: "https://stats.example.org/"}},
		{name: "plausible cloud", config: TrackingConfig{Type: "plausible", ID: "example.org"}},
		{name: "plausible self-hosted", config: TrackingConfig{Type: "plausible", ID: "example.org", URL: "https://stats.example.org/"}},
		{name: "umami", config: TrackingConfig{Type: "umami", ID: "550e8400-e29b-41d4-a716-446655440000", URL: "https://stats.example.org/"}},
		{name: "simple", config: TrackingConfig{Type: "simple"}},
		{name: "cloudflare", config: TrackingConfig{Type: "cloudflare", ID: "beacon-token"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			configuration := test.config
			if err := ValidateTracking(&configuration); err != nil {
				t.Fatalf("ValidateTracking(%+v) error = %v", test.config, err)
			}
		})
	}
}

func TestTrackingValidationRejectsInvalidValuesAndUnknownTypes(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  TrackingConfig
		want string
	}{
		{name: "google id", cfg: TrackingConfig{Type: "google", ID: "UA-invalid"}, want: "invalid Google Analytics ID"},
		{name: "matomo id", cfg: TrackingConfig{Type: "matomo", ID: "abc", URL: "https://stats.example.org"}, want: "must be an integer"},
		{name: "matomo url required", cfg: TrackingConfig{Type: "matomo", ID: "1"}, want: "requires URL"},
		{name: "owa id", cfg: TrackingConfig{Type: "owa", URL: "https://stats.example.org"}, want: "requires site ID"},
		{name: "owa url", cfg: TrackingConfig{Type: "owa", ID: "site"}, want: "requires URL"},
		{name: "fathom id", cfg: TrackingConfig{Type: "fathom"}, want: "requires site ID"},
		{name: "plausible domain", cfg: TrackingConfig{Type: "plausible", ID: "not a domain"}, want: "valid domain"},
		{name: "umami id", cfg: TrackingConfig{Type: "umami", ID: "not-a-uuid", URL: "https://stats.example.org"}, want: "valid UUID"},
		{name: "umami url", cfg: TrackingConfig{Type: "umami", ID: "550e8400-e29b-41d4-a716-446655440000"}, want: "requires URL"},
		{name: "cloudflare id", cfg: TrackingConfig{Type: "cloudflare"}, want: "beacon token"},
		{name: "relative url", cfg: TrackingConfig{Type: "fathom", ID: "site", URL: "/analytics"}, want: "invalid tracking URL"},
		{name: "unsupported URL scheme", cfg: TrackingConfig{Type: "fathom", ID: "site", URL: "ftp://stats.example.org"}, want: "invalid tracking URL"},
		{name: "unknown type", cfg: TrackingConfig{Type: "custom", ID: "id"}, want: "unknown tracking type: custom"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateTracking(&test.cfg)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("ValidateTracking(%+v) error = %v, want substring %q", test.cfg, err, test.want)
			}
		})
	}
}

func TestTrackingDropInMergeAndInvalidValueDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tracking.yml")
	server := getDefaultConfig().Server
	if err := os.WriteFile(path, []byte("tracking:\n  type: plausible\n  id: jokes.example.org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mergeTrackingConfigFile(path, &server.Tracking); err != nil {
		t.Fatalf("mergeTrackingConfigFile() error = %v", err)
	}
	if server.Tracking.Type != "plausible" || server.Tracking.ID != "jokes.example.org" {
		t.Fatalf("merged tracking config = %+v", server.Tracking)
	}

	dir := configTestDir(t)
	t.Setenv("DATA_DIR", filepath.Join(dir, "data"))
	if err := os.WriteFile(filepath.Join(dir, "server.yml"), []byte("tracking:\n  type: unsupported\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configuration, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() rejected invalid tracking type instead of using defaults: %v", err)
	}
	if configuration.Server.Tracking.Type != getDefaultConfig().Server.Tracking.Type {
		t.Fatalf("invalid tracking type = %q; want default %q", configuration.Server.Tracking.Type, getDefaultConfig().Server.Tracking.Type)
	}
}

func TestIsPortAvailable(t *testing.T) {
	t.Run("free port reports available", func(t *testing.T) {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("failed to find a free port: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if err := ln.Close(); err != nil {
			t.Fatalf("failed to close listener: %v", err)
		}

		if !isPortAvailable(port) {
			t.Errorf("isPortAvailable(%d) = false, want true after closing listener", port)
		}
	})

	t.Run("occupied port reports unavailable", func(t *testing.T) {
		ln, err := net.Listen("tcp", ":0")
		if err != nil {
			t.Fatalf("failed to bind a port: %v", err)
		}
		defer func() { _ = ln.Close() }()
		port := ln.Addr().(*net.TCPAddr).Port

		if isPortAvailable(port) {
			t.Errorf("isPortAvailable(%d) = true, want false while listener is active", port)
		}
	})
}

func TestFindAvailablePort(t *testing.T) {
	port := findAvailablePort()
	if port < 1 || port > 65535 {
		t.Errorf("findAvailablePort() = %d, want a valid TCP port", port)
	}
}

func TestServerPortDefaultsMatchContextInConfigAndStartupPeek(t *testing.T) {
	check := func(name, value string, applicationContainer bool) {
		t.Helper()
		port, err := strconv.Atoi(value)
		if err != nil {
			t.Fatalf("%s port %q is not an integer: %v", name, value, err)
		}
		if applicationContainer {
			if port != 80 {
				t.Errorf("%s port = %d in application container, want 80", name, port)
			}
			return
		}
		if port < 64000 || port > 64999 {
			t.Errorf("%s port = %d outside host default range 64000–64999", name, port)
		}
	}
	for _, applicationContainer := range []bool{true, false} {
		name := "host"
		if applicationContainer {
			name = "application container"
		}
		cfg := getDefaultConfigForContainer(applicationContainer)
		check(name+" generated config", cfg.Server.Port, applicationContainer)
		settings := readStartupSettingsForContainer(filepath.Join(t.TempDir(), "missing-server.yml"), applicationContainer)
		check(name+" early startup peek", settings.Port, applicationContainer)
	}
	blank := &ServerConfig{}
	applyDefaults(blank)
	check("blank config normalization", blank.Server.Port, paths.IsContainer())
}
