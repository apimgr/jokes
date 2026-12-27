// Package vulndb maintains the NVD CVE feed and optional Trivy database.
package vulndb

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	commonhttp "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/outbound"
)

const (
	maxResponse       int64 = 8 << 30
	maxCompressedFeed int64 = 2 << 30
	maxTrivyTar       int64 = 1 << 30
	trivyLayer              = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"
	sourceRetries           = 3
	sourceRetryDelay        = time.Second
	maxNVDRetryAfter        = 5 * time.Minute
)

// VulnerabilityDBConfig selects the NVD and optional Trivy sources.
type VulnerabilityDBConfig struct {
	NVDSource  string
	TrivyOn    bool
	TrivyImage string
}

// Manager updates the local vulnerability data atomically.
type Manager struct {
	config VulnerabilityDBConfig
	dir    string
	client *http.Client
	mu     sync.RWMutex
	errors map[string]error
}

type permanentSourceError struct {
	message string
}

func (e *permanentSourceError) Error() string { return e.message }

func (e *permanentSourceError) NonRetryable() bool { return true }

func sourceStatusError(source string, status int) error {
	message := fmt.Sprintf("%s returned HTTP %d", source, status)
	switch status {
	case http.StatusNotFound, http.StatusGone, http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed:
		return &permanentSourceError{message: message}
	default:
		return errors.New(message)
	}
}

// New creates an updater for a security data directory.
func New(cfg VulnerabilityDBConfig, securityDir string) *Manager {
	if strings.TrimSpace(cfg.NVDSource) == "" {
		cfg.NVDSource = "https://nvd.nist.gov/feeds/json/cve/2.0"
	}
	if strings.TrimSpace(cfg.TrivyImage) == "" {
		cfg.TrivyImage = "ghcr.io/aquasecurity/trivy-db:2"
	}
	return &Manager{config: cfg, dir: securityDir, errors: make(map[string]error), client: &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" || len(via) >= 10 {
			return errors.New("refusing unsafe vulnerability feed redirect")
		}
		return nil
	}}}
}

// Update refreshes NVD and, when enabled, the OCI-hosted Trivy database.
func (m *Manager) Update(ctx context.Context) error {
	if m == nil {
		return errors.New("vulnerability database manager is nil")
	}
	var failures []error
	if err := m.updateNVD(ctx); err != nil {
		m.setUpdateError("cve_nvd", err)
		failures = append(failures, fmt.Errorf("cve_nvd: %w", err))
	} else {
		m.setUpdateError("cve_nvd", nil)
	}
	if m.config.TrivyOn {
		if err := m.updateTrivy(ctx); err != nil {
			m.setUpdateError("trivy_db", err)
			failures = append(failures, fmt.Errorf("trivy_db: %w", err))
		} else {
			m.setUpdateError("trivy_db", nil)
		}
	}
	combined := errors.Join(failures...)
	if combined == nil {
		return nil
	}
	allPermanent := len(failures) > 0
	for _, failure := range failures {
		var permanent interface{ NonRetryable() bool }
		if !errors.As(failure, &permanent) || !permanent.NonRetryable() {
			allPermanent = false
			break
		}
	}
	if allPermanent {
		return &permanentSourceError{message: combined.Error()}
	}
	return combined
}

func (m *Manager) setUpdateError(key string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.errors == nil {
		m.errors = make(map[string]error)
	}
	if err == nil {
		delete(m.errors, key)
		return
	}
	m.errors[key] = err
}

// Checks reports fixed 72-hour freshness for the data sets enabled in config.
func (m *Manager) Checks(now time.Time) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	nvdDir := filepath.Join(m.dir, "cve")
	nvdRecords, nvdErr := readCVEFile(filepath.Join(nvdDir, "nvd.json"))
	nvdStatus := "error"
	if nvdErr == nil && len(nvdRecords) > 0 {
		nvdStatus = freshness(filepath.Join(nvdDir, ".last_updated"), now)
	}
	m.mu.RLock()
	nvdStatus = statusWithUpdateError(nvdStatus, m.errors["cve_nvd"])
	checks := map[string]string{"cve_nvd": nvdStatus}
	if m.config.TrivyOn {
		trivyDir := filepath.Join(m.dir, "trivy")
		metadata, metadataErr := os.ReadFile(filepath.Join(trivyDir, "metadata.json"))
		var state trivyMetadata
		database, databaseErr := os.Stat(filepath.Join(trivyDir, "trivy.db"))
		if metadataErr != nil || databaseErr != nil || !database.Mode().IsRegular() || database.Size() == 0 || json.Unmarshal(metadata, &state) != nil || state.NextUpdate.IsZero() {
			checks["trivy_db"] = "error"
		} else {
			checks["trivy_db"] = freshness(filepath.Join(trivyDir, ".last_updated"), now)
		}
		checks["trivy_db"] = statusWithUpdateError(checks["trivy_db"], m.errors["trivy_db"])
	}
	m.mu.RUnlock()
	return checks
}

func statusWithUpdateError(status string, updateErr error) string {
	if updateErr == nil {
		return status
	}
	var permanent interface{ NonRetryable() bool }
	if errors.As(updateErr, &permanent) && permanent.NonRetryable() {
		return "error"
	}
	if status == "ok" {
		return "degraded"
	}
	return status
}

func (m *Manager) CheckOrder() []string {
	if m == nil {
		return nil
	}
	keys := []string{"cve_nvd"}
	if m.config.TrivyOn {
		keys = append(keys, "trivy_db")
	}
	return keys
}

func freshness(path string, now time.Time) string {
	updated := readTimestamp(path)
	if updated.IsZero() {
		return "error"
	}
	if now.Sub(updated) > 72*time.Hour {
		return "degraded"
	}
	return "ok"
}

func (m *Manager) updateNVD(ctx context.Context) error {
	return m.updateNVDAt(ctx, time.Now().UTC().Truncate(time.Second))
}

func (m *Manager) updateNVDAt(ctx context.Context, now time.Time) error {
	cveDir := filepath.Join(m.dir, "cve")
	feedsDir := filepath.Join(cveDir, "feeds")
	if err := os.MkdirAll(feedsDir, 0o700); err != nil {
		return fmt.Errorf("create NVD feed directory: %w", err)
	}
	nvdPath := filepath.Join(cveDir, "nvd.json")
	previous, err := readCVEFile(nvdPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing NVD data: %w", err)
	}
	lastUpdated := readTimestamp(filepath.Join(cveDir, ".last_updated"))
	firstLoad := len(previous) == 0
	backfill := firstLoad || lastUpdated.IsZero() || now.Sub(lastUpdated) > 7*24*time.Hour
	updated := make(map[string]json.RawMessage)
	skippedCount := 0
	firstSkippedID := ""
	defer func() {
		if skippedCount > 0 {
			log.Printf("WARN skipped %d NVD CVE records with invalid timestamps; first id %s", skippedCount, firstSkippedID)
		}
	}()
	mergeFeed := func(name string) error {
		records, skipped, firstID, fetchErr := m.ensureFeed(ctx, feedsDir, name)
		if skipped > 0 && firstSkippedID == "" {
			firstSkippedID = firstID
		}
		skippedCount += skipped
		if fetchErr != nil {
			return fetchErr
		}
		for id, cve := range records {
			updated[id] = cve
		}
		return nil
	}
	if backfill {
		for year := 2002; year <= now.UTC().Year(); year++ {
			if err := mergeFeed(strconv.Itoa(year)); err != nil {
				return err
			}
		}
	}
	modifiedMeta, modifiedMetaData, err := m.fetchFeedMeta(ctx, "modified")
	if err != nil {
		return err
	}
	modifiedMetaPath := filepath.Join(feedsDir, "modified.meta")
	localModifiedMeta, localMetaErr := readFeedMeta(modifiedMetaPath)
	modifiedChanged := localMetaErr != nil || !strings.EqualFold(localModifiedMeta.SHA256, modifiedMeta.SHA256)
	modifiedFeedData, modifiedFeedErr := os.ReadFile(filepath.Join(feedsDir, "modified.json"))
	if modifiedFeedErr != nil {
		modifiedChanged = true
	} else {
		digest := sha256.Sum256(modifiedFeedData)
		modifiedChanged = modifiedChanged || !strings.EqualFold(hex.EncodeToString(digest[:]), modifiedMeta.SHA256)
	}
	if firstLoad || modifiedChanged {
		records, skipped, firstID, ensureErr := m.ensureFeedWithMeta(ctx, feedsDir, "modified", modifiedMeta, modifiedMetaData)
		if skipped > 0 && firstSkippedID == "" {
			firstSkippedID = firstID
		}
		skippedCount += skipped
		if ensureErr != nil {
			return ensureErr
		}
		for id, cve := range records {
			updated[id] = cve
		}
	} else if backfill {
		records, skipped, firstID, ensureErr := m.ensureFeedWithMeta(ctx, feedsDir, "modified", modifiedMeta, modifiedMetaData)
		if skipped > 0 && firstSkippedID == "" {
			firstSkippedID = firstID
		}
		skippedCount += skipped
		if ensureErr != nil {
			return ensureErr
		}
		for id, cve := range records {
			updated[id] = cve
		}
	}
	if !firstLoad && !backfill && !modifiedChanged {
		return writeTimestamp(filepath.Join(cveDir, ".last_updated"), now)
	}
	for id, cve := range updated {
		previous[id] = cve
	}
	if len(previous) == 0 {
		return errors.New("NVD feeds returned no valid CVE records")
	}
	ids := make([]string, 0, len(previous))
	for id := range previous {
		ids = append(ids, id)
	}
	sortStrings(ids)
	serialized := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		serialized = append(serialized, previous[id])
	}
	data, err := json.Marshal(serialized)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("encode NVD data: %w", err)
	}
	if err := atomicFile(nvdPath, data, 0o600); err != nil {
		return fmt.Errorf("install NVD data: %w", err)
	}
	return writeTimestamp(filepath.Join(cveDir, ".last_updated"), now)
}

type nvdFeedMeta struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	GZSize int64  `json:"gzSize"`
}

func (m *Manager) ensureFeed(ctx context.Context, feedsDir, name string) (map[string]json.RawMessage, int, string, error) {
	meta, metaData, err := m.fetchFeedMeta(ctx, name)
	if err != nil {
		return nil, 0, "", err
	}
	return m.ensureFeedWithMeta(ctx, feedsDir, name, meta, metaData)
}

func (m *Manager) ensureFeedWithMeta(ctx context.Context, feedsDir, name string, meta nvdFeedMeta, metaData []byte) (map[string]json.RawMessage, int, string, error) {
	feedPath := filepath.Join(feedsDir, name+".json")
	metaPath := filepath.Join(feedsDir, name+".meta")
	localMeta, metaErr := readFeedMeta(metaPath)
	if metaErr == nil && strings.EqualFold(localMeta.SHA256, meta.SHA256) {
		if data, readErr := os.ReadFile(feedPath); readErr == nil {
			if digest := sha256.Sum256(data); strings.EqualFold(hex.EncodeToString(digest[:]), meta.SHA256) {
				records, skipped, firstID, parseErr := parseNVDFeed(data)
				if parseErr == nil {
					return records, skipped, firstID, nil
				}
			}
		}
	}
	compressed, err := m.fetchFeedFile(ctx, name)
	if err != nil {
		return nil, 0, "", err
	}
	if meta.GZSize > 0 && int64(len(compressed)) != meta.GZSize {
		return nil, 0, "", fmt.Errorf("NVD %s feed compressed size mismatch", name)
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, 0, "", fmt.Errorf("open NVD %s feed gzip: %w", name, err)
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, maxResponse+1))
	closeErr := reader.Close()
	if err := errors.Join(readErr, closeErr); err != nil {
		return nil, 0, "", fmt.Errorf("read NVD %s feed: %w", name, err)
	}
	if int64(len(data)) > maxResponse || meta.Size > 0 && int64(len(data)) != meta.Size {
		return nil, 0, "", fmt.Errorf("NVD %s feed uncompressed size mismatch or limit exceeded", name)
	}
	digest := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(digest[:]), meta.SHA256) {
		return nil, 0, "", fmt.Errorf("NVD %s feed SHA-256 verification failed", name)
	}
	records, skipped, firstID, err := parseNVDFeed(data)
	if err != nil {
		return records, skipped, firstID, fmt.Errorf("validate NVD %s feed: %w", name, err)
	}
	if err := atomicFile(feedPath, data, 0o600); err != nil {
		return nil, 0, "", fmt.Errorf("cache NVD %s feed: %w", name, err)
	}
	if err := atomicFile(metaPath, metaData, 0o600); err != nil {
		return nil, 0, "", fmt.Errorf("cache NVD %s metadata: %w", name, err)
	}
	return records, skipped, firstID, nil
}

func (m *Manager) fetchFeedMeta(ctx context.Context, name string) (nvdFeedMeta, []byte, error) {
	data, err := m.fetchNVDResource(ctx, "nvdcve-2.0-"+name+".meta", 1<<20)
	if err != nil {
		return nvdFeedMeta{}, nil, fmt.Errorf("fetch NVD %s metadata: %w", name, err)
	}
	var meta nvdFeedMeta
	if err := json.Unmarshal(data, &meta); err != nil || len(meta.SHA256) != sha256.Size*2 || meta.Size <= 0 || meta.GZSize <= 0 {
		return nvdFeedMeta{}, nil, fmt.Errorf("NVD %s metadata is invalid", name)
	}
	if _, err := hex.DecodeString(meta.SHA256); err != nil {
		return nvdFeedMeta{}, nil, fmt.Errorf("NVD %s metadata has an invalid SHA-256", name)
	}
	return meta, data, nil
}

func (m *Manager) fetchFeedFile(ctx context.Context, name string) ([]byte, error) {
	return m.fetchNVDResource(ctx, "nvdcve-2.0-"+name+".json.gz", maxCompressedFeed)
}

func (m *Manager) fetchNVDResource(ctx context.Context, resource string, limit int64) ([]byte, error) {
	base, err := url.Parse(strings.TrimSpace(m.config.NVDSource))
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, errors.New("NVD source must be an HTTPS feed directory URL")
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/" + resource
	base.RawPath = ""
	requestContext, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(requestContext, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json, application/gzip")
	httpClient, err := outbound.Client(m.client)
	if err != nil {
		return nil, fmt.Errorf("route NVD request through configured outbound network: %w", err)
	}
	response, err := commonhttp.GetWithRetry(requestContext, httpClient, request, sourceRetries, sourceRetryDelay, limit, maxNVDRetryAfter)
	if err != nil {
		return nil, fmt.Errorf("request NVD feed resource %s: %w", resource, err)
	}
	if response.StatusCode != http.StatusOK {
		return nil, sourceStatusError("NVD feed resource "+resource, response.StatusCode)
	}
	return response.Body, nil
}

type nvdFeed struct {
	Vulnerabilities []struct {
		CVE json.RawMessage `json:"cve"`
	} `json:"vulnerabilities"`
}

func parseNVDFeed(data []byte) (map[string]json.RawMessage, int, string, error) {
	var feed nvdFeed
	if len(data) == 0 || json.Unmarshal(data, &feed) != nil {
		return nil, 0, "", errors.New("feed is empty or invalid JSON")
	}
	records := make(map[string]json.RawMessage, len(feed.Vulnerabilities))
	skipped := 0
	firstID := ""
	for _, record := range feed.Vulnerabilities {
		var entry struct {
			ID           string `json:"id"`
			Published    string `json:"published"`
			LastModified string `json:"lastModified"`
		}
		if len(record.CVE) == 0 || json.Unmarshal(record.CVE, &entry) != nil || entry.ID == "" {
			return nil, 0, "", errors.New("feed record has no CVE id")
		}
		if _, err := parseNVDDate(entry.Published); err != nil {
			skipped++
			if firstID == "" {
				firstID = entry.ID
			}
			continue
		}
		if _, err := parseNVDDate(entry.LastModified); err != nil {
			skipped++
			if firstID == "" {
				firstID = entry.ID
			}
			continue
		}
		records[entry.ID] = append(json.RawMessage(nil), record.CVE...)
	}
	if len(feed.Vulnerabilities) > 0 && len(records) == 0 {
		return records, skipped, firstID, errors.New("non-empty feed contains no valid CVE records")
	}
	return records, skipped, firstID, nil
}

func parseNVDDate(value string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.000", "2006-01-02T15:04:05"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, errors.New("invalid NVD timestamp")
}

func readFeedMeta(path string) (nvdFeedMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nvdFeedMeta{}, err
	}
	var meta nvdFeedMeta
	if err := json.Unmarshal(data, &meta); err != nil || len(meta.SHA256) != sha256.Size*2 || meta.Size <= 0 || meta.GZSize <= 0 {
		return nvdFeedMeta{}, errors.New("invalid NVD feed metadata")
	}
	if _, err := hex.DecodeString(meta.SHA256); err != nil {
		return nvdFeedMeta{}, errors.New("invalid NVD feed SHA-256")
	}
	return meta, nil
}

func readCVEFile(path string) (map[string]json.RawMessage, error) {
	result := make(map[string]json.RawMessage)
	data, err := os.ReadFile(path)
	if err != nil {
		return result, err
	}
	var records []json.RawMessage
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	for _, record := range records {
		var identity struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(record, &identity); err != nil || identity.ID == "" {
			return nil, errors.New("stored NVD record has no id")
		}
		result[identity.ID] = record
	}
	return result, nil
}

func sortStrings(values []string) {
	sort.Strings(values)
}

func readTimestamp(path string) time.Time {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	timestamp, _ := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	return timestamp
}

func writeTimestamp(path string, timestamp time.Time) error {
	return atomicFile(path, []byte(timestamp.UTC().Format(time.RFC3339)+"\n"), 0o600)
}

func atomicFile(path string, data []byte, mode os.FileMode) error {
	if len(data) == 0 {
		return errors.New("refusing to install empty data")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".update-*.tmp")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type trivyManifest struct {
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	} `json:"layers"`
}

type trivyMetadata struct {
	NextUpdate time.Time `json:"NextUpdate"`
}

func (m *Manager) updateTrivy(ctx context.Context) error {
	destination := filepath.Join(m.dir, "trivy")
	metadataPath := filepath.Join(destination, "metadata.json")
	if metadata, err := os.ReadFile(metadataPath); err == nil {
		var state trivyMetadata
		if json.Unmarshal(metadata, &state) == nil && state.NextUpdate.After(time.Now()) {
			return nil
		}
	}
	repository, tag, err := parseOCIImage(m.config.TrivyImage)
	if err != nil {
		return err
	}
	manifestURL := "https://" + repository + "/v2/" + tag.repository + "/manifests/" + tag.tag
	manifestData, headers, err := m.registryGET(ctx, manifestURL, "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	if err != nil {
		return err
	}
	_ = headers
	var manifest trivyManifest
	if err := json.Unmarshal(manifestData, &manifest); err != nil {
		return fmt.Errorf("decode trivy OCI manifest: %w", err)
	}
	digest := ""
	for _, layer := range manifest.Layers {
		if layer.MediaType == trivyLayer {
			digest = layer.Digest
			break
		}
	}
	if digest == "" {
		return errors.New("trivy manifest does not contain its database layer")
	}
	blobURL := "https://" + repository + "/v2/" + tag.repository + "/blobs/" + digest
	blob, _, err := m.registryGET(ctx, blobURL, trivyLayer)
	if err != nil {
		return err
	}
	digestBytes := sha256.Sum256(blob)
	if "sha256:"+hex.EncodeToString(digestBytes[:]) != digest {
		return errors.New("trivy database layer digest verification failed")
	}
	return installTrivyLayer(destination, blob)
}

type ociImage struct{ repository, tag string }

func parseOCIImage(image string) (string, ociImage, error) {
	image = strings.TrimPrefix(strings.TrimSpace(image), "https://")
	parts := strings.SplitN(image, "/", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", ociImage{}, errors.New("trivy source must be a registry/repository:tag image")
	}
	name := strings.Split(parts[1], "@")
	ref := name[0]
	colon := strings.LastIndexByte(ref, ':')
	if colon < 1 || colon == len(ref)-1 {
		return "", ociImage{}, errors.New("trivy source image tag is required")
	}
	return parts[0], ociImage{repository: ref[:colon], tag: ref[colon+1:]}, nil
}

func (m *Manager) registryGET(ctx context.Context, resourceURL, accept string) ([]byte, http.Header, error) {
	limit := int64(maxResponse)
	if strings.Contains(resourceURL, "/blobs/") {
		limit = maxTrivyTar
	}
	httpClient, err := outbound.Client(m.client)
	if err != nil {
		return nil, nil, fmt.Errorf("route Trivy request through configured outbound network: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", accept)
	response, err := commonhttp.GetWithRetry(ctx, httpClient, request, sourceRetries, sourceRetryDelay, limit, 0)
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode == http.StatusUnauthorized {
		header := response.Header.Get("WWW-Authenticate")
		token, tokenErr := bearerToken(ctx, httpClient, header)
		if tokenErr != nil {
			return nil, nil, tokenErr
		}
		request, err = http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
		if err != nil {
			return nil, nil, err
		}
		request.Header.Set("Accept", accept)
		request.Header.Set("Authorization", "Bearer "+token)
		response, err = commonhttp.GetWithRetry(ctx, httpClient, request, sourceRetries, sourceRetryDelay, limit, 0)
		if err != nil {
			return nil, nil, err
		}
	}
	if response.StatusCode != http.StatusOK {
		return nil, response.Header, sourceStatusError("Trivy registry", response.StatusCode)
	}
	return response.Body, response.Header, nil
}

func bearerToken(ctx context.Context, client *http.Client, challenge string) (string, error) {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return "", errors.New("trivy registry requested unsupported authentication")
	}
	params := strings.Split(strings.TrimSpace(challenge[len("Bearer "):]), ",")
	values := make(map[string]string)
	for _, param := range params {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if ok {
			values[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	realm, err := url.Parse(values["realm"])
	if err != nil || realm.Scheme != "https" || realm.Host == "" {
		return "", errors.New("trivy registry returned an invalid token realm")
	}
	query := realm.Query()
	if values["service"] != "" {
		query.Set("service", values["service"])
	}
	if values["scope"] != "" {
		query.Set("scope", values["scope"])
	}
	realm.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	client, err = outbound.Client(client)
	if err != nil {
		return "", fmt.Errorf("route Trivy token request through configured outbound network: %w", err)
	}
	response, err := commonhttp.GetWithRetry(ctx, client, request, sourceRetries, sourceRetryDelay, 1<<20, 0)
	if err != nil {
		return "", err
	}
	if response.StatusCode != http.StatusOK {
		return "", sourceStatusError("Trivy token service", response.StatusCode)
	}
	var token struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(response.Body, &token); err != nil {
		return "", err
	}
	if token.Token == "" {
		token.Token = token.AccessToken
	}
	if token.Token == "" {
		return "", errors.New("trivy token response was empty")
	}
	return token.Token, nil
}

func installTrivyLayer(destination string, blob []byte) error {
	reader, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return fmt.Errorf("open trivy database layer: %w", err)
	}
	defer func() { _ = reader.Close() }()
	if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(filepath.Dir(destination), ".trivy-update-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(temporary) }()
	if err := extractTrivyTar(temporary, reader); err != nil {
		return err
	}
	if err := writeTimestamp(filepath.Join(temporary, ".last_updated"), time.Now().UTC()); err != nil {
		return err
	}
	old := destination + ".old"
	_ = os.RemoveAll(old)
	if err := os.Rename(destination, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(temporary, destination); err != nil {
		_ = os.Rename(old, destination)
		return err
	}
	return os.RemoveAll(old)
}

func extractTrivyTar(destination string, reader io.Reader) error {
	tarReader := tar.NewReader(reader)
	seen := make(map[string]bool)
	var total int64
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		name := filepath.Base(filepath.Clean(header.Name))
		if name != "trivy.db" && name != "metadata.json" {
			continue
		}
		if seen[name] || header.Size <= 0 {
			return fmt.Errorf("trivy archive has a duplicate or empty %s", name)
		}
		total += header.Size
		if total > maxTrivyTar {
			return errors.New("trivy database archive exceeds size limit")
		}
		file, err := os.OpenFile(filepath.Join(destination, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, copyErr := io.CopyN(file, tarReader, header.Size)
		closeErr := file.Close()
		if err := errors.Join(copyErr, closeErr); err != nil {
			return err
		}
		seen[name] = true
	}
	if !seen["trivy.db"] || !seen["metadata.json"] {
		return errors.New("trivy archive is missing trivy.db or metadata.json")
	}
	metadata, err := os.ReadFile(filepath.Join(destination, "metadata.json"))
	if err != nil {
		return err
	}
	var state trivyMetadata
	if err := json.Unmarshal(metadata, &state); err != nil || state.NextUpdate.IsZero() {
		return errors.New("trivy metadata is invalid or missing NextUpdate")
	}
	return nil
}
