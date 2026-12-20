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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/outbound"
)

const (
	pageSize    = 2000
	maxResponse = 512 << 20
	maxTrivyTar = 1 << 30
	trivyLayer  = "application/vnd.aquasec.trivy.db.layer.v1.tar+gzip"
)

// Config selects the NVD and optional Trivy sources.
type Config struct {
	NVDSource  string
	APIKey     string
	TrivyOn    bool
	TrivyImage string
}

// Manager updates the local vulnerability data atomically.
type Manager struct {
	config Config
	dir    string
	client *http.Client
	mu     sync.Mutex
	last   time.Time
}

// New creates an updater for a security data directory.
func New(cfg Config, securityDir string) *Manager {
	if strings.TrimSpace(cfg.NVDSource) == "" {
		cfg.NVDSource = "https://services.nvd.nist.gov/rest/json/cves/2.0"
	}
	if strings.TrimSpace(cfg.TrivyImage) == "" {
		cfg.TrivyImage = "ghcr.io/aquasecurity/trivy-db:2"
	}
	return &Manager{config: cfg, dir: securityDir, client: &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if request.URL.Scheme != "https" || len(via) >= 10 {
			return errors.New("refusing unsafe vulnerability feed redirect")
		}
		return nil
	}}}
}

type nvdPage struct {
	TotalResults    int `json:"totalResults"`
	StartIndex      int `json:"startIndex"`
	ResultsPerPage  int `json:"resultsPerPage"`
	Vulnerabilities []struct {
		CVE json.RawMessage `json:"cve"`
	} `json:"vulnerabilities"`
}

// Update refreshes NVD and, when enabled, the OCI-hosted Trivy database.
func (m *Manager) Update(ctx context.Context) error {
	if m == nil {
		return errors.New("vulnerability database manager is nil")
	}
	if err := m.updateNVD(ctx); err != nil {
		return err
	}
	if m.config.TrivyOn {
		return m.updateTrivy(ctx)
	}
	return nil
}

// Checks reports fixed 72-hour freshness for the data sets enabled in config.
func (m *Manager) Checks(now time.Time) map[string]string {
	nvdDir := filepath.Join(m.dir, "cve")
	nvdRecords, nvdErr := readCVEFile(filepath.Join(nvdDir, "nvd.json"))
	nvdStatus := "error"
	if nvdErr == nil && len(nvdRecords) > 0 {
		nvdStatus = freshness(filepath.Join(nvdDir, ".last_updated"), now)
	}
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
	}
	return checks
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
	if err := os.MkdirAll(filepath.Join(m.dir, "cve"), 0o700); err != nil {
		return fmt.Errorf("create NVD data directory: %w", err)
	}
	path := filepath.Join(m.dir, "cve", "nvd.json")
	previous, err := readCVEFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read existing NVD data: %w", err)
	}
	lastUpdated := readTimestamp(filepath.Join(m.dir, "cve", ".last_updated"))
	if len(previous) == 0 {
		lastUpdated = time.Time{}
	}
	now := time.Now().UTC().Truncate(time.Second)
	windows := updateWindows(lastUpdated, now)
	updates := make(map[string]json.RawMessage)
	for _, window := range windows {
		if err := m.fetchNVDWindow(ctx, window.start, window.end, updates); err != nil {
			return err
		}
	}
	for id, cve := range updates {
		previous[id] = cve
	}
	if len(previous) == 0 {
		return errors.New("NVD returned no CVE records")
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
	if err := atomicFile(path, data, 0o600); err != nil {
		return fmt.Errorf("install NVD data: %w", err)
	}
	return writeTimestamp(filepath.Join(m.dir, "cve", ".last_updated"), now)
}

type timeWindow struct{ start, end time.Time }

func updateWindows(last, now time.Time) []timeWindow {
	if last.IsZero() {
		return []timeWindow{{}}
	}
	var result []timeWindow
	for start := last; start.Before(now); {
		end := start.Add(120 * 24 * time.Hour)
		if end.After(now) {
			end = now
		}
		result = append(result, timeWindow{start: start, end: end})
		start = end
	}
	return result
}

func (m *Manager) fetchNVDWindow(ctx context.Context, start, end time.Time, destination map[string]json.RawMessage) error {
	base, err := url.Parse(m.config.NVDSource)
	if err != nil || base.Scheme != "https" || base.Host == "" {
		return errors.New("NVD source must be an HTTPS URL")
	}
	for index := 0; ; {
		query := base.Query()
		query.Set("resultsPerPage", strconv.Itoa(pageSize))
		query.Set("startIndex", strconv.Itoa(index))
		if !start.IsZero() {
			query.Set("lastModStartDate", start.UTC().Format("2006-01-02T15:04:05.000Z"))
			query.Set("lastModEndDate", end.UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		base.RawQuery = query.Encode()
		if err := m.waitRateLimit(ctx); err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
		if err != nil {
			return err
		}
		request.Header.Set("Accept", "application/json")
		if m.config.APIKey != "" {
			request.Header.Set("apiKey", m.config.APIKey)
		}
		httpClient, err := outbound.Client(m.client)
		if err != nil {
			return fmt.Errorf("route NVD request through configured outbound network: %w", err)
		}
		response, err := httpClient.Do(request)
		if err != nil {
			return fmt.Errorf("request NVD page at index %d: %w", index, err)
		}
		if response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests {
			_ = response.Body.Close()
			return fmt.Errorf("NVD deferred after HTTP %d; next scheduled update will retry", response.StatusCode)
		}
		if response.StatusCode != http.StatusOK {
			_ = response.Body.Close()
			return fmt.Errorf("NVD returned HTTP %d", response.StatusCode)
		}
		var page nvdPage
		decodeErr := json.NewDecoder(io.LimitReader(response.Body, maxResponse)).Decode(&page)
		closeErr := response.Body.Close()
		if err := errors.Join(decodeErr, closeErr); err != nil {
			return fmt.Errorf("decode NVD page at index %d: %w", index, err)
		}
		if page.TotalResults < 0 || len(page.Vulnerabilities) == 0 && page.TotalResults > index {
			return errors.New("NVD returned an invalid or empty page")
		}
		for _, record := range page.Vulnerabilities {
			var identity struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(record.CVE, &identity); err != nil || identity.ID == "" || len(record.CVE) == 0 {
				return errors.New("NVD returned a CVE record without an id")
			}
			destination[identity.ID] = append(json.RawMessage(nil), record.CVE...)
		}
		index += len(page.Vulnerabilities)
		if index >= page.TotalResults {
			return nil
		}
	}
}

func (m *Manager) waitRateLimit(ctx context.Context) error {
	interval := 600 * time.Millisecond
	if m.config.APIKey == "" {
		interval = 6 * time.Second
	}
	m.mu.Lock()
	wait := time.Until(m.last.Add(interval))
	if wait < 0 {
		wait = 0
	}
	m.last = time.Now().Add(wait)
	m.mu.Unlock()
	if wait == 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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
	file, err := os.CreateTemp(filepath.Dir(path), ".update-*")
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
	httpClient, err := outbound.Client(m.client)
	if err != nil {
		return nil, nil, fmt.Errorf("route Trivy request through configured outbound network: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", accept)
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode == http.StatusUnauthorized {
		header := response.Header.Get("WWW-Authenticate")
		_ = response.Body.Close()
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
		response, err = httpClient.Do(request)
		if err != nil {
			return nil, nil, err
		}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, response.Header, fmt.Errorf("trivy registry returned HTTP %d", response.StatusCode)
	}
	limit := int64(maxResponse)
	if strings.Contains(resourceURL, "/blobs/") {
		limit = maxTrivyTar
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, response.Header, err
	}
	if int64(len(data)) > limit {
		return nil, response.Header, errors.New("trivy registry response exceeds size limit")
	}
	return data, response.Header, nil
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
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("trivy token service returned HTTP %d", response.StatusCode)
	}
	var token struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&token); err != nil {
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
