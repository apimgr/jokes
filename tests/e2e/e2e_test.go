//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
	serverapp "github.com/apimgr/jokes/src/server"
	"github.com/chromedp/cdproto/emulation"
	cdpinput "github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"
	nethtml "golang.org/x/net/html"
	"gopkg.in/yaml.v3"
)

var (
	baseURL     string
	client      *http.Client
	serverCmd   *exec.Cmd
	serverLog   *os.File
	serverDir   string
	serverStop  context.CancelFunc
	serverWait  chan error
	proxyServer *httptest.Server
	workerProxy struct {
		sync.Mutex
		pending bool
		script  string
		served  chan struct{}
	}
)

type joke struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Joke       string   `json:"joke"`
	Setup      string   `json:"setup"`
	Delivery   string   `json:"delivery"`
	Categories []string `json:"categories"`
}

type apiEnvelope struct {
	OK   bool            `json:"ok"`
	Data json.RawMessage `json:"data"`
}

func TestMain(m *testing.M) {
	if err := startServer(); err != nil {
		fmt.Fprintln(os.Stderr, "E2E server startup:", err)
		os.Exit(1)
	}
	code := m.Run()
	stopServer()
	os.Exit(code)
}

func startServer() error {
	binary := os.Getenv("TEST_BINARY")
	if binary == "" {
		return errors.New("TEST_BINARY must name the server binary built by tests/e2e.sh")
	}
	if _, err := os.Stat(binary); err != nil {
		return fmt.Errorf("server binary %q: %w", binary, err)
	}
	artifactDir := os.Getenv("TEST_ARTIFACT_DIR")
	if artifactDir == "" {
		return errors.New("TEST_ARTIFACT_DIR must point to the run's project-scoped temp directory")
	}
	serverDir = filepath.Join(artifactDir, "server")
	for _, dir := range []string{"config", "data", "logs", "backups"} {
		if err := os.MkdirAll(filepath.Join(serverDir, dir), 0o700); err != nil {
			return err
		}
	}
	if err := os.Chmod(serverDir, 0o711); err != nil {
		return err
	}
	serverConfig := "server:\n  geoip:\n    enabled: false\nlimit:\n  rate:\n    read:\n      requests: 10000\n    write:\n      requests: 10000\n    health:\n      requests: 10000\n    per_client_max: 20000\n"
	if err := os.WriteFile(filepath.Join(serverDir, "config", "server.yml"), []byte(serverConfig), 0o600); err != nil {
		return fmt.Errorf("write isolated E2E server configuration: %w", err)
	}
	port := 0
	var err error
	if configuredPort := strings.TrimSpace(os.Getenv("E2E_PORT")); configuredPort != "" {
		port, err = strconv.Atoi(configuredPort)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("invalid E2E_PORT %q", configuredPort)
		}
	} else {
		port, err = reservePort()
		if err != nil {
			return err
		}
	}
	baseURL = "http://127.0.0.1:" + strconv.Itoa(port)
	browserHost := strings.TrimSpace(os.Getenv("E2E_BROWSER_HOST"))
	if browserHost == "" {
		browserHost = "e2e"
	}
	client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	logPath := filepath.Join(artifactDir, "server.log")
	serverLog, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	serverStop = cancel
	serverCmd = exec.CommandContext(ctx, binary, "--debug", "--address", "0.0.0.0", "--port", strconv.Itoa(port), "--config", filepath.Join(serverDir, "config"), "--data", filepath.Join(serverDir, "data"), "--log", filepath.Join(serverDir, "logs"))
	serverCmd.Stdout, serverCmd.Stderr = serverLog, serverLog
	serverCmd.Env = append(os.Environ(), "CONFIG_DIR="+filepath.Join(serverDir, "config"), "DATA_DIR="+filepath.Join(serverDir, "data"), "LOG_DIR="+filepath.Join(serverDir, "logs"), "BACKUP_DIR="+filepath.Join(serverDir, "backups"), "MODE=production")
	if err := serverCmd.Start(); err != nil {
		cancel()
		return err
	}
	serverWait = make(chan error, 1)
	wait := serverWait
	go func() { wait <- serverCmd.Wait() }()
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		response, requestErr := client.Get(baseURL + "/api/v1/server/healthz")
		if requestErr == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK || response.StatusCode == http.StatusServiceUnavailable {
				backend, parseErr := url.Parse(baseURL)
				if parseErr != nil {
					return fmt.Errorf("parse E2E backend URL: %w", parseErr)
				}
				reverseProxy := httputil.NewSingleHostReverseProxy(backend)
				proxyServer = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/sw.js" {
						workerProxy.Lock()
						if workerProxy.pending {
							workerProxy.pending = false
							script, served := workerProxy.script, workerProxy.served
							workerProxy.Unlock()
							writer.Header().Set("Content-Type", "application/javascript; charset=utf-8")
							writer.Header().Set("Cache-Control", "no-cache")
							writer.Header().Set("Service-Worker-Allowed", "/")
							writer.WriteHeader(http.StatusOK)
							_, _ = io.WriteString(writer, script)
							close(served)
							return
						}
						workerProxy.Unlock()
					}
					reverseProxy.ServeHTTP(writer, request)
				}))
				baseURL = proxyServer.URL
				proxyPort := proxyServer.Listener.Addr().(*net.TCPAddr).Port
				_ = os.Setenv("E2E_BROWSER_BASE_URL", "http://"+browserHost+":"+strconv.Itoa(proxyPort))
				return nil
			}
		}
		select {
		case processErr := <-serverWait:
			serverWait = nil
			return fmt.Errorf("server exited during startup (%v); see %s", processErr, logPath)
		default:
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("server did not answer health checks before timeout; see %s", logPath)
}

func servePreviousBuildWorker(script string) <-chan struct{} {
	workerProxy.Lock()
	defer workerProxy.Unlock()
	workerProxy.pending = true
	workerProxy.script = script
	workerProxy.served = make(chan struct{})
	return workerProxy.served
}

func reservePort() (int, error) {
	if value := os.Getenv("E2E_PORT"); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 64000 || port > 64999 {
			return 0, fmt.Errorf("E2E_PORT must be an integer from 64000 through 64999")
		}
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			return 0, fmt.Errorf("E2E_PORT %d is unavailable: %w", port, err)
		}
		_ = listener.Close()
		return port, nil
	}
	for port := 64000; port <= 64999; port++ {
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			listener.Close()
			return port, nil
		}
	}
	return 0, errors.New("no available port in the required 64000-64999 range")
}

func stopServer() {
	proxy := proxyServer
	proxyServer = nil
	if proxy != nil {
		proxy.Close()
	}
	stop := serverStop
	serverStop = nil
	if stop != nil {
		stop()
	}
	wait := serverWait
	serverWait = nil
	if wait != nil {
		select {
		case <-wait:
		case <-time.After(5 * time.Second):
			if serverCmd != nil && serverCmd.Process != nil {
				_ = serverCmd.Process.Kill()
			}
			<-wait
		}
	}
	log := serverLog
	serverLog = nil
	if log != nil {
		_ = log.Close()
	}
}

func get(t *testing.T, path, accept string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return response, body
}

func readJoke(t *testing.T, path string) joke {
	t.Helper()
	response, body := get(t, path, "application/json")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned %d: %s", path, response.StatusCode, body)
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("GET %s was not JSON: %v", path, err)
	}
	var value joke
	if err := json.Unmarshal(envelope.Data, &value); err != nil {
		t.Fatalf("GET %s did not contain a joke: %v", path, err)
	}
	return value
}

func firstJoke(t *testing.T) joke {
	t.Helper()
	response, body := get(t, "/api/v1/jokes/all?limit=1", "application/json")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("list jokes returned %d: %s", response.StatusCode, body)
	}
	var envelope apiEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Jokes []joke `json:"jokes"`
	}
	if err := json.Unmarshal(envelope.Data, &result); err != nil || len(result.Jokes) == 0 {
		t.Fatalf("list response has no joke: err=%v body=%s", err, body)
	}
	return result.Jokes[0]
}

func (j joke) Text() string {
	if j.Type == "twopart" {
		return strings.TrimSpace(j.Setup + " " + j.Delivery)
	}
	return strings.TrimSpace(j.Joke)
}

func pagePaths(category string) []string {
	paths := []string{"/", "/browse", "/search?q=joke", "/random", "/categories", "/server/about", "/server/help", "/server/healthz", "/server/privacy", "/server/terms", "/server/dpo", "/server/contact", "/server/security", "/server/security/policy", "/server/security/thanks", "/server/help/mcp", "/server/preferences", "/server/preferences/tokens", "/server/preferences/sync", "/server/docs/swagger", "/server/docs/graphql", "/server/not-a-page"}
	if category != "" {
		paths = append(paths, "/categories/"+url.PathEscape(category))
	}
	return paths
}

var (
	docTypePattern    = regexp.MustCompile(`(?i)<!doctype\s+html`)
	titlePattern      = regexp.MustCompile(`(?is)<title>\s*[^<]+\s*</title>`)
	langPattern       = regexp.MustCompile(`(?i)<html[^>]+lang="[^"]+"`)
	charsetPattern    = regexp.MustCompile(`(?i)<meta[^>]+charset="?utf-8`)
	viewportPattern   = regexp.MustCompile(`(?i)<meta[^>]+name="viewport"`)
	themeBodyPattern  = regexp.MustCompile(`(?i)<body[^>]*data-theme="([^"]+)"`)
	rawTranslationKey = regexp.MustCompile(`^[a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)+$`)
	goVersionText     = regexp.MustCompile(`^go\d+\.\d+(?:\.\d+)?$`)
	placeholderText   = regexp.MustCompile(`(?i:\b(?:undefined|null|NaN)\b|\[object Object\]|\{\{|\}\})|\bTODO\b`)
)

func assertHTML(t *testing.T, path string, status, expectedStatus int, body []byte) {
	t.Helper()
	if status != expectedStatus {
		t.Fatalf("GET %s returned %d, want %d: %s", path, status, expectedStatus, body)
	}
	if !docTypePattern.Match(body) || !titlePattern.Match(body) || !langPattern.Match(body) || !charsetPattern.Match(body) || !viewportPattern.Match(body) {
		t.Fatalf("GET %s is missing the complete SSR document contract", path)
	}
	if strings.Contains(string(body), `<div id="app"></div>`) || strings.Contains(string(body), "Loading…") {
		t.Fatalf("GET %s returned a client-only shell", path)
	}
	assertNoTranslationKeysOrPlaceholders(t, path, body)
}

func assertNoTranslationKeysOrPlaceholders(t *testing.T, path string, body []byte) {
	t.Helper()
	root, err := nethtml.Parse(strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("parse %s HTML for visible text checks: %v", path, err)
	}
	var visit func(*nethtml.Node)
	visit = func(node *nethtml.Node) {
		if node.Type == nethtml.ElementNode && (node.Data == "script" || node.Data == "style" || node.Data == "pre" || node.Data == "code") {
			return
		}
		if node.Type == nethtml.TextNode {
			text := strings.TrimSpace(node.Data)
			if rawTranslationKey.MatchString(text) && !goVersionText.MatchString(text) {
				t.Errorf("GET %s renders translation key %q", path, text)
			}
			if match := placeholderText.FindString(text); match != "" {
				t.Errorf("GET %s renders placeholder text %q", path, match)
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(root)
}

func documentLanguageAndDirection(body []byte) (string, string, error) {
	root, err := nethtml.Parse(strings.NewReader(string(body)))
	if err != nil {
		return "", "", err
	}
	var language, direction string
	var findHTML func(*nethtml.Node)
	findHTML = func(node *nethtml.Node) {
		if node.Type == nethtml.ElementNode && node.Data == "html" {
			for _, attr := range node.Attr {
				switch attr.Key {
				case "lang":
					language = attr.Val
				case "dir":
					direction = attr.Val
				}
			}
			return
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			findHTML(child)
		}
	}
	findHTML(root)
	return language, direction, nil
}

func TestSSRTier1RendersProjectAndServerPages(t *testing.T) {
	first := firstJoke(t)
	if first.ID == "" || first.Text() == "" || len(first.Categories) == 0 {
		t.Fatalf("fixture joke is incomplete: %+v", first)
	}
	healthResponse, healthBody := get(t, "/api/v1/server/healthz", "application/json")
	if healthResponse.StatusCode != http.StatusOK {
		t.Fatalf("health API returned %d: %s", healthResponse.StatusCode, healthBody)
	}
	var health struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(healthBody, &health); err != nil {
		t.Fatalf("health API returned invalid JSON: %v", err)
	}
	healthPageStatus := http.StatusOK
	if health.Status == "unhealthy" || health.Status == "maintenance" || health.Status == "shutting_down" {
		healthPageStatus = http.StatusServiceUnavailable
	}
	for _, path := range pagePaths(first.Categories[0]) {
		t.Run(strings.ReplaceAll(strings.Trim(path, "/?=&"), "/", "_"), func(t *testing.T) {
			response, body := get(t, path, "text/html")
			expectedStatus := http.StatusOK
			if path == "/server/healthz" {
				expectedStatus = healthPageStatus
			} else if path == "/server/not-a-page" {
				expectedStatus = http.StatusNotFound
			}
			assertHTML(t, path, response.StatusCode, expectedStatus, body)
		})
	}
	operatorToken := readE2EOperatorToken(t)
	request, err := http.NewRequest(http.MethodGet, baseURL+"/debug/error500", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+operatorToken)
	request.Header.Set("Accept", "text/html")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("GET /debug/error500 with operator token: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusInternalServerError || !strings.Contains(string(body), `class="section-card error-page"`) {
		t.Fatalf("authenticated debug error did not render themed HTTP 500: status=%d read error=%v", response.StatusCode, readErr)
	}
	response, body = get(t, "/server/security/report/sec_0123456789abcdef?token=invalid", "text/html")
	if response.StatusCode != http.StatusNotFound || !docTypePattern.Match(body) {
		t.Fatalf("unknown security report status should render a themed 404, got %d: %s", response.StatusCode, body)
	}
	response, _ = get(t, "/server/preferences/sync/import?theme=dark", "text/html")
	if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") == "" {
		t.Fatalf("preference import should redirect after applying or gating values, got %d", response.StatusCode)
	}
	response, body = get(t, "/", "text/html")
	assertHTML(t, "/", response.StatusCode, http.StatusOK, body)
	if !strings.Contains(string(body), `id="main-content"`) || !strings.Contains(string(body), "homepage-stats") {
		t.Fatal("home page did not SSR its accessible content and live collection statistics")
	}
	apiJoke := readJoke(t, "/api/v1/jokes/"+url.PathEscape(first.ID))
	pagePath := "/jokes/" + url.PathEscape(first.ID)
	response, body = get(t, pagePath, "text/html")
	assertHTML(t, pagePath, response.StatusCode, http.StatusOK, body)
	if !strings.Contains(html.UnescapeString(string(body)), apiJoke.Text()) {
		t.Fatalf("SSR joke %s does not match the API representation", first.ID)
	}
	searchText := first.Text()
	if len(searchText) > 24 {
		searchText = searchText[:24]
	}
	searchPath := "/search?q=" + url.QueryEscape(searchText)
	response, body = get(t, searchPath, "text/html")
	assertHTML(t, searchPath, response.StatusCode, http.StatusOK, body)
	if !strings.Contains(html.UnescapeString(string(body)), first.Text()) {
		t.Fatal("search results did not render the matching joke from the catalog")
	}
	unknownPath := "/jokes/2147483647"
	response, body = get(t, unknownPath, "text/html")
	if response.StatusCode != http.StatusNotFound || !docTypePattern.Match(body) {
		t.Fatalf("unknown joke should render a themed 404, got %d: %s", response.StatusCode, body)
	}
}

func TestSSRTier1UsesEverySupportedLanguageForServerPages(t *testing.T) {
	for _, language := range i18n.SupportedLanguages() {
		for _, pagePath := range pagePaths("") {
			if !strings.HasPrefix(pagePath, "/server/") || pagePath == "/server/not-a-page" {
				continue
			}
			localizedPath := pagePath + "?lang=" + url.QueryEscape(language.Code)
			t.Run(language.Code+pagePath, func(t *testing.T) {
				response, body := get(t, localizedPath, "text/html")
				if pagePath == "/server/healthz" {
					if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
						t.Fatalf("GET %s returned %d", localizedPath, response.StatusCode)
					}
				} else if response.StatusCode != http.StatusOK {
					t.Fatalf("GET %s returned %d: %s", localizedPath, response.StatusCode, body)
				}
				assertNoTranslationKeysOrPlaceholders(t, localizedPath, body)
				gotLanguage, gotDirection, err := documentLanguageAndDirection(body)
				if err != nil {
					t.Fatalf("parse document language: %v", err)
				}
				if gotLanguage != language.Code || gotDirection != language.Direction {
					t.Errorf("document lang/dir = %q/%q, want %q/%q", gotLanguage, gotDirection, language.Code, language.Direction)
				}
			})
		}
	}
}

func TestSSRAndAPIContentNegotiation(t *testing.T) {
	for _, path := range []string{"/api/v1/jokes/random", "/api/v1/jokes/categories", "/api/v1/jokes/count", "/api/v1/jokes/all?limit=1"} {
		t.Run(path+"_json", func(t *testing.T) {
			response, body := get(t, path, "application/json")
			if response.StatusCode != http.StatusOK || !json.Valid(body) {
				t.Fatalf("JSON negotiation failed: status=%d body=%s", response.StatusCode, body)
			}
		})
		t.Run(path+"_text", func(t *testing.T) {
			response, body := get(t, path, "text/plain")
			if response.StatusCode != http.StatusOK || strings.Contains(strings.ToLower(string(body)), `"type"`) {
				t.Fatalf("text negotiation failed: status=%d body=%s", response.StatusCode, body)
			}
		})
	}
	response, body := get(t, "/api/v1/jokes/random.txt", "")
	if response.StatusCode != http.StatusOK || !strings.Contains(response.Header.Get("Content-Type"), "text/plain") || len(body) == 0 {
		t.Fatalf(".txt route failed: status=%d type=%q body=%s", response.StatusCode, response.Header.Get("Content-Type"), body)
	}
	response, body = get(t, "/", "text/plain")
	if response.StatusCode != http.StatusOK || docTypePattern.Match(body) {
		t.Fatalf("frontend text negotiation failed: status=%d body=%s", response.StatusCode, body)
	}
}

func TestHealthTier1ContractAndHTTPStatus(t *testing.T) {
	response, body := get(t, "/api/v1/server/healthz", "application/json")
	var health struct {
		Project struct {
			Name string `json:"name"`
		} `json:"project"`
		Status   string                     `json:"status"`
		Version  string                     `json:"version"`
		Checks   map[string]string          `json:"checks"`
		Features map[string]json.RawMessage `json:"features"`
		Stats    map[string]json.RawMessage `json:"stats"`
	}
	if err := json.Unmarshal(body, &health); err != nil {
		t.Fatalf("health endpoint returned invalid JSON: %v: %s", err, body)
	}
	if health.Project.Name == "" || health.Version == "" || len(health.Checks) == 0 || len(health.Features) == 0 || len(health.Stats) == 0 {
		t.Fatalf("health endpoint is missing required public fields: %s", body)
	}
	wantStatus := http.StatusOK
	switch health.Status {
	case "unhealthy", "maintenance", "shutting_down":
		wantStatus = http.StatusServiceUnavailable
	case "healthy", "degraded", "restart_required":
	default:
		t.Fatalf("health status %q is not a PART 13 status", health.Status)
	}
	if response.StatusCode != wantStatus {
		t.Fatalf("health status %q returned HTTP %d, want %d", health.Status, response.StatusCode, wantStatus)
	}
}

func browserContext(t *testing.T) context.Context {
	return browserContextWithTimeout(t, 90*time.Second)
}

func browserContextWithTimeout(t *testing.T, timeout time.Duration) context.Context {
	t.Helper()
	endpoint := os.Getenv("CHROME_CDP_URL")
	if endpoint == "" {
		t.Fatal("CHROME_CDP_URL must point to the headless Chromium sidecar")
	}
	versionURL := strings.Replace(endpoint, "ws://", "http://", 1)
	versionURL = strings.TrimRight(versionURL, "/") + "/json/version"
	ready := false
	var lastErr error
	lastStatus := 0
	client := &http.Client{Timeout: 2 * time.Second}
	for attempt := 0; attempt < 50; attempt++ {
		response, err := client.Get(versionURL)
		if err == nil {
			lastStatus = response.StatusCode
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				ready = true
				break
			}
		} else {
			lastErr = err
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("headless Chromium did not become ready at %s (last status %d, last error %v)", versionURL, lastStatus, lastErr)
	}
	allocator, cancelAllocator := chromedp.NewRemoteAllocator(context.Background(), endpoint)
	ctx, cancelBrowser := chromedp.NewContext(allocator, chromedp.WithNewBrowserContext())
	t.Cleanup(func() {
		cancelBrowser()
		cancelAllocator()
	})
	ctx, cancelTimeout := context.WithTimeout(ctx, timeout)
	t.Cleanup(cancelTimeout)
	return ctx
}

func emulateInstalledPWA(ctx context.Context) error {
	return chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := cdppage.AddScriptToEvaluateOnNewDocument(`Object.defineProperty(navigator, 'standalone', {configurable: true, value: true})`).Do(ctx)
		return err
	}))
}

func browserBaseURL(t *testing.T) string {
	t.Helper()
	base := os.Getenv("E2E_BROWSER_BASE_URL")
	if base == "" {
		t.Fatal("E2E_BROWSER_BASE_URL must point to the test server on the isolated Docker network")
	}
	return base
}

func TestPWAInstallDialogScreenshots(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	artifactDir := os.Getenv("TEST_ARTIFACT_DIR")
	if artifactDir == "" {
		t.Fatal("TEST_ARTIFACT_DIR must point to the run's project-scoped temp directory")
	}
	screenshotDir := filepath.Join(artifactDir, "screenshots")
	if err := os.MkdirAll(screenshotDir, 0o700); err != nil {
		t.Fatalf("create screenshot artifact directory: %v", err)
	}
	for _, viewport := range []struct {
		name   string
		width  int64
		height int64
	}{
		{name: "desktop.png", width: 1280, height: 720},
		{name: "mobile.png", width: 750, height: 1334},
	} {
		var screenshot []byte
		if err := chromedp.Run(ctx,
			chromedp.EmulateViewport(viewport.width, viewport.height),
			chromedp.Navigate(base+"/browse"),
			chromedp.WaitReady("body"),
			chromedp.CaptureScreenshot(&screenshot),
		); err != nil {
			t.Fatalf("capture %s PWA screenshot: %v", viewport.name, err)
		}
		if len(screenshot) == 0 {
			t.Fatalf("capture %s PWA screenshot returned no image data", viewport.name)
		}
		if err := os.WriteFile(filepath.Join(screenshotDir, viewport.name), screenshot, 0o600); err != nil {
			t.Fatalf("write %s PWA screenshot artifact: %v", viewport.name, err)
		}
	}
}

func readE2EOperatorToken(t *testing.T) string {
	t.Helper()
	secrets, err := os.ReadFile(filepath.Join(serverDir, "config", "secrets.yml"))
	if err != nil {
		t.Fatalf("read isolated E2E operator secret: %v", err)
	}
	var settings struct {
		Server struct {
			Token string `yaml:"operator_token"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(secrets, &settings); err != nil {
		t.Fatalf("parse isolated E2E operator secret: %v", err)
	}
	if strings.TrimSpace(settings.Server.Token) == "" {
		t.Fatal("isolated E2E operator secret is empty")
	}
	return settings.Server.Token
}

func TestNoJavaScriptTier2PagesAndNativeForm(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	if err := chromedp.Run(ctx,
		network.Enable(),
		network.SetCookie("cookie_consent", "%7B%22essential%22%3Atrue%2C%22preferences%22%3Atrue%2C%22analytics%22%3Afalse%2C%22timestamp%22%3A1%7D").WithURL(base),
	); err != nil {
		t.Fatalf("accept preference cookies for the no-JavaScript preference flow: %v", err)
	}
	first := firstJoke(t)
	paths := pagePaths(first.Categories[0])
	paths = append(paths, "/jokes/"+url.PathEscape(first.ID))
	for _, page := range serverapp.RegisteredPageRoutes() {
		paths = append(paths, page.TestPath)
	}
	paths = append(paths, "/debug/error500", "/jokes/2147483647")
	operatorToken := readE2EOperatorToken(t)
	seenPaths := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		if _, exists := seenPaths[path]; exists {
			continue
		}
		seenPaths[path] = struct{}{}
		t.Run(strings.ReplaceAll(strings.Trim(path, "/?=&"), "/", "_"), func(t *testing.T) {
			var body string
			actions := []chromedp.Action{emulation.SetScriptExecutionDisabled(true)}
			if path == "/debug/components" || path == "/debug/error500" {
				actions = append(actions, network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}))
			}
			actions = append(actions, chromedp.Navigate(base+path), chromedp.WaitReady("body", chromedp.ByQuery), chromedp.OuterHTML("body", &body, chromedp.ByQuery))
			if path == "/debug/components" || path == "/debug/error500" {
				actions = append(actions, network.SetExtraHTTPHeaders(network.Headers{}))
			}
			err := chromedp.Run(ctx, actions...)
			if err != nil {
				t.Fatalf("navigate without JavaScript to %s: %v", path, err)
			}
			if !strings.Contains(body, "id=\"main-content\"") || !strings.Contains(body, "Skip to main content") {
				t.Fatalf("%s did not render navigable page content without JavaScript", path)
			}
			if path == "/debug/error500" && !strings.Contains(body, `class="section-card error-page"`) {
				t.Fatalf("%s did not render the themed HTTP 500 page without JavaScript", path)
			}
		})
	}
	var prefs string
	if err := chromedp.Run(ctx,
		emulation.SetScriptExecutionDisabled(true),
		chromedp.Navigate(base+"/server/preferences"),
		chromedp.OuterHTML("body", &prefs, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("open preferences without JavaScript: %v", err)
	}
	if !strings.Contains(prefs, `action="/server/preferences"`) || !strings.Contains(prefs, `name="csrf_token"`) {
		t.Fatal("preferences form is not available as a native no-JavaScript form")
	}
	if err := chromedp.Run(ctx,
		chromedp.SetValue("#preference-theme", "light", chromedp.ByQuery),
		chromedp.Click(`form[action="/server/preferences"] button[type="submit"]`, chromedp.ByQuery),
		chromedp.WaitVisible(`body[data-theme="light"]`, chromedp.ByQuery),
		chromedp.OuterHTML("body", &prefs, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("submit the canonical preferences form without JavaScript: %v", err)
	}
	if !strings.Contains(prefs, "Preferences") || !strings.Contains(prefs, `data-js-flash-toast`) {
		t.Fatal("native preferences action did not render its page and server flash toast")
	}
	newTheme := themeBodyPattern.FindStringSubmatch(prefs)
	if len(newTheme) != 2 || newTheme[1] != "light" {
		t.Fatalf("native no-JavaScript preferences form did not apply the selected theme: %s", prefs)
	}
	var exportedCode string
	if err := chromedp.Run(ctx,
		chromedp.Navigate(base+"/server/preferences/sync"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Value("#sync-code", &exportedCode, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("export preferences without JavaScript: %v", err)
	}
	if strings.TrimSpace(exportedCode) == "" {
		t.Fatal("the server-rendered preference export code is empty")
	}
	if err := chromedp.Run(ctx,
		chromedp.Navigate(base+"/server/preferences"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.SetValue("#preference-theme", "dark", chromedp.ByQuery),
		chromedp.Click(`form[action="/server/preferences"] button[type="submit"]`, chromedp.ByQuery),
		chromedp.WaitVisible(`body[data-theme="dark"]`, chromedp.ByQuery),
		chromedp.Navigate(base+"/server/preferences/sync"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.SetValue("#sync-import-code", exportedCode, chromedp.ByQuery),
		chromedp.Click(`form[action="/server/preferences/sync"] button[type="submit"]`, chromedp.ByQuery),
		chromedp.WaitVisible(`body[data-theme="light"]`, chromedp.ByQuery),
		chromedp.Navigate(base+"/server/preferences"),
		chromedp.WaitVisible(`body[data-theme="light"]`, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("round-trip exported preferences through the native sync form: %v", err)
	}
}

func TestOwnerTokenPageResponsiveLayout(t *testing.T) {
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/server/preferences/tokens/primary", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("issue browser-layout owner token: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusCreated {
		t.Fatalf("issue browser-layout owner token returned %d: %s (read error: %v)", response.StatusCode, body, readErr)
	}
	var issued struct {
		Data struct {
			OwnerToken string `json:"owner_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &issued); err != nil || issued.Data.OwnerToken == "" {
		t.Fatalf("primary token response omitted owner_token: err=%v body=%s", err, body)
	}

	ctx := browserContext(t)
	base := browserBaseURL(t)
	if err := chromedp.Run(ctx,
		network.Enable(),
		network.SetCookie("jokes_owner_token_wnggjttn", issued.Data.OwnerToken).WithURL(base),
	); err != nil {
		t.Fatalf("set browser owner cookie: %v", err)
	}
	for _, viewport := range []struct {
		width   int
		desktop bool
	}{
		{width: 375},
		{width: 1280, desktop: true},
	} {
		if err := chromedp.Run(ctx,
			emulation.SetDeviceMetricsOverride(int64(viewport.width), 900, 1, false),
			chromedp.Navigate(base+"/server/preferences/tokens"),
			chromedp.WaitReady("main#main-content .grid", chromedp.ByQuery),
		); err != nil {
			t.Fatalf("open token page at %dpx: %v", viewport.width, err)
		}
		var layout struct {
			Columns   int     `json:"columns"`
			Container float64 `json:"container"`
			Overflow  bool    `json:"overflow"`
		}
		if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => {
            const grid = document.querySelector('main#main-content .grid');
            const container = document.querySelector('main#main-content .container-sm');
            return {
                columns: getComputedStyle(grid).gridTemplateColumns.split(' ').length,
                container: container.getBoundingClientRect().width,
                overflow: document.documentElement.scrollWidth > window.innerWidth
            };
        })()`, &layout)); err != nil {
			t.Fatalf("measure token layout at %dpx: %v", viewport.width, err)
		}
		if layout.Overflow {
			t.Errorf("token page has horizontal overflow at %dpx", viewport.width)
		}
		if viewport.desktop {
			if layout.Columns < 2 {
				t.Errorf("desktop token page has %d columns, want at least two: %+v", layout.Columns, layout)
			}
		} else {
			if layout.Columns != 1 || layout.Container > 375 {
				t.Errorf("mobile token page should use one viewport-contained column: %+v", layout)
			}
		}
	}
}

func TestToastQueueAndDismissal(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	var initial struct {
		Count int    `json:"count"`
		Top   string `json:"top"`
	}
	if err := chromedp.Run(ctx,
		chromedp.Navigate(base+"/server/help"),
		chromedp.WaitReady("#toast-container", chromedp.ByQuery),
		chromedp.Evaluate(`(() => {
			document.body.dataset.toastDuration = '0';
			for (let index = 1; index <= 7; index += 1) showToast('toast-' + index, 'info');
			const visible = [...document.querySelectorAll('#toast-container .toast:not(.toast-removing)')];
			return {count: visible.length, top: visible[0]?.querySelector('.toast-message')?.textContent || ''};
		})()`, &initial),
	); err != nil {
		t.Fatalf("create browser toast queue: %v", err)
	}
	if initial.Count != 5 || initial.Top != "toast-5" {
		t.Fatalf("initial toast stack = %+v, want five visible with newest on top", initial)
	}
	var afterEscape struct {
		Count int    `json:"count"`
		Top   string `json:"top"`
	}
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.dispatchEvent(new KeyboardEvent('keydown', {key: 'Escape', bubbles: true}))`, nil),
		chromedp.Evaluate(`new Promise((resolve, reject) => {
			const deadline = Date.now() + 3000;
			const check = () => {
				const top = document.querySelector('#toast-container .toast:not(.toast-removing) .toast-message')?.textContent || '';
				if (top === 'toast-6') return resolve(true);
				if (Date.now() >= deadline) return reject(new Error('queued toast was not promoted'));
				setTimeout(check, 25);
			};
			check();
		})`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
		chromedp.Evaluate(`(() => { const visible = [...document.querySelectorAll('#toast-container .toast:not(.toast-removing)')]; return {count: visible.length, top: visible[0]?.querySelector('.toast-message')?.textContent || ''}; })()`, &afterEscape),
	); err != nil {
		t.Fatalf("dismiss top toast with Escape: %v", err)
	}
	if afterEscape.Count != 5 || afterEscape.Top != "toast-6" {
		t.Fatalf("toast queue after Escape = %+v, want queued toast promoted", afterEscape)
	}
	var afterClick string
	if err := chromedp.Run(ctx,
		chromedp.WaitNotPresent("#toast-container .toast-removing", chromedp.ByQuery),
		chromedp.Click("#toast-container .toast:not(.toast-removing)", chromedp.ByQuery),
		chromedp.WaitNotPresent("#toast-container .toast-removing", chromedp.ByQuery),
		chromedp.Sleep(50*time.Millisecond),
		chromedp.Evaluate(`document.querySelector('#toast-container .toast:not(.toast-removing) .toast-message')?.textContent || ''`, &afterClick),
	); err != nil {
		t.Fatalf("dismiss toast by clicking its body: %v", err)
	}
	if afterClick != "toast-7" {
		t.Errorf("toast body click promoted %q, want queued toast-7", afterClick)
	}
	var manualStillVisible bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`dismissAllToasts()`, nil),
		chromedp.Sleep(300*time.Millisecond),
		chromedp.Evaluate(`(() => { document.body.dataset.toastDuration = '0'; const id = showToast('manual-toast', 'success'); window.manualToastID = id; return true; })()`, nil),
		chromedp.Sleep(400*time.Millisecond),
		chromedp.Evaluate(`!![...document.querySelectorAll('#toast-container .toast')].find(toast => toast.textContent.includes('manual-toast'))`, &manualStillVisible),
		chromedp.Evaluate(`dismissToast(window.manualToastID)`, nil),
		chromedp.Sleep(300*time.Millisecond),
	); err != nil {
		t.Fatalf("test configured manual toast lifetime and dismissal: %v", err)
	}
	if !manualStillVisible {
		t.Error("toast with configured duration zero auto-dismissed")
	}
	var remaining int
	if err := chromedp.Run(ctx, chromedp.Evaluate(`document.querySelectorAll('#toast-container .toast').length`, &remaining)); err != nil {
		t.Fatalf("count toasts after dismiss all: %v", err)
	}
	if remaining != 0 {
		t.Errorf("dismissAllToasts left %d toast elements", remaining)
	}
}

func TestNoJavaScriptFormFlashUsesCSSFade(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	var body string
	if err := chromedp.Run(ctx,
		network.Enable(),
		network.SetCookie("jokes_form_flash", "action_succeeded").WithURL(base),
		emulation.SetScriptExecutionDisabled(true),
		chromedp.Navigate(base+"/server/help"),
		chromedp.WaitVisible("[data-js-flash-toast]", chromedp.ByQuery),
		chromedp.OuterHTML("body", &body, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("render form flash without JavaScript: %v", err)
	}
	if !strings.Contains(body, `data-js-flash-toast`) || !strings.Contains(body, "Your request was completed.") || !strings.Contains(body, `data-toast-duration="3"`) {
		t.Errorf("no-JavaScript flash page omitted toast markup or its configured duration")
	}
}

func TestBrowserTier3InteractiveNavigationAndOrdinaryTabCleanup(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	operatorToken := readE2EOperatorToken(t)
	var browserErrors []string
	var browserErrorsMu sync.Mutex
	requestURLs := make(map[network.RequestID]string)
	chromedp.ListenTarget(ctx, func(event any) {
		var message string
		switch value := event.(type) {
		case *network.EventRequestWillBeSent:
			browserErrorsMu.Lock()
			requestURLs[value.RequestID] = value.Request.URL
			browserErrorsMu.Unlock()
		case *runtime.EventExceptionThrown:
			message = "uncaught JavaScript exception: " + value.ExceptionDetails.Text
		case *runtime.EventConsoleAPICalled:
			if value.Type == runtime.APITypeError {
				message = "console.error call"
			}
		case *network.EventLoadingFailed:
			if !value.Canceled && value.Type != network.ResourceTypeDocument {
				browserErrorsMu.Lock()
				requestURL := requestURLs[value.RequestID]
				browserErrorsMu.Unlock()
				if strings.HasPrefix(requestURL, "data:") {
					requestURL = strings.SplitN(requestURL, ",", 2)[0] + "[redacted]"
				}
				message = fmt.Sprintf("failed %s request %s: url=%q error=%q blocked=%q", value.Type, value.RequestID, requestURL, value.ErrorText, value.BlockedReason)
			}
		case *network.EventResponseReceived:
			if value.Response != nil && value.Response.Status >= 400 && value.Type != network.ResourceTypeDocument {
				message = fmt.Sprintf("asset request returned %d: %s", value.Response.Status, value.Response.URL)
			}
		}
		if message != "" {
			browserErrorsMu.Lock()
			browserErrors = append(browserErrors, message)
			browserErrorsMu.Unlock()
		}
	})
	var body, location string
	var hasMain bool
	if err := chromedp.Run(ctx,
		runtime.Enable(),
		network.Enable(),
		network.SetCookie("cookie_consent", "%7B%22essential%22%3Atrue%2C%22preferences%22%3Atrue%2C%22analytics%22%3Afalse%2C%22timestamp%22%3A1%7D").WithURL(base),
		network.SetCookie("theme", "auto").WithURL(base),
		emulation.SetScriptExecutionDisabled(false),
		chromedp.Navigate(base+"/"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.OuterHTML("body", &body, chromedp.ByQuery),
		chromedp.Evaluate(`document.querySelector('main#main-content') !== null && document.querySelectorAll('a[href]').length > 0`, &hasMain),
	); err != nil {
		t.Fatalf("open the interactive home page: %v", err)
	}
	if !hasMain || !strings.Contains(body, "Skip to main content") || !strings.Contains(body, "homepage-stats") {
		t.Fatal("browser home page is missing its accessible shell or live collection statistics")
	}
	if err := chromedp.Run(ctx,
		chromedp.Click(`nav#site-navigation a[href="/browse"]`, chromedp.ByQuery),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Location(&location),
	); err != nil {
		t.Fatalf("navigate to Browse in Chromium: %v", err)
	}
	if !strings.HasSuffix(location, "/browse") {
		t.Fatalf("browser navigation landed at %q, want /browse", location)
	}
	var serviceWorker, appCachesRemain, buildHeaderMatches bool
	var browserSecurityContext map[string]any
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`({secure: isSecureContext, origin: location.origin, serviceWorker: typeof navigator.serviceWorker})`, &browserSecurityContext),
		chromedp.Evaluate(`navigator.serviceWorker.getRegistrations().then(registrations => registrations.some(registration => new URL(registration.scope).origin === location.origin && new URL(registration.scope).pathname === '/'))`, &serviceWorker, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
		chromedp.Evaluate(`caches.keys().then(names => names.some(name => name.startsWith('jokes-cache-') || name.startsWith('jokes-offline-strings-')))`, &appCachesRemain, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
		chromedp.Evaluate(`fetch('/api/v1/jokes/count', {cache: 'no-store'}).then(response => response.headers.get('X-Build') === document.body.dataset.build)`, &buildHeaderMatches, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("inspect browser PWA support in context %#v: %v", browserSecurityContext, err)
	}
	if serviceWorker {
		t.Fatal("an ordinary browser tab retained a service worker registration")
	}
	if appCachesRemain {
		t.Fatal("an ordinary browser tab retained app service-worker caches")
	}
	if !buildHeaderMatches {
		t.Fatal("the API build header did not match the SSR page stamp")
	}
	for _, path := range pagePaths(firstJoke(t).Categories[0]) {
		if err := chromedp.Run(ctx,
			chromedp.Navigate(base+path),
			chromedp.WaitReady("body", chromedp.ByQuery),
		); err != nil {
			t.Errorf("crawl page %s in Chromium: %v", path, err)
		}
	}
	themeColors := make(map[string]string, 3)
	for _, theme := range []string{"dark", "light", "auto"} {
		var themeColor, renderedTheme string
		var preferenceSaved bool
		if err := chromedp.Run(ctx,
			chromedp.Navigate(base+"/server/preferences"),
			chromedp.Evaluate(fmt.Sprintf(`fetch('/api/v1/server/preferences', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({theme:%q})}).then(response => response.json()).then(result => result.data.applied.includes('theme'))`, theme), &preferenceSaved, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
			chromedp.Navigate(base+"/server/preferences"),
			chromedp.WaitVisible(`body[data-theme="`+theme+`"]`, chromedp.ByQuery),
			chromedp.Evaluate(`document.body.dataset.theme`, &renderedTheme),
			chromedp.Evaluate(`getComputedStyle(document.body).getPropertyValue('--color-bg').trim()`, &themeColor),
		); err != nil {
			t.Errorf("apply %s theme and inspect its computed color: %v", theme, err)
		} else if !preferenceSaved {
			t.Errorf("server did not accept the %s theme preference", theme)
		} else {
			themeColors[theme] = themeColor
			if renderedTheme != theme {
				t.Errorf("theme preference %q rendered as %q", theme, renderedTheme)
			}
		}
	}
	if themeColors["dark"] == "" || themeColors["light"] == "" || themeColors["dark"] == themeColors["light"] {
		t.Errorf("dark and light themes did not change the computed background: %#v", themeColors)
	}
	var languageSaved bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`fetch('/api/v1/server/preferences', {method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({lang:'es'})}).then(response => response.json()).then(result => result.data.applied.includes('lang'))`, &languageSaved, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
		chromedp.Navigate(base+"/server/preferences"),
		chromedp.WaitVisible(`html[lang="es"]`, chromedp.ByQuery),
	); err != nil {
		t.Errorf("switch browser language to Spanish: %v", err)
	} else if !languageSaved {
		t.Error("server did not accept the Spanish language preference")
	} else {
		var language string
		if err := chromedp.Run(ctx, chromedp.Evaluate(`document.documentElement.lang`, &language)); err != nil || language != "es" {
			t.Errorf("language preference rendered lang=%q, err=%v", language, err)
		}
	}
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(375, 812, 1, false),
		chromedp.Navigate(base+"/"),
		chromedp.WaitReady("body", chromedp.ByQuery),
	); err != nil {
		t.Errorf("render the mobile home page: %v", err)
	} else {
		var horizontalOverflow bool
		if err := chromedp.Run(ctx, chromedp.Evaluate(`document.documentElement.scrollWidth > window.innerWidth`, &horizontalOverflow)); err != nil || horizontalOverflow {
			t.Errorf("375px home page has horizontal overflow=%t, err=%v", horizontalOverflow, err)
		}
	}
	for _, path := range []string{"/jokes/2147483647", "/debug/error500"} {
		var errorPage string
		actions := []chromedp.Action{}
		if path == "/debug/error500" {
			actions = append(actions, network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}))
		}
		actions = append(actions,
			chromedp.Navigate(base+path),
			chromedp.OuterHTML("body", &errorPage, chromedp.ByQuery),
		)
		if path == "/debug/error500" {
			actions = append(actions, network.SetExtraHTTPHeaders(network.Headers{}))
		}
		if err := chromedp.Run(ctx, actions...); err != nil {
			t.Errorf("render error page %s: %v", path, err)
			continue
		}
		if !strings.Contains(errorPage, `class="section-card error-page"`) {
			t.Errorf("%s did not render the themed error page", path)
		}
	}
	time.Sleep(200 * time.Millisecond)
	browserErrorsMu.Lock()
	defer browserErrorsMu.Unlock()
	if len(browserErrors) > 0 {
		t.Errorf("browser reported console, JavaScript, or asset errors: %s", strings.Join(browserErrors, "; "))
	}
}

func TestBrowserNoJavaScriptConsentDecline(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	var banner string
	if err := chromedp.Run(ctx,
		network.Enable(),
		emulation.SetScriptExecutionDisabled(true),
		chromedp.Navigate(base+"/"),
		chromedp.WaitVisible("#cookie-consent", chromedp.ByQuery),
		chromedp.OuterHTML("#cookie-consent", &banner, chromedp.ByQuery),
	); err != nil {
		t.Fatalf("show first-visit consent without JavaScript: %v", err)
	}
	if !strings.Contains(banner, `action="/server/consent"`) || !strings.Contains(banner, `value="decline"`) || !strings.Contains(banner, `value="accept"`) {
		t.Fatalf("first-visit consent banner is missing its native accept/decline actions: %s", banner)
	}
	if err := chromedp.Run(ctx,
		chromedp.Click("#cookie-consent .btn-decline", chromedp.ByQuery),
		chromedp.WaitNotPresent("#cookie-consent", chromedp.ByQuery),
		chromedp.Navigate(base+"/server/preferences"),
		chromedp.WaitReady("body", chromedp.ByQuery),
	); err != nil {
		t.Fatalf("decline first-visit consent without JavaScript: %v", err)
	}
	var consentState struct {
		Preferences bool `json:"preferences"`
		Analytics   bool `json:"analytics"`
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(`({
		preferences: document.querySelector('#consent-preferences')?.checked || false,
		analytics: document.querySelector('#consent-analytics')?.checked || false
	})`, &consentState)); err != nil {
		t.Fatalf("inspect consent preferences after declining: %v", err)
	}
	if consentState.Preferences || consentState.Analytics {
		t.Fatalf("declining consent left optional categories enabled: %+v", consentState)
	}
	if err := chromedp.Run(ctx,
		chromedp.Click(`label[for="consent-preferences"]`, chromedp.ByQuery),
		chromedp.Click(`label[for="consent-analytics"]`, chromedp.ByQuery),
		chromedp.Evaluate(`({
			preferences: document.querySelector('#consent-preferences')?.checked || false,
			analytics: document.querySelector('#consent-analytics')?.checked || false
		})`, &consentState),
	); err != nil {
		t.Fatalf("toggle consent categories without JavaScript: %v", err)
	}
	if !consentState.Preferences || !consentState.Analytics {
		t.Fatalf("native consent labels did not toggle both categories: %+v", consentState)
	}
	if err := chromedp.Run(ctx,
		chromedp.Click(`form[action="/server/preferences"] button[type="submit"]`, chromedp.ByQuery),
		chromedp.WaitVisible(`#consent-preferences:checked`, chromedp.ByQuery),
		chromedp.WaitVisible(`#consent-analytics:checked`, chromedp.ByQuery),
		chromedp.Evaluate(`({
			preferences: document.querySelector('#consent-preferences')?.checked || false,
			analytics: document.querySelector('#consent-analytics')?.checked || false
		})`, &consentState),
	); err != nil {
		t.Fatalf("save granular consent preferences without JavaScript: %v", err)
	}
	if !consentState.Preferences || !consentState.Analytics {
		t.Fatalf("native preferences form did not save both consent categories: %+v", consentState)
	}
}

func TestBrowserResponsiveAccessibilityMatrix(t *testing.T) {
	ctx := browserContextWithTimeout(t, 40*time.Minute)
	base := browserBaseURL(t)
	axeScript, err := os.ReadFile(filepath.Join("vendor", "axe-core-4.14.0", "axe.min.js"))
	if err != nil {
		t.Fatalf("read pinned axe-core: %v", err)
	}
	if err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := cdppage.AddScriptToEvaluateOnNewDocument(string(axeScript)).Do(ctx)
		return err
	})); err != nil {
		t.Fatalf("install pinned axe-core in browser documents: %v", err)
	}
	layoutShiftScript := `window.__layoutShiftScore = 0; window.__layoutShiftSources = []; new PerformanceObserver((list) => list.getEntries().forEach((entry) => { if (!entry.hadRecentInput) { window.__layoutShiftScore += entry.value; for (const source of entry.sources || []) { const node = source.node; const rect = (value) => [value.x, value.y, value.width, value.height].map(Math.round).join('/'); window.__layoutShiftSources.push(Math.round(entry.startTime) + 'ms/' + entry.value.toFixed(3) + '/' + (node?.tagName?.toLowerCase() || 'unknown') + (node?.id ? '#' + node.id : '') + (node?.classList?.length ? '.' + [...node.classList].join('.') : '') + ':' + rect(source.previousRect) + '->' + rect(source.currentRect)); } } })).observe({type: 'layout-shift', buffered: true});`
	if err := chromedp.Run(ctx, chromedp.ActionFunc(func(ctx context.Context) error {
		_, err := cdppage.AddScriptToEvaluateOnNewDocument(layoutShiftScript).Do(ctx)
		return err
	})); err != nil {
		t.Fatalf("install layout-shift observer in browser documents: %v", err)
	}
	if err := chromedp.Run(ctx, network.Enable(), runtime.Enable()); err != nil {
		t.Fatalf("enable browser accessibility and runtime events: %v", err)
	}
	var browserErrors []string
	var browserErrorsMu sync.Mutex
	requestURLs := make(map[network.RequestID]string)
	chromedp.ListenTarget(ctx, func(event any) {
		var message string
		switch value := event.(type) {
		case *network.EventRequestWillBeSent:
			browserErrorsMu.Lock()
			requestURLs[value.RequestID] = value.Request.URL
			browserErrorsMu.Unlock()
		case *runtime.EventExceptionThrown:
			message = "uncaught JavaScript exception: " + value.ExceptionDetails.Text
		case *runtime.EventConsoleAPICalled:
			if value.Type == runtime.APITypeError || value.Type == runtime.APITypeWarning {
				message = "browser console " + string(value.Type)
			}
		case *network.EventLoadingFailed:
			if !value.Canceled && value.Type != network.ResourceTypeDocument {
				browserErrorsMu.Lock()
				requestURL := requestURLs[value.RequestID]
				browserErrorsMu.Unlock()
				message = fmt.Sprintf("failed %s request %q: %s", value.Type, requestURL, value.ErrorText)
			}
		case *network.EventResponseReceived:
			if value.Response != nil && value.Response.Status >= 400 && value.Type != network.ResourceTypeDocument {
				message = fmt.Sprintf("asset request returned %d: %s", value.Response.Status, value.Response.URL)
			}
		}
		if message != "" {
			browserErrorsMu.Lock()
			browserErrors = append(browserErrors, message)
			browserErrorsMu.Unlock()
		}
	})

	fixtureJoke := firstJoke(t)
	category := fixtureJoke.Categories[0]
	paths := pagePaths(category)
	for _, page := range serverapp.RegisteredPageRoutes() {
		switch page.Path {
		case "/jokes/{id}":
			paths = append(paths, "/jokes/"+fixtureJoke.ID)
		case "/categories/{category}":
			paths = append(paths, "/categories/"+url.PathEscape(category))
		default:
			paths = append(paths, page.TestPath)
		}
	}
	paths = append(paths, "/server/maintenance", "/debug/components", "/debug/error500", "/jokes/2147483647")
	seenPaths := make(map[string]struct{}, len(paths))
	uniquePaths := paths[:0]
	for _, path := range paths {
		if _, exists := seenPaths[path]; exists {
			continue
		}
		seenPaths[path] = struct{}{}
		uniquePaths = append(uniquePaths, path)
	}
	if requestedPath := strings.TrimSpace(os.Getenv("E2E_ACCESSIBILITY_PATH")); requestedPath != "" {
		filteredPaths := uniquePaths[:0]
		for _, path := range uniquePaths {
			if path == requestedPath {
				filteredPaths = append(filteredPaths, path)
			}
		}
		uniquePaths = filteredPaths
		if len(uniquePaths) == 0 {
			t.Fatalf("E2E_ACCESSIBILITY_PATH %q is not a registered test path", requestedPath)
		}
	}

	viewports := []struct {
		width  int
		height int
	}{
		{375, 812}, {1280, 800},
	}
	accessibilityPages := make(map[string]struct{})
	autoThemeColors := make(map[string]string, 2)
	operatorToken := readE2EOperatorToken(t)
	for _, viewport := range viewports {
		for _, theme := range []string{"dark", "light", "auto"} {
			for _, language := range []string{"en", "ar"} {
				systemSchemes := []string{""}
				if theme == "auto" {
					systemSchemes = []string{"light", "dark"}
				}
				for _, systemScheme := range systemSchemes {
					media := emulation.SetEmulatedMedia()
					if systemScheme != "" {
						media = media.WithFeatures([]*emulation.MediaFeature{{Name: "prefers-color-scheme", Value: systemScheme}})
					}
					if err := chromedp.Run(ctx,
						emulation.SetDeviceMetricsOverride(int64(viewport.width), int64(viewport.height), 1, false),
						media,
						network.SetCookie("theme", theme).WithURL(base),
					); err != nil {
						t.Fatalf("set viewport/theme %dx%d/%s with system scheme %s: %v", viewport.width, viewport.height, theme, systemScheme, err)
					}
					for _, path := range uniquePaths {
						if theme == "auto" && path != "/" && path != "/server/docs/swagger" && path != "/server/docs/graphql" {
							continue
						}
						pageURL := localizedPagePath(t, path, language)
						pageActions := []chromedp.Action{}
						if path == "/debug/components" || path == "/debug/error500" {
							pageActions = append(pageActions, network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}))
						}
						pageActions = append(pageActions,
							chromedp.Navigate(base+pageURL),
							chromedp.WaitReady("body", chromedp.ByQuery),
						)
						if path == "/debug/components" || path == "/debug/error500" {
							pageActions = append(pageActions, network.SetExtraHTTPHeaders(network.Headers{}))
						}
						pageActions = append(pageActions, chromedp.Evaluate(`new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }))
						if err := chromedp.Run(ctx, pageActions...); err != nil {
							t.Errorf("render %s at %dx%d, theme=%s, language=%s: %v", path, viewport.width, viewport.height, theme, language, err)
							continue
						}
						var layout browserLayoutResult
						if err := chromedp.Run(ctx, chromedp.Evaluate(browserLayoutCheck, &layout)); err != nil {
							t.Errorf("inspect %s at %dx%d, theme=%s, language=%s: %v", path, viewport.width, viewport.height, theme, language, err)
							continue
						}
						if failures := layout.failures(viewport.width); len(failures) > 0 {
							t.Errorf("%s at %dx%d, theme=%s, system=%s, language=%s: %s", path, viewport.width, viewport.height, theme, systemScheme, language, strings.Join(failures, "; "))
						}
						if path == "/" && viewport.width == 1280 && theme == "auto" && language == "en" {
							var background string
							if err := chromedp.Run(ctx, chromedp.Evaluate(`getComputedStyle(document.body).getPropertyValue('--color-bg').trim()`, &background)); err != nil {
								t.Errorf("read auto theme background under system %s: %v", systemScheme, err)
							} else {
								autoThemeColors[systemScheme] = background
							}
						}
						if viewport.width == 375 && theme == "dark" && language == "en" {
							if err := chromedp.Run(ctx, chromedp.Evaluate(`document.documentElement.style.fontSize = '200%'`, nil)); err != nil {
								t.Errorf("apply 200%% text zoom to %s: %v", path, err)
							} else {
								_ = chromedp.Run(ctx, chromedp.Evaluate(`window.__ignoreLayoutShift = true`, nil))
								var zoomed browserLayoutResult
								if err := chromedp.Run(ctx, chromedp.Evaluate(browserLayoutCheck, &zoomed)); err != nil {
									t.Errorf("inspect 200%% text zoom on %s: %v", path, err)
								} else if failures := zoomed.failures(viewport.width); len(failures) > 0 {
									t.Errorf("%s at 375px with 200%% text zoom: %s", path, strings.Join(failures, "; "))
								}
							}
							if err := chromedp.Run(ctx, chromedp.Evaluate(`document.documentElement.style.removeProperty('font-size')`, nil)); err != nil {
								t.Errorf("restore text zoom after inspecting %s: %v", path, err)
							}
							_ = chromedp.Run(ctx, chromedp.Evaluate(`window.__ignoreLayoutShift = false`, nil))
						}
						if viewport.width == 1280 && theme != "auto" {
							if _, seen := accessibilityPages[theme+"/"+language+path]; !seen {
								accessibilityPages[theme+"/"+language+path] = struct{}{}
								var violations []axeViolation
								if err := chromedp.Run(ctx, chromedp.Evaluate(`axe.run(document, {runOnly: {type: 'tag', values: ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']}}).then(result => result.violations.map(item => ({id: item.id, impact: item.impact, nodes: item.nodes.slice(0, 3).map(node => ({target: node.target, summary: node.failureSummary}))})))`, &violations, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) })); err != nil {
									t.Errorf("run axe-core on %s, theme=%s, language=%s: %v", path, theme, language, err)
								} else if len(violations) > 0 {
									t.Errorf("axe-core violations on %s, theme=%s, language=%s: %+v", path, theme, language, violations)
								}
							}
						}
					}
				}
			}
		}
	}
	requestedAccessibilityPath := strings.TrimSpace(os.Getenv("E2E_ACCESSIBILITY_PATH"))
	if (requestedAccessibilityPath == "" || requestedAccessibilityPath == "/") && (autoThemeColors["light"] == "" || autoThemeColors["dark"] == "" || autoThemeColors["light"] == autoThemeColors["dark"]) {
		t.Errorf("auto theme did not follow both system color schemes: %#v", autoThemeColors)
	}
	responsiveViewports := []struct {
		width  int
		height int
	}{
		{320, 640}, {375, 812}, {390, 844}, {639, 640}, {640, 640},
		{767, 640}, {768, 1024}, {820, 1180}, {1023, 640}, {1024, 768}, {1200, 800},
		{1279, 640}, {1280, 800}, {1440, 900}, {1920, 1080},
	}
	for _, theme := range []string{"dark", "light"} {
		for _, language := range []string{"en", "ar"} {
			for _, path := range uniquePaths {
				pageURL := localizedPagePath(t, path, language)
				pageActions := []chromedp.Action{
					emulation.SetDeviceMetricsOverride(375, 812, 1, false),
					emulation.SetEmulatedMedia(),
					network.SetCookie("theme", theme).WithURL(base),
				}
				if path == "/debug/components" || path == "/debug/error500" {
					pageActions = append(pageActions, network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}))
				}
				pageActions = append(pageActions, chromedp.Navigate(base+pageURL), chromedp.WaitReady("body", chromedp.ByQuery))
				if path == "/debug/components" || path == "/debug/error500" {
					pageActions = append(pageActions, network.SetExtraHTTPHeaders(network.Headers{}))
				}
				if err := chromedp.Run(ctx, pageActions...); err != nil {
					t.Errorf("render %s, theme=%s, language=%s: %v", path, theme, language, err)
					continue
				}
				for _, viewport := range responsiveViewports {
					if err := chromedp.Run(ctx,
						emulation.SetDeviceMetricsOverride(int64(viewport.width), int64(viewport.height), 1, false),
						chromedp.Evaluate(`new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
						chromedp.Evaluate(`window.__layoutShiftScore = 0; window.__layoutShiftSources = []; new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
					); err != nil {
						t.Errorf("set responsive viewport for %s at %dx%d, theme=%s, language=%s: %v", path, viewport.width, viewport.height, theme, language, err)
						continue
					}
					var layout browserLayoutResult
					if err := chromedp.Run(ctx, chromedp.Evaluate(browserLayoutCheck, &layout)); err != nil {
						t.Errorf("inspect %s at %dx%d, theme=%s, language=%s: %v", path, viewport.width, viewport.height, theme, language, err)
					} else if failures := layout.failures(viewport.width); len(failures) > 0 {
						t.Errorf("%s at %dx%d, theme=%s, language=%s: %s", path, viewport.width, viewport.height, theme, language, strings.Join(failures, "; "))
					}
					if theme == "dark" && language == "en" {
						assertPageKindResponsiveLayout(t, ctx, path, viewport.width)
					}
				}
			}
		}
	}
	assertBrowserComponentInteractionStates(t, ctx, base, operatorToken)
	assertBrowserGalleryPseudoStates(t, ctx, base, operatorToken)

	var drawer struct {
		Height float64 `json:"height"`
		Open   bool    `json:"open"`
		Links  int     `json:"links"`
		Nav    int     `json:"nav"`
	}
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(375, 812, 1, false),
		chromedp.Navigate(base+"/"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`(() => { document.querySelector('[data-js-nav-toggle-label]')?.click(); const panel = document.querySelector('[data-js-nav-panel]'); const nav = document.querySelector('#site-navigation'); return {height: panel?.getBoundingClientRect().height || 0, open: document.querySelector('#nav-toggle')?.checked || false, links: panel?.querySelectorAll('a[href]').length || 0, nav: nav?.querySelectorAll('a[href]').length || 0}; })()`, &drawer),
	); err != nil {
		t.Errorf("open and inspect mobile navigation drawer: %v", err)
	} else if !drawer.Open || drawer.Height < 812 || drawer.Links == 0 || drawer.Links != drawer.Nav {
		t.Errorf("mobile drawer geometry/navigation = %+v, want full height and all navigation links", drawer)
	}
	var stressListCounts []int
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(320, 640, 1, false),
		network.SetCookie("theme", "dark").WithURL(base),
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`(() => {
      const main = document.querySelector('main');
      const fixture = document.createElement('section');
      fixture.className = 'section-card stack';
      fixture.innerHTML = '<h2>Long-value and list stress cases</h2>';
      const onion = document.createElement('code'); onion.className = 'onion-address'; onion.textContent = 'a'.repeat(56) + '.onion'; fixture.append(onion);
      const token = document.createElement('code'); token.className = 'api-token copy-value'; token.textContent = 't'.repeat(64); fixture.append(token);
      const name = document.createElement('span'); name.className = 'long-string'; name.textContent = 'n'.repeat(64); fixture.append(name);
      for (const count of [0, 1, 25]) { const list = document.createElement('ul'); list.className = 'joke-list'; list.dataset.itemCount = String(count); for (let i = 0; i < count; i++) { const item = document.createElement('li'); item.textContent = 'Joke ' + (i + 1); list.append(item); } fixture.append(list); }
      main.append(fixture);
      return [...fixture.querySelectorAll('ul')].map((list) => list.children.length);
	    })()`, &stressListCounts),
	); err != nil {
		t.Errorf("render long-string and zero/one/25-item stress cases: %v", err)
	} else {
		if len(stressListCounts) != 3 || stressListCounts[0] != 0 || stressListCounts[1] != 1 || stressListCounts[2] != 25 {
			t.Errorf("stress list item counts = %v, want [0 1 25]", stressListCounts)
		}
		var stress browserLayoutResult
		if err := chromedp.Run(ctx, chromedp.Evaluate(browserLayoutCheck, &stress)); err != nil {
			t.Errorf("inspect long-string and list stress cases: %v", err)
		} else if failures := stress.failures(320); len(failures) > 0 {
			t.Errorf("long-string and list stress cases at 320px: %s", strings.Join(failures, "; "))
		}
	}
	browserErrorsMu.Lock()
	defer browserErrorsMu.Unlock()
	if len(browserErrors) > 0 {
		t.Errorf("browser reported console, JavaScript, or asset errors during layout matrix: %s", strings.Join(browserErrors, "; "))
	}
}

func TestBrowserPWAReplacesPreviousBuildWorkerAndCaches(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	if err := emulateInstalledPWA(ctx); err != nil {
		t.Fatalf("emulate an installed PWA before navigation: %v", err)
	}
	oldWorker := `const oldCache = 'jokes-cache-%2F-previous-build';
self.addEventListener('install', event => event.waitUntil(caches.open(oldCache).then(cache => cache.put(
  new Request(new URL('/server/about', self.location.origin)),
  new Response('<!doctype html><title>Previous build</title><h1>Previous build</h1>', {headers: {'Content-Type': 'text/html'}})
))));
self.addEventListener('activate', event => event.waitUntil(self.clients.claim()));
self.addEventListener('fetch', event => {
  if (event.request.method !== 'GET' || event.request.mode !== 'navigate') return;
  event.respondWith(fetch(event.request).catch(async () => {
    const cache = await caches.open(oldCache);
    return await cache.match(event.request) || new Response('<h1>Previous build</h1>', {status: 503});
  }));
});`
	oldWorkerServed := servePreviousBuildWorker(oldWorker)
	var replacementWaiting, previousCacheRemoved, currentBuildLoaded bool
	if err := chromedp.Run(ctx,
		network.Enable(),
		network.SetCacheDisabled(true),
		emulation.SetEmulatedMedia().WithMedia("screen").WithFeatures([]*emulation.MediaFeature{{Name: "display-mode", Value: "standalone"}}),
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
	); err != nil {
		t.Fatalf("install the previous-build worker: %v", err)
	}
	select {
	case <-oldWorkerServed:
	case <-time.After(10 * time.Second):
		t.Fatal("the browser did not request the previous-build worker")
	}
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`navigator.serviceWorker.ready.then(async registration => {
      await new Promise((resolve, reject) => {
        const deadline = Date.now() + 15000;
        const check = async () => {
          if (registration.waiting) return resolve(true);
          if (Date.now() >= deadline) return reject(new Error('new build worker did not wait'));
          setTimeout(check, 50);
        };
        check();
      });
      return registration.waiting !== null;
    })`, &replacementWaiting, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("wait for the current build worker to replace the old worker: %v", err)
	}
	if !replacementWaiting {
		t.Fatal("the current-build worker did not reach the waiting state")
	}
	if err := chromedp.Run(ctx, cdppage.Enable()); err != nil {
		t.Fatalf("enable page load events for the worker update: %v", err)
	}
	pageReloaded := make(chan struct{}, 1)
	chromedp.ListenTarget(ctx, func(event any) {
		if _, ok := event.(*cdppage.EventLoadEventFired); ok {
			select {
			case pageReloaded <- struct{}{}:
			default:
			}
		}
	})
	if err := chromedp.Run(ctx,
		chromedp.WaitVisible("#pwa-update-button", chromedp.ByQuery),
		chromedp.Click("#pwa-update-button", chromedp.ByQuery),
	); err != nil {
		t.Fatalf("accept the new worker and reload the current build: %v", err)
	}
	select {
	case <-pageReloaded:
	case <-time.After(10 * time.Second):
		t.Fatal("the browser did not reload after accepting the new worker")
	}
	var reloadState struct {
		Build         string   `json:"build"`
		PreviousBuild bool     `json:"previousBuild"`
		CacheNames    []string `json:"cacheNames"`
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(`caches.keys().then(cacheNames => ({build: document.body.dataset.build, previousBuild: document.body.innerText.includes('Previous build'), cacheNames}))`, &reloadState, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) })); err != nil {
		t.Fatalf("inspect the page and cache state after worker replacement: %v", err)
	}
	currentBuildLoaded = reloadState.Build != "" && !reloadState.PreviousBuild && strings.Contains(strings.Join(reloadState.CacheNames, " "), "jokes-cache-%2F-")
	previousCacheRemoved = !strings.Contains(strings.Join(reloadState.CacheNames, " "), "jokes-cache-%2F-previous-build")
	if !currentBuildLoaded || !previousCacheRemoved {
		t.Fatalf("the reload did not load current-build HTML and remove the previous-build cache: %+v", reloadState)
	}
}

func TestBrowserPWAOfflineNavigationAlwaysReturnsPage(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	var offlineVariantPresent bool
	if err := emulateInstalledPWA(ctx); err != nil {
		t.Fatalf("emulate an installed PWA before navigation: %v", err)
	}
	if err := chromedp.Run(ctx,
		network.Enable(),
		network.SetCacheDisabled(true),
		emulation.SetEmulatedMedia().WithMedia("screen").WithFeatures([]*emulation.MediaFeature{{Name: "display-mode", Value: "standalone"}}),
		network.SetCookie("theme", "dark").WithURL(base),
		network.SetCookie("lang", "en").WithURL(base),
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`document.querySelector('meta[name="offline-variant"]') !== null`, &offlineVariantPresent),
		chromedp.Evaluate(`navigator.serviceWorker.ready.then(() => new Promise((resolve, reject) => {
			const deadline = Date.now() + 5000;
			const check = () => {
				if (navigator.serviceWorker.controller) return resolve(true);
				if (Date.now() >= deadline) return reject(new Error('service worker did not control the public page'));
				setTimeout(check, 50);
			};
			check();
		}))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`navigator.serviceWorker.ready.then(() => new Promise((resolve, reject) => {
			const deadline = Date.now() + 5000;
			const check = async () => {
				try {
					for (const name of await caches.keys()) {
						if (!name.startsWith('jokes-cache-')) continue;
						const cache = await caches.open(name);
						if ((await cache.keys()).some(request => {
							const path = new URL(request.url).pathname;
							return path.includes('/__offline/') && path.endsWith('/server/about');
						})) return resolve(true);
					}
				} catch (_) {}
				if (Date.now() >= deadline) return reject(new Error('public navigation was not cached; caches=' + JSON.stringify(await caches.keys())));
				setTimeout(check, 50);
			};
			check();
		}))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("cache an eligible public page before going offline: %v", err)
	}
	if !offlineVariantPresent {
		t.Fatal("the public About page did not receive an offline cache variant")
	}
	stopServer()
	var cachedBody string
	if err := chromedp.Run(ctx,
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`document.body.innerText`, &cachedBody),
	); err != nil {
		t.Fatalf("load the cached public page offline: %v", err)
	}
	if !strings.Contains(cachedBody, "About") {
		t.Fatalf("offline cached page body does not contain the About page: %q", cachedBody)
	}
	var fallbackBody string
	var browserOnline bool
	var hasTimedRefresh bool
	if err := chromedp.Run(ctx,
		chromedp.Navigate(fmt.Sprintf("%s/server/terms?offline_probe=%d", base, time.Now().UnixNano())),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`document.body.innerText`, &fallbackBody),
		chromedp.Evaluate(`navigator.onLine`, &browserOnline),
		chromedp.Evaluate(`Boolean(document.querySelector('meta[http-equiv="refresh"]'))`, &hasTimedRefresh),
	); err != nil {
		t.Fatalf("load a synthesized offline page when no public copy exists: %v", err)
	}
	if hasTimedRefresh {
		t.Fatal("synthesized offline page must require a visitor-initiated retry")
	}
	if browserOnline && !strings.Contains(fallbackBody, "The site did not respond") {
		t.Fatalf("online failed navigation did not render the site-unavailable fallback: %q", fallbackBody)
	}
	if !browserOnline && !strings.Contains(fallbackBody, "You are offline") {
		t.Fatalf("offline navigation did not render the offline fallback: %q", fallbackBody)
	}
	if err := startServer(); err != nil {
		t.Fatalf("restart the E2E server for subsequent browser tests: %v", err)
	}
}

func TestBrowserPWARecoversWhenNetworkReturns(t *testing.T) {
	ctx := browserContext(t)
	base := browserBaseURL(t)
	if err := emulateInstalledPWA(ctx); err != nil {
		t.Fatalf("emulate an installed PWA before navigation: %v", err)
	}
	if err := chromedp.Run(ctx,
		network.Enable(),
		emulation.SetEmulatedMedia().WithMedia("screen").WithFeatures([]*emulation.MediaFeature{{Name: "display-mode", Value: "standalone"}}),
		chromedp.Navigate(base+"/server/about"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`navigator.serviceWorker.ready.then(() => new Promise((resolve, reject) => {
			const deadline = Date.now() + 5000;
			const check = () => {
				if (navigator.serviceWorker.controller) return resolve(true);
				if (Date.now() >= deadline) return reject(new Error('service worker did not control the public page'));
				setTimeout(check, 50);
			};
			check();
		}))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("open the installed app and wait for its worker: %v", err)
	}
	if err := chromedp.Run(ctx, network.OverrideNetworkState(true, 0, 0, 0)); err != nil {
		t.Fatalf("disconnect the browser network: %v", err)
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(`new Promise((resolve, reject) => {
		const deadline = Date.now() + 5000;
		const check = () => {
			const indicator = document.getElementById('offline-indicator');
			if (!navigator.onLine && indicator && !indicator.hidden) return resolve(true);
			if (Date.now() >= deadline) return reject(new Error('offline indicator did not appear'));
			setTimeout(check, 50);
		};
		check();
	})`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) })); err != nil {
		t.Fatalf("wait for the offline indicator: %v", err)
	}
	if err := chromedp.Run(ctx, chromedp.Sleep(10*time.Second)); err != nil {
		t.Fatalf("keep the app offline for ten seconds: %v", err)
	}
	if err := chromedp.Run(ctx, network.OverrideNetworkState(false, 0, 0, 0)); err != nil {
		t.Fatalf("restore the browser network: %v", err)
	}
	var recovered bool
	if err := chromedp.Run(ctx, chromedp.Evaluate(`new Promise((resolve, reject) => {
		const deadline = Date.now() + 10000;
		const check = async () => {
			const indicator = document.getElementById('offline-indicator');
			if (navigator.onLine && indicator?.hidden) {
				try {
					const response = await fetch('/api/v1/jokes/count', {cache: 'no-store'});
					return resolve(response.ok && response.headers.get('X-Build') === document.body.dataset.build);
				} catch (_) {}
			}
			if (Date.now() >= deadline) return reject(new Error('the page did not recover an online API response'));
			setTimeout(check, 50);
		};
		check();
	})`, &recovered, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) })); err != nil {
		t.Fatalf("wait for automatic online recovery: %v", err)
	}
	if !recovered {
		t.Fatal("the app recovered without a page reload, but its API response did not match the current build")
	}
}

func assertBrowserComponentInteractionStates(t *testing.T, ctx context.Context, base, operatorToken string) {
	t.Helper()
	interactionCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = interactionCtx
	var hoverPoint struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(1280, 800, 1, false),
		emulation.SetEmulatedMedia().WithMedia("screen").WithFeatures([]*emulation.MediaFeature{{Name: "hover", Value: "hover"}, {Name: "pointer", Value: "fine"}}),
		network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}),
		chromedp.Navigate(base+"/debug/components"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`document.querySelectorAll('input[type="checkbox"][id^="gallery-drawer-"]:checked').forEach((input) => { input.checked = false; });`, nil),
		network.SetExtraHTTPHeaders(network.Headers{}),
		chromedp.Evaluate(`(() => { document.documentElement.style.scrollBehavior = 'auto'; const button = document.querySelector('article[data-gallery-state="hover"] .btn'); button.scrollIntoView({block: 'center', behavior: 'instant'}); const rect = button.getBoundingClientRect(); return {x: rect.left + rect.width / 2, y: rect.top + rect.height / 2}; })()`, &hoverPoint),
		chromedp.MouseEvent(cdpinput.MouseMoved, hoverPoint.X, hoverPoint.Y, chromedp.ButtonNone),
		chromedp.Evaluate(`new Promise((resolve) => requestAnimationFrame(resolve))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
	); err != nil {
		t.Fatalf("prepare browser component interaction-state checks: %v", err)
	}
	var hovered, active, focusVisible bool
	var hoverHit string
	var pointerMedia string
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(fmt.Sprintf(`document.elementFromPoint(%f, %f)?.outerHTML.slice(0, 180) || ''`, hoverPoint.X, hoverPoint.Y), &hoverHit),
		chromedp.Evaluate(`JSON.stringify({hover: matchMedia('(hover: hover)').matches, pointer: matchMedia('(pointer: fine)').matches})`, &pointerMedia),
		cdpinput.DispatchMouseEvent(cdpinput.MousePressed, hoverPoint.X, hoverPoint.Y).WithButton(cdpinput.Left).WithButtons(1),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="hover"] .btn').matches(':hover')`, &hovered),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="hover"] .btn').matches(':active')`, &active),
		cdpinput.DispatchMouseEvent(cdpinput.MouseReleased, hoverPoint.X, hoverPoint.Y).WithButton(cdpinput.Left),
	); err != nil {
		t.Errorf("exercise browser button hover/active/focus states: %v", err)
	} else {
		if err := pressBrowserKey(ctx, "Tab", "Tab"); err != nil {
			t.Errorf("establish keyboard modality for focus-visible state: %v", err)
		} else if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => { const button = document.querySelector('article[data-gallery-state="focus"] .btn'); button.focus(); return button.matches(':focus-visible'); })()`, &focusVisible)); err != nil {
			t.Errorf("exercise browser button focus-visible state: %v", err)
		}
	}
	if !hovered || !active || !focusVisible {
		t.Errorf("browser button states hovered=%t active=%t focus-visible=%t hit=%q pointer=%s; want all true", hovered, active, focusVisible, hoverHit, pointerMedia)
	}

	var modalOpen, modalClosed bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="open"] [data-js-gallery-dialog-target]')?.click()`, nil),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="open"] dialog button')?.focus()`, nil),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="open"] dialog').open`, &modalOpen),
	); err != nil {
		t.Errorf("open native gallery dialog: %v", err)
	} else if !modalOpen {
		var diagnostic struct {
			Target       string `json:"target"`
			DialogExists bool   `json:"dialogExists"`
			Script       string `json:"script"`
			ReadyState   string `json:"readyState"`
			DOMClickOpen bool   `json:"domClickOpen"`
		}
		_ = chromedp.Run(ctx, chromedp.Evaluate(`(() => { const trigger = document.querySelector('article[data-gallery-state="open"] [data-js-gallery-dialog-target]'); const dialog = document.querySelector(trigger?.getAttribute('data-js-gallery-dialog-target') || 'x'); trigger?.click(); const domClickOpen = !!dialog?.open; dialog?.close(); return {target: trigger?.getAttribute('data-js-gallery-dialog-target') || '', dialogExists: !!dialog, script: [...document.scripts].map(script => script.src).find(src => src.includes('/static/js/app.js')) || '', readyState: document.readyState, domClickOpen}; })()`, &diagnostic))
		t.Errorf("open gallery state did not show its native dialog: %+v", diagnostic)
	} else if err := pressBrowserKey(ctx, "Escape", "Escape"); err != nil {
		t.Errorf("close open gallery dialog with Escape: %v", err)
	} else if err := chromedp.Run(ctx, chromedp.Evaluate(`!document.querySelector('article[data-gallery-state="open"] dialog').open`, &modalClosed)); err != nil || !modalClosed {
		t.Errorf("open gallery dialog did not close with Escape (closed=%t, err=%v)", modalClosed, err)
	}
	var popoverOpen, popoverClosed bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="popover-open"] button[popovertarget]')?.click()`, nil),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="popover-open"] [popover]').matches(':popover-open')`, &popoverOpen),
	); err != nil {
		t.Errorf("open native gallery popover: %v", err)
	} else if !popoverOpen {
		t.Error("popover gallery state did not open its native popover")
	} else if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="popover-open"] button[popovertargetaction="hide"]')?.click()`, nil),
		chromedp.Evaluate(`!document.querySelector('article[data-gallery-state="popover-open"] [popover]').matches(':popover-open')`, &popoverClosed),
	); err != nil || !popoverClosed {
		t.Errorf("native gallery popover did not close (closed=%t, err=%v)", popoverClosed, err)
	}

	var modalState struct {
		Open        bool     `json:"open"`
		Modal       bool     `json:"modal"`
		FocusInside bool     `json:"focusInside"`
		Focusables  []string `json:"focusables"`
	}
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="focus trapped"] [data-js-gallery-dialog-target]')?.click()`, nil),
		chromedp.Evaluate(`(() => { const dialog = document.querySelector('article[data-gallery-state="focus trapped"] dialog'); const focusables = [...dialog.querySelectorAll('button, a[href], input, select, textarea, [tabindex]:not([tabindex="-1"])')].filter((element) => !element.disabled && element.getClientRects().length).map((element) => element.tagName.toLowerCase() + ':' + element.textContent.trim()); return {open: dialog.open, modal: dialog.matches(':modal'), focusInside: dialog.contains(document.activeElement), focusables}; })()`, &modalState),
	); err != nil {
		t.Errorf("open native focus-trapped gallery dialog: %v", err)
	} else if !modalState.Open || !modalState.Modal || !modalState.FocusInside {
		t.Errorf("native modal state = %+v, want an open modal dialog containing focus", modalState)
	} else {
		var reverseFocusInside bool
		if err := chromedp.Run(ctx, chromedp.Evaluate(`document.querySelector('article[data-gallery-state="focus trapped"] dialog button')?.focus()`, nil)); err != nil {
			t.Errorf("focus the first native modal control: %v", err)
		} else if err := pressBrowserKey(ctx, "Shift+Tab", "Tab"); err != nil {
			t.Errorf("dispatch Shift+Tab inside native dialog: %v", err)
		} else if err := chromedp.Run(ctx, chromedp.Evaluate(`document.querySelector('article[data-gallery-state="focus trapped"] dialog').contains(document.activeElement)`, &reverseFocusInside)); err != nil || !reverseFocusInside {
			t.Errorf("Shift+Tab escaped the native modal focus trap (inside=%t, err=%v)", reverseFocusInside, err)
		}
		var focusRemainedInside bool
		var focusTrace []string
		for range 8 {
			if err := pressBrowserKey(ctx, "Tab", "Tab"); err != nil {
				t.Errorf("dispatch Tab inside native dialog: %v", err)
				break
			}
			var focusState struct {
				Inside  bool   `json:"inside"`
				Element string `json:"element"`
			}
			if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => { const dialog = document.querySelector('article[data-gallery-state="focus trapped"] dialog'); const active = document.activeElement; return {inside: dialog.contains(active), element: active.tagName.toLowerCase() + (active.id ? '#' + active.id : '')}; })()`, &focusState)); err != nil {
				t.Errorf("cycle focus inside native dialog: %v", err)
				break
			}
			focusRemainedInside = focusState.Inside
			focusTrace = append(focusTrace, focusState.Element)
			if !focusRemainedInside {
				break
			}
		}
		if !focusRemainedInside {
			t.Errorf("Tab escaped the native modal focus trap; focusables=%v focus sequence=%v", modalState.Focusables, focusTrace)
		}
		if err := pressBrowserKey(ctx, "Escape", "Escape"); err != nil {
			t.Errorf("close gallery modal with Escape: %v", err)
		}
	}
	var backdropClosed bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="backdrop"] [data-js-gallery-dialog-target]')?.click()`, nil),
		chromedp.Evaluate(`(() => { const dialog = document.querySelector('article[data-gallery-state="backdrop"] dialog'); dialog.dispatchEvent(new MouseEvent('click', {bubbles: true})); })()`, nil),
		chromedp.Evaluate(`!document.querySelector('article[data-gallery-state="backdrop"] dialog').open`, &backdropClosed),
	); err != nil {
		t.Errorf("close gallery modal through its backdrop: %v", err)
	} else if !backdropClosed {
		t.Error("backdrop click did not close the gallery modal")
	}
	var closeState bool
	if err := chromedp.Run(ctx,
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="closing"] [data-js-gallery-dialog-target]')?.click()`, nil),
		chromedp.Evaluate(`document.querySelector('article[data-gallery-state="closing"] dialog form[method="dialog"] button')?.click()`, nil),
		chromedp.Evaluate(`!document.querySelector('article[data-gallery-state="closing"] dialog').open`, &closeState),
	); err != nil {
		t.Errorf("close gallery modal through its native close form: %v", err)
	} else if !closeState {
		t.Error("native close form did not close the gallery modal")
	}
}

func assertBrowserGalleryPseudoStates(t *testing.T, ctx context.Context, base, operatorToken string) {
	t.Helper()
	interactionCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ctx = interactionCtx
	if err := chromedp.Run(ctx,
		emulation.SetDeviceMetricsOverride(1280, 800, 1, false),
		emulation.SetEmulatedMedia().WithMedia("screen").WithFeatures([]*emulation.MediaFeature{{Name: "hover", Value: "hover"}, {Name: "pointer", Value: "fine"}}),
		network.SetExtraHTTPHeaders(network.Headers{"Authorization": "Bearer " + operatorToken}),
		chromedp.Navigate(base+"/debug/components"),
		chromedp.WaitReady("body", chromedp.ByQuery),
		chromedp.Evaluate(`document.querySelectorAll('input[type="checkbox"][id^="gallery-drawer-"]:checked').forEach((input) => { input.checked = false; });`, nil),
		network.SetExtraHTTPHeaders(network.Headers{}),
	); err != nil {
		t.Fatalf("open component gallery for pseudo-state coverage: %v", err)
	}
	var targetCounts struct {
		Hover int `json:"hover"`
		Focus int `json:"focus"`
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => {
  const focusable = 'button:not(:disabled), input:not(:disabled):not([type=hidden]), select:not(:disabled), textarea:not(:disabled), a[href], [role=button]:not([aria-disabled=true])';
  const targets = (state) => [...document.querySelectorAll('article[data-gallery-state="' + state + '"]')]
    .flatMap((article) => [...article.querySelectorAll(focusable)].map((element) => ({article, element})))
    .filter(({element}) => !element.closest('dialog:not([open]), [hidden]'));
  window.__galleryHoverTargets = targets('hover').map(({element}, index) => {
    element.dataset.e2eHoverTarget = String(index);
    return index;
  });
  window.__galleryFocusTargets = targets('focus').map(({element}, index) => {
    element.dataset.e2eFocusTarget = String(index);
    return index;
  });
	  return {hover: window.__galleryHoverTargets.length, focus: window.__galleryFocusTargets.length};
})()`, &targetCounts)); err != nil {
		t.Fatalf("read gallery pseudo-state target counts: %v", err)
	}
	hoverCount, focusCount := targetCounts.Hover, targetCounts.Focus
	if hoverCount == 0 || focusCount == 0 {
		t.Fatalf("gallery pseudo-state targets hover=%d focus=%d; both are required", hoverCount, focusCount)
	}
	if hoverCount > 3 {
		hoverCount = 3
	}
	if focusCount > 3 {
		focusCount = 3
	}
	for index := 0; index < hoverCount; index++ {
		selector := fmt.Sprintf(`[data-e2e-hover-target="%d"]`, index)
		var point struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		if err := chromedp.Run(ctx, chromedp.Evaluate(fmt.Sprintf(`(() => {
  const element = document.querySelector(%q);
  document.documentElement.style.scrollBehavior = 'auto';
  element.scrollIntoView({block: 'center', inline: 'center', behavior: 'instant'});
  const rect = element.getBoundingClientRect();
  return {x: rect.left + rect.width / 2, y: rect.top + rect.height / 2};

})()`, selector), &point)); err != nil {
			t.Errorf("locate gallery hover target %d: %v", index, err)
			continue
		}
		var hovered, active bool
		if err := chromedp.Run(ctx,
			chromedp.MouseEvent(cdpinput.MouseMoved, point.X, point.Y, chromedp.ButtonNone),
			chromedp.Evaluate(`new Promise((resolve) => requestAnimationFrame(resolve))`, nil, func(params *runtime.EvaluateParams) *runtime.EvaluateParams { return params.WithAwaitPromise(true) }),
			cdpinput.DispatchMouseEvent(cdpinput.MousePressed, point.X, point.Y).WithButton(cdpinput.Left).WithButtons(1),
			chromedp.Evaluate(fmt.Sprintf(`document.querySelector(%q).matches(':hover')`, selector), &hovered),
			chromedp.Evaluate(fmt.Sprintf(`document.querySelector(%q).matches(':active')`, selector), &active),
			cdpinput.DispatchMouseEvent(cdpinput.MouseReleased, point.X, point.Y).WithButton(cdpinput.Left),
		); err != nil {
			t.Errorf("exercise gallery hover/active target %d: %v", index, err)
		} else if !hovered || !active {
			t.Errorf("gallery hover target %d states hovered=%t active=%t", index, hovered, active)
		}
	}
	if err := pressBrowserKey(ctx, "Tab", "Tab"); err != nil {
		t.Fatalf("establish keyboard modality for gallery focus-visible coverage: %v", err)
	}
	for index := 0; index < focusCount; index++ {
		var focusVisible bool
		selector := fmt.Sprintf(`[data-e2e-focus-target="%d"]`, index)
		if err := chromedp.Run(ctx, chromedp.Evaluate(fmt.Sprintf(`(() => {
  const element = document.querySelector(%q);
  document.documentElement.style.scrollBehavior = 'auto';
  element.scrollIntoView({block: 'center', inline: 'center', behavior: 'instant'});
  element.focus();
  return element.matches(':focus-visible');

})()`, selector), &focusVisible)); err != nil {
			t.Errorf("exercise gallery focus target %d: %v", index, err)
		} else if !focusVisible {
			t.Errorf("gallery focus target %d did not match :focus-visible", index)
		}
	}
}

func pressBrowserKey(ctx context.Context, key, code string) error {
	_ = code
	switch key {
	case "Escape":
		return chromedp.Run(ctx, chromedp.KeyEvent("\x1b"))
	case "Tab":
		return chromedp.Run(ctx, chromedp.KeyEvent("\t"))
	case "Shift+Tab":
		return chromedp.Run(ctx, chromedp.KeyEvent("\t", chromedp.KeyModifiers(cdpinput.ModifierShift)))
	default:
		return fmt.Errorf("unsupported browser key %q", key)
	}
}

func assertPageKindResponsiveLayout(t *testing.T, ctx context.Context, pagePath string, width int) {
	t.Helper()
	routePath, _, _ := strings.Cut(pagePath, "?")
	isListPage := routePath == "/browse" || routePath == "/search" || routePath == "/categories" || strings.HasPrefix(routePath, "/categories/")
	if isListPage {
		var grid struct {
			Exists  bool `json:"exists"`
			Columns int  `json:"columns"`
		}
		if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => {
  const list = document.querySelector('main .result-list--grid');
  if (!list) return {exists: false, columns: 0};
  return {exists: true, columns: getComputedStyle(list).gridTemplateColumns.split(/\s+/).filter(Boolean).length};
})()`, &grid)); err != nil {
			t.Errorf("inspect list grid on %s at %dpx: %v", pagePath, width, err)
			return
		}
		wantColumns := 1
		if width >= 1280 {
			wantColumns = 4
		} else if width >= 1024 {
			wantColumns = 3
		} else if width >= 768 {
			wantColumns = 2
		}
		if !grid.Exists || grid.Columns != wantColumns {
			t.Errorf("list grid on %s at %dpx exists=%t columns=%d, want %d", pagePath, width, grid.Exists, grid.Columns, wantColumns)
		}
		if routePath != "/categories" {
			var filters struct {
				Exists          bool `json:"exists"`
				DetailsOpen     bool `json:"detailsOpen"`
				SummaryVisible  bool `json:"summaryVisible"`
				CategoryVisible bool `json:"categoryVisible"`
			}
			if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => {
  const details = document.querySelector('.filter-bar-toggle');
  const summary = details?.querySelector('summary');
  const category = details?.querySelector('#joke-category');
  return {exists: Boolean(details && summary && category), detailsOpen: Boolean(details?.open), summaryVisible: Boolean(summary && summary.getClientRects().length), categoryVisible: Boolean(category && category.getClientRects().length)};
})()`, &filters)); err != nil {
				t.Errorf("inspect filter disclosure on %s at %dpx: %v", pagePath, width, err)
			} else if !filters.Exists || width < 768 && (filters.DetailsOpen || !filters.SummaryVisible || filters.CategoryVisible) || width >= 768 && (filters.SummaryVisible || !filters.CategoryVisible) {
				t.Errorf("filter disclosure on %s at %dpx = %+v, want collapsed summary below md and visible category control from md", pagePath, width, filters)
			}
		}
	}
	if !strings.HasPrefix(routePath, "/jokes/") || routePath == "/jokes/2147483647" {
		return
	}
	var detail struct {
		Exists     bool    `json:"exists"`
		Beside     bool    `json:"beside"`
		AsideBelow bool    `json:"asideBelow"`
		MainBottom float64 `json:"mainBottom"`
		AsideTop   float64 `json:"asideTop"`
	}
	if err := chromedp.Run(ctx, chromedp.Evaluate(`(() => {
  const grid = document.querySelector('main .page-grid--aside');
  const main = grid?.querySelector('.page-grid-main');
  const aside = grid?.querySelector('.page-grid-aside');
  if (!main || !aside) return {exists: false, beside: false, asideBelow: false, mainBottom: 0, asideTop: 0};
  const mainRect = main.getBoundingClientRect();
  const asideRect = aside.getBoundingClientRect();
  const horizontallyAdjacent = mainRect.right <= asideRect.left + 2 || asideRect.right <= mainRect.left + 2;
  const verticallyOverlapping = mainRect.bottom > asideRect.top && asideRect.bottom > mainRect.top;
  return {exists: true, beside: horizontallyAdjacent && verticallyOverlapping, asideBelow: asideRect.top >= mainRect.bottom - 2, mainBottom: mainRect.bottom, asideTop: asideRect.top};
})()`, &detail)); err != nil {
		t.Errorf("inspect detail layout on %s at %dpx: %v", pagePath, width, err)
		return
	}
	if !detail.Exists {
		t.Errorf("detail page %s has no main/aside layout at %dpx", pagePath, width)
		return
	}
	if width >= 1024 && !detail.Beside {
		t.Errorf("detail page %s at %dpx does not place its aside beside main (main bottom %.1f, aside top %.1f)", pagePath, width, detail.MainBottom, detail.AsideTop)
	}
	if width < 1024 && !detail.AsideBelow {
		t.Errorf("detail page %s at %dpx does not place its aside below main (main bottom %.1f, aside top %.1f)", pagePath, width, detail.MainBottom, detail.AsideTop)
	}
}

type browserLayoutResult struct {
	ViewportWidth  float64  `json:"viewportWidth"`
	ScrollWidth    float64  `json:"scrollWidth"`
	RootMetrics    []string `json:"rootMetrics"`
	OverflowNodes  []string `json:"overflowNodes"`
	FarNodes       []string `json:"farNodes"`
	Bounds         []string `json:"bounds"`
	Controls       []string `json:"controls"`
	Selects        []string `json:"selects"`
	Targets        []string `json:"targets"`
	ComponentSizes []string `json:"componentSizes"`
	CustomParts    []string `json:"customParts"`
	ToggleGeometry []string `json:"toggleGeometry"`
	Overlaps       []string `json:"overlaps"`
	BannerOverlaps []string `json:"bannerOverlaps"`
	CardGaps       []string `json:"cardGaps"`
	Headings       int      `json:"headings"`
	TextIssues     []string `json:"textIssues"`
	LayoutShift    float64  `json:"layoutShift"`
	LayoutSources  []string `json:"layoutSources"`
}

func (result browserLayoutResult) failures(width int) []string {
	var failures []string
	if result.ScrollWidth > result.ViewportWidth {
		failure := fmt.Sprintf("document overflow %g > %g", result.ScrollWidth, result.ViewportWidth)
		if len(result.RootMetrics) > 0 {
			failure += " (root widths: " + strings.Join(result.RootMetrics, ", ") + ")"
		}
		if len(result.OverflowNodes) > 0 {
			failure += " (overflowing descendants: " + strings.Join(result.OverflowNodes, ", ") + ")"
		}
		if len(result.FarNodes) > 0 {
			failure += " (far descendants: " + strings.Join(result.FarNodes, ", ") + ")"
		}
		failures = append(failures, failure)
	}
	if len(result.Bounds) > 0 {
		failures = append(failures, "elements outside viewport: "+strings.Join(result.Bounds, ", "))
	}
	if len(result.Controls) > 0 {
		failures = append(failures, "unlabeled controls: "+strings.Join(result.Controls, ", "))
	}
	if len(result.Selects) > 0 {
		failures = append(failures, "empty selects: "+strings.Join(result.Selects, ", "))
	}
	if len(result.Targets) > 0 {
		failures = append(failures, "undersized targets: "+strings.Join(result.Targets, ", "))
	}
	if len(result.ComponentSizes) > 0 {
		failures = append(failures, "component size tokens do not match declared heights: "+strings.Join(result.ComponentSizes, ", "))
	}
	if len(result.CustomParts) > 0 {
		failures = append(failures, "collapsed custom controls: "+strings.Join(result.CustomParts, ", "))
	}
	if len(result.ToggleGeometry) > 0 {
		failures = append(failures, "toggle track/thumb geometry: "+strings.Join(result.ToggleGeometry, ", "))
	}
	if len(result.Overlaps) > 0 {
		failures = append(failures, "overlapping content: "+strings.Join(result.Overlaps, ", "))
	}
	if len(result.BannerOverlaps) > 0 {
		failures = append(failures, "overlapping banners: "+strings.Join(result.BannerOverlaps, ", "))
	}
	if len(result.CardGaps) > 0 {
		failures = append(failures, "insufficient card gaps: "+strings.Join(result.CardGaps, ", "))
	}
	if result.Headings != 1 {
		failures = append(failures, fmt.Sprintf("found %d h1 headings, want exactly one", result.Headings))
	}
	if len(result.TextIssues) > 0 {
		failures = append(failures, "invalid visible text: "+strings.Join(result.TextIssues, ", "))
	}
	if result.LayoutShift >= 0.1 {
		failures = append(failures, fmt.Sprintf("layout shift %0.3f is not below 0.1 (sources: %s)", result.LayoutShift, strings.Join(result.LayoutSources, ", ")))
	}
	if width < 768 && len(result.Targets) > 0 {
		failures = append(failures, "mobile interactive targets must be at least 44x44px")
	}
	return failures
}

type axeViolation struct {
	ID     string      `json:"id"`
	Impact string      `json:"impact"`
	Nodes  []axeResult `json:"nodes"`
}

type axeResult struct {
	Target  []string `json:"target"`
	Summary string   `json:"summary"`
}

const browserLayoutCheck = `(() => {
  const visible = (element) => {
    if (!element) return false;
    if (element.closest('[hidden], [aria-hidden="true"], dialog:not([open])')) return false;
    if (element.closest('details:not([open])') && !element.closest('summary')) return false;
    if (element.matches('.skip-link') && !element.matches(':focus-visible')) return false;
    const style = getComputedStyle(element);
    return style.display !== 'none' && style.visibility !== 'hidden' && Number(style.opacity) !== 0 && element.getClientRects().length > 0;
  };
  const name = (element) => element.tagName.toLowerCase() + (element.id ? '#' + element.id : '') + (element.classList.length ? '.' + [...element.classList].join('.') : '');
  const bounds = [];
  for (const element of document.body.querySelectorAll('*')) {
    if (!visible(element)) continue;
    const drawer = element.closest('[data-js-nav-panel]');
    if (drawer && !document.querySelector('#nav-toggle')?.checked) continue;
    const scroller = element.closest('.table-wrapper, .code-block, .code-block-pre, .CodeMirror, .CodeMirror-scroll, .cm-editor, .cm-scroller');
    if (scroller && element !== scroller) continue;
    const hitArea = element.matches('input[type=checkbox], input[type=radio]') && element.labels?.length ? element.labels[0] : element;
    const rect = hitArea.getBoundingClientRect();
    if (rect.width && rect.height && (rect.left < -1 || rect.right > innerWidth + 1)) {
      let detail = '';
      if (element.matches('.graphiql-toggle-editor-tools')) {
        const parent = element.parentElement.getBoundingClientRect();
        const style = getComputedStyle(element);
        detail = ':parent=' + [parent.left, parent.right, parent.width].map(Math.round).join('/') + ',margin=' + style.marginInlineStart + '/' + style.marginInlineEnd + ',flex=' + style.flex;
      }
      bounds.push(name(element) + '@' + [rect.left, rect.top, rect.width, rect.height].map(Math.round).join(',') + detail);
    }
    if (bounds.length >= 8) break;
  }
  const controls = [];
  const selects = [];
  const targets = [];
  const componentSizes = [];
  for (const element of document.querySelectorAll('input:not([type=hidden]), select, textarea, button, a[href], [role=button], [role=link], [role=switch], [role=radio], [role=tab]')) {
    if (!visible(element)) continue;
    const label = element.getAttribute('aria-label') || element.getAttribute('aria-labelledby') || element.title || element.labels?.length || element.textContent?.trim() || element.value;
    if (!label) controls.push(name(element));
    if (element.tagName === 'SELECT' && element.options.length === 0) selects.push(name(element));
    const hitArea = element.matches('input[type=checkbox], input[type=radio]') && element.labels?.length ? element.labels[0] : element;
    const rect = hitArea.getBoundingClientRect();
    const small = element.matches('.btn-sm, .input-sm');
    const minimum = innerWidth < 768 ? 44 : (small ? 24 : 44);
    if (rect.width < minimum || rect.height < minimum) targets.push(name(element) + ':' + Math.round(rect.width) + 'x' + Math.round(rect.height));
  }
  for (const element of document.querySelectorAll('.btn-sm, .btn-lg, .btn-xl, .input-sm, .input-lg')) {
    if (!visible(element)) continue;
    const size = element.classList.contains('btn-xl') ? 'xl' : element.classList.contains('btn-lg') || element.classList.contains('input-lg') ? 'lg' : 'sm';
    const rootScale = Number.parseFloat(getComputedStyle(document.documentElement).fontSize) / 16;
    const expected = (size === 'sm' ? (innerWidth < 768 ? 44 : 32) : size === 'lg' ? 52 : 60) * rootScale;
    const actual = Number.parseFloat(getComputedStyle(element).minBlockSize);
    if (Math.abs(actual - expected) > 1) componentSizes.push(name(element) + ':' + actual + 'px, want ' + expected + 'px');
  }
  for (const element of document.querySelectorAll('.toggle-sm .toggle-track, .toggle-lg .toggle-track, .badge-sm, .badge-lg')) {
    if (!visible(element)) continue;
    const size = element.closest('.toggle-sm') || element.classList.contains('badge-sm') ? 'sm' : 'lg';
    const expected = (size === 'sm' ? 32 : 52) * (Number.parseFloat(getComputedStyle(document.documentElement).fontSize) / 16);
    const style = getComputedStyle(element);
    const actual = Number.parseFloat(element.matches('.toggle-track') ? style.blockSize : style.minBlockSize);
    if (Math.abs(actual - expected) > 1) componentSizes.push(name(element) + ':' + actual + 'px, want ' + expected + 'px');
  }
  for (const element of document.querySelectorAll('.tile-sm, .tile-lg, .tile-xl')) {
    if (!visible(element)) continue;
    const size = element.classList.contains('tile-sm') ? 'sm' : element.classList.contains('tile-lg') ? 'lg' : 'xl';
    const expected = (size === 'sm' ? 8 : size === 'lg' ? 24 : 32) * (Number.parseFloat(getComputedStyle(document.documentElement).fontSize) / 16);
    const actual = Number.parseFloat(getComputedStyle(element).paddingBlockStart);
    if (Math.abs(actual - expected) > 1) componentSizes.push(name(element) + ' padding:' + actual + 'px, want ' + expected + 'px');
  }
  for (const element of document.querySelectorAll('.icon-sm, .icon-lg, .icon-xl')) {
    if (!visible(element)) continue;
    const size = (element.classList.contains('icon-sm') ? 16 : element.classList.contains('icon-lg') ? 24 : 32) * (Number.parseFloat(getComputedStyle(document.documentElement).fontSize) / 16);
    const rect = element.getBoundingClientRect();
    if (Math.abs(rect.width - size) > 1 || Math.abs(rect.height - size) > 1) componentSizes.push(name(element) + ':' + rect.width + 'x' + rect.height + 'px, want ' + size + 'px');
  }
  const customParts = [];
  for (const element of document.querySelectorAll('.toggle-track, .tile, .segmented-option, [role=switch], [role=radio], [role=tab]')) {
    if (!visible(element)) continue;
    const rect = element.getBoundingClientRect();
    const container = element.matches('.tile, [role=switch], [role=radio], [role=tab]') ? element : element.closest('.toggle, .segmented-control, [role=group]') || element.parentElement;
    const outer = container?.getBoundingClientRect();
    if (!rect.width || !rect.height || outer && (rect.left < outer.left - 1 || rect.right > outer.right + 1 || rect.top < outer.top - 1 || rect.bottom > outer.bottom + 1)) customParts.push(name(element));
  }
  const toggleGeometry = [];
  for (const track of document.querySelectorAll('.toggle-track')) {
    if (!visible(track)) continue;
    const trackRect = track.getBoundingClientRect();
    const thumbRect = track.querySelector('.toggle-thumb')?.getBoundingClientRect();
    if (trackRect.width < 40 || trackRect.height < 24) toggleGeometry.push(name(track) + ':' + Math.round(trackRect.width) + 'x' + Math.round(trackRect.height) + 'px, want at least 40x24');
    if (!thumbRect || thumbRect.left < trackRect.left - 1 || thumbRect.right > trackRect.right + 1 || thumbRect.top < trackRect.top - 1 || thumbRect.bottom > trackRect.bottom + 1) toggleGeometry.push(name(track) + ' thumb outside track');
  }
  const textElements = [...document.querySelectorAll('h1,h2,h3,p,li,dt,dd,th,td,label,button,a[href]')].filter((element) => visible(element) && !element.closest('.banner-dock') && element.textContent.trim());
  const textBounds = textElements.map((element) => ({element, rect: element.getBoundingClientRect()})).sort((a, b) => a.rect.top - b.rect.top);
  const overlaps = [];
  const activeTextBounds = [];
  for (const current of textBounds) {
    for (let i = activeTextBounds.length - 1; i >= 0; i--) {
      if (activeTextBounds[i].rect.bottom <= current.rect.top + 1) activeTextBounds.splice(i, 1);
    }
    const b = current.element, br = current.rect;
    for (const candidate of activeTextBounds) {
      const a = candidate.element, ar = candidate.rect;
      if (a.closest('#graphiql') && b.closest('#graphiql')) continue;
      if (a.contains(b) || b.contains(a)) continue;
      if (ar.left < br.right - 1 && ar.right > br.left + 1 && ar.bottom > br.top + 1) overlaps.push(name(a) + '@' + [ar.left, ar.top, ar.width, ar.height].map(Math.round).join(',') + '/' + name(b) + '@' + [br.left, br.top, br.width, br.height].map(Math.round).join(','));
      if (overlaps.length >= 8) break;
    }
    if (overlaps.length >= 8) break;
    activeTextBounds.push(current);
  }
  const graphiqlAdd = document.querySelector('#graphiql .graphiql-tab-add');
  if (graphiqlAdd && visible(graphiqlAdd)) for (const tab of document.querySelectorAll('#graphiql .graphiql-tab-button')) {
    const a = tab.getBoundingClientRect(), b = graphiqlAdd.getBoundingClientRect();
    if (a.left < b.right - 1 && a.right > b.left + 1 && a.top < b.bottom - 1 && a.bottom > b.top + 1) overlaps.push(name(tab) + '@' + [a.left, a.top, a.width, a.height].map(Math.round).join(',') + '/' + name(graphiqlAdd) + '@' + [b.left, b.top, b.width, b.height].map(Math.round).join(','));
  }
  const bannerOverlaps = [];
  const bannerItems = [...(document.querySelector('.banner-dock')?.children || [])].filter(visible);
  for (let i = 0; i < bannerItems.length; i++) for (let j = i + 1; j < bannerItems.length; j++) {
    const a = bannerItems[i].getBoundingClientRect(), b = bannerItems[j].getBoundingClientRect();
    if (a.left < b.right - 1 && a.right > b.left + 1 && a.top < b.bottom - 1 && a.bottom > b.top + 1) bannerOverlaps.push(name(bannerItems[i]) + '/' + name(bannerItems[j]));
  }
  const cardGaps = [];
  const cards = [...document.querySelectorAll('.section-card')].filter(visible);
  for (let i = 0; i < cards.length; i++) for (let j = i + 1; j < cards.length; j++) {
    const a = cards[i].getBoundingClientRect(), b = cards[j].getBoundingClientRect();
    const vertical = Math.max(b.top - a.bottom, a.top - b.bottom);
    const horizontalOverlap = a.left < b.right && a.right > b.left;
    const horizontalGap = Math.max(b.left - a.right, a.left - b.right);
    if (horizontalOverlap && vertical >= 0 && vertical < 23.5 || !horizontalOverlap && horizontalGap >= 0 && horizontalGap < 23.5 && Math.max(a.top, b.top) < Math.min(a.bottom, b.bottom)) cardGaps.push(name(cards[i]) + '/' + name(cards[j]));
    if (cardGaps.length >= 8) break;
  }
  for (const actions of document.querySelectorAll('.form-actions')) {
    const next = actions.nextElementSibling;
    if (!next || !visible(next)) continue;
    const gap = next.getBoundingClientRect().top - actions.getBoundingClientRect().bottom;
    if (gap >= 0 && gap < 23.5) cardGaps.push(name(actions) + '/' + name(next));
  }
  const textIssues = [];
  const walker = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  const rawKey = /^[a-z0-9_]+(?:\.[a-z0-9_]+)+$/;
  const badValue = /\b(?:undefined|null|NaN)\b|\[object Object\]|\{\{|\}\}|\bTODO\b/i;
  while (walker.nextNode()) {
    const node = walker.currentNode, text = node.textContent.trim();
    if (!text || node.parentElement.closest('script,style,pre,code,[hidden]')) continue;
    if (rawKey.test(text) || badValue.test(text)) textIssues.push(text.slice(0, 48));
    if (textIssues.length >= 8) break;
  }
  const h1 = document.querySelectorAll('h1').length;
  const pageTitle = document.querySelector('h1')?.textContent.trim();
  const repeatedTitleHeading = pageTitle && [...document.querySelectorAll('h2,h3,h4,h5,h6')].find((heading) => heading.textContent.trim() === pageTitle);
  if (repeatedTitleHeading) textIssues.push('page title repeated as a lower-level heading: ' + repeatedTitleHeading.tagName.toLowerCase() + (repeatedTitleHeading.id ? '#' + repeatedTitleHeading.id : '') + ' "' + pageTitle + '"');
		const layoutShift = window.__ignoreLayoutShift ? 0 : Number(window.__layoutShiftScore ?? performance.getEntriesByType('layout-shift').filter((entry) => !entry.hadRecentInput).reduce((sum, entry) => sum + entry.value, 0));
  const rootMetrics = [document.documentElement, document.body, ...document.body.children].map((element) => {
    const rect = element.getBoundingClientRect();
    return name(element) + ':' + [rect.left, rect.width, rect.right, element.scrollWidth].map(Math.round).join('/');
  });
  const overflowNodes = [...document.querySelectorAll('main *')].filter((element) => visible(element) && element.scrollWidth > element.clientWidth + 1).sort((a, b) => b.scrollWidth - a.scrollWidth).slice(0, 20).map((element) => { const rect = element.getBoundingClientRect(); return name(element) + ':' + [element.clientWidth, element.scrollWidth, rect.left, rect.right].map(Math.round).join('/'); });
  const farNodes = [...document.body.querySelectorAll('*')].map((element) => ({element, rect: element.getBoundingClientRect()})).filter(({rect}) => rect.right > innerWidth + 50 || rect.left < -50).sort((a, b) => Math.max(b.rect.right - innerWidth, -b.rect.left) - Math.max(a.rect.right - innerWidth, -a.rect.left)).slice(0, 8).map(({element, rect}) => name(element) + ':' + [rect.left, rect.right, rect.width].map(Math.round).join('/'));
  return {viewportWidth: innerWidth, scrollWidth: document.documentElement.scrollWidth, rootMetrics, overflowNodes, farNodes, bounds, controls, selects, targets, componentSizes, customParts, toggleGeometry, overlaps, bannerOverlaps, cardGaps, headings: h1, textIssues, layoutShift, layoutSources: window.__layoutShiftSources || []};
})()`

func localizedPagePath(t *testing.T, path, language string) string {
	t.Helper()
	parsed, err := url.Parse(path)
	if err != nil {
		t.Fatalf("parse E2E page path %q: %v", path, err)
	}
	query := parsed.Query()
	query.Set("lang", language)
	parsed.RawQuery = query.Encode()
	return parsed.RequestURI()
}
