package format

import (
	"strings"
	"testing"
	"time"
)

func TestDurationHumanForms(t *testing.T) {
	for _, test := range []struct {
		value time.Duration
		want  string
	}{
		{value: 0, want: "0 seconds"},
		{value: 59 * time.Second, want: "59 seconds"},
		{value: time.Minute, want: "1 minute"},
		{value: 2*time.Minute + 5*time.Second, want: "2 minutes 5 seconds"},
		{value: 2*time.Hour + 30*time.Minute, want: "2 hours 30 minutes"},
		{value: 3*24*time.Hour + 4*time.Hour, want: "3 days 4 hours"},
		{value: -time.Second, want: "0 seconds"},
	} {
		if got := Duration(test.value, "en"); got != test.want {
			t.Errorf("Duration(%s) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestSizeHumanForms(t *testing.T) {
	for _, test := range []struct {
		value int64
		want  string
	}{
		{value: -1, want: "0 bytes"},
		{value: 1, want: "1 byte"},
		{value: 512, want: "512 bytes"},
		{value: 1024, want: "1 kilobyte"},
		{value: 1536, want: "1.5 kilobytes"},
		{value: 5 * 1024 * 1024, want: "5 megabytes"},
		{value: 1024 * 1024 * 1024 * 1024, want: "1 terabyte"},
	} {
		if got := Size(test.value, "en"); got != test.want {
			t.Errorf("Size(%d) = %q, want %q", test.value, got, test.want)
		}
	}
}

func TestCountUsesLocaleGrouping(t *testing.T) {
	if got := Count(1234567, "de"); got != "1.234.567" {
		t.Fatalf("Count(1234567, de) = %q, want 1.234.567", got)
	}
}

func TestUnitsUseLocalizedCatalogs(t *testing.T) {
	if got := Duration(2*time.Second, "fr"); got != "2 secondes" {
		t.Fatalf("Duration(2s, fr) = %q, want localized seconds", got)
	}
	if got := Size(1024, "fr"); got != "1 kilooctet" {
		t.Fatalf("Size(1024, fr) = %q, want localized kilobyte", got)
	}
}

func TestDurationAndSizeUnitsCoverEveryRequiredLocale(t *testing.T) {
	for _, test := range []struct {
		language string
		second   string
		plural   string
		byteUnit string
		kiloUnit string
		count    string
	}{
		{language: "en", second: "second", plural: "2 seconds", byteUnit: "byte", kiloUnit: "kilobyte", count: "1,234"},
		{language: "es", second: "segundo", plural: "2 segundos", byteUnit: "byte", kiloUnit: "kilobyte", count: "1.234"},
		{language: "fr", second: "seconde", plural: "2 secondes", byteUnit: "octet", kiloUnit: "kilooctet", count: "1\u202f234"},
		{language: "ar", second: "ثانية", plural: "٢ ثانيتان", byteUnit: "بايت", kiloUnit: "كيلوبايت", count: "١٬٢٣٤"},
		{language: "de", second: "Sekunde", plural: "2 Sekunden", byteUnit: "Byte", kiloUnit: "Kilobyte", count: "1.234"},
		{language: "it", second: "secondo", plural: "2 secondi", byteUnit: "byte", kiloUnit: "kilobyte", count: "1.234"},
	} {
		t.Run(test.language, func(t *testing.T) {
			if got := Duration(time.Second, test.language); !strings.Contains(got, test.second) {
				t.Errorf("Duration(1s, %s) = %q, missing localized unit %q", test.language, got, test.second)
			}
			if got := Duration(2*time.Second, test.language); got != test.plural {
				t.Errorf("Duration(2s, %s) = %q, want %q", test.language, got, test.plural)
			}
			if got := Size(1, test.language); !strings.Contains(got, test.byteUnit) {
				t.Errorf("Size(1, %s) = %q, missing localized unit %q", test.language, got, test.byteUnit)
			}
			if got := Size(1536, test.language); !strings.Contains(got, test.kiloUnit) {
				t.Errorf("Size(1536, %s) = %q, missing localized unit %q", test.language, got, test.kiloUnit)
			}
			if got := Count(1234, test.language); got != test.count {
				t.Errorf("Count(1234, %s) = %q, want %q", test.language, got, test.count)
			}
		})
	}
}
