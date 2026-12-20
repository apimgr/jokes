package auditlog

import "testing"

func TestParsePositiveInt(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
		valid bool
	}{
		{value: "12", want: 12, valid: true},
		{value: "0"},
		{value: "-1"},
		{value: "invalid"},
	} {
		got, err := parsePositiveInt(tc.value)
		if tc.valid {
			if err != nil || got != tc.want {
				t.Errorf("parsePositiveInt(%q) = %d, %v; want %d, nil", tc.value, got, err, tc.want)
			}
			continue
		}
		if err == nil || got != 0 {
			t.Errorf("parsePositiveInt(%q) = %d, %v; want 0 and an error", tc.value, got, err)
		}
	}
}
