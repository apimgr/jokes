package app

import (
	"bytes"
	"log"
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
	reset, cutoff, floor, setBy, found := readAppResetSpec(string(specData))
	if !found || reset != AppReset || setBy != "specification" {
		t.Fatalf("SPEC.md reset override = %t, %q, %q, %q, found=%t; build values = %t, %q, %q", reset, cutoff, floor, setBy, found, AppReset, AppResetCutoff, AppResetFloor)
	}
	if cutoff != AppResetCutoff {
		t.Fatalf("SPEC.md reset cutoff = %q, build cutoff = %q", cutoff, AppResetCutoff)
	}
	cutoffTime, err := time.Parse("200601021504", AppResetCutoff)
	if err != nil {
		t.Fatalf("reset cutoff %q is malformed", AppResetCutoff)
	}
	if floor != AppResetFloor {
		t.Fatalf("SPEC.md reset floor = %q, build floor = %q", floor, AppResetFloor)
	}
	if floor != "" {
		if _, err := time.Parse("200601021504", floor); err != nil {
			t.Fatalf("reset floor %q is malformed", floor)
		}
	}
	aiData, err := os.ReadFile(filepath.Join("..", "..", "AI.md"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := specificationTitleVersion(string(aiData)), config.CurrentSpecVersion; got != want {
		t.Fatalf("build specification version = %q, want AI.md title version %q", want, got)
	}
	if !strings.HasPrefix(string(specData), "## App reset\n") {
		t.Fatal("SPEC.md does not start with its required App reset heading")
	}
	if cutoffTime.After(time.Now().UTC()) {
		if effectiveSpecVersion() != config.CurrentSpecVersion {
			t.Fatalf("future reset cutoff changed effective version to %q", effectiveSpecVersion())
		}
	} else {
		want := config.CurrentSpecVersion
		if cutoff > want {
			want = cutoff
		}
		if floor > want {
			want = floor
		}
		if effectiveSpecVersion() != want {
			t.Fatalf("effective recorded version = %q, want %q", effectiveSpecVersion(), want)
		}
	}
}

func specificationTitleVersion(value string) string {
	for _, line := range strings.Split(value, "\n") {
		if !strings.HasPrefix(line, "# {PROJECT_NAME} GO API Specification - ") {
			continue
		}
		version := strings.TrimPrefix(line, "# {PROJECT_NAME} GO API Specification - ")
		if separator := strings.LastIndex(version, "."); separator >= 0 {
			return version[separator+1:]
		}
	}
	return ""
}

func readAppResetSpec(value string) (bool, string, string, string, bool) {
	var reset, cutoff, floor, setBy string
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
		case "reset_floor":
			floor = strings.TrimSpace(raw)
		case "set_by":
			setBy = strings.TrimSpace(raw)
		}
	}
	parsed, err := config.ParseBool(reset, false)
	return parsed, cutoff, floor, setBy, err == nil && reset != ""
}

func TestAppResetSymlinkPathsPreserveUnrelatedAndCurrentDatabase(t *testing.T) {
	root := filepath.Join(t.TempDir(), "apimgr", "jokes")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	configTarget := filepath.Join(t.TempDir(), "config-target")
	dataTarget := filepath.Join(t.TempDir(), "data-target")
	for _, directory := range []string{configTarget, dataTarget} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(root, "config")
	dataPath := filepath.Join(root, "data")
	if err := os.Symlink(configTarget, configPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dataTarget, dataPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configPath)
	t.Setenv("DATA_DIR", dataPath)
	t.Setenv("DATABASE_DIR", filepath.Join(dataPath, "db"))
	t.Setenv("CACHE_DIR", filepath.Join(dataPath, "cache"))
	t.Setenv("LOG_DIR", filepath.Join(dataPath, "logs"))
	t.Setenv("BACKUP_DIR", filepath.Join(dataPath, "backup"))

	for _, directory := range []string{
		filepath.Join(configTarget, "server.d"),
		filepath.Join(dataTarget, "security"),
		filepath.Join(dataTarget, "db"),
	} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(configTarget, "server.yml"):                 "server:\n  port: 64000\n",
		filepath.Join(configTarget, "secrets.yml"):                "server:\n  operator_token: example\n",
		filepath.Join(configTarget, "instance.lock"):              "",
		filepath.Join(configTarget, "unrelated-config.txt"):       "keep me\n",
		filepath.Join(configTarget, "server.d", "10-old.yml"):     "server:\n  port: 64001\n",
		filepath.Join(dataTarget, "unrelated-data.txt"):           "keep me\n",
		filepath.Join(dataTarget, "security", "old-key-data.bin"): "remove me\n",
		filepath.Join(dataTarget, "db", "server.db"):              "preserve current database\n",
		filepath.Join(dataTarget, "db", "server.db-wal"):          "preserve current journal\n",
		filepath.Join(dataTarget, "db", "server.db-journal"):      "preserve current journal\n",
		filepath.Join(dataTarget, "db", "unrelated-database.txt"): "remove from normal app database directory\n",
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var warnings bytes.Buffer
	previousWriter := log.Writer()
	log.SetOutput(&warnings)
	defer log.SetOutput(previousWriter)
	if err := wipeResetDirectories(false, filepath.Join(dataPath, "db", "server.db")); err != nil {
		t.Fatalf("wipe reset directories: %v", err)
	}

	for _, path := range []string{
		filepath.Join(configTarget, "server.yml"),
		filepath.Join(configTarget, "secrets.yml"),
		filepath.Join(configTarget, "instance.lock"),
		filepath.Join(configTarget, "unrelated-config.txt"),
		filepath.Join(dataTarget, "unrelated-data.txt"),
		filepath.Join(dataTarget, "db", "server.db"),
		filepath.Join(dataTarget, "db", "server.db-wal"),
		filepath.Join(dataTarget, "db", "server.db-journal"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected path to remain: %s: %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(configTarget, "server.d"),
		filepath.Join(dataTarget, "security"),
		filepath.Join(dataTarget, "db", "unrelated-database.txt"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected path to be removed: %s, err=%v", path, err)
		}
	}
	if strings.Count(warnings.String(), "WARN app reset left paths untouched:") != 1 {
		t.Errorf("reset warning count = %d, want one; output: %s", strings.Count(warnings.String(), "WARN app reset left paths untouched:"), warnings.String())
	}
	for _, path := range []string{filepath.Join(configTarget, "unrelated-config.txt"), filepath.Join(dataTarget, "unrelated-data.txt")} {
		if !strings.Contains(warnings.String(), path) {
			t.Errorf("reset warning does not name preserved path %s: %s", path, warnings.String())
		}
	}
}
