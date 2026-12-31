package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
)

func TestAppResetBuildValuesMatchSpecifications(t *testing.T) {
	specData, err := os.ReadFile(filepath.Join("..", "..", "SPEC.md"))
	if err != nil {
		t.Fatal(err)
	}
	reset, cutoff, setBy, found := readAppResetSpec(string(specData))
	if !found || reset != AppReset || setBy != "specification" {
		t.Fatalf("SPEC.md reset override = %t, %q, %q, found=%t; build values = %t, %q", reset, cutoff, setBy, found, AppReset, AppResetCutoff)
	}
	if cutoff != AppResetCutoff {
		t.Fatalf("SPEC.md reset cutoff = %q, build cutoff = %q", cutoff, AppResetCutoff)
	}
	cutoffTime, err := time.Parse("200601021504", AppResetCutoff)
	if err != nil || cutoffTime.After(time.Now().UTC()) {
		t.Fatalf("reset cutoff %q is malformed or in the future", AppResetCutoff)
	}
	if config.CurrentTemplateVersion != AppResetCutoff {
		t.Fatalf("recorded template version = %q, want effective reset version %q", config.CurrentTemplateVersion, AppResetCutoff)
	}
	if !strings.HasPrefix(string(specData), "## App reset\n") {
		t.Fatal("SPEC.md does not start with its required App reset heading")
	}
}

func readAppResetSpec(value string) (bool, string, string, bool) {
	var reset, cutoff, setBy string
	active := false
	for _, line := range strings.Split(value, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			active = trimmed == "## App reset"
			continue
		}
		if !active || strings.HasPrefix(trimmed, "<!--") || strings.HasPrefix(trimmed, "```") {
			continue
		}
		key, raw, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "app_reset":
			reset = strings.TrimSpace(raw)
		case "reset_cutoff":
			cutoff = strings.TrimSpace(raw)
		case "set_by":
			setBy = strings.TrimSpace(raw)
		}
	}
	parsed, err := config.ParseBool(reset, false)
	return parsed, cutoff, setBy, err == nil && reset != ""
}
