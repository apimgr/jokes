package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestNormalizeBranch(t *testing.T) {
	for input, want := range map[string]string{"": "stable", "daily": "devel", "rolling": "devel", "development": "devel", "beta": "beta"} {
		got, err := normalizeBranch(input)
		if err != nil || got != want {
			t.Errorf("normalizeBranch(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := normalizeBranch("unknown"); err == nil {
		t.Fatal("unsupported branch was accepted")
	}
}

func TestCheckForUpdateCumulativeAndDeferred(t *testing.T) {
	publishedOld := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	publishedNew := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	releases := []Release{
		{TagName: "20260201-beta", Prerelease: true, PublishedAt: publishedNew},
		{TagName: "20260101-beta", Prerelease: true, PublishedAt: publishedOld},
		{TagName: "20251201-beta", Prerelease: true, PublishedAt: publishedOld.Add(-31 * 24 * time.Hour)},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/apimgr/jokes/releases" {
			t.Errorf("release path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(releases)
	}))
	defer server.Close()
	client := NewClient("", "", server.Client())
	client.APIBase = server.URL
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	got, err := client.CheckForUpdate(context.Background(), CheckOptions{Branch: "beta", Current: "20251201-beta", Scheduled: true, DeferDays: 30, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "20260101-beta" {
		t.Fatalf("deferred candidate = %#v; want older eligible beta", got)
	}
	got, err = client.CheckForUpdate(context.Background(), CheckOptions{Branch: "beta", Current: "20251201-beta", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "20260201-beta" {
		t.Fatalf("manual candidate = %#v; want newest beta", got)
	}
}

func TestDownloadAndStageVerifiesChecksum(t *testing.T) {
	binary := []byte("verified release payload")
	digest := sha256.Sum256(binary)
	checksum := fmt.Sprintf("%s  %s\n", hex.EncodeToString(digest[:]), binaryAssetName())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sha256.txt":
			_, _ = w.Write([]byte(checksum))
		case "/binary":
			_, _ = w.Write(binary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := NewClient("", "", server.Client())
	release := &Release{TagName: "v1.2.3", Assets: []Asset{{Name: binaryAssetName(), BrowserDownloadURL: server.URL + "/binary"}, {Name: "sha256.txt", BrowserDownloadURL: server.URL + "/sha256.txt"}}}
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	staged, err := client.DownloadAndStage(context.Background(), release, directory)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "update", staged.Binary)
	actual, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(actual) != string(binary) {
		t.Fatalf("staged binary = %q", actual)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("staged binary mode is not executable: %v, %v", info, err)
	}
}

func TestDownloadAndStageRejectsChecksumMismatch(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sha256.txt" {
			_, _ = fmt.Fprintf(w, "%064d  %s\n", 0, binaryAssetName())
			return
		}
		_, _ = w.Write([]byte("different payload"))
	}))
	defer server.Close()
	client := NewClient("", "", server.Client())
	release := &Release{TagName: "v1.2.3", Assets: []Asset{{Name: binaryAssetName(), BrowserDownloadURL: server.URL + "/binary"}, {Name: "sha256.txt", BrowserDownloadURL: server.URL + "/sha256.txt"}}}
	if _, err := client.DownloadAndStage(context.Background(), release, t.TempDir()); err == nil {
		t.Fatal("checksum mismatch was accepted")
	}
}

func TestApplyStagedRejectsChecksumThatDiffersFromOfficialRelease(t *testing.T) {
	officialBinary := []byte("official release payload")
	officialDigest := sha256.Sum256(officialBinary)
	checksum := fmt.Sprintf("%s  %s\n", hex.EncodeToString(officialDigest[:]), binaryAssetName())
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/apimgr/jokes/releases/tags/v1.2.3":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Release{TagName: "v1.2.3", Assets: []Asset{{Name: "sha256.txt", BrowserDownloadURL: serverURL(r, "/sha256.txt")}}})
		case "/sha256.txt":
			_, _ = w.Write([]byte(checksum))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	stageDir := filepath.Join(dataDir, "update")
	if err := os.Mkdir(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stagedBinary := []byte("attacker substituted payload")
	stagedDigest := sha256.Sum256(stagedBinary)
	stagedBinaryName := "jokes.new"
	if runtime.GOOS == "windows" {
		stagedBinaryName += ".exe"
	}
	staged := StagedUpdate{Version: "v1.2.3", SHA256: hex.EncodeToString(stagedDigest[:]), BuildAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Binary: stagedBinaryName}
	metadata, err := json.Marshal(staged)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, staged.Binary), stagedBinary, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "staged.json"), metadata, 0o600); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dataDir, "jokes")
	if err := os.WriteFile(currentPath, []byte("current executable"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := NewClient("apimgr", "jokes", server.Client())
	client.APIBase = server.URL
	if _, err := ApplyStaged(context.Background(), client, dataDir, currentPath, "v1.0.0", 0, true); err == nil {
		t.Fatal("staged binary with a service-controlled checksum was applied")
	}
	current, err := os.ReadFile(currentPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != "current executable" {
		t.Fatalf("current executable changed after checksum rejection: %q", current)
	}
}

func serverURL(request *http.Request, path string) string {
	return "https://" + request.Host + path
}
