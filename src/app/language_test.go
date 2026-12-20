package app

import (
	"strings"
	"testing"
	"time"
)

func TestResolveServerLanguagePrecedenceAndFallback(t *testing.T) {
	tests := []struct {
		name       string
		flag       string
		config     string
		lcAll      string
		lcMessages string
		lang       string
		want       string
	}{
		{name: "flag overrides config and environment", flag: "fr", config: "de", lcAll: "it", want: "fr"},
		{name: "config overrides environment", config: "de", lcAll: "it", want: "de"},
		{name: "LC_ALL precedes LC_MESSAGES", lcAll: "it_IT.UTF-8", lcMessages: "fr", lang: "de", want: "it"},
		{name: "LC_MESSAGES precedes LANG", lcMessages: "fr_FR.UTF-8", lang: "de", want: "fr"},
		{name: "LANG regional locale", lang: "es_MX.UTF-8", want: "es"},
		{name: "auto falls through", flag: "auto", config: "auto", lang: "ar_EG.UTF-8", want: "ar"},
		{name: "unsupported falls back to English", flag: "xx", config: "de", want: "en"},
		{name: "default is English", want: "en"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := resolveServerLanguage(test.flag, test.config, test.lcAll, test.lcMessages, test.lang); got != test.want {
				t.Fatalf("resolveServerLanguage() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServerCLITranslationsFormatValuesAcrossLocales(t *testing.T) {
	previous := activeServerLanguage
	t.Cleanup(func() { activeServerLanguage = previous })
	for _, language := range []string{"en", "es", "fr", "de", "it", "ar"} {
		activeServerLanguage = language
		if got := serverT("service.help.title"); got == "" || strings.Contains(got, "server_cli.") {
			t.Errorf("service help translation for %s = %q", language, got)
		}
		if got := serverTF("status.loaded", map[string]string{"count": "17"}); !strings.Contains(got, "17") || strings.Contains(got, "{count}") {
			t.Errorf("formatted status translation for %s = %q", language, got)
		}
		if got := serverTF("tor.response_close_failed", map[string]string{"error": "closed"}); !strings.Contains(got, "closed") || strings.Contains(got, "{error}") {
			t.Errorf("formatted Tor maintenance translation for %s = %q", language, got)
		}
		if got := serverT("tor.usage_full"); got == "" || strings.Contains(got, "server_cli.") {
			t.Errorf("Tor maintenance usage translation for %s = %q", language, got)
		}
		if got := serverTF("help.shell_title", map[string]string{"binary": "jokes"}); !strings.Contains(got, "jokes") || strings.Contains(got, "{binary}") {
			t.Errorf("formatted shell help translation for %s = %q", language, got)
		}
		if got := serverTF("help.shell_unsupported", map[string]string{"shell": "csh"}); !strings.Contains(got, "csh") || strings.Contains(got, "{shell}") {
			t.Errorf("formatted unsupported shell translation for %s = %q", language, got)
		}
	}
}

func TestFormatServerTimestampUsesLocalizedHumanFormat(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "de"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	t.Setenv("TZ", "UTC")

	got := formatServerTimestamp(time.Date(2024, time.December, 31, 14, 30, 0, 0, time.UTC))
	if got != "31.12.2024 14:30" {
		t.Fatalf("formatServerTimestamp() = %q, want localized German date and time", got)
	}
}
