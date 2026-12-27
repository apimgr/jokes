package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	projectpath "github.com/apimgr/jokes/src/paths"
	"golang.org/x/term"
)

const maxClientUpdateSize = 512 << 20

var (
	stableClientVersionPattern = regexp.MustCompile(`^[vV]?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)
	betaSemverPattern          = regexp.MustCompile(`^[vV]?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-beta$`)
	develClientVersionPattern  = regexp.MustCompile(`^[0-9a-f]{7}$`)
)

type clientVersionFormat uint8

const (
	clientVersionStable clientVersionFormat = iota + 1
	clientVersionBetaTimestamp
	clientVersionBetaSemver
	clientVersionDevel
)

type parsedClientVersion struct {
	format    clientVersionFormat
	semver    [3]uint64
	timestamp time.Time
	commit    string
}

type clientUpdateInfo struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type clientAutodiscover struct {
	CLIVersions   map[string]clientUpdateInfo `json:"cli_versions"`
	CLIMinVersion string                      `json:"cli_min_version"`
	API           struct {
		CurrentVersion string `json:"current_version"`
	} `json:"api"`
}

func checkClientUpdate(cfg clientConfig, action string, stdout, stderr io.Writer) (bool, error) {
	server := strings.TrimSpace(cfg.Server.Primary)
	if server == "" {
		if action != "" {
			return true, clientError(78, errors.New(clientT("update.configure_server")))
		}
		return false, nil
	}
	if action != "" && action != "check" && action != "yes" {
		return true, clientError(2, errors.New(clientT("error.update_action")))
	}
	base, err := urlParseServer(server)
	if err != nil {
		if action != "" {
			return true, clientError(78, fmt.Errorf("update server URL: %w", err))
		}
		logClient("warn", "cli.update_discovery_failed", map[string]any{"error": err.Error()})
		return false, nil
	}
	serverRoot := *base
	base.Path = strings.TrimRight(base.Path, "/") + "/api/autodiscover"
	base.RawQuery = ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return updateDiscoveryFailure(cfg, action, stderr, err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	token := clientUpdateToken(cfg)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		return updateDiscoveryFailure(cfg, action, stderr, err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return updateDiscoveryFailure(cfg, action, stderr, err)
	}
	var envelope apiEnvelope
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return updateDiscoveryFailure(cfg, action, stderr, fmt.Errorf("autodiscover returned %s", response.Status))
	}
	if err := json.Unmarshal(body, &envelope); err != nil || !envelope.OK {
		if err == nil {
			err = fmt.Errorf("autodiscover returned an unsuccessful API envelope: %s", envelope.Message)
		}
		return updateDiscoveryFailure(cfg, action, stderr, err)
	}
	var discovery clientAutodiscover
	if err := json.Unmarshal(envelope.Data, &discovery); err != nil {
		return updateDiscoveryFailure(cfg, action, stderr, fmt.Errorf("decode autodiscover data: %w", err))
	}
	asset := discovery.CLIVersions[runtime.GOOS+"-"+runtime.GOARCH]
	current := effectiveVersion()
	available := asset.Version != "" && clientVersionRequiresUpdate(current, asset.Version)
	minimumRequired := discovery.CLIMinVersion != "" && clientVersionRequiresUpdate(current, discovery.CLIMinVersion)
	if minimumRequired {
		auditClient("cli.update_forced", map[string]any{"current_version": current, "minimum_version": discovery.CLIMinVersion, "os_arch": runtime.GOOS + "/" + runtime.GOARCH})
	}
	if action == "check" {
		if available {
			_, _ = fmt.Fprintln(stdout, clientTF("update.available", map[string]string{"version": asset.Version, "current": current}))
		} else {
			_, _ = fmt.Fprintln(stdout, clientTF("update.none", map[string]string{"version": current}))
		}
		return true, nil
	}
	if action == "yes" {
		if !available {
			if minimumRequired {
				return true, clientError(1, errors.New(clientTF("update.forced_unavailable", map[string]string{"minimum": discovery.CLIMinVersion})))
			}
			_, _ = fmt.Fprintln(stdout, clientTF("update.none", map[string]string{"version": current}))
			return true, nil
		}
		return true, installClientUpdate(context.Background(), cfg, &serverRoot, discovery.API.CurrentVersion, asset, stderr)
	}
	if minimumRequired && !available {
		return false, clientError(1, errors.New(clientTF("update.forced", map[string]string{"minimum": discovery.CLIMinVersion})))
	}
	if !available {
		return false, nil
	}
	stdinTerminal, stdoutTerminal := term.IsTerminal(int(os.Stdin.Fd())), term.IsTerminal(int(os.Stdout.Fd()))
	interactive := stdinTerminal && stdoutTerminal
	if shouldAutoInstallClientUpdate(cfg.Update.Auto, available, stdinTerminal, stdoutTerminal) {
		return true, installClientUpdate(context.Background(), cfg, &serverRoot, discovery.API.CurrentVersion, asset, stderr)
	}
	if shouldBlockForMinimumVersion(minimumRequired, interactive, cfg.Output.Quiet) {
		return false, clientError(1, errors.New(clientTF("update.forced", map[string]string{"minimum": discovery.CLIMinVersion})))
	}
	// Quiet mode skips the optional interactive update prompt. An explicitly
	// requested update action still reports its result to the caller.
	if cfg.Output.Quiet {
		return false, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return false, nil
	}
	_, _ = fmt.Fprint(stderr, clientTF("update.prompt", map[string]string{"version": asset.Version, "current": current})+" ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	confirmed := false
	for _, accepted := range strings.Split(clientT("update.accept_yes"), ",") {
		if strings.EqualFold(strings.TrimSpace(answer), strings.TrimSpace(accepted)) {
			confirmed = true
			break
		}
	}
	if !confirmed {
		if minimumRequired {
			return true, clientError(1, errors.New(clientTF("update.forced", map[string]string{"minimum": discovery.CLIMinVersion})))
		}
		return false, nil
	}
	return true, installClientUpdate(context.Background(), cfg, &serverRoot, discovery.API.CurrentVersion, asset, stderr)
}

func shouldAutoInstallClientUpdate(enabled, available, stdinTerminal, stdoutTerminal bool) bool {
	return enabled && available && (!stdinTerminal || !stdoutTerminal)
}

func shouldBlockForMinimumVersion(required, interactive, quiet bool) bool {
	return required && (!interactive || quiet)
}

func updateDiscoveryFailure(cfg clientConfig, action string, stderr io.Writer, err error) (bool, error) {
	if action != "" {
		return true, clientError(69, fmt.Errorf("check for CLI updates: %w", err))
	}
	logClient("warn", "cli.update_discovery_failed", map[string]any{"error": err.Error()})
	if stderr != nil && !cfg.Output.Quiet {
		_, _ = fmt.Fprintln(stderr, clientTF("update.warning", map[string]string{"error": err.Error()}))
	}
	return false, nil
}

func clientUpdateToken(cfg clientConfig) string {
	if token := strings.TrimSpace(os.Getenv("JOKES_TOKEN")); token != "" {
		return token
	}
	if token := strings.TrimSpace(cfg.Auth.Token); token != "" {
		return token
	}
	if strings.TrimSpace(cfg.Auth.TokenFile) != "" {
		data, err := os.ReadFile(resolveClientTokenFile(cfg.Auth.TokenFile))
		if err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	return ""
}

// clientVersionRequiresUpdate treats unknown and cross-format versions as requiring the published artifact.
func clientVersionRequiresUpdate(current, target string) bool {
	currentVersion, currentOK := parseClientVersion(current)
	targetVersion, targetOK := parseClientVersion(target)
	if !targetOK {
		return false
	}
	if !currentOK || currentVersion.format != targetVersion.format {
		return true
	}
	switch currentVersion.format {
	case clientVersionDevel:
		return currentVersion.commit != targetVersion.commit
	case clientVersionBetaTimestamp:
		return currentVersion.timestamp.Before(targetVersion.timestamp)
	case clientVersionStable, clientVersionBetaSemver:
		for index, currentPart := range currentVersion.semver {
			if currentPart != targetVersion.semver[index] {
				return currentPart < targetVersion.semver[index]
			}
		}
		return false
	default:
		return true
	}
}

func parseClientVersion(value string) (parsedClientVersion, bool) {
	value = strings.TrimSpace(value)
	if develClientVersionPattern.MatchString(value) {
		return parsedClientVersion{format: clientVersionDevel, commit: value}, true
	}
	if strings.HasSuffix(value, "-beta") {
		timestamp := strings.TrimSuffix(value, "-beta")
		if len(timestamp) == 14 {
			parsed, err := time.Parse("20060102150405", timestamp)
			if err == nil {
				return parsedClientVersion{format: clientVersionBetaTimestamp, timestamp: parsed}, true
			}
		}
		if betaSemverPattern.MatchString(value) {
			parts, ok := parseClientSemverParts(strings.TrimPrefix(strings.TrimPrefix(value, "v"), "V"), "-beta")
			if ok {
				return parsedClientVersion{format: clientVersionBetaSemver, semver: parts}, true
			}
		}
		return parsedClientVersion{}, false
	}
	if !stableClientVersionPattern.MatchString(value) {
		return parsedClientVersion{}, false
	}
	parts, ok := parseClientSemverParts(value, "")
	if !ok {
		return parsedClientVersion{}, false
	}
	return parsedClientVersion{format: clientVersionStable, semver: parts}, true
}

func parseClientSemverParts(value, suffix string) ([3]uint64, bool) {
	var parts [3]uint64
	value = strings.TrimPrefix(strings.TrimPrefix(value, "v"), "V")
	if suffix != "" {
		value = strings.TrimSuffix(value, suffix)
	} else if metadata := strings.IndexByte(value, '+'); metadata >= 0 {
		value = value[:metadata]
	}
	components := strings.Split(value, ".")
	if len(components) != len(parts) {
		return parts, false
	}
	for index, component := range components {
		parsed, err := strconv.ParseUint(component, 10, 64)
		if err != nil {
			return [3]uint64{}, false
		}
		parts[index] = parsed
	}
	return parts, true
}

func clientBinaryDownloadURL(serverRoot *url.URL, apiVersion, filename string) (*url.URL, error) {
	apiVersion = strings.TrimSpace(apiVersion)
	if !strings.HasPrefix(apiVersion, "v") || len(apiVersion) < 2 {
		return nil, errors.New("autodiscover returned an invalid API version")
	}
	for _, digit := range apiVersion[1:] {
		if digit < '0' || digit > '9' {
			return nil, errors.New("autodiscover returned an invalid API version")
		}
	}
	if filename == "" || filepath.Base(filename) != filename || strings.ContainsAny(filename, `/\\`) {
		return nil, errors.New("invalid client binary filename")
	}
	result := *serverRoot
	result.Path = strings.TrimRight(serverRoot.Path, "/") + "/api/" + apiVersion + "/cli/binaries/" + url.PathEscape(filename)
	result.RawQuery = ""
	result.Fragment = ""
	return &result, nil
}

func installClientUpdate(ctx context.Context, cfg clientConfig, serverRoot *url.URL, apiVersion string, asset clientUpdateInfo, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if len(asset.SHA256) != sha256.Size*2 {
		auditClient("cli.update_checksum_invalid", map[string]any{"version": asset.Version, "os_arch": runtime.GOOS + "/" + runtime.GOARCH})
		return errors.New(clientT("update.checksum_invalid"))
	}
	if _, err := hex.DecodeString(asset.SHA256); err != nil {
		auditClient("cli.update_checksum_invalid", map[string]any{"version": asset.Version, "os_arch": runtime.GOOS + "/" + runtime.GOARCH})
		return errors.New(clientT("update.checksum_invalid"))
	}
	apiVersion = strings.TrimSpace(apiVersion)
	binaryName := "jokes-cli-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	downloadURL, err := clientBinaryDownloadURL(serverRoot, apiVersion, binaryName)
	if err != nil {
		return fmt.Errorf("build CLI update URL: %w", err)
	}
	if downloadURL.Scheme != "https" {
		return errors.New(clientT("update.insecure"))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL.String(), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/octet-stream")
	request.Header.Set("User-Agent", "jokes-cli/"+effectiveVersion())
	if token := clientUpdateToken(cfg); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := (&http.Client{Timeout: 5 * time.Minute}).Do(request)
	if err != nil {
		return fmt.Errorf("download CLI update: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return errors.New(clientTF("update.download_failed", map[string]string{"status": response.Status}))
	}
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.Scheme != "https" {
		return errors.New(clientT("update.redirect_insecure"))
	}
	if response.ContentLength > maxClientUpdateSize {
		return errors.New(clientT("update.too_large"))
	}
	tempRoot := filepath.Join(projectpath.GetProjectTempDir(), "runs")
	if err := os.MkdirAll(tempRoot, 0o700); err != nil {
		return fmt.Errorf("create CLI update temp root: %w", err)
	}
	tempDir, err := os.MkdirTemp(tempRoot, projectpath.GetInternalName()+"-cli-update-")
	if err != nil {
		return fmt.Errorf("create CLI update temp directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	if err := os.Chmod(tempDir, 0o700); err != nil {
		return err
	}
	stagedPath := filepath.Join(tempDir, "cli.update.tmp")
	file, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create staged CLI update: %w", err)
	}
	hasher := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), io.LimitReader(response.Body, maxClientUpdateSize+1))
	if copyErr == nil && written > maxClientUpdateSize {
		copyErr = errors.New(clientT("update.too_large"))
	}
	if copyErr == nil {
		copyErr = file.Sync()
	}
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("stage CLI update: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close staged CLI update: %w", closeErr)
	}
	actual := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(actual, asset.SHA256) {
		auditClient("cli.update_checksum_invalid", map[string]any{"version": asset.Version, "os_arch": runtime.GOOS + "/" + runtime.GOARCH, "expected_sha256": strings.ToLower(asset.SHA256), "actual_sha256": actual})
		return errors.New(clientT("update.checksum_invalid"))
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve installed CLI path: %w", err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return fmt.Errorf("resolve installed CLI path: %w", err)
	}
	if err := replaceClientBinary(executable, stagedPath); err != nil {
		if os.IsPermission(err) {
			return fmt.Errorf("you do not have permission to update %s; ask your admin or move the binary to a writable path: %w", executable, err)
		}
		return fmt.Errorf("replace CLI binary %s: %w", executable, err)
	}
	if err := os.Setenv("JOKES_CLI_UPDATE_OLD_VERSION", effectiveVersion()); err != nil {
		return fmt.Errorf("prepare update completion audit: %w", err)
	}
	if err := os.Setenv("JOKES_CLI_UPDATE_NEW_VERSION", asset.Version); err != nil {
		_ = os.Unsetenv("JOKES_CLI_UPDATE_OLD_VERSION")
		return fmt.Errorf("prepare update completion audit: %w", err)
	}
	if stderr != nil {
		_, _ = fmt.Fprintln(stderr, clientTF("update.restarting", map[string]string{"version": asset.Version}))
	}
	return restartClientBinary()
}

func recordClientRestartedUpdate() {
	oldVersion := strings.TrimSpace(os.Getenv("JOKES_CLI_UPDATE_OLD_VERSION"))
	newVersion := strings.TrimSpace(os.Getenv("JOKES_CLI_UPDATE_NEW_VERSION"))
	if oldVersion == "" || newVersion == "" {
		return
	}
	_ = os.Unsetenv("JOKES_CLI_UPDATE_OLD_VERSION")
	_ = os.Unsetenv("JOKES_CLI_UPDATE_NEW_VERSION")
	auditClient("cli.update_completed", map[string]any{"old_version": oldVersion, "new_version": newVersion, "os_arch": runtime.GOOS + "/" + runtime.GOARCH})
}
