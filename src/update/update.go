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

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/outbound"
)

const (
	DefaultOwner  = "apimgr"
	DefaultRepo   = "jokes"
	maxAPIBytes   = 16 << 20
	maxBinarySize = 512 << 20
)

var (
	stableTag = regexp.MustCompile(`^[vV]?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	betaTag   = regexp.MustCompile(`^[vV]?([0-9]{14}|(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*))-beta$`)
)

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
	Defer      time.Duration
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
// Scheduled checks apply Defer; manual checks intentionally ignore it.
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
	branch, err := NormalizeBranch(options.Branch)
	if err != nil {
		return nil, err
	}
	if options.Defer < 0 {
		return nil, errors.New("update defer must not be negative")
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
	var stableCandidate, betaCandidate, develCandidate *Release
	var develCandidates []Release
	for i := range releases {
		release := releases[i]
		if !releaseMatchesBranch(release, branch) || !newerRelease(release, releases, options) {
			continue
		}
		if options.Scheduled && branch != "devel" && options.Defer > 0 && options.Now.Sub(release.PublishedAt) < options.Defer {
			continue
		}
		candidate := release
		if branch == "devel" {
			develCandidates = append(develCandidates, candidate)
		}
		switch {
		case stableTag.MatchString(release.TagName):
			if stableCandidate == nil || compareSemver(release.TagName, stableCandidate.TagName) > 0 {
				stableCandidate = &candidate
			}
		case release.TagName == "devel":
			if develCandidate == nil || release.PublishedAt.After(develCandidate.PublishedAt) {
				develCandidate = &candidate
			}
		default:
			if betaCandidate == nil || compareBetaReleases(release, *betaCandidate) > 0 {
				betaCandidate = &candidate
			}
		}
	}
	switch branch {
	case "stable":
		return stableCandidate, nil
	case "beta":
		if stableCandidate == nil {
			return betaCandidate, nil
		}
		if betaCandidate == nil || stableCandidate.PublishedAt.After(betaCandidate.PublishedAt) || stableCandidate.PublishedAt.Equal(betaCandidate.PublishedAt) {
			return stableCandidate, nil
		}
		return betaCandidate, nil
	default:
		var selected *Release
		for index := range develCandidates {
			candidate := develCandidates[index]
			if selected == nil || candidate.PublishedAt.After(selected.PublishedAt) {
				selected = &candidate
			}
		}
		return selected, nil
	}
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
	stageInfo, err := os.Lstat(stageDir)
	if err != nil || !stageInfo.IsDir() || stageInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("update staging path must be a real directory")
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		return nil, fmt.Errorf("secure update staging directory: %w", err)
	}
	name := "jokes.new"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binaryPath := filepath.Join(stageDir, name)
	versionPath := filepath.Join(stageDir, "jokes.new.version")
	digestPath := filepath.Join(stageDir, "jokes.new.sha256")
	for _, path := range []string{binaryPath, versionPath, digestPath} {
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
	if err := writeAtomic(digestPath, []byte(actual+"  "+name+"\n"), 0o600); err != nil {
		_ = os.Remove(binaryPath)
		return nil, err
	}
	if err := writeAtomic(versionPath, []byte(release.TagName+"\n"), 0o600); err != nil {
		_ = os.Remove(binaryPath)
		_ = os.Remove(digestPath)
		return nil, err
	}
	return staged, nil
}

func (client *Client) downloadBinary(ctx context.Context, rawURL, expectedHash, destination string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(rawURL), "https://") {
		return "", errors.New("release asset URL must use HTTPS")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{}
	}
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return "", fmt.Errorf("route release download through configured outbound network: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	response, err := commonhttputil.DoTransfer(ctx, httpClient, request)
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
	selectorPath := filepath.Join(stageDir, "jokes.new.version")
	metadata, err := readVersionSelector(stageDir, selectorPath)
	if err != nil {
		return nil, "", fmt.Errorf("read staged update version selector: %w", err)
	}
	if len(metadata) == 0 || len(metadata) > 64 || strings.Count(string(metadata), "\n") > 1 {
		return nil, "", errors.New("staged update version selector has an invalid size")
	}
	version := strings.TrimSuffix(string(metadata), "\n")
	if version == "" || strings.TrimSpace(version) != version || strings.ContainsAny(version, "\\/\x00\r\n") {
		return nil, "", errors.New("staged update version selector is invalid")
	}
	expectedName := "jokes.new"
	if runtime.GOOS == "windows" {
		expectedName += ".exe"
	}
	if !validVersionSelector(version) {
		return nil, "", errors.New("staged update version selector does not match a supported channel format")
	}
	return &StagedUpdate{Version: version, Binary: expectedName}, filepath.Join(stageDir, expectedName), nil
}

func validVersionSelector(version string) bool {
	if stableTag.MatchString(version) {
		return true
	}
	return betaTag.MatchString(version) || version == "devel"
}

// VersionMatchesBranch reports whether version belongs to a configured update channel.
func VersionMatchesBranch(version, branch string) bool {
	branch, err := NormalizeBranch(branch)
	if err != nil {
		return false
	}
	if stableTag.MatchString(version) {
		return true
	}
	if branch == "stable" {
		return false
	}
	if strings.HasSuffix(version, "-beta") && validVersionSelector(version) {
		return true
	}
	return branch == "devel" && version == "devel"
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
	if _, err := os.Lstat(pendingPath(currentPath)); err == nil {
		return nil, errors.New("an update is already pending readiness or recovery")
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("inspect pending update record: %w", err)
	}
	stageDir := filepath.Join(dataDir, "update")
	staged, stagedPath, err := LoadStaged(dataDir)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, err
	}
	protected, err := copyVerifiedStageToInstall(stageDir, stagedPath, currentPath)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, err
	}
	defer func() { _ = os.Remove(protected) }()
	release, err := client.releaseMetadata(ctx, staged.Version)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, fmt.Errorf("verify staged update against official release: %w", err)
	}
	if release == nil || release.TagName != staged.Version {
		removeStageFiles(stageDir)
		return nil, errors.New("staged update has no matching official release")
	}
	staged.BuildAt = release.PublishedAt.UTC()
	expected, err := releaseChecksumForAsset(ctx, client, release, staged.Binary)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, fmt.Errorf("verify staged update against official release: %w", err)
	}
	actual, err := fileSHA256(protected)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, err
	}
	if !strings.EqualFold(actual, expected) {
		removeStageFiles(stageDir)
		return nil, errors.New("staged update checksum does not match the official release")
	}
	var currentRelease *Release
	if requiresReleaseTimestampComparison(staged.Version, currentVersion) && currentVersion != "devel" {
		currentRelease, err = client.releaseMetadata(ctx, currentVersion)
		if err != nil {
			removeStageFiles(stageDir)
			return nil, fmt.Errorf("read running release metadata: %w", err)
		}
	}
	currentReleases := []Release(nil)
	if currentRelease != nil {
		currentReleases = append(currentReleases, *currentRelease)
	}
	newer := newerRelease(*release, currentReleases, CheckOptions{Current: currentVersion, BuildEpoch: currentBuildEpoch})
	if !newer {
		removeStageFiles(stageDir)
		return nil, errors.New("staged update is not newer than the running version")
	}
	resolved, err := filepath.EvalSymlinks(currentPath)
	if err != nil {
		removeStageFiles(stageDir)
		return nil, fmt.Errorf("resolve current executable: %w", err)
	}
	if err := beginPendingReplacement(resolved, protected, currentVersion, staged.Version); err != nil {
		removeStageFiles(stageDir)
		return nil, err
	}
	removeStageFiles(stageDir)
	return staged, nil
}

func removeStageFiles(stageDir string) {
	info, err := os.Lstat(stageDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	for _, name := range []string{"jokes.new", "jokes.new.exe", "jokes.new.version", "staged.json", "jokes.new.sha256"} {
		_ = os.Remove(filepath.Join(stageDir, name))
	}
}

// DiscardStaged removes only the known update staging entries from a real directory.
func DiscardStaged(dataDir string) { removeStageFiles(filepath.Join(dataDir, "update")) }

func (client *Client) releaseMetadata(ctx context.Context, version string) (*Release, error) {
	if client == nil {
		return nil, errors.New("update client is nil")
	}
	apiURL, err := url.Parse(strings.TrimRight(client.APIBase, "/"))
	if err != nil || apiURL.Scheme != "https" || apiURL.Host == "" {
		return nil, errors.New("official release API must use HTTPS")
	}
	if client.HTTP == nil {
		client.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	httpClient, err := outbound.Client(client.HTTP)
	if err != nil {
		return nil, fmt.Errorf("route official release verification through configured outbound network: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s/releases/tags/%s", strings.TrimRight(client.APIBase, "/"), url.PathEscape(client.Owner), url.PathEscape(client.Repository), url.PathEscape(version))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch official release metadata: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.Request == nil || response.Request.URL == nil || response.Request.URL.Scheme != "https" {
		return nil, errors.New("official release metadata redirected away from HTTPS")
	}
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("official release metadata returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxAPIBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read official release metadata: %w", err)
	}
	if len(body) > maxAPIBytes {
		return nil, errors.New("official release metadata exceeds size limit")
	}
	var release Release
	if err := json.Unmarshal(body, &release); err != nil {
		return nil, fmt.Errorf("decode official release metadata: %w", err)
	}
	if release.TagName != version {
		return nil, errors.New("official release tag does not match staged version")
	}
	return &release, nil
}

func releaseChecksumForAsset(ctx context.Context, client *Client, release *Release, assetName string) (string, error) {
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
	response, err := commonhttputil.DoTransfer(ctx, httpClient, request)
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

// NormalizeBranch accepts only the supported update channels.
func NormalizeBranch(branch string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "", "stable":
		return "stable", nil
	case "beta":
		return "beta", nil
	case "devel":
		return "devel", nil
	default:
		return "", fmt.Errorf("unsupported update branch %q", branch)
	}
}

func releaseMatchesBranch(release Release, branch string) bool {
	if stableTag.MatchString(release.TagName) && !release.Prerelease {
		return true
	}
	if branch == "stable" {
		return false
	}
	if branch == "beta" {
		return release.Prerelease && betaTag.MatchString(release.TagName)
	}
	return release.Prerelease && (betaTag.MatchString(release.TagName) || release.TagName == "devel")
}

func newerRelease(release Release, all []Release, options CheckOptions) bool {
	if release.TagName != "devel" && normalizeVersionTag(release.TagName) == normalizeVersionTag(options.Current) {
		return false
	}
	if release.TagName == "devel" {
		for _, current := range all {
			if options.Current != "devel" && normalizeVersionTag(current.TagName) == normalizeVersionTag(options.Current) {
				return release.PublishedAt.After(current.PublishedAt.Add(time.Hour))
			}
		}
		return options.BuildEpoch > 0 && release.PublishedAt.After(buildTime(options.BuildEpoch).Add(time.Hour))
	}
	if comparison, comparable := compareSameReleaseFormat(release.TagName, options.Current); comparable {
		return comparison > 0
	}
	for _, current := range all {
		if options.Current != "devel" && normalizeVersionTag(current.TagName) == normalizeVersionTag(options.Current) {
			threshold := current.PublishedAt
			return release.PublishedAt.After(threshold)
		}
	}
	threshold := buildTime(options.BuildEpoch)
	return options.BuildEpoch > 0 && release.PublishedAt.After(threshold)
}

func compareBetaReleases(left, right Release) int {
	leftMatch := betaTag.FindStringSubmatch(left.TagName)
	rightMatch := betaTag.FindStringSubmatch(right.TagName)
	if leftMatch != nil && rightMatch != nil {
		leftTimestamp := len(leftMatch[1]) == 14
		rightTimestamp := len(rightMatch[1]) == 14
		if leftTimestamp && rightTimestamp {
			return strings.Compare(leftMatch[1], rightMatch[1])
		}
		if !leftTimestamp && !rightTimestamp {
			return compareSemver(strings.TrimSuffix(left.TagName, "-beta"), strings.TrimSuffix(right.TagName, "-beta"))
		}
	}
	return compareTimes(left.PublishedAt, right.PublishedAt)
}

func compareTimes(left, right time.Time) int {
	if left.Before(right) {
		return -1
	}
	if left.After(right) {
		return 1
	}
	return 0
}

func compareSameReleaseFormat(left, right string) (int, bool) {
	leftParts, leftStable := semverParts(left)
	rightParts, rightStable := semverParts(right)
	if leftStable && rightStable {
		return compareSemverParts(leftParts, rightParts), true
	}
	leftBeta := betaTag.FindStringSubmatch(left)
	rightBeta := betaTag.FindStringSubmatch(right)
	if leftBeta == nil || rightBeta == nil {
		return 0, false
	}
	leftTimestamp := len(leftBeta[1]) == 14
	rightTimestamp := len(rightBeta[1]) == 14
	if leftTimestamp && rightTimestamp {
		return strings.Compare(leftBeta[1], rightBeta[1]), true
	}
	if !leftTimestamp && !rightTimestamp {
		return compareSemver(strings.TrimSuffix(left, "-beta"), strings.TrimSuffix(right, "-beta")), true
	}
	return 0, false
}

func compareSemver(left, right string) int {
	leftParts, leftOK := semverParts(left)
	rightParts, rightOK := semverParts(right)
	if !leftOK || !rightOK {
		return 0
	}
	return compareSemverParts(leftParts, rightParts)
}

func compareSemverParts(left, right [3]uint64) int {
	for index := range left {
		if left[index] < right[index] {
			return -1
		}
		if left[index] > right[index] {
			return 1
		}
	}
	return 0
}

func buildTime(epoch int64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	return time.Unix(epoch, 0).UTC()
}

func requiresReleaseTimestampComparison(candidate, current string) bool {
	if current == "devel" {
		return false
	}
	if candidate == "devel" {
		return true
	}
	_, sameFormat := compareSameReleaseFormat(candidate, current)
	return !sameFormat
}

func normalizeVersionTag(version string) string {
	if len(version) > 0 && (version[0] == 'v' || version[0] == 'V') {
		return version[1:]
	}
	return version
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
