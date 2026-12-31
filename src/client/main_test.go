package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/common/terminal"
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
	t.Setenv("TOKEN", "")
	t.Setenv("JOKES_SERVER_TIMEOUT", "")
	t.Setenv("JOKES_OUTPUT_FORMAT", "")
	t.Setenv("JOKES_OUTPUT_COLOR", "")
	t.Setenv("JOKES_OUTPUT_EMOJI", "")
	t.Setenv("NO_COLOR", "")
	t.Setenv("JOKES_DEBUG", "")
	return home
}

func handleClientAutodiscover(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/api/autodiscover" {
		return false
	}
	_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"jokes","version":"1.0.0","cli_versions":{},"cli_min_version":""}}`))
	return true
}

func TestDomainServerURL(t *testing.T) {
	tests := []struct {
		name    string
		domain  string
		port    string
		want    string
		wantErr bool
	}{
		{name: "default HTTPS", domain: "api.example.test", want: "https://api.example.test"},
		{name: "explicit HTTPS port", domain: "api.example.test", port: "8443", want: "https://api.example.test:8443"},
		{name: "port 80 selects HTTP", domain: "api.example.test", port: "80", want: "http://api.example.test:80"},
		{name: "full URL ignores port", domain: "https://api.example.test/root", port: "8080", want: "https://api.example.test/root"},
		{name: "invalid port", domain: "api.example.test", port: "70000", wantErr: true},
		{name: "path in host", domain: "api.example.test/path", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := domainServerURL(test.domain, test.port)
			if (err != nil) != test.wantErr {
				t.Fatalf("domainServerURL() error = %v, wantErr %v", err, test.wantErr)
			}
			if err == nil && got != test.want {
				t.Errorf("domainServerURL() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestChooseClientServerSkipsInvalidDefaultsAndRejectsExplicit(t *testing.T) {
	candidates := []clientServerCandidate{
		{name: "server.url", url: "https://wrong.example.test"},
		{name: "OfficialSite", url: "https://right.example.test"},
	}
	got, source, err := chooseClientServer(context.Background(), candidates, func(_ context.Context, server string) error {
		if strings.Contains(server, "wrong") {
			return errors.New("wrong project")
		}
		return nil
	})
	if err != nil || got != "https://right.example.test" || source != "OfficialSite" {
		t.Fatalf("chooseClientServer() = (%q, %q, %v), want OfficialSite", got, source, err)
	}
	_, _, err = chooseClientServer(context.Background(), []clientServerCandidate{{name: "DOMAIN", url: "https://wrong.example.test", explicit: true}}, func(context.Context, string) error {
		return errors.New("wrong project")
	})
	if err == nil || !strings.Contains(err.Error(), "DOMAIN") {
		t.Fatalf("chooseClientServer() error = %v, want explicit DOMAIN failure", err)
	}
}

func TestResolveClientDisplayMode(t *testing.T) {
	tests := []struct {
		name         string
		requested    string
		env          display.DisplayEnv
		interactive  bool
		guiSupported bool
		wantMode     display.DisplayMode
		wantError    string
	}{
		{name: "static client maps detected GUI to TUI", requested: "auto", env: display.DisplayEnv{Mode: display.DisplayModeGUI, HasDisplay: true}, interactive: true, wantMode: display.DisplayModeTUI},
		{name: "static client maps detected GUI to headless without terminal", requested: "auto", env: display.DisplayEnv{Mode: display.DisplayModeGUI, HasDisplay: true}, wantMode: display.DisplayModeHeadless},
		{name: "forced GUI remains unavailable", requested: "gui", env: display.DisplayEnv{Mode: display.DisplayModeGUI, HasDisplay: true}, interactive: true, wantError: "error.gui_unavailable"},
		{name: "GUI build uses available display", requested: "gui", env: display.DisplayEnv{HasDisplay: true}, guiSupported: true, wantMode: display.DisplayModeGUI},
		{name: "forced TUI requires interactive terminal", requested: "tui", env: display.DisplayEnv{Mode: display.DisplayModeCLI}, wantError: "error.tui_terminal"},
		{name: "automatic interactive terminal uses TUI", requested: "auto", env: display.DisplayEnv{Mode: display.DisplayModeTUI, IsTerminal: true}, interactive: true, wantMode: display.DisplayModeTUI},
		{name: "automatic headless launch remains headless", requested: "auto", env: display.DisplayEnv{Mode: display.DisplayModeHeadless}, wantMode: display.DisplayModeHeadless},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := resolveClientDisplayMode(test.requested, test.env, test.interactive, test.guiSupported)
			if got.mode != test.wantMode || got.errorKey != test.wantError {
				t.Fatalf("resolveClientDisplayMode() = %+v, want mode %v and error %q", got, test.wantMode, test.wantError)
			}
		})
	}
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

func TestRunPrintsHomepageAPIData(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/homepage" {
			t.Errorf("path = %q, want homepage endpoint", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"data":{"title":"Explore Jokes","description":"Browse the catalog","stats":[{"id":"total-jokes","value":"5160"}]}}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	if err := run([]string{"homepage", "--server", server.URL, "--format", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(homepage) error = %v, stderr=%q", err, stderr.String())
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &result); err != nil {
		t.Fatalf("homepage output is invalid JSON: %v; output=%q", err, stdout.String())
	}
	if result["title"] != "Explore Jokes" || !strings.Contains(stdout.String(), `"stats"`) {
		t.Fatalf("homepage output = %q, want the API data", stdout.String())
	}
}

func TestVerboseEnvironmentVariableIsIgnored(t *testing.T) {
	setClientHome(t)
	t.Setenv("JOKES_VERBOSE", "true")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"healthy"}`))
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	if err := run([]string{"health", "--server", server.URL}, &stdout, &stderr); err != nil {
		t.Fatalf("run(health) error = %v, stderr=%q", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "request_id=") || strings.Contains(stderr.String(), "elapsed=") {
		t.Fatalf("JOKES_VERBOSE unexpectedly enabled request details: %q", stderr.String())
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

func TestServerCandidatesRespectPriorityAndSources(t *testing.T) {
	configured := defaultClientConfig()
	configured.Server.Primary = "https://config.example.test"
	candidates, err := serverCandidates(false, "", configured, "https://env.example.test", "domain.example.test", "8080", "https://official.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 3 || candidates[0].name != "JOKES_SERVER_PRIMARY" || candidates[1].name != "server.url" || candidates[2].name != "OfficialSite" {
		t.Fatalf("candidates with project environment override = %#v", candidates)
	}
	candidates, err = serverCandidates(false, "", configured, "", "domain.example.test", "8080", "https://official.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 3 || candidates[0].url != "https://domain.example.test:8080" || candidates[1].name != "server.url" {
		t.Fatalf("candidates with DOMAIN = %#v", candidates)
	}
	candidates, err = serverCandidates(true, "https://flag.example.test", configured, "https://env.example.test", "domain.example.test", "8080", "https://official.example.test")
	if err != nil || len(candidates) != 1 || candidates[0].name != "--server" || candidates[0].url != "https://flag.example.test" {
		t.Fatalf("explicit server candidates = %#v, %v", candidates, err)
	}
}

func TestChooseClientServerReportsSkippedCandidateURLs(t *testing.T) {
	candidates := []clientServerCandidate{
		{name: "server.url", url: "https://wrong.example.test"},
		{name: "OfficialSite", url: "https://offline.example.test"},
	}
	resolved, attempts, err := chooseClientServer(context.Background(), candidates, func(context.Context, string) error {
		return errors.New("not this project")
	})
	if err != nil || resolved != "" || !strings.Contains(attempts, "server.url=https://wrong.example.test") || !strings.Contains(attempts, "OfficialSite=https://offline.example.test") {
		t.Fatalf("chooseClientServer() = (%q, %q, %v), want every skipped URL", resolved, attempts, err)
	}
	_, _, err = chooseClientServer(context.Background(), []clientServerCandidate{{name: "--server", url: "https://wrong.example.test/?token=secret", explicit: true}}, func(context.Context, string) error {
		return errors.New("not this project")
	})
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "wrong.example.test") {
		t.Fatalf("explicit server error leaked or omitted its safe URL: %v", err)
	}
}

func TestClientProjectIdentityUsesLinkerName(t *testing.T) {
	previous := ProjectName
	ProjectName = "renamed-jokes"
	t.Cleanup(func() { ProjectName = previous })
	if got := clientProjectIdentity(); got != "renamed-jokes" {
		t.Fatalf("clientProjectIdentity() = %q", got)
	}
}

func TestVerifyClientServerRequiresThisProjectDiscovery(t *testing.T) {
	previous := ProjectName
	ProjectName = "jokes"
	t.Cleanup(func() { ProjectName = previous })
	for _, test := range []struct {
		name    string
		project string
		wantErr bool
	}{
		{name: "matching project", project: "jokes"},
		{name: "different project", project: "other", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/autodiscover" {
					t.Errorf("autodiscover path = %q", r.URL.Path)
				}
				_, _ = fmt.Fprintf(w, `{"ok":true,"data":{"name":%q}}`, test.project)
			}))
			defer server.Close()
			err := verifyClientServer(context.Background(), server.URL)
			if (err != nil) != test.wantErr {
				t.Fatalf("verifyClientServer() error = %v, wantErr %t", err, test.wantErr)
			}
		})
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
	if err == nil || !strings.Contains(err.Error(), "server.url") || !strings.Contains(err.Error(), "--server") {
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

func TestClientFilterFlagsCountAsOperations(t *testing.T) {
	for _, flag := range []string{"--limit-to", "--exclude", "--first-name", "--last-name"} {
		if !hasClientOperation("", []string{flag, "value"}) {
			t.Errorf("hasClientOperation(%q) = false, want filter flag to select the default random command", flag)
		}
	}
}

func TestClientFormatFlagIsCanonical(t *testing.T) {
	setClientHome(t)
	var stdout, stderr strings.Builder
	if err := run([]string{"list", "--format", "invalid"}, &stdout, &stderr); clientExitCode(err) != 2 || !strings.Contains(err.Error(), "--format") {
		t.Fatalf("--format invalid value error = %v, want usage error naming --format", err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{"list", "--output", "json"}, &stdout, &stderr); clientExitCode(err) != 2 || !strings.Contains(err.Error(), "-output") {
		t.Fatalf("legacy --output error = %v, want usage error naming --output", err)
	}
}

func TestClientCompletionsUseCanonicalFormatFlag(t *testing.T) {
	for _, shell := range clientCompletionShells() {
		var stdout, stderr strings.Builder
		if err := run([]string{"--shell", "__complete", shell, "search", "--fo"}, &stdout, &stderr); err != nil {
			t.Fatalf("%s format completion: %v", shell, err)
		}
		if !strings.Contains(stdout.String(), "--format\n") || strings.Contains(stdout.String(), "--output") {
			t.Errorf("%s completions do not expose only --format: %s", shell, stdout.String())
		}
	}
}

func TestClientShellCompletionsUseWholeLineAndDynamicValues(t *testing.T) {
	home := setClientHome(t)
	configDir := filepath.Join(home, ".config", "apimgr", "jokes")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"staging.yml", "production.yaml", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(configDir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for _, shell := range clientCompletionShells() {
		t.Run(shell, func(t *testing.T) {
			var stdout, stderr strings.Builder
			if err := printShellIntegration(&stdout, &stderr, "completions", shell, "jokes-cli"); err != nil {
				t.Fatalf("generate completion script: %v", err)
			}
			if !strings.Contains(stdout.String(), "--shell __complete "+shell) {
				t.Fatalf("completion script does not query the binary with full-line state: %s", stdout.String())
			}
			for _, hardcoded := range []string{"health random search", "powershell'", "staging"} {
				if strings.Contains(stdout.String(), hardcoded) {
					t.Errorf("completion script hardcodes dynamic values %q: %s", hardcoded, stdout.String())
				}
			}

			complete := func(words ...string) []string {
				t.Helper()
				var out, errOut strings.Builder
				args := append([]string{"--shell", "__complete", shell}, words...)
				if err := run(args, &out, &errOut); err != nil {
					t.Fatalf("complete %v: %v (%s)", words, err, errOut.String())
				}
				return strings.Fields(out.String())
			}
			contains := func(values []string, expected string) bool {
				return slices.Contains(values, expected)
			}

			commandFirst := complete("search", "--format", "")
			for _, value := range []string{"table", "json", "plain"} {
				if !contains(commandFirst, value) {
					t.Errorf("command-first completion missing format value %q: %v", value, commandFirst)
				}
			}
			flagFirst := complete("--format", "json", "search", "--l")
			if !contains(flagFirst, "--limit") || contains(flagFirst, "--format") || contains(flagFirst, "--id") {
				t.Errorf("flag-first completion is not scoped or repeats a flag: %v", flagFirst)
			}
			searchLimitFilters := complete("search", "--l")
			if !contains(searchLimitFilters, "--limit-to") {
				t.Errorf("search completion is missing --limit-to: %v", searchLimitFilters)
			}
			searchExcludeFilters := complete("search", "--e")
			if !contains(searchExcludeFilters, "--exclude") {
				t.Errorf("search completion is missing --exclude: %v", searchExcludeFilters)
			}
			searchNameFilters := complete("search", "--f")
			if !contains(searchNameFilters, "--first-name") {
				t.Errorf("search completion is missing --first-name: %v", searchNameFilters)
			}
			getNameFilters := complete("get", "--l")
			if !contains(getNameFilters, "--last-name") {
				t.Errorf("get completion is missing --last-name: %v", getNameFilters)
			}
			commands := complete("--format", "json", "se")
			if !contains(commands, "search") {
				t.Errorf("command after a global flag is missing: %v", commands)
			}
			homepageCommand := complete("ho")
			if !contains(homepageCommand, "homepage") {
				t.Errorf("homepage command is missing from completion: %v", homepageCommand)
			}
			shellActions := complete("--shell", "")
			if !contains(shellActions, "completions") || !contains(shellActions, "init") {
				t.Errorf("shell actions missing: %v", shellActions)
			}
			shellNames := complete("--shell", "completions", "p")
			if !contains(shellNames, "powershell") || !contains(shellNames, "pwsh") {
				t.Errorf("dynamic shell names missing: %v", shellNames)
			}
			profiles := complete("--config", "sta")
			if !contains(profiles, "staging") || contains(profiles, "notes") {
				t.Errorf("dynamic config profiles are wrong: %v", profiles)
			}
		})
	}
}

func TestVerboseIsNotACommandLineFlag(t *testing.T) {
	err := run([]string{"--verbose", "health"}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -verbose") {
		t.Fatalf("run(--verbose health) error = %v, want undefined-flag error", err)
	}
}

func TestParseCLITruth(t *testing.T) {
	for _, value := range []string{"true", "yes", "on", "1", "enable", "enabled", "yep", "yup", "yeah", "affirmative", "aye", "si", "oui", "da", "hai", "totally", "sure", "ok", "accept", "allow", "grant", "y", "t"} {
		got, err := parseCLITruth(value)
		if err != nil || !got {
			t.Errorf("parseCLITruth(%q) = %v, %v; want true", value, got, err)
		}
	}
	for _, value := range []string{"false", "no", "off", "0", "disable", "disabled", "nope", "nah", "nay", "negative", "nein", "non", "niet", "iie", "lie", "noway", "never", "deny", "reject", "block", "revoke", "n", "f"} {
		got, err := parseCLITruth(value)
		if err != nil || got {
			t.Errorf("parseCLITruth(%q) = %v, %v; want false", value, got, err)
		}
	}
	if _, err := parseCLITruth("maybe"); err == nil {
		t.Fatal("parseCLITruth(maybe) unexpectedly succeeded")
	}
	if _, err := parseCLITruth("none"); err == nil {
		t.Fatal("parseCLITruth(none) unexpectedly succeeded")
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

func TestPrintJokesTableHeaderUsesActiveLanguage(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "fr"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	jokes := []joke{
		{Type: "single", Joke: "First joke", Categories: []string{"general"}},
		{Type: "single", Joke: "Second joke", Categories: []string{"general"}},
	}
	var output strings.Builder
	if err := printJokes(&output, jokes, "table"); err != nil {
		t.Fatalf("printJokes() error = %v", err)
	}
	if !strings.HasPrefix(output.String(), "TYPE\tCATÉGORIES\tBLAGUE\n") {
		t.Fatalf("table header did not follow the active language: %q", output.String())
	}
}

func TestNoClientServerErrorUsesActiveLanguageAndSanitizedAttempts(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "es"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	err := noClientServerError("JOKES_SERVER_PRIMARY=https://example.test")
	if err == nil || !strings.Contains(err.Error(), "Ninguna URL de servidor") || !strings.Contains(err.Error(), "JOKES_SERVER_PRIMARY=https://example.test") {
		t.Fatalf("noClientServerError() = %v, want translated text and sanitized attempts", err)
	}
}

func TestClientSetupConfirmationAcceptsLocalizedYesAndNo(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "fr"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	if !clientSetupAnswerMatches("oui", "setup.yes", "y") {
		t.Fatal("French oui was not accepted as yes")
	}
	if !clientSetupAnswerMatches("o", "setup.yes", "y") {
		t.Fatal("French yes initial was not accepted")
	}
	if !clientSetupAnswerMatches("non", "setup.no", "n") {
		t.Fatal("French non was not accepted as no")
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
	if !strings.Contains(output.String(), "complete -c 'jokes-cli'") || !strings.Contains(output.String(), "__complete fish") {
		t.Fatalf("fish completion = %q", output.String())
	}
	for _, shell := range clientCompletionShells() {
		output.Reset()
		if err := printShellIntegration(&output, &stderr, "completions", shell, "jokes-cli"); err != nil {
			t.Fatalf("%s completions: %v", shell, err)
		}
		if !strings.Contains(output.String(), "__complete "+shell) {
			t.Errorf("%s completion does not invoke dynamic binary completion: %q", shell, output.String())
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
		if !strings.Contains(stdout.String(), expected) {
			t.Errorf("help output lacks %q: %s", expected, stdout.String())
		}
	}
	if strings.Contains(stdout.String(), "Languages:") || strings.Contains(stdout.String(), "Language for CLI output") {
		t.Errorf("help output contains untranslated English labels: %s", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("help wrote diagnostics to stderr: %s", stderr.String())
	}
}

func TestClientRejectsNoncanonicalFlagForms(t *testing.T) {
	for _, args := range [][]string{{"-lang", "es"}, {"-lang=es"}, {"-help"}, {"--h"}, {"--v"}, {"-h=yes"}, {"list", "-limit", "2"}} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			var stdout, stderr strings.Builder
			err := run(args, &stdout, &stderr)
			if clientExitCode(err) != 2 {
				t.Fatalf("run(%v) error = %v, want usage error 2", args, err)
			}
			if !strings.Contains(err.Error(), "unsupported") && !strings.Contains(err.Error(), "single-dash form") && !strings.Contains(err.Error(), "does not accept a value") {
				t.Fatalf("run(%v) error = %v, want flag form explanation", args, err)
			}
		})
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
	if !strings.Contains(output.String(), "__complete zsh") || strings.Contains(output.String(), "Server URL") {
		t.Fatalf("Spanish zsh completions = %q", output.String())
	}
}

func TestTermDumbNoCommandRequiresConfigurationWithoutLaunchingTUI(t *testing.T) {
	setClientHome(t)
	t.Setenv("TERM", "dumb")
	var stdout, stderr strings.Builder
	err := run(nil, &stdout, &stderr)
	if err == nil || clientExitCode(err) != 2 || !strings.Contains(err.Error(), "server.url") {
		t.Fatalf("run() error = %v, want usage error naming server.url", err)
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

func TestResolveClientTokenFileUsesConfigDirForRelativePaths(t *testing.T) {
	setClientHome(t)
	relative := filepath.Join("tokens", "staging.token")
	want := filepath.Join(clientConfigDir(), relative)
	if got := resolveClientTokenFile(relative); got != want {
		t.Fatalf("relative token path = %q, want %q", got, want)
	}
	absolute := filepath.Join(t.TempDir(), "operator.token")
	if got := resolveClientTokenFile(absolute); got != absolute {
		t.Fatalf("absolute token path = %q, want %q", got, absolute)
	}
	if got := resolveClientTokenFile(""); got != "" {
		t.Fatalf("empty token path = %q, want empty", got)
	}
}

func TestCLIConfigDoesNotExposeUpdateChannel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli.yml")
	original := []byte("update:\n  channel: beta\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadClientConfig(path); err != nil {
		t.Fatalf("loadClientConfig() rejected an unknown CLI key: %v", err)
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "channel:") {
		t.Fatalf("unknown CLI update channel remained in the config: %s", contents)
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil || string(backup) != string(original) {
		t.Fatalf("CLI config backup = %q, %v, want %q", backup, err, original)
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

func TestRunUsesGenericTokenFallbackWithoutSavingIt(t *testing.T) {
	home := setClientHome(t)
	if err := ensureClientDirs(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOKEN", "owner_environment_token")
	configPath := filepath.Join(home, ".config", "apimgr", "jokes", "cli.yml")
	cfg := defaultClientConfig()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.Header.Get("Authorization") != "Bearer owner_environment_token" {
			t.Errorf("Authorization = %q, want TOKEN fallback", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"id-1","type":"single","joke":"Environment token"}}`))
	}))
	defer server.Close()
	cfg.Server.Primary = server.URL
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"random"}, &stdout, &stderr); err != nil {
		t.Fatalf("run() error = %v, stderr=%q", err, stderr.String())
	}
	loaded, err := loadClientConfig(configPath)
	if err != nil {
		t.Fatalf("load client config: %v", err)
	}
	if loaded.Auth.Token != "" {
		t.Fatalf("environment token was saved to cli.yml")
	}
}

func TestRunUsesServerTimeoutEnvironmentOverride(t *testing.T) {
	setClientHome(t)
	t.Setenv("JOKES_SERVER_TIMEOUT", "1ms")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		time.Sleep(30 * time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"id-1","type":"single","joke":"Slow response"}}`))
	}))
	defer server.Close()
	config := defaultClientConfig()
	config.Server.Primary = server.URL
	config.Server.Timeout = "1s"
	if err := saveClientConfig(filepath.Join(clientConfigDir(), "cli.yml"), config); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"random"}, &stdout, &stderr); err == nil {
		t.Fatal("run() succeeded despite the 1ms environment timeout")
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

func TestRunUsesConfiguredProjectFlagDefaults(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		query := r.URL.Query()
		if r.URL.Path != "/api/v1/jokes/all" || query.Get("q") != "configured search" || query.Get("category") != "programming" || query.Get("limitTo") != "programming,science" || query.Get("exclude") != "dark" || query.Get("firstName") != "Ada" || query.Get("lastName") != "Lovelace" || query.Get("limit") != "7" || query.Get("page") != "2" {
			t.Errorf("configured search defaults request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"jokes":[{"id":"id-1","type":"single","joke":"Configured defaults"}],"meta":{"total_matching":1}}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	cfg.Defaults.Search = "configured search"
	cfg.Defaults.Category = "programming"
	cfg.Defaults.LimitTo = "programming,science"
	cfg.Defaults.Exclude = "dark"
	cfg.Defaults.FirstName = "Ada"
	cfg.Defaults.LastName = "Lovelace"
	cfg.Defaults.Limit = 7
	cfg.Defaults.Page = 2
	configPath := filepath.Join(clientConfigDir(), "cli.yml")
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"search"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(search) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestRunUsesConfiguredCountDefault(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/random/4" {
			t.Errorf("configured count default path = %q, want random collection", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"jokes":[]}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	cfg.Defaults.Count = 4
	configPath := filepath.Join(clientConfigDir(), "cli.yml")
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"random"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(random) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestRunUsesConfiguredIDDefault(t *testing.T) {
	setClientHome(t)
	const configuredID = "00000000-0000-4000-8000-000000000007"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/"+configuredID {
			t.Errorf("configured ID path = %q, want configured ID", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000007","type":"single","joke":"Configured ID"}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	cfg.Defaults.ID = configuredID
	configPath := filepath.Join(clientConfigDir(), "cli.yml")
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"get"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(get) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestRunPositionalIDOverridesConfiguredDefault(t *testing.T) {
	setClientHome(t)
	const configuredID = "00000000-0000-4000-8000-000000000007"
	const positionalID = "00000000-0000-4000-8000-000000000008"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/"+positionalID {
			t.Errorf("positional ID path = %q, want positional ID", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000008","type":"single","joke":"Positional ID"}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	cfg.Defaults.ID = configuredID
	configPath := filepath.Join(clientConfigDir(), "cli.yml")
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"get", positionalID}, &stdout, &stderr); err != nil {
		t.Fatalf("run(get) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestRunPositionalSearchOverridesConfiguredDefault(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		if r.URL.Path != "/api/v1/jokes/search" || r.URL.Query().Get("q") != "positional search" {
			t.Errorf("positional search request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"jokes":[{"id":"id-1","type":"single","joke":"Positional search"}],"meta":{"total_matching":1}}}`))
	}))
	defer server.Close()
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	cfg.Defaults.Search = "configured search"
	configPath := filepath.Join(clientConfigDir(), "cli.yml")
	if err := saveClientConfig(configPath, cfg); err != nil {
		t.Fatalf("save client config: %v", err)
	}
	var stdout, stderr strings.Builder
	if err := run([]string{"search", "positional", "search"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(search) error = %v, stderr=%q", err, stderr.String())
	}
}

func TestRunSearchCommandForwardsAllSupportedFilters(t *testing.T) {
	setClientHome(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		query := r.URL.Query()
		if r.URL.Path != "/api/v1/jokes/all" || query.Get("q") != "go jokes" || query.Get("category") != "programming" || query.Get("limitTo") != "programming,science" || query.Get("exclude") != "dark" || query.Get("firstName") != "Ada" || query.Get("lastName") != "Lovelace" {
			t.Errorf("filtered search request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"jokes":[{"id":"id-1","type":"single","joke":"Filtered result"}],"meta":{"total_matching":1}}}`))
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	args := []string{"search", "go", "jokes", "--server", server.URL, "--category", "programming", "--limit-to", "programming,science", "--exclude", "dark", "--first-name", "Ada", "--last-name", "Lovelace"}
	if err := run(args, &stdout, &stderr); err != nil {
		t.Fatalf("run(filtered search) error = %v, stderr=%q", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Filtered result") {
		t.Fatalf("output = %q, want filtered result", stdout.String())
	}
}

func TestRunGetCommandForwardsNameReplacements(t *testing.T) {
	setClientHome(t)
	const id = "00000000-0000-4000-8000-000000000007"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handleClientAutodiscover(w, r) {
			return
		}
		query := r.URL.Query()
		if r.URL.Path != "/api/v1/jokes/"+id || query.Get("firstName") != "Ada" || query.Get("lastName") != "Lovelace" {
			t.Errorf("name replacement request = %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"id":"00000000-0000-4000-8000-000000000007","type":"single","joke":"Ada Lovelace result"}}`))
	}))
	defer server.Close()
	var stdout, stderr strings.Builder
	if err := run([]string{"get", id, "--server", server.URL, "--first-name", "Ada", "--last-name", "Lovelace"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(get with name replacements) error = %v, stderr=%q", err, stderr.String())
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

func TestDoWithRetryRetriesOnlyAllowedStatuses(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			attempts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts++
				if attempts < 3 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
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
			if attempts != 3 || response.StatusCode != http.StatusOK {
				t.Fatalf("attempts/status = %d/%d, want 3/200", attempts, response.StatusCode)
			}
		})
	}
}

func TestDoWithRetryDoesNotRetryUnlistedStatuses(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			attempts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts++
				w.WriteHeader(status)
			}))
			defer server.Close()
			request, err := http.NewRequest(http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := doWithRetry(request.Context(), server.Client(), request, 3, 0)
			if err != nil {
				t.Fatalf("doWithRetry() error = %v", err)
			}
			_ = response.Body.Close()
			if attempts != 1 || response.StatusCode != status {
				t.Fatalf("attempts/status = %d/%d, want 1/%d", attempts, response.StatusCode, status)
			}
		})
	}
}

func TestDoWithRetryDoesNotRetryNonIdempotentPOSTResponse(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := doWithRetry(request.Context(), server.Client(), request, 3, 0)
	if err != nil {
		t.Fatalf("doWithRetry() error = %v", err)
	}
	_ = response.Body.Close()
	if attempts != 1 || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("attempts/status = %d/%d, want 1/503", attempts, response.StatusCode)
	}
}

func TestDoWithRetryAllowsIdempotentPOSTResponse(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Idempotency-Key", "stable-request-id")
	response, err := doWithRetry(request.Context(), server.Client(), request, 1, time.Hour)
	if err != nil {
		t.Fatalf("doWithRetry() error = %v", err)
	}
	_ = response.Body.Close()
	if attempts != 2 || response.StatusCode != http.StatusNoContent {
		t.Fatalf("attempts/status = %d/%d, want 2/204", attempts, response.StatusCode)
	}
}

func TestDoWithRetryRetriesNetworkFailureBeforePOSTIsWritten(t *testing.T) {
	attempts := 0
	client := &http.Client{Transport: retryRoundTripper(func(request *http.Request) (*http.Response, error) {
		attempts++
		if attempts == 1 {
			return nil, &net.DNSError{Err: "no such host", Name: request.URL.Hostname()}
		}
		return &http.Response{StatusCode: http.StatusNoContent, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: request}, nil
	})}
	request, err := http.NewRequest(http.MethodPost, "https://jokes.example.test/submit", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	response, err := doWithRetry(request.Context(), client, request, 1, 0)
	if err != nil {
		t.Fatalf("doWithRetry() error = %v", err)
	}
	_ = response.Body.Close()
	if attempts != 2 || response.StatusCode != http.StatusNoContent {
		t.Fatalf("attempts/status = %d/%d, want 2/204", attempts, response.StatusCode)
	}
}

func TestDoWithRetryDoesNotRetryPOSTAfterRequestWasWritten(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	var attempts atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 40 * time.Millisecond}
	result := make(chan error, 1)
	go func() {
		_, requestErr := doWithRetry(request.Context(), client, request, 2, 0)
		result <- requestErr
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("POST request did not reach the test server")
	}
	requestErr := <-result
	close(release)
	if requestErr == nil {
		t.Fatal("doWithRetry() unexpectedly succeeded")
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("POST attempts = %d, want 1", got)
	}
}

func TestRetryAfterAndBackoff(t *testing.T) {
	now := time.Date(2026, time.December, 24, 12, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("3", now); got != 3*time.Second {
		t.Fatalf("seconds Retry-After = %s, want 3s", got)
	}
	if got := parseRetryAfter(now.Add(4*time.Second).Format(http.TimeFormat), now); got != 4*time.Second {
		t.Fatalf("date Retry-After = %s, want 4s", got)
	}
	for index, bounds := range [][2]time.Duration{{500 * time.Millisecond, time.Second}, {time.Second, 2 * time.Second}, {2 * time.Second, 4 * time.Second}, {4 * time.Second, 8 * time.Second}} {
		got := retryBackoff(time.Second, index)
		if got < bounds[0] || got > bounds[1] {
			t.Errorf("retryBackoff(index %d) = %s, want [%s, %s]", index, got, bounds[0], bounds[1])
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(20*time.Millisecond))
	defer cancel()
	started := time.Now()
	if waitForRetry(ctx, time.Second) {
		t.Fatal("waitForRetry() allowed a wait past the context deadline")
	}
	if time.Since(started) > 100*time.Millisecond {
		t.Fatalf("deadline wait took %s, want immediate return", time.Since(started))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	requestContext, requestCancel := context.WithDeadline(context.Background(), time.Now().Add(20*time.Millisecond))
	defer requestCancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := doWithRetry(requestContext, server.Client(), request, 1, time.Second)
	if response != nil {
		_ = response.Body.Close()
		t.Fatal("doWithRetry() returned a response after the retry wait exceeded the context deadline")
	}
	var statusError *HTTPStatusError
	if !errors.As(err, &statusError) || statusError.Status != http.StatusServiceUnavailable {
		t.Fatalf("deadline result = %v, want the last 503 status error", err)
	}
}

type retryRoundTripper func(*http.Request) (*http.Response, error)

func (transport retryRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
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

func TestClientEmojiOutputPolicy(t *testing.T) {
	enabled := clientBool(true)
	disabled := clientBool(false)
	tests := []struct {
		name        string
		isTerminal  bool
		terminal    string
		configured  *clientBool
		environment string
		noColor     string
		want        bool
	}{
		{name: "terminal auto enables", isTerminal: true, terminal: "xterm", want: true},
		{name: "pipe disables", configured: &enabled, environment: "yes"},
		{name: "dumb terminal disables", isTerminal: true, terminal: "dumb", configured: &enabled},
		{name: "NO_COLOR overrides environment", isTerminal: true, terminal: "xterm", environment: "yes", noColor: "1"},
		{name: "config false disables", isTerminal: true, terminal: "xterm", configured: &disabled},
		{name: "environment overrides config", isTerminal: true, terminal: "xterm", configured: &disabled, environment: "enable", want: true},
		{name: "environment false disables", isTerminal: true, terminal: "xterm", configured: &enabled, environment: "off"},
		{name: "invalid environment keeps config", isTerminal: true, terminal: "xterm", configured: &disabled, environment: "maybe"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := clientEmojiEnabled(test.isTerminal, test.terminal, test.configured, test.environment, test.noColor); got != test.want {
				t.Fatalf("clientEmojiEnabled() = %t, want %t", got, test.want)
			}
		})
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
		{name: "NO_COLOR overrides CLI", cliMode: "yes", cliSet: true, configMode: "no", envMode: "no", noColor: "1", want: "no"},
		{name: "NO_COLOR overrides project environment", configMode: "no", envMode: "yes", noColor: "1", want: "no"},
		{name: "NO_COLOR overrides config", configMode: "yes", noColor: "1", want: "no"},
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

func TestParseClientColorAcceptsSharedBooleanValues(t *testing.T) {
	for _, test := range []struct {
		value string
		want  bool
	}{
		{value: "auto"},
		{value: "on", want: true},
		{value: "yes", want: true},
		{value: "enable", want: true},
		{value: "1", want: true},
		{value: "off", want: false},
		{value: "no", want: false},
		{value: "disable", want: false},
		{value: "0", want: false},
	} {
		if got, err := parseClientColor(test.value); err != nil || got != test.want {
			t.Errorf("parseClientColor(%q) = %t, %v; want %t", test.value, got, err, test.want)
		}
	}
	if _, err := parseClientColor("violet"); err == nil {
		t.Fatal("parseClientColor accepted an unsupported value")
	}
}

func TestTUIModelResizesAndNavigates(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "en"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	model := tuiModel{items: clientTUIMenuItems(), width: 80, height: 24}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 40, Height: 10})
	model = updated.(tuiModel)
	if model.width != 40 || model.height != 10 || model.sizeMode != terminal.SizeModeMinimal {
		t.Fatalf("terminal size = %dx%d, want 40x10", model.width, model.height)
	}
	if view := model.View().Content; !strings.Contains(view, clientT("menu.random")) {
		t.Fatalf("small terminal view omits the selected menu item: %q", view)
	}
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'j', Text: "j"})
	model = updated.(tuiModel)
	if model.selected != 1 {
		t.Fatalf("selected item = %d, want 1 after j", model.selected)
	}
}

func TestClientTUIMenuItemsUseTranslations(t *testing.T) {
	previousLanguage := activeClientLanguage
	t.Cleanup(func() { activeClientLanguage = previousLanguage })
	for _, language := range []string{"en", "es", "fr", "de", "it", "ar"} {
		activeClientLanguage = language
		items := clientTUIMenuItems()
		if len(items) != 10 || items[7] != clientT("menu.homepage") {
			t.Errorf("TUI menu for %s = %#v", language, items)
		}
		for index, item := range items {
			if strings.TrimSpace(item) == "" || strings.Contains(item, "cli.menu.") {
				t.Errorf("TUI menu item %d for %s = %q", index, language, item)
			}
		}
	}
}

func TestTUIRejectsTerminalNarrowerThanMinimum(t *testing.T) {
	previousLanguage := activeClientLanguage
	activeClientLanguage = "en"
	t.Cleanup(func() { activeClientLanguage = previousLanguage })

	model := tuiModel{width: tuiMinimumWidth - 1, height: 10}
	if view := model.viewContent(); !strings.Contains(view, "at least 20 terminal columns") {
		t.Fatalf("narrow terminal view = %q, want minimum-width error", view)
	}

	model.width = tuiMinimumWidth
	if view := model.viewContent(); strings.Contains(view, "at least 20 terminal columns") {
		t.Fatalf("minimum-width terminal view still shows error: %q", view)
	}
}

func TestTUIContentScreenSupportsPhoneFriendlyBackKey(t *testing.T) {
	model := tuiModel{content: "help content", status: "loaded"}
	updated, _ := model.Update(tea.KeyPressMsg{Code: 'b', Text: "b"})
	model = updated.(tuiModel)
	if model.content != "" || model.status != "" {
		t.Fatalf("back key left content screen active: content %q, status %q", model.content, model.status)
	}
}

func TestTUIModelMouseSelectsAndActivatesMenuItem(t *testing.T) {
	input := textinput.New()
	cfg := defaultClientConfig()
	cfg.TUI.Mouse = true
	model := tuiModel{
		config: cfg,
		items:  clientTUIMenuItems(), banner: "banner", width: 60, height: 16,
		sizeMode: terminal.SizeModeMinimal, input: input,
	}
	updated, _ := model.Update(tea.MouseClickMsg{X: 2, Y: 4, Button: tea.MouseLeft})
	model = updated.(tuiModel)
	if model.selected != 2 || !model.searching || model.inputCommand != "search" {
		t.Fatalf("mouse click state = selected %d, searching %t, command %q", model.selected, model.searching, model.inputCommand)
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
		_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"jokes","version":"1.0.0"}}`))
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cli.yml")
	cfg := defaultClientConfig()
	input := textinput.New()
	input.SetValue(server.URL)
	model := tuiModel{config: cfg, configPath: configPath, items: clientTUIMenuItems(), setup: true, input: input, setupSave: true}
	var cmd tea.Cmd
	for i := 0; i < 4; i++ {
		updated, next := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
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
		_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"jokes","version":"1.0.0"}}`))
	}))
	defer server.Close()
	configPath := filepath.Join(t.TempDir(), "cli.yml")
	cfg := defaultClientConfig()
	var output strings.Builder
	answers := strings.NewReader(server.URL + "\n\nn\ny\n")
	if err := runClientInlineSetup(cfg, configPath, answers, &output); err != nil {
		t.Fatalf("runClientInlineSetup() error = %v", err)
	}
	if !strings.Contains(output.String(), "Connected to jokes (1.0.0)") {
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
	updated, _ := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model = updated.(tuiModel)
	model.input.SetValue("read-token")
	updated, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
	model = updated.(tuiModel)
	if model.setupSave {
		t.Fatal("setup save choice remained enabled after n")
	}
	updated, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model = updated.(tuiModel)
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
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
			_, _ = w.Write([]byte(`{"ok":true,"data":{"name":"jokes","version":"1.0.0"}}`))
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

func TestPersistSuppliedClientTokenRequiresConfirmedValidity(t *testing.T) {
	oldToken := "own_" + strings.Repeat("A", 32)
	newToken := "adm_" + strings.Repeat("B", 32)
	tests := []struct {
		name       string
		configured string
		supplied   string
		check      func(string) (bool, error)
		wantSaved  bool
		wantToken  string
		wantChecks []string
	}{
		{
			name:      "empty config saves confirmed token",
			check:     func(value string) (bool, error) { return value == newToken, nil },
			wantSaved: true, wantToken: newToken, wantChecks: []string{newToken},
		},
		{
			name:       "valid configured token is preserved",
			configured: oldToken,
			check:      func(value string) (bool, error) { return value == oldToken, nil },
			wantToken:  oldToken, wantChecks: []string{oldToken},
		},
		{
			name:       "401 permits a validated replacement",
			configured: oldToken,
			check: func(value string) (bool, error) {
				return value == newToken, nil
			},
			wantSaved: true, wantToken: newToken, wantChecks: []string{oldToken, newToken},
		},
		{
			name:       "indeterminate old token check preserves config",
			configured: oldToken,
			check: func(string) (bool, error) {
				return false, errors.New("network unavailable")
			},
			wantToken: oldToken, wantChecks: []string{oldToken},
		},
		{
			name:       "invalid syntax is replaced after candidate validation",
			configured: "invalid-token",
			check:      func(value string) (bool, error) { return value == newToken, nil },
			wantSaved:  true, wantToken: newToken, wantChecks: []string{newToken},
		},
		{
			name:      "invalid supplied syntax is never checked or saved",
			supplied:  "invalid",
			check:     func(string) (bool, error) { t.Fatal("invalid token was checked"); return false, nil },
			wantToken: "",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := defaultClientConfig()
			config.Auth.Token = test.configured
			var checked []string
			check := func(value string) (bool, error) {
				checked = append(checked, value)
				return test.check(value)
			}
			supplied := test.supplied
			if supplied == "" {
				supplied = newToken
			}
			saved := persistSuppliedClientToken(&config, supplied, check)
			if saved != test.wantSaved || config.Auth.Token != test.wantToken || strings.Join(checked, ",") != strings.Join(test.wantChecks, ",") {
				t.Fatalf("saved=%t token=%q checks=%v; want saved=%t token=%q checks=%v", saved, config.Auth.Token, checked, test.wantSaved, test.wantToken, test.wantChecks)
			}
		})
	}
}

func TestCheckClientTokenDistinguishesInvalidFromIndeterminate(t *testing.T) {
	for _, test := range []struct {
		name      string
		status    int
		body      string
		wantValid bool
		wantError bool
	}{
		{name: "valid", status: http.StatusOK, body: `{"ok":true,"data":{"kind":"owner"}}`, wantValid: true},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"ok":false}`, wantValid: false},
		{name: "server failure", status: http.StatusServiceUnavailable, body: `{"ok":false}`, wantError: true},
		{name: "malformed success", status: http.StatusOK, body: `not-json`, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/prefix/api/v1/server/auth/check" {
					t.Errorf("validation path = %q", r.URL.Path)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer own_"+strings.Repeat("A", 32) {
					t.Errorf("Authorization = %q", got)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			defer server.Close()
			base, err := url.Parse(server.URL + "/prefix")
			if err != nil {
				t.Fatal(err)
			}
			valid, err := checkClientToken(context.Background(), base, "v1", "own_"+strings.Repeat("A", 32))
			if valid != test.wantValid || (err != nil) != test.wantError {
				t.Fatalf("checkClientToken() = %t, %v; want %t, error=%t", valid, err, test.wantValid, test.wantError)
			}
		})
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

func TestTUIHomepageMenuFetchesHomepageAPIData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/homepage" {
			t.Errorf("path = %q, want homepage endpoint", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"ok":true,"data":{"title":"Explore Jokes","description":"Browse the catalog"}}`))
	}))
	defer server.Close()
	menuItems := clientTUIMenuItems()
	if len(menuItems) < 8 || menuItems[7] != clientT("menu.homepage") {
		t.Fatalf("TUI menu does not include homepage at position 7: %v", menuItems)
	}
	cfg := defaultClientConfig()
	cfg.Server.Primary = server.URL
	model := tuiModel{config: cfg, items: menuItems, selected: 7}
	updated, command := model.activateSelection()
	updatedModel, ok := updated.(tuiModel)
	if !ok || !updatedModel.loading || command == nil {
		t.Fatalf("homepage selection state = %#v, command %v", updated, command)
	}
	result, ok := command().(tuiResultMsg)
	if !ok || result.err != nil || !strings.Contains(result.content, "Explore Jokes") {
		t.Fatalf("homepage menu result = %#v", result)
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
	t.Setenv("LC_MESSAGES", "de_DE.UTF-8")
	for _, test := range []struct {
		name, flagValue, configValue, lcAll, lang, want string
	}{
		{name: "flag wins", flagValue: "es", configValue: "de", lcAll: "fr_FR.UTF-8", want: "es"},
		{name: "config wins over environment", configValue: "de", lcAll: "fr_FR.UTF-8", want: "de"},
		{name: "LC_ALL wins when config is automatic", configValue: "auto", lcAll: "fr_FR.UTF-8", lang: "it_IT.UTF-8", want: "fr"},
		{name: "LANG is next", lang: "it_IT.UTF-8", want: "it"},
		{name: "unsupported explicit value falls back", flagValue: "unsupported", lcAll: "fr_FR.UTF-8", want: "en"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("LC_ALL", test.lcAll)
			t.Setenv("LANG", test.lang)
			if got := resolveClientLanguage(test.flagValue, test.configValue); got != test.want {
				t.Fatalf("resolveClientLanguage(%q, %q) = %q, want %q", test.flagValue, test.configValue, got, test.want)
			}
		})
	}
}

func TestClientUpdateVersionAndDiscoveryHelpers(t *testing.T) {
	for _, test := range []struct {
		value  string
		format clientVersionFormat
	}{
		{value: "v1.2.3", format: clientVersionStable},
		{value: "1.2.3+build.1", format: clientVersionStable},
		{value: "20261223170000-beta", format: clientVersionBetaTimestamp},
		{value: "1.2.3-beta", format: clientVersionBetaSemver},
		{value: "a1b2c3d", format: clientVersionDevel},
	} {
		if parsed, ok := parseClientVersion(test.value); !ok || parsed.format != test.format {
			t.Errorf("parseClientVersion(%q) = %#v, %t; want format %d", test.value, parsed, ok, test.format)
		}
	}
	for _, value := range []string{"", "devel", "1.2", "1.x.3", "01.2.3", "1.2.3-beta.1", "20260230000000-beta", "A1B2C3D"} {
		if _, ok := parseClientVersion(value); ok {
			t.Errorf("parseClientVersion(%q) accepted an invalid version", value)
		}
	}
	for _, test := range []struct {
		current string
		target  string
		want    bool
	}{
		{current: "1.2.3", target: "1.3.0", want: true},
		{current: "2.0.0", target: "1.9.9", want: false},
		{current: "1.2.3+one", target: "1.2.3+two", want: false},
		{current: "20261223160000-beta", target: "20261223170000-beta", want: true},
		{current: "20261223180000-beta", target: "20261223170000-beta", want: false},
		{current: "1.2.3-beta", target: "1.2.4-beta", want: true},
		{current: "1.2.4-beta", target: "1.2.3-beta", want: false},
		{current: "1.2.3", target: "20261223170000-beta", want: true},
		{current: "20261223170000-beta", target: "1.2.3-beta", want: true},
		{current: "a1b2c3d", target: "a1b2c3d", want: false},
		{current: "a1b2c3d", target: "b2c3d4e", want: true},
		{current: "devel", target: "1.2.3", want: true},
		{current: "invalid", target: "1.0.0", want: true},
		{current: "1.0.0", target: "invalid", want: false},
	} {
		if got := clientVersionRequiresUpdate(test.current, test.target); got != test.want {
			t.Errorf("clientVersionRequiresUpdate(%q, %q) = %t, want %t", test.current, test.target, got, test.want)
		}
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
