package units

import (
	"testing"
	"time"
)

func TestParseDurationUsesDocumentedUnits(t *testing.T) {
	tests := []struct {
		value string
		bare  DurationUnit
		want  time.Duration
	}{
		{"5s", "", 5 * time.Second},
		{"2MIN", "", 2 * time.Minute},
		{"3h", "", 3 * time.Hour},
		{"4d", "", 4 * 24 * time.Hour},
		{"2w", "", 14 * 24 * time.Hour},
		{"1mo", "", 30 * 24 * time.Hour},
		{"1MONTH", "", 30 * 24 * time.Hour},
		{"1y", "", 365 * 24 * time.Hour},
		{"7", Day, 7 * 24 * time.Hour},
		{"0", Second, 0},
	}
	for _, test := range tests {
		got, err := ParseDuration(test.value, test.bare)
		if err != nil || got != test.want {
			t.Errorf("ParseDuration(%q, %q) = %s, %v; want %s", test.value, test.bare, got, err, test.want)
		}
	}
}

func TestParseDurationRejectsUnsupportedForms(t *testing.T) {
	for _, value := range []string{"", "1h30m", "1.5h", "-1h", "1second", "1monthx", "9223372036854775807y"} {
		if _, err := ParseDuration(value, ""); err == nil {
			t.Errorf("ParseDuration(%q) succeeded", value)
		}
	}
}

func TestParseSizeUsesDocumentedDecimalUnits(t *testing.T) {
	tests := []struct {
		value string
		bare  SizeUnit
		want  int64
	}{
		{"1B", "", 1},
		{"2K", "", 2000},
		{"3KB", "", 3000},
		{"4M", "", 4_000_000},
		{"5MB", "", 5_000_000},
		{"6G", "", 6_000_000_000},
		{"7GB", "", 7_000_000_000},
		{"8T", "", 8_000_000_000_000},
		{"9TB", "", 9_000_000_000_000},
		{"10", Megabyte, 10_000_000},
		{"0", Megabyte, 0},
	}
	for _, test := range tests {
		got, err := ParseSize(test.value, test.bare)
		if err != nil || got != test.want {
			t.Errorf("ParseSize(%q, %q) = %d, %v; want %d", test.value, test.bare, got, err, test.want)
		}
	}
}

func TestParseSizeRejectsUnsupportedForms(t *testing.T) {
	for _, value := range []string{"", "1.5MB", "-1MB", "1MiB", "9223372036854775807TB", "100"} {
		if _, err := ParseSize(value, ""); err == nil {
			t.Errorf("ParseSize(%q) succeeded", value)
		}
	}
}

func TestLooksLikeSize(t *testing.T) {
	if !LooksLikeSize("-1MB") || !LooksLikeSize("10XB") || LooksLikeSize("weekly") {
		t.Fatal("size syntax classification did not distinguish numeric sizes")
	}
}
