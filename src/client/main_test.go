package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/common/terminal"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
)

func setClientHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", filepath.Join(home, "roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "local"))
	t.Setenv("JOKES_SERVER_PRIMARY", "")
	t.Setenv("JOKES_TOKEN", "")
	t.Setenv("JOKES_OUTPUT_FORMAT", "")
	t.Setenv("JOKES_OUTPUT_COLOR", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("JOKES_DEBUG", "")
	return home
}

func handleClientAutodiscover(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/api/autodiscover" {
		return false
	}
	_, _ = w.Write([]byte(`{"ok":true,"data":{"cli_versions":{},"cli_min_version":""}}`))
	return true
}

func TestClientBinaryDownloadURLUsesVersionedAPIPath(t *testing.T) {
	root, err := url.Parse("https://jokes.example.test/prefix?old=query#fragment")
	if err != nil {
		t.Fatal(err)
	}
	got, err := clientBinaryDownloadURL(root, "v9", "jokes-cli-linux-amd64")
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != "https://jokes.example.test/prefix/api/v9/cli/binaries/jokes-cli-linux-amd64" {
		t.Fatalf("download URL = %q", got.String())
	}
	for _, version := range []string{"", "v", "v1/other", "../v1"} {
		if _, err := clientBinaryDownloadURL(root, version, "jokes-cli-linux-amd64"); err == nil {
			t.Errorf("API version %q was accepted", version)
		}
	}
	if _, err := clientBinaryDownloadURL(root, "v1", "../secret"); err == nil {
		t.Fatal("path-traversing binary filename was accepted")
	}
}

func TestRunFetchesRandomJoke(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/random" {
			t.Errorf("path = %q, want random joke endpoint", r.URL.Path)
		}
		if got := r.Header.Get("User-Agent"); got != "jokes-cli/"+VERSION {
			t.Errorf("User-Agent = %q, want jokes-cli/%s", got, VERSION)
		}
		if got := r.Header.Get("Accept-Language"); got != "es" {
			t.Errorf("Accept-Language = %q, want es", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000007","type":"single","joke":"A safe joke","categories":["general"]}}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	if err := run([]string{"random", "--server", server.URL, "--lang", "es"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v, stderr=%q", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "A safe joke") {
		t.Errorf("output = %q, want joke text", got)
	}
}

func TestRunPrintsServerHealth(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/server/healthz" {
			t.Errorf("path = %q, want server health endpoint", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	if err := run([]string{"health", "--server", server.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("run(health) error = %v, stderr=%q", err, stderr.String())
	}
	if got := strings.TrimSpace(stdout.String()); got != "healthy" {
		t.Fatalf("health output = %q, want healthy", got)
	}
}

func TestRunPrintsTwoPartJoke(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000008","type":"twopart","setup":"Question?","delivery":"Answer.","categories":["general"]}}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	if err := run([]string{"random", "--server", server.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v, stderr=%q", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "Question?\nAnswer.") {
		t.Errorf("output = %q, want setup and delivery", got)
	}
}

func TestRunFormatsCanonicalAPIError(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"ok":false,"error":"NOT_FOUND","message":"resource not found"}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	err := run([]string{"random", "--server", server.URL}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "requested joke was not found") {
		t.Fatalf("run() error = %v, want canonical API message", err)
	}
}

func TestRunRejectsInsecureRemoteServer(t *testing.T) {
	setClientHome(t)
	var stdout, stderr strings.Builder
	err := run([]string{"random", "--server", "http://example.com"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "must use HTTPS") {
		t.Errorf("run() error = %v, want HTTPS validation error", err)
	}
}

func TestResolveServerEnvironmentOverride(t *testing.T) {
	t.Setenv("JOKES_SERVER_PRIMARY", "https://api.example.test")
	if got := resolveServer(); got != "https://api.example.test" {
		t.Errorf("resolveServer() = %q, want environment URL", got)
	}
}

func TestRunRequiresServerWhenNoOfficialSiteIsConfigured(t *testing.T) {
	setClientHome(t)
	t.Setenv("JOKES_SERVER_PRIMARY", "")
	previous := OfficialSite
	OfficialSite = ""
	t.Cleanup(func() { OfficialSite = previous })
	var stdout, stderr strings.Builder
	err := run([]string{"random"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "server.primary") || !strings.Contains(err.Error(), "--server") {
		t.Fatalf("run() error = %v, want a missing server URL error", err)
	}
}

func TestSplitClientArgsAllowsFlagsAfterCommand(t *testing.T) {
	command, positional, flags := splitClientArgs([]string{"search", "go", "jokes", "--limit", "8", "--page=2"})
	if command != "search" || strings.Join(positional, " ") != "go jokes" {
		t.Fatalf("splitClientArgs() command=%q positional=%v", command, positional)
	}
	if strings.Join(flags, " ") != "--limit 8 --page=2" {
		t.Fatalf("splitClientArgs() flags=%v", flags)
	}
}

func TestSplitClientArgsPreservesExplicitBooleanValues(t *testing.T) {
	command, positional, flags := splitClientArgs([]string{"--debug", "no", "list"})
	if command != "list" || len(positional) != 0 {
		t.Fatalf("splitClientArgs() command=%q positional=%v", command, positional)
	}
	if got, want := strings.Join(flags, " "), "--debug=no"; got != want {
		t.Fatalf("splitClientArgs() flags = %q, want %q", got, want)
	}
}

func TestVerboseIsNotACommandLineFlag(t *testing.T) {
	err := run([]string{"--verbose", "health"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -verbose") {
		t.Fatalf("run(--verbose health) error = %v, want undefined-flag error", err)
	}
}

func TestParseCLITruth(t *testing.T) {
	for _, value := range []string{"true", "yes", "on", "1", "enable", "enabled"} {
		got, err := parseCLITruth(value)
		if err != nil || !got {
			t.Errorf("parseCLITruth(%q) = %v, %v; want true", value, got, err)
		}
	}
	for _, value := range []string{"false", "no", "off", "0", "disable", "disabled", "none"} {
		got, err := parseCLITruth(value)
		if err != nil || got {
			t.Errorf("parseCLITruth(%q) = %v, %v; want false", value, got, err)
		}
	}
	if _, err := parseCLITruth("maybe"); err == nil {
		t.Fatal("parseCLITruth(maybe) unexpectedly succeeded")
	}
}

func TestShouldAutoInstallClientUpdateRequiresNonInteractiveConsent(t *testing.T) {
	for _, test := range []struct {
		name                string
		enabled, available  bool
		stdinTTY, stdoutTTY bool
		want                bool
	}{
		{name: "automatic non-interactive", enabled: true, available: true, want: true},
		{name: "interactive prompts", enabled: true, available: true, stdinTTY: true, stdoutTTY: true},
		{name: "no available update", enabled: true, available: false, want: false},
		{name: "automatic updates disabled", enabled: false, available: true, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldAutoInstallClientUpdate(test.enabled, test.available, test.stdinTTY, test.stdoutTTY); got != test.want {
				t.Fatalf("shouldAutoInstallClientUpdate() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestMinimumClientVersionBlocksNonInteractiveAndQuietRuns(t *testing.T) {
	for _, test := range []struct {
		name                         string
		required, interactive, quiet bool
		want                         bool
	}{
		{name: "non-interactive forced update", required: true, want: true},
		{name: "quiet forced update", required: true, interactive: true, quiet: true, want: true},
		{name: "interactive can prompt", required: true, interactive: true, want: false},
		{name: "no minimum configured", interactive: true, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldBlockForMinimumVersion(test.required, test.interactive, test.quiet); got != test.want {
				t.Fatalf("shouldBlockForMinimumVersion() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestPrintJokesOutputFormats(t *testing.T) {
	jokes := []joke{{ID: "id-1", Type: "single", Joke: "A joke", Categories: []string{"general"}}}
	for _, tt := range []struct{ format, contains string }{
		{"plain", "A joke"}, {"table", "A joke"},
	} {
		t.Run(tt.format, func(t *testing.T) {
			var output strings.Builder
			if err := printJokes(&output, jokes, tt.format); err != nil {
				t.Fatalf("printJokes() error = %v", err)
			}
			if !strings.Contains(output.String(), tt.contains) {
				t.Fatalf("output = %q, want %q", output.String(), tt.contains)
			}
		})
	}
}

func TestPrintShellIntegration(t *testing.T) {
	var output, stderr strings.Builder
	if err := printShellIntegration(&output, &stderr, "init", "bash", "jokes-cli"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "jokes-cli --shell completions bash") {
		t.Fatalf("init = %q", output.String())
	}
	output.Reset()
	if err := printShellIntegration(&output, &stderr, "completions", "fish", "jokes-cli"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "complete -c jokes-cli") {
		t.Fatalf("fish completion = %q", output.String())
	}
	if !strings.Contains(output.String(), "-l help") || !strings.Contains(output.String(), "-l version") {
		t.Fatalf("fish completion omits help or version flags: %q", output.String())
	}
	if !strings.Contains(output.String(), "health random search get list categories count") {
		t.Fatalf("fish completion omits supported commands: %q", output.String())
	}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		output.Reset()
		if err := printShellIntegration(&output, &stderr, "completions", shell, "jokes-cli"); err != nil {
			t.Fatalf("%s completions: %v", shell, err)
		}
		if !strings.Contains(output.String(), "health") {
			t.Errorf("%s completion omits health: %q", shell, output.String())
		}
	}
	output.Reset()
	if err := printShellIntegration(&output, &stderr, "init", "sh", "jokes-cli"); err != nil {
		t.Fatalf("sh init: %v", err)
	}
	if !strings.Contains(output.String(), "nothing to load") {
		t.Fatalf("sh init is not a harmless no-op: %q", output.String())
	}
	if err := printShellIntegration(&output, &stderr, "completions", "sh", "jokes-cli"); clientExitCode(err) != 2 {
		t.Fatalf("sh completion error = %v, exit code %d; want usage error 2", err, clientExitCode(err))
	}
}

func TestShellIntegrationFlagHelp(t *testing.T) {
	var output, stderr strings.Builder
	if err := run([]string{"--shell", "--help"}, &output, &stderr); err != nil {
		t.Fatalf("run(--shell --help) error = %v", err)
	}
	if !strings.Contains(output.String(), "Shell integration for") || !strings.Contains(output.String(), "--shell completions") {
		t.Fatalf("shell help output = %q", output.String())
	}
}

func TestHelpUsesLanguageFlagForHeadingsAndFlagDescriptions(t *testing.T) {
	setClientHome(t)
	var stdout, stderr strings.Builder
	if err := run([]string{"--lang=es", "--help"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(--lang=es --help) error = %v", err)
	}
	for _, expected := range []string{"Idiomas:", "Idioma de la salida CLI"} {
		if !strings.Contains(stderr.String(), expected) {
			t.Errorf("help output lacks %q: %s", expected, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "Languages:") || strings.Contains(stderr.String(), "Language for CLI output") {
		t.Errorf("help output contains untranslated English labels: %s", stderr.String())
	}
}

func TestShellIntegrationHelpAndCompletionDescriptionsAreLocalized(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "es"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })

	var output, stderr strings.Builder
	if err := printShellIntegration(&output, &stderr, "help", "bash", "jokes-cli"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Integración de shell") || strings.Contains(output.String(), "Shell integration for") {
		t.Fatalf("Spanish shell help = %q", output.String())
	}

	output.Reset()
	if err := printShellIntegration(&output, &stderr, "completions", "zsh", "jokes-cli"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "URL base de la API Jokes") || strings.Contains(output.String(), "Server URL") {
		t.Fatalf("Spanish zsh completions = %q", output.String())
	}
}

func TestTermDumbNoCommandRequiresConfigurationWithoutLaunchingTUI(t *testing.T) {
	setClientHome(t)
	t.Setenv("TERM", "dumb")
	var stdout, stderr strings.Builder
	err := run(nil, &stdout, &stderr)
	if err == nil || clientExitCode(err) != 2 || !strings.Contains(err.Error(), "server.primary") {
		t.Fatalf("run() error = %v, want usage error naming server.primary", err)
	}
	if strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("TERM=dumb no-terminal path unexpectedly printed help: %q", stderr.String())
	}
}

func TestCLIConfigProfileResolutionAndPrivatePermissions(t *testing.T) {
	home := setClientHome(t)
	if err := ensureClientDirs(); err != nil {
		t.Fatalf("ensureClientDirs() error = %v", err)
	}
	path, err := resolveClientConfigPath("staging")
	if err != nil {
		t.Fatalf("resolveClientConfigPath() error = %v", err)
	}
	want := filepath.Join(home, ".config", "apimgr", "jokes", "staging.yml")
	if runtime.GOOS == "windows" {
		want = filepath.Join(home, "roaming", "apimgr", "jokes", "staging.yml")
	}
	if path != want {
		t.Fatalf("config path = %q, want %q", path, want)
	}
	cfg, err := loadClientConfig(path)
	if err != nil {
		t.Fatalf("loadClientConfig() error = %v", err)
	}
	cfg.Server.Primary = "https://staging.example.test"
	cfg.Auth.Token = "owner_test_token"
	if err := saveClientConfig(path, cfg); err != nil {
		t.Fatalf("saveClientConfig() error = %v", err)
	}
	loaded, err := loadClientConfig(path)
	if err != nil {
		t.Fatalf("reload client config: %v", err)
	}
	if loaded.Server.Primary != cfg.Server.Primary || loaded.Auth.Token != cfg.Auth.Token {
		t.Fatalf("reloaded config server=%q token=%q, want server and token persisted", loaded.Server.Primary, loaded.Auth.Token)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("config permissions = %04o, want 0600", got)
		}
	}
}

func TestCLIConfigDoesNotExposeUpdateChannel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	if err := os.WriteFile(path, []byte("update:\n  channel: beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientConfig(path); err == nil {
		t.Fatal("loadClientConfig() accepted a CLI-side update channel")
	}
}

func TestValidAPIVersion(t *testing.T) {
	for _, version := range []string{"v1", "api2", "V2"} {
		if !validAPIVersion(version) {
			t.Errorf("validAPIVersion(%q) = false", version)
		}
	}
	for _, version := range []string{"", "../v1", "v1?x=1", "v 1"} {
		if validAPIVersion(version) {
			t.Errorf("validAPIVersion(%q) = true", version)
		}
	}
}

func TestRunUsesConfiguredServerAndBearerToken(t *testing.T) {
	home := setClientHome(t)
	if err := ensureClientDirs(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(home, ".config", "apimgr", "jokes", "cli.yml")
	cfg := defaultClientConfig()
	cfg.Server.Primary = "https://configured.example.test"
	cfg.Auth.Token = "owner_test_token"
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.Header.Get("Authorization") != "Bearer owner_test_token" {
			t.Errorf("Authorization = %q, want configured token", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000007","type":"single","joke":"Configured joke"}}`))
	}))
	defer server.Close()
	cfg.Server.Primary = server.URL
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"random"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Configured joke") {
		t.Fatalf("output = %q", stdout.String())
	}
}

func TestRunSearchCommandBuildsVersionedRequest(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/search" || r.URL.Query().Get("q") != "go jokes" || r.URL.Query().Get("limit") != "8" || r.URL.Query().Get("page") != "2" {
			t.Errorf("search request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"jokes":[{"id":"id-1","type":"single","joke":"Search result"}],"meta":{"total_matching":1}}}`))
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"search", "go", "jokes", "--server", server.URL, "--limit", "8", "--page", "2"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(search) error = %v, stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Search result") {
		t.Fatalf("output = %q", stdout.String())
	}
}

func TestRunGetCommandUsesJokeID(t *testing.T) {
	setClientHome(t)
	const id = "00000000-0000-4000-8000-000000000007"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/"+id {
			t.Errorf("path = %q, want joke ID route", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000007","type":"single","joke":"Fetched by ID"}}`))
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"get", id, "--server", server.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("run(get) error = %v", err)
	}
	if !strings.Contains(stdout.String(), "Fetched by ID") {
		t.Fatalf("output = %q", stdout.String())
	}
}

func TestRunGetEscapesUserSuppliedIDAsOnePathSegment(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if got, want := r.URL.EscapedPath(), "/api/v1/jokes/a%2Fb%3Fx%23y"; got != want {
			t.Errorf("escaped path = %q, want %q", got, want)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"id-1","type":"single","joke":"Fetched"}}`))
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"get", "a/b?x#y", "--server", server.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("run(get) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestDoWithRetryRetriesServerErrors(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ready"))
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := doWithRetry(request.Context(), server.Client(), request, 2, 0)
	if err != nil {
		t.Fatalf("doWithRetry() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
}

func TestVersionFlagUsesReleaseVersion(t *testing.T) {
	previous := Version
	Version = ""
	t.Cleanup(func() { Version = previous })
	var stdout, stderr strings.Builder
	if err := run([]string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(--version) error = %v, stderr=%q", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, VERSION) || !strings.Contains(got, "OS/Arch:") {
		t.Errorf("version output = %q, want version and build metadata", got)
	}
}

func TestClientColorOutputPreservesMachineReadableFormats(t *testing.T) {
	if clientColorEnabled(&strings.Builder{}, "yes", "json") {
		t.Fatal("JSON output must not contain terminal color codes")
	}
	if clientColorEnabled(&strings.Builder{}, "yes", "plain") {
		t.Fatal("a non-terminal output stream must not receive ANSI color codes")
	}
	var output strings.Builder
	writer := ansiClientWriter{target: &output, color: "13"}
	if _, err := writer.Write([]byte("joke\n")); err != nil {
		t.Fatalf("write colored output: %v", err)
	}
	if got, want := output.String(), "\x1b[38;5;13mjoke\n\x1b[0m"; got != want {
		t.Fatalf("ANSI output = %q, want %q", got, want)
	}
}

func TestClientColorPrecedence(t *testing.T) {
	for _, test := range []struct {
		name       string
		cliMode    string
		cliSet     bool
		configMode string
		envMode    string
		noColor    string
		want       string
	}{
		{name: "CLI wins", cliMode: "yes", cliSet: true, configMode: "no", envMode: "no", noColor: "1", want: "yes"},
		{name: "project environment wins over config", configMode: "no", envMode: "yes", noColor: "1", want: "yes"},
		{name: "config wins over NO_COLOR", configMode: "yes", noColor: "1", want: "yes"},
		{name: "nonempty NO_COLOR disables automatic color", noColor: "1", want: "no"},
		{name: "empty NO_COLOR leaves auto detection", noColor: "", want: "auto"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := resolveClientColor(test.cliMode, test.cliSet, test.configMode, test.envMode, test.noColor); got != test.want {
				t.Fatalf("resolved color = %q, want %q", got, test.want)
			}
		})
	}
}

func TestTUIModelResizesAndNavigates(t *testing.T) {
	model := tuiModel{items: tuiMenuItems, width: 80, height: 24}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	model = updated.(tuiModel)
	if model.width != 40 || model.height != 10 || model.sizeMode != terminal.SizeModeMinimal {
		t.Fatalf("terminal size = %dx%d, want 40x10", model.width, model.height)
	}
	if view := model.View(); !strings.Contains(view, "Random joke") {
		t.Fatalf("small terminal view omits the selected menu item: %q", view)
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	model = updated.(tuiModel)
	if model.selected != 1 {
		t.Fatalf("selected item = %d, want 1 after j", model.selected)
	}
}

func TestFetchTUIContentSupportsGetAndCount(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jokes/count" {
			_, _ = w.Write([]byte(`{"ok":true,"data":{"count":5160}}`))
			return
		}
		if r.URL.EscapedPath() == "/api/v1/jokes/a%2Fb%3Fx%23y" {
			_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"joke-1","type":"single","joke":"Fetched by ID"}}`))
			return
		}
		t.Errorf("unexpected TUI route: %s", r.URL.String())
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL

	got, err := fetchTUIContent(cfg, "get", "a/b?x#y")
	if err != nil || !strings.Contains(got, "Fetched by ID") {
		t.Fatalf("fetchTUIContent(get) = %q, %v", got, err)
	}
	got, err = fetchTUIContent(cfg, "count", "")
	if err != nil || !strings.Contains(got, "5160") {
		t.Fatalf("fetchTUIContent(count) = %q, %v", got, err)
	}
}

func TestForcedGUIModeDoesNotFallBackToTUI(t *testing.T) {
	home := setClientHome(t)
	previousSite := OfficialSite
	OfficialSite = ""
	t.Cleanup(func() { OfficialSite = previousSite })
	configPath := filepath.Join(home, ".config", "apimgr", "jokes", "gui.yml")
	cfg := defaultClientConfig()
	cfg.Display.Mode = "gui"
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save GUI config: %v", err)
	}
	var stdout, stderr strings.Builder
	err := run([]string{"--config", configPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "GUI mode is unavailable") {
		t.Fatalf("run() error = %v, want unavailable GUI mode", err)
	}
}

func TestTUISetupPersistsConfiguredServer(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/autodiscover" {
			t.Errorf("setup probe path = %q, want /api/autodiscover", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"Jokes","version":"1.0.0"}}`))
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cli.yml")
	cfg := defaultClientConfig()
	input := textinput.New()
	input.SetValue(server.URL)
	model := tuiModel{config: cfg, configPath: configPath, items: tuiMenuItems, setup: true, input: input, setupSave: true}
	var cmd tea.Cmd
	for i := 0; i < 4; i++ {
		updated, next := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
		model = updated.(tuiModel)
		if next != nil {
			cmd = next
		}
	}
	if !model.loading || cmd == nil {
		t.Fatalf("setup did not start connection validation: %+v", model)
	}
	message := cmd()
	result, ok := message.(tuiSetupResultMsg)
	if !ok {
		t.Fatalf("setup command returned %T, want tuiSetupResultMsg", message)
	}
	updated, _ := model.Update(result)
	model = updated.(tuiModel)
	if model.setup {
		t.Fatalf("setup remained active: %s", model.status)
	}
	loaded, err := loadClientConfig(configPath)
	if err != nil {
		t.Fatalf("load saved config: %v", err)
	}
	if loaded.Server.Primary != server.URL {
		t.Fatalf("saved server = %q", loaded.Server.Primary)
	}
}

func TestInlineSetupValidatesAndHonorsSaveChoice(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/autodiscover" {
			t.Errorf("setup probe path = %q, want /api/autodiscover", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"Jokes","version":"1.0.0"}}`))
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cli.yml")
	cfg := defaultClientConfig()
	var output strings.Builder
	answers := strings.NewReader(server.URL + "\n\nn\ny\n")
	if err := runClientInlineSetup(cfg, configPath, answers, &output); err != nil {
		t.Fatalf("runClientInlineSetup() error = %v", err)
	}
	if !strings.Contains(output.String(), "Connected to Jokes (1.0.0)") {
		t.Fatalf("inline setup output = %q", output.String())
	}
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("configuration exists after save was declined: err=%v", err)
	}
}

func TestTUISetupPersistenceChoices(t *testing.T) {
	setClientHome(t)
	defaultPath := filepath.Join(clientConfigDir(), "cli.yml")
	profilePath := filepath.Join(clientConfigDir(), "staging.yml")
	cfg := defaultClientConfig()
	cfg.Server.Primary = "https://staging.example.test"
	cfg.Auth.Token = "operator-input-token"
	if err := persistTUISetup(profilePath, cfg, false, true); err != nil {
		t.Fatalf("persist without save choice: %v", err)
	}
	if _, err := os.Stat(profilePath); !os.IsNotExist(err) {
		t.Fatalf("profile exists after save was declined: err=%v", err)
	}
	if err := persistTUISetup(profilePath, cfg, true, true); err != nil {
		t.Fatalf("persist profile and default: %v", err)
	}
	for _, path := range []string{profilePath, defaultPath} {
		loaded, err := loadClientConfig(path)
		if err != nil {
			t.Fatalf("load %s: %v", filepath.Base(path), err)
		}
		if loaded.Server.Primary != cfg.Server.Primary || loaded.Auth.Token != cfg.Auth.Token {
			t.Fatalf("config %s = server %q token %q; want wizard values", filepath.Base(path), loaded.Server.Primary, loaded.Auth.Token)
		}
	}
}

func TestTUISetupWizardCapturesTokenAndPersistenceChoices(t *testing.T) {
	input := textinput.New()
	input.SetValue("https://jokes.example.test")
	model := tuiModel{setup: true, input: input, setupSave: true}
	updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	model.input.SetValue("read-token")
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	model = updated.(tuiModel)
	if model.setupSave {
		t.Fatal("setup save choice remained enabled after n")
	}
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'y'}})
	model = updated.(tuiModel)
	if model.setupInput != "https://jokes.example.test" || model.setupToken != "read-token" || model.setupSave || !model.setupDefault {
		t.Fatalf("setup state = server %q token %q save %t default %t", model.setupInput, model.setupToken, model.setupSave, model.setupDefault)
	}
}

func TestSetupConnectionChecksConfiguredToken(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/autodiscover":
			_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"Jokes","version":"1.0.0"}}`))
		case "/api/v1/server/auth/check":
			if got := r.Header.Get("Authorization"); got != "Bearer owner_test" {
				t.Errorf("Authorization = %q, want configured bearer token", got)
			}
			_, _ = w.Write([]byte(`{"ok":true,"data":{"kind":"owner"}}`))
		default:
			t.Errorf("unexpected setup validation path: %q", r.URL.Path)
		}
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Auth.Token = "owner_test"
	details, err := verifyClientSetupServer(context.Background(), cfg, server.URL)
	if err != nil {
		t.Fatalf("verifyClientSetupServer() error = %v", err)
	}
	if details.tokenKind != "owner" {
		t.Fatalf("token kind = %q, want owner", details.tokenKind)
	}
}

func TestFetchTUIContentUsesCanonicalEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/jokes/random" {
			t.Errorf("path = %q, want random endpoint", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"joke-1","type":"single","joke":"TUI joke","categories":["general"]}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	content, err := fetchTUIContent(cfg, "random", "")
	if err != nil {
		t.Fatalf("fetchTUIContent() error = %v", err)
	}
	if !strings.Contains(content, "TUI joke") || !strings.Contains(content, "general") {
		t.Fatalf("TUI content = %q, want joke and category", content)
	}
}

func TestFetchTUIContentDisplaysServerHealth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/server/healthz" {
			t.Errorf("path = %q, want health endpoint", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	previousLanguage := activeClientLanguage
	activeClientLanguage = "en"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	content, err := fetchTUIContent(cfg, "health", "")
	if err != nil {
		t.Fatalf("fetchTUIContent() error = %v", err)
	}
	if content != "healthy" {
		t.Fatalf("TUI health content = %q, want healthy", content)
	}
}

func TestClientExitCodesFollowCLIContract(t *testing.T) {
	cases := []struct {
		status   int
		apiError string
		want     int
	}{
		{http.StatusNotFound, "", 66},
		{http.StatusUnauthorized, "", 77},
		{http.StatusForbidden, "", 77},
		{http.StatusUnprocessableEntity, "", 65},
		{http.StatusOK, "VALIDATION_FAILED", 65},
		{http.StatusBadGateway, "", 69},
		{http.StatusOK, "RATE_LIMITED", 75},
		{http.StatusOK, "METHOD_NOT_ALLOWED", 65},
	}
	for _, test := range cases {
		if got := clientStatusExitCode(test.status, test.apiError); got != test.want {
			t.Errorf("clientStatusExitCode(%d, %q) = %d, want %d", test.status, test.apiError, got, test.want)
		}
	}
	if got := clientExitCode(clientError(78, os.ErrNotExist)); got != 78 {
		t.Errorf("clientExitCode(config error) = %d, want 78", got)
	}
}

func TestRawDataOutputAndClientHelpers(t *testing.T) {
	if got := safeShellName("jokes-cli /$test"); got != "jokes_cli___test" {
		t.Fatalf("safeShellName() = %q", got)
	}
	if got := safeShellName(""); got != "jokes_cli" {
		t.Fatalf("safeShellName(empty) = %q", got)
	}
	if names := clientLanguageMenu(); len(names) != 6 {
		t.Fatalf("clientLanguageMenu() = %v", names)
	}
	if options := clientLanguageOptions(); !strings.Contains(options, "en (") || !strings.Contains(options, "fr (") {
		t.Fatalf("clientLanguageOptions() = %q", options)
	}
	t.Setenv("PAGER", "less -FRX")
	if name, args := configuredPager(); name != "less" || strings.Join(args, " ") != "-FRX" {
		t.Fatalf("configuredPager() = %q %v", name, args)
	}

	var output bytes.Buffer
	if err := printRawData(&output, []byte(`{"z":1,"a":2}`), "plain"); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "a: 2\nz: 1\n" {
		t.Fatalf("plain output = %q", got)
	}
	output.Reset()
	if err := printRawData(&output, []byte(`{"z":1,"a":2}`), "table"); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "a: 2\nz: 1\n" {
		t.Fatalf("scalar table output = %q", got)
	}
	output.Reset()
	if err := printRawData(&output, []byte(`[{"b":"two","a":"one"}]`), "table"); err != nil {
		t.Fatal(err)
	}
	if got := output.String(); got != "a\tb\none\ttwo\n" {
		t.Fatalf("table output = %q", got)
	}
	output.Reset()
	if err := printRawData(&output, []byte(`{"answer":42}`), "json"); err != nil || !strings.Contains(output.String(), `"answer": 42`) {
		t.Fatalf("JSON output = %q, err=%v", output.String(), err)
	}
	output.Reset()
	if err := writePlainData(&output, []any{"first", "second"}); err != nil || output.String() != "first\nsecond\n" {
		t.Fatalf("plain list output = %q, err=%v", output.String(), err)
	}
	output.Reset()
	if err := writePlainData(&output, "value"); err != nil || output.String() != "value\n" {
		t.Fatalf("plain scalar output = %q, err=%v", output.String(), err)
	}
	output.Reset()
	if err := writeTableData(&output, []any{}); err != nil || output.Len() != 0 {
		t.Fatalf("empty table output = %q, err=%v", output.String(), err)
	}
	output.Reset()
	if err := writeTableData(&output, []any{"first", "second"}); err != nil || output.String() != "first\nsecond\n" {
		t.Fatalf("non-object table output = %q, err=%v", output.String(), err)
	}
	if err := printRawData(&output, []byte("not-json"), "json"); err == nil {
		t.Fatal("printRawData() accepted invalid JSON")
	}
	if err := writeTableData(&output, []any{map[string]any{"a": 1}, "invalid row"}); err == nil {
		t.Fatal("writeTableData() accepted a mixed row shape")
	}
	if err := printRawData(&output, []byte(`"value"`), "invalid"); err == nil {
		t.Fatal("printRawData() accepted an unsupported output format")
	}
	for _, unsupported := range []string{"yaml", "csv", "text"} {
		if err := printRawData(&output, []byte(`{"value":1}`), unsupported); err == nil {
			t.Errorf("printRawData() accepted unsupported format %q", unsupported)
		}
	}
}

func TestResolveClientLanguageUsesFlagThenConfigThenEnvironment(t *testing.T) {
	for _, test := range []struct {
		name, flagValue, configValue, lcAll, lcMessages, lang, want string
	}{
		{name: "flag wins", flagValue: "es", configValue: "de", lcAll: "fr_FR.UTF-8", want: "es"},
		{name: "config wins over environment", configValue: "de", lcAll: "fr_FR.UTF-8", want: "de"},
		{name: "LC_ALL wins when config is automatic", configValue: "auto", lcAll: "fr_FR.UTF-8", lang: "it_IT.UTF-8", want: "fr"},
		{name: "LC_MESSAGES is next", lcMessages: "de_DE.UTF-8", lang: "it_IT.UTF-8", want: "de"},
		{name: "LANG is next", lang: "it_IT.UTF-8", want: "it"},
		{name: "unsupported explicit value falls back", flagValue: "unsupported", lcAll: "fr_FR.UTF-8", want: "en"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("LC_ALL", test.lcAll)
			t.Setenv("LC_MESSAGES", test.lcMessages)
			t.Setenv("LANG", test.lang)
			if got := resolveClientLanguage(test.flagValue, test.configValue); got != test.want {
				t.Fatalf("resolveClientLanguage(%q, %q) = %q, want %q", test.flagValue, test.configValue, got, test.want)
			}
		})
	}
}

func TestClientUpdateVersionAndDiscoveryHelpers(t *testing.T) {
	for _, value := range []string{"v1.2.3", "1.2.3+build.1", "1.2.3-beta.1"} {
		if parts, ok := parseClientVersion(value); !ok || parts != [3]int64{1, 2, 3} {
			t.Errorf("parseClientVersion(%q) = %v, %t", value, parts, ok)
		}
	}
	for _, value := range []string{"", "1.2", "1.x.3", "-1.2.3"} {
		if _, ok := parseClientVersion(value); ok {
			t.Errorf("parseClientVersion(%q) accepted an invalid version", value)
		}
	}
	if !clientVersionLess("invalid", "1.0.0") || !clientVersionLess("1.2.3", "1.3.0") || clientVersionLess("2.0.0", "1.9.9") || clientVersionLess("1.2.3", "1.2.3") || clientVersionLess("1.0.0", "invalid") {
		t.Fatal("clientVersionLess() did not compare semantic version triples correctly")
	}
	var stderr bytes.Buffer
	if handled, err := updateDiscoveryFailure(defaultClientConfig(), "", &stderr, os.ErrNotExist); handled || err != nil || stderr.Len() == 0 {
		t.Fatalf("optional update discovery failure = handled %t, err %v, stderr %q", handled, err, stderr.String())
	}
	if handled, err := updateDiscoveryFailure(defaultClientConfig(), "check", &stderr, os.ErrNotExist); !handled || err == nil || clientExitCode(err) != 69 {
		t.Fatalf("explicit update discovery failure = handled %t, err %v", handled, err)
	}
	if err := installClientUpdate(context.Background(), defaultClientConfig(), nil, "v1", clientUpdateInfo{Version: "2.0.0"}, &stderr); err == nil {
		t.Fatal("installClientUpdate() accepted an asset without a checksum")
	}
}
