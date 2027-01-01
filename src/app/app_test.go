package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/apimgr/jokes/src/auditlog"
	"github.com/apimgr/jokes/src/backup"
	"github.com/apimgr/jokes/src/blocklist"
	"github.com/apimgr/jokes/src/common/display"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/metrics"
	paths "github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	"github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	routes "github.com/apimgr/jokes/src/server/route"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/apimgr/jokes/src/token"
	updateclient "github.com/apimgr/jokes/src/update"
	"github.com/apimgr/jokes/src/vulndb"
	"github.com/go-chi/chi/v5"
)

func TestHealthDegradedReasonsFollowConfiguredCredentialState(t *testing.T) {
	validToken := "adm_" + strings.Repeat("a", 32)
	tests := []struct {
		name string
		cfg  *config.ServerConfig
		want []string
	}{
		{name: "invalid operator token", cfg: &config.ServerConfig{Server: config.ServerSettings{Token: "malformed"}}, want: []string{"server_token_invalid"}},
		{name: "unreadable secrets", cfg: &config.ServerConfig{SecretsUnreadable: true}, want: []string{"secrets_unreadable"}},
		{name: "valid operator token", cfg: &config.ServerConfig{Server: config.ServerSettings{Token: validToken}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := healthDegradedReasonsFor(test.cfg); !slices.Equal(got, test.want) {
				t.Fatalf("healthDegradedReasonsFor() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestApplyDataHealthRefreshesDatasetFreshness(t *testing.T) {
	previous := server.HealthSnapshot().Checks
	previousChecks := make(map[string]string, len(previous.Datasets))
	for key, status := range previous.Datasets {
		previousChecks[key] = status
	}
	previousOrder := append([]string(nil), previous.DatasetOrder...)
	t.Cleanup(func() { server.SetHealthDatasetsOrdered(previousChecks, previousOrder) })

	root := t.TempDir()
	cveDir := filepath.Join(root, "cve")
	if err := os.MkdirAll(cveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cveDir, "nvd.json"), []byte(`[{"id":"CVE-2026-0001"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(cveDir, ".last_updated")
	writeMarker := func(age time.Duration) {
		t.Helper()
		value := time.Now().UTC().Add(-age).Format(time.RFC3339)
		if err := os.WriteFile(marker, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manager := vulndb.New(vulndb.VulnerabilityDBConfig{}, root)
	writeMarker(71 * time.Hour)
	applyDataHealth(nil, manager)
	if got := healthDatasetStatus("cve_nvd"); got != "ok" {
		t.Fatalf("fresh dataset status = %q, want ok", got)
	}

	writeMarker(73 * time.Hour)
	applyDataHealth(nil, manager)
	if got := healthDatasetStatus("cve_nvd"); got != "degraded" {
		t.Fatalf("stale dataset status after refresh = %q, want degraded", got)
	}
}

func healthDatasetStatus(key string) string {
	return server.HealthSnapshot().Checks.Datasets[key]
}

type appTestRouter struct {
	*chi.Mux
}

type appTestRoute struct {
	Method string
	Path   string
}

func newAppTestRouter() *appTestRouter {
	return &appTestRouter{Mux: chi.NewRouter()}
}

func (router *appTestRouter) GET(path string, handler any) {
	router.add(http.MethodGet, path, handler)
}

func (router *appTestRouter) POST(path string, handler any) {
	router.add(http.MethodPost, path, handler)
}

func (router *appTestRouter) add(method, path string, handler any) {
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, ":") {
			path = strings.Replace(path, segment, "{"+strings.TrimPrefix(segment, ":")+"}", 1)
		}
	}
	var httpHandler http.Handler
	switch typed := handler.(type) {
	case func(*server.RequestContext):
		httpHandler = server.ContextHandler(typed)
	case func(http.ResponseWriter, *http.Request):
		httpHandler = http.HandlerFunc(typed)
	case http.Handler:
		httpHandler = typed
	default:
		panic("unsupported app test handler type")
	}
	router.Method(method, path, httpHandler)
}

func appTestRoutes(router chi.Router) []appTestRoute {
	var routes []appTestRoute
	_ = chi.Walk(router, func(method, path string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes = append(routes, appTestRoute{Method: method, Path: path})
		return nil
	})
	return routes
}

func appTestRecovery(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if recover() != nil {
				writer.WriteHeader(http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(writer, request)
	})
}

func loadMainFixture(t *testing.T) {
	t.Helper()
	fixture := `{"jokes":[{"id":1,"joke":"A fixture joke.","categories":["test"]}],"categories":["test"]}`
	path := filepath.Join(t.TempDir(), "jokes.json")
	if err := os.WriteFile(path, []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := models.LoadJokes(path); err != nil {
		t.Fatal(err)
	}
	models.SetPublicIDs(map[int]string{1: "00000000-0000-4000-8000-000000000001"})
}

func TestPrivilegedListenerPreparationAndOverrides(t *testing.T) {
	runtimePaths := runtimeDirectories()
	if len(runtimePaths) < 7 {
		t.Fatalf("runtimeDirectories() = %v, want config, data, cache, log, database, SSL, and security paths", runtimePaths)
	}
	for _, path := range runtimePaths {
		if path == "." {
			t.Fatal("runtimeDirectories() included the current working directory")
		}
	}
	containsPath := func(want string) bool {
		for _, path := range runtimePaths {
			if filepath.Clean(path) == filepath.Clean(want) {
				return true
			}
		}
		return false
	}
	if !containsPath(filepath.Join(paths.GetDataDir(), "assets")) {
		t.Fatal("runtimeDirectories() omitted the private data assets directory")
	}
	if pidFile := paths.GetPIDFilePath(); pidFile != "" && !containsPath(filepath.Dir(pidFile)) {
		t.Fatal("runtimeDirectories() omitted the per-service PID directory")
	}
	listeners, err := bindPrivilegedListeners([]*http.Server{{Addr: "127.0.0.1:0"}, nil})
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 1 || listeners[0] == nil {
		t.Fatalf("listeners = %v, want one bound listener", listeners)
	}
	_ = listeners[0].Close()
	listeners, err = bindPrivilegedListeners([]*http.Server{{Addr: "127.0.0.1:43210"}})
	if err != nil || len(listeners) != 1 || listeners[0] != nil {
		t.Fatalf("unprivileged listener result = %v, %v", listeners, err)
	}
	if _, err := bindPrivilegedListeners([]*http.Server{{Addr: "not-a-host-port"}}); err == nil {
		t.Fatal("bindPrivilegedListeners() accepted an invalid address")
	}
	if _, err := bindPrivilegedListeners([]*http.Server{{Addr: "127.0.0.1:port"}}); err == nil {
		t.Fatal("bindPrivilegedListeners() accepted an invalid port")
	}
	custom, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	previous, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	merged := mergeListenerOverrides([]net.Listener{previous}, custom)
	if len(merged) != 1 || merged[0] != custom {
		t.Fatalf("replacement listeners = %v, want custom listener", merged)
	}
	merged = mergeListenerOverrides([]net.Listener{nil}, custom)
	if len(merged) != 1 || merged[0] != custom {
		t.Fatalf("merged listeners = %v, want custom listener", merged)
	}
	_ = custom.Close()
	if merged = mergeListenerOverrides(nil, nil); len(merged) != 0 {
		t.Fatalf("empty listener overrides = %v, want empty", merged)
	}
}

func TestPrepareAuditPermissionsSetsGroupModes(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Unix ownership and setgid modes are not available on Windows")
	}
	dir := t.TempDir()
	logDir := filepath.Join(dir, "logs")
	auditPath := filepath.Join(logDir, "audit.log")
	if err := prepareAuditPermissionsForIDs(logDir, auditPath, os.Getuid(), os.Getgid(), "reader", true); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(logDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o750 || dirInfo.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("audit directory mode = %v, want setgid 2750", dirInfo.Mode())
	}
	fileInfo, err := os.Stat(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o640 {
		t.Fatalf("audit file mode = %04o, want 0640", got)
	}
}

func TestPrepareAuditPermissionsDefaultsRemainPrivate(t *testing.T) {
	for _, test := range []struct {
		name       string
		systemMode bool
		dirMode    os.FileMode
	}{
		{name: "system without reader group", systemMode: true, dirMode: 0o755},
		{name: "user mode", systemMode: false, dirMode: 0o700},
	} {
		t.Run(test.name, func(t *testing.T) {
			logDir := filepath.Join(t.TempDir(), "logs")
			auditPath := filepath.Join(logDir, "audit.log")
			if err := prepareAuditPermissionsForIDs(logDir, auditPath, os.Getuid(), os.Getgid(), "", test.systemMode); err != nil {
				t.Fatal(err)
			}
			dirInfo, err := os.Stat(logDir)
			if err != nil || dirInfo.Mode().Perm() != test.dirMode {
				t.Fatalf("log directory mode = %v, error %v; want %04o", dirInfo, err, test.dirMode)
			}
			fileInfo, err := os.Stat(auditPath)
			if err != nil || fileInfo.Mode().Perm() != 0o600 {
				t.Fatalf("audit file mode = %v, error %v; want 0600", fileInfo, err)
			}
		})
	}
}

func TestStartupListenerSettingsValidation(t *testing.T) {
	for input, want := range map[string]string{"[::]": "::", "::": "::", "0.0.0.0": "0.0.0.0", "127.0.0.1": "127.0.0.1"} {
		got, err := normalizeStartupListenAddress(input)
		if err != nil || got != want {
			t.Fatalf("normalizeStartupListenAddress(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	if _, err := normalizeStartupListenAddress("example.test"); err == nil {
		t.Fatal("normalizeStartupListenAddress accepted a hostname")
	}
	if listeners, err := bindStartupPrivilegedPorts("127.0.0.1", "8080,8443", false); err != nil || len(listeners) != 0 {
		t.Fatalf("unprivileged ports = %v, %v; want no prebound sockets", listeners, err)
	}
	if _, err := bindStartupPrivilegedPorts("127.0.0.1", "80", false); err == nil {
		t.Fatal("unprivileged startup accepted port 80")
	}
	if _, err := bindStartupPrivilegedPorts("127.0.0.1", "8080,8080", true); err == nil {
		t.Fatal("startup accepted duplicate listener ports")
	}
}

func TestRootStartupAppliesStagedUpdateBeforeDirectoryPreparation(t *testing.T) {
	var phases []string
	wantError := errors.New("directory setup failed")
	err := runRootStartupSetup(func() error { phases = append(phases, "staged-update"); return nil }, func() error {
		phases = append(phases, "root-directories")
		return wantError
	})
	if !errors.Is(err, wantError) {
		t.Fatalf("runRootStartupSetup() error = %v, want %v", err, wantError)
	}
	if !slices.Equal(phases, []string{"staged-update", "root-directories"}) {
		t.Fatalf("startup phase order = %v", phases)
	}
}

func TestRootMaintenanceCommandsDropPrivilegesExceptBinaryInstall(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		args      []string
		keepRoot  bool
	}{
		{name: "restore drops", command: "restore"},
		{name: "update check drops", command: "update", args: []string{"check"}},
		{name: "update branch drops", command: "update", args: []string{"branch", "stable"}},
		{name: "default update install stays root", command: "update", keepRoot: true},
		{name: "explicit update install stays root", command: "update", args: []string{"yes"}, keepRoot: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := rootRequiredUpdateInstall(test.command, test.args); got != test.keepRoot {
				t.Fatalf("rootRequiredUpdateInstall(%q, %v) = %t, want %t", test.command, test.args, got, test.keepRoot)
			}
		})
	}
}

type recordedListener struct {
	address net.Addr
}

func (listener recordedListener) Accept() (net.Conn, error) {
	return nil, errors.New("not implemented")
}
func (listener recordedListener) Close() error   { return nil }
func (listener recordedListener) Addr() net.Addr { return listener.address }

func TestHTTPAndTLSServersReuseStartupBoundSockets(t *testing.T) {
	httpListener := recordedListener{address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 80}}
	httpsListener := recordedListener{address: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 443}}
	servers := []*http.Server{{Addr: "127.0.0.1:80"}, {Addr: "127.0.0.1:443", TLSConfig: &tls.Config{}}}
	prebound := map[string]net.Listener{"80": httpListener, "443": httpsListener}
	listeners, err := listenersForServers(servers, prebound)
	if err != nil {
		t.Fatal(err)
	}
	if len(listeners) != 2 || listeners[0] != httpListener || listeners[1] != httpsListener || len(prebound) != 0 {
		t.Fatalf("listenersForServers() = %v, remaining %v; expected original HTTP/TLS sockets", listeners, prebound)
	}
}

func TestExtractBackupModifierFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantArgs  []string
		wantFlags []string
	}{
		{
			name:      "backup modifiers",
			args:      []string{"--config", "/etc/jokes", "--maintenance", "backup", "archive.zip", "--include-data", "--include-ssl"},
			wantArgs:  []string{"--config", "/etc/jokes", "--maintenance", "backup", "archive.zip"},
			wantFlags: []string{"--include-data", "--include-ssl"},
		},
		{
			name:      "equals command form",
			args:      []string{"--maintenance=backup", "--include-ssl"},
			wantArgs:  []string{"--maintenance=backup"},
			wantFlags: []string{"--include-ssl"},
		},
		{
			name:     "other maintenance command",
			args:     []string{"--maintenance", "restore", "--include-data"},
			wantArgs: []string{"--maintenance", "restore", "--include-data"},
		},
		{
			name:     "end of options",
			args:     []string{"--maintenance", "backup", "--", "--include-data"},
			wantArgs: []string{"--maintenance", "backup", "--", "--include-data"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gotArgs, gotFlags := extractBackupModifierFlags(test.args)
			if !slices.Equal(gotArgs, test.wantArgs) {
				t.Fatalf("filtered args = %v, want %v", gotArgs, test.wantArgs)
			}
			if !slices.Equal(gotFlags, test.wantFlags) {
				t.Fatalf("modifiers = %v, want %v", gotFlags, test.wantFlags)
			}
		})
	}
}

func TestSQLitePath(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "path", input: "/data/db/server.db", want: "/data/db/server.db"},
		{name: "file URL", input: "file:///data/db/server.db", want: "/data/db/server.db"},
		{name: "local file URL", input: "file://localhost/data/db/server.db", want: "/data/db/server.db"},
		{name: "remote file host", input: "file://example.test/data/db/server.db", wantErr: true},
		{name: "query options", input: "file:///data/db/server.db?mode=ro", wantErr: true},
		{name: "traversal", input: "file:///data/db/../private.db", wantErr: true},
		{name: "missing value", input: " ", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := sqlitePath(test.input)
			if (err != nil) != test.wantErr {
				t.Fatalf("sqlitePath(%q) error = %v, wantErr %t", test.input, err, test.wantErr)
			}
			if err == nil && got != test.want {
				t.Fatalf("sqlitePath(%q) = %q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestApplyStartupPathOverridesUsesFileValuesBelowExplicitOverrides(t *testing.T) {
	previousDataDir, previousCacheDir := dataDir, cacheDir
	previousLogDir, previousBackupDir := logDir, backupDir
	dataDir, cacheDir, logDir, backupDir = "", "", "", ""
	t.Cleanup(func() {
		dataDir, cacheDir, logDir, backupDir = previousDataDir, previousCacheDir, previousLogDir, previousBackupDir
	})
	for _, name := range []string{"DATA_DIR", "CACHE_DIR", "LOG_DIR", "BACKUP_DIR"} {
		t.Setenv(name, "")
	}
	settings := config.StartupSettings{
		DataDir: "/file/data", CacheDir: "/file/cache", LogDir: "/file/log", BackupDir: "/file/backup",
	}
	if err := applyStartupPathOverrides(settings); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"DATA_DIR": "/file/data", "CACHE_DIR": "/file/cache", "LOG_DIR": "/file/log", "BACKUP_DIR": "/file/backup",
	} {
		if got := os.Getenv(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	t.Setenv("DATA_DIR", "/environment/data")
	dataDir = "/cli/data"
	if err := applyStartupPathOverrides(settings); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("DATA_DIR"); got != "/environment/data" {
		t.Fatalf("explicit DATA_DIR = %q, want /environment/data", got)
	}
}

func TestSQLiteDatabaseEmptyChecksPersistentState(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "server.db")
	empty, err := sqliteDatabaseEmpty(databasePath)
	if err != nil || !empty {
		t.Fatalf("fresh database empty = %t, err %v", empty, err)
	}
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureSchema(context.Background()); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO rate_limits(key, count) VALUES('restore-test', 1)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO audit_log(category, action) VALUES('test', 'restore-empty-check')`)
		return err
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	empty, err = sqliteDatabaseEmpty(databasePath)
	if err != nil || !empty {
		t.Fatalf("database with server-created rate-limit and audit rows empty = %t, err %v", empty, err)
	}
	store, err = database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO owners(id) VALUES('restore-owner')`)
		return err
	}); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	empty, err = sqliteDatabaseEmpty(databasePath)
	if err != nil || empty {
		t.Fatalf("database with account resource row empty = %t, err %v", empty, err)
	}
}

func TestMetricsRoutesUseProtectedServiceHandlers(t *testing.T) {
	registry, err := metrics.New(metrics.MetricsOptions{Project: "jokes", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	registry.HTTPRequestsTotal.WithLabelValues("GET", "/server/healthz", "200").Inc()
	loki, err := metrics.NewLokiSink(metrics.LokiOptions{})
	if err != nil {
		t.Fatal(err)
	}
	serviceHandlers := registry.HTTPHandlers(loki, false, map[string]string{
		"prometheus": "prom-secret", "grafana": "graf-secret", "loki": "loki-secret",
	})
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
	registerMetricsRoutes(router, serviceHandlers, false)

	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/metrics/prometheus", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated metrics status = %d, want 401", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/server/metrics/prometheus", nil)
	request.Header.Set("Authorization", "Bearer graf-secret")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("wrong service token status = %d, want 401", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/server/metrics/prometheus", nil)
	request.Header.Set("Authorization", "Bearer prom-secret")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "jokes_http_requests_total") {
		t.Fatalf("authorized Prometheus response status=%d body=%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled root metrics alias status = %d, want 404", response.Code)
	}
}

func TestRootHealthAliasIsOptionalAndUsesHealthHandler(t *testing.T) {
	for _, test := range []struct {
		name    string
		enabled bool
	}{
		{name: "disabled"},
		{name: "enabled", enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			router := newAppTestRouter()
			routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
			registerRootHealthAlias(router, test.enabled)
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			request.Header.Set("Accept", "application/json")
			router.ServeHTTP(response, request)
			if !test.enabled && response.Code != http.StatusNotFound {
				t.Fatalf("disabled /healthz status = %d, want 404", response.Code)
			}
			if test.enabled && (response.Code == http.StatusNotFound || !strings.Contains(response.Header().Get("Content-Type"), "application/json")) {
				t.Fatalf("enabled /healthz did not use the server health handler: status=%d content type=%q", response.Code, response.Header().Get("Content-Type"))
			}
			if test.enabled {
				request = httptest.NewRequest(http.MethodGet, "/healthz", nil)
				request.Header.Set("User-Agent", "jokes-cli/test")
				response = httptest.NewRecorder()
				router.ServeHTTP(response, request)
				if !strings.Contains(response.Header().Get("Content-Type"), "application/json") || !strings.Contains(response.Body.String(), `"project"`) {
					t.Fatalf("own-client /healthz did not receive the JSON health document: status=%d content type=%q body=%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
				}
			}
		})
	}
}

func TestRootHealthAliasMatchesCanonicalResponses(t *testing.T) {
	loadMainFixture(t)
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("initialize health page templates: %v", err)
	}
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
	router.GET("/server/healthz", server.ServeHealth)
	registerRootHealthAlias(router, true)
	for _, accept := range []string{"application/json", "text/plain", "text/html"} {
		responses := make([]*httptest.ResponseRecorder, 0, 2)
		for _, path := range []string{"/server/healthz", "/healthz"} {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.Header.Set("Accept", accept)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			responses = append(responses, response)
		}
		canonical, alias := responses[0], responses[1]
		if alias.Code != canonical.Code || alias.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") || alias.Header().Get("Cache-Control") != canonical.Header().Get("Cache-Control") {
			t.Errorf("/healthz with Accept %q has different response metadata: canonical=(%d, %v), alias=(%d, %v)", accept, canonical.Code, canonical.Header(), alias.Code, alias.Header())
			continue
		}
		switch accept {
		case "application/json":
			var canonicalHealth, aliasHealth server.HealthResponse
			if err := json.Unmarshal(canonical.Body.Bytes(), &canonicalHealth); err != nil {
				t.Fatalf("decode canonical health JSON: %v", err)
			}
			if err := json.Unmarshal(alias.Body.Bytes(), &aliasHealth); err != nil {
				t.Fatalf("decode alias health JSON: %v", err)
			}
			if !reflect.DeepEqual(aliasHealth, canonicalHealth) {
				t.Errorf("/healthz JSON differs from /server/healthz: canonical=%#v alias=%#v", canonicalHealth, aliasHealth)
			}
		case "text/plain":
			if alias.Body.String() != canonical.Body.String() {
				t.Errorf("/healthz text differs from /server/healthz: canonical=%q alias=%q", canonical.Body.String(), alias.Body.String())
			}
		case "text/html":
			for _, marker := range []string{"Health Status", "Component status", "Statistics"} {
				if !strings.Contains(canonical.Body.String(), marker) || !strings.Contains(alias.Body.String(), marker) {
					t.Errorf("both health pages must render %q", marker)
				}
			}
		}
	}
}

func TestRegisteredAPIHandlersMatchServedOpenAPIRoutes(t *testing.T) {
	loadMainFixture(t)
	swagger.SetMountedConditions(map[string]bool{
		"metric.enabled":     false,
		"metric.root_alias":  true,
		"healthz.root_alias": false,
	})
	t.Cleanup(func() {
		swagger.SetMountedConditions(map[string]bool{
			"metric.enabled":     false,
			"metric.root_alias":  true,
			"healthz.root_alias": false,
		})
	})
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, false, 120, time.Minute)
	setupWebRoutes(router)

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://api.example.test/api/v1/server/swagger", nil)
	request.Header.Set("Accept", "application/json")
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("serve generated OpenAPI status = %d: %s", response.Code, response.Body.String())
	}
	var document struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode generated OpenAPI document: %v", err)
	}

	actual := make(map[string]map[string]bool)
	for _, registered := range appTestRoutes(router) {
		path := normalizeOpenAPIPath(registered.Path)
		if !strings.HasPrefix(path, "/api/") && path != "/mcp" && path != "/healthz" && !strings.HasPrefix(path, "/metrics") && !strings.HasPrefix(path, "/server/metrics") {
			continue
		}
		if actual[path] == nil {
			actual[path] = make(map[string]bool)
		}
		actual[path][strings.ToLower(registered.Method)] = true
	}
	for path, methods := range actual {
		for method := range methods {
			if _, ok := document.Paths[path][method]; !ok {
				t.Errorf("registered route %s %s is missing from served OpenAPI", strings.ToUpper(method), path)
			}
		}
	}
	for path, operations := range document.Paths {
		for method := range operations {
			if !actual[path][method] {
				t.Errorf("served OpenAPI operation %s %s is not registered", strings.ToUpper(method), path)
			}
		}
	}
	assertIDEAProjectAPIRoutesInOpenAPI(t, document.Paths)
}

func TestLocaleCatalogRouteIsNotRegistered(t *testing.T) {
	loadMainFixture(t)
	router := newAppTestRouter()
	setupWebRoutes(router)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/locales/en.json", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("locale catalog route status = %d, want 404", response.Code)
	}
}

func TestServerPageAPIMirrorsUseConfiguredAPIPrefix(t *testing.T) {
	server.SetDiscoveryConfig("jokes", "", "v9", 120, "", "", "", time.Time{})
	t.Cleanup(func() { server.SetDiscoveryConfig("jokes", "", server.DefaultAPIVersion, 120, "", "", "", time.Time{}) })
	if err := server.InitTemplates(); err != nil {
		t.Fatal(err)
	}
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
	setupWebRoutes(router)
	registered := make(map[string]bool)
	for _, route := range appTestRoutes(router) {
		registered[route.Method+" "+route.Path] = true
	}
	for _, route := range []string{
		http.MethodGet + " /api/v9/server/preferences",
		http.MethodGet + " /api/v9/server/preferences/sync",
		http.MethodGet + " /api/v9/server/about",
	} {
		if !registered[route] {
			t.Errorf("configured API page mirror %q was not registered", route)
		}
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/docs/swagger", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "/api/v9/jokes/random") || strings.Contains(response.Body.String(), "/api/v1/jokes/random") {
		t.Fatalf("API documentation did not use the configured API prefix: status=%d body contains v9=%v body contains v1=%v", response.Code, strings.Contains(response.Body.String(), "/api/v9/jokes/random"), strings.Contains(response.Body.String(), "/api/v1/jokes/random"))
	}
}

func assertIDEAProjectAPIRoutesInOpenAPI(t *testing.T, paths map[string]map[string]json.RawMessage) {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", "IDEA.md"))
	if err != nil {
		t.Fatalf("read IDEA.md project API contract: %v", err)
	}
	inRoutes := false
	foundRoutes := false
	for _, line := range strings.Split(string(contents), "\n") {
		line = strings.TrimSpace(line)
		if line == "### API routes" {
			inRoutes = true
			foundRoutes = true
			continue
		}
		if inRoutes && strings.HasPrefix(line, "## ") {
			break
		}
		if !inRoutes || !strings.HasPrefix(line, "|") {
			continue
		}
		columns := strings.Split(line, "|")
		if len(columns) < 4 {
			continue
		}
		method := strings.ToLower(strings.TrimSpace(columns[1]))
		path := strings.Trim(strings.TrimSpace(columns[2]), "`")
		if method != "get" || !strings.HasPrefix(path, "/api/v1/jokes/") {
			continue
		}
		path = normalizeOpenAPIPath(path)
		if _, ok := paths[path][method]; !ok {
			t.Errorf("IDEA.md project route GET %s is missing from generated OpenAPI", path)
		}
	}
	if !foundRoutes {
		t.Fatal("IDEA.md has no ### API routes project contract")
	}
}

func normalizeOpenAPIPath(path string) string {
	segments := strings.Split(path, "/")
	for index, segment := range segments {
		if strings.HasPrefix(segment, ":") {
			segments[index] = "{" + strings.TrimPrefix(segment, ":") + "}"
		}
	}
	return strings.Join(segments, "/")
}

func TestEffectiveVersion(t *testing.T) {
	origVersion := Version
	origCommit := CommitID
	t.Cleanup(func() { Version, CommitID = origVersion, origCommit })

	t.Run("falls back to dev when unstamped", func(t *testing.T) {
		Version = ""
		CommitID = "N/A"
		if got := effectiveVersion(); got != "dev" {
			t.Errorf("effectiveVersion() = %q, want dev", got)
		}
	})

	t.Run("uses short commit for an unstamped development build", func(t *testing.T) {
		Version = "devel"
		CommitID = "abc1234"
		if got := effectiveVersion(); got != "abc1234" {
			t.Errorf("effectiveVersion() = %q, want commit id", got)
		}
	})

	t.Run("uses linker-stamped Version when set", func(t *testing.T) {
		Version = "9.9.9"
		if got := effectiveVersion(); got != "9.9.9" {
			t.Errorf("effectiveVersion() = %q, want 9.9.9", got)
		}
	})
}

func TestBuildEpoch(t *testing.T) {
	previous := BuildEpoch
	t.Cleanup(func() { BuildEpoch = previous })
	for _, tc := range []struct {
		input string
		want  int64
	}{
		{input: "1765112713", want: 1765112713},
		{input: "0", want: 0},
		{input: "invalid", want: 0},
	} {
		BuildEpoch = tc.input
		if got := buildEpoch(); got != tc.want {
			t.Errorf("buildEpoch(%q) = %d, want %d", tc.input, got, tc.want)
		}
	}
}

func TestRunServesRequestsAndShutsDownOnContext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &http.Server{Addr: listener.Addr().String(), Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ready\n")
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, &config.ServerConfig{}, []*http.Server{server}, nil, func(address string) { ready <- address }, nil, listener)
	}()

	address := <-ready
	response, err := http.Get("http://" + address)
	if err != nil {
		t.Fatalf("GET server: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}
	if response.StatusCode != http.StatusOK || string(body) != "ready\n" {
		t.Fatalf("response = %d %q, want 200 %q", response.StatusCode, body, "ready\n")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned: %v", err)
	}
}

func TestServerWithRequestLimits(t *testing.T) {
	handler := &http.ServeMux{}
	previous := &http.Server{Addr: "127.0.0.1:1234", Handler: handler, TLSConfig: &tls.Config{}, MaxHeaderBytes: 2048}
	limits := config.RequestLimitsConfig{ReadTimeout: "7s", WriteTimeout: "9s", IdleTimeout: "11s"}
	got := serverWithRequestLimits(previous, limits)
	if got == previous || got.Addr != previous.Addr || got.Handler == nil || got.Handler == handler || got.TLSConfig != previous.TLSConfig || got.MaxHeaderBytes != previous.MaxHeaderBytes {
		t.Fatalf("server generation did not preserve server settings: %+v", got)
	}
	if got.ReadHeaderTimeout != 10*time.Second || got.ReadTimeout != 0 || got.WriteTimeout != 0 || got.IdleTimeout != 11*time.Second {
		t.Fatalf("server timeout values = read-header %s, read %s, write %s, idle %s", got.ReadHeaderTimeout, got.ReadTimeout, got.WriteTimeout, got.IdleTimeout)
	}
}

func TestRunGracefullyReloadsTimeoutsWithoutDowntime(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseSlowOnce sync.Once
	release := func() { releaseSlowOnce.Do(func() { close(releaseSlow) }) }
	t.Cleanup(release)
	oldServerShutdown := make(chan struct{})
	server := &http.Server{Addr: listener.Addr().String(), Handler: http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/slow" {
			close(slowStarted)
			<-releaseSlow
			_, _ = io.WriteString(w, "drained")
			return
		}
		_, _ = io.WriteString(w, "served")
	})}
	server.RegisterOnShutdown(func() { close(oldServerShutdown) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reloads := make(chan config.RequestLimitsConfig, 1)
	runDone := make(chan error, 1)
	go func() {
		runDone <- run(ctx, &config.ServerConfig{}, []*http.Server{server}, nil, nil, reloads, listener)
	}()
	address := listener.Addr().String()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second}
	slowDone := make(chan error, 1)
	go func() {
		response, requestErr := client.Get("http://" + address + "/slow")
		if requestErr != nil {
			slowDone <- requestErr
			return
		}
		defer func() { _ = response.Body.Close() }()
		body, readErr := io.ReadAll(response.Body)
		if readErr != nil {
			slowDone <- readErr
			return
		}
		if response.StatusCode != http.StatusOK || string(body) != "drained" {
			slowDone <- fmt.Errorf("slow response = %d %q", response.StatusCode, body)
			return
		}
		slowDone <- nil
	}()
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow request did not start")
	}
	reloads <- config.RequestLimitsConfig{MaxBodySize: "2MB", ReadTimeout: "12s", WriteTimeout: "13s", IdleTimeout: "14s"}
	select {
	case <-oldServerShutdown:
	case <-time.After(2 * time.Second):
		t.Fatal("old server did not begin graceful shutdown")
	}
	fastResponse, fastErr := client.Get("http://" + address + "/fast")
	if fastErr != nil {
		t.Fatalf("request during timeout reload: %v", fastErr)
	}
	fastBody, fastReadErr := io.ReadAll(fastResponse.Body)
	_ = fastResponse.Body.Close()
	if fastReadErr != nil || fastResponse.StatusCode != http.StatusOK || string(fastBody) != "served" {
		t.Fatalf("request during timeout reload = %d %q, error %v", fastResponse.StatusCode, fastBody, fastReadErr)
	}
	release()
	if err := <-slowDone; err != nil {
		t.Fatalf("slow request was not drained: %v", err)
	}
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("run returned: %v", err)
	}
}

func TestGetJokesPath(t *testing.T) {
	t.Run("explicit dataDir is joined with jokes.json", func(t *testing.T) {
		got := getJokesPath("/custom/data")
		want := filepath.Join("/custom/data", "jokes.json")
		if got != want {
			t.Errorf("getJokesPath(%q) = %q, want %q", "/custom/data", got, want)
		}
	})

	t.Run("empty dataDir falls back to a default path", func(t *testing.T) {
		got := getJokesPath("")
		if got == "" {
			t.Error("getJokesPath(\"\") returned empty string")
		}
		if !strings.HasSuffix(got, "jokes.json") {
			t.Errorf("getJokesPath(\"\") = %q, want a path ending in jokes.json", got)
		}
	})

	t.Run("resolves an existing file among the candidate paths", func(t *testing.T) {
		dir := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd() error = %v", err)
		}
		t.Cleanup(func() {
			if err := os.Chdir(origWD); err != nil {
				t.Errorf("restore working directory: %v", err)
			}
		})

		if err := os.MkdirAll(filepath.Join(dir, "data"), 0o755); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		jokesFile := filepath.Join(dir, "data", "jokes.json")
		if err := os.WriteFile(jokesFile, []byte("{}"), 0o644); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		if err := os.Chdir(dir); err != nil {
			t.Fatalf("Chdir() error = %v", err)
		}

		got := getJokesPath("")
		if got != "data/jokes.json" {
			t.Errorf("getJokesPath(\"\") = %q, want data/jokes.json", got)
		}
	})
}

func TestServeRobotsTxt(t *testing.T) {
	server.ConfigureURLResolution("jokes.test", nil, "127.0.0.1", "")
	t.Cleanup(func() { server.ConfigureURLResolution("", nil, "", "") })
	router := newAppTestRouter()
	router.GET("/robots.txt", server.ServeRobotsTxt)

	req := httptest.NewRequest(http.MethodGet, "http://jokes.test/robots.txt", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("server.ServeRobotsTxt status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("server.ServeRobotsTxt Content-Type = %q, want text/plain prefix", ct)
	}
	if !strings.Contains(w.Body.String(), "User-agent: *") {
		t.Errorf("server.ServeRobotsTxt body missing expected content, got: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Sitemap: http://jokes.test/sitemap.xml") {
		t.Errorf("server.ServeRobotsTxt sitemap does not use request origin: %s", w.Body.String())
	}
}

func TestServeSecurityTxt(t *testing.T) {
	router := newAppTestRouter()
	router.GET("/security.txt", server.ServeSecurityTxt)

	req := httptest.NewRequest(http.MethodGet, "/security.txt", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("server.ServeSecurityTxt status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("server.ServeSecurityTxt Content-Type = %q, want text/plain prefix", ct)
	}
	if !strings.Contains(w.Body.String(), "Contact: https://github.com/apimgr/jokes/security/advisories/new") {
		t.Errorf("server.ServeSecurityTxt body missing expected content, got: %s", w.Body.String())
	}
}

func TestSetupWebRoutes(t *testing.T) {
	loadMainFixture(t)
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}

	router := newAppTestRouter()
	router.Use(appTestRecovery)
	setupWebRoutes(router)

	tests := []struct {
		name     string
		path     string
		want     int
		contains string
	}{
		{name: "robots.txt registered", path: "/robots.txt", want: http.StatusOK},
		{name: "sitemap registered", path: "/sitemap.xml", want: http.StatusOK, contains: "<urlset"},
		{name: "Atom feed registered", path: "/feed.xml", want: http.StatusOK, contains: "<feed"},
		{name: "RSS feed registered", path: "/rss.xml", want: http.StatusOK, contains: "<rss"},
		{name: "favicon registered", path: "/favicon.ico", want: http.StatusOK},
		{name: "well-known security.txt registered", path: "/.well-known/security.txt", want: http.StatusOK},
		{name: "well-known llms.txt registered", path: "/.well-known/llms.txt", want: http.StatusOK, contains: "# jokes"},
		{name: "llms.txt alias registered", path: "/llms.txt", want: http.StatusOK, contains: "## API"},
		{name: "manifest registered", path: "/manifest.json", want: http.StatusOK},
		{name: "service worker registered", path: "/sw.js", want: http.StatusOK},
		{name: "API docs registered", path: "/server/docs/swagger", want: http.StatusOK},
		{name: "GraphQL docs registered", path: "/server/docs/graphql", want: http.StatusOK},
		{name: "preferences registered", path: "/server/preferences", want: http.StatusOK},
		{name: "joke detail route renders fixture content", path: "/jokes/00000000-0000-4000-8000-000000000001", want: http.StatusOK, contains: "A fixture joke."},
		{name: "unknown web path is a themed 404", path: "/missing-page", want: http.StatusNotFound, contains: "Page not found"},
		{name: "unknown joke is a themed 404", path: "/jokes/99999999-9999-4999-8999-999999999999", want: http.StatusNotFound, contains: "Page not found"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code != tt.want {
				t.Errorf("%s status = %d, want %d", tt.path, w.Code, tt.want)
			}
			if tt.contains != "" && !strings.Contains(w.Body.String(), tt.contains) {
				t.Errorf("%s response does not include %q: %s", tt.path, tt.contains, w.Body.String())
			}
		})
	}
}

func TestGeneratedStylesheetsAndDebugGalleryRoute(t *testing.T) {
	loadMainFixture(t)
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "operator-route.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("open operator-route database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure operator-route database schema: %v", err)
	}
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatalf("create operator-route token manager: %v", err)
	}
	_, ownerToken, _, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatalf("issue operator-route owner token: %v", err)
	}
	server.SetTokenManager(manager, "gallery_owner", "8760h")
	server.SetRuntimeStyleSettings(server.RuntimeStyleSettings{Position: "top-right", Accent: "#336699", ToastDuration: 3, WarningDuration: 5})
	server.SetOperatorToken("gallery-operator-token")
	t.Cleanup(func() {
		server.SetRuntimeStyleSettings(server.RuntimeStyleSettings{})
		server.SetOperatorToken("")
		server.SetTokenManager(nil, "", "")
	})

	router := newAppTestRouter()
	setupWebRoutesWithDebug(router, true)

	for _, path := range []string{"/static/css/runtime.css", "/static/css/swagger-theme.css", "/static/css/graphql-theme.css"} {
		t.Run(path, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", path, response.Code)
			}
			if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/css") || response.Header().Get("ETag") == "" {
				t.Fatalf("GET %s missing CSS content type or ETag: headers=%v", path, response.Header())
			}
			conditional := httptest.NewRequest(http.MethodGet, path, nil)
			conditional.Header.Set("If-None-Match", response.Header().Get("ETag"))
			cached := httptest.NewRecorder()
			router.ServeHTTP(cached, conditional)
			if cached.Code != http.StatusNotModified {
				t.Errorf("conditional GET %s status = %d, want 304", path, cached.Code)
			}
		})
	}

	galleryCases := []struct {
		name   string
		path   string
		header string
		want   int
	}{
		{name: "missing token", path: "/debug/components", want: http.StatusUnauthorized},
		{name: "invalid token", path: "/debug/components", header: "Bearer wrong", want: http.StatusUnauthorized},
		{name: "valid owner token", path: "/debug/components", header: "Bearer " + ownerToken, want: http.StatusForbidden},
		{name: "valid operator token", path: "/debug/components", header: "Bearer gallery-operator-token", want: http.StatusOK},
		{name: "query token is not a credential", path: "/debug/components?token=gallery-operator-token", want: http.StatusUnauthorized},
	}
	for _, test := range galleryCases {
		t.Run("gallery/"+test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.header != "" {
				request.Header.Set("Authorization", test.header)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("GET %s status = %d, want %d", test.path, response.Code, test.want)
			}
			if test.want == http.StatusUnauthorized && response.Header().Get("WWW-Authenticate") == "" {
				t.Error("unauthorized gallery response has no WWW-Authenticate challenge")
			}
			if test.want == http.StatusOK {
				body := response.Body.String()
				if !strings.Contains(body, "Component gallery") {
					t.Error("gallery response is missing its component inventory")
				}
				for _, marker := range []string{`id="site-banner-slot"`, `<header class="site-header">`, `id="main-content" class="page-components"`, `class="page-title"`, `footer-last-update`} {
					if !strings.Contains(body, marker) {
						t.Errorf("authorized component gallery is missing shared shell marker %q: %s", marker, response.Body.String())
					}
				}
			}
		})
	}

	closedRouter := newAppTestRouter()
	setupWebRoutesWithDebug(closedRouter, false)
	closedResponse := httptest.NewRecorder()
	closedRouter.ServeHTTP(closedResponse, httptest.NewRequest(http.MethodGet, "/debug/components", nil))
	if closedResponse.Code != http.StatusNotFound {
		t.Fatalf("debug-disabled gallery status = %d, want 404", closedResponse.Code)
	}
}

func TestGuaranteedRecoveryUsesSharedErrorPage(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	router := newAppTestRouter()
	router.Use(guaranteedRecovery())
	router.GET("/panic", func(*server.RequestContext) { panic("fixture panic") })
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/panic", nil)
	request.Header.Set("Accept", "text/html")
	router.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("panic response status = %d, want 500", response.Code)
	}
	if !strings.Contains(response.Header().Get("Content-Type"), "text/html") || !strings.Contains(response.Body.String(), "site-header") || !strings.Contains(response.Body.String(), "site-footer") || !strings.Contains(response.Body.String(), "Something went wrong") {
		t.Fatalf("panic response did not use the shared themed error page: %q", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "fixture panic") {
		t.Error("panic details were exposed in the response")
	}
}

func TestEveryRegisteredServerPageAndJSONMirror(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
	setupWebRoutes(router)

	for _, page := range []string{
		"about", "help", "healthz", "privacy", "terms", "dpo", "contact",
		"security", "security/policy", "security/thanks", "help/mcp",
		"preferences", "preferences/sync", "docs/swagger", "docs/graphql",
	} {
		t.Run("/server/"+page, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/server/"+page, nil)
			request.Header.Set("Accept", "text/html")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			wantStatus := http.StatusOK
			if page == "healthz" {
				wantStatus = http.StatusServiceUnavailable
			}
			if response.Code != wantStatus {
				t.Fatalf("GET /server/%s status = %d, want %d", page, response.Code, wantStatus)
			}
			if !strings.Contains(response.Header().Get("Content-Type"), "text/html") {
				t.Errorf("GET /server/%s Content-Type = %q, want HTML", page, response.Header().Get("Content-Type"))
			}
		})
	}
	for _, page := range []string{
		"about", "help", "contact", "help/mcp", "privacy", "terms", "dpo",
		"security", "security/policy", "security/thanks",
	} {
		t.Run("/api/v1/server/"+page, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/server/"+page, nil)
			request.Header.Set("Accept", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("GET /api/v1/server/%s status = %d, want 200", page, response.Code)
			}
			if !strings.Contains(response.Header().Get("Content-Type"), "application/json") {
				t.Errorf("GET /api/v1/server/%s Content-Type = %q, want JSON", page, response.Header().Get("Content-Type"))
			}
			var envelope struct {
				OK   bool            `json:"ok"`
				Data json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("GET /api/v1/server/%s response is not JSON: %v", page, err)
			}
			if !envelope.OK || len(envelope.Data) == 0 || string(envelope.Data) == "null" {
				t.Errorf("GET /api/v1/server/%s lacks canonical success data: %s", page, response.Body.String())
			}
		})
	}
}

func TestConsentActionsAreRegistered(t *testing.T) {
	router := newAppTestRouter()
	setupWebRoutes(router)
	want := map[string]bool{
		http.MethodPost + " /server/consent": false,
		http.MethodPost + " /server/ccpa":    false,
	}
	for _, route := range appTestRoutes(router) {
		key := route.Method + " " + route.Path
		if _, exists := want[key]; exists {
			want[key] = true
		}
	}
	for route, registered := range want {
		if !registered {
			t.Errorf("required consent action route %q was not registered", route)
		}
	}
}

func TestUnknownAPIRouteUsesCanonicalErrorEnvelope(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	router := newAppTestRouter()
	setupWebRoutes(router)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/not-a-route", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusNotFound)
	}
	var body struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if body.OK || body.Error != "NOT_FOUND" || body.Message != "resource not found" {
		t.Fatalf("error body = %+v, want canonical NOT_FOUND envelope", body)
	}
}

func TestAuditChainBreakIsRecordedAsCriticalAuditEvent(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	appendAuditChainBrokenEvent(auditlog.Verification{Broken: true, File: "audit.log", Line: 2, Reason: "entry_mismatch", LastHash: "private-hash"})
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(contents))), &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "security.audit_chain_broken" || event.Category != "security" || event.Severity != "critical" || event.Result != "failure" || event.Actor.Type != "system" || event.Actor.ID != "" {
		t.Fatalf("audit event = %+v", event)
	}
	if event.Details["file"] != "audit.log" || event.Details["line"] != float64(2) {
		t.Fatalf("audit event details = %v", event.Details)
	}
	if strings.Contains(string(contents), "private-hash") {
		t.Fatal("audit event exposed verification hash data")
	}
}

func TestConsentAuditEventUsesPolicyVersionAndPrivateActorIdentity(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	cfg.Privacy.Consent.PolicyVersion = "policy-7"
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	request := httptest.NewRequest(http.MethodPost, "/server/consent", nil)
	request.Header.Set("User-Agent", "example-client/1.0")
	request.RemoteAddr = "198.51.100.23:54321"
	if err := recordConsentAuditEvent(request, "analytics", true); err != nil {
		t.Fatal(err)
	}
	torRequest := server.WithOverlayNetwork(httptest.NewRequest(http.MethodPost, "/server/consent", nil), "tor")
	torRequest.RemoteAddr = "tor:42"
	if err := recordConsentAuditEvent(torRequest, "preferences", false); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
	if len(lines) != 2 {
		t.Fatalf("audit event count = %d, want 2", len(lines))
	}
	var clearnet, tor auditlog.Event
	if err := json.Unmarshal([]byte(lines[0]), &clearnet); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &tor); err != nil {
		t.Fatal(err)
	}
	if clearnet.Event != "compliance.consent_updated" || clearnet.Actor.Type != "anonymous" || clearnet.Actor.IP != "198.51.100.0" || clearnet.Actor.UserAgent != "example-client/1.0" || clearnet.Details["policy_version"] != "policy-7" {
		t.Fatalf("clearnet consent audit = %+v", clearnet)
	}
	if tor.Actor.IP != "tor:42" || tor.Actor.Type != "anonymous" {
		t.Fatalf("Tor consent audit exposed wrong identity: %+v", tor.Actor)
	}
}

func TestRequestAuditOmitsUserAgentWhenDisabled(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	disabled := false
	cfg.Server.Logs.Audit.IncludeUserAgent = &disabled
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	request := httptest.NewRequest(http.MethodPost, "/server/consent", nil)
	request.Header.Set("User-Agent", "private-agent")
	request.RemoteAddr = "198.51.100.23:54321"
	if err := recordConsentAuditEvent(request, "analytics", true); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(contents), "user_agent") || strings.Contains(string(contents), "private-agent") {
		t.Fatalf("disabled user agent was recorded: %s", contents)
	}
}

func TestRequestSecurityAuditPreservesSourceAndTorIdentity(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	clearnet := httptest.NewRequest(http.MethodGet, "/api/v1/jokes", nil)
	clearnet.RemoteAddr = "192.0.2.22:443"
	if err := recordRequestSecurityAuditEvent(clearnet, "security.rate_limit_exceeded", map[string]any{"endpoint": "read", "limit": 1}); err != nil {
		t.Fatal(err)
	}
	torRequest := server.WithOverlayNetwork(httptest.NewRequest(http.MethodGet, "/server/healthz", nil), "tor")
	torRequest.RemoteAddr = "tor:7"
	if err := recordRequestSecurityAuditEvent(torRequest, "security.country_blocked", map[string]any{"country_code": "CN"}); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
	if len(lines) != 2 {
		t.Fatalf("request security audit event count = %d, want 2", len(lines))
	}
	var clearnetEvent, torEvent auditlog.Event
	if err := json.Unmarshal([]byte(lines[0]), &clearnetEvent); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &torEvent); err != nil {
		t.Fatal(err)
	}
	if clearnetEvent.Source != "api" || clearnetEvent.Actor.Type != "anonymous" || clearnetEvent.Actor.IP != "192.0.2.22" || clearnetEvent.Category != "security" {
		t.Fatalf("clearnet request audit event = %+v", clearnetEvent)
	}
	if torEvent.Source != "web" || torEvent.Actor.IP != "tor:7" || strings.Contains(string(contents), "127.0.0.1") {
		t.Fatalf("Tor request audit event exposed local or incorrect identity: %+v", torEvent)
	}
}

func TestComplianceStandardChangesRecordOnlyChangedStandards(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	previous := config.ComplianceConfig{GDPR: true}
	next := config.ComplianceConfig{HIPAA: true}
	recordComplianceStandardChanges(previous, next)
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(contents)), "\n")
	if len(lines) != 2 {
		t.Fatalf("standard event count = %d, want 2", len(lines))
	}
	var events []auditlog.Event
	for _, line := range lines {
		var event auditlog.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		events = append(events, event)
	}
	if events[0].Event != "compliance.standard_disabled" || events[0].Details["standard"] != "gdpr" || events[0].Details["disabled_by"] != "configuration" || events[0].Source != "config_file" || events[1].Event != "compliance.standard_enabled" || events[1].Details["standard"] != "hipaa" || events[1].Details["enabled_by"] != "configuration" || events[1].Source != "config_file" {
		t.Fatalf("standard events = %+v", events)
	}
}

func TestConfigFileAuditEventStoresOnlyChangedKeysAndSource(t *testing.T) {
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})
	recordConfigFileChanged([]string{"server.port", "server.operator_token"})
	contents, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(contents))), &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "config.file_changed" || event.Source != "config_file" || event.Actor.Type != "system" || event.Category != "configuration" {
		t.Fatalf("config audit event = %+v", event)
	}
	if strings.Contains(string(contents), "token value") || strings.Contains(string(contents), "old-secret") || event.Details["changed_keys"] == nil {
		t.Fatalf("config audit event contains a value or no key list: %s", contents)
	}
}

func TestAccessLogRedactsQueryTokens(t *testing.T) {
	got := redactQueryCredentials("/server/security/report/sec_0123456789abcdef?token=secret-value&lang=en&Code=oauth-secret&refresh_token=refresh-secret")
	for _, secret := range []string{"secret-value", "oauth-secret", "refresh-secret"} {
		if strings.Contains(got, secret) {
			t.Fatalf("redacted path exposed %q: %s", secret, got)
		}
	}
	if !strings.Contains(got, "token=%5Bredacted%5D") || !strings.Contains(got, "Code=%5Bredacted%5D") || !strings.Contains(got, "refresh_token=%5Bredacted%5D") || !strings.Contains(got, "lang=en") {
		t.Fatalf("redacted path = %q, want token removed and other query values preserved", got)
	}
}

func TestResolveDebugEnabledUsesDeclaredPrecedence(t *testing.T) {
	tests := []struct {
		name      string
		flagValue bool
		flagSet   bool
		mode      string
		envValue  string
		envSet    bool
		want      bool
	}{
		{name: "default disabled", mode: "production", want: false},
		{name: "debug mode defaults enabled", mode: "debug", want: true},
		{name: "debug false environment overrides mode", mode: "debug", envValue: "false", envSet: true, want: false},
		{name: "environment enables", mode: "production", envValue: "true", envSet: true, want: true},
		{name: "explicit false flag overrides environment", mode: "production", envValue: "true", envSet: true, flagSet: true, want: false},
		{name: "explicit true flag overrides environment", mode: "debug", envValue: "false", envSet: true, flagValue: true, flagSet: true, want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := resolveDebugEnabled(test.flagValue, test.flagSet, test.mode, test.envValue, test.envSet)
			if got != test.want {
				t.Fatalf("resolveDebugEnabled() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestSecurityReportStatusPageIsRegisteredAndPrivate(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	router := newAppTestRouter()
	setupWebRoutes(router)
	registered := false
	for _, route := range appTestRoutes(router) {
		if route.Method == http.MethodGet && route.Path == "/server/security/report/{tracking_id}" {
			registered = true
			break
		}
	}
	if !registered {
		t.Fatal("token-gated security report status route is not registered")
	}
	request := httptest.NewRequest(http.MethodGet, "/server/security/report/sec_0123456789abcdef?token=secret-value", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown report status = %d, want 404", response.Code)
	}
	if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("status page privacy headers = cache %q, referrer %q", response.Header().Get("Cache-Control"), response.Header().Get("Referrer-Policy"))
	}
	if strings.Contains(response.Body.String(), "secret-value") {
		t.Fatal("status response exposed the one-shot query token")
	}
}

func TestRegisteredServerPagesConformToDocumentShell(t *testing.T) {
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	loadMainFixture(t)
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "page-conformance.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("open page conformance database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure page conformance database schema: %v", err)
	}
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatalf("create page conformance token manager: %v", err)
	}
	server.SetTokenManager(manager, "test_owner", "8760h")
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, false, 120, time.Minute)
	setupWebRoutes(router)
	router.GET("/__test/internal-error", server.ServeInternalError)
	routes := appTestRoutes(router)
	pages := []struct {
		path   string
		status int
	}{
		{path: "/", status: http.StatusOK},
		{path: "/browse", status: http.StatusOK},
		{path: "/search", status: http.StatusOK},
		{path: "/random", status: http.StatusOK},
		{path: "/categories", status: http.StatusOK},
		{path: "/categories/test", status: http.StatusOK},
		{path: "/server/about", status: http.StatusOK},
		{path: "/server/help", status: http.StatusOK},
		{path: "/server/healthz", status: http.StatusServiceUnavailable},
		{path: "/server/privacy", status: http.StatusOK},
		{path: "/server/terms", status: http.StatusOK},
		{path: "/server/dpo", status: http.StatusOK},
		{path: "/server/contact", status: http.StatusOK},
		{path: "/server/security", status: http.StatusOK},
		{path: "/server/security/policy", status: http.StatusOK},
		{path: "/server/security/thanks", status: http.StatusOK},
		{path: "/server/security/report/sec_0123456789abcdef?token=invalid", status: http.StatusNotFound},
		{path: "/server/help/mcp", status: http.StatusOK},
		{path: "/server/preferences", status: http.StatusOK},
		{path: "/server/preferences/tokens", status: http.StatusOK},
		{path: "/server/preferences/sync", status: http.StatusOK},
		{path: "/server/docs/swagger", status: http.StatusOK},
		{path: "/server/docs/graphql", status: http.StatusOK},
		{path: "/missing-page", status: http.StatusNotFound},
		{path: "/__test/internal-error", status: http.StatusInternalServerError},
	}
	for _, page := range pages {
		t.Run(page.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, page.path, nil)
			request.Header.Set("Accept", "text/html")
			router.ServeHTTP(response, request)
			if response.Code != page.status {
				t.Fatalf("GET %s status = %d, want %d: %s", page.path, response.Code, page.status, response.Body.String())
			}
			doc, err := html.Parse(strings.NewReader(response.Body.String()))
			if err != nil {
				t.Fatalf("parse rendered HTML: %v", err)
			}
			mains, headings := 0, 0
			breadcrumbs := 0
			var breadcrumbHrefs []string
			var firstLinks []string
			var nodes []*html.Node
			var visit func(*html.Node)
			visit = func(node *html.Node) {
				nodes = append(nodes, node)
				if node.Type == html.ElementNode {
					switch node.Data {
					case "main":
						mains++
					case "h1":
						headings++
					case "nav":
						if strings.Contains(" "+nodeAttribute(node, "class")+" ", " breadcrumb ") {
							breadcrumbs++
						}
					case "a":
						href := nodeAttribute(node, "href")
						if hasAncestorClass(node, "breadcrumb") {
							breadcrumbHrefs = append(breadcrumbHrefs, href)
						}
						if strings.HasPrefix(href, "/") && !strings.HasPrefix(href, "//") {
							parsed, parseErr := url.Parse(href)
							if parseErr != nil || !registeredRouteMatches(routes, parsed.Path) {
								t.Errorf("%s contains an internal link without a registered route: %q", page.path, href)
							}
						}
						if len(firstLinks) < 2 {
							class := ""
							for _, attr := range node.Attr {
								if attr.Key == "class" {
									class = attr.Val
								}
							}
							firstLinks = append(firstLinks, class)
						}
					}
				}
				for _, attr := range node.Attr {
					if attr.Key == "style" || strings.HasPrefix(strings.ToLower(attr.Key), "on") {
						t.Errorf("%s contains forbidden %s attribute", page.path, attr.Key)
					}
				}
				if node.Data == "img" {
					found := false
					for _, attr := range node.Attr {
						found = found || attr.Key == "alt"
					}
					if !found {
						t.Errorf("%s contains an image without alt text", page.path)
					}
				}
				if node.Data == "style" {
					t.Errorf("%s contains a style element", page.path)
				}
				if node.Data == "script" {
					hasSource, isJSONLD := false, false
					for _, attr := range node.Attr {
						hasSource = hasSource || attr.Key == "src"
						isJSONLD = isJSONLD || (attr.Key == "type" && attr.Val == "application/ld+json")
					}
					if !hasSource && !isJSONLD && strings.TrimSpace(nodeText(node)) != "" {
						t.Errorf("%s contains an executable inline script", page.path)
					}
				}
				for child := node.FirstChild; child != nil; child = child.NextSibling {
					visit(child)
				}
			}
			visit(doc)
			if mains != 1 || headings != 1 {
				t.Errorf("%s document has %d main elements and %d h1 headings; want exactly one each", page.path, mains, headings)
			}
			if len(firstLinks) < 2 || firstLinks[0] != "skip-link" || firstLinks[1] != "skip-link" {
				t.Errorf("%s does not place both skip links before navigation: %v", page.path, firstLinks)
			}
			wantBreadcrumbs := 0
			if strings.HasPrefix(page.path, "/server/help/") || strings.HasPrefix(page.path, "/server/preferences/") {
				wantBreadcrumbs = 1
			}
			if strings.HasPrefix(page.path, "/server/help") || strings.HasPrefix(page.path, "/server/preferences") {
				if breadcrumbs != wantBreadcrumbs {
					t.Errorf("%s breadcrumb count = %d, want %d", page.path, breadcrumbs, wantBreadcrumbs)
				}
				if wantBreadcrumbs == 1 {
					wantHub := "/server/help"
					if strings.HasPrefix(page.path, "/server/preferences/") {
						wantHub = "/server/preferences"
					}
					if len(breadcrumbHrefs) != 1 || breadcrumbHrefs[0] != wantHub {
						t.Errorf("%s breadcrumb links = %v, want one link to %s", page.path, breadcrumbHrefs, wantHub)
					}
				}
			}
			for _, node := range nodes {
				if node.Type != html.ElementNode {
					continue
				}
				switch node.Data {
				case "form":
					if strings.EqualFold(nodeAttribute(node, "method"), http.MethodPost) {
						// The token is a hidden input, checked below to avoid accepting text-only forms.
						hasCSRF := false
						for child := node.FirstChild; child != nil; child = child.NextSibling {
							walkHTML(child, func(descendant *html.Node) {
								if descendant.Type == html.ElementNode && descendant.Data == "input" && nodeAttribute(descendant, "name") == "csrf_token" {
									hasCSRF = true
								}
							})
						}
						if !hasCSRF {
							t.Errorf("%s has a POST form without csrf_token", page.path)
						}
					}
				case "input", "select", "textarea":
					controlType := strings.ToLower(nodeAttribute(node, "type"))
					if controlType == "hidden" {
						continue
					}
					if (controlType == "submit" || controlType == "button" || controlType == "reset") && nodeAttribute(node, "value") != "" {
						continue
					}
					id, name := nodeAttribute(node, "id"), nodeAttribute(node, "name")
					labeled := false
					for _, candidate := range nodes {
						if candidate.Type == html.ElementNode && candidate.Data == "label" {
							labeled = labeled || (id != "" && nodeAttribute(candidate, "for") == id) || isDescendant(candidate, node)
						}
					}
					if !labeled {
						t.Errorf("%s has unlabeled %s control %q", page.path, node.Data, name)
					}
				case "button":
					if strings.TrimSpace(nodeText(node)) == "" && nodeAttribute(node, "aria-label") == "" {
						t.Errorf("%s has a button without an accessible label", page.path)
					}
				case "table":
					hasHead := false
					hasCaption := false
					validHeaders := true
					for previous := node.PrevSibling; previous != nil; previous = previous.PrevSibling {
						if previous.Type == html.TextNode && strings.TrimSpace(previous.Data) == "" {
							continue
						}
						hasCaption = previous.Type == html.ElementNode && (previous.Data == "h2" || previous.Data == "h3" || previous.Data == "h4")
						break
					}
					for child := node.FirstChild; child != nil; child = child.NextSibling {
						hasHead = hasHead || (child.Type == html.ElementNode && child.Data == "thead")
						hasCaption = hasCaption || (child.Type == html.ElementNode && child.Data == "caption")
						if child.Type == html.ElementNode && child.Data == "thead" {
							walkHTML(child, func(header *html.Node) {
								if header.Type == html.ElementNode && header.Data == "th" && nodeAttribute(header, "scope") != "col" {
									validHeaders = false
								}
							})
						}
					}
					for ancestor := node.Parent; ancestor != nil && !hasCaption; ancestor = ancestor.Parent {
						walkHTML(ancestor, func(candidate *html.Node) {
							if candidate.Type == html.ElementNode && (candidate.Data == "h2" || candidate.Data == "h3" || candidate.Data == "h4") {
								hasCaption = true
							}
						})
					}
					if !hasHead || !hasAncestorClass(node, "table-wrapper") || !hasCaption || !validHeaders {
						t.Errorf("%s has a table without thead, caption, scoped headers or .table-wrapper", page.path)
					}
				}
			}
		})
	}
}

func nodeAttribute(node *html.Node, name string) string {
	for _, attr := range node.Attr {
		if attr.Key == name {
			return attr.Val
		}
	}
	return ""
}

func nodeText(node *html.Node) string {
	var value strings.Builder
	walkHTML(node, func(current *html.Node) {
		if current.Type == html.TextNode {
			value.WriteString(current.Data)
		}
	})
	return value.String()
}

func walkHTML(node *html.Node, visit func(*html.Node)) {
	visit(node)
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		walkHTML(child, visit)
	}
}

func isDescendant(parent, child *html.Node) bool {
	for current := child.Parent; current != nil; current = current.Parent {
		if current == parent {
			return true
		}
	}
	return false
}

func hasAncestorClass(node *html.Node, class string) bool {
	for current := node.Parent; current != nil; current = current.Parent {
		for _, candidate := range strings.Fields(nodeAttribute(current, "class")) {
			if candidate == class {
				return true
			}
		}
	}
	return false
}

func registeredRouteMatches(routes []appTestRoute, requested string) bool {
	requestedParts := strings.Split(strings.Trim(requested, "/"), "/")
	for _, route := range routes {
		if route.Method != http.MethodGet && route.Method != http.MethodHead {
			continue
		}
		patternParts := strings.Split(strings.Trim(route.Path, "/"), "/")
		matched := true
		for index, part := range patternParts {
			if strings.HasPrefix(part, "*") {
				break
			}
			isParameter := strings.HasPrefix(part, ":") || strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}")
			if index >= len(requestedParts) || (!isParameter && part != requestedParts[index]) {
				matched = false
				break
			}
		}
		if matched && (len(patternParts) == len(requestedParts) || (len(patternParts) > 0 && strings.HasPrefix(patternParts[len(patternParts)-1], "*"))) {
			return true
		}
	}
	return false
}

func TestMaintenanceModePreservesHealthNegotiation(t *testing.T) {
	previousConfig := cfg
	previousChecks := server.HealthSnapshot().Checks
	t.Cleanup(func() { cfg = previousConfig })
	t.Cleanup(func() {
		server.SetHealthChecks(previousChecks.Database, previousChecks.Cache, previousChecks.Disk, previousChecks.Scheduler)
	})
	cfg = &config.ServerConfig{Server: config.ServerSettings{Maintenance: config.MaintenanceConfig{Enabled: true}}}
	t.Cleanup(func() { server.SetHealthOperationalState("", false, nil) })
	server.SetHealthChecks("ok", "ok", "ok", "ok")

	for _, path := range []string{"/server/healthz", "/healthz", "/api/v1/server/healthz", "/api/healthz", "/api/v1/server/healthz.txt", "/api/healthz.txt"} {
		if !isHealthRequestPath(path) {
			t.Errorf("isHealthRequestPath(%q) = false", path)
		}
	}

	router := newAppTestRouter()
	router.Use(maintenanceModeMiddleware())
	router.GET("/server/healthz", server.ServeHealth)
	router.GET("/ping", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	router.POST("/write", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	router.POST("/api/graphql", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	router.POST("/api/mcp", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	jsonRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	jsonRequest.Header.Set("Accept", "application/json")
	jsonResponse := httptest.NewRecorder()
	router.ServeHTTP(jsonResponse, jsonRequest)
	if jsonResponse.Code != http.StatusServiceUnavailable || !strings.Contains(jsonResponse.Body.String(), `"status":"maintenance"`) || strings.Contains(jsonResponse.Body.String(), "SERVICE_UNAVAILABLE") {
		t.Fatalf("maintenance health JSON status=%d body=%s", jsonResponse.Code, jsonResponse.Body.String())
	}

	textRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	textRequest.Header.Set("Accept", "text/plain")
	textResponse := httptest.NewRecorder()
	router.ServeHTTP(textResponse, textRequest)
	if textResponse.Code != http.StatusServiceUnavailable || !strings.Contains(textResponse.Body.String(), "Status: Maintenance in Progress") {
		t.Fatalf("maintenance health text status=%d body=%s", textResponse.Code, textResponse.Body.String())
	}
	readResponse := httptest.NewRecorder()
	router.ServeHTTP(readResponse, httptest.NewRequest(http.MethodGet, "/ping", nil))
	if readResponse.Code != http.StatusNoContent {
		t.Fatalf("maintenance read request status=%d, want 204", readResponse.Code)
	}
	writeResponse := httptest.NewRecorder()
	router.ServeHTTP(writeResponse, httptest.NewRequest(http.MethodPost, "/write", nil))
	if writeResponse.Code != http.StatusServiceUnavailable || writeResponse.Header().Get("X-Maintenance-Mode") != "true" || writeResponse.Header().Get("X-Maintenance-Reason") != "operator_maintenance" {
		t.Fatalf("maintenance write response status=%d headers=%v body=%s", writeResponse.Code, writeResponse.Header(), writeResponse.Body.String())
	}
	for _, test := range []struct {
		path string
		body string
		want int
	}{
		{path: "/api/graphql", body: `{"query":"{ stats { total } }"}`, want: http.StatusNoContent},
		{path: "/api/graphql", body: `{"query":"mutation { deleteJokes }"}`, want: http.StatusServiceUnavailable},
		{path: "/api/mcp", body: `{"jsonrpc":"2.0","method":"resources/read","id":1}`, want: http.StatusNoContent},
		{path: "/api/mcp", body: `{"jsonrpc":"2.0","method":"tools/call","id":1}`, want: http.StatusServiceUnavailable},
	} {
		request := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader(test.body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != test.want {
			t.Errorf("maintenance POST %s with %s returned %d, want %d", test.path, test.body, response.Code, test.want)
		}
	}

	cfg.Server.Maintenance.Enabled = false
	server.SetHealthOperationalState("maintenance", false, nil)
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ping", nil))
	if health := server.HealthSnapshot(); health.Status == "maintenance" {
		t.Fatalf("normal request did not clear stale maintenance state: %+v", health)
	}
}

func TestReadOnlyMaintenanceRequestValidation(t *testing.T) {
	for _, test := range []struct {
		name   string
		method string
		path   string
		body   string
		want   bool
	}{
		{name: "read", method: http.MethodGet, path: "/jokes", want: true},
		{name: "head", method: http.MethodHead, path: "/jokes", want: true},
		{name: "options", method: http.MethodOptions, path: "/api/graphql", want: true},
		{name: "ordinary post", method: http.MethodPost, path: "/jokes", body: `{}`, want: false},
		{name: "query shorthand", method: http.MethodPost, path: "/api/v1/server/graphql", body: `{"query":"{ stats { total } }"}`, want: true},
		{name: "commented query", method: http.MethodPost, path: "/api/graphql", body: "{\"query\":\"# report\\nquery\\nStats { stats { total } }\"}", want: true},
		{name: "mutation", method: http.MethodPost, path: "/api/graphql", body: `{"query":"mutation { change }"}`, want: false},
		{name: "subscription", method: http.MethodPost, path: "/api/graphql", body: `{"query":"subscription { changes }"}`, want: false},
		{name: "multiple selected operations", method: http.MethodPost, path: "/api/graphql", body: `{"query":"query One { stats { total } } query Two { stats { total } }","operationName":"One"}`, want: false},
		{name: "invalid GraphQL JSON", method: http.MethodPost, path: "/api/graphql", body: `{"query":`, want: false},
		{name: "oversized GraphQL body", method: http.MethodPost, path: "/api/graphql", body: strings.Repeat(" ", 64*1024+1), want: false},
		{name: "MCP resource read", method: http.MethodPost, path: "/api/mcp", body: `{"method":"resources/read"}`, want: true},
		{name: "MCP tool call", method: http.MethodPost, path: "/mcp", body: `{"method":"tools/call"}`, want: false},
		{name: "invalid MCP JSON", method: http.MethodPost, path: "/mcp", body: `{`, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			if got := isReadOnlyMaintenanceRequest(request); got != test.want {
				t.Errorf("isReadOnlyMaintenanceRequest() = %t, want %t", got, test.want)
			}
		})
	}
	if isReadOnlyMaintenanceRequest(&http.Request{Method: http.MethodPost, URL: &url.URL{Path: "/api/mcp"}}) {
		t.Fatal("read-only classifier accepted a POST without a body")
	}
}

func TestPrintHelpDocumentsCLIOptions(t *testing.T) {
	originalLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = originalLanguage })
	originalArgs := os.Args
	os.Args = []string{"/tmp/renamed-jokes"}
	t.Cleanup(func() { os.Args = originalArgs })
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	printHelp()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = original
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"renamed-jokes", "Usage:", "renamed-jokes [flags]", "-h, --help", "-v, --version", "--maintenance", "pgp, security, secret, token, data, compliance", "--update", "65", "66", "69", "74", "75", "77", "78"} {
		if !strings.Contains(string(output), want) {
			t.Errorf("printHelp() output missing %q", want)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(string(output)), "unusable configuration") {
		t.Errorf("printHelp() does not end with its exit-code block: %s", output)
	}
}

func TestCommandHelpListsAIUpdateAndMaintenanceChoices(t *testing.T) {
	originalLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = originalLanguage })
	updateOutput := captureStdout(t, func() { printUpdateHelp() })
	if !strings.Contains(updateOutput, "stable, beta, or devel") || strings.Contains(updateOutput, "daily") {
		t.Fatalf("update help does not match the supported branches: %s", updateOutput)
	}
	maintenanceOutput := captureStdout(t, func() { printMaintenanceHelp() })
	for _, command := range []string{"backup", "restore", "update", "mode", "setup", "config show", "pgp", "security", "secret", "token", "data", "compliance", "scheduler", "email", "tor"} {
		if !strings.Contains(maintenanceOutput, command) {
			t.Errorf("maintenance help omits %q: %s", command, maintenanceOutput)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(maintenanceOutput), "unusable configuration") {
		t.Errorf("maintenance help does not end with its exit-code block: %s", maintenanceOutput)
	}
	serviceOutput := captureStdout(t, func() { printServiceHelp() })
	if !strings.HasSuffix(strings.TrimSpace(serviceOutput), "permission denied") {
		t.Errorf("service help does not end with its exit-code block: %s", serviceOutput)
	}
	shellOutput := captureStdout(t, func() { handleShellCommand([]string{"help"}) })
	if !strings.HasSuffix(strings.TrimSpace(shellOutput), "74 I/O error (the output could not be written)") {
		t.Errorf("shell help does not end with its output-error code: %s", shellOutput)
	}
}

func TestCLIExitErrorsUseStderrFormat(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	tests := []struct {
		name         string
		message      string
		includeUsage bool
		want         string
	}{
		{name: "runtime", message: "startup failed", want: "renamed-jokes: startup failed\n"},
		{name: "usage", message: "invalid option", includeUsage: true, want: "renamed-jokes: invalid option\n" + serverTF("usage_hint", map[string]string{"binary": "renamed-jokes"}) + "\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			writeCLIExitError(&output, "renamed-jokes", test.message, test.includeUsage)
			if got := output.String(); got != test.want {
				t.Errorf("writeCLIExitError() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCommandHelpPreScan(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{args: []string{"--service", "--help"}, want: "service"},
		{args: []string{"--maintenance", "help"}, want: "maintenance"},
		{args: []string{"--update", "-h"}, want: "update"},
		{args: []string{"--shell", "help"}, want: "shell"},
	} {
		got, ok := commandHelp(test.args, "shell", "service", "maintenance", "update")
		if !ok || got != test.want {
			t.Errorf("commandHelp(%v) = %q, %t; want %q, true", test.args, got, ok, test.want)
		}
	}
	if _, ok := commandHelp([]string{"--help"}, "shell", "service", "maintenance", "update"); ok {
		t.Fatal("commandHelp treated plain --help as command help")
	}
}

func TestValidateLongFlagForms(t *testing.T) {
	flags := flag.NewFlagSet("server", flag.ContinueOnError)
	flags.String("lang", "", "")
	flags.String("config", "", "")
	flags.Bool("help", false, "")
	flags.Bool("h", false, "")
	flags.Bool("version", false, "")
	flags.Bool("v", false, "")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "long form", args: []string{"--lang", "es"}},
		{name: "short help", args: []string{"-h"}},
		{name: "short version", args: []string{"-v"}},
		{name: "dash-prefixed value", args: []string{"--config", "-lang"}},
		{name: "single-dash long form", args: []string{"-lang", "es"}, want: "single-dash form"},
		{name: "single-dash equals form", args: []string{"-lang=es"}, want: "single-dash form"},
		{name: "long short alias", args: []string{"--h"}, want: "unsupported short alias"},
		{name: "short alias value", args: []string{"-h=yes"}, want: "does not accept a value"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateLongFlagForms(flags, test.args)
			if test.want == "" && err != nil {
				t.Fatalf("validateLongFlagForms(%v) error = %v", test.args, err)
			}
			if test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Fatalf("validateLongFlagForms(%v) error = %v, want %q", test.args, err, test.want)
			}
		})
	}
}

func TestServerShellIntegration(t *testing.T) {
	t.Setenv("SHELL", "/bin/bash")
	initOutput := captureStdout(t, func() { handleShellCommand([]string{"init"}) })
	if !strings.Contains(initOutput, "--shell completions bash") {
		t.Fatalf("shell init output = %q", initOutput)
	}
	completionOutput := captureStdout(t, func() { handleShellCommand([]string{"completions", "bash"}) })
	for _, flagName := range []string{"--config", "--data", "--cache", "--backup", "--service", "--maintenance"} {
		if !strings.Contains(completionOutput, flagName) {
			t.Errorf("bash completions omit %s", flagName)
		}
	}
	for _, shell := range []string{"bash", "zsh", "fish", "powershell"} {
		output := captureStdout(t, func() { handleShellCommand([]string{"completions", shell}) })
		if !strings.Contains(output, "auto") || !strings.Contains(output, "on") || !strings.Contains(output, "off") {
			t.Errorf("%s completions omit --color values: %s", shell, output)
		}
	}
}

func TestEnsureRuntimeDirectoriesCreatesConfiguredPaths(t *testing.T) {
	for _, name := range []string{"CONFIG_DIR", "DATA_DIR", "CACHE_DIR", "LOG_DIR", "BACKUP_DIR", "PID_FILE"} {
		path := filepath.Join(t.TempDir(), name)
		if name == "PID_FILE" {
			path = filepath.Join(path, "jokes.pid")
		}
		t.Setenv(name, path)
	}
	if err := ensureRuntimeDirectories(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"CONFIG_DIR", "DATA_DIR", "CACHE_DIR", "LOG_DIR", "BACKUP_DIR"} {
		info, err := os.Stat(os.Getenv(name))
		if err != nil || !info.IsDir() {
			t.Errorf("%s path was not created as a directory: info=%v err=%v", name, info, err)
		}
	}
	if info, err := os.Stat(filepath.Dir(os.Getenv("PID_FILE"))); err != nil || !info.IsDir() {
		t.Errorf("PID parent path was not created: info=%v err=%v", info, err)
	}
}

func TestPrepareEarlyPrivateDirectories(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Windows ACL application is covered by the ACL command contract test")
	}
	configDir := filepath.Join(t.TempDir(), "config")
	dataDir := filepath.Join(t.TempDir(), "data")
	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("DATA_DIR", dataDir)
	if err := prepareEarlyPrivateDirectories(); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{
		filepath.Join(configDir, "server.d"), filepath.Join(configDir, "ssl"),
		filepath.Join(configDir, "tor"), filepath.Join(configDir, "i2p"), filepath.Join(dataDir, "assets"),
		filepath.Join(dataDir, "security"), filepath.Join(dataDir, "tor", "site"), filepath.Join(dataDir, "i2p", "site"),
	} {
		info, err := os.Stat(directory)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Errorf("private startup directory %s: info=%v err=%v", directory, info, err)
		}
	}
}

func TestEnsureContainerPathRootsMakesRuntimeRootsTraversable(t *testing.T) {
	root := t.TempDir()
	configDirectory := filepath.Join(root, "config", "jokes")
	dataDirectory := filepath.Join(root, "data", "jokes")
	if err := ensureContainerPathRoots([]string{filepath.Join(root, "config"), filepath.Join(root, "data")}, []string{configDirectory, dataDirectory}); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(root, "config"), filepath.Join(root, "data")} {
		info, err := os.Stat(directory)
		if err != nil || !info.IsDir() || info.Mode().Perm() != 0o755 {
			t.Errorf("container runtime root %s: info=%v err=%v; want directory mode 0755", directory, info, err)
		}
	}
}

func TestLoadJokesDatasetFallsBackToEmbeddedData(t *testing.T) {
	if err := loadJokesDataset(t.TempDir()); err != nil {
		t.Fatalf("load embedded dataset: %v", err)
	}
	if count := models.GetJokesCount(); count == 0 {
		t.Fatal("embedded dataset did not populate the joke store")
	}
}

func TestPrepareEarlyPrivateDirectoriesRepairsExistingAssetFiles(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Windows ACL application is covered by the ACL command contract test")
	}
	configDir := filepath.Join(t.TempDir(), "config")
	dataDir := filepath.Join(t.TempDir(), "data")
	assetDirectory := filepath.Join(dataDir, "assets")
	assetFile := filepath.Join(assetDirectory, "logo.svg")
	if err := os.MkdirAll(assetDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(assetDirectory, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(assetFile, []byte("<svg/>"), 0o666); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONFIG_DIR", configDir)
	t.Setenv("DATA_DIR", dataDir)
	if err := prepareEarlyPrivateDirectories(); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{assetDirectory: 0o700, assetFile: 0o600} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("mode for %s = %v, %v; want %04o", path, info, err, want)
		}
	}
}

func TestReadBackupAppSecrets(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "app_secrets.json")
	if err := os.WriteFile(filename, []byte(`{"installation_secret":"YWJj","csrf_token_secret":"ZGVm"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secrets, err := readBackupAppSecrets(filename)
	if err != nil || len(secrets) != 2 || secrets["installation_secret"] != "YWJj" {
		t.Fatalf("readBackupAppSecrets() = %#v, %v", secrets, err)
	}
	if err := os.WriteFile(filename, []byte(`{"installation_secret":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBackupAppSecrets(filename); err == nil {
		t.Fatal("readBackupAppSecrets accepted an empty secret value")
	}
	if _, err := readBackupAppSecrets(filepath.Join(t.TempDir(), "missing.json")); err != nil {
		t.Fatalf("readBackupAppSecrets(missing) = %v, want legacy archive compatibility", err)
	}
}

func TestBackupPasswordUsesEnvironmentBeforePrompt(t *testing.T) {
	t.Setenv(strings.ToUpper(ProjectName)+"_BACKUP_PASSWORD", "configured backup password")
	password, err := readBackupPassword()
	if err != nil || password != "configured backup password" {
		t.Fatalf("readBackupPassword() = %q, %v", password, err)
	}
}

func TestBackupTestPasswordReadsEnvironmentForEncryptedCandidates(t *testing.T) {
	t.Setenv(strings.ToUpper(ProjectName)+"_BACKUP_PASSWORD", "configured backup password")
	filename := filepath.Join(t.TempDir(), "encrypted-backup")
	if err := os.WriteFile(filename, []byte("BKUP1fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	password, err := backupTestPassword([]string{filename})
	if err != nil || password != "configured backup password" {
		t.Fatalf("backupTestPassword() = %q, %v, want environment password", password, err)
	}
}

func TestNewestFullBackupUsesDateAndModificationTieBreak(t *testing.T) {
	directory := t.TempDir()
	older := filepath.Join(directory, ProjectName+"_backup_2026-11-27.tar.gz")
	first := filepath.Join(directory, ProjectName+"_backup_2026-11-28_010000.tar.gz.enc")
	newer := filepath.Join(directory, ProjectName+"_backup_2026-11-28.tar.gz")
	for _, filename := range []string{older, first, newer, filepath.Join(directory, ProjectName+"_backup_latest.tar.gz")} {
		if err := os.WriteFile(filename, []byte("candidate"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	firstTime := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	newerTime := firstTime.Add(time.Minute)
	if err := os.Chtimes(first, firstTime, firstTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newer, newerTime, newerTime); err != nil {
		t.Fatal(err)
	}
	selected, err := newestFullBackup(directory)
	if err != nil || selected != newer {
		t.Fatalf("newestFullBackup() = %q, %v; want %q", selected, err, newer)
	}
}

func TestBackupDatabasePathExcludesRemoteDatabaseContents(t *testing.T) {
	for _, driver := range []string{"libsql", "turso"} {
		path, err := backupDatabasePath(&config.ServerConfig{Server: config.ServerSettings{Database: config.DatabaseConfig{Driver: driver, URL: "libsql://db.example.test"}}})
		if err != nil || path != "" {
			t.Errorf("backupDatabasePath(%q) = %q, %v; want excluded remote database", driver, path, err)
		}
	}
}

func TestRemoteRestoreKeyMaterialMismatch(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), "server.db")
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSecret(ctx, "installation_secret", "live-secret"); err != nil {
		t.Fatal(err)
	}
	pair, err := pgp.Generate("Jokes <security@example.test>", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetPGPMetadata(ctx, database.PGPKeyMetadata{Fingerprint: pair.Fingerprint, CreatedAt: pair.CreatedAt, ExpiresAt: pair.ExpiresAt}); err != nil {
		t.Fatal(err)
	}
	extracted := t.TempDir()
	securityDir := filepath.Join(extracted, "security")
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	publicPath := filepath.Join(securityDir, "pgp.pub.asc")
	if err := os.WriteFile(publicPath, pair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{"installation_secret": "live-secret"}
	if mismatch, reasons, err := remoteRestoreKeyMaterialMismatch(store, secrets, extracted); err != nil || mismatch || len(reasons) != 0 {
		t.Fatalf("matching key material = %t, %v, %v", mismatch, reasons, err)
	}
	secrets["installation_secret"] = "archive-secret"
	if mismatch, reasons, err := remoteRestoreKeyMaterialMismatch(store, secrets, extracted); err != nil || !mismatch || len(reasons) != 1 || reasons[0] != "installation_secret differs" {
		t.Fatalf("mismatched installation secret = %t, %v, %v", mismatch, reasons, err)
	}
	secrets["installation_secret"] = "live-secret"
	archivedPair, err := pgp.Generate("Jokes <archive@example.test>", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(publicPath, archivedPair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	if mismatch, reasons, err := remoteRestoreKeyMaterialMismatch(store, secrets, extracted); err != nil || !mismatch || len(reasons) != 1 || reasons[0] != "PGP fingerprint differs" {
		t.Fatalf("mismatched PGP fingerprint = %t, %v, %v", mismatch, reasons, err)
	}
}

func TestRemoteRestorePreservesLiveKeyMaterialAndAuditsMismatch(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.SetSecret(ctx, "installation_secret", "live-secret"); err != nil {
		t.Fatal(err)
	}
	livePair, err := pgp.Generate("Jokes <security@example.test>", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetPGPMetadata(ctx, database.PGPKeyMetadata{Fingerprint: livePair.Fingerprint, CreatedAt: livePair.CreatedAt, ExpiresAt: livePair.ExpiresAt}); err != nil {
		t.Fatal(err)
	}
	archivedPair, err := pgp.Generate("Jokes <archive@example.test>", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	extracted := t.TempDir()
	if err := os.WriteFile(filepath.Join(extracted, "secrets.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	securityDir := filepath.Join(extracted, "security")
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	archivedPublicPath := filepath.Join(securityDir, "pgp.pub.asc")
	if err := os.WriteFile(archivedPublicPath, archivedPair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	writer, err := auditlog.Open(auditPath, auditlog.AuditLogOptions{FileMode: 0o600})
	if err != nil {
		t.Fatal(err)
	}
	previousWriter := auditWriter
	previousConfig := cfg
	previousRuntime := runtimeConfig.Swap(nil)
	auditWriter = writer
	cfg = &config.ServerConfig{}
	t.Cleanup(func() {
		auditWriter = previousWriter
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
		_ = writer.Close()
	})

	preserved, reasons, err := preserveRemoteKeyMaterial(store, map[string]string{"installation_secret": "archive-secret"}, extracted)
	if err != nil || !preserved || len(reasons) != 2 {
		t.Fatalf("preserveRemoteKeyMaterial() = %t, %v, %v", preserved, reasons, err)
	}
	secret, exists, err := store.OptionalSecret(ctx, "installation_secret")
	if err != nil || !exists || secret != "live-secret" {
		t.Fatalf("live installation secret after restore check = %q, %t, %v", secret, exists, err)
	}
	metadata, err := store.PGPMetadata(ctx)
	if err != nil || metadata == nil || metadata.Fingerprint != livePair.Fingerprint {
		t.Fatalf("live PGP metadata after restore check = %+v, %v", metadata, err)
	}
	for _, filename := range []string{filepath.Join(extracted, "secrets.yml"), archivedPublicPath} {
		if _, err := os.Stat(filename); !os.IsNotExist(err) {
			t.Errorf("archived key material %s remains or stat failed: %v", filepath.Base(filename), err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	var event auditlog.Event
	if err := json.Unmarshal(bytes.TrimSpace(data), &event); err != nil {
		t.Fatalf("decode restore audit event: %v", err)
	}
	if event.Event != "restore.key_material_kept" || event.Category != "backup" || event.Severity != "warn" || event.Result != "success" {
		t.Fatalf("restore audit event = %+v", event)
	}
}

func TestRestoreAuthorizationUsesEmptySQLiteAndRootBranches(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "server.db")
	loaded := &config.ServerConfig{Server: config.ServerSettings{Database: config.DatabaseConfig{Driver: "sqlite", URL: filename}}}
	allowed, firstRun, requiresToken, err := restoreAuthorization(loaded)
	if err != nil || !allowed || !firstRun || requiresToken {
		t.Fatalf("restoreAuthorization(empty) = %t, %t, %t, %v", allowed, firstRun, requiresToken, err)
	}
	directory := filepath.Join(t.TempDir(), "directory")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := sqliteDatabaseEmpty(directory); err == nil {
		t.Fatal("sqliteDatabaseEmpty accepted a directory as a database")
	}
	if _, _, _, err := restoreAuthorization(nil); err == nil {
		t.Fatal("restoreAuthorization accepted a nil configuration")
	}
}

func TestRestoreRequiresConfirmationForRootOnFirstRun(t *testing.T) {
	for _, test := range []struct {
		name              string
		implicitSelection bool
		systemMode        bool
		want              bool
	}{
		{name: "first-run root with explicit archive", systemMode: true, want: true},
		{name: "root with explicit archive", systemMode: true, want: true},
		{name: "user with explicit archive", want: false},
		{name: "user with implicit archive", implicitSelection: true, want: true},
		{name: "root with implicit archive", implicitSelection: true, systemMode: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := restoreRequiresConfirmation(test.implicitSelection, test.systemMode); got != test.want {
				t.Fatalf("restoreRequiresConfirmation(%t, %t) = %t, want %t", test.implicitSelection, test.systemMode, got, test.want)
			}
		})
	}
}

func TestBackupTLSReferencesAndServiceDataPaths(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CONFIG_DIR", configDir)
	sslDir := filepath.Join(configDir, "ssl")
	if err := os.MkdirAll(sslDir, 0o700); err != nil {
		t.Fatal(err)
	}
	managedCert := filepath.Join(sslDir, "managed.pem")
	externalCert := filepath.Join(t.TempDir(), "certificate.pem")
	externalKey := filepath.Join(t.TempDir(), "private-key.pem")
	for _, path := range []string{managedCert, externalCert, externalKey} {
		if err := os.WriteFile(path, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := backupReferencedTLSFiles(&config.ServerConfig{Server: config.ServerSettings{SSL: config.SSLConfig{Cert: managedCert, Key: externalKey}}})
	if err != nil || len(files) != 1 || files[0] != externalKey {
		t.Fatalf("backupReferencedTLSFiles() = %v, %v", files, err)
	}
	if _, err := backupReferencedTLSFiles(&config.ServerConfig{Server: config.ServerSettings{SSL: config.SSLConfig{Cert: filepath.Join(t.TempDir(), "missing.pem")}}}); err == nil {
		t.Fatal("backupReferencedTLSFiles accepted a missing certificate")
	}
	if files, err := backupReferencedTLSFiles(nil); err != nil || len(files) != 0 {
		t.Fatalf("backupReferencedTLSFiles(nil) = %v, %v", files, err)
	}

	root := t.TempDir()
	for _, name := range []string{"CONFIG_DIR", "DATA_DIR", "CACHE_DIR", "LOG_DIR", "BACKUP_DIR"} {
		directory := filepath.Join(root, name, paths.GetInternalName())
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, directory)
	}
	t.Setenv("PID_FILE", filepath.Join(root, "run", paths.GetInternalName()+".pid"))
	if err := validateServiceDataPaths(); err != nil {
		t.Fatalf("validateServiceDataPaths() = %v", err)
	}
	directories, err := serviceDataPaths()
	if err != nil || len(directories) == 0 {
		t.Fatalf("serviceDataPaths() = %v, %v", directories, err)
	}
	if confirmRestore() || confirmServiceUninstall() {
		t.Fatal("non-interactive confirmation unexpectedly approved destructive operation")
	}
	if _, err := readSecretPrompt("unused"); err == nil {
		t.Fatal("readSecretPrompt accepted a non-interactive terminal")
	}
}

func TestGuaranteedRecoverySanitizesPanics(t *testing.T) {
	var logs bytes.Buffer
	previousLogWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogWriter) })
	for _, tc := range []struct {
		name   string
		header string
		want   string
	}{
		{"api response is JSON", "application/json", `"error":"SERVER_ERROR"`},
		{"browser response is HTML", "text/html", "Something went wrong"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := newAppTestRouter()
			if err := server.InitTemplates(); err != nil {
				t.Fatalf("InitTemplates() error = %v", err)
			}
			router.Use(guaranteedRecovery())
			router.GET("/", func(*server.RequestContext) { panic("private panic detail token=panic-secret") })
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.Header.Set("Accept", tc.header)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500", response.Code)
			}
			if !strings.Contains(response.Body.String(), tc.want) || strings.Contains(response.Body.String(), "private panic detail") {
				t.Fatalf("panic response was not sanitized: %s", response.Body.String())
			}
		})
	}
	if strings.Contains(logs.String(), "panic-secret") {
		t.Fatalf("panic log exposed a credential: %s", logs.String())
	}
}

func TestRecoveryFallbackUsesFixedEnglishJSONMessage(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/v1/failure?lang=fr", nil)
	request.Header.Set("Accept", "application/json")
	request.AddCookie(&http.Cookie{Name: "lang", Value: "de"})
	response := httptest.NewRecorder()

	writeRecoveryFallback(response, request)

	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(response.Body.String(), `"message":"Internal Server Error"`) || strings.Contains(response.Body.String(), "Le serveur n’a pas pu traiter cette demande.") {
		t.Fatalf("recovery fallback did not keep its fixed English message: %s", response.Body.String())
	}
}

func TestMaintenanceModeMiddleware(t *testing.T) {
	original := cfg
	previousChecks := server.HealthSnapshot().Checks
	cfg = &config.ServerConfig{}
	cfg.Server.Maintenance.Enabled = true
	t.Cleanup(func() { cfg = original })
	t.Cleanup(func() {
		server.SetHealthChecks(previousChecks.Database, previousChecks.Cache, previousChecks.Disk, previousChecks.Scheduler)
	})
	t.Cleanup(func() { server.SetHealthOperationalState("", false, nil) })
	server.SetHealthChecks("ok", "ok", "ok", "ok")
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}

	for _, tc := range []struct {
		name, path, accept, method, expected string
		wantStatus                           int
	}{
		{name: "HTML read page", path: "/", accept: "text/html", method: http.MethodGet, expected: "served", wantStatus: http.StatusOK},
		{name: "API read request", path: "/api/v1/jokes", accept: "application/json", method: http.MethodGet, expected: "served", wantStatus: http.StatusOK},
		{name: "API write request", path: "/api/v1/jokes", accept: "application/json", method: http.MethodPost, expected: `"error":"MAINTENANCE"`, wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := newAppTestRouter()
			router.Use(maintenanceModeMiddleware())
			router.GET("/", func(c *server.RequestContext) { c.String(http.StatusOK, "served") })
			router.GET("/api/v1/jokes", func(c *server.RequestContext) { c.String(http.StatusOK, "served") })
			router.POST("/api/v1/jokes", func(c *server.RequestContext) { c.String(http.StatusOK, "served") })
			request := httptest.NewRequest(tc.method, tc.path, nil)
			request.Header.Set("Accept", tc.accept)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", response.Code, tc.wantStatus)
			}
			if tc.method == http.MethodPost && response.Header().Get("Retry-After") != "30" {
				t.Errorf("Retry-After = %q, want 30", response.Header().Get("Retry-After"))
			}
			if !strings.Contains(response.Body.String(), tc.expected) {
				t.Errorf("response body does not contain %q: %s", tc.expected, response.Body.String())
			}
		})
	}
}

func TestRetainRestartRequiredSettingsTracksPendingAndRevertedValues(t *testing.T) {
	baseline := config.DefaultConfig()
	baseline.Server.Port = "8080"
	baseline.Server.Address = "127.0.0.1"
	setRestartRequiredBaseline(baseline)
	t.Cleanup(func() { setRestartRequiredBaseline(config.DefaultConfig()) })

	previous := *baseline
	wanted := *baseline
	wanted.Server.Mode = "debug"
	wanted.Server.Port = "9090"
	wanted.Server.SSL.Cert = "new-cert.pem"
	wanted.Server.SSL.LetsEncrypt.Enabled = true
	changed := retainRestartRequiredSettings(&previous, &wanted)
	if strings.Join(changed, ",") != "server.mode,server.port,server.ssl.cert" {
		t.Fatalf("restart-required settings = %v", changed)
	}
	if wanted.Server.Mode != baseline.Server.Mode || wanted.Server.Port != baseline.Server.Port || wanted.Server.SSL.Cert != baseline.Server.SSL.Cert {
		t.Fatal("restart-only settings were applied before restart")
	}
	if !wanted.Server.SSL.LetsEncrypt.Enabled {
		t.Fatal("Let's Encrypt runtime setting was incorrectly treated as restart-only")
	}

	previous = wanted
	reverted := *baseline
	changed = retainRestartRequiredSettings(&previous, &reverted)
	if changed == nil || len(changed) != 0 {
		t.Fatalf("reverted restart settings should clear pending state, got %v", changed)
	}
	if settings := restartRequiredSettings(); len(settings) != 0 {
		t.Fatalf("pending restart settings remain after revert: %v", settings)
	}
}

func TestRetainRestartRequiredDirectorySettings(t *testing.T) {
	baseline := config.DefaultConfig()
	baseline.ConfigDir.Dir = "/config/current"
	baseline.Data.Dir = "/data/current"
	baseline.Server.Cache.Dir = "/cache/current"
	baseline.Server.Logs.Dir = "/logs/current"
	baseline.Server.Backup.Dir = "/backup/current"
	setRestartRequiredBaseline(baseline)
	t.Cleanup(func() { setRestartRequiredBaseline(config.DefaultConfig()) })

	previous := *baseline
	wanted := *baseline
	wanted.ConfigDir.Dir = "/config/next"
	wanted.Data.Dir = "/data/next"
	wanted.Server.Cache.Dir = "/cache/next"
	wanted.Server.Logs.Dir = "/logs/next"
	wanted.Server.Backup.Dir = "/backup/next"
	changed := retainRestartRequiredSettings(&previous, &wanted)
	wantSettings := "backup.dir,cache.dir,config.dir,data.dir,logging.dir"
	if got := strings.Join(changed, ","); got != wantSettings {
		t.Fatalf("restart-required directory settings = %q, want %q", got, wantSettings)
	}
	if wanted.ConfigDir.Dir != baseline.ConfigDir.Dir || wanted.Data.Dir != baseline.Data.Dir ||
		wanted.Server.Cache.Dir != baseline.Server.Cache.Dir || wanted.Server.Logs.Dir != baseline.Server.Logs.Dir ||
		wanted.Server.Backup.Dir != baseline.Server.Backup.Dir {
		t.Fatal("restart-required directory settings were applied before restart")
	}

	previous = wanted
	reverted := *baseline
	if changed := retainRestartRequiredSettings(&previous, &reverted); changed == nil || len(changed) != 0 {
		t.Fatalf("reverted directory settings should clear pending state, got %v", changed)
	}
	if settings := restartRequiredSettings(); len(settings) != 0 {
		t.Fatalf("pending restart settings remain after directory revert: %v", settings)
	}
}

func TestTLSManagerConfigKeepsACMEOptIn(t *testing.T) {
	tests := []struct {
		name        string
		port        string
		sslEnabled  bool
		acmeEnabled bool
		wantTLS     bool
	}{
		{name: "https port does not enable ACME", port: "443", wantTLS: true},
		{name: "configured TLS does not enable ACME", port: "8443", sslEnabled: true, wantTLS: true},
		{name: "explicit ACME remains enabled", port: "80,443", acmeEnabled: true, wantTLS: true},
		{name: "plain HTTP remains disabled", port: "8080"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configuration := config.DefaultConfig()
			configuration.Server.Port = test.port
			configuration.Server.SSL.Enabled = test.sslEnabled
			configuration.Server.SSL.LetsEncrypt.Enabled = test.acmeEnabled
			managerConfig, err := scheduledTLSManagerConfig(configuration, t.TempDir())
			if err != nil {
				t.Fatalf("scheduledTLSManagerConfig() error = %v", err)
			}
			if managerConfig.Enabled != test.wantTLS || managerConfig.LetsEncrypt.Enabled != test.acmeEnabled {
				t.Fatalf("TLS manager config = %+v, want TLS=%t ACME=%t", managerConfig, test.wantTLS, test.acmeEnabled)
			}
			if configuration.Server.SSL.LetsEncrypt.Enabled != test.acmeEnabled {
				t.Fatal("TLS manager config mutated configured ACME enablement")
			}
		})
	}
}

func TestProbeConfiguredHealthOverHTTP(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/prefix/server/healthz" {
			t.Errorf("health path = %q", request.URL.Path)
		}
		if request.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", request.Header.Get("Accept"))
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"status":"healthy"}`))
	}))
	defer probe.Close()
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(probe.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	status, err := probeConfiguredHealth(portText, "/prefix", false)
	if err != nil || status != "healthy" {
		t.Fatalf("probeConfiguredHealth() = (%q, %v), want healthy", status, err)
	}
}

func TestStartupColorAndEmojiPriority(t *testing.T) {
	previous := colorFlag
	t.Cleanup(func() { colorFlag = previous })
	t.Setenv("NO_COLOR", "1")
	terminal := display.DisplayEnv{IsTerminal: true, TerminalType: "xterm"}
	configuration := &config.ServerConfig{}
	configuration.Output.Color, configuration.Output.ColorSet = true, true
	configuration.Output.Emoji, configuration.Output.EmojiSet = true, true
	if startupColorEnabled(configuration, terminal) {
		t.Fatal("NO_COLOR must disable configured color")
	}
	if startupEmojiEnabled(configuration, terminal) {
		t.Fatal("NO_COLOR must disable configured emojis")
	}
	t.Setenv("NO_COLOR", "")
	if !startupColorEnabled(configuration, terminal) || !startupEmojiEnabled(configuration, terminal) {
		t.Fatal("configured color and emojis should apply when NO_COLOR is unset")
	}
	configuration.Output.EmojiSet = true
	configuration.Output.Emoji = false
	if startupEmojiEnabled(configuration, terminal) {
		t.Fatal("explicit emoji false should disable emojis")
	}
	if startupEmojiEnabled(configuration, display.DisplayEnv{IsTerminal: true, TerminalType: "dumb"}) {
		t.Fatal("TERM=dumb must disable emojis")
	}
	colorFlag = "yes"
	if !startupColorEnabled(nil, display.DisplayEnv{IsTerminal: true, TerminalType: "dumb"}) {
		t.Fatal("explicit --color=yes should enable color on a terminal even when TERM=dumb")
	}
	t.Setenv("NO_COLOR", "1")
	if startupColorEnabled(nil, terminal) {
		t.Fatal("explicit --color=yes must not override NO_COLOR")
	}
	colorFlag = "no"
	if startupColorEnabled(nil, terminal) {
		t.Fatal("explicit --color=no should disable color")
	}
	t.Setenv("NO_COLOR", "")
	for _, value := range []string{"on", "true", "enable", "1"} {
		colorFlag = value
		if !startupColorEnabled(nil, terminal) {
			t.Errorf("explicit --color=%s should enable color", value)
		}
	}
	for _, value := range []string{"off", "false", "disable", "0"} {
		colorFlag = value
		if startupColorEnabled(nil, terminal) {
			t.Errorf("explicit --color=%s should disable color", value)
		}
	}
}

func TestPublicIPRefreshEnabledUsesTaskSetting(t *testing.T) {
	configuration := &config.ServerConfig{}
	if !publicIPRefreshEnabled(configuration) {
		t.Fatal("missing public_ip_refresh setting should use its enabled default")
	}
	disabled := false
	configuration.Server.Schedule.Tasks = map[string]config.SchedulerTaskConfig{
		"public_ip_refresh": {Enabled: &disabled},
	}
	if publicIPRefreshEnabled(configuration) {
		t.Fatal("disabled public_ip_refresh setting should skip startup refresh")
	}
	enabled := true
	configuration.Server.Schedule.Tasks["public_ip_refresh"] = config.SchedulerTaskConfig{Enabled: &enabled}
	if !publicIPRefreshEnabled(configuration) {
		t.Fatal("enabled public_ip_refresh setting should run startup refresh")
	}
}

func TestStatusProbeHostUsesConfiguredBindAddress(t *testing.T) {
	tests := []struct {
		address string
		want    string
		wantErr bool
	}{
		{address: "[::]", want: "::1"},
		{address: "0.0.0.0", want: "127.0.0.1"},
		{address: "[2001:db8::1]", want: "2001:db8::1"},
		{address: "192.0.2.7", want: "192.0.2.7"},
		{address: "invalid host", wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.address, func(t *testing.T) {
			got, err := statusProbeHost(test.address)
			if (err != nil) != test.wantErr {
				t.Fatalf("statusProbeHost(%q) error = %v, wantErr %t", test.address, err, test.wantErr)
			}
			if err == nil && got != test.want {
				t.Fatalf("statusProbeHost(%q) = %q, want %q", test.address, got, test.want)
			}
		})
	}
}

func TestProbeConfiguredHealthOverTLSAndRestartRequired(t *testing.T) {
	probe := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"status":"restart_required","pending_restart":true}`))
	}))
	defer probe.Close()
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(probe.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	status, err := probeConfiguredHealth(portText, "/", true)
	if err != nil || status != "restart_required" {
		t.Fatalf("probeConfiguredHealth() = (%q, %v), want restart_required", status, err)
	}
}

func TestProbeConfiguredHealthRejectsUnhealthyStatus(t *testing.T) {
	probe := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"status":"maintenance"}`))
	}))
	defer probe.Close()
	_, portText, err := net.SplitHostPort(strings.TrimPrefix(probe.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := probeConfiguredHealth(portText, "/", false); err == nil {
		t.Fatal("probeConfiguredHealth() accepted maintenance status")
	}
}

func TestUpdateCommandReportsCurrentChannel(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	dataDir := t.TempDir()
	t.Setenv("DATA_DIR", dataDir)
	previousFactory := updateClientFactory
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(func() { updateClientFactory = previousFactory; server.Close() })
	updateClientFactory = func(owner, repository string, _ *http.Client) *updateclient.Client {
		client := updateclient.NewClient(owner, repository, server.Client())
		client.APIBase = server.URL
		return client
	}
	checkOutput := captureStdout(t, func() { handleUpdateCommand("check") })
	if !strings.Contains(checkOutput, "Checking stable updates from current version") {
		t.Errorf("update check output missing version or default branch: %s", checkOutput)
	}
	configuration, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() after update check: %v", err)
	}
	store, err := openConfiguredDatabase(configuration)
	if err != nil {
		t.Fatalf("open database after update check: %v", err)
	}
	state, err := store.LoadUpdateCheckState(context.Background())
	_ = store.Close()
	if err != nil || state == nil || state.Channel != "stable" || state.CurrentVersion != effectiveVersion() || state.LatestVersion != effectiveVersion() || state.Available {
		t.Fatalf("persisted no-update state = %+v, %v", state, err)
	}
	updateStatus, latestVersion, checkedAt, updateTaskFailed := persistedUpdateCheckStatus()
	if updateStatus != "current" || latestVersion != effectiveVersion() || checkedAt == "never" || updateTaskFailed {
		t.Fatalf("persisted update status = %q/%q/%q/task-failed=%t, want current result", updateStatus, latestVersion, checkedAt, updateTaskFailed)
	}
	store, err = openConfiguredDatabase(configuration)
	if err != nil {
		t.Fatalf("reopen database for failed task state: %v", err)
	}
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO scheduler_tasks(id, name, enabled, schedule, last_status, last_error, run_count, fail_count) VALUES('update_check', 'Update check', 1, '0 6 * * *', 'failed', 'network failure', 1, 1)`)
		return err
	}); err != nil {
		_ = store.Close()
		t.Fatalf("save failed update task state: %v", err)
	}
	if err := store.SaveUpdateCheckState(context.Background(), database.UpdateCheckState{
		Channel: "stable", CurrentVersion: effectiveVersion(), LatestVersion: effectiveVersion(), CheckedAt: time.Now().Add(-49 * time.Hour),
	}); err != nil {
		_ = store.Close()
		t.Fatalf("save stale update state: %v", err)
	}
	_ = store.Close()
	updateStatus, latestVersion, checkedAt, updateTaskFailed = persistedUpdateCheckStatus()
	if updateStatus != "unknown" || latestVersion != effectiveVersion() || checkedAt == "never" || !updateTaskFailed {
		t.Fatalf("stale update status = %q/%q/%q/task-failed=%t, want unknown with last successful time and failed task", updateStatus, latestVersion, checkedAt, updateTaskFailed)
	}
	branchOutput := captureStdout(t, func() { handleUpdateCommand("branch stable") })
	if !strings.Contains(branchOutput, "Update branch set to stable") {
		t.Errorf("update branch output = %q", branchOutput)
	}
	yesOutput := captureStdout(t, func() { handleUpdateCommand("yes") })
	if !strings.Contains(yesOutput, "No update available") {
		t.Errorf("owner-writable unprivileged update check = %q", yesOutput)
	}
}

func TestNormalizeUpdateCommandBranchAcceptsOnlyCanonicalValues(t *testing.T) {
	for input, want := range map[string]string{"stable": "stable", "beta": "beta", "devel": "devel", "DEVEL": "devel"} {
		got, err := normalizeUpdateCommandBranch(input)
		if err != nil || got != want {
			t.Errorf("normalizeUpdateCommandBranch(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"", "daily", "rolling", "dev", "development", "unknown"} {
		if got, err := normalizeUpdateCommandBranch(input); err == nil {
			t.Errorf("normalizeUpdateCommandBranch(%q) = %q, want an error", input, got)
		}
	}
}

func TestSetupWizardUsesConfigDirectory(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CONFIG_DIR", configDir)
	output := captureStdout(t, runSetupWizard)
	if !strings.Contains(output, filepath.Join(configDir, "server.yml")) || !strings.Contains(output, "Setup complete") {
		t.Errorf("setup wizard output missing config path or completion: %s", output)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	original := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	fn()
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	os.Stdout = original
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output)
}

func TestPrintOverlayStatusIncludesRunningAddressesAndLifecycleState(t *testing.T) {
	previousLanguage := activeServerLanguage
	activeServerLanguage = "en"
	t.Cleanup(func() { activeServerLanguage = previousLanguage })
	details := statusHealthDetails{}
	details.Tor.Running = true
	details.Tor.State = "healthy"
	details.Tor.Host = "example.onion"
	details.I2P.Running = true
	details.I2P.State = "running"
	details.I2P.Provider = "i2pd"
	details.I2P.Host = "example.b32.i2p"
	output := captureStdout(t, func() { printOverlayStatus(details) })
	for _, want := range []string{
		serverT("status.overlay_tor") + ": " + serverT("status.connected"),
		serverT("status.address") + ": example.onion",
		serverT("status.overlay_i2p") + ": " + serverT("status.overlay_state.connected") + " (i2pd)",
		serverT("status.address") + ": example.b32.i2p",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("overlay status output %q does not contain %q", output, want)
		}
	}
}

func TestMainStartsServerAndShutsDownCleanly(t *testing.T) {
	configDirectory := filepath.Join(t.TempDir(), "config")
	dataDirectory := filepath.Join(t.TempDir(), "data")
	cacheDirectory := filepath.Join(t.TempDir(), "cache")
	backupDirectory := filepath.Join(t.TempDir(), "backup")
	logDirectory := filepath.Join(t.TempDir(), "log")
	t.Setenv("CONFIG_DIR", configDirectory)
	t.Setenv("DATA_DIR", dataDirectory)
	t.Setenv("CACHE_DIR", cacheDirectory)
	t.Setenv("BACKUP_DIR", backupDirectory)
	t.Setenv("LOG_DIR", logDirectory)
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatalf("create config directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(configDirectory, "secrets.yml"), []byte("server:\n  token: test\n"), 0o600); err != nil {
		t.Fatalf("write test secrets: %v", err)
	}
	if err := os.MkdirAll(dataDirectory, 0o700); err != nil {
		t.Fatalf("create data directory: %v", err)
	}
	if err := os.MkdirAll(logDirectory, 0o700); err != nil {
		t.Fatalf("create log directory: %v", err)
	}
	fixture := `{"jokes":[{"id":1,"joke":"A startup fixture joke.","categories":["test"]}],"categories":["test"]}`
	if err := os.WriteFile(filepath.Join(dataDirectory, "jokes.json"), []byte(fixture), 0o600); err != nil {
		t.Fatalf("write joke fixture: %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	ready := make(chan string, 1)
	done := make(chan struct{})
	listenAddr, port, colorFlag = "127.0.0.1", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), "no"
	configDir, dataDir, cacheDir, backupDir, logDir, pidFile = "", "", "", "", "", ""
	showHelp, showVersion, showStatus = false, false, false
	daemonFlag = false
	debugFlag, includeBackupData, includeBackupSSL = false, false, false
	debugFlagSet = false
	serviceCmd, maintenanceCmd, updateCmd, shellCmd, modeFlag = "", "", "", "", ""
	go func() {
		defer close(done)
		Main(BuildInfo{ProjectName: "jokes", Version: "test", CommitID: "abcdef0", BuildEpoch: "0"}, RuntimeOptions{
			Listener:               listener,
			OnReady:                func(address string) { ready <- address },
			SkipPrivilegeDrop:      true,
			SkipInitialDataUpdates: true,
		})
	}()

	var address string
	select {
	case address = <-ready:
	case <-time.After(30 * time.Second):
		logOutput, _ := os.ReadFile(filepath.Join(logDirectory, "server.log"))
		stack := make([]byte, 1<<20)
		stackSize := goruntime.Stack(stack, true)
		t.Fatalf("server did not become ready; startup log: %s\ngoroutines:\n%s", logOutput, stack[:stackSize])
	}
	response, err := http.Get("http://" + address + "/server/healthz")
	if err != nil {
		t.Fatalf("request server health: %v", err)
	}
	_, readErr := io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if readErr != nil {
		t.Fatalf("read health response: %v", readErr)
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("health status = %d, want 200 or 503", response.StatusCode)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("send shutdown signal: %v", err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		stack := make([]byte, 1<<20)
		stackSize := goruntime.Stack(stack, true)
		t.Fatalf("server did not shut down; goroutines:\n%s", stack[:stackSize])
	}
}

func TestUpdateNoticeAndArgumentNormalization(t *testing.T) {
	dataDirectory := t.TempDir()
	if shouldLogUpdateNotice(dataDirectory, "") {
		t.Fatal("empty version should not create an update notice")
	}
	if !shouldLogUpdateNotice(dataDirectory, "2.0.0") {
		t.Fatal("first notice for a version should be logged")
	}
	if shouldLogUpdateNotice(dataDirectory, "2.0.0") {
		t.Fatal("same version should not be logged twice")
	}
	if !shouldLogUpdateNotice(dataDirectory, "2.1.0") {
		t.Fatal("new version should be logged")
	}

	args := []string{"jokes", "--update"}
	normalizeOptionalUpdateArg(args)
	if args[1] != "--update=yes" {
		t.Fatalf("normalized update argument = %q", args[1])
	}
	args = []string{"jokes", "--update", "check"}
	normalizeOptionalUpdateArg(args)
	if args[1] != "--update" || args[2] != "check" {
		t.Fatalf("explicit update argument changed: %v", args)
	}
}

func TestCommandHelpAndShellOutput(t *testing.T) {
	if got, ok := commandHelp([]string{"jokes", "--service", "--help"}, "service"); !ok || got != "service" {
		t.Fatalf("commandHelp() = %q, %t", got, ok)
	}
	if got, ok := commandHelp([]string{"jokes", "--service", "stop"}, "service"); ok || got != "" {
		t.Fatalf("commandHelp() without help = %q, %t", got, ok)
	}

	if output := captureStdout(t, func() { printCommandHelp("service") }); !strings.Contains(output, "Service command") || !strings.Contains(output, "--install") {
		t.Fatalf("service help output incomplete: %s", output)
	}
	if output := captureStdout(t, func() { printCommandHelp("unknown") }); output != "" {
		t.Fatalf("unknown command help output = %q", output)
	}
	if output := captureStdout(t, func() { handleShellCommand([]string{"help"}) }); !strings.Contains(output, serverT("help.shell_supported")) || !strings.Contains(output, "bash, zsh, fish") {
		t.Fatalf("shell help output incomplete: %s", output)
	}
	if output := captureStdout(t, func() { handleShellCommand([]string{"init", "fish"}) }); !strings.Contains(output, "| source") {
		t.Fatalf("fish init output incomplete: %s", output)
	}
	for _, shell := range []string{"sh", "dash", "ksh"} {
		output := captureStdout(t, func() { handleShellCommand([]string{"init", shell}) })
		if !strings.Contains(output, "has no programmable completion, nothing to load") || strings.Contains(output, "--shell completions") {
			t.Errorf("%s init output should be a harmless comment: %s", shell, output)
		}
	}
	if output := captureStdout(t, func() { handleShellCommand([]string{"completions", "powershell"}) }); !strings.Contains(output, "Register-ArgumentCompleter") {
		t.Fatalf("PowerShell completion output incomplete: %s", output)
	}
	for _, shell := range []string{"sh", "dash", "ksh", "unknown"} {
		if shellSupportsCompletions(shell) {
			t.Errorf("shellSupportsCompletions(%q) = true, want false", shell)
		}
	}
}

func TestServiceHelpAndMaintenanceModeCommands(t *testing.T) {
	t.Setenv("CONFIG_DIR", t.TempDir())
	output := captureStdout(t, func() { handleServiceCommand(" HELP ") })
	if !strings.Contains(output, "Service commands:") || !strings.Contains(output, "Current status:") {
		t.Fatalf("service help output incomplete: %s", output)
	}
	if got, want := updateManualCommand(), manualUpdateCommand(paths.IsSystemMode(), goruntime.GOOS == "windows"); got != want {
		t.Fatalf("updateManualCommand() = %q", got)
	}
	for _, test := range []struct {
		system, windows bool
		want            string
	}{
		{system: false, windows: false, want: "jokes --update yes"},
		{system: true, windows: false, want: "sudo jokes --update yes"},
		{system: true, windows: true, want: "jokes --update yes"},
	} {
		if got := manualUpdateCommand(test.system, test.windows); got != test.want {
			t.Errorf("manualUpdateCommand(%t, %t) = %q, want %q", test.system, test.windows, got, test.want)
		}
	}

	_ = captureStdout(t, func() { setApplicationMode("development") })
	loaded, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Server.Mode != "development" || loaded.Server.Maintenance.Enabled {
		t.Fatalf("application mode change altered unexpected settings: mode=%q maintenance=%t", loaded.Server.Mode, loaded.Server.Maintenance.Enabled)
	}
}

func TestPrepareServicePrivilegeConsentAndFallback(t *testing.T) {
	oldElevated := servicePrivilegeElevated
	oldCanEscalate := servicePrivilegeCanEscalate
	oldMode := servicePrivilegePromptMode
	oldExec := servicePrivilegeExec
	oldUserService := serviceUserDefinitionExists
	oldSystemService := serviceSystemDefinitionExists
	oldConsent := serviceEscalationConsent
	oldAccountNeeded := serviceEscalationAccountNeeded
	oldAccount := serviceEscalationAccountPrompt
	oldArgs := os.Args
	t.Cleanup(func() {
		servicePrivilegeElevated = oldElevated
		servicePrivilegeCanEscalate = oldCanEscalate
		servicePrivilegePromptMode = oldMode
		servicePrivilegeExec = oldExec
		serviceUserDefinitionExists = oldUserService
		serviceSystemDefinitionExists = oldSystemService
		serviceEscalationConsent = oldConsent
		serviceEscalationAccountNeeded = oldAccountNeeded
		serviceEscalationAccountPrompt = oldAccount
		os.Args = oldArgs
	})
	os.Args = []string{"jokes", "--service", "stop"}
	servicePrivilegeElevated = func() bool { return false }
	servicePrivilegeCanEscalate = func() bool { return false }
	servicePrivilegePromptMode = func() string { return "none" }
	serviceEscalationAccountNeeded = func(string) bool { return false }
	serviceUserDefinitionExists = func() bool { return false }
	serviceSystemDefinitionExists = func() bool { return true }
	serviceEscalationConsent = func(string, string) bool { return true }
	execCalled := false
	servicePrivilegeExec = func([]string, string) error { execCalled = true; return nil }
	if reexecuted, err := prepareServicePrivilege("stop"); err == nil || reexecuted || execCalled {
		t.Fatalf("unavailable escalation = (%t, %v), exec=%t; want explicit error without re-exec", reexecuted, err, execCalled)
	}
	serviceSystemDefinitionExists = func() bool { return false }
	if reexecuted, err := prepareServicePrivilege("--install"); err != nil || reexecuted || execCalled {
		t.Fatalf("install without escalation = (%t, %v), exec=%t; want user-service fallback", reexecuted, err, execCalled)
	}
	servicePrivilegeCanEscalate = func() bool { return true }
	servicePrivilegePromptMode = func() string { return "console" }
	serviceSystemDefinitionExists = func() bool { return true }
	if reexecuted, err := prepareServicePrivilege("stop"); err != nil || !reexecuted || !execCalled {
		t.Fatalf("accepted system-service escalation = (%t, %v), exec=%t", reexecuted, err, execCalled)
	}
	serviceEscalationConsent = func(string, string) bool { return false }
	if reexecuted, err := prepareServicePrivilege("stop"); err == nil || reexecuted {
		t.Fatalf("declined system-service escalation = (%t, %v), want error", reexecuted, err)
	}
	serviceUserDefinitionExists = func() bool { return true }
	if reexecuted, err := prepareServicePrivilege("stop"); err != nil || reexecuted {
		t.Fatalf("user-service management requested escalation: (%t, %v)", reexecuted, err)
	}
}

func TestPrepareServicePrivilegeConsoleRunAsUsesAccountPrompt(t *testing.T) {
	oldElevated := servicePrivilegeElevated
	oldCanEscalate := servicePrivilegeCanEscalate
	oldMode := servicePrivilegePromptMode
	oldExec := servicePrivilegeExec
	oldUserService := serviceUserDefinitionExists
	oldSystemService := serviceSystemDefinitionExists
	oldConsent := serviceEscalationConsent
	oldAccountNeeded := serviceEscalationAccountNeeded
	oldAccountPrompt := serviceEscalationAccountPrompt
	oldArgs := os.Args
	t.Cleanup(func() {
		servicePrivilegeElevated = oldElevated
		servicePrivilegeCanEscalate = oldCanEscalate
		servicePrivilegePromptMode = oldMode
		servicePrivilegeExec = oldExec
		serviceUserDefinitionExists = oldUserService
		serviceSystemDefinitionExists = oldSystemService
		serviceEscalationConsent = oldConsent
		serviceEscalationAccountNeeded = oldAccountNeeded
		serviceEscalationAccountPrompt = oldAccountPrompt
		os.Args = oldArgs
	})
	os.Args = []string{"jokes", "--service", "stop"}
	servicePrivilegeElevated = func() bool { return false }
	servicePrivilegeCanEscalate = func() bool { return true }
	servicePrivilegePromptMode = func() string { return "console" }
	serviceUserDefinitionExists = func() bool { return false }
	serviceSystemDefinitionExists = func() bool { return true }
	serviceEscalationConsent = func(string, string) bool { return true }
	serviceEscalationAccountNeeded = func(mode string) bool { return mode == "console" }
	account := "DOMAIN\\operator"
	prompted := false
	serviceEscalationAccountPrompt = func() string {
		prompted = true
		return account
	}
	var executedAccount string
	servicePrivilegeExec = func(_ []string, selectedAccount string) error {
		executedAccount = selectedAccount
		return nil
	}
	if reexecuted, err := prepareServicePrivilege("stop"); err != nil || !reexecuted || !prompted || executedAccount != account {
		t.Fatalf("console runas = (%t, %v), prompted=%t account=%q; want selected account %q", reexecuted, err, prompted, executedAccount, account)
	}

	prompted = false
	executedAccount = ""
	serviceEscalationAccountPrompt = func() string {
		prompted = true
		return "  "
	}
	if reexecuted, err := prepareServicePrivilege("stop"); err == nil || reexecuted || !prompted || executedAccount != "" {
		t.Fatalf("empty console runas account = (%t, %v), prompted=%t account=%q; want error without execution", reexecuted, err, prompted, executedAccount)
	}
}

func TestBackupAndRestoreCommandsUseConfiguredDirectories(t *testing.T) {
	root := t.TempDir()
	configDirectory := filepath.Join(root, "config")
	dataDirectory := filepath.Join(root, "data")
	databaseDirectory := filepath.Join(root, "database")
	for key, value := range map[string]string{
		"CONFIG_DIR": configDirectory, "DATA_DIR": dataDirectory,
		"DATABASE_DIR": databaseDirectory, "BACKUP_DIR": filepath.Join(root, "backups"),
	} {
		t.Setenv(key, value)
	}
	if err := os.MkdirAll(configDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDirectory, "secrets.yml"), []byte("server:\n  token: test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	loaded.Server.Database.URL = filepath.Join(databaseDirectory, "server.db")
	if err := config.SaveConfig(loaded); err != nil {
		t.Fatal(err)
	}
	dataFile := filepath.Join(dataDirectory, "fixture.json")
	if err := os.WriteFile(dataFile, []byte("before backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	archivePath := filepath.Join(root, "backup.tar.gz")
	includeBackupData = true
	t.Cleanup(func() { includeBackupData = false })
	backupOutput := captureStdout(t, func() { handleMaintenanceCommand("backup", []string{archivePath, "--include-data"}) })
	if !strings.Contains(backupOutput, "Backup created and verified") {
		t.Fatalf("backup command output incomplete: %s", backupOutput)
	}
	if err := os.WriteFile(dataFile, []byte("changed after backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	restoreOutput := captureStdout(t, func() {
		doRestoreWithConfirmation(archivePath, func() bool { return true })
	})
	if !strings.Contains(restoreOutput, "Restore completed") {
		t.Fatalf("restore command output incomplete: %s", restoreOutput)
	}
	if got, err := os.ReadFile(dataFile); err != nil || string(got) != "before backup" {
		t.Fatalf("restored data = %q, %v", got, err)
	}
}

func TestFormatAccessLogUsesConfiguredJSONAndSuppressesHealthyChecks(t *testing.T) {
	previousConfig := cfg
	previousRuntime := runtimeConfig.Load()
	cfg = &config.ServerConfig{Server: config.ServerSettings{Logs: config.LogsConfig{AccessPolicy: config.LogKindConfig{Format: "json"}}}}
	runtimeConfig.Store(cfg)
	t.Cleanup(func() {
		cfg = previousConfig
		runtimeConfig.Store(previousRuntime)
	})
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/healthz?token=private", nil)
	request.Header.Set("User-Agent", "tester/1.0")
	params := accessLogParams{
		Request: request, TimeStamp: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC), StatusCode: http.StatusOK,
		BodySize: 12, Method: http.MethodGet, Path: request.URL.RequestURI(), ClientIP: "192.0.2.1",
	}
	if got := formatAccessLog(params); got != "" {
		t.Fatalf("successful health check was logged: %q", got)
	}
	request.URL.Path = "/api/v1/jokes"
	params.Path = "/api/v1/jokes?token=private"
	line := formatAccessLog(params)
	var entry map[string]any
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		t.Fatalf("access JSON is invalid: %q: %v", line, err)
	}
	if entry["ip"] != "192.0.2.1" || entry["status"] != float64(http.StatusOK) || strings.Contains(line, "private") {
		t.Fatalf("access log leaked credentials or omitted fields: %s", line)
	}
}

func TestAccessLogMiddlewareReportsFailedHealthChecksAsErrors(t *testing.T) {
	previousWriter := log.Writer()
	var logOutput bytes.Buffer
	log.SetOutput(&logOutput)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	var accessOutput bytes.Buffer
	handler := accessLogMiddleware(&accessOutput)(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("health status = %d, want 503", response.Code)
	}
	if !strings.Contains(accessOutput.String(), "503") {
		t.Fatalf("failed health request missing from access log: %q", accessOutput.String())
	}
	if !strings.Contains(logOutput.String(), "ERROR health check failed status=503") {
		t.Fatalf("failed health request missing error log: %q", logOutput.String())
	}
}

func TestCoreMiddlewareLogsCanonicalRedirectWithRequestID(t *testing.T) {
	previousConfig := runtimeConfig.Load()
	runtimeConfig.Store(&config.ServerConfig{Server: config.ServerSettings{Logs: config.LogsConfig{
		AccessPolicy: config.LogKindConfig{Format: "custom", Custom: "{request_id}|{path}|{status}"},
	}}})
	t.Cleanup(func() { runtimeConfig.Store(previousConfig) })
	var accessOutput bytes.Buffer
	router := chi.NewRouter()
	setupCoreRequestMiddleware(router, &accessOutput)
	router.Get("/canonical", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/canonical/", nil))
	requestID := response.Header().Get("X-Request-ID")
	if response.Code != http.StatusMovedPermanently || requestID == "" {
		t.Fatalf("canonical redirect = (%d, request_id=%q), want 301 with request ID", response.Code, requestID)
	}
	wantLogEntry := requestID + "|/canonical/|301"
	if !strings.Contains(accessOutput.String(), wantLogEntry) {
		t.Fatalf("canonical redirect access log = %q, want entry containing %q", accessOutput.String(), wantLogEntry)
	}
}

func TestChangedConfigKeysContainsNamesButNoValues(t *testing.T) {
	previous := &config.ServerConfig{Server: config.ServerSettings{Port: "8080", Token: "old-secret"}}
	next := &config.ServerConfig{Server: config.ServerSettings{Port: "8443", Token: "new-secret"}}
	changed := changedConfigKeys(previous, next)
	if !slices.Contains(changed, "server.port") || !slices.Contains(changed, "server.operator_token") {
		t.Fatalf("changed config keys = %v", changed)
	}
	joined := strings.Join(changed, ",")
	if strings.Contains(joined, "old-secret") || strings.Contains(joined, "new-secret") || strings.Contains(joined, "8080") || strings.Contains(joined, "8443") {
		t.Fatalf("changed config keys contain values: %v", changed)
	}
}

func TestVerifyBackupPGPDecryptsAndMatchesPublicKey(t *testing.T) {
	root := t.TempDir()
	securityDir := filepath.Join(root, "security")
	if err := os.MkdirAll(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(root, "server.db")
	store, err := database.OpenSQLite(databasePath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	secretText, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := base64.StdEncoding.DecodeString(secretText)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := pgp.Generate("Jokes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := pgp.EncryptPrivate(pair.PrivateArmor, secret)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(securityDir, "pgp.pub.asc"), pair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(securityDir, "pgp.priv.asc.enc"), encrypted, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	verified, err := verifyBackupPGP(root)
	if err != nil || !verified {
		t.Fatalf("verifyBackupPGP() = %t, %v; want verified", verified, err)
	}
	publicKey, err := os.ReadFile(filepath.Join(securityDir, "pgp.pub.asc"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(securityDir, "pgp.pub.asc"), []byte("different key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyBackupPGP(root); err == nil {
		t.Fatal("verifyBackupPGP accepted a mismatched keypair")
	}
	if err := os.WriteFile(filepath.Join(securityDir, "pgp.pub.asc"), publicKey, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestBlocklistTargetHelpers(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{value: "source_1", valid: true},
		{value: "abc123", valid: true},
		{value: "", valid: false},
		{value: "Firehol_level1", valid: false},
		{value: "bad-id", valid: false},
		{value: "UPPER", valid: false},
	} {
		if got := validRuntimeBlocklistID(test.value); got != test.valid {
			t.Errorf("validRuntimeBlocklistID(%q) = %t, want %t", test.value, got, test.valid)
		}
	}

	var targets []string
	appendNamedTargets(&targets, url.Values{
		"email":         {"first@example.test"},
		"billing_email": {"second@example.test"},
		"website_url":   {"https://one.example.test"},
		"destination":   {"https://two.example.test"},
		"redirect":      {"https://ignored.example.test"},
	})
	collectJSONTargets(&targets, map[string]any{
		"nested": []any{map[string]any{"contact_email": "third@example.test", "link": "https://three.example.test", "description": "ignored"}},
	})
	for _, want := range []string{
		"first@example.test", "second@example.test", "https://one.example.test", "https://two.example.test",
		"third@example.test", "https://three.example.test",
	} {
		if !containsString(targets, want) {
			t.Errorf("targets %q do not contain %q", targets, want)
		}
	}
	if containsString(targets, "https://ignored.example.test") || containsString(targets, "ignored") {
		t.Errorf("unrecognized fields were included in targets: %q", targets)
	}
	collectJSONTargets(&targets, "not an object")
	collectJSONTargets(&targets, []any{map[string]any{"url": "https://array.example.test"}})
	if !containsString(targets, "https://array.example.test") {
		t.Errorf("nested array target was not collected: %q", targets)
	}
}

func TestRequestDomainTargetsParsesHeadersQueriesAndBodies(t *testing.T) {
	if got := requestDomainTargets(nil); got != nil {
		t.Fatalf("nil request targets = %q, want nil", got)
	}
	request := httptest.NewRequest(http.MethodPost, "/submit?website_url=https%3A%2F%2Fquery.example.test&other=ignored", nil)
	request.Header.Set("Origin", " https://origin.example.test ")
	request.Header.Set("Referer", "https://referer.example.test")
	targets := requestDomainTargets(request)
	if !containsString(targets, "https://origin.example.test") || containsString(targets, "https://referer.example.test") || !containsString(targets, "https://query.example.test") || containsString(targets, "ignored") {
		t.Fatalf("header/query targets = %q", targets)
	}

	form := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader("email=user%40example.test&return_url=https%3A%2F%2Fform.example.test"))
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	targets = requestDomainTargets(form)
	if !containsString(targets, "user@example.test") || !containsString(targets, "https://form.example.test") {
		t.Fatalf("form targets = %q", targets)
	}
	bodyAfterRead, err := io.ReadAll(form.Body)
	if err != nil || string(bodyAfterRead) != "email=user%40example.test&return_url=https%3A%2F%2Fform.example.test" {
		t.Fatalf("request body after target scan = %q, %v", bodyAfterRead, err)
	}

	jsonRequest := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader(`{"contact":{"email":"json@example.test","website_url":"https://json.example.test"}}`))
	jsonRequest.Header.Set("Content-Type", "application/json")
	targets = requestDomainTargets(jsonRequest)
	if !containsString(targets, "json@example.test") || !containsString(targets, "https://json.example.test") {
		t.Fatalf("JSON targets = %q", targets)
	}

	unsupported := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader(`{"url":"https://ignored.example.test"}`))
	unsupported.Header.Set("Content-Type", "text/plain")
	if got := requestDomainTargets(unsupported); containsString(got, "https://ignored.example.test") {
		t.Fatalf("unsupported content type was parsed: %q", got)
	}

	tooLarge := httptest.NewRequest(http.MethodPost, "/submit", strings.NewReader(strings.Repeat("x", blocklistBodyScanLimit+1)))
	tooLarge.Header.Set("Content-Type", "application/json")
	if got := requestDomainTargets(tooLarge); len(got) != 0 {
		t.Fatalf("oversized body produced targets: %q", got)
	}
}

func TestBlocklistMiddlewareBlocksConfiguredTargets(t *testing.T) {
	domainEntries, err := blocklist.Parse(blocklist.TypeDomain, strings.NewReader("*.blocked.com\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ipEntries, err := blocklist.Parse(blocklist.TypeIP, strings.NewReader("203.0.113.0/24\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &BlocklistRuntime{
		cfg:       BlocklistRuntimeConfig{Enabled: true, RejectMessage: "Request blocked"},
		allowlist: []netip.Prefix{netip.MustParsePrefix("203.0.113.12/32")},
		sources:   []blocklistRuntimeSource{{id: "domains", typ: blocklist.TypeDomain}, {id: "addresses", typ: blocklist.TypeIP}},
		entries:   map[string]*blocklist.Entries{"domains": domainEntries, "addresses": ipEntries},
		counters:  make(map[string]uint64),
	}
	router := newAppTestRouter()
	router.Use(runtime.Middleware())
	router.POST("/submit", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	router.GET("/check", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })

	domainResponse := httptest.NewRecorder()
	domainRequest := httptest.NewRequest(http.MethodPost, "/submit?destination=https%3A%2F%2Fapi.blocked.com", nil)
	domainRequest.RemoteAddr = "198.51.100.21:1234"
	router.ServeHTTP(domainResponse, domainRequest)
	if domainResponse.Code != http.StatusForbidden || !strings.Contains(domainResponse.Body.String(), "Request blocked") {
		t.Fatalf("domain block response = %d %q", domainResponse.Code, domainResponse.Body.String())
	}

	ipResponse := httptest.NewRecorder()
	ipRequest := httptest.NewRequest(http.MethodGet, "/check", nil)
	ipRequest.RemoteAddr = "203.0.113.13:1234"
	router.ServeHTTP(ipResponse, ipRequest)
	if ipResponse.Code != http.StatusForbidden {
		t.Fatalf("IP block status = %d, want 403", ipResponse.Code)
	}

	allowlistedBlock := httptest.NewRecorder()
	allowlistedBlockRequest := httptest.NewRequest(http.MethodGet, "/check", nil)
	allowlistedBlockRequest.RemoteAddr = "203.0.113.12:1234"
	router.ServeHTTP(allowlistedBlock, allowlistedBlockRequest)
	if allowlistedBlock.Code != http.StatusNoContent {
		t.Fatalf("allowlisted IP block status = %d, want 204", allowlistedBlock.Code)
	}

	allowlistedDomain := httptest.NewRecorder()
	allowlistedDomainRequest := httptest.NewRequest(http.MethodPost, "/submit?destination=https%3A%2F%2Fapi.blocked.com", nil)
	allowlistedDomainRequest.RemoteAddr = "203.0.113.12:1234"
	router.ServeHTTP(allowlistedDomain, allowlistedDomainRequest)
	if allowlistedDomain.Code != http.StatusNoContent {
		t.Fatalf("allowlisted domain block status = %d, want 204", allowlistedDomain.Code)
	}
	runtime.SetAllowlist(nil)
	removedAllowlist := httptest.NewRecorder()
	removedAllowlistRequest := httptest.NewRequest(http.MethodGet, "/check", nil)
	removedAllowlistRequest.RemoteAddr = "203.0.113.12:1234"
	router.ServeHTTP(removedAllowlist, removedAllowlistRequest)
	if removedAllowlist.Code != http.StatusForbidden {
		t.Fatalf("removed-allowlist block status = %d, want 403", removedAllowlist.Code)
	}

	allowed := httptest.NewRecorder()
	allowedRequest := httptest.NewRequest(http.MethodGet, "/check", nil)
	allowedRequest.RemoteAddr = "198.51.100.22:1234"
	router.ServeHTTP(allowed, allowedRequest)
	if allowed.Code != http.StatusNoContent {
		t.Fatalf("allowed request status = %d, want 204", allowed.Code)
	}
	counts := runtime.BlockedCounts()
	if counts["domains"] != 1 || counts["addresses"] != 2 {
		t.Fatalf("blocked counts = %#v, want one domain and two address rejections", counts)
	}
	counts["domains"] = 99
	if runtime.BlockedCounts()["domains"] != 1 {
		t.Fatal("BlockedCounts exposed mutable internal counters")
	}
	if got := (&BlocklistRuntime{}).BlockedCounts(); len(got) != 0 {
		t.Fatalf("empty runtime counts = %#v", got)
	}
	if got := (*BlocklistRuntime)(nil).BlockedCounts(); len(got) != 0 {
		t.Fatalf("nil runtime counts = %#v", got)
	}

	disabled := httptest.NewRecorder()
	disabledRouter := newAppTestRouter()
	disabledRouter.Use((*BlocklistRuntime)(nil).Middleware())
	disabledRouter.GET("/check", func(c *server.RequestContext) { c.Status(http.StatusNoContent) })
	disabledRouter.ServeHTTP(disabled, httptest.NewRequest(http.MethodGet, "/check", nil))
	if disabled.Code != http.StatusNoContent {
		t.Fatalf("nil runtime middleware status = %d, want 204", disabled.Code)
	}
}

func TestBlocklistRuntimeLoadsAndRetainsSnapshots(t *testing.T) {
	if _, err := NewBlocklistRuntime(BlocklistRuntimeConfig{}, t.TempDir(), nil); err != nil {
		t.Fatalf("disabled blocklist runtime: %v", err)
	}
	for _, source := range []BlocklistSource{
		{ID: blocklist.BuiltInID, Type: blocklist.TypeIP, URL: "https://lists.example.test/list", Enabled: true},
		{ID: "bad-id", Type: blocklist.TypeIP, URL: "https://lists.example.test/list", Enabled: true},
		{ID: "domains", Type: "unknown", URL: "https://lists.example.test/list", Enabled: true},
		{ID: "domains", Type: blocklist.TypeDomain, URL: "http://lists.example.test/list", Enabled: true},
		{ID: "domains", Type: blocklist.TypeDomain, URL: "https://user@lists.example.test/list", Enabled: true},
	} {
		if _, err := NewBlocklistRuntime(BlocklistRuntimeConfig{Enabled: true, ExtraSources: []BlocklistSource{source}}, t.TempDir(), nil); err == nil {
			t.Errorf("invalid source %#v was accepted", source)
		}
	}

	root := t.TempDir()
	listDir := filepath.Join(root, "security", "blocklists")
	if err := os.MkdirAll(listDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(listDir, "domains.txt"), []byte("*.blocked.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	updatedAt := time.Now().UTC().Truncate(time.Second)
	if err := os.WriteFile(filepath.Join(listDir, "domains.last_updated"), []byte(updatedAt.Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime, err := NewBlocklistRuntime(BlocklistRuntimeConfig{Enabled: true, ExtraSources: []BlocklistSource{{
		ID: "domains", Type: blocklist.TypeDomain, URL: "https://lists.example.test/domains.txt", Enabled: true,
	}}}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !runtime.entries["domains"].MatchesDomain("api.blocked.example.com") {
		t.Fatal("initial domain source was not loaded")
	}
	if got := runtime.Checks()["blocklist_domains"]; got.Status != "healthy" || !got.LastUpdated.Equal(updatedAt) {
		t.Fatalf("freshness check = %#v", got)
	}
	if err := runtime.Update(context.Background()); err == nil {
		t.Fatal("manual blocklist refresh did not attempt the configured source")
	}
	if got := runtime.Checks()["blocklist_domains"]; got.Status != "degraded" {
		t.Fatalf("failed refresh health = %#v, want degraded", got)
	}
	if !runtime.entries["domains"].MatchesDomain("api.blocked.example.com") {
		t.Fatal("failed manual refresh discarded the last-good domain snapshot")
	}

	if err := os.WriteFile(filepath.Join(listDir, "domains.txt"), []byte("invalid/line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Reload(); err == nil {
		t.Fatal("reload accepted a source with no valid entries")
	}
	if !runtime.entries["domains"].MatchesDomain("api.blocked.example.com") {
		t.Fatal("failed reload discarded the last good snapshot")
	}
	if err := os.WriteFile(filepath.Join(listDir, "domains.txt"), []byte("new.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Reload(); err != nil {
		t.Fatal(err)
	}
	if !runtime.entries["domains"].MatchesDomain("new.example.com") || runtime.entries["domains"].MatchesDomain("blocked.example.com") {
		t.Fatal("successful reload did not atomically replace the source snapshot")
	}
	if err := os.Remove(filepath.Join(listDir, "domains.txt")); err != nil {
		t.Fatal(err)
	}
	missingRuntime, err := NewBlocklistRuntime(BlocklistRuntimeConfig{Enabled: true, ExtraSources: []BlocklistSource{{
		ID: "domains", Type: blocklist.TypeDomain, URL: "https://lists.example.test/domains.txt", Enabled: true,
	}}}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := missingRuntime.Checks()["blocklist_domains"]; got.Status != "degraded" {
		t.Fatalf("missing local source health = %#v, want degraded", got)
	}
}

func TestBlocklistHealthTracksReloadFailuresAndRecovery(t *testing.T) {
	root := t.TempDir()
	listDir := filepath.Join(root, "security", "blocklists")
	if err := os.MkdirAll(listDir, 0o700); err != nil {
		t.Fatal(err)
	}
	listPath := filepath.Join(listDir, "domains.txt")
	if err := os.WriteFile(listPath, []byte("blocked.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(listDir, "domains.last_updated"), []byte(time.Now().UTC().Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	runtime, err := NewBlocklistRuntime(BlocklistRuntimeConfig{Enabled: true, ExtraSources: []BlocklistSource{{
		ID: "domains", Type: blocklist.TypeDomain, URL: "https://lists.example.test/domains.txt", Enabled: true,
	}}}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := runtime.Checks()["blocklist_domains"]; got.Status != "healthy" {
		t.Fatalf("initial local source health = %#v, want healthy", got)
	}
	if err := os.WriteFile(listPath, []byte("invalid/line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Reload(); err == nil {
		t.Fatal("reload accepted a source with no valid entries")
	}
	if got := runtime.Checks()["blocklist_domains"]; got.Status != "degraded" {
		t.Fatalf("failed reload health = %#v, want degraded", got)
	}
	if err := os.WriteFile(listPath, []byte("new.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := runtime.Checks()["blocklist_domains"]; got.Status != "healthy" {
		t.Fatalf("recovered source health = %#v, want healthy", got)
	}
}

func TestBackupSelectionAndPartialCleanupHelpers(t *testing.T) {
	previousProject := ProjectName
	ProjectName = "jokes"
	t.Cleanup(func() { ProjectName = previousProject })

	configDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	backupDir := t.TempDir()
	fullPath := filepath.Join(backupDir, "jokes_backup_2026-01-01_010203.tar.gz")
	if _, err := backup.Create(fullPath, backup.BackupOptions{ConfigDir: configDir, AppVersion: "test"}); err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(backupDir, "jokes_backup_2026-01-02_010203.tar.gz")
	if err := os.WriteFile(corruptPath, []byte("not a backup archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	selected, size, passwordMatches, err := latestVerifiedFullBackup(backupDir, "")
	if err != nil || selected != fullPath || size <= 0 || !passwordMatches {
		t.Fatalf("latestVerifiedFullBackup() = %q, %d, %t, %v", selected, size, passwordMatches, err)
	}
	if _, _, _, err := latestVerifiedFullBackup(filepath.Join(backupDir, "missing"), ""); err == nil {
		t.Fatal("latestVerifiedFullBackup accepted a missing directory")
	}
	if protected, err := protectedIncrementalBases(backupDir, ""); err != nil || len(protected) != 0 {
		t.Fatalf("protectedIncrementalBases without incrementals = %q, %v", protected, err)
	}

	for _, filename := range []string{"jokes-a.partial", "jokes-b.unverified", "jokes-c.tmp", "other.tmp"} {
		if err := os.WriteFile(filepath.Join(backupDir, filename), []byte("temporary"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(backupDir, "jokes-directory.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	transactionDir := filepath.Join(backupDir, ".backup-transaction-interrupted")
	if err := os.Mkdir(transactionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(transactionDir, "partial.tar.gz"), []byte("unfinished"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sweepBackupPartials(backupDir); err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{"jokes-a.partial", "jokes-b.unverified", "jokes-c.tmp"} {
		if _, err := os.Stat(filepath.Join(backupDir, filename)); !os.IsNotExist(err) {
			t.Errorf("partial %s remains after cleanup: %v", filename, err)
		}
	}
	for _, retained := range []string{"other.tmp", "jokes-directory.tmp", filepath.Base(fullPath)} {
		if _, err := os.Stat(filepath.Join(backupDir, retained)); err != nil {
			t.Errorf("cleanup removed or lost %s: %v", retained, err)
		}
	}
	if _, err := os.Stat(transactionDir); !os.IsNotExist(err) {
		t.Errorf("incomplete transaction directory remains after cleanup: %v", err)
	}
	if err := sweepBackupPartials(filepath.Join(backupDir, "missing")); err == nil {
		t.Fatal("sweepBackupPartials accepted a missing directory")
	}
}

func TestVerifyExtractedBackupDatabaseIntegrity(t *testing.T) {
	missing := t.TempDir()
	if err := verifyExtractedBackupDatabase(missing, "postgres"); err != nil {
		t.Fatalf("remote backup without server.db should not need local database verification: %v", err)
	}
	if err := verifyExtractedBackupDatabase(missing, "sqlite"); err == nil {
		t.Fatal("SQLite backup without server.db passed database verification")
	}

	validDir := t.TempDir()
	validPath := filepath.Join(validDir, "server.db")
	store, err := database.OpenSQLite(validPath, database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if err := verifyExtractedBackupDatabase(validDir, "sqlite"); err != nil {
		t.Fatalf("valid SQLite database failed verification: %v", err)
	}

	corruptDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptDir, "server.db"), []byte("not a SQLite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyExtractedBackupDatabase(corruptDir, "sqlite"); err == nil {
		t.Fatal("corrupt SQLite database passed verification")
	}
}

func TestRestoreAndVerifyBackupRejectsCorruptSQLiteBeforeInstallation(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(root, "server.db")
	if err := os.WriteFile(databasePath, []byte("not a SQLite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(root, "corrupt-database.tar.gz")
	if _, err := backup.CreateSnapshot(archive, backup.BackupOptions{
		ConfigDir: configDir, DatabasePath: databasePath, SourceDriver: "sqlite", AppVersion: "test",
	}, time.Now().UTC()); err != nil {
		t.Fatalf("CreateSnapshot() error = %v", err)
	}
	destination := filepath.Join(root, "restored")
	if _, err := restoreAndVerifyBackup(archive, destination, ""); err == nil {
		t.Fatal("restore preflight accepted a checksum-valid archive with a corrupt SQLite database")
	}
	if _, err := os.Lstat(destination); !os.IsNotExist(err) {
		t.Fatalf("failed restore preflight published its destination: Lstat() error = %v", err)
	}
}

func TestRestoreLimitsUseConfiguredSizes(t *testing.T) {
	limits := restoreLimits(config.RestoreConfig{
		MaxArchiveSize:  "20GB",
		MaxExpandedSize: "50GB",
		MaxFiles:        42,
		MaxPathLength:   2048,
	})
	if limits.MaxArchiveSize != 20_000_000_000 || limits.MaxExpandedSize != 50_000_000_000 || limits.MaxFiles != 42 || limits.MaxFileSize >= 0 || limits.MaxPathLength != 2048 || limits.MaxRatio >= 0 {
		t.Fatalf("restoreLimits() = %+v, want configured values", limits)
	}
	if got := parseRestoreSize("4096"); got != 4_096_000_000 {
		t.Fatalf("parseRestoreSize(bare megabytes) = %d, want 4096000000", got)
	}
	if got := parseRestoreSize("4096B"); got != 4096 {
		t.Fatalf("parseRestoreSize(bytes) = %d, want 4096", got)
	}
}

func TestReadNewScheduledBackupPasswordEnvironment(t *testing.T) {
	environmentName := strings.ToUpper(ProjectName) + "_BACKUP_PASSWORD_NEW"
	t.Setenv(environmentName, "replacement-secret")
	password, err := readNewScheduledBackupPassword()
	if err != nil || password != "replacement-secret" {
		t.Fatalf("readNewScheduledBackupPassword() = %q, %v", password, err)
	}
	t.Setenv(environmentName, " ")
	if _, err := readNewScheduledBackupPassword(); err == nil {
		t.Fatal("readNewScheduledBackupPassword accepted an explicitly empty environment value")
	}
}

func TestVerifyBackupCandidatesContinuesAfterFailure(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	validPath := filepath.Join(root, "valid.tar.gz")
	if _, err := backup.CreateSnapshot(validPath, backup.BackupOptions{
		ConfigDir: configDir, SourceDriver: "postgres", AppVersion: "test",
	}, time.Now().UTC()); err != nil {
		t.Fatalf("CreateSnapshot() error = %v", err)
	}
	invalidPath := filepath.Join(root, "invalid.tar.gz")
	if err := os.WriteFile(invalidPath, []byte("invalid archive"), 0o600); err != nil {
		t.Fatal(err)
	}

	results := verifyBackupCandidates([]string{invalidPath, validPath}, filepath.Join(root, "workspace"), "")
	if len(results) != 2 {
		t.Fatalf("verifyBackupCandidates() returned %d results, want 2", len(results))
	}
	if results[0].Err == nil {
		t.Fatal("invalid archive passed verification")
	}
	if results[1].Err != nil || results[1].Manifest.SourceDriver != "postgres" {
		t.Fatalf("valid archive was not verified after prior failure: manifest=%+v error=%v", results[1].Manifest, results[1].Err)
	}
}

func TestVerifyBackupCandidatesReportsPasswordMismatch(t *testing.T) {
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "server.yml"), []byte("server: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wrongPasswordPath := filepath.Join(root, "old-password.tar.gz.enc")
	if _, err := backup.CreateSnapshot(wrongPasswordPath, backup.BackupOptions{
		ConfigDir: configDir, SourceDriver: "postgres", Password: "old password",
	}, time.Now().UTC()); err != nil {
		t.Fatalf("CreateSnapshot() with old password: %v", err)
	}
	matchingPasswordPath := filepath.Join(root, "current-password.tar.gz.enc")
	if _, err := backup.CreateSnapshot(matchingPasswordPath, backup.BackupOptions{
		ConfigDir: configDir, SourceDriver: "postgres", Password: "current password",
	}, time.Now().UTC().Add(time.Second)); err != nil {
		t.Fatalf("CreateSnapshot() with current password: %v", err)
	}
	corruptPlainPath := filepath.Join(root, "corrupt-plain.tar.gz")
	if err := os.WriteFile(corruptPlainPath, []byte("not a valid archive"), 0o600); err != nil {
		t.Fatalf("write corrupt plain archive: %v", err)
	}

	results := verifyBackupCandidates([]string{wrongPasswordPath, matchingPasswordPath, corruptPlainPath}, filepath.Join(root, "workspace"), "current password")
	if len(results) != 3 {
		t.Fatalf("verifyBackupCandidates() returned %d results, want 3", len(results))
	}
	if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "password_mismatch") {
		t.Fatalf("wrong-password result error = %v, want password_mismatch", results[0].Err)
	}
	if results[1].Err != nil {
		t.Fatalf("matching-password archive failed after mismatch: %v", results[1].Err)
	}
	if results[2].Err == nil || strings.Contains(results[2].Err.Error(), "password_mismatch") {
		t.Fatalf("corrupt plain archive error = %v, want corruption without password_mismatch", results[2].Err)
	}
}

func TestPublishBackupNoReplacePreservesExistingArchive(t *testing.T) {
	directory := t.TempDir()
	staged := filepath.Join(directory, ".staged")
	destination := filepath.Join(directory, "backup.tar.gz")
	if err := os.WriteFile(staged, []byte("new verified backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, []byte("existing valid backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := publishBackupNoReplace(staged, destination); err == nil {
		t.Fatal("publishBackupNoReplace replaced an existing archive")
	}
	got, err := os.ReadFile(destination)
	if err != nil || string(got) != "existing valid backup" {
		t.Fatalf("existing backup after failed publish = %q, %v", got, err)
	}
	got, err = os.ReadFile(staged)
	if err != nil || string(got) != "new verified backup" {
		t.Fatalf("staged backup after failed publish = %q, %v", got, err)
	}
}

func TestWriteSchedulerTaskEnabledPreservesAreaFileAndPermissions(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CONFIG_DIR", configDir)
	dropInDir := filepath.Join(configDir, "server.d")
	if err := os.MkdirAll(dropInDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dropInDir, "maintenance.yml")
	if err := os.WriteFile(path, []byte("scheduler:\n  timezone: UTC\n  backup_daily:\n    enabled: true\n    schedule: 0 2 * * *\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeSchedulerTaskEnabled("backup_daily", false); err != nil {
		t.Fatalf("writeSchedulerTaskEnabled() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"timezone: UTC", "schedule:", "enabled: false"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("maintenance.yml missing %q after update: %s", want, data)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("maintenance.yml permissions = %o, want 600", info.Mode().Perm())
	}
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
