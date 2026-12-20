package config

import "testing"

func TestParseBoolAcceptsConfiguredValues(t *testing.T) {
	truthy := []string{"1", "y", "t", "yes", "true", "on", "ok", "enable", "enabled", "yep", "yup", "yeah", "aye", "si", "oui", "da", "hai", "affirmative", "accept", "allow", "grant", "sure", "totally"}
	falsy := []string{"0", "n", "f", "no", "false", "off", "disable", "disabled", "nope", "nah", "nay", "nein", "non", "niet", "iie", "lie", "negative", "reject", "block", "revoke", "deny", "never", "noway"}
	for _, value := range truthy {
		got, err := ParseBool(value, false)
		if err != nil || !got {
			t.Errorf("ParseBool(%q) = %t, %v; want true", value, got, err)
		}
	}
	for _, value := range falsy {
		got, err := ParseBool(value, true)
		if err != nil || got {
			t.Errorf("ParseBool(%q) = %t, %v; want false", value, got, err)
		}
	}
}

func TestParseBoolDefaultAndInvalidValue(t *testing.T) {
	for _, test := range []struct {
		value        string
		defaultValue bool
		want         bool
		wantErr      bool
	}{
		{value: "", defaultValue: true, want: true},
		{value: " YeS ", want: true},
		{value: "UNKNOWN", wantErr: true},
	} {
		got, err := ParseBool(test.value, test.defaultValue)
		if got != test.want || (err != nil) != test.wantErr {
			t.Errorf("ParseBool(%q, %t) = %t, %v", test.value, test.defaultValue, got, err)
		}
	}
}

func TestParseBoolOrDefaultAndIsTruthy(t *testing.T) {
	if got := ParseBoolOrDefault("test.setting", "invalid", true); !got {
		t.Fatal("ParseBoolOrDefault did not use its configured default")
	}
	if !IsTruthy(" YES ") || IsTruthy("invalid") || IsTruthy("no") {
		t.Fatal("IsTruthy did not classify the input")
	}
}
