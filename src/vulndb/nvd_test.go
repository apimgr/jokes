package vulndb

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNVDFeedInitialLoadIncrementalUpdateAndBackfill(t *testing.T) {
	currentYear := time.Now().UTC().Year()
	feeds := make(map[string][]byte)
	feeds["modified"] = testNVDFeed("CVE-2025-0002", "2025-01-02T03:04:05.000", "2025-01-02T03:04:05.000")
	feeds["2025"] = testNVDFeed("CVE-2025-0001", "2025-01-01T03:04:05.000", "2025-01-01T03:04:05.000")
	requests := make(map[string]int)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(request.URL.Path), "nvdcve-2.0-"), ".meta")
		isMeta := strings.HasSuffix(request.URL.Path, ".meta")
		if !isMeta {
			name = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(request.URL.Path), "nvdcve-2.0-"), ".json.gz")
		}
		requests[name+map[bool]string{true: ".meta", false: ".json.gz"}[isMeta]]++
		data := feeds[name]
		if data == nil {
			data = []byte(`{"vulnerabilities":[]}`)
		}
		if isMeta {
			digest := sha256.Sum256(data)
			compressed := testGzip(t, data)
			_, _ = fmt.Fprintf(w, `{"lastModifiedDate":"2025-01-01T00:00:00.000Z","size":%d,"gzSize":%d,"sha256":"%s"}`, len(data), len(compressed), hex.EncodeToString(digest[:]))
			return
		}
		_, _ = w.Write(testGzip(t, data))
	}))
	defer server.Close()
	dir := t.TempDir()
	manager := New(VulnerabilityDBConfig{NVDSource: server.URL}, dir)
	manager.client = server.Client()
	now := time.Date(currentYear, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := manager.updateNVDAt(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	if requests["2025.json.gz"] != 1 || requests["modified.json.gz"] != 1 || requests["2002.json.gz"] != 1 {
		t.Fatalf("first run did not fetch year and modified feeds: %#v", requests)
	}
	if _, err := os.Stat(filepath.Join(dir, "cve", "feeds", "2025.json")); err != nil {
		t.Fatalf("year feed was not cached: %v", err)
	}
	firstNVD, err := os.ReadFile(filepath.Join(dir, "cve", "nvd.json"))
	if err != nil {
		t.Fatal(err)
	}
	if manager.Checks(now)["cve_nvd"] != "ok" {
		t.Fatal("new NVD timestamp should be healthy")
	}
	feeds["modified"] = testNVDFeed("CVE-2025-0003", "2025-02-02T03:04:05.000", "2025-02-02T03:04:05.000")
	if err := manager.updateNVDAt(context.Background(), now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	updated, err := readCVEFile(filepath.Join(dir, "cve", "nvd.json"))
	if err != nil || len(updated) != 3 {
		t.Fatalf("incremental update records=%d error=%v", len(updated), err)
	}
	if requests["2025.json.gz"] != 1 {
		t.Fatalf("incremental update unnecessarily fetched year feed: %#v", requests)
	}
	modifiedDownloads := requests["modified.json.gz"]
	if err := manager.updateNVDAt(context.Background(), now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if requests["modified.json.gz"] != modifiedDownloads {
		t.Fatalf("unchanged modified feed was downloaded again: %#v", requests)
	}
	feeds["2020"] = testNVDFeed("CVE-2020-0004", "2020-02-02T03:04:05.000", "2020-02-02T03:04:05.000")
	if err := manager.updateNVDAt(context.Background(), now.Add(10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	updated, err = readCVEFile(filepath.Join(dir, "cve", "nvd.json"))
	if err != nil || len(updated) != 4 {
		t.Fatalf("yearly backfill records=%d error=%v", len(updated), err)
	}
	if requests["2020.json.gz"] != 2 || requests["2025.json.gz"] != 1 {
		t.Fatalf("stale backfill did not fetch changed yearly feed: %#v", requests)
	}
	if bytes.Equal(firstNVD, mustReadFile(t, filepath.Join(dir, "cve", "nvd.json"))) {
		t.Fatal("NVD output did not change after updates")
	}
}

func TestNVDFeedDigestMismatchPreservesLastGoodData(t *testing.T) {
	currentYear := time.Now().UTC().Year()
	feeds := make(map[string][]byte)
	feeds["modified"] = testNVDFeed("CVE-2025-0002", "2025-01-02T03:04:05.000", "2025-01-02T03:04:05.000")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(request.URL.Path), "nvdcve-2.0-"), ".meta")
		isMeta := strings.HasSuffix(request.URL.Path, ".meta")
		if !isMeta {
			name = strings.TrimSuffix(strings.TrimPrefix(filepath.Base(request.URL.Path), "nvdcve-2.0-"), ".json.gz")
		}
		data := feeds[name]
		if data == nil {
			data = []byte(`{"vulnerabilities":[]}`)
		}
		if isMeta {
			digest := sha256.Sum256(data)
			if name == "modified" && string(data) != string(testNVDFeed("CVE-2025-0002", "2025-01-02T03:04:05.000", "2025-01-02T03:04:05.000")) {
				digest[0] ^= 0xff
			}
			compressed := testGzip(t, data)
			_, _ = fmt.Fprintf(w, `{"size":%d,"gzSize":%d,"sha256":"%s"}`, len(data), len(compressed), hex.EncodeToString(digest[:]))
			return
		}
		_, _ = w.Write(testGzip(t, data))
	}))
	defer server.Close()
	dir := t.TempDir()
	manager := New(VulnerabilityDBConfig{NVDSource: server.URL}, dir)
	manager.client = server.Client()
	now := time.Date(currentYear, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := manager.updateNVDAt(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cve", "nvd.json")
	previous := mustReadFile(t, path)
	feeds["modified"] = testNVDFeed("CVE-2025-9999", "2025-03-02T03:04:05.000", "2025-03-02T03:04:05.000")
	if err := manager.updateNVDAt(context.Background(), now.Add(24*time.Hour)); err == nil {
		t.Fatal("feed with a mismatched digest was accepted")
	}
	if current := mustReadFile(t, path); !bytes.Equal(current, previous) {
		t.Fatal("failed feed update replaced the last-good NVD data")
	}
}

func TestSourceStatusErrorRetryClassification(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone, http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed} {
		err := sourceStatusError("fixture source", status)
		var permanent interface{ NonRetryable() bool }
		if !errors.As(err, &permanent) || !permanent.NonRetryable() {
			t.Errorf("status %d was not classified as permanent: %v", status, err)
		}
	}
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		err := sourceStatusError("fixture source", status)
		var permanent interface{ NonRetryable() bool }
		if errors.As(err, &permanent) {
			t.Errorf("status %d was classified as permanent: %v", status, err)
		}
	}
}

func TestPermanentNVDSourceFailureRemainsNonRetryable(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "source is gone", http.StatusNotFound)
	}))
	defer server.Close()

	manager := New(VulnerabilityDBConfig{NVDSource: server.URL}, t.TempDir())
	manager.client = server.Client()
	err := manager.Update(context.Background())
	var permanent interface{ NonRetryable() bool }
	if err == nil || !errors.As(err, &permanent) || !permanent.NonRetryable() {
		t.Fatalf("NVD 404 classification was lost by Update: %v", err)
	}
}

func TestPermanentNVDSourceFailureReportsErrorWithLastGoodData(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "source is gone", http.StatusNotFound)
	}))
	defer server.Close()

	dir := t.TempDir()
	cveDir := filepath.Join(dir, "cve")
	if err := os.MkdirAll(cveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cveDir, "nvd.json"), []byte(`[{"id":"CVE-2025-0001","published":"2025-01-01T00:00:00Z","lastModified":"2025-01-01T00:00:00Z"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTimestamp(filepath.Join(cveDir, ".last_updated"), time.Now()); err != nil {
		t.Fatal(err)
	}
	manager := New(VulnerabilityDBConfig{NVDSource: server.URL}, dir)
	manager.client = server.Client()
	if err := manager.Update(context.Background()); err == nil {
		t.Fatal("gone NVD source was not reported")
	}
	if status := manager.Checks(time.Now())["cve_nvd"]; status != "error" {
		t.Fatalf("NVD status = %q, want error with last-good data", status)
	}
	if records, err := readCVEFile(filepath.Join(cveDir, "nvd.json")); err != nil || len(records) != 1 {
		t.Fatalf("last-good NVD data changed: records=%d error=%v", len(records), err)
	}
}

func TestUpdateFailureImmediatelyDegradesOnlyAffectedDataset(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "feed unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	dir := t.TempDir()
	cveDir := filepath.Join(dir, "cve")
	trivyDir := filepath.Join(dir, "trivy")
	if err := os.MkdirAll(cveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(trivyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cveDir, "nvd.json"), []byte(`[{"id":"CVE-2025-0001","published":"2025-01-01T00:00:00Z","lastModified":"2025-01-01T00:00:00Z"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTimestamp(filepath.Join(cveDir, ".last_updated"), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trivyDir, "trivy.db"), []byte("valid database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trivyDir, "metadata.json"), []byte(`{"NextUpdate":"2999-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeTimestamp(filepath.Join(trivyDir, ".last_updated"), time.Now()); err != nil {
		t.Fatal(err)
	}

	manager := New(VulnerabilityDBConfig{NVDSource: server.URL, TrivyOn: true}, dir)
	manager.client = server.Client()
	if err := manager.Update(context.Background()); err == nil {
		t.Fatal("failed NVD update was not reported")
	}
	checks := manager.Checks(time.Now())
	if checks["cve_nvd"] != "degraded" || checks["trivy_db"] != "ok" {
		t.Fatalf("failed NVD update affected the wrong dataset checks: %#v", checks)
	}
}

func TestParseNVDFeedSkipsInvalidTimestampsAndAcceptsOffsets(t *testing.T) {
	data := []byte(`{"vulnerabilities":[{"cve":{"id":"CVE-2025-0001","published":"bad","lastModified":"bad"}},{"cve":{"id":"CVE-2025-0002","published":"2025-01-02T03:04:05.000+02:00","lastModified":"2025-01-02T01:04:05Z"}}]}`)
	records, skipped, firstID, err := parseNVDFeed(data)
	if err != nil || skipped != 1 || firstID != "CVE-2025-0001" || len(records) != 1 {
		t.Fatalf("records=%d skipped=%d first=%q err=%v", len(records), skipped, firstID, err)
	}
	invalid := []byte(`{"vulnerabilities":[{"cve":{"id":"CVE-2025-0003","published":"bad","lastModified":"bad"}}]}`)
	_, skipped, firstID, err = parseNVDFeed(invalid)
	if err == nil || skipped != 1 || firstID != "CVE-2025-0003" {
		t.Fatalf("all-invalid feed skipped=%d first=%q err=%v", skipped, firstID, err)
	}
}

func testNVDFeed(id, published, modified string) []byte {
	return []byte(fmt.Sprintf(`{"vulnerabilities":[{"cve":{"id":%q,"published":%q,"lastModified":%q,"descriptions":[]}}]}`, id, published, modified))
}

func testGzip(t *testing.T, data []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInstallTrivyLayerSwapsValidatedDirectory(t *testing.T) {
	dir := t.TempDir()
	destination := filepath.Join(dir, "trivy")
	if err := os.MkdirAll(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "trivy.db"), []byte("old-db"), 0o600); err != nil {
		t.Fatal(err)
	}
	metadata := `{"NextUpdate":"2027-01-01T00:00:00Z"}`
	blob := trivyTestLayer(t, map[string][]byte{"trivy.db": []byte("new-db"), "metadata.json": []byte(metadata)})
	if err := installTrivyLayer(destination, blob); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(destination, "trivy.db")); err != nil || string(data) != "new-db" {
		t.Fatalf("installed DB=%q error=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(destination, ".last_updated")); err != nil {
		t.Fatalf("missing Trivy timestamp: %v", err)
	}
	if err := installTrivyLayer(destination, trivyTestLayer(t, map[string][]byte{"trivy.db": []byte("invalid replacement")})); err == nil {
		t.Fatal("incomplete Trivy layer was accepted")
	}
	if data, err := os.ReadFile(filepath.Join(destination, "trivy.db")); err != nil || string(data) != "new-db" {
		t.Fatalf("failed update changed DB=%q error=%v", data, err)
	}
	manager := New(VulnerabilityDBConfig{TrivyOn: true}, dir)
	if manager.Checks(time.Now())["trivy_db"] != "ok" {
		t.Fatal("fresh valid Trivy database should be healthy")
	}
}

func trivyTestLayer(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	compressor := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(compressor)
	for name, data := range files {
		if err := writer.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressor.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}
