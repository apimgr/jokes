// Package update checks GitHub releases and safely stages verified binaries.
package update

import (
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

	"github.com/apimgr/jokes/src/common/outbound"
)

const (
	DefaultOwner  = "apimgr"
	DefaultRepo   = "jokes"
	maxAPIBytes   = 16 << 20
	maxBinarySize = 512 << 20
)

var stableTag = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)$`)

type Asset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type Release struct {
	TagName     string    `json:"tag_name"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []Asset   `json:"assets"`
}

type CheckOptions struct {
	Owner      string
	Repository string
	Current    string
	Branch     string
	BuildEpoch int64
	DeferDays  int
	Scheduled  bool
	Now        time.Time
	HTTPClient *http.Client
}

type StagedUpdate struct {
	Version string    `json:"version"`
	SHA256  string    `json:"sha256"`
	BuildAt time.Time `json:"build_at"`
	Binary  string    `json:"binary"`
}

type Client struct {
	Owner      string
	Repository string
	HTTP       *http.Client
	APIBase    string
}

func NewClient(owner, repository string, httpClient *http.Client) *Client {
	if strings.TrimSpace(owner) == "" {
		owner = DefaultOwner
	}
	if strings.TrimSpace(repository) == "" {
		repository = DefaultRepo
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{Owner: owner, Repository: repository, HTTP: httpClient, APIBase: "https://api.github.com"}
}

// CheckForUpdate returns the newest eligible release newer than the running build.
// Scheduled checks apply defer_days; manual checks intentionally ignore it.
func (client *Client) CheckForUpdate(ctx context.Context, options CheckOptions) (*Release, error) {
	if client == nil {
		return nil, errors.New("update client is nil")
	}
	if options.Owner != "" {
		client.Owner = options.Owner
	}
	if options.Repository != "" {
		client.Repository = options.Repository
	}
	branch, err := normalizeBranch(options.Branch)
	if err != nil {
		return nil, err
	}
	if options.DeferDays < 0 || options.DeferDays > 365 {
		return nil, errors.New("update defer_days must be between 0 and 365")
	}
	if options.Now.IsZero() {
		options.Now = time.Now().UTC()
	}
	if options.HTTPClient != nil {
		client.HTTP = options.HTTPClient
	}
	releases, err := client.releases(ctx)
	if err != nil {
		return nil, err
	}
	for i := range releases {
		release := releases[i]
		if !releaseMatchesBranch(release, branch) || !newerRelease(release, releases, options) {
			continue
		}
		if options.Scheduled && branch != "devel" && options.DeferDays > 0 && options.Now.Sub(release.PublishedAt) < time.Duration(options.DeferDays)*24*time.Hour {
			continue
		}
		return &release, nil
	}
	return nil, nil
}

func (client *Client) releases(ctx context.Context) ([]Release, error) {
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return nil, fmt.Errorf("route release lookup through configured outbound network: %w", err)
	}
	base := strings.TrimRight(client.APIBase, "/")
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases?per_page=100", base, client.Owner, client.Repository)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("query GitHub releases: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub releases API returned HTTP %d", response.StatusCode)
	}
	limited := io.LimitReader(response.Body, maxAPIBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read GitHub releases: %w", err)
	}
	if len(body) > maxAPIBytes {
		return nil, errors.New("GitHub releases response exceeds size limit")
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("decode GitHub releases: %w", err)
	}
	return releases, nil
}

func (client *Client) DownloadAndStage(ctx context.Context, release *Release, dataDir string) (*StagedUpdate, error) {
	if release == nil {
		return nil, errors.New("release is required")
	}
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("data directory is required")
	}
	assetName := binaryAssetName()
	var binaryURL, checksumURL string
	for _, asset := range release.Assets {
		if asset.Name == assetName {
			binaryURL = asset.BrowserDownloadURL
		}
		if asset.Name == "sha256.txt" {
			checksumURL = asset.BrowserDownloadURL
		}
	}
	if binaryURL == "" {
		return nil, fmt.Errorf("release %s has no binary for %s/%s", release.TagName, runtime.GOOS, runtime.GOARCH)
	}
	if checksumURL == "" {
		return nil, fmt.Errorf("release %s has no mandatory sha256.txt", release.TagName)
	}
	checksumText, err := client.downloadText(ctx, checksumURL, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("download release checksum: %w", err)
	}
	expected, err := checksumFor(checksumText, assetName)
	if err != nil {
		return nil, err
	}
	stageDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("create update staging directory: %w", err)
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("secure update staging directory: %w", err)
	}
	name := "jokes.new"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binaryPath := filepath.Join(stageDir, name)
	for _, path := range []string{binaryPath, filepath.Join(stageDir, "staged.json")} {
		if _, err := os.Lstat(path); err == nil {
			return nil, errors.New("an update is already staged")
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	actual, err := client.downloadBinary(ctx, binaryURL, expected, binaryPath)
	if err != nil {
		return nil, fmt.Errorf("download verified release binary: %w", err)
	}
	staged := &StagedUpdate{Version: release.TagName, SHA256: actual, BuildAt: release.PublishedAt.UTC(), Binary: name}
	metadata, err := json.Marshal(staged)
	if err != nil {
		_ = os.Remove(binaryPath)
		return nil, err
	}
	if err := writeAtomic(filepath.Join(stageDir, "staged.json"), metadata, 0o600); err != nil {
		_ = os.Remove(binaryPath)
		return nil, err
	}
	return staged, nil
}

func (client *Client) downloadBinary(ctx context.Context, rawURL, expectedHash, destination string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return "", errors.New("release asset URL must use HTTPS")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: 5 * time.Minute}
	}
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return "", fmt.Errorf("route release download through configured outbound network: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.Scheme != "https" {
		return "", errors.New("release asset redirected away from HTTPS")
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release asset returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > maxBinarySize {
		return "", errors.New("release binary exceeds size limit")
	}
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".download-*")
	if err != nil {
		return "", fmt.Errorf("create staged binary: %w", err)
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", err
	}
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(temporary, digest), io.LimitReader(response.Body, maxBinarySize+1))
	if err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("stream release binary: %w", err)
	}
	if written > maxBinarySize {
		_ = temporary.Close()
		return "", errors.New("release binary exceeds size limit")
	}
	actual := hex.EncodeToString(digest.Sum(nil))
	if !strings.EqualFold(actual, expectedHash) {
		_ = temporary.Close()
		return "", fmt.Errorf("release binary checksum mismatch: expected %s, got %s", expectedHash, actual)
	}
	if err := temporary.Chmod(0o755); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return "", fmt.Errorf("publish staged binary: %w", err)
	}
	return actual, nil
}

func LoadStaged(dataDir string) (*StagedUpdate, string, error) {
	stageDir := filepath.Join(dataDir, "update")
	metadata, err := os.ReadFile(filepath.Join(stageDir, "staged.json"))
	if err != nil {
		return nil, "", fmt.Errorf("read staged update metadata: %w", err)
	}
	var staged StagedUpdate
	if err := json.Unmarshal(metadata, &staged); err != nil {
		return nil, "", fmt.Errorf("decode staged update metadata: %w", err)
	}
	if staged.Binary != "jokes.new" && staged.Binary != "jokes.new.exe" {
		return nil, "", errors.New("staged update has an invalid binary name")
	}
	expectedName := "jokes.new"
	if runtime.GOOS == "windows" {
		expectedName += ".exe"
	}
	if staged.Binary != expectedName {
		return nil, "", errors.New("staged update binary does not match this platform")
	}
	if len(staged.SHA256) != sha256.Size*2 {
		return nil, "", errors.New("staged update has an invalid checksum")
	}
	if _, err := hex.DecodeString(staged.SHA256); err != nil {
		return nil, "", errors.New("staged update has an invalid checksum")
	}
	return &staged, filepath.Join(stageDir, staged.Binary), nil
}

// ApplyStaged verifies the staged binary against the official release checksum
// before replacing the current binary. The caller must have started elevated.
func ApplyStaged(ctx context.Context, client *Client, dataDir, currentPath, currentVersion string, currentBuildEpoch int64, startedElevated bool) (*StagedUpdate, error) {
	if !startedElevated {
		return nil, errors.New("staged updates may only be applied by a process started with installation privileges")
	}
	if client == nil {
		return nil, errors.New("update client is required to verify a staged update")
	}
	stageDir := filepath.Join(dataDir, "update")
	staged, stagedPath, err := LoadStaged(dataDir)
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, err
	}
	expected, err := client.releaseChecksum(ctx, staged.Version, staged.Binary)
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, fmt.Errorf("verify staged update against official release: %w", err)
	}
	actual, err := fileSHA256(stagedPath)
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, err
	}
	if !strings.EqualFold(actual, expected) {
		_ = os.RemoveAll(stageDir)
		return nil, errors.New("staged update checksum does not match the official release")
	}
	newer := newerThanCurrent(staged.Version, currentVersion, currentBuildEpoch)
	_, stagedIsStable := semverParts(staged.Version)
	_, currentIsStable := semverParts(currentVersion)
	if !stagedIsStable || !currentIsStable {
		newer = staged.BuildAt.Unix() > currentBuildEpoch
	}
	if !newer {
		_ = os.RemoveAll(stageDir)
		return nil, errors.New("staged update is not newer than the running version")
	}
	resolved, err := filepath.EvalSymlinks(currentPath)
	if err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, fmt.Errorf("resolve current executable: %w", err)
	}
	if err := replaceBinary(resolved, stagedPath); err != nil {
		_ = os.RemoveAll(stageDir)
		return nil, err
	}
	if err := os.RemoveAll(stageDir); err != nil {
		return nil, fmt.Errorf("remove applied update staging files: %w", err)
	}
	return staged, nil
}

func (client *Client) releaseChecksum(ctx context.Context, version, assetName string) (string, error) {
	if client == nil {
		return "", errors.New("update client is nil")
	}
	apiURL, err := url.Parse(strings.TrimRight(client.APIBase, "/"))
	if err != nil || apiURL.Scheme != "https" || apiURL.Host == "" {
		return "", errors.New("official release API must use HTTPS")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return "", fmt.Errorf("route official release verification through configured outbound network: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", strings.TrimRight(client.APIBase, "/"), url.PathEscape(client.Owner), url.PathEscape(client.Repository), url.PathEscape(version))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := httpClient.Do(request)
	if err != nil {
		return "", fmt.Errorf("fetch official release metadata: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.Scheme != "https" {
		return "", errors.New("official release metadata redirected away from HTTPS")
	}
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("official release metadata returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAPIBytes+1))
	if err != nil {
		return "", fmt.Errorf("read official release metadata: %w", err)
	}
	if len(body) > maxAPIBytes {
		return "", errors.New("official release metadata exceeds size limit")
	}
	var release Release
	if err := json.Unmarshal(body, &release); err != nil {
		return "", fmt.Errorf("decode official release metadata: %w", err)
	}
	if release.TagName != version {
		return "", errors.New("official release tag does not match staged version")
	}
	var checksumURL string
	for _, asset := range release.Assets {
		if asset.Name == "sha256.txt" {
			checksumURL = asset.BrowserDownloadURL
			break
		}
	}
	if checksumURL == "" {
		return "", errors.New("official release has no mandatory sha256.txt")
	}
	checksumText, err := client.downloadText(ctx, checksumURL, 1<<20)
	if err != nil {
		return "", fmt.Errorf("fetch official release checksum: %w", err)
	}
	return checksumFor(checksumText, assetName)
}

// RestartService delegates to the current platform's service manager.
func RestartService(ctx context.Context, serviceName string) error {
	return restartService(ctx, serviceName)
}

func (client *Client) downloadText(ctx context.Context, url string, max int64) (string, error) {
	data, err := client.downloadBytes(ctx, url, max)
	return string(data), err
}

func (client *Client) downloadBytes(ctx context.Context, rawURL string, max int64) ([]byte, error) {
	if !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return nil, errors.New("release asset URL must use HTTPS")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return nil, fmt.Errorf("route release asset download through configured outbound network: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.Scheme != "https" {
		return nil, errors.New("release asset redirected away from HTTPS")
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release asset returned HTTP %d", response.StatusCode)
	}
	if response.ContentLength > max {
		return nil, errors.New("release asset exceeds size limit")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errors.New("release asset exceeds size limit")
	}
	return data, nil
}

func checksumFor(content, assetName string) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != assetName {
			continue
		}
		if len(fields[0]) != sha256.Size*2 {
			return "", errors.New("release checksum has an invalid SHA256 value")
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return "", errors.New("release checksum has an invalid SHA256 value")
		}
		return strings.ToLower(fields[0]), nil
	}
	return "", fmt.Errorf("release checksum file has no entry for %s", assetName)
}

func binaryAssetName() string {
	name := "jokes-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func normalizeBranch(branch string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "", "stable":
		return "stable", nil
	case "beta":
		return "beta", nil
	case "devel", "daily", "rolling", "dev", "development":
		return "devel", nil
	default:
		return "", fmt.Errorf("unsupported update branch %q", branch)
	}
}

func releaseMatchesBranch(release Release, branch string) bool {
	if stableTag.MatchString(strings.TrimPrefix(release.TagName, "v")) && !release.Prerelease {
		return true
	}
	if branch == "stable" {
		return false
	}
	if branch == "beta" {
		return release.Prerelease && strings.HasSuffix(release.TagName, "-beta")
	}
	return release.Prerelease && (strings.HasSuffix(release.TagName, "-beta") || release.TagName == "devel")
}

func newerThanCurrent(releaseVersion, currentVersion string, buildEpoch int64) bool {
	if releaseVersion == "devel" {
		return releaseVersion == "devel" && buildEpoch > 0
	}
	if currentVersion == "devel" {
		return false
	}
	if releaseVersion == currentVersion || strings.TrimPrefix(releaseVersion, "v") == strings.TrimPrefix(currentVersion, "v") {
		return false
	}
	releaseParts, releaseOK := semverParts(releaseVersion)
	currentParts, currentOK := semverParts(currentVersion)
	if releaseOK && currentOK {
		for i := range releaseParts {
			if releaseParts[i] != currentParts[i] {
				return releaseParts[i] > currentParts[i]
			}
		}
		return false
	}
	return true
}

func newerRelease(release Release, all []Release, options CheckOptions) bool {
	if release.TagName == options.Current || strings.TrimPrefix(release.TagName, "v") == strings.TrimPrefix(options.Current, "v") {
		return false
	}
	if release.TagName == "devel" {
		return release.PublishedAt.Unix() > options.BuildEpoch
	}
	if releaseParts, releaseOK := semverParts(release.TagName); releaseOK {
		if currentParts, currentOK := semverParts(options.Current); currentOK {
			for i := range releaseParts {
				if releaseParts[i] != currentParts[i] {
					return releaseParts[i] > currentParts[i]
				}
			}
			return false
		}
	}
	for _, current := range all {
		if current.TagName == options.Current || strings.TrimPrefix(current.TagName, "v") == strings.TrimPrefix(options.Current, "v") {
			return release.PublishedAt.After(current.PublishedAt)
		}
	}
	return options.BuildEpoch > 0 && release.PublishedAt.Unix() > options.BuildEpoch
}

func semverParts(version string) ([3]uint64, bool) {
	var parts [3]uint64
	matches := stableTag.FindStringSubmatch(version)
	if matches == nil {
		return parts, false
	}
	for i := 0; i < 3; i++ {
		value, err := strconv.ParseUint(matches[i+1], 10, 64)
		if err != nil {
			return parts, false
		}
		parts[i] = value
	}
	return parts, true
}

func writeAtomic(destination string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".update-*")
	if err != nil {
		return fmt.Errorf("create staged update file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, destination); err != nil {
		return fmt.Errorf("publish staged update file: %w", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
