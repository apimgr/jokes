package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/auditlog"
)

func TestNormalizeBranch(t *testing.T) {
	for input, want := range map[string]string{"": "stable", "stable": "stable", "devel": "devel", "beta": "beta"} {
		got, err := NormalizeBranch(input)
		if err != nil || got != want {
			t.Errorf("NormalizeBranch(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"daily", "rolling", "dev", "development", "unknown"} {
		if _, err := NormalizeBranch(input); err == nil {
			t.Errorf("unsupported branch %q was accepted", input)
		}
	}
}

func TestVersionTagFormatsAndPrefixNormalization(t *testing.T) {
	for _, test := range []struct {
		version string
		valid   bool
	}{
		{version: "1.2.3", valid: true},
		{version: "v1.2.3", valid: true},
		{version: "V1.2.3", valid: true},
		{version: "20260102123456-beta", valid: true},
		{version: "v20260102123456-beta", valid: true},
		{version: "V1.2.3-beta", valid: true},
		{version: "01.2.3", valid: false},
		{version: "1.02.3", valid: false},
		{version: "V1.02.3-beta", valid: false},
		{version: "1.2.3-beta-extra", valid: false},
	} {
		if got := validVersionSelector(test.version); got != test.valid {
			t.Errorf("validVersionSelector(%q) = %t, want %t", test.version, got, test.valid)
		}
	}
	if got := normalizeVersionTag("V1.2.3"); got != "1.2.3" {
		t.Fatalf("normalizeVersionTag(V1.2.3) = %q", got)
	}
	if got := normalizeVersionTag("1.2.3"); got != "1.2.3" {
		t.Fatalf("normalizeVersionTag(1.2.3) = %q", got)
	}
}

func TestVersionBranchMatchingAndComparison(t *testing.T) {
	for _, test := range []struct {
		version string
		branch  string
		want    bool
	}{
		{version: "V1.2.3", branch: "stable", want: true},
		{version: "V1.2.3-beta", branch: "beta", want: true},
		{version: "V1.02.3-beta", branch: "beta", want: false},
		{version: "20260102123456-beta", branch: "devel", want: true},
	} {
		if got := VersionMatchesBranch(test.version, test.branch); got != test.want {
			t.Errorf("VersionMatchesBranch(%q, %q) = %t, want %t", test.version, test.branch, got, test.want)
		}
	}
	options := CheckOptions{Current: "v1.2.3"}
	if newerRelease(Release{TagName: "V1.2.3"}, nil, options) {
		t.Fatal("same stable release with uppercase prefix was considered newer")
	}
	if !newerRelease(Release{TagName: "V1.2.4"}, nil, options) {
		t.Fatal("higher stable release with uppercase prefix was not considered newer")
	}
}

func TestLoadStagedUsesVersionSelectorOnly(t *testing.T) {
	for _, version := range []string{"v1.2.3", "V1.2.3", "20260102123456-beta", "V1.2.3-beta", "1.2.3-beta", "devel"} {
		dir := t.TempDir()
		stageDir := filepath.Join(dir, "update")
		if err := os.Mkdir(stageDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "jokes.new"), []byte("binary"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stageDir, "jokes.new.version"), []byte(version+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		staged, path, err := LoadStaged(dir)
		if err != nil || staged.Version != version || filepath.Base(path) != "jokes.new" {
			t.Fatalf("LoadStaged(%q) = %+v, %q, %v", version, staged, path, err)
		}
	}
	if validVersionSelector("../v1.2.3") || validVersionSelector("1.2.3-beta-extra") {
		t.Fatal("invalid version selector was accepted")
	}
}

func TestRecoverPendingRestoresUnreadyCandidate(t *testing.T) {
	dir := t.TempDir()
	current := filepath.Join(dir, "jokes")
	if err := os.WriteFile(current, []byte("candidate"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current+".previous", []byte("previous"), 0o700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(pendingUpdate{PreviousVersion: "v1.2.2", AttemptedVersion: "v1.2.3", InstallPath: current})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingPath(current), record, 0o600); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if handled, err := RecoverPending(current, dataDir, "v1.2.3", ""); !handled || !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("RecoverPending() = %t, %v", handled, err)
	}
	contents, err := os.ReadFile(current)
	if err != nil || string(contents) != "previous" {
		t.Fatalf("restored binary = %q, %v", contents, err)
	}
	if _, err := os.Stat(pendingPath(current)); !os.IsNotExist(err) {
		t.Fatalf("pending record remains: %v", err)
	}
}

func TestWriteAndConsumeAttemptMarkerOnce(t *testing.T) {
	dir := t.TempDir()
	updateDir := filepath.Join(dir, "update")
	if err := os.Mkdir(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(dir, "jokes")
	if err := os.WriteFile(current, []byte("candidate"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current+".previous", []byte("previous"), 0o700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(pendingUpdate{PreviousVersion: "v1.2.2", AttemptedVersion: "v1.2.3", InstallPath: current})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingPath(current), record, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteAttemptMarker(dir, current, "v1.2.3", os.Geteuid()); err != nil {
		t.Fatal(err)
	}
	attempt, consumed, err := ConsumeAttemptMarker(dir, current)
	if err != nil || !consumed || attempt != "v1.2.3" {
		t.Fatalf("ConsumeAttemptMarker() = %q, %t, %v", attempt, consumed, err)
	}
	if _, consumed, err := ConsumeAttemptMarker(dir, current); err != nil || consumed {
		t.Fatalf("second ConsumeAttemptMarker() = %t, %v; want not consumed", consumed, err)
	}
}

func TestWriteAndConsumeRollbackNoticeOnce(t *testing.T) {
	dir := t.TempDir()
	updateDir := filepath.Join(dir, "update")
	if err := os.Mkdir(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	want := RollbackNotice{PreviousVersion: "v1.2.2", AttemptedVersion: "v1.2.3", FailureStage: "readiness", Reason: "ready_marker_missing"}
	if err := WriteRollbackNotice(dir, "v1.2.3", want, os.Geteuid()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(updateDir, "v1.2.3.rolled_back")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("rollback marker mode = %v, %v", info, err)
	}
	got, found, err := ConsumeRollbackNotice(dir, "")
	if err != nil || !found || got != want {
		t.Fatalf("ConsumeRollbackNotice() = %+v, %t, %v", got, found, err)
	}
	if _, found, err := ConsumeRollbackNotice(dir, ""); err != nil || found {
		t.Fatalf("second ConsumeRollbackNotice() = %t, %v; want not found", found, err)
	}
}

func TestRecoverPendingPersistsRollbackAuditSequence(t *testing.T) {
	dataDir, current, auditPath := pendingRecoveryFixture(t, false)
	handled, err := RecoverPendingAudited(current, dataDir, "v1.2.3", "", auditPath)
	if !handled || !errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("RecoverPendingAudited() = %t, %v", handled, err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		var event auditlog.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event.Event)
	}
	if !slices.Equal(events, []string{"update.rollback_started", "update.rolled_back"}) {
		t.Fatalf("rollback audit events = %v", events)
	}
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if result := writer.Verify(); !result.Verified || result.Broken {
		t.Fatalf("audit chain verification = %+v", result)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverPendingPersistsRollbackFailureAuditSequence(t *testing.T) {
	dataDir, current, auditPath := pendingRecoveryFixture(t, true)
	handled, err := RecoverPendingAudited(current, dataDir, "v1.2.3", "", auditPath)
	if !handled || err == nil || errors.Is(err, ErrUpdateRolledBack) {
		t.Fatalf("RecoverPendingAudited() = %t, %v; want failed restore", handled, err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(string(contents)), "\n") {
		var event auditlog.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event.Event)
	}
	if !slices.Equal(events, []string{"update.rollback_started", "update.rollback_failed"}) {
		t.Fatalf("rollback failure audit events = %v", events)
	}
}

func TestRecoverPendingPersistsInstalledAuditAfterReadiness(t *testing.T) {
	dataDir, current, auditPath := pendingRecoveryFixture(t, false)
	if err := MarkReady(dataDir, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	handled, err := RecoverPendingAudited(current, dataDir, "v1.2.3", "", auditPath)
	if !handled || err != nil {
		t.Fatalf("RecoverPendingAudited() = %t, %v", handled, err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(contents))), &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "update.installed" || event.Details["previous_version"] != "v1.2.2" || event.Details["attempted_version"] != "v1.2.3" {
		t.Fatalf("installed audit event = %+v", event)
	}
}

func pendingRecoveryFixture(t *testing.T, invalidPrevious bool) (string, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	current := filepath.Join(dataDir, "jokes")
	if err := os.WriteFile(current, []byte("candidate"), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := current + ".previous"
	if invalidPrevious {
		if err := os.Mkdir(previous, 0o700); err != nil {
			t.Fatal(err)
		}
	} else if err := os.WriteFile(previous, []byte("previous"), 0o700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(pendingUpdate{PreviousVersion: "v1.2.2", AttemptedVersion: "v1.2.3", InstallPath: current})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pendingPath(current), record, 0o600); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	return dataDir, current, auditPath
}

func TestCheckForUpdateCumulativeAndDeferred(t *testing.T) {
	publishedOld := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	publishedNew := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	releases := []Release{
		{TagName: "20260201000000-beta", Prerelease: true, PublishedAt: publishedNew},
		{TagName: "20260101000000-beta", Prerelease: true, PublishedAt: publishedOld},
		{TagName: "20251201000000-beta", Prerelease: true, PublishedAt: publishedOld.Add(-31 * 24 * time.Hour)},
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
	got, err := client.CheckForUpdate(context.Background(), CheckOptions{Branch: "beta", Current: "20251201000000-beta", Scheduled: true, Defer: 30 * 24 * time.Hour, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "20260101000000-beta" {
		t.Fatalf("deferred candidate = %#v; want older eligible beta", got)
	}
	got, err = client.CheckForUpdate(context.Background(), CheckOptions{Branch: "beta", Current: "20251201000000-beta", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "20260201000000-beta" {
		t.Fatalf("manual candidate = %#v; want newest beta", got)
	}
}

func TestCheckForUpdateUsesChannelOrderingInsteadOfAPIOrder(t *testing.T) {
	published := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	releases := []Release{
		{TagName: "v1.8.0", PublishedAt: published.Add(time.Hour)},
		{TagName: "v1.9.0", PublishedAt: published},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(releases)
	}))
	defer server.Close()
	client := NewClient("", "", server.Client())
	client.APIBase = server.URL
	got, err := client.CheckForUpdate(context.Background(), CheckOptions{Branch: "stable", Current: "v1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "v1.9.0" {
		t.Fatalf("selected stable release = %#v; want highest SemVer v1.9.0", got)
	}
}

func TestDevelSelectsNewestPublicationAcrossAllCandidates(t *testing.T) {
	base := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	releases := []Release{
		{TagName: "v1.9.0", PublishedAt: base.Add(2 * time.Hour)},
		{TagName: "v1.8.0", PublishedAt: base.Add(3 * time.Hour)},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(releases)
	}))
	defer server.Close()
	client := NewClient("", "", server.Client())
	client.APIBase = server.URL
	got, err := client.CheckForUpdate(context.Background(), CheckOptions{
		Branch: "devel", Current: "v1.0.0", BuildEpoch: base.Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.TagName != "v1.8.0" {
		t.Fatalf("selected devel release = %#v; want newest publication v1.8.0", got)
	}
}

func TestDevelReleaseNeedsMoreThanOneHourBeyondBuild(t *testing.T) {
	builtAt := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	options := CheckOptions{Current: "devel", BuildEpoch: builtAt.Unix()}
	if newerRelease(Release{TagName: "devel", PublishedAt: builtAt.Add(time.Hour)}, nil, options) {
		t.Fatal("devel release published exactly one hour after the build was considered newer")
	}
	if !newerRelease(Release{TagName: "devel", PublishedAt: builtAt.Add(time.Hour + time.Second)}, nil, options) {
		t.Fatal("devel release published more than one hour after the build was not considered newer")
	}
}

func TestCrossFormatReleaseUsesRunningReleasePublicationTime(t *testing.T) {
	currentPublished := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	current := Release{TagName: "v1.2.3", PublishedAt: currentPublished}
	options := CheckOptions{Current: "v1.2.3", BuildEpoch: currentPublished.Add(-24 * time.Hour).Unix()}
	if newerRelease(Release{TagName: "20260601130000-beta", PublishedAt: currentPublished.Add(-30 * time.Minute)}, []Release{current}, options) {
		t.Fatal("cross-format beta newer than build but older than current release was accepted")
	}
	if !newerRelease(Release{TagName: "20260601130000-beta", PublishedAt: currentPublished.Add(time.Hour)}, []Release{current}, options) {
		t.Fatal("cross-format beta published after current release was rejected")
	}
}

func TestMixedBetaFormatsUsePublicationTime(t *testing.T) {
	base := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	timestampBeta := Release{TagName: "20260601130000-beta", PublishedAt: base.Add(time.Hour)}
	semverBeta := Release{TagName: "v9.9.9-beta", PublishedAt: base}
	if got := compareBetaReleases(timestampBeta, semverBeta); got <= 0 {
		t.Fatalf("timestamp beta comparison = %d; later publication must rank higher", got)
	}
	if got := compareBetaReleases(semverBeta, timestampBeta); got >= 0 {
		t.Fatalf("reverse timestamp beta comparison = %d; earlier publication must rank lower", got)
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
	selector, err := os.ReadFile(filepath.Join(directory, "update", "jokes.new.version"))
	if err != nil || string(selector) != release.TagName+"\n" {
		t.Fatalf("staged version selector = %q, %v", selector, err)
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
	stagedBinaryName := "jokes.new"
	if runtime.GOOS == "windows" {
		stagedBinaryName += ".exe"
	}
	if err := os.WriteFile(filepath.Join(stageDir, stagedBinaryName), stagedBinary, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "jokes.new.version"), []byte("v1.2.3\n"), 0o600); err != nil {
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
