package i18n

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestLocalesFSAndKeyConsistency(t *testing.T) {
	if err := ValidateLocales(); err != nil {
		t.Fatal(err)
	}
	if got := len(SupportedLanguages()); got < 6 {
		t.Fatalf("supported language count = %d, want at least 6", got)
	}
}

func TestRequiredLanguageRegistry(t *testing.T) {
	want := []string{"en", "es", "fr", "ar", "de", "it"}
	got := RequiredLanguages()
	if len(got) != len(want) {
		t.Fatalf("required language count = %d, want %d", len(got), len(want))
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("required languages = %v, want %v", got, want)
		}
	}
}

func TestApplicationTranslationReferencesExist(t *testing.T) {
	root := filepath.Clean(filepath.Join("..", "..", ".."))
	knownKeys := make(map[string]struct{})
	for _, key := range flattenKeys(localeCache["en"].Messages, "") {
		knownKeys[key] = struct{}{}
	}
	patterns := map[string]*regexp.Regexp{
		".html": regexp.MustCompile(`\{\{\s*(?:t|tf|tp)\s+[^}]*?"([a-z][a-z0-9_.]+)"`),
		".go":   regexp.MustCompile(`i18n\.(?:T|TranslateFormat|TranslatePlural)\(\s*[^,]+,\s*"([a-z][a-z0-9_.]+)"|(?:TitleKey|DescriptionKey):\s*"([a-z][a-z0-9_.]+)"`),
		".js":   regexp.MustCompile(`(?:data-i18n|translate|\bt)\s*(?:=|\()\s*["']([a-z][a-z0-9_.]+)["']`),
	}
	for _, sourceRoot := range []string{filepath.Join(root, "src")} {
		err := filepath.WalkDir(sourceRoot, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				if strings.Contains(filepath.ToSlash(path), "/static/vendor/") || entry.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			pattern, supported := patterns[filepath.Ext(path)]
			if !supported {
				return nil
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, match := range pattern.FindAllSubmatch(content, -1) {
				for _, candidate := range match[1:] {
					if len(candidate) == 0 {
						continue
					}
					value := string(candidate)
					if strings.Contains(value, "%") || strings.HasSuffix(value, ".") {
						continue
					}
					if _, exists := knownKeys[value]; !exists {
						t.Errorf("%s references missing English translation key %q", path, value)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("scan translation references under %s: %v", sourceRoot, err)
		}
	}
}

func TestTranslationFallbackAndInterpolation(t *testing.T) {
	if got := T("es", "common.save"); got != "Guardar" {
		t.Fatalf("Spanish save translation = %q", got)
	}
	if got := T("xx", "cli.usage"); got != T("en", "cli.usage") {
		t.Fatalf("unsupported language fallback = %q", got)
	}
	if got := TranslateFormat("en", "cli.update_available", map[string]string{"version": "1.2.3"}); got != "CLI version 1.2.3 is available." {
		t.Fatalf("translated format = %q", got)
	}
	if got := T("es", "missing.dynamic.key"); got == "missing.dynamic.key" || got != T("en", "common.translation_unavailable") {
		t.Fatalf("missing translation exposed its key: %q", got)
	}
}

func TestResolveLanguagePrecedenceAndQuality(t *testing.T) {
	tests := []struct {
		name, query, cookie, accept, want string
	}{
		{name: "query", query: "fr-CA", cookie: "de", accept: "es", want: "fr"},
		{name: "unsupported query falls back to English", query: "ko", cookie: "de", accept: "es", want: "en"},
		{name: "cookie", cookie: "ar", accept: "de", want: "ar"},
		{name: "weighted header", accept: "es;q=0.4, de;q=0.9, fr;q=0.8", want: "de"},
		{name: "default", want: "en"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := ResolveLanguage(test.query, test.cookie, test.accept); got != test.want {
				t.Fatalf("ResolveLanguage() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestResolveLanguageUsesConfiguredDefault(t *testing.T) {
	SetDefaultLanguage("fr")
	t.Cleanup(func() { SetDefaultLanguage("en") })
	if got := ResolveLanguage("", "", "xx,yy;q=0.8"); got != "fr" {
		t.Fatalf("ResolveLanguage() with no supported preference = %q, want configured default fr", got)
	}
	SetDefaultLanguage("unsupported")
	if got := ResolveLanguage("", "", ""); got != "en" {
		t.Fatalf("ResolveLanguage() with invalid configured default = %q, want en", got)
	}
}

func TestLanguageDirectionAndPluralCategories(t *testing.T) {
	if got := Direction("ar-EG"); got != "rtl" {
		t.Fatalf("Arabic direction = %q, want rtl", got)
	}
	if got := pluralCategory("ar", 8); got != "few" {
		t.Fatalf("Arabic plural category for 8 = %q, want few", got)
	}
	if got := pluralCategory("it", 2_000_000); got != "many" {
		t.Fatalf("Italian plural category = %q, want many", got)
	}
	if got := pluralCategory("fr", 0); got != "one" {
		t.Fatalf("French plural category for 0 = %q, want one", got)
	}
	if got := pluralCategory("ar", 102); got != "other" {
		t.Fatalf("Arabic plural category for 102 = %q, want other", got)
	}
}

func TestTranslatePluralNumberUsesDecimalCLDRCategories(t *testing.T) {
	if got := TranslatePluralNumber("en", "plurals.size.kilobytes", 1.5, "1.5"); got != "1.5 kilobytes" {
		t.Fatalf("English decimal plural = %q, want 1.5 kilobytes", got)
	}
	if got := TranslatePluralNumber("fr", "plurals.size.kilobytes", 1, "1"); got != "1 kilooctet" {
		t.Fatalf("French singular plural = %q, want 1 kilooctet", got)
	}
	if got := TranslatePluralNumber("ar", "plurals.duration.seconds", 3, "٣"); got != "٣ ثوانٍ" {
		t.Fatalf("Arabic few plural = %q, want localized few form", got)
	}
}

func TestTranslatePluralFormatsLocalizedCount(t *testing.T) {
	if got := TranslatePlural("en", "plurals.duration.seconds", 2); got != "2 seconds" {
		t.Fatalf("English plural = %q, want 2 seconds", got)
	}
	if got := TranslatePlural("ar", "plurals.duration.seconds", 2); got != "٢ ثانيتان" {
		t.Fatalf("Arabic plural = %q, want localized dual form", got)
	}
}

func TestLocaleFormatting(t *testing.T) {
	value := time.Date(2024, time.December, 31, 14, 30, 0, 0, time.UTC)
	if got := FormatDateInZone(value, "en", "UTC"); got != "12/31/2024" {
		t.Fatalf("English date = %q, want 12/31/2024", got)
	}
	if got := FormatTimeInZone(value, "de", "UTC"); got != "31.12.2024 14:30" {
		t.Fatalf("German datetime = %q, want 31.12.2024 14:30", got)
	}
	if got := FormatTimeInZone(value, "ar", "UTC"); got != "٣١/١٢/٢٠٢٤ ٢:٣٠ م" {
		t.Fatalf("Arabic datetime = %q, want Arabic localized datetime", got)
	}
	if got := FormatNumber(1234.56, "de"); !strings.Contains(got, "1.234,56") {
		t.Fatalf("German number = %q, want locale separators", got)
	}
	if got := FormatPercent(0.455, "en"); !strings.Contains(got, "45.5") || !strings.Contains(got, "%") {
		t.Fatalf("English percent = %q, want a localized percentage", got)
	}
	if got, err := FormatCurrency(1234.56, "EUR", "de"); err != nil || !strings.Contains(got, "1.234,56") || !strings.Contains(got, "€") {
		t.Fatalf("German currency = %q, %v; want localized euro amount", got, err)
	}
}

func TestFormatTimeSelectsTorOrServerTimezone(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	SetTorHostMatcher(func(host string) bool { return host == "service.onion" })
	t.Cleanup(func() { SetTorHostMatcher(nil) })
	value := time.Date(2024, time.December, 31, 14, 30, 0, 0, time.UTC)
	clearnet := httptest.NewRequest("GET", "https://example.test/", nil)
	tor := httptest.NewRequest("GET", "http://service.onion/", nil)
	spoofed := httptest.NewRequest("GET", "http://unpublished.onion/", nil)
	if got := FormatTime(clearnet, value, "en"); got != "12/31/2024 9:30 AM" {
		t.Fatalf("clearnet datetime = %q, want server-zone time", got)
	}
	if got := FormatTime(tor, value, "en"); got != "12/31/2024 2:30 PM" {
		t.Fatalf("Tor datetime = %q, want UTC time", got)
	}
	if got := FormatTime(spoofed, value, "en"); got != "12/31/2024 9:30 AM" {
		t.Fatalf("unpublished onion datetime = %q, want server-zone time", got)
	}
}

func TestFormatTimeInExplicitIANATimezone(t *testing.T) {
	value := time.Date(2024, time.July, 1, 12, 0, 0, 0, time.UTC)
	if got := FormatTimeInZone(value, "en", "Asia/Tokyo"); got != "07/01/2024 9:00 PM" {
		t.Fatalf("Tokyo datetime = %q, want explicit-zone time", got)
	}
}
