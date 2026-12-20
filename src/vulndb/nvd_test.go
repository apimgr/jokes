package vulndb

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUpdateWindowsCapsDateRanges(t *testing.T) {
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(250 * 24 * time.Hour)
	windows := updateWindows(start, end)
	if len(windows) != 3 {
		t.Fatalf("got %d windows, want 3", len(windows))
	}
	for _, window := range windows {
		if window.end.Sub(window.start) > 120*24*time.Hour {
			t.Fatalf("window exceeds 120 days: %+v", window)
		}
	}
}

func TestNVDUpdatePagesAndAtomicallyStoresCVEObjects(t *testing.T) {
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		requests++
		if request.URL.Query().Get("resultsPerPage") != "2000" {
			t.Errorf("resultsPerPage = %q", request.URL.Query().Get("resultsPerPage"))
		}
		if request.Header.Get("apiKey") != "test-key" {
			t.Errorf("NVD API key header missing")
		}
		index := request.URL.Query().Get("startIndex")
		if index == "0" {
			_, _ = w.Write([]byte(`{"totalResults":2,"vulnerabilities":[{"cve":{"id":"CVE-2025-0001","descriptions":[]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"totalResults":2,"vulnerabilities":[{"cve":{"id":"CVE-2025-0002","descriptions":[]}}]}`))
	}))
	defer server.Close()
	dir := t.TempDir()
	manager := New(Config{NVDSource: server.URL, APIKey: "test-key"}, dir)
	manager.client = server.Client()
	if err := manager.updateNVD(context.Background()); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("made %d page requests, want 2", requests)
	}
	data, err := os.ReadFile(filepath.Join(dir, "cve", "nvd.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	if err := json.Unmarshal(data, &records); err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0]["id"] != "CVE-2025-0001" || records[1]["id"] != "CVE-2025-0002" {
		t.Fatalf("unexpected CVE records: %s", data)
	}
	if manager.Checks(time.Now())["cve_nvd"] != "ok" {
		t.Fatal("new NVD timestamp should be healthy")
	}
}

func TestNVDRateLimitIsContextCancelable(t *testing.T) {
	manager := New(Config{}, t.TempDir())
	manager.last = time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := manager.waitRateLimit(ctx); err == nil {
		t.Fatal("expected canceled rate-limit wait")
	}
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
	manager := New(Config{TrivyOn: true}, dir)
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
