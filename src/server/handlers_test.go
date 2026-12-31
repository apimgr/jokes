package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	commonformat "github.com/apimgr/jokes/src/common/format"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/health"
	"github.com/apimgr/jokes/src/pgp"
	models "github.com/apimgr/jokes/src/server/model"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
	"github.com/go-chi/chi/v5"
	xhtml "golang.org/x/net/html"
)

type testRouter struct {
	*chi.Mux
	routes []testRoute
}

type testRoute struct {
	Method string
	Path   string
}

func newStdTestRouter() *testRouter {
	return &testRouter{Mux: chi.NewRouter()}
}

func (router *testRouter) Use(middleware ...func(http.Handler) http.Handler) {
	router.Mux.Use(middleware...)
}

func (router *testRouter) GET(path string, handler any) {
	router.add(http.MethodGet, path, handler)
}

func (router *testRouter) HEAD(path string, handler any) {
	router.add(http.MethodHead, path, handler)
}

func (router *testRouter) POST(path string, handler any) {
	router.add(http.MethodPost, path, handler)
}

func (router *testRouter) NoRoute(handler func(*RequestContext)) {
	router.NotFound(ContextHandler(handler))
}

func (router *testRouter) Routes() []testRoute {
	return append([]testRoute(nil), router.routes...)
}

func (router *testRouter) add(method, path string, handler any) {
	originalPath := path
	for _, segment := range strings.Split(path, "/") {
		if strings.HasPrefix(segment, ":") {
			path = strings.Replace(path, segment, "{"+strings.TrimPrefix(segment, ":")+"}", 1)
		}
		if strings.HasPrefix(segment, "*") {
			path = strings.Replace(path, segment, "*", 1)
		}
	}
	var httpHandler http.Handler
	switch typed := handler.(type) {
	case func(*RequestContext):
		httpHandler = ContextHandler(typed)
	case func(http.ResponseWriter, *http.Request):
		httpHandler = http.HandlerFunc(typed)
	case http.Handler:
		httpHandler = typed
	default:
		panic("unsupported test handler type")
	}
	router.Method(method, path, httpHandler)
	router.routes = append(router.routes, testRoute{Method: method, Path: originalPath})
}

func testRecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		defer func() {
			if recover() != nil {
				writer.WriteHeader(http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(writer, request)
	})
}

func TestHealthCountUsesSharedLocaleFormatter(t *testing.T) {
	if got := commonformat.Count(1234, "de"); got != "1.234" {
		t.Fatalf("Count(1234, de) = %q, want 1.234", got)
	}
	if got := commonformat.Count(-1234, "de"); got != "-1.234" {
		t.Fatalf("Count(-1234, de) = %q, want -1.234", got)
	}
}

func TestSafeRedirectForRequestKeepsBaseURLAndRejectsExternalTargets(t *testing.T) {
	ConfigureURLResolution("", []string{"10.1.2.3"}, "127.0.0.1", "8080")
	SetBaseURLPrefix("/myapp")
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetBaseURLPrefix("/")
	})

	request := httptest.NewRequest(http.MethodPost, "http://internal/server/preferences", nil)
	for _, target := range []string{"https://attacker.example/", "//attacker.example/", "/server/preferences/sync/import?code=abc", "/myapp/server/preferences/sync/import?code=abc", "/%2e%2e/private"} {
		if got := safeRedirectForRequest(request, target); got != "" {
			t.Errorf("safeRedirectForRequest(%q) = %q, want rejection", target, got)
		}
	}
	for input, want := range map[string]string{
		"/server/help":               "/myapp/server/help",
		"/myapp/server/help#privacy": "/myapp/server/help#privacy",
	} {
		if got := safeRedirectForRequest(request, input); got != want {
			t.Errorf("safeRedirectForRequest(%q) = %q, want %q", input, got, want)
		}
	}

	request.RemoteAddr = "10.1.2.3:9000"
	request.Header.Set("X-Forwarded-Prefix", "/proxy")
	if got := safeRedirectForRequest(request, "/server/help"); got != "/proxy/server/help" {
		t.Fatalf("trusted-prefix redirect = %q", got)
	}
}

func TestIdentifyOwnerCookieIsReadOnly(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 25)
	if err != nil {
		t.Fatalf("NewManager() error = %v", err)
	}
	ownerID, raw, _, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatalf("Issue() error = %v", err)
	}
	SetTokenManager(manager, "", "")
	t.Cleanup(func() { SetTokenManager(nil, "", "") })
	request := httptest.NewRequest(http.MethodPost, "/server/preferences/token/rotate", nil)
	request.AddCookie(&http.Cookie{Name: ownerCookieName, Value: raw})
	identity, err := IdentifyOwnerCookie(context.Background(), request)
	if err != nil {
		t.Fatalf("IdentifyOwnerCookie() error = %v", err)
	}
	if identity.OwnerID != ownerID || identity.Kind != "primary" {
		t.Fatalf("identity = (%q, %q), want owner %q and primary", identity.OwnerID, identity.Kind, ownerID)
	}
	var lastUsed sql.NullInt64
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, "SELECT last_used_at FROM api_tokens WHERE id = ?", identity.TokenID).Scan(&lastUsed)
	}); err != nil {
		t.Fatalf("read token last_used_at: %v", err)
	}
	if lastUsed.Valid {
		t.Fatalf("read-only identity lookup updated last_used_at to %d", lastUsed.Int64)
	}
}

func loadFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "jokes.json")

	data := models.JokesData{
		Jokes: []models.Joke{
			{ID: 1, Joke: "Chuck Norris counted to infinity twice.", Categories: []string{"dev"}},
			{ID: 2, Joke: "Chuck Norris can divide by zero.", Categories: []string{"dev"}},
		},
		Categories: []string{"dev"},
	}

	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("failed to marshal fixture: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}
	if err := models.LoadJokes(path); err != nil {
		t.Fatalf("LoadJokes() error = %v", err)
	}
	models.SetPublicIDs(map[int]string{
		1: "11111111-1111-4111-8111-111111111111",
		2: "22222222-2222-4222-8222-222222222222",
	})
}

func TestSecurityReportIsEncryptedAndStatusTokenIsSingleUse(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	SetSecurityInstallationSecret([]byte("0123456789abcdef0123456789abcdef"))
	SetSecurityReportStorage(store, []byte("abcdef0123456789abcdef0123456789"))
	t.Cleanup(func() {
		SetSecurityReportStorage(nil, nil)
		SetSecurityReportNotifier(nil)
		SetSecurityInstallationSecret(nil)
	})
	var statusToken, notificationLanguage string
	SetSecurityReportNotifier(func(notification SecurityReportNotification) (bool, bool) {
		statusToken = notification.StatusToken
		notificationLanguage = notification.RequestLanguage
		if notification.TrackingID == "" || !strings.Contains(notification.StatusURL, notification.TrackingID) {
			t.Error("security notification omitted status link data")
		}
		if strings.Contains(string(notification.EncryptedBody), "sensitive reproduction details") {
			t.Error("notification contains plaintext report body")
		}
		return true, false
	})
	now := time.Now().UTC()
	values := map[string]string{
		"name": "Researcher", "email": "researcher@example.org", "researcher_gpg": "",
		"component": "API", "severity": "high", "summary": "Authorization bypass",
		"steps": "sensitive reproduction details", "impact": "read protected data",
		"suggested_fix": "", "cve_requested": "false", "disclosure_days": "90",
		"credit_preference": "no", "credit_handle": "", "coordinated_disclosure": "true",
	}
	request := httptest.NewRequest(http.MethodPost, "https://example.org/server/contact", nil)
	request.AddCookie(&http.Cookie{Name: "lang", Value: "fr"})
	request.Header.Set("Accept-Language", "es")
	trackingID, acknowledged, err := storeSecurityReport(CurrentSecurityID(now), values, "test-agent", request, now)
	if err != nil {
		t.Fatalf("storeSecurityReport() error = %v", err)
	}
	if !validSecurityTrackingID(trackingID) || statusToken == "" {
		t.Fatalf("tracking ID/token = %q / %q", trackingID, statusToken)
	}
	if acknowledged {
		t.Fatal("test notifier claimed to acknowledge the researcher")
	}
	if notificationLanguage != "fr" {
		t.Fatalf("security report request language = %q, want cookie language fr", notificationLanguage)
	}
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		var body, contact []byte
		if err := db.QueryRowContext(ctx, `SELECT body_enc, contact_enc FROM security_reports WHERE tracking_id = ?`, trackingID).Scan(&body, &contact); err != nil {
			return err
		}
		if strings.Contains(string(body), "sensitive reproduction details") || strings.Contains(string(contact), "researcher@example.org") {
			t.Error("security report table contains plaintext report or contact data")
		}
		return nil
	}); err != nil {
		t.Fatalf("read encrypted security report: %v", err)
	}
	router := newTestRouter(t)
	var consumedRequestURI string
	router.GET("/server/security/report/:tracking_id", func(c *RequestContext) {
		ServeSecurityReportStatus(c)
		consumedRequestURI = c.Request.RequestURI
	})
	statusPath := "/server/security/report/" + trackingID + "?token=" + url.QueryEscape(statusToken)
	response := httptest.NewRecorder()
	statusRequest := httptest.NewRequest(http.MethodGet, statusPath, nil)
	router.ServeHTTP(response, statusRequest)
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("status page response = %d, headers=%v", response.Code, response.Header())
	}
	if consumedRequestURI != statusRequest.URL.Path || strings.Contains(consumedRequestURI, statusToken) {
		t.Fatal("status token was not removed from the request URL after use")
	}
	if strings.Contains(response.Body.String(), "sensitive reproduction details") || strings.Contains(response.Body.String(), statusToken) || !strings.Contains(response.Body.String(), "Received") {
		t.Fatal("status page revealed report content/token or omitted its triage status")
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, statusPath, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("second same-day status page response = %d, want 404", response.Code)
	}
}

func TestRequestLanguageFallsBackToAcceptLanguage(t *testing.T) {
	request := httptest.NewRequest(http.MethodPost, "https://example.org/server/contact", nil)
	request.Header.Set("Accept-Language", "de-CH,de;q=0.9,en;q=0.8")
	if got := requestLanguage(request); got != "de" {
		t.Fatalf("requestLanguage() = %q, want de", got)
	}
}

func TestResolveResearcherPublicKeyValidatesArmorAndRejectsPrivateURL(t *testing.T) {
	pair, err := pgp.Generate("Researcher <researcher@example.test>", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveResearcherPublicKey(context.Background(), string(pair.PublicArmor))
	if err != nil {
		t.Fatalf("resolve pasted public key: %v", err)
	}
	fingerprint, err := pgp.Fingerprint(resolved)
	if err != nil || fingerprint != pair.Fingerprint {
		t.Fatalf("resolved public key fingerprint = %q, err = %v", fingerprint, err)
	}
	for _, unsafe := range []string{"http://example.test/key.asc", "https://127.0.0.1/key.asc", "https://localhost/key.asc"} {
		if _, err := resolveResearcherPublicKey(context.Background(), unsafe); err == nil {
			t.Errorf("resolveResearcherPublicKey(%q) accepted an unsafe target", unsafe)
		}
	}
}

func TestDialValidatedPublicAddressPinsValidatedDNSAnswer(t *testing.T) {
	var dialAddress string
	lookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("203.0.113.10")}}, nil
	}
	dial := func(_ context.Context, _, address string) (net.Conn, error) {
		dialAddress = address
		connection, peer := net.Pipe()
		_ = peer.Close()
		return connection, nil
	}
	connection, err := dialValidatedPublicAddress(context.Background(), "tcp", "researcher.example:443", lookup, dial)
	if err != nil {
		t.Fatalf("dialValidatedPublicAddress() error = %v", err)
	}
	_ = connection.Close()
	if dialAddress != "203.0.113.10:443" {
		t.Fatalf("dialed address = %q, want the validated DNS answer", dialAddress)
	}

	dialCalled := false
	privateLookup := func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.7")}}, nil
	}
	privateDial := func(context.Context, string, string) (net.Conn, error) {
		dialCalled = true
		return nil, nil
	}
	if _, err := dialValidatedPublicAddress(context.Background(), "tcp", "researcher.example:443", privateLookup, privateDial); err == nil {
		t.Fatal("dialValidatedPublicAddress() accepted a private DNS answer")
	}
	if dialCalled {
		t.Fatal("dialValidatedPublicAddress() dialed after receiving a private DNS answer")
	}
}

func TestContactCaptchaChallengeUsesPersistentSingleUseStorage(t *testing.T) {
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "captcha.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("OpenSQLite() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	SetContactCaptchaStorage(store)
	t.Cleanup(func() { SetContactCaptchaStorage(nil) })
	captcha := issueContactCaptcha()
	parts := strings.Fields(captcha.Question)
	if captcha.ID == "" || len(parts) != 5 {
		t.Fatalf("issued CAPTCHA = %+v", captcha)
	}
	left, errLeft := strconv.Atoi(parts[0])
	right, errRight := strconv.Atoi(parts[2])
	if errLeft != nil || errRight != nil {
		t.Fatalf("CAPTCHA operands = %q and %q", parts[0], parts[2])
	}
	answer := left + right
	if parts[1] == "-" {
		answer = left - right
	}
	if !verifyContactCaptcha(captcha.ID, strconv.Itoa(answer)) {
		t.Fatal("persistent CAPTCHA rejected its correct answer")
	}
	if verifyContactCaptcha(captcha.ID, strconv.Itoa(answer)) {
		t.Fatal("persistent CAPTCHA accepted a second use")
	}
}

func newTestRouter(t *testing.T) *testRouter {
	t.Helper()
	configureTestCSRFSecret()
	if Templates == nil {
		if err := InitTemplates(); err != nil {
			t.Fatalf("InitTemplates() error = %v", err)
		}
	}
	router := newStdTestRouter()
	router.Use(testRecoveryMiddleware)
	router.Use(HTMLBuildHeadersMiddleware())
	return router
}

func configureTestCSRFSecret() {
	SetCSRFTokenSecret([]byte("0123456789abcdef0123456789abcdef"))
}

func configureTestPublicDomain(t *testing.T, domain string) {
	t.Helper()
	ConfigureURLResolution(domain, nil, "127.0.0.1", "")
	t.Cleanup(func() { ConfigureURLResolution("", nil, "", "") })
}

func newTestCSRFToken(t *testing.T) string {
	t.Helper()
	configureTestCSRFSecret()
	recorder := httptest.NewRecorder()
	context := &RequestContext{Writer: recorder, Request: httptest.NewRequest(http.MethodGet, "/", nil)}
	value := issueCSRFToken(context)
	if value == "" {
		t.Fatal("could not issue test CSRF token")
	}
	return value
}

func TestGetTheme(t *testing.T) {
	SetDefaultTheme("dark")
	t.Cleanup(func() { SetDefaultTheme("dark") })
	tests := []struct {
		name      string
		cookie    *http.Cookie
		wantTheme string
	}{
		{"dark cookie", &http.Cookie{Name: "theme", Value: "dark"}, "dark"},
		{"light cookie", &http.Cookie{Name: "theme", Value: "light"}, "light"},
		{"no cookie", nil, "dark"},
		{"invalid cookie value", &http.Cookie{Name: "theme", Value: "purple"}, "dark"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := &RequestContext{Writer: w, Request: req}
			if tt.cookie != nil {
				req.AddCookie(tt.cookie)
			}

			got := getTheme(c)
			if got != tt.wantTheme {
				t.Errorf("getTheme() = %q, want %q", got, tt.wantTheme)
			}
		})
	}
}

func TestGetThemeUsesConfiguredDefault(t *testing.T) {
	SetDefaultTheme("light")
	t.Cleanup(func() { SetDefaultTheme("dark") })
	for _, test := range []struct {
		name      string
		cookie    *http.Cookie
		wantTheme string
	}{
		{name: "no preference cookie", wantTheme: "light"},
		{name: "invalid preference cookie", cookie: &http.Cookie{Name: "theme", Value: "purple"}, wantTheme: "light"},
		{name: "valid preference cookie overrides default", cookie: &http.Cookie{Name: "theme", Value: "auto"}, wantTheme: "auto"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writer := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			context := &RequestContext{Writer: writer, Request: request}
			if test.cookie != nil {
				request.AddCookie(test.cookie)
			}
			if got := getTheme(context); got != test.wantTheme {
				t.Errorf("getTheme() = %q, want %q", got, test.wantTheme)
			}
		})
	}
}

func TestServeHome(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/", ServeHome)

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeHome status = %d, want %d, body = %s", w.Code, http.StatusOK, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Jokes API") {
		t.Errorf("ServeHome body missing expected content, got: %s", w.Body.String())
	}
	for _, expected := range []string{`class="site-main page-home"`, `class="page-header page-header--hero text-center stack"`, `href="/browse"`, `homepage-stats`} {
		if !strings.Contains(w.Body.String(), expected) {
			t.Errorf("ServeHome body missing homepage contract element %q", expected)
		}
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != `"`+AssetStamp+`"` {
		t.Errorf("SSR cache headers = %q / %q, want no-store and build-stamped ETag", w.Header().Get("Cache-Control"), w.Header().Get("ETag"))
	}
	foundBuildCookie := false
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == buildCookieName && cookie.Value == AssetStamp {
			foundBuildCookie = true
		}
	}
	if !foundBuildCookie {
		t.Errorf("SSR response omitted build cookie %q", buildCookieName)
	}
}

func TestHomepageDataIsLocalizedAndMatchesJSONContract(t *testing.T) {
	loadFixture(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/homepage?lang=fr", nil)
	data, err := homepageData(request)
	if err != nil {
		t.Fatalf("homepageData() error = %v", err)
	}
	if data.Title != "Explorer Jokes" || data.Description != "Parcourez et recherchez des blagues sélectionnées par catégorie." {
		t.Fatalf("localized homepage copy = (%q, %q)", data.Title, data.Description)
	}
	if data.Badge != nil || data.LeadComponent != nil || len(data.Actions) != 2 || len(data.Stats) != 2 || data.Sections == nil || len(data.Sections) != 0 {
		t.Fatalf("homepage optional fields are malformed: %#v", data)
	}
	if data.Actions[0].ID != "browse" || !data.Actions[0].Primary || data.Actions[1].Primary || data.Actions[1].ID != "api-reference" {
		t.Fatalf("homepage actions = %#v", data.Actions)
	}
	if data.Stats[0].ID != "total-jokes" || data.Stats[0].Value != commonformat.Count(int64(models.GetJokesCount()), "fr") || data.Stats[1].ID != "categories" || data.Stats[1].Value != commonformat.Count(int64(len(models.GetCategories())), "fr") {
		t.Fatalf("homepage live statistics = %#v", data.Stats)
	}

	router := newTestRouter(t)
	router.GET("/api/v1/homepage", ServeHomepageJSON)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/homepage?lang=fr", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("homepage API status = %d, want 200: %s", response.Code, response.Body.String())
	}
	var envelope map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode homepage API response: %v", err)
	}
	apiData, ok := envelope["data"].(map[string]any)
	if envelope["ok"] != true || !ok {
		t.Fatalf("homepage API envelope = %#v", envelope)
	}
	for _, key := range []string{"title", "description", "badge", "lead_component", "actions", "stats", "sections"} {
		if _, exists := apiData[key]; !exists {
			t.Errorf("homepage API data is missing required field %q", key)
		}
	}
	if len(apiData) != 7 || apiData["title"] != data.Title || apiData["description"] != data.Description {
		t.Fatalf("homepage API data differs from HTML model: %#v", apiData)
	}
}

func TestPublicCollectionCountsUseRequestLocale(t *testing.T) {
	t.Helper()
	directory := t.TempDir()
	filename := filepath.Join(directory, "jokes.json")
	items := make([]models.Joke, 1234)
	for index := range items {
		items[index] = models.Joke{ID: index + 1, Joke: "A localized count fixture.", Categories: []string{"dev"}}
	}
	contents, err := json.Marshal(models.JokesData{Jokes: items, Categories: []string{"dev"}})
	if err != nil {
		t.Fatalf("marshal count fixture: %v", err)
	}
	if err := os.WriteFile(filename, contents, 0o600); err != nil {
		t.Fatalf("write count fixture: %v", err)
	}
	if err := models.LoadJokes(filename); err != nil {
		t.Fatalf("load count fixture: %v", err)
	}
	router := newTestRouter(t)
	router.GET("/", ServeHome)
	router.GET("/categories", ServeCategories)
	router.Get("/jokes/{id}", ContextHandler(ServeJokeByID))
	for _, target := range []struct{ path, want string }{
		{path: "/?lang=de", want: "1.234"},
		{path: "/categories?lang=de", want: "1.234"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, target.path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), target.want) {
			t.Errorf("GET %s = %d, localized count %q absent", target.path, response.Code, target.want)
		}
	}
	restrictedID := "11111111-1111-4111-8111-111111111111"
	request := httptest.NewRequest(http.MethodGet, "/jokes/"+restrictedID, nil)
	request = WithGeoIPDeniedContentIDs(request, []string{"joke:" + restrictedID})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "Page not found") {
		t.Fatalf("restricted joke page = %d %q, want themed 404", response.Code, response.Body.String())
	}
}

func TestFormRedirectFlashCookieAndSSRToast(t *testing.T) {
	t.Run("only non-API POST redirects set the one-use cookie", func(t *testing.T) {
		for _, test := range []struct {
			name, method, path string
			status             int
			wantCookie         bool
			suppressFlash      bool
		}{
			{name: "form redirect", method: http.MethodPost, path: "/server/preferences", status: http.StatusSeeOther, wantCookie: true},
			{name: "GET redirect", method: http.MethodGet, path: "/server/preferences", status: http.StatusSeeOther},
			{name: "API redirect", method: http.MethodPost, path: "/api/jokes", status: http.StatusSeeOther},
			{name: "GraphQL redirect", method: http.MethodPost, path: "/graphql", status: http.StatusSeeOther},
			{name: "form error", method: http.MethodPost, path: "/server/preferences", status: http.StatusBadRequest},
			{name: "reset suppresses flash recreation", method: http.MethodPost, path: "/server/preferences", status: http.StatusSeeOther, suppressFlash: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				request := httptest.NewRequest(test.method, test.path, nil)
				response := httptest.NewRecorder()
				handler := ContextHandler(func(context *RequestContext) {
					if test.suppressFlash {
						context.Header("X-Form-Flash-Suppress", "1")
					}
					context.Writer.WriteHeader(test.status)
				})
				handler.ServeHTTP(response, request)
				if response.Header().Get("X-Form-Flash-Suppress") != "" {
					t.Fatal("internal flash suppression marker escaped into the response")
				}
				found := false
				for _, cookie := range response.Result().Cookies() {
					if cookie.Name == "jokes_form_flash" && cookie.Value == "action_succeeded" && cookie.MaxAge == 30 && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode {
						found = true
					}
				}
				if found != test.wantCookie {
					t.Fatalf("flash cookie present = %t, want %t", found, test.wantCookie)
				}
			})
		}
	})

	t.Run("SSR consumes cookie and renders translated toast", func(t *testing.T) {
		loadFixture(t)
		router := newTestRouter(t)
		router.GET("/", ServeHome)
		request := httptest.NewRequest(http.MethodGet, "/", nil)
		request.AddCookie(&http.Cookie{Name: "jokes_form_flash", Value: "action_succeeded"})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("home status = %d, want 200", response.Code)
		}
		for _, want := range []string{`id="toast-container"`, `data-js-flash-toast`, "Your request was completed."} {
			if !strings.Contains(response.Body.String(), want) {
				t.Errorf("flash page missing %q", want)
			}
		}
		cleared := false
		for _, cookie := range response.Result().Cookies() {
			if cookie.Name == "jokes_form_flash" && cookie.MaxAge < 0 {
				cleared = true
			}
		}
		if !cleared {
			t.Error("SSR response did not clear the one-use flash cookie")
		}
	})
}

func TestPageSEOConfigRendersEscapedMetadataAndStructuredData(t *testing.T) {
	loadFixture(t)
	previousSEO, previousBrand := snapshotSEOConfig()
	t.Cleanup(func() { SetSEOConfig(previousSEO, previousBrand) })
	SetSEOConfig(config.SEOConfig{
		Keywords: []string{"jokes", "humor"}, Author: "Jokes team", OGImage: "https://cdn.example.test/cover.png",
		TwitterHandle: "@jokes", Verification: config.VerificationSEOConfig{Google: "AbC123"},
		MetaTags: map[string]string{"theme-color": "#fff&blue"},
	}, config.BrandingConfig{Title: "Jokes API", Tagline: "Curated humor", Logo: "https://cdn.example.test/logo.png"})
	router := newTestRouter(t)
	router.Use(SEOHeadersMiddleware())
	router.GET("/", ServeHome)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://jokes.example.test/", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("home response = %d", response.Code)
	}
	for _, want := range []string{
		`name="keywords" content="jokes, humor"`, `name="author" content="Jokes team"`,
		`property="og:image" content="https://cdn.example.test/cover.png"`, `name="twitter:card"`,
		`src="https://cdn.example.test/logo.png" alt="Jokes API"`,
		`name="google-site-verification" content="AbC123"`, `name="theme-color" content="#fff&amp;blue"`,
		`name="robots" content="index,follow"`, `type="application/ld+json"`, `"@context":"https://schema.org"`,
	} {
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("page SEO missing %q", want)
		}
	}
	if response.Header().Get("X-Robots-Tag") != "" {
		t.Fatalf("public page received noindex header %q", response.Header().Get("X-Robots-Tag"))
	}
}

func TestOfflineCacheSignalIsLimitedToAnonymousFormFreePages(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/server/:page", ServeServerInfo)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	if response.Code != http.StatusOK || response.Header().Get("X-Offline-Cache") != "public" {
		t.Fatalf("anonymous about page response = %d, offline cache header %q", response.Code, response.Header().Get("X-Offline-Cache"))
	}
	vary := response.Header().Values("Vary")
	varyCookie, varyLanguage := false, false
	for _, value := range vary {
		for _, field := range strings.Split(value, ",") {
			switch strings.ToLower(strings.TrimSpace(field)) {
			case "cookie":
				varyCookie = true
			case "accept-language":
				varyLanguage = true
			}
		}
	}
	if !varyCookie || !varyLanguage || response.Header().Get("X-Offline-Variant") == "" || !strings.Contains(response.Body.String(), `<meta name="offline-variant" content="`) {
		t.Fatalf("eligible public page is missing the offline variant response contract: vary=%q variant=%q", vary, response.Header().Get("X-Offline-Variant"))
	}
	cookies := response.Result().Cookies()
	if strings.Count(response.Body.String(), "<form") != 5 || !strings.Contains(response.Body.String(), `class="theme-toggle-form"`) || len(cookies) != 2 {
		t.Fatalf("offline-cacheable page must contain the shared theme and consent forms with build/CSRF cookies: %v", cookies)
	}
	cookieNames := map[string]bool{}
	for _, cookie := range cookies {
		cookieNames[cookie.Name] = true
	}
	if !cookieNames[buildCookieName] || !cookieNames[csrfCookieName] {
		t.Fatalf("offline-cacheable page cookies = %v, want build and CSRF cookies", cookieNames)
	}

	queryLocalizedRequest := httptest.NewRequest(http.MethodGet, "/server/about?lang=fr", nil)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, queryLocalizedRequest)
	if response.Header().Get("X-Offline-Cache") != "" {
		t.Fatal("query-personalized page received X-Offline-Cache: public")
	}
	for _, cookie := range []*http.Cookie{
		{Name: "lang", Value: "fr"},
		{Name: "theme", Value: "light"},
		{Name: "cookie_consent", Value: "essential=true"},
		{Name: "ccpa_opt_out", Value: "true"},
		{Name: "dismissed_announcements", Value: "maintenance-1"},
	} {
		request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
		request.AddCookie(cookie)
		response = httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Header().Get("X-Offline-Cache") != "public" {
			t.Errorf("rendering-state cookie %q prevented a variant cache entry", cookie.Name)
		}
		if cookie.Name == "lang" && !strings.Contains(response.Body.String(), `<html lang="fr"`) {
			t.Error("language-cookie variant did not render in French")
		}
	}
	ownerContextRequest := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	ownerContextRequest.AddCookie(&http.Cookie{Name: "jokes_owner_context", Value: "1"})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, ownerContextRequest)
	if response.Header().Get("X-Offline-Cache") != "" {
		t.Fatal("owner-context marker received X-Offline-Cache: public")
	}
	consentedRequest := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	consentedRequest.AddCookie(&http.Cookie{Name: "cookie_consent", Value: "essential=true"})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, consentedRequest)
	if response.Header().Get("X-Offline-Cache") != "public" {
		t.Fatal("consent cookie did not receive a variant cache signal")
	}
	restrictedRequest := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	restrictedRequest = WithGeoIPDeniedContentIDs(restrictedRequest, []string{"joke:00000000-0000-4000-8000-000000000001"})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, restrictedRequest)
	if response.Header().Get("X-Offline-Cache") != "" {
		t.Fatal("GeoIP-filtered response received an offline-cache signal")
	}
	localizedHeaderRequest := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	localizedHeaderRequest.Header.Set("Accept-Language", "fr-FR,fr;q=0.9")
	localizedHeaderRequest.AddCookie(&http.Cookie{Name: buildCookieName, Value: AssetStamp})
	validCSRFToken := newTestCSRFToken(t)
	localizedHeaderRequest.AddCookie(&http.Cookie{Name: csrfCookieName, Value: validCSRFToken})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, localizedHeaderRequest)
	if response.Header().Get("X-Offline-Cache") != "public" || !strings.Contains(response.Body.String(), `<html lang="fr"`) || !strings.Contains(response.Body.String(), validCSRFToken) {
		t.Fatal("offline-cacheable page did not preserve the permitted shared-theme CSRF form and language variant")
	}
	previousPrivacy := privacySettings
	SetPrivacySettings(PrivacySettings{Sold: true})
	t.Cleanup(func() { SetPrivacySettings(previousPrivacy) })
	privacyResponse := httptest.NewRecorder()
	router.ServeHTTP(privacyResponse, httptest.NewRequest(http.MethodGet, "/server/privacy", nil))
	if privacyResponse.Header().Get("X-Offline-Cache") != "" || !strings.Contains(privacyResponse.Body.String(), `action="/server/ccpa"`) {
		t.Fatal("privacy page with its own CCPA form must not be marked for offline caching")
	}
}

func TestServeHealthSharesCanonicalSnapshotAcrossFormats(t *testing.T) {
	loadFixture(t)
	previousHealth := HealthSnapshot()
	previousChecks := healthChecks
	t.Cleanup(func() {
		SetHealthOperationalState(previousHealth.Status, previousHealth.PendingRestart, previousHealth.RestartReason)
		SetHealthDegradedReasons(previousHealth.DegradedReasons)
		SetHealthMaintenanceInfo(previousHealth.Maintenance)
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
	})
	SetBrandingIdentity("Jokes Test", "A changing collection", "A short service description")
	t.Cleanup(func() {
		SetBrandingIdentity("Jokes API", "Curated jokes for web, API, and CLI.", "A public, read-only jokes catalog and API with a companion command-line client.")
	})
	router := newTestRouter(t)
	router.GET("/server/healthz", ServeHealth)

	jsonResponse := httptest.NewRecorder()
	jsonRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	jsonRequest.Header.Set("Accept", "application/json")
	router.ServeHTTP(jsonResponse, jsonRequest)
	var health HealthResponse
	if err := json.Unmarshal(jsonResponse.Body.Bytes(), &health); err != nil {
		t.Fatalf("health JSON is invalid: %v", err)
	}
	if health.Project.Name != "Jokes Test" || health.Project.Tagline != "A changing collection" || health.Project.Description != "A short service description" || health.Checks.DataJokes != "ok" || health.Stats.JokesTotal != 2 {
		t.Fatalf("health snapshot does not reflect the loaded app: %#v", health)
	}
	if health.Checks.Database != "error" || health.Status != "unhealthy" || jsonResponse.Code != http.StatusServiceUnavailable {
		t.Fatalf("health reported an unavailable database as working: status=%d body=%s", jsonResponse.Code, jsonResponse.Body.String())
	}

	textRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	textRequest.Header.Set("Accept", "text/plain")
	textResponse := httptest.NewRecorder()
	router.ServeHTTP(textResponse, textRequest)
	if !strings.Contains(textResponse.Body.String(), "Database: Error") || !strings.Contains(textResponse.Body.String(), "Joke dataset: OK") || strings.Contains(textResponse.Body.String(), "checks.database:") {
		t.Fatalf("health text did not use the canonical snapshot: %s", textResponse.Body.String())
	}

	htmlRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	htmlRequest.Header.Set("Accept", "text/html")
	htmlResponse := httptest.NewRecorder()
	router.ServeHTTP(htmlResponse, htmlRequest)
	if !strings.Contains(htmlResponse.Body.String(), "Component status") || !strings.Contains(htmlResponse.Body.String(), "Joke dataset") {
		t.Fatalf("health HTML did not render component status: %s", htmlResponse.Body.String())
	}
	SetHealthChecks("ok", "ok", "ok", "ok")
	SetHealthDegradedReasons([]string{"server_token_invalid", "config_conflict", "not_public"})
	SetHealthOperationalState("healthy", false, nil)
	degradedResponse := httptest.NewRecorder()
	degradedRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	degradedRequest.Header.Set("Accept", "application/json")
	router.ServeHTTP(degradedResponse, degradedRequest)
	var degraded HealthResponse
	if err := json.Unmarshal(degradedResponse.Body.Bytes(), &degraded); err != nil {
		t.Fatalf("degraded health JSON is invalid: %v", err)
	}
	if degraded.Status != "degraded" || !slices.Equal(degraded.DegradedReasons, []string{"server_token_invalid"}) {
		t.Fatalf("degraded health payload = status %q, reasons %v", degraded.Status, degraded.DegradedReasons)
	}
	if text := FormatHealthAPIText(degraded); !strings.Contains(text, "status: degraded\ndegraded_reasons: server_token_invalid\n") {
		t.Fatalf("API health text omitted the stable degraded reasons: %s", text)
	}
	degradedHTMLRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	degradedHTMLRequest.Header.Set("Accept", "text/html")
	degradedHTMLResponse := httptest.NewRecorder()
	router.ServeHTTP(degradedHTMLResponse, degradedHTMLRequest)
	if !strings.Contains(degradedHTMLResponse.Body.String(), "Degraded reasons") || !strings.Contains(degradedHTMLResponse.Body.String(), "Operator token is malformed") || strings.Contains(degradedHTMLResponse.Body.String(), "Conflicting legacy configuration aliases") {
		t.Fatalf("health HTML omitted translated degraded reasons: %s", degradedHTMLResponse.Body.String())
	}

	SetHealthDegradedReasons(nil)
	SetHealthOperationalState("healthy", true, []string{"server.port"})
	textRequest = httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	textRequest.Header.Set("Accept", "text/plain")
	textResponse = httptest.NewRecorder()
	router.ServeHTTP(textResponse, textRequest)
	textBody := textResponse.Body.String()
	restartIndex := strings.Index(textBody, "Restart required")
	reasonIndex := strings.Index(textBody, "Changed settings: One or more settings require a restart to take effect.")
	versionIndex := strings.Index(textBody, "Version:")
	if restartIndex < 0 || reasonIndex < restartIndex || versionIndex < reasonIndex {
		t.Fatalf("frontend health text omitted or misplaced restart state: %s", textBody)
	}
	if strings.Contains(textBody, "server.port") {
		t.Fatalf("frontend health text exposed a raw restart setting: %s", textBody)
	}
	if apiText := FormatHealthAPIText(HealthResponse{PendingRestart: true, RestartReason: []string{"server.port"}}); !strings.Contains(apiText, "restart_reason: server.port") {
		t.Fatalf("API health text lost its machine-readable restart reason: %s", apiText)
	}

	SetHealthOperationalState("maintenance", true, []string{"server.port"})
	SetHealthMaintenanceInfo(&MaintenanceInfo{Reason: "database_connection", Message: "Retrying"})
	htmlRequest = httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	htmlRequest.Header.Set("Accept", "text/html")
	htmlResponse = httptest.NewRecorder()
	router.ServeHTTP(htmlResponse, htmlRequest)
	htmlBody := htmlResponse.Body.String()
	restartIndex = strings.Index(htmlBody, `id="health-restart-heading"`)
	maintenanceIndex := strings.Index(htmlBody, `id="maintenance-details-heading"`)
	versionIndex = strings.Index(htmlBody, `id="health-version-heading"`)
	if restartIndex < 0 || maintenanceIndex < restartIndex || versionIndex < maintenanceIndex {
		t.Fatalf("health HTML sections are out of canonical order: restart=%d maintenance=%d version=%d body=%s", restartIndex, maintenanceIndex, versionIndex, htmlBody)
	}
	if !strings.Contains(htmlBody, "One or more settings require a restart to take effect.") || strings.Contains(htmlBody, "server.port") {
		t.Fatalf("health HTML did not translate the restart guidance or exposed a raw setting: %s", htmlBody)
	}
}

func TestCachedHealthSnapshotKeepsPersistedFieldsUntilRefresh(t *testing.T) {
	cachedHealthSnapshot.RLock()
	previousSnapshot := cloneHealthResponse(cachedHealthSnapshot.value)
	previousLoaded := cachedHealthSnapshot.loaded
	cachedHealthSnapshot.RUnlock()
	defer func() {
		cachedHealthSnapshot.Lock()
		cachedHealthSnapshot.value = previousSnapshot
		cachedHealthSnapshot.loaded = previousLoaded
		cachedHealthSnapshot.Unlock()
	}()
	healthMetrics.Lock()
	previousTotal := healthMetrics.total
	previousBuckets := healthMetrics.buckets
	previousActive := healthMetrics.active
	healthMetrics.Unlock()
	defer func() {
		healthMetrics.Lock()
		healthMetrics.total = previousTotal
		healthMetrics.buckets = previousBuckets
		healthMetrics.active = previousActive
		healthMetrics.Unlock()
	}()
	RefreshHealthSnapshot()
	first := CachedHealthSnapshot()
	healthMetrics.Lock()
	healthMetrics.total++
	healthMetrics.active++
	healthMetrics.Unlock()
	second := CachedHealthSnapshot()
	if first.Timestamp != second.Timestamp || first.Uptime != second.Uptime || first.Stats.RequestsTotal != second.Stats.RequestsTotal || first.Stats.Requests24h != second.Stats.Requests24h || first.Stats.ActiveConns != second.Stats.ActiveConns || first.Stats.JokesTotal != second.Stats.JokesTotal {
		t.Fatalf("cached health fields changed between refreshes: first=%#v second=%#v", first, second)
	}
	RefreshHealthSnapshot()
	third := CachedHealthSnapshot()
	if third.Stats.RequestsTotal != second.Stats.RequestsTotal+1 {
		t.Fatalf("explicit refresh did not publish updated counters: before=%d after=%d", second.Stats.RequestsTotal, third.Stats.RequestsTotal)
	}
	if third.Stats.ActiveConns != second.Stats.ActiveConns+1 {
		t.Fatalf("explicit refresh did not publish updated active connections: before=%d after=%d", second.Stats.ActiveConns, third.Stats.ActiveConns)
	}
}

func TestServeHealthRequiresExplicitAcceptedMediaTypes(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/server/healthz", ServeHealth)
	tests := []struct {
		name        string
		accept      string
		userAgent   string
		wantContent string
	}{
		{name: "JSONP is not JSON", accept: "application/jsonp", userAgent: "Mozilla/5.0", wantContent: "text/html"},
		{name: "JSON quality zero is not JSON", accept: "application/json;q=0", userAgent: "Mozilla/5.0", wantContent: "text/html"},
		{name: "text quality zero is not text", accept: "text/plain;q=0", userAgent: "Mozilla/5.0", wantContent: "text/html"},
		{name: "JSON parameters are accepted", accept: "application/json; profile=default", userAgent: "Mozilla/5.0", wantContent: "application/json"},
		{name: "CLI falls back to text when JSON is unacceptable", accept: "application/json;q=0", userAgent: "curl/8.0", wantContent: "text/plain"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
			request.Header.Set("Accept", test.accept)
			request.Header.Set("User-Agent", test.userAgent)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, test.wantContent) {
				t.Errorf("Content-Type = %q, want prefix %q", contentType, test.wantContent)
			}
		})
	}
}

func TestOperatorPageContentIsSanitizedAndKeepsPageHeadingLevel(t *testing.T) {
	SetPageContentConfig(config.BrandingContentConfig{
		About:  config.PageContentEntry{Format: "md", Body: "# Operator heading\n\n<script>alert(1)</script>\n\n[contact](/server/contact) [remote contact](https://jokes.example/server/contact) [unsafe](javascript:alert(1))"},
		Footer: config.PageContentEntry{Format: "html", Body: "<p>Operator footer note</p>"},
	}, "")
	t.Cleanup(func() { SetPageContentConfig(config.BrandingContentConfig{}, "") })
	request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	about := string(OperatorHTML(request, "about"))
	for _, forbidden := range []string{"<h1", "<script", "javascript:", `href="/server/contact"`, `href="https://jokes.example/server/contact"`, "onerror="} {
		if strings.Contains(about, forbidden) {
			t.Errorf("about operator content contains %q: %s", forbidden, about)
		}
	}
	if !strings.Contains(about, "<h2>Operator heading</h2>") {
		t.Errorf("Markdown heading was not lowered to h2: %s", about)
	}
	router := newTestRouter(t)
	router.GET("/server/about", ServeServerInfo)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	if !strings.Contains(response.Body.String(), `aria-labelledby="operator-content-heading"><h2 id="operator-content-heading">Additional information</h2>`) {
		t.Error("about operator-content card is missing its labelled heading")
	}
	for _, footerContent := range []string{"Operator footer note", `class="footer-section-link" href="/server/help"`, `class="footer-section-link" href="/server/preferences"`, "/server/about", "/server/privacy", "/server/terms"} {
		if !strings.Contains(response.Body.String(), footerContent) {
			t.Errorf("configured footer omitted custom or default content %q", footerContent)
		}
	}
	document, err := xhtml.Parse(strings.NewReader(response.Body.String()))
	if err != nil {
		t.Fatalf("parse page without configured header content: %v", err)
	}
	var baselineHeader *xhtml.Node
	for _, header := range findElements(document, "header") {
		if hasClass(header, "site-header") {
			baselineHeader = header
			break
		}
	}
	if baselineHeader == nil {
		t.Fatal("page without configured header content has no shared header")
	}
	baselineChildren := elementChildren(baselineHeader)
	if len(baselineChildren) != 1 {
		t.Fatalf("baseline shared header has %d element children, want only the shared container", len(baselineChildren))
	}
	var baselineMarkup bytes.Buffer
	if err := xhtml.Render(&baselineMarkup, baselineChildren[0]); err != nil {
		t.Fatalf("render baseline header container: %v", err)
	}
	SetPageContentConfig(config.BrandingContentConfig{
		About:  config.PageContentEntry{Format: "md", Body: "# Operator heading\n\n<script>alert(1)</script>\n\n[contact](/server/contact) [remote contact](https://jokes.example/server/contact) [unsafe](javascript:alert(1))"},
		Header: config.PageContentEntry{Format: "html", Body: `<img src="/logo.png" alt="Jokes API" onerror="alert(1)"><script>alert(1)</script>`},
	}, "")
	headerResponse := httptest.NewRecorder()
	router.ServeHTTP(headerResponse, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	headerDocument, err := xhtml.Parse(strings.NewReader(headerResponse.Body.String()))
	if err != nil {
		t.Fatalf("parse page with configured header content: %v", err)
	}
	var sharedHeader *xhtml.Node
	for _, header := range findElements(headerDocument, "header") {
		if hasClass(header, "site-header") {
			sharedHeader = header
			break
		}
	}
	if sharedHeader == nil {
		t.Fatal("page with configured header content has no shared header")
	}
	headerChildren := elementChildren(sharedHeader)
	if len(headerChildren) != 2 || !hasClass(headerChildren[0], "container") || headerChildren[1].Data != "img" {
		t.Errorf("configured header content is not the last child of the shared header")
	} else {
		var configuredMarkup bytes.Buffer
		if err := xhtml.Render(&configuredMarkup, headerChildren[0]); err != nil {
			t.Fatalf("render configured header container: %v", err)
		}
		normalizeCSRFToken := func(markup string) string {
			const marker = `name="csrf_token" value="`
			start := strings.Index(markup, marker)
			if start < 0 {
				return markup
			}
			start += len(marker)
			end := strings.IndexByte(markup[start:], '"')
			if end < 0 {
				return markup
			}
			return markup[:start] + "CSRF_TOKEN" + markup[start+end:]
		}
		if normalizeCSRFToken(configuredMarkup.String()) != normalizeCSRFToken(baselineMarkup.String()) {
			t.Errorf("configuring the header fragment changed the shared header container: before=%s after=%s", baselineMarkup.String(), configuredMarkup.String())
		}
	}
	header := string(OperatorHTML(request, "header"))
	if strings.Contains(header, "onerror=") || strings.Contains(header, "<script") || !strings.Contains(header, `<img src="/logo.png" alt="Jokes API"`) {
		t.Errorf("strict header sanitizer output = %s", header)
	}
	SetPageContentConfig(config.BrandingContentConfig{
		Header: config.PageContentEntry{Format: "html", Body: `<img src="/decorative.png">`},
	}, "")
	if withoutAlt := string(OperatorHTML(request, "header")); strings.Contains(withoutAlt, "<img") {
		t.Errorf("header sanitizer retained an image without alt text: %s", withoutAlt)
	}
}

func TestHealthStatsMiddlewareTracksRequests(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "/healthz", want: true},
		{path: "/server/healthz", want: true},
		{path: "/api/healthz.txt", want: true},
		{path: "/api/v1/server/healthz", want: true},
		{path: "/server/metrics", want: true},
		{path: "/api/v1/jokes/metrics", want: false},
		{path: "/other/healthz", want: false},
		{path: "/nested/server/metrics", want: false},
	} {
		if got := healthStatsExcluded(test.path); got != test.want {
			t.Errorf("healthStatsExcluded(%q) = %t, want %t", test.path, got, test.want)
		}
	}
	router := chi.NewRouter()
	router.Use(HealthStatsMiddleware())
	router.Get("/ping", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	router.Get("/server/healthz", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	router.Get("/server/metrics", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	router.Get("/api/v1/jokes/metrics", func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusNoContent) })
	before := currentHealthStats()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ping", nil))
	after := currentHealthStats()
	if response.Code != http.StatusNoContent {
		t.Fatalf("request status = %d, want 204", response.Code)
	}
	if after.RequestsTotal != before.RequestsTotal+1 || after.Requests24h != before.Requests24h+1 || after.ActiveConns != 0 {
		t.Fatalf("health request counters before=%+v after=%+v", before, after)
	}
	probeResponse := httptest.NewRecorder()
	router.ServeHTTP(probeResponse, httptest.NewRequest(http.MethodGet, "/server/healthz", nil))
	afterProbe := currentHealthStats()
	if afterProbe.RequestsTotal != after.RequestsTotal || afterProbe.Requests24h != after.Requests24h || afterProbe.ActiveConns != 0 {
		t.Fatalf("health probe was counted in request totals: before=%+v after=%+v", after, afterProbe)
	}
	metricsResponse := httptest.NewRecorder()
	router.ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/server/metrics", nil))
	afterMetrics := currentHealthStats()
	if afterMetrics.RequestsTotal != afterProbe.RequestsTotal || afterMetrics.Requests24h != afterProbe.Requests24h {
		t.Fatalf("metrics scrape was counted in request totals: before=%+v after=%+v", afterProbe, afterMetrics)
	}
	resourceResponse := httptest.NewRecorder()
	router.ServeHTTP(resourceResponse, httptest.NewRequest(http.MethodGet, "/api/v1/jokes/metrics", nil))
	afterResource := currentHealthStats()
	if afterResource.RequestsTotal != afterMetrics.RequestsTotal+1 || afterResource.Requests24h != afterMetrics.Requests24h+1 {
		t.Fatalf("non-scrape metrics path was excluded: before=%+v after=%+v", afterMetrics, afterResource)
	}
}

func TestPersistedHealthRequestStatsJoinProcessCounts(t *testing.T) {
	healthMetrics.Lock()
	previousTotal, previousBuckets, previousActive := healthMetrics.total, healthMetrics.buckets, healthMetrics.active
	healthMetrics.total = 5
	healthMetrics.active = 0
	healthMetrics.buckets = [healthRequestBucketCount]healthRequestBucket{}
	healthMetrics.Unlock()
	t.Cleanup(func() {
		healthMetrics.Lock()
		healthMetrics.total, healthMetrics.buckets, healthMetrics.active = previousTotal, previousBuckets, previousActive
		healthMetrics.Unlock()
	})
	hour := time.Now().Unix() / 3600
	AddPersistedHealthRequestStats(100, []database.HealthRequestBucket{{Hour: hour, Count: 8}})
	total, buckets := HealthRequestStatsSnapshot()
	if total != 105 || len(buckets) != 1 || buckets[0].Hour != hour || buckets[0].Count != 8 {
		t.Fatalf("restored health request statistics = total %d, buckets %+v", total, buckets)
	}
}

func TestFormatHealthAPITextUsesMachineContract(t *testing.T) {
	health := HealthResponse{
		Project: HealthProject{Name: "Jokes API", Tagline: "", Description: "Curated jokes."},
		Status:  "healthy", Version: "1.2.3", GoVersion: "go1.26.0",
		Build:  HealthBuild{Commit: "abc1234", Date: "2026-11-20T10:00:00Z"},
		Uptime: "2d 5h 30m", Mode: "production",
		Timestamp: time.Date(2026, time.November, 23, 10, 30, 45, 999, time.FixedZone("offset", -5*60*60)),
		Features: HealthFeatures{
			Tor:   HealthOverlay{Status: "healthy", Hostname: "abc123.onion"},
			I2P:   HealthI2P{Status: "disabled", State: "disabled", Provider: "none"},
			GeoIP: "active",
		},
		Checks: HealthChecks{Database: "ok", Cache: "ok", Disk: "ok", Scheduler: "ok", Tor: "ok", DataJokes: "ok"},
		Stats:  HealthStats{RequestsTotal: 1234567, Requests24h: 45678, ActiveConns: 42},
	}
	got := FormatHealthAPIText(health)
	for _, want := range []string{
		"project.name: Jokes API\nproject.tagline: \nproject.description: Curated jokes.\nstatus: healthy",
		"uptime: 2d 5h 30m\nmode: production\ntimestamp: 2026-11-23T15:30:45Z",
		"features.tor: healthy abc123.onion\nfeatures.i2p: disabled state=disabled\nfeatures.geoip: active",
		"stats.requests_total: 1234567\nstats.requests_24h: 45678\nstats.active_connections: 42\nstats.jokes_total: 0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("API health text missing %q:\n%s", want, got)
		}
	}
}

func TestFrontendHealthTextIncludesMaintenanceState(t *testing.T) {
	lastAttempt := "2026-11-28T12:01:00Z"
	nextAttempt := "2026-11-28T12:02:00Z"
	lastDisplay := "November 28, 2026 at 7:01:00 AM EST"
	nextDisplay := "November 28, 2026 at 7:02:00 AM EST"
	health := HealthResponse{
		Project: HealthProject{Name: "Jokes"}, Status: "maintenance", Version: "1.2.3",
		Maintenance: &MaintenanceInfo{
			Reason: "database_connection", Message: "Retrying database connection", Since: "2026-11-28T12:00:00Z", SinceDisplay: "November 28, 2026 at 7:00:00 AM EST",
			SelfHealing: SelfHealingInfo{Enabled: true, Attempts: 2, LastAttempt: &lastAttempt, NextAttempt: &nextAttempt, LastAttemptDisplay: &lastDisplay, NextAttemptDisplay: &nextDisplay},
		},
	}
	got := formatHealthText(health, "en")
	for _, want := range []string{"database_connection", "Retrying database connection", "November 28, 2026 at 7:00:00 AM EST", "Attempts: 2", "November 28, 2026 at 7:01:00 AM EST", "November 28, 2026 at 7:02:00 AM EST"} {
		if !strings.Contains(got, want) {
			t.Errorf("frontend health text missing %q:\n%s", want, got)
		}
	}
}

func TestHealthResponseJSONFieldOrderAndHTTPStatuses(t *testing.T) {
	health := HealthResponse{
		Project: HealthProject{Name: "Jokes", Tagline: "Curated", Description: "Catalog"},
		Status:  "maintenance", PendingRestart: true, RestartReason: []string{"server.port"},
		Maintenance: &MaintenanceInfo{Reason: "database_connection", Message: "Retrying", Since: "2026-11-28T12:00:00Z"},
		Version:     "1.2.3", GoVersion: "go1.26.0", Build: HealthBuild{Commit: "abcdef0", Date: "2026-11-28T12:00:00Z"},
		Uptime: "1m", Mode: "production", DBType: "sqlite", DBLocality: "local", Timestamp: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
		Features: HealthFeatures{Tor: HealthOverlay{Status: "disabled"}, I2P: HealthI2P{Status: "disabled"}, GeoIP: "active"},
		Checks:   HealthChecks{Database: "error", Cache: "ok", Disk: "ok", Scheduler: "ok"}, Stats: HealthStats{},
	}
	encoded, err := json.Marshal(health)
	if err != nil {
		t.Fatalf("marshal health response: %v", err)
	}
	keys := []string{`"project":`, `"status":`, `"pending_restart":`, `"restart_reason":`, `"maintenance":`, `"version":`, `"go_version":`, `"build":`, `"uptime":`, `"mode":`, `"db_type":`, `"db_locality":`, `"timestamp":`, `"features":`, `"checks":`, `"stats":`}
	previous := -1
	for _, key := range keys {
		position := strings.Index(string(encoded), key)
		if position <= previous {
			t.Fatalf("health JSON key %s is missing or out of order in %s", key, encoded)
		}
		previous = position
	}
	if !strings.Contains(string(encoded), `"geoip":"active"`) {
		t.Fatalf("health JSON GeoIP state = %s, want literal active", encoded)
	}
	if !strings.Contains(string(encoded), `"db_type":"sqlite"`) || !strings.Contains(string(encoded), `"db_locality":"local"`) {
		t.Fatalf("health JSON omits database identity: %s", encoded)
	}
	for status, expected := range map[string]int{"healthy": http.StatusOK, "degraded": http.StatusOK, "restart_required": http.StatusOK, "unhealthy": http.StatusServiceUnavailable, "maintenance": http.StatusServiceUnavailable, "shutting_down": http.StatusServiceUnavailable} {
		if got := healthHTTPStatus(status); got != expected {
			t.Errorf("healthHTTPStatus(%q) = %d, want %d", status, got, expected)
		}
	}
}

func TestHealthDatabaseIdentityUsesSanitizedStoreState(t *testing.T) {
	healthStateMu.RLock()
	previousType, previousLocality := healthDBType, healthDBLocality
	healthStateMu.RUnlock()
	t.Cleanup(func() { SetHealthDatabase(previousType, previousLocality) })
	SetHealthDatabase("postgres", "remote")
	health := HealthSnapshot()
	if health.DBType != "postgres" || health.DBLocality != "remote" {
		t.Fatalf("health database identity = %q/%q, want postgres/remote", health.DBType, health.DBLocality)
	}
}

func TestHealthGeoIPFeatureRemainsActiveWithoutDatasets(t *testing.T) {
	healthStateMu.RLock()
	previousChecks := healthChecks
	healthStateMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
	})
	SetHealthGeoIP(false, nil)
	if got := HealthSnapshot().Features.GeoIP; got != "active" {
		t.Fatalf("health GeoIP feature = %q, want active even when no datasets are available", got)
	}
}

func TestFrontendHealthTextShowsLocalizedSectionsAndOverlayAddresses(t *testing.T) {
	health := HealthResponse{
		Project: HealthProject{Name: "Jokes", Tagline: "Curated jokes"}, Status: "healthy", Version: "1.2.3",
		GoVersion: "go1.26.0", Build: HealthBuild{Commit: "abcdef0", DisplayDate: "November 28, 2026 at 12:00:00 UTC"},
		UptimeDisplay: "2 days 5 hours", Mode: "production", TimestampDisplay: "November 28, 2026 at 12:00:00 UTC",
		Features: HealthFeatures{Tor: HealthOverlay{Status: "healthy", Hostname: "abc123.onion"}, I2P: HealthI2P{Status: "disabled", Provider: "none"}, GeoIP: "active"},
		Checks:   HealthChecks{Database: "ok", Cache: "ok", Disk: "ok", Scheduler: "ok", Tor: "ok", I2P: "", DataJokes: "ok"},
		Stats:    HealthStats{RequestsTotal: 1234, Requests24h: 56, ActiveConns: 1, JokesTotal: 10},
	}
	output := formatHealthText(health, "en")
	for _, expected := range []string{
		"Jokes - Curated jokes", "Status: All Systems Operational", "Tor: Healthy - abc123.onion", "I2P: Disabled", "GeoIP: Enabled",
		"Database: OK", "Joke dataset: OK", "Total requests: 1,234", "Requests in the last 24 hours: 56",
	} {
		if !strings.Contains(output, expected) {
			t.Errorf("frontend health text missing %q:\n%s", expected, output)
		}
	}
	if strings.Contains(output, "project.name:") || strings.Contains(output, "2026-11-28T12:00:00Z") {
		t.Errorf("frontend health text exposed machine format:\n%s", output)
	}
}

func TestServerPageHubsRenderRegisteredPages(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/help", ServeServerInfo)
	router.GET("/server/help/mcp", ServeServerInfo)
	router.GET("/api/v1/server/help", ServeServerInfoJSON)
	router.GET("/server/preferences", ServePreferences)
	router.GET("/server/preferences/sync", ServePreferenceSync)
	registeredPaths := make([]string, 0)
	for _, hub := range []string{"/server/help", "/server/preferences"} {
		for _, page := range RegisteredHubPages(hub, "en") {
			registeredPaths = append(registeredPaths, page.Path)
		}
	}
	for _, test := range []struct {
		path, title string
	}{
		{path: "/server/help", title: "MCP"},
		{path: "/server/preferences", title: "Sync"},
		{path: "/server/preferences", title: "Owner tokens"},
		{path: "/server/help/mcp", title: "← Help"},
		{path: "/server/preferences/sync", title: "← Preferences"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, test.path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", test.path, w.Code)
		}
		if contentType := w.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
			t.Errorf("GET %s content type = %q, want HTML", test.path, contentType)
		}
		if !strings.Contains(w.Body.String(), test.title) {
			t.Errorf("GET %s does not render registered page title %q", test.path, test.title)
		}
		if test.path == "/server/help/mcp" && !strings.Contains(w.Body.String(), `id="mcp-curl">curl -q -LSsf -X POST`) {
			t.Errorf("GET %s does not render the standard curl flags in the MCP example", test.path)
		}
		for _, registeredPath := range registeredPaths {
			if strings.HasPrefix(registeredPath, strings.TrimSuffix(test.path, "/")+"/") {
				if got := strings.Count(w.Body.String(), `href="`+registeredPath+`"`); got != 1 {
					t.Errorf("GET %s links registered page %s %d times, want once", test.path, registeredPath, got)
				}
			}
		}
		if strings.Contains(test.path, "/server/help/") || strings.Contains(test.path, "/server/preferences/") {
			if got := strings.Count(w.Body.String(), `class="breadcrumb"`); got != 1 {
				t.Errorf("GET %s breadcrumb count = %d, want exactly one", test.path, got)
			}
		}
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/server/help", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/server/help status = %d, want 200", response.Code)
	}
	var payload struct {
		Data struct {
			Pages []struct {
				Path string `json:"path"`
			} `json:"pages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode help JSON: %v", err)
	}
	helpPages := RegisteredHubPages("/server/help", "en")
	if len(payload.Data.Pages) != len(helpPages) {
		t.Fatalf("help JSON lists %d pages, registry has %d", len(payload.Data.Pages), len(helpPages))
	}
	for index, page := range payload.Data.Pages {
		if page.Path != helpPages[index].Path {
			t.Errorf("help JSON page %d = %q, registry path = %q", index, page.Path, helpPages[index].Path)
		}
	}
}

func TestFooterPublishesOnlyRunningOverlayAddresses(t *testing.T) {
	previous := HealthSnapshot().Features
	t.Cleanup(func() {
		SetHealthOverlays(previous.Tor.Enabled, previous.Tor.Running, previous.Tor.State, previous.Tor.Hostname, previous.I2P.Enabled, previous.I2P.Running, previous.I2P.State, previous.I2P.Hostname, previous.I2P.Provider)
	})
	router := newTestRouter(t)
	router.GET("/server/about", ServeServerInfo)
	SetHealthOverlays(true, true, "running", "jokesexample.onion", true, true, "running", "abc123.b32.i2p", "i2pd")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	body := response.Body.String()
	for _, address := range []string{"jokesexample.onion", "abc123.b32.i2p"} {
		if !strings.Contains(body, address) {
			t.Errorf("running overlay address %q is missing from the footer", address)
		}
	}
	if strings.Index(body, "jokesexample.onion") > strings.Index(body, "abc123.b32.i2p") {
		t.Error("footer overlay rows are not ordered Tor then I2P")
	}
	SetHealthOverlays(true, false, "starting", "", true, false, "starting", "", "i2pd")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	if strings.Contains(response.Body.String(), "jokesexample.onion") || strings.Contains(response.Body.String(), "abc123.b32.i2p") {
		t.Error("footer published an overlay address without a running service and address")
	}
}

func TestFooterAddressPlaceholdersRequirePublishedRunningOverlays(t *testing.T) {
	previous := HealthSnapshot().Features
	t.Cleanup(func() {
		SetHealthOverlays(previous.Tor.Enabled, previous.Tor.Running, previous.Tor.State, previous.Tor.Hostname, previous.I2P.Enabled, previous.I2P.Running, previous.I2P.State, previous.I2P.Hostname, previous.I2P.Provider)
	})
	const template = "{onion_address}|{i2p_address}"
	SetHealthOverlays(true, true, "running", "jokesexample.onion", true, true, "running", "abc123.b32.i2p", "i2pd")
	if got := expandPageContentVariables(template, nil, "en"); got != "jokesexample.onion|abc123.b32.i2p" {
		t.Fatalf("running overlay placeholders = %q", got)
	}
	SetHealthOverlays(true, false, "starting", "", true, false, "starting", "", "i2pd")
	if got := expandPageContentVariables(template, nil, "en"); got != "|" {
		t.Fatalf("unavailable overlay placeholders = %q, want empty values", got)
	}
	SetHealthOverlays(false, true, "disabled", "stale.onion", false, true, "disabled", "stale.b32.i2p", "i2pd")
	if got := expandPageContentVariables(template, nil, "en"); got != "|" {
		t.Fatalf("disabled overlay placeholders = %q, want empty values", got)
	}
}

func TestPrivacyPageRendersConfiguredPolicies(t *testing.T) {
	oldPrivacy := privacySettings
	t.Cleanup(func() { SetPrivacySettings(oldPrivacy) })
	SetCCPAEnabled(true)
	SetPrivacySettings(PrivacySettings{
		Sold: true, StoredOnServer: true, ExportAvailable: true, DeletionAvailable: true,
		RetentionPeriod: "Keep records for 90 days.",
		ShowPreferences: true, PreferencesEnabled: false, AnalyticsEnabled: true, ConsentMessage: "Data may be sold.",
		Sharing:    []PrivacySharing{{Condition: "analytics", When: "After consent", Data: "anonymous traffic data"}},
		ThirdParty: []PrivacyService{{Name: "Example Analytics", Purpose: "Traffic metrics", DataSent: "page views", PolicyURL: "https://example.test/privacy"}},
	})
	router := newTestRouter(t)
	router.GET("/server/privacy", ServeServerInfo)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/server/privacy", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("privacy page status = %d", w.Code)
	}
	for _, want := range []string{"Your data may be sold.", "Keep records for 90 days.", "After consent", "anonymous traffic data", "Example Analytics", "Required for security, consent, and core site functions. Always enabled.", `id="cookie-preferences"`, `name="choice" value="save"`, `name="consent_analytics"`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("privacy page missing configured value %q", want)
		}
	}
	if strings.Contains(w.Body.String(), "Remember display settings.") {
		t.Error("disabled preferences category appeared on privacy page")
	}
}

func TestPrivacyPageOmitsCCPAControlsWhenDataIsNotSold(t *testing.T) {
	oldPrivacy := privacySettings
	t.Cleanup(func() { SetPrivacySettings(oldPrivacy) })
	privacy := oldPrivacy
	privacy.Sold = false
	SetPrivacySettings(privacy)
	router := newTestRouter(t)
	router.GET("/server/privacy", ServeServerInfo)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/privacy", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("privacy page status = %d", response.Code)
	}
	if strings.Contains(response.Body.String(), `id="ccpa-opt-out"`) || strings.Contains(response.Body.String(), `action="/server/ccpa"`) {
		t.Fatal("CCPA controls appeared while configured data is not sold")
	}
	if !strings.Contains(response.Body.String(), "Open preferences") || !strings.Contains(response.Body.String(), "Last updated") {
		t.Fatal("privacy page omitted preferences control or last-updated date")
	}
}

func TestPrivacyPageLocalizesBuiltInLegalContent(t *testing.T) {
	oldPrivacy := privacySettings
	t.Cleanup(func() { SetPrivacySettings(oldPrivacy) })
	privacy := oldPrivacy
	privacy.Sold = false
	privacy.StoredOnServer = true
	privacy.RetentionPeriod = "Conservation personnalisée pendant 90 jours."
	privacy.RetentionPeriods = map[string]string{"fr": "Conservation traduite pendant 45 jours.", "default": "Retention fallback."}
	privacy.PreferencesEnabled = true
	privacy.AnalyticsEnabled = false
	SetPrivacySettings(privacy)
	router := newTestRouter(t)
	router.GET("/server/privacy", ServeServerInfo)
	request := httptest.NewRequest(http.MethodGet, "/server/privacy?lang=fr", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("localized privacy page status = %d", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		"Collecte des données", "Utilisation des données", "Sécurité des données", "Conservation des données",
		"Jokes ne collecte que les données nécessaires", "Vos données servent à fournir l’authentification",
		"Les jetons API sont stockés sous forme de condensats SHA-256", "Conservation traduite pendant 45 jours.",
		"Essentiels : toujours activés. Nécessaires à la sécurité, au consentement et aux fonctions essentielles du site. Toujours activés.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("French privacy page missing localized content %q: %s", want, body)
		}
	}
	for _, unwanted := range []string{"Jokes collects only what is needed", "Your data is used to provide", "API tokens are stored as SHA-256 hashes"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("French privacy page contains hardcoded English content %q", unwanted)
		}
	}
}

func TestTermsPageLocalizesAllBuiltInSections(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/terms", ServeServerInfo)
	request := httptest.NewRequest(http.MethodGet, "/server/terms?lang=fr", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("localized terms page status = %d", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{"Acceptation", "Utilisation acceptable", "Garanties et responsabilité", "Modifications", "Droit applicable", "L’utilisation de Jokes vaut acceptation", "Les lois des États-Unis s’appliquent"} {
		if !strings.Contains(body, want) {
			t.Errorf("French terms page missing localized section text %q", want)
		}
	}
	for _, unwanted := range []string{"Using Jokes means accepting", "The laws of the United States apply"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("French terms page contains hardcoded English content %q", unwanted)
		}
	}
}

func TestSecurityPageLocalizesContactLabels(t *testing.T) {
	discoveryMu.RLock()
	oldDiscovery := discovery
	discoveryMu.RUnlock()
	SetDiscoveryConfig("Jokes", "", "v1", 60, "", "security@example.test", "https://github.com/apimgr/jokes/security/advisories/new", time.Now().Add(24*time.Hour))
	t.Cleanup(func() {
		discoveryMu.Lock()
		discovery = oldDiscovery
		discoveryMu.Unlock()
	})
	oldContactEnabled := contactEnabled
	SetContactEnabled(true)
	t.Cleanup(func() { SetContactEnabled(oldContactEnabled) })
	router := newTestRouter(t)
	router.GET("/server/security", ServeServerInfo)
	request := httptest.NewRequest(http.MethodGet, "/server/security?lang=fr", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("localized security page status = %d", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{"Signalement privé de vulnérabilités GitHub", "E-mail:"} {
		if !strings.Contains(body, want) {
			t.Errorf("French security page missing localized contact label %q", want)
		}
	}
	if strings.Contains(body, "GitHub private vulnerability reporting") {
		t.Fatal("French security page rendered a hardcoded English contact label")
	}
}

func TestAboutPageUsesConfiguredBrandAndCurrentBuild(t *testing.T) {
	oldName, oldTagline, oldDescription := currentBrandingIdentity()
	SetBrandingIdentity("Jokes Test", "A changing collection", "A short service description")
	t.Cleanup(func() { SetBrandingIdentity(oldName, oldTagline, oldDescription) })
	router := newTestRouter(t)
	router.GET("/server/about", ServeServerInfo)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("about page status = %d", response.Code)
	}
	for _, value := range []string{"Jokes Test", "A changing collection", "A short service description", "Version", "GitHub", "Documentation", "IP Geolocation by DB-IP"} {
		if !strings.Contains(response.Body.String(), value) {
			t.Errorf("about page missing %q", value)
		}
	}
}

func TestAboutPageLinkLabelsFollowResolvedLanguage(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/about", ServeServerInfo)
	request := httptest.NewRequest(http.MethodGet, "/server/about?lang=fr", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("localized about page status = %d", response.Code)
	}
	if !strings.Contains(response.Body.String(), ">GitHub</a>") || !strings.Contains(response.Body.String(), ">Documentation de l’API</a>") {
		t.Fatalf("about links did not use the resolved French catalog labels: %s", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "Source code and issue tracking") || strings.Contains(response.Body.String(), "Read the documentation") {
		t.Fatal("about page rendered hardcoded English link labels for a French request")
	}
}

func TestAPILinkedTokenCreationUsesPublicMachineRepresentation(t *testing.T) {
	created := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.FixedZone("offset", 2*60*60))
	expires := created.Add(24 * time.Hour)
	record := token.Record{ID: 42, PublicID: "01941f40-0000-7000-8000-000000000001", Kind: "linked", Name: "automation", Scope: "read", Prefix: "own_", Last4: "ABCD", CreatedAt: created, ExpiresAt: &expires}
	response := map[string]any{"ok": true, "data": apiLinkedTokenCreated{apiTokenView: apiTokenRecordView(record), LinkedToken: "own_raw-secret"}}
	body, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("marshal token response: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode token response: %v", err)
	}
	data := envelope["data"].(map[string]any)
	if data["id"] != record.PublicID || data["linked_token"] != "own_raw-secret" || data["token_masked"] == nil || data["record"] != nil || data["token"] != nil {
		t.Fatalf("linked-token response has wrong shape: %s", body)
	}
	if data["created_at"] != created.UTC().Format(time.RFC3339Nano) || data["expires_at"] != expires.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("linked-token timestamps are not RFC 3339 UTC: %s", body)
	}
	if data["id"] == float64(record.ID) {
		t.Fatalf("linked-token response exposed the internal integer ID: %s", body)
	}
}

func TestTokenPageExpiryUsesRequestTimezone(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	expires := time.Date(2026, time.January, 2, 3, 4, 0, 0, time.UTC)
	request := httptest.NewRequest(http.MethodGet, "https://example.test/server/preferences/tokens", nil)
	view := tokenPageView(token.Record{CreatedAt: expires, ExpiresAt: &expires}, request, "en")
	if view.Expires != "01/01/2026" {
		t.Fatalf("token expiry display = %q, want date in configured server timezone", view.Expires)
	}
}

func TestPrivacyJSONReflectsConfiguredPolicies(t *testing.T) {
	oldPrivacy := privacySettings
	oldTracking := CurrentTrackingSettings()
	t.Cleanup(func() { SetPrivacySettings(oldPrivacy) })
	t.Cleanup(func() { SetTrackingSettings(oldTracking) })
	SetCCPAEnabled(true)
	SetPrivacySettings(PrivacySettings{
		Sold: true, StoredOnServer: false, ExportAvailable: false, DeletionAvailable: true,
		RetentionPeriod: "Retain 30 days.", PreferencesEnabled: true, AnalyticsEnabled: false,
		ConsentMessage: "Sold data message", Sharing: []PrivacySharing{{Condition: "analytics", When: "with consent", Data: "event totals"}},
		ThirdParty: []PrivacyService{{Name: "Provider", Purpose: "Metrics", DataSent: "page totals", PolicyURL: "https://example.test/policy"}},
	})
	SetTrackingSettings(TrackingSettings{Type: "plausible", ID: "example.test"})
	router := newStdTestRouter()
	router.GET("/api/v1/server/privacy", ServeServerInfoJSON)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/privacy", nil)
	request.AddCookie(&http.Cookie{Name: "ccpa_opt_out", Value: "true"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var envelope struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode privacy JSON: %v", err)
	}
	data := envelope.Data
	if data["summary"].(map[string]any)["data_sold"] != true || data["summary"].(map[string]any)["data_stored_on_server"] != false {
		t.Fatalf("summary = %#v", data["summary"])
	}
	tracking := data["tracking"].(map[string]any)
	if tracking["enabled"] != false || tracking["type"] != "plausible" || tracking["type_name"] != "Plausible Analytics" {
		t.Fatalf("tracking privacy disclosure = %#v", tracking)
	}
	services := data["third_party"].(map[string]any)["services"].([]any)
	if len(services) != 2 {
		t.Fatalf("third-party services should include configured and tracking providers: %#v", services)
	}
	if data["cookies"].(map[string]any)["analytics"].(map[string]any)["enabled"] != false {
		t.Fatalf("analytics cookie data = %#v", data["cookies"])
	}
	if data["retention"].(map[string]any)["period"] != "Retain 30 days." {
		t.Fatalf("retention = %#v", data["retention"])
	}
	if data["ccpa"].(map[string]any)["user_opted_out"] != true {
		t.Fatalf("ccpa = %#v", data["ccpa"])
	}
}

func TestServeBrowse(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/browse", ServeBrowse)

	req := httptest.NewRequest(http.MethodGet, "/browse?q=infinity", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeBrowse status = %d, want %d, body = %s", w.Code, http.StatusOK, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "counted to infinity") {
		t.Errorf("browse results do not contain expected search match: %s", w.Body.String())
	}
}

func TestServeRandom(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/random", ServeRandom)

	req := httptest.NewRequest(http.MethodGet, "/random", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Random joke") {
		t.Fatalf("ServeRandom response = %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Chuck Norris") {
		t.Errorf("random page missing joke content: %s", w.Body.String())
	}
}

func TestServeJokeByIDAndThemedNotFound(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/jokes/:id", ServeJokeByID)
	router.NoRoute(ServeNotFound)
	for _, test := range []struct {
		path string
		code int
		want string
	}{
		{path: "/jokes/11111111-1111-4111-8111-111111111111", code: http.StatusOK, want: "counted to infinity"},
		{path: "/jokes/99999999-9999-4999-8999-999999999999", code: http.StatusNotFound, want: "Page not found"},
		{path: "/jokes/nope", code: http.StatusNotFound, want: "Page not found"},
		{path: "/missing", code: http.StatusNotFound, want: "Page not found"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.code || !strings.Contains(response.Body.String(), test.want) {
			t.Errorf("GET %s = %d %q, want %d containing %q", test.path, response.Code, response.Body.String(), test.code, test.want)
		}
		if !strings.Contains(response.Header().Get("Content-Type"), "text/html") {
			t.Errorf("GET %s Content-Type = %q, want HTML", test.path, response.Header().Get("Content-Type"))
		}
	}
}

func TestServeCategories(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/categories", ServeCategories)

	req := httptest.NewRequest(http.MethodGet, "/categories", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Categories") {
		t.Fatalf("ServeCategories response = %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "dev") {
		t.Errorf("categories page missing category content: %s", w.Body.String())
	}
}

func TestServeAPIDocs(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/server/docs/swagger", ServeAPIDocs)

	req := httptest.NewRequest(http.MethodGet, "/server/docs/swagger", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/api/v1/jokes/search") {
		t.Fatalf("ServeAPIDocs response = %d %q", w.Code, w.Body.String())
	}
}

func TestPreferenceValues(t *testing.T) {
	input := url.Values{"theme": {"light"}, "lang": {"en"}, "cookie_consent": {"true"}, "csrf_token": {"ignored"}, "unknown": {"ignored"}}
	got := preferenceValues(input)
	if len(got) != 2 || got["theme"] != "light" || got["lang"] != "en" {
		t.Fatalf("preferenceValues() = %#v, want only valid theme/lang", got)
	}
	if got := preferenceValues(url.Values{"theme": {"neon"}}); len(got) != 0 {
		t.Fatalf("preferenceValues(invalid) = %#v, want empty", got)
	}
}

func TestPreferenceValuesReportInvalidNamesAndNormalizeLanguages(t *testing.T) {
	values, ignored := preferenceValuesAndIgnored(url.Values{
		"lang":           {"FR-ca"},
		"theme":          {"neon"},
		"cookie_consent": {"true"},
		"owner_token":    {"secret"},
		"csrf_token":     {"ignored-control"},
	})
	if values["lang"] != "fr" || len(values) != 1 {
		t.Fatalf("preference values = %#v, want normalized language only", values)
	}
	if strings.Join(ignored, ",") != "cookie_consent,owner_token,theme" {
		t.Fatalf("ignored preference names = %#v", ignored)
	}
}

func TestServePreferenceSyncIncludesShareValues(t *testing.T) {
	configureTestPublicDomain(t, "example.test")
	router := newTestRouter(t)
	router.GET("/server/preferences/sync", ServePreferenceSync)
	req := httptest.NewRequest(http.MethodGet, "/server/preferences/sync", nil)
	req.Host = "example.test"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "http://example.test/server/preferences/sync/import?") {
		t.Fatalf("sync page response = %d %q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "Short code") || !strings.Contains(w.Body.String(), "name=\"code\"") {
		t.Fatalf("sync page lacks export or import controls: %s", w.Body.String())
	}
}

func TestPreferenceSyncContentNegotiationHonorsQualityAndHTMLDefault(t *testing.T) {
	for _, test := range []struct {
		accept string
		want   string
	}{
		{accept: "", want: "html"},
		{accept: "*/*", want: "html"},
		{accept: "text/plain", want: "plain"},
		{accept: "application/json", want: "json"},
		{accept: "text/plain;q=0.9, application/json;q=0.4", want: "plain"},
		{accept: "application/json;q=0, text/html;q=0.8, */*;q=0.5", want: "html"},
	} {
		if got := preferenceSyncFormat(test.accept); got != test.want {
			t.Errorf("preferenceSyncFormat(%q) = %q, want %q", test.accept, got, test.want)
		}
	}
}

func TestSavePreferencesAPI(t *testing.T) {
	router := newStdTestRouter()
	router.POST("/api/v1/server/preferences", SavePreferencesAPI)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied":["theme"]`) || !strings.Contains(w.Body.String(), `"theme":"light"`) || !strings.Contains(w.Body.String(), `"prefs":{}`) || !strings.Contains(w.Header().Get("Set-Cookie"), "theme=light") {
		t.Fatalf("SavePreferencesAPI response = %d %q", w.Code, w.Body.String())
	}
}

func TestPreferenceSyncAPIMirrorsContractWithoutCSRF(t *testing.T) {
	configureTestPublicDomain(t, "example.com")
	router := newStdTestRouter()
	router.GET("/api/v1/server/preferences/sync", ServePreferenceSync)
	router.POST("/api/v1/server/preferences/sync", ImportPreferenceSync)
	router.GET("/api/v1/server/preferences/sync/import", ImportPreferenceSync)

	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/sync", nil)
	request.Host = "example.com"
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	var export struct {
		OK   bool `json:"ok"`
		Data struct {
			Theme string            `json:"theme"`
			Lang  string            `json:"lang"`
			Prefs map[string]string `json:"prefs"`
			URL   string            `json:"url"`
			Code  string            `json:"code"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &export); err != nil {
		t.Fatalf("decode sync export response: %v", err)
	}
	if response.Code != http.StatusOK || !export.OK || export.Data.Theme != "dark" || export.Data.Lang != "en" || len(export.Data.Prefs) != 0 || export.Data.URL != "http://example.com/server/preferences/sync/import?lang=en&theme=dark" || export.Data.Code == "" {
		t.Fatalf("sync export response = %d %s", response.Code, response.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/sync", strings.NewReader(`{"code":"dGhlbWU9bGlnaHQ","theme":"dark"}`))
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"theme":"dark"`) || !strings.Contains(response.Body.String(), `"applied":["theme"]`) || !strings.Contains(response.Header().Get("Set-Cookie"), "theme=dark") {
		t.Fatalf("sync import response = %d body=%s cookies=%q", response.Code, response.Body.String(), response.Header().Get("Set-Cookie"))
	}
}

func TestSavePreferencesAPIRequiresPreferenceConsent(t *testing.T) {
	router := newStdTestRouter()
	router.POST("/api/v1/server/preferences", SavePreferencesAPI)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences", strings.NewReader(`{"theme":"light","lang":"es"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"consent_required":true`) || !strings.Contains(w.Body.String(), `"ignored":["lang","theme"]`) {
		t.Fatalf("SavePreferencesAPI response = %d %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("SavePreferencesAPI set a preference cookie without consent: %q", w.Header().Get("Set-Cookie"))
	}
}

func TestPreferencesPageCanSetAndClearCCPAOptOut(t *testing.T) {
	oldPrivacy := privacySettings
	SetPrivacySettings(PrivacySettings{Sold: true, PreferencesEnabled: true})
	SetCCPAEnabled(true)
	t.Cleanup(func() { SetCCPAEnabled(false); SetPrivacySettings(oldPrivacy) })
	router := newTestRouter(t)
	router.GET("/server/preferences", ServePreferences)
	router.POST("/server/preferences", SavePreferences)
	get := httptest.NewRecorder()
	router.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/server/preferences", nil))
	if get.Code != http.StatusOK || !strings.Contains(get.Body.String(), `name="ccpa_opt_out"`) {
		t.Fatalf("preferences page omitted CCPA control: status=%d", get.Code)
	}
	csrf := newTestCSRFToken(t)
	post := func(optOut string) *httptest.ResponseRecorder {
		form := url.Values{"csrf_token": {csrf}, "consent_form": {"1"}, "ccpa_opt_out": {optOut}, "redirect": {"/server/preferences"}}
		request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	response := post("true")
	if response.Code != http.StatusSeeOther || !responseHasCookie(response, "ccpa_opt_out", "true") {
		t.Fatalf("saving CCPA opt-out = %d, cookies=%q", response.Code, response.Result().Cookies())
	}
	response = post("")
	if response.Code != http.StatusSeeOther || !responseHasExpiredCookie(response, "ccpa_opt_out") {
		t.Fatalf("clearing CCPA opt-out = %d, cookies=%q", response.Code, response.Result().Cookies())
	}
}

func TestSavePreferencesDropsInvalidBooleanFieldsAndRedirects(t *testing.T) {
	router := newTestRouter(t)
	router.POST("/server/preferences", SavePreferences)
	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "consent_form": {"1"}, "consent_preferences": {"maybe"}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Location") == "" {
		t.Fatalf("invalid preference boolean response = %d, cookies=%v, body=%s", response.Code, response.Result().Cookies(), response.Body.String())
	}
}

func TestHeaderPreferenceWithoutConsentDoesNotWriteOrExpireCookies(t *testing.T) {
	router := newTestRouter(t)
	router.POST("/server/preferences", SavePreferences)
	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "theme": {"dark"}, "redirect": {"/"}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || !strings.Contains(response.Header().Get("Location"), "consent_required=1") {
		t.Fatalf("header preference without consent = %d location=%q", response.Code, response.Header().Get("Location"))
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == "theme" || cookie.Name == "lang" {
			t.Fatalf("header preference without consent changed cookie %s: %#v", cookie.Name, cookie)
		}
	}
}

func TestPreferencesConsentWithdrawalExpiresStoredPreferenceCookies(t *testing.T) {
	oldPrivacy := privacySettings
	SetPrivacySettings(PrivacySettings{PreferencesEnabled: true})
	t.Cleanup(func() { SetPrivacySettings(oldPrivacy) })
	router := newTestRouter(t)
	router.POST("/server/preferences", SavePreferences)
	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "consent_form": {"1"}, "redirect": {"/server/preferences"}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(&http.Cookie{Name: "lang", Value: "fr"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || !responseHasExpiredCookie(response, "theme") || !responseHasExpiredCookie(response, "lang") {
		t.Fatalf("preference consent withdrawal = %d cookies=%v", response.Code, response.Result().Cookies())
	}
}

func TestConsentRequiredNoticeAndUpdatePromptUseSharedBannerSlot(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	router.GET("/", ServeHome)
	request := httptest.NewRequest(http.MethodGet, "/?consent_required=1", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(body, `href="/server/preferences#privacy"`) || !strings.Contains(body, `class="site-banner site-banner-warning"`) {
		t.Fatalf("consent-required landing notice missing: status=%d", response.Code)
	}
	if strings.Index(body, `href="#site-navigation"`) >= strings.Index(body, `id="site-banner-slot" class="banner-dock"`) || strings.Index(body, `id="site-banner-slot" class="banner-dock"`) >= strings.Index(body, `<header`) {
		t.Fatal("site banner slot is not after the skip links and before the shared header")
	}
	for _, expected := range []string{`class="btn btn-secondary btn-sm btn-decline"`, `class="btn btn-primary btn-sm btn-accept"`} {
		if !strings.Contains(body, expected) {
			t.Errorf("consent banner is missing catalog button classes %q", expected)
		}
	}
	for _, expected := range []string{`id="pwa-update-notice" class="site-banner site-banner-info"`, `id="pwa-update-button"`, `id="pwa-update-later"`, `Update now`, `Later`} {
		if !strings.Contains(body, expected) {
			t.Errorf("shared update banner missing %q", expected)
		}
	}
}

func TestPreferencesPageOmitsHeaderThemeMiniForm(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/preferences", ServePreferences)
	request := httptest.NewRequest(http.MethodGet, "/server/preferences", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `class="theme-toggle-form"`) || !strings.Contains(response.Body.String(), `name="theme"`) {
		t.Fatalf("preferences page theme controls do not match the page contract: status=%d", response.Code)
	}
}

func TestPreferencesResetClearsGuestStateAndPreservesCredentials(t *testing.T) {
	router := newTestRouter(t)
	router.POST("/server/preferences", SavePreferences)
	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "action": {"reset"}}
	request := httptest.NewRequest(http.MethodPost, "/server/preferences", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	request.AddCookie(&http.Cookie{Name: "theme", Value: "light"})
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: "consent"})
	request.AddCookie(&http.Cookie{Name: "jokes_build", Value: "build"})
	request.AddCookie(&http.Cookie{Name: "dismissed_announcements", Value: "maintenance"})
	request.AddCookie(&http.Cookie{Name: ownerCookieName, Value: "owner-credential"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || response.Header().Get("Clear-Site-Data") != `"storage"` {
		t.Fatalf("reset response = %d, Clear-Site-Data=%q", response.Code, response.Header().Get("Clear-Site-Data"))
	}
	for _, name := range []string{"theme", "lang", "cookie_consent", "ccpa_opt_out", "jokes_build", "dismissed_announcements", "jokes_owner_context"} {
		if !responseHasExpiredCookie(response, name) {
			t.Errorf("reset did not expire noncredential cookie %q", name)
		}
	}
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == csrfCookieName || cookie.Name == ownerCookieName {
			t.Errorf("reset altered credential cookie %q", cookie.Name)
		}
	}
}

func TestAnnouncementsRenderDismissWithoutJavaScriptAndRespectPreferencesPage(t *testing.T) {
	loadFixture(t)
	previous := configuredAnnouncements()
	now := time.Now().UTC()
	SetAnnouncements(config.AnnouncementsConfig{Enabled: true, Messages: []config.AnnouncementConfig{{
		ID: "maintenance-test", Type: "warning", Title: "Scheduled maintenance", Message: "Service will restart soon.",
		Start: now.Add(-time.Minute).Format(time.RFC3339), End: now.Add(time.Hour).Format(time.RFC3339), Dismissible: true,
	}}})
	t.Cleanup(func() { SetAnnouncements(previous) })
	router := newTestRouter(t)
	router.GET("/server/about", ServeServerInfo)
	router.GET("/server/preferences", ServePreferences)
	router.POST("/server/announcements/dismiss", DismissAnnouncement)

	request := httptest.NewRequest(http.MethodGet, "/server/about", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `data-announcement-id="maintenance-test"`) || !strings.Contains(response.Body.String(), `action="/server/announcements/dismiss"`) {
		t.Fatalf("active announcement was not rendered with its no-JS form: status=%d", response.Code)
	}

	preferences := httptest.NewRecorder()
	router.ServeHTTP(preferences, httptest.NewRequest(http.MethodGet, "/server/preferences", nil))
	if !strings.Contains(preferences.Body.String(), `data-announcement-id="maintenance-test"`) || strings.Contains(preferences.Body.String(), `action="/server/announcements/dismiss"`) {
		t.Fatal("preferences page announcement must render without a second POST form")
	}

	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "id": {"maintenance-test"}, "return_to": {"/server/about"}}
	dismiss := httptest.NewRequest(http.MethodPost, "/server/announcements/dismiss", strings.NewReader(form.Encode()))
	dismiss.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	dismiss.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	dismissResponse := httptest.NewRecorder()
	router.ServeHTTP(dismissResponse, dismiss)
	if dismissResponse.Code != http.StatusSeeOther || !responseHasCookie(dismissResponse, "dismissed_announcements", "maintenance-test") {
		t.Fatalf("announcement dismissal response = %d cookies=%v", dismissResponse.Code, dismissResponse.Result().Cookies())
	}
	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.AddCookie(dismissResponse.Result().Cookies()[0])
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if strings.Contains(response.Body.String(), `data-announcement-id="maintenance-test"`) {
		t.Fatal("dismissed announcement was rendered again")
	}
}

func responseHasCookie(response *httptest.ResponseRecorder, name, value string) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == name && cookie.Value == value {
			return true
		}
	}
	return false
}

func responseHasExpiredCookie(response *httptest.ResponseRecorder, name string) bool {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == name && cookie.MaxAge < 0 {
			return true
		}
	}
	return false
}

func TestServerRenderedConsentActionsSetCookieAndRedirect(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/about", func(c *RequestContext) {
		c.HTML(http.StatusOK, "base.tmpl", commonPageData(c, "About", "About this service", "server-info"))
	})
	router.POST("/server/consent", SaveConsent)
	page := httptest.NewRecorder()
	router.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/server/about", nil))
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/server/consent"`) || !strings.Contains(page.Body.String(), `name="choice" value="accept"`) {
		t.Fatal("first-visit page omitted the server-rendered consent actions")
	}
	csrf := newTestCSRFToken(t)
	for _, choice := range []struct {
		value           string
		wantPreferences bool
	}{{"accept", true}, {"decline", false}} {
		form := url.Values{"csrf_token": {csrf}, "choice": {choice.value}, "redirect": {"/server/about"}}
		request := httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		cookieHeader := response.Header().Get("Set-Cookie")
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != "/server/about" || !strings.Contains(cookieHeader, "cookie_consent=") {
			t.Fatalf("consent %s response = %d headers=%v", choice.value, response.Code, response.Header())
		}
		for _, parsed := range response.Result().Cookies() {
			if parsed.Name == "cookie_consent" {
				decoded, decodeErr := url.PathUnescape(parsed.Value)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				var state struct {
					Preferences bool `json:"preferences"`
				}
				if json.Unmarshal([]byte(decoded), &state) != nil || state.Preferences != choice.wantPreferences {
					t.Fatalf("consent %s serialized preferences=%t, want %t", choice.value, state.Preferences, choice.wantPreferences)
				}
			}
		}
	}
}

func TestGranularConsentSavePersistsCategoriesAndWithdrawals(t *testing.T) {
	configureTestCSRFSecret()
	previousPrivacy, _ := currentPrivacySettings()
	SetPrivacySettings(PrivacySettings{PreferencesEnabled: true, AnalyticsEnabled: true})
	t.Cleanup(func() { SetPrivacySettings(previousPrivacy) })
	router := newStdTestRouter()
	router.Post("/server/consent", ContextHandler(SaveConsent))
	csrf := newTestCSRFToken(t)
	post := func(values url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		values.Set("csrf_token", csrf)
		request := httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(values.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	saved := post(url.Values{"choice": {"save"}, "consent_preferences": {"true"}})
	if saved.Code != http.StatusSeeOther {
		t.Fatalf("granular consent save status = %d, want %d", saved.Code, http.StatusSeeOther)
	}
	var consentCookieValue *http.Cookie
	for _, cookie := range saved.Result().Cookies() {
		if cookie.Name == "cookie_consent" {
			consentCookieValue = cookie
		}
	}
	if consentCookieValue == nil {
		t.Fatal("granular save did not set cookie_consent")
	}
	decoded, err := url.PathUnescape(consentCookieValue.Value)
	if err != nil {
		t.Fatalf("decode consent cookie: %v", err)
	}
	var state consentCookie
	if err := json.Unmarshal([]byte(decoded), &state); err != nil {
		t.Fatalf("parse consent cookie: %v", err)
	}
	if !state.Essential || !state.Preferences || state.Analytics {
		t.Fatalf("granular consent state = %+v, want essential+preferences only", state)
	}

	withdrawn := post(url.Values{"choice": {"save"}}, consentCookieValue,
		&http.Cookie{Name: "theme", Value: "dark"}, &http.Cookie{Name: "lang", Value: "fr"})
	if withdrawn.Code != http.StatusSeeOther || !strings.Contains(withdrawn.Header().Get("Clear-Site-Data"), "storage") {
		t.Fatalf("consent withdrawal status/header = %d/%q", withdrawn.Code, withdrawn.Header().Get("Clear-Site-Data"))
	}
	if !responseHasExpiredCookie(withdrawn, "theme") || !responseHasExpiredCookie(withdrawn, "lang") {
		t.Fatalf("preference withdrawal did not expire theme/lang cookies: %v", withdrawn.Result().Cookies())
	}
}

func TestConsentHandlerRecordsChangedCategories(t *testing.T) {
	configureTestCSRFSecret()
	var changes []struct {
		kind  string
		value any
	}
	SetConsentAuditRecorder(func(_ *http.Request, kind string, value any) error {
		changes = append(changes, struct {
			kind  string
			value any
		}{kind: kind, value: value})
		return nil
	})
	t.Cleanup(func() { SetConsentAuditRecorder(nil) })
	router := newStdTestRouter()
	router.Post("/server/consent", ContextHandler(SaveConsent))
	csrf := newTestCSRFToken(t)
	form := url.Values{"csrf_token": {csrf}, "choice": {"decline"}}
	request := httptest.NewRequest(http.MethodPost, "/server/consent", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.RemoteAddr = "198.51.100.10:12345"
	request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || len(changes) == 0 {
		t.Fatalf("consent response=%d, recorded changes=%v", response.Code, changes)
	}
	for _, change := range changes {
		if change.kind == "essential" && change.value == true {
			return
		}
	}
	t.Fatalf("essential consent change was not recorded: %v", changes)
}

func TestRequestClientIdentityAndCSRFAuditUseOverlaySafeValues(t *testing.T) {
	torRequest := WithOverlayNetwork(httptest.NewRequest(http.MethodPost, "/server/preferences", nil), "tor")
	torRequest.RemoteAddr = "127.0.0.1:9000"
	if got := requestClientIPString(torRequest); got != "tor" {
		t.Fatalf("Tor request client identity = %q, want sentinel tor", got)
	}
	torRequest.RemoteAddr = "tor:17"
	if got := requestClientIPString(torRequest); got != "tor:17" {
		t.Fatalf("Tor circuit client identity = %q, want tor:17", got)
	}
	i2pRequest := WithOverlayNetwork(httptest.NewRequest(http.MethodPost, "/server/preferences", nil), "i2p")
	i2pRequest.RemoteAddr = "127.0.0.1:9000"
	if got := requestClientIPString(i2pRequest); got != "i2p" {
		t.Fatalf("I2P request client identity = %q, want i2p", got)
	}
	var event string
	var details map[string]any
	SetRequestAuditRecorder(func(_ *http.Request, name string, fields map[string]any) error {
		event, details = name, fields
		return nil
	})
	t.Cleanup(func() { SetRequestAuditRecorder(nil) })
	recordCSRFFailure(torRequest)
	if event != "security.csrf_failure" || details["endpoint"] != "/server/preferences" || details["reason"] != "no_cookie" || details["ip"] != "tor:17" {
		t.Fatalf("CSRF audit = %s %v", event, details)
	}
}

func TestAPITokenErrorAuditsCLIRejectionsWithoutTokenMaterial(t *testing.T) {
	type auditRecord struct {
		event   string
		details map[string]any
	}
	var records []auditRecord
	var securityLog bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&securityLog)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })
	SetRequestAuditRecorder(func(_ *http.Request, event string, details map[string]any) error {
		records = append(records, auditRecord{event: event, details: details})
		return nil
	})
	t.Cleanup(func() { SetRequestAuditRecorder(nil) })

	inputs := []string{"", "jokes_owner_unknown", "jokes_owner_revoked", "jokes_owner_expired"}
	var responseBody string
	for _, raw := range inputs {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/auth/check", nil)
		request.Header.Set("User-Agent", "jokes-cli/test")
		if raw != "" {
			request.Header.Set("Authorization", "Bearer "+raw)
		}
		response := httptest.NewRecorder()
		apiTokenError(&RequestContext{Writer: response, Request: request}, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid token")
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("token rejection status = %d, want %d", response.Code, http.StatusUnauthorized)
		}
		if responseBody == "" {
			responseBody = response.Body.String()
		} else if response.Body.String() != responseBody {
			t.Fatalf("token rejection response changed by token state: %q", response.Body.String())
		}
	}
	if len(records) != len(inputs) {
		t.Fatalf("CLI rejection audit count = %d, want %d", len(records), len(inputs))
	}
	for index, record := range records {
		if record.event != "cli.token_rejected" {
			t.Errorf("audit event %d = %q, want cli.token_rejected", index, record.event)
		}
		if len(record.details) != 1 {
			t.Errorf("audit details %d contain unexpected fields: %v", index, record.details)
		}
		prefix := inputs[index]
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		digest := sha256.Sum256([]byte(prefix))
		if record.details["token_prefix_sha256"] != hex.EncodeToString(digest[:])[:8] {
			t.Errorf("audit hash %d = %v, want hash of token prefix", index, record.details["token_prefix_sha256"])
		}
		encodedDetails, _ := json.Marshal(record.details)
		for _, raw := range inputs {
			if raw != "" && strings.Contains(string(encodedDetails), raw) {
				t.Errorf("audit details contain raw token material: %v", record.details)
			}
		}
	}
	for _, raw := range inputs {
		if raw != "" && strings.Contains(securityLog.String(), raw) {
			t.Fatalf("security log contains raw token material: %q", securityLog.String())
		}
	}
	if strings.Count(securityLog.String(), "security.cli.token_rejected") != len(inputs) {
		t.Fatalf("security log = %q, want one cause-free rejection per CLI 401", securityLog.String())
	}
	if strings.Contains(strings.ToLower(securityLog.String()), "reason=") {
		t.Fatalf("security log records a rejection cause: %q", securityLog.String())
	}
	if strings.Contains(responseBody, "jokes_owner_") {
		t.Fatalf("generic rejection response contains token material: %q", responseBody)
	}
}

func TestCCPAHandlerSetsAndClearsOptOut(t *testing.T) {
	configureTestCSRFSecret()
	SetCCPAEnabled(true)
	t.Cleanup(func() { SetCCPAEnabled(false) })
	router := newStdTestRouter()
	router.POST("/server/ccpa", SaveCCPA)
	csrf := newTestCSRFToken(t)
	for _, choice := range []struct {
		value   string
		present bool
	}{{"opt-out", true}, {"opt-in", false}} {
		form := url.Values{"csrf_token": {csrf}, "choice": {choice.value}, "redirect": {"/server/privacy#ccpa-opt-out"}}
		request := httptest.NewRequest(http.MethodPost, "/server/ccpa", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.AddCookie(&http.Cookie{Name: csrfCookieName, Value: csrf})
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusSeeOther {
			t.Fatalf("CCPA %s response = %d", choice.value, response.Code)
		}
		found := false
		for _, cookie := range response.Result().Cookies() {
			if cookie.Name == "ccpa_opt_out" {
				found = true
				if choice.present && (cookie.Value != "true" || cookie.MaxAge != 31536000) {
					t.Fatalf("opt-out cookie = %+v", cookie)
				}
				if !choice.present && cookie.MaxAge >= 0 {
					t.Fatalf("opt-in did not expire cookie: %+v", cookie)
				}
			}
		}
		if !found {
			t.Fatalf("CCPA %s omitted the opt-out cookie mutation", choice.value)
		}
	}
}

func TestCCPAHandlerIsDisabledWhenDataIsNotSold(t *testing.T) {
	SetCCPAEnabled(false)
	router := newStdTestRouter()
	router.POST("/server/ccpa", SaveCCPA)
	request := httptest.NewRequest(http.MethodPost, "/server/ccpa", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || response.Header().Get("Set-Cookie") != "" {
		t.Fatalf("disabled CCPA endpoint = status %d, cookies %q; want 404 without cookies", response.Code, response.Header().Get("Set-Cookie"))
	}
}

func TestOverlayHealthChecksFollowFeatureState(t *testing.T) {
	for _, test := range []struct {
		name             string
		enabled, running bool
		state, want      string
	}{
		{name: "disabled", state: "disabled", want: ""},
		{name: "starting", enabled: true, state: "starting", want: "ok"},
		{name: "healthy", enabled: true, running: true, state: "healthy", want: "ok"},
		{name: "unavailable", enabled: true, state: "unavailable", want: "degraded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			SetHealthOverlays(test.enabled, test.running, test.state, "", test.enabled, test.running, test.state, "", "none")
			health := HealthSnapshot()
			if health.Checks.Tor != test.want || health.Checks.I2P != test.want {
				t.Fatalf("overlay checks Tor=%q I2P=%q, want %q", health.Checks.Tor, health.Checks.I2P, test.want)
			}
		})
	}
	SetHealthOverlays(false, false, "disabled", "", true, false, "no_provider", "", "i2pd")
	i2p := HealthSnapshot()
	if i2p.Features.I2P.Enabled || i2p.Features.I2P.Running || i2p.Features.I2P.Status != "disabled" || i2p.Features.I2P.State != "no_provider" || i2p.Features.I2P.Provider != "none" || i2p.Checks.I2P != "" {
		t.Fatalf("I2P no-provider health = %+v, check=%q", i2p.Features.I2P, i2p.Checks.I2P)
	}
}

func TestLanguageQueryDoesNotPersistWithoutPreferenceConsent(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/", func(c *RequestContext) {
		_ = commonPageData(c, "Home", "Description", "home")
		c.Status(http.StatusOK)
	})
	request := httptest.NewRequest(http.MethodGet, "/?lang=es", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if strings.Contains(response.Header().Get("Set-Cookie"), "lang=") {
		t.Fatalf("language query persisted without preference consent: %q", response.Header().Get("Set-Cookie"))
	}

	request = httptest.NewRequest(http.MethodGet, "/?lang=es", nil)
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.Contains(response.Header().Get("Set-Cookie"), "lang=es") {
		t.Fatalf("language query with consent did not save preference: %q", response.Header().Get("Set-Cookie"))
	}
}

func TestImportPreferenceSyncAcceptsShareCode(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/server/preferences/sync/import", ImportPreferenceSync)
	req := httptest.NewRequest(http.MethodGet, "/server/preferences/sync/import?code=dGhlbWU9bGlnaHQ", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("ImportPreferenceSync status = %d, want %d", w.Code, http.StatusSeeOther)
	}
	if !strings.Contains(w.Header().Get("Location"), "consent_required=1") || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("ImportPreferenceSync without consent: location=%q cookies=%q", w.Header().Get("Location"), w.Header().Get("Set-Cookie"))
	}
}

func TestImportPreferenceSyncAppliesValuesAfterConsent(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/server/preferences/sync/import", ImportPreferenceSync)
	request := httptest.NewRequest(http.MethodGet, "/server/preferences/sync/import?code=dGhlbWU9bGlnaHQ", nil)
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusSeeOther || !strings.Contains(response.Header().Get("Set-Cookie"), "theme=light") || strings.Contains(response.Header().Get("Location"), "consent_required=1") {
		t.Fatalf("ImportPreferenceSync response = %d location=%q cookies=%q", response.Code, response.Header().Get("Location"), response.Header().Get("Set-Cookie"))
	}
}

func TestPreferenceSyncAcceptsAllDocumentedImportFormats(t *testing.T) {
	queryCode := func(code string) string { return url.QueryEscape(code) }
	padded := base64.URLEncoding.EncodeToString([]byte("theme=light"))
	unpadded := base64.RawURLEncoding.EncodeToString([]byte("theme=light"))
	tests := []struct {
		name     string
		code     string
		wantLang bool
	}{
		{name: "plain query", code: "theme=light&lang=fr", wantLang: true},
		{name: "pasted URL", code: "https://example.test/server/preferences/sync/import?theme=light&lang=fr", wantLang: true},
		{name: "padded base64url", code: padded},
		{name: "unpadded base64url", code: unpadded},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			router := newStdTestRouter()
			router.GET("/api/v1/server/preferences/sync/import", ImportPreferenceSync)
			request := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/sync/import?code="+queryCode(test.code), nil)
			request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK || test.wantLang && !responseHasCookie(response, "lang", "fr") {
				t.Fatalf("import response = %d %s", response.Code, response.Body.String())
			}
			if !responseHasCookie(response, "theme", "light") {
				t.Fatalf("import format %q did not set theme: %q", test.name, response.Header().Get("Set-Cookie"))
			}
		})
	}
}

func TestPreferenceSyncDirectParametersWinAndImportIsAdditive(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/api/v1/server/preferences/sync/import", ImportPreferenceSync)
	code := base64.RawURLEncoding.EncodeToString([]byte("theme=light"))
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/sync/import?code="+url.QueryEscape(code)+"&theme=dark&cookie_consent=portable", nil)
	request.AddCookie(&http.Cookie{Name: "cookie_consent", Value: url.PathEscape(`{"essential":true,"preferences":true,"analytics":false,"timestamp":1}`)})
	request.AddCookie(&http.Cookie{Name: "lang", Value: "fr"})
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"theme":"dark"`) || !strings.Contains(response.Body.String(), `"lang":"fr"`) || !strings.Contains(response.Body.String(), `"ignored":["cookie_consent"]`) {
		t.Fatalf("direct parameters did not override code or excluded names were not ignored: %d %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Header().Get("Set-Cookie"), "theme=dark") || strings.Contains(response.Header().Get("Set-Cookie"), "lang=") {
		t.Fatalf("additive import changed the wrong cookies: %q", response.Header().Get("Set-Cookie"))
	}
}

func TestServerInformationPagesRenderHeading(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/:page", ServeServerInfo)
	for _, page := range []string{"about", "help", "healthz", "privacy", "terms", "security"} {
		t.Run(page, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/server/"+page, nil)
			req.Header.Set("Accept", "text/html")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			wantStatus := http.StatusOK
			if page == "healthz" {
				wantStatus = http.StatusServiceUnavailable
			}
			if w.Code != wantStatus || !strings.Contains(w.Body.String(), "<h1") {
				t.Fatalf("server page %s response = %d, want %d: %q", page, w.Code, wantStatus, w.Body.String())
			}
		})
	}
}

func TestMCPHelpPageUsesResolvedEndpointAndLiveTools(t *testing.T) {
	SetMCPToolCatalog([]MCPToolInfo{{Name: "search_jokes", Description: "Search the joke collection"}})
	ConfigureURLResolution("jokes.example.test", nil, "0.0.0.0", "443")
	t.Cleanup(func() {
		SetMCPToolCatalog(nil)
		ConfigureURLResolution("", nil, "", "")
	})
	router := newTestRouter(t)
	router.GET("/server/help/mcp", ServeServerInfo)
	request := httptest.NewRequest(http.MethodGet, "https://jokes.example.test/server/help/mcp", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("MCP help status = %d, want 200", response.Code)
	}
	for _, want := range []string{"https://jokes.example.test/api/v1/server/mcp", "https://jokes.example.test/api/mcp", "search_jokes", "linked owner token", "MCP-Protocol-Version"} {
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("MCP help page missing %q", want)
		}
	}
}

func TestHelpPageContentUsesResolvedLanguageAndDefault(t *testing.T) {
	SetPageContentConfig(config.BrandingContentConfig{}, map[string]any{"default": "Default operator help", "fr": "Aide de l’opérateur"})
	t.Cleanup(func() { SetPageContentConfig(config.BrandingContentConfig{}, nil) })
	router := newStdTestRouter()
	router.GET("/api/v1/server/:page", ServeServerInfoJSON)
	for _, test := range []struct {
		url, want string
	}{
		{"/api/v1/server/help?lang=fr", "Aide de l’opérateur"},
		{"/api/v1/server/help?lang=de", "Default operator help"},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.url, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
			t.Errorf("GET %s = %d %s, want localized content %q", test.url, response.Code, response.Body.String(), test.want)
		}
	}
}

func TestServerInformationJSONMirrors(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/api/v1/server/:page", ServeServerInfoJSON)
	for _, page := range []string{"help/mcp", "security/policy", "security/thanks"} {
		router.GET("/api/v1/server/"+page, ServeServerInfoJSON)
	}
	for _, page := range []string{
		"about", "help", "privacy", "terms", "dpo", "contact", "help/mcp",
		"security", "security/policy", "security/thanks",
	} {
		t.Run(page, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/server/"+page, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.Code)
			}
			var envelope map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("response is not JSON: %v", err)
			}
			if envelope["ok"] != true || envelope["data"] == nil {
				t.Errorf("response envelope = %#v, want ok and data", envelope)
			}
		})
	}
}

func TestDPOAndContactPagesRenderTheirCurrentInformation(t *testing.T) {
	router := newTestRouter(t)
	SetDPOContact("Ada Privacy", "dpo@example.org", "general@example.org")
	t.Cleanup(func() { SetDPOContact("", "", "") })
	router.GET("/server/dpo", ServeDPO)
	router.GET("/server/contact", ServeContact)
	router.GET("/server/privacy", ServeServerInfo)
	for _, tc := range []struct {
		path, expected string
	}{
		{path: "/server/dpo", expected: "mailto:dpo@example.org"},
		{path: "/server/privacy", expected: "Ada Privacy"},
		{path: "/server/contact", expected: "Security reports"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if response.Code != http.StatusOK || !strings.Contains(strings.ToLower(response.Body.String()), strings.ToLower(tc.expected)) {
				t.Fatalf("GET %s response = %d %q", tc.path, response.Code, response.Body.String())
			}
		})
	}
}

func TestDPOMirrorUsesConfiguredContactAndAbsolutePrivacyURL(t *testing.T) {
	configureTestPublicDomain(t, "service.example.org")
	SetDPOContact("Ada Privacy", "", "privacy@example.org")
	t.Cleanup(func() { SetDPOContact("", "", "") })
	request := httptest.NewRequest(http.MethodGet, "https://service.example.org/api/v1/server/dpo", nil)
	response := httptest.NewRecorder()
	c := &RequestContext{Writer: response, Request: request}
	ServeServerInfoJSON(c)
	var envelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Name       string `json:"name"`
			Email      string `json:"email"`
			PrivacyURL string `json:"privacy_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode DPO response: %v", err)
	}
	if !envelope.OK || envelope.Data.Name != "Ada Privacy" || envelope.Data.Email != "privacy@example.org" || envelope.Data.PrivacyURL != "https://service.example.org/server/privacy" {
		t.Fatalf("DPO response = %+v, want configured contact and absolute privacy URL", envelope)
	}
}

func TestServeManifest(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/manifest.json", ServeManifest)

	req := httptest.NewRequest(http.MethodGet, "/manifest.json", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeManifest status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/manifest+json" {
		t.Errorf("ServeManifest Content-Type = %q, want application/manifest+json", ct)
	}
	if w.Body.Len() == 0 {
		t.Error("ServeManifest body is empty")
	}
	var manifest map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("ServeManifest returned invalid JSON: %v", err)
	}
	icons, ok := manifest["icons"].([]any)
	if !ok || len(icons) == 0 {
		t.Fatal("ServeManifest has no icons")
	}
	firstIcon, ok := icons[0].(map[string]any)
	iconURL := ""
	if ok {
		iconURL, _ = firstIcon["src"].(string)
	}
	if !ok || !strings.Contains(iconURL, AssetStamp) {
		t.Errorf("manifest icon URL does not carry build stamp %q: %#v", AssetStamp, icons[0])
	}
	screenshots, ok := manifest["screenshots"].([]any)
	if !ok || len(screenshots) != 2 {
		t.Fatalf("manifest screenshots = %#v, want desktop and mobile previews", manifest["screenshots"])
	}
	for index, expectedSize := range []string{"1280x720", "750x1334"} {
		screenshot, valid := screenshots[index].(map[string]any)
		if !valid || screenshot["sizes"] != expectedSize {
			t.Errorf("manifest screenshot %d = %#v, want size %s", index, screenshots[index], expectedSize)
			continue
		}
		source, _ := screenshot["src"].(string)
		if !strings.Contains(source, AssetStamp) {
			t.Errorf("manifest screenshot URL does not carry build stamp %q: %#v", AssetStamp, screenshot)
		}
	}
	conditional := httptest.NewRequest(http.MethodGet, "/manifest.json", nil)
	conditional.Header.Set("If-None-Match", `"`+AssetStamp+`"`)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, conditional)
	if response.Code != http.StatusNotModified {
		t.Errorf("conditional manifest status = %d, want %d", response.Code, http.StatusNotModified)
	}
}

func TestSetBuildStamp(t *testing.T) {
	version, stamp := AssetVersion, AssetStamp
	t.Cleanup(func() {
		AssetVersion, AssetStamp = version, stamp
	})
	SetBuildStamp("2.4.1", "ABCDEF0123456789")
	if AssetVersion != "2.4.1" || AssetStamp != "2.4.1-abcdef0" {
		t.Fatalf("build stamp = %q / %q, want 2.4.1 / 2.4.1-abcdef0", AssetVersion, AssetStamp)
	}
}

func TestHTMLBuildHeadersPurgeOnlySuccessfulTopLevelNavigation(t *testing.T) {
	router := newStdTestRouter()
	router.Use(HTMLBuildHeadersMiddleware())
	router.GET("/ok", func(c *RequestContext) {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte("<main>ok</main>"))
	})
	router.GET("/existing-purge", func(c *RequestContext) {
		c.Header("Clear-Site-Data", `"storage"`)
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte("<main>ok</main>"))
	})
	router.GET("/bad", func(c *RequestContext) {
		c.Data(http.StatusNotFound, "text/html; charset=utf-8", []byte("<main>missing</main>"))
	})
	router.GET("/api", func(c *RequestContext) { c.JSON(http.StatusOK, map[string]any{"ok": true}) })
	for _, test := range []struct {
		path            string
		fetch           bool
		wantPurge       bool
		wantBuildCookie bool
	}{
		{path: "/ok", fetch: true, wantPurge: true, wantBuildCookie: true},
		{path: "/existing-purge", fetch: true, wantPurge: true, wantBuildCookie: true},
		{path: "/bad", fetch: true, wantPurge: false},
		{path: "/ok", fetch: false, wantPurge: false},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		request.AddCookie(&http.Cookie{Name: buildCookieName, Value: "old-build"})
		if test.fetch {
			request.Header.Set("Sec-Fetch-Dest", "document")
			request.Header.Set("Sec-Fetch-Mode", "navigate")
		} else {
			request.Header.Set("Sec-Fetch-Dest", "empty")
			request.Header.Set("Sec-Fetch-Mode", "cors")
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		gotPurge := response.Header().Get("Clear-Site-Data") != ""
		if gotPurge != test.wantPurge {
			t.Errorf("%s fetch=%t Clear-Site-Data = %q, want purge=%t", test.path, test.fetch, response.Header().Get("Clear-Site-Data"), test.wantPurge)
		}
		if test.path == "/existing-purge" && response.Header().Get("Clear-Site-Data") != `"cache", "storage"` {
			t.Errorf("%s Clear-Site-Data = %q, want exact version-change purge", test.path, response.Header().Get("Clear-Site-Data"))
		}
		foundBuildCookie := false
		for _, cookie := range response.Result().Cookies() {
			if cookie.Name == buildCookieName {
				foundBuildCookie = true
			}
		}
		if foundBuildCookie != test.wantBuildCookie {
			t.Errorf("%s fetch=%t build cookie = %t, want %t", test.path, test.fetch, foundBuildCookie, test.wantBuildCookie)
		}
		if got := response.Header().Get("X-Build"); got != AssetStamp {
			t.Errorf("%s X-Build = %q, want %q", test.path, got, AssetStamp)
		}
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api", nil))
	if got := response.Header().Get("X-Build"); got != AssetStamp {
		t.Errorf("API X-Build = %q, want %q", got, AssetStamp)
	}
	current := httptest.NewRequest(http.MethodGet, "/ok", nil)
	current.Header.Set("Sec-Fetch-Dest", "document")
	current.Header.Set("Sec-Fetch-Mode", "navigate")
	current.AddCookie(&http.Cookie{Name: buildCookieName, Value: AssetStamp})
	response = httptest.NewRecorder()
	router.ServeHTTP(response, current)
	refreshed := false
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == buildCookieName && cookie.Value == AssetStamp {
			refreshed = true
		}
	}
	if !refreshed {
		t.Error("successful top-level HTML response did not refresh the build-stamp cookie")
	}
}

func TestServeServiceWorker(t *testing.T) {
	router := newStdTestRouter()
	router.GET("/sw.js", ServeServiceWorker)

	req := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("ServeServiceWorker status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/javascript") {
		t.Errorf("ServeServiceWorker Content-Type = %q, want application/javascript", ct)
	}
	if sw := w.Header().Get("Service-Worker-Allowed"); sw != "/" {
		t.Errorf("ServeServiceWorker Service-Worker-Allowed = %q, want /", sw)
	}
	if w.Body.Len() == 0 {
		t.Error("ServeServiceWorker body is empty")
	}
	if strings.Contains(w.Body.String(), "__ASSET_STAMP__") || !strings.Contains(w.Body.String(), "const CACHE_VERSION = '"+AssetStamp+"'") || !strings.Contains(w.Body.String(), "const CACHE_PREFIX = `jokes-cache-${encodeURIComponent(BASE_PATH || '/')}-`") || !strings.Contains(w.Body.String(), "const CACHE_NAME = `${CACHE_PREFIX}${CACHE_VERSION}`") {
		t.Errorf("service worker does not contain the runtime build stamp %q", AssetStamp)
	}
	conditional := httptest.NewRequest(http.MethodGet, "/sw.js", nil)
	conditional.Header.Set("If-None-Match", `"`+AssetStamp+`"`)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, conditional)
	if response.Code != http.StatusNotModified {
		t.Errorf("conditional service worker status = %d, want %d", response.Code, http.StatusNotModified)
	}
}

func TestContactPageConformance(t *testing.T) {
	router := newTestRouter(t)
	SetContactEnabled(true)
	t.Cleanup(func() { SetContactEnabled(false) })
	router.GET("/server/contact", ServeContact)
	tests := []struct {
		kind      string
		want      []string
		forbidden []string
	}{
		{kind: "abuse", want: []string{"csrf_token", "type", "form_token", "name", "email", "reported_url", "reason", "subject", "message", "captcha_id", "captcha_answer", "website"}, forbidden: []string{"copyrighted_work", "request_kind", "researcher_gpg"}},
		{kind: "dmca", want: []string{"csrf_token", "type", "form_token", "name", "email", "reported_url", "copyrighted_work", "good_faith", "accuracy", "signature", "subject", "message", "captcha_id", "captcha_answer", "website"}, forbidden: []string{"reason", "request_kind", "researcher_gpg"}},
		{kind: "privacy", want: []string{"csrf_token", "type", "form_token", "name", "email", "request_kind", "subject", "message", "captcha_id", "captcha_answer", "website"}, forbidden: []string{"reported_url", "reason", "researcher_gpg"}},
	}
	namePattern := regexp.MustCompile(`name="([^"]+)"`)
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/server/contact?type="+test.kind, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("GET contact form status = %d, want 200", response.Code)
			}
			if response.Header().Get("X-Robots-Tag") != "noindex, nofollow" || !strings.Contains(response.Body.String(), `name="robots" content="noindex,nofollow"`) {
				t.Fatal("contact form is missing both noindex directives")
			}
			main := strings.SplitN(strings.SplitN(response.Body.String(), `<main id="main-content" class="page-contact">`, 2)[1], `</main>`, 2)[0]
			honeypot := `<div class="form-group contact-honeypot" aria-hidden="true"><label for="contact-website">Leave this field empty</label><input class="input" id="contact-website" name="website" type="text" maxlength="200" tabindex="-1" autocomplete="off"></div>`
			if !strings.Contains(main, honeypot) {
				t.Errorf("contact %s form has a visible or inaccessible honeypot", test.kind)
			}
			got := make(map[string]bool)
			for _, match := range namePattern.FindAllStringSubmatch(main, -1) {
				got[match[1]] = true
			}
			want := make(map[string]bool)
			for _, name := range test.want {
				want[name] = true
				if !got[name] {
					t.Errorf("contact %s form is missing field %q", test.kind, name)
				}
			}
			for name := range got {
				if !want[name] {
					t.Errorf("contact %s form has unexpected field %q", test.kind, name)
				}
			}
			for _, name := range test.forbidden {
				if got[name] {
					t.Errorf("contact %s form exposes another type's field %q", test.kind, name)
				}
			}
			for _, required := range []string{"name", "email", "subject", "message", "captcha_answer"} {
				if !strings.Contains(main, `name="`+required+`"`) {
					continue
				}
				pattern := regexp.MustCompile(`(?s)<(?:input|textarea|select)[^>]*name="` + required + `"[^>]*required`)
				if !pattern.MatchString(main) && required != "message" {
					t.Errorf("required contact field %q lacks required attribute", required)
				}
			}
		})
	}

	t.Run("chooser has no fields inside main", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/server/contact", nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("GET contact chooser status = %d, want 200", response.Code)
		}
		parts := strings.SplitN(response.Body.String(), `<main id="main-content" class="page-contact">`, 2)
		if len(parts) != 2 {
			t.Fatal("page has no main element")
		}
		main := strings.SplitN(parts[1], `</main>`, 2)[0]
		if strings.Contains(main, "<input") || strings.Contains(main, "<textarea") || strings.Contains(main, "<select") {
			t.Errorf("contact chooser unexpectedly renders form fields: %s", main)
		}
		if strings.Count(main, `class="section-card"`) != 3 {
			t.Errorf("contact chooser has %d total sections, want its chooser and exactly two informational sections", strings.Count(main, `class="section-card"`))
		}
	})
	t.Run("shared hub and honeypot styles are present", func(t *testing.T) {
		assetRouter := newStdTestRouter()
		assetRouter.GET("/static/*filepath", ServeStatic)
		response := httptest.NewRecorder()
		assetRouter.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/static/css/components.css", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET stylesheet status = %d, want 200", response.Code)
		}
		for _, required := range []string{
			".contact-honeypot {", "position: absolute;", "clip-path: inset(50%);",
			".hub-link {", "min-block-size: var(--tap-target);", ".hub-link:focus-visible {",
			"box-shadow: var(--focus-ring-offset);", ".hub-desc {", "color: var(--color-muted);",
		} {
			if !strings.Contains(response.Body.String(), required) {
				t.Errorf("stylesheet lacks %q", required)
			}
		}
	})
}

func TestHealthRuntimeSettersAndSecurityIdentifiers(t *testing.T) {
	loadFixture(t)
	previousHealthRegistrations := health.Registrations()
	t.Cleanup(func() {
		if err := health.Replace(previousHealthRegistrations); err != nil {
			t.Errorf("restore health registry: %v", err)
		}
	})
	healthStateMu.RLock()
	previousMode, previousCommit, previousDate := healthMode, healthCommit, healthBuildDate
	previousChecks := healthChecks
	previousOperational, previousPending := healthOperationalStatus, healthPendingRestart
	previousReasons := append([]string(nil), healthRestartReasons...)
	previousMaintenance := healthMaintenance
	healthStateMu.RUnlock()
	previousOperatorDigest := append([]byte(nil), operatorTokenDigest...)
	securitySecretMu.RLock()
	previousSecuritySecret := append([]byte(nil), securityInstallationSecret...)
	securitySecretMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthMode, healthCommit, healthBuildDate = previousMode, previousCommit, previousDate
		healthChecks = previousChecks
		healthOperationalStatus, healthPendingRestart = previousOperational, previousPending
		healthRestartReasons = previousReasons
		healthMaintenance = previousMaintenance
		healthStateMu.Unlock()
		operatorTokenDigest = previousOperatorDigest
		SetSecurityInstallationSecret(previousSecuritySecret)
	})
	SetHealthRuntime("testing", "abc1234", "2026-11-26T12:00:00Z")
	SetHealthChecks("error", "ok", "error", "ok")
	SetHealthChecks("invalid", "invalid", "invalid", "invalid")
	SetHealthGeoIP(true, map[string]string{"geoip_country": "ok", "geoip_asn": "degraded", "geoip_city_ipv4": "error", "geoip_city_ipv6": "ok"})
	SetHealthOperationalState("maintenance", true, []string{"scheduled maintenance"})
	health := HealthSnapshot()
	if health.Mode != "testing" || health.Build.Commit != "abc1234" || health.Status != "maintenance" || !health.PendingRestart {
		t.Fatalf("health runtime state = %+v", health)
	}
	if health.Checks.Database != "error" || health.Checks.Disk != "error" || health.Checks.GeoIPASN != "degraded" || health.Checks.GeoIPCityV4 != "error" || health.Checks.GeoIPCityV6 != "ok" || health.Features.GeoIP != "active" {
		t.Fatalf("health component checks = %+v", health.Checks)
	}
	if len(health.RestartReason) != 1 || health.RestartReason[0] != "scheduled maintenance" {
		t.Fatalf("health restart reasons = %v", health.RestartReason)
	}
	if health.Maintenance == nil || health.Maintenance.Reason != "operator_maintenance" || health.Maintenance.Since == "" || !health.Maintenance.SelfHealing.Enabled || health.Maintenance.SelfHealing.LastAttempt != nil || health.Maintenance.SelfHealing.NextAttempt == nil {
		t.Fatalf("maintenance health details = %+v", health.Maintenance)
	}

	SetOperatorToken("operator-test")
	if !ValidateOperatorToken("operator-test") || ValidateOperatorToken("wrong") {
		t.Fatal("operator token validation did not accept and reject the expected values")
	}
	SetOperatorToken("")
	if ValidateOperatorToken("") {
		t.Fatal("empty operator token was accepted")
	}
	secret := []byte("test-only-security-secret")
	SetSecurityInstallationSecret(secret)
	now := time.Unix(100*172800+30, 0).UTC()
	securityID := CurrentSecurityID(now)
	if len(securityID) != 16 || !ValidSecurityID(securityID, now) || !ValidSecurityID(securityID, now.Add(172800*time.Second)) || ValidSecurityID("invalid", now) {
		t.Fatalf("security ID validity did not follow the current and previous windows: %q", securityID)
	}
}

func TestHealthCacheDegradedKeepsDatabaseHealthDegraded(t *testing.T) {
	loadFixture(t)
	healthStateMu.RLock()
	previousChecks := healthChecks
	healthStateMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
	})
	SetHealthChecks("ok", "degraded", "ok", "ok")
	health := HealthSnapshot()
	if health.Checks.Cache != "degraded" || health.Status != "degraded" {
		t.Fatalf("degraded counter backend health = cache %q, overall %q", health.Checks.Cache, health.Status)
	}
}

func TestHealthReportsDatabaseMirrorFallback(t *testing.T) {
	loadFixture(t)
	healthStateMu.RLock()
	previousChecks := healthChecks
	previousType, previousLocality := healthDBType, healthDBLocality
	healthStateMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
		SetHealthDatabase(previousType, previousLocality)
	})
	SetHealthDatabase("postgres", "remote")
	SetHealthChecks("degraded", "", "ok", "ok")
	health := HealthSnapshot()
	if health.Checks.Database != "degraded" || health.Status != "degraded" || health.Features.Database == nil || !health.Features.Database.Fallback {
		t.Fatalf("database mirror health = check %q, status %q, fallback %#v", health.Checks.Database, health.Status, health.Features.Database)
	}
	if output := FormatHealthAPIText(health); !strings.Contains(output, "features.database.fallback: true") {
		t.Fatalf("health text did not report database fallback:\n%s", output)
	}
}

func TestHealthDatabaseFallbackFeatureOnlyForRemotePrimary(t *testing.T) {
	healthStateMu.RLock()
	previousChecks := healthChecks
	previousType, previousLocality := healthDBType, healthDBLocality
	healthStateMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
		SetHealthDatabase(previousType, previousLocality)
	})
	SetHealthChecks("ok", "ok", "ok", "ok")
	SetHealthDatabase("sqlite", "local")
	local := HealthSnapshot()
	if local.Features.Database != nil {
		t.Fatalf("local database feature = %#v, want omitted", local.Features.Database)
	}
	localJSON, err := json.Marshal(local)
	if err != nil {
		t.Fatalf("marshal local health response: %v", err)
	}
	var localPayload struct {
		Features map[string]json.RawMessage `json:"features"`
	}
	if err := json.Unmarshal(localJSON, &localPayload); err != nil {
		t.Fatalf("decode local health response: %v", err)
	}
	if _, exists := localPayload.Features["database"]; exists {
		t.Fatalf("local health JSON contains database fallback feature: %s", localJSON)
	}
	if output := FormatHealthAPIText(local); strings.Contains(output, "features.database.fallback:") {
		t.Fatalf("local health text contains database fallback feature:\n%s", output)
	}

	SetHealthDatabase("postgres", "remote")
	remote := HealthSnapshot()
	if remote.Features.Database == nil || remote.Features.Database.Fallback {
		t.Fatalf("remote healthy database feature = %#v, want present false fallback", remote.Features.Database)
	}
	remoteJSON, err := json.Marshal(remote)
	if err != nil {
		t.Fatalf("marshal remote health response: %v", err)
	}
	if !strings.Contains(string(remoteJSON), `"database":{"fallback":false}`) {
		t.Fatalf("remote health JSON omits false fallback: %s", remoteJSON)
	}
}

func TestHealthPageRendersRemoteDatabaseFallbackFeatureByLocale(t *testing.T) {
	loadFixture(t)
	healthStateMu.RLock()
	previousType, previousLocality := healthDBType, healthDBLocality
	healthStateMu.RUnlock()
	t.Cleanup(func() { SetHealthDatabase(previousType, previousLocality) })
	router := newTestRouter(t)
	router.GET("/server/healthz", ServeHealth)

	SetHealthDatabase("sqlite", "local")
	localResponse := httptest.NewRecorder()
	localRequest := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
	localRequest.Header.Set("Accept", "text/html")
	router.ServeHTTP(localResponse, localRequest)
	if strings.Contains(localResponse.Body.String(), i18n.T("en", "health.feature.name.database")) {
		t.Fatal("local database health page rendered the remote fallback feature")
	}

	SetHealthDatabase("postgres", "remote")
	for _, language := range []string{"en", "ar", "de", "es", "fr", "it"} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
		request.Header.Set("Accept", "text/html")
		request.Header.Set("Accept-Language", language)
		router.ServeHTTP(response, request)
		body := response.Body.String()
		name := i18n.T(language, "health.feature.name.database")
		status := i18n.T(language, "health.feature.status.disabled")
		if !strings.Contains(body, name) || !strings.Contains(body, status) {
			t.Errorf("%s health page omitted remote database fallback state %q: %q (status %d)", language, name, status, response.Code)
		}
	}
}

func TestHealthPageRendersRegisteredKindLabelsInEveryLocale(t *testing.T) {
	loadFixture(t)
	previousRegistrations := health.Registrations()
	t.Cleanup(func() {
		if err := health.Replace(previousRegistrations); err != nil {
			t.Errorf("restore health registry: %v", err)
		}
	})
	healthStateMu.RLock()
	previousChecks := healthChecks
	healthStateMu.RUnlock()
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthChecks = previousChecks
		healthStateMu.Unlock()
	})
	checks := map[string]string{
		"blocklist_ads":   "ok",
		"data_countries":  "degraded",
		"geoip_city_ipv4": "ok",
		"trivy_db":        "error",
		"cve_nvd":         "ok",
	}
	SetHealthDatasetsOrdered(checks, []string{"blocklist_ads", "data_countries", "geoip_city_ipv4", "trivy_db", "cve_nvd"})
	router := newTestRouter(t)
	router.GET("/server/healthz", ServeHealth)

	for _, language := range []string{"en", "ar", "de", "es", "fr", "it"} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/server/healthz", nil)
		request.Header.Set("Accept", "text/html")
		request.Header.Set("Accept-Language", language)
		router.ServeHTTP(response, request)
		body := response.Body.String()
		for _, check := range []struct {
			key  string
			kind string
			id   string
		}{
			{key: "blocklist_ads", kind: "blocklist", id: "ads"},
			{key: "data_countries", kind: "data", id: "countries"},
			{key: "geoip_city_ipv4", kind: "geoip", id: "city_ipv4"},
			{key: "trivy_db", kind: "trivy", id: "db"},
		} {
			want := i18n.TranslateFormat(language, "health.check_kind."+check.kind, map[string]string{"id": check.id})
			if !strings.Contains(body, want) {
				t.Errorf("%s health page omitted %s category label %q (status %d)", language, check.key, want, response.Code)
			}
			unknown := i18n.TranslateFormat(language, "health.check.unknown", map[string]string{"key": check.key})
			if strings.Contains(body, unknown) {
				t.Errorf("%s health page used unknown label for registered %s check", language, check.key)
			}
		}
		explicit := i18n.T(language, "health.check.cve_nvd")
		if !strings.Contains(body, explicit) {
			t.Errorf("%s health page omitted finite cve_nvd label %q", language, explicit)
		}
	}
}

func TestHealthChecksMarshalInCoreOverlayAndDatasetOrder(t *testing.T) {
	checks := HealthChecks{
		Database: "ok", Cache: "ok", Disk: "ok", Scheduler: "ok",
		Tor: "ok", I2P: "ok", GeoIPCountry: "ok", DataJokes: "ok",
		Datasets:     map[string]string{"blocklist_alpha": "ok", "cve_nvd": "degraded"},
		DatasetOrder: []string{"cve_nvd", "geoip_country", "blocklist_alpha", "data_jokes"},
	}
	encoded, err := json.Marshal(checks)
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{`"database"`, `"cache"`, `"disk"`, `"scheduler"`, `"tor"`, `"i2p"`, `"cve_nvd"`, `"geoip_country"`, `"blocklist_alpha"`, `"data_jokes"`}
	previous := -1
	for _, key := range keys {
		position := strings.Index(string(encoded), key)
		if position <= previous {
			t.Fatalf("health check key %s is out of order in %s", key, encoded)
		}
		previous = position
	}
	if strings.Count(string(encoded), `"blocklist_alpha"`) != 1 || strings.Count(string(encoded), `"cve_nvd"`) != 1 {
		t.Fatalf("health JSON emitted duplicate dataset keys: %s", encoded)
	}
}

func TestLLMSTextUsesOnlyPublicVersionedRoutes(t *testing.T) {
	discoveryMu.RLock()
	previousConfig := discovery
	previousRoutes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	discoveryMu.RUnlock()
	t.Cleanup(func() {
		discoveryMu.Lock()
		discovery = previousConfig
		discoveryRoutes = previousRoutes
		discoveryMu.Unlock()
	})
	SetDiscoveryConfig("Jokes\nAPI", "A public\ncatalog", "v1", 60, "api@example.org", "security@example.org", "", time.Time{})
	SetDiscoveryRoutes([]DiscoveryRoute{
		{Method: http.MethodGet, Path: "/api/v1/jokes/all", Summary: "List jokes", Listed: true},
		{Method: http.MethodPost, Path: "/api/v1/server/mcp", Summary: "MCP endpoint", Listed: true, Auth: "token"},
		{Method: http.MethodGet, Path: "/api/v1/server/metrics/prometheus", Listed: true},
		{Method: http.MethodGet, Path: "/api/v2/unsupported", Listed: true},
		{Method: "", Path: "/api/v1/empty"},
	})
	router := newStdTestRouter()
	router.GET("/.well-known/llms.txt", ServeLLMSTxt)
	router.HEAD("/.well-known/llms.txt", ServeLLMSTxt)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://example.test/.well-known/llms.txt", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "# Jokes API") || !strings.Contains(response.Body.String(), "A public catalog") || !strings.Contains(response.Body.String(), "GET /api/v1/jokes/all") || !strings.Contains(response.Body.String(), "POST /api/v1/server/mcp") {
		t.Fatalf("llms.txt response = %d, %q", response.Code, response.Body.String())
	}
	for _, hidden := range []string{"metrics", "/api/v2", "/api/v1/empty"} {
		if strings.Contains(response.Body.String(), hidden) {
			t.Errorf("llms.txt exposed hidden route marker %q", hidden)
		}
	}
	headResponse := httptest.NewRecorder()
	router.ServeHTTP(headResponse, httptest.NewRequest(http.MethodHead, "http://example.test/.well-known/llms.txt", nil))
	if headResponse.Code != http.StatusOK || headResponse.Body.Len() != 0 {
		t.Fatalf("HEAD llms.txt response = %d, body %q", headResponse.Code, headResponse.Body.String())
	}
}

func TestLLMSTextHonorsConfigurationAndSanitizesCustomSections(t *testing.T) {
	configureTestPublicDomain(t, "example.test")
	discoveryMu.RLock()
	previousConfig := discovery
	previousRoutes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	previousSections := append([]LLMSSection(nil), discovery.llmsCustomSections...)
	discoveryMu.RUnlock()
	t.Cleanup(func() {
		discoveryMu.Lock()
		discovery = previousConfig
		discoveryRoutes = previousRoutes
		discovery.llmsCustomSections = previousSections
		discoveryMu.Unlock()
	})
	SetDiscoveryConfig("Jokes API", "Catalog", "v1", 60, "", "", "", time.Time{})
	SetLLMSConfig(true, true, []LLMSSection{{
		Title:   "Usage",
		Content: "Use [the docs](https://example.test/docs) or [blocked](javascript:alert(1)). <script>alert(1)</script>",
	}})
	SetDiscoveryRoutes([]DiscoveryRoute{{
		Method: http.MethodPost, Path: "/api/v1/jokes/search", Summary: "Search jokes", Listed: true,
		Request:  map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
		Response: map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	}, {Method: http.MethodPost, Path: "/api/{api_version}/server/preferences/tokens/primary", Auth: "owner", Listed: true}})
	response := httptest.NewRecorder()
	ServeLLMSTxt(response, httptest.NewRequest(http.MethodGet, "http://example.test/.well-known/llms.txt", nil))
	body := response.Body.String()
	for _, expected := range []string{"POST /api/v1/jokes/search", "Request schema:", "Response schema:", "Authentication: public routes require no token; owner routes require a Bearer owner token. Get one from POST http://example.test/api/v1/server/preferences/tokens/primary", "## Usage", "https://example.test/docs", "&lt;script&gt;"} {
		if !strings.Contains(body, expected) {
			t.Errorf("llms.txt missing %q: %s", expected, body)
		}
	}
	if strings.Contains(body, "javascript:") || strings.Contains(body, "<script>") {
		t.Fatalf("llms.txt retained unsafe custom content: %s", body)
	}
	SetLLMSConfig(false, false, nil)
	response = httptest.NewRecorder()
	ServeLLMSTxt(response, httptest.NewRequest(http.MethodGet, "http://example.test/.well-known/llms.txt", nil))
	if strings.Contains(response.Body.String(), "## Endpoints") || strings.Contains(response.Body.String(), "/api/v1/jokes/search") || strings.Contains(response.Body.String(), "schema:") {
		t.Fatalf("disabled endpoint list was emitted: %s", response.Body.String())
	}
}

func TestActivePGPReportKeyRequiresMatchingMetadata(t *testing.T) {
	root := t.TempDir()
	store, err := database.OpenSQLite(filepath.Join(root, "server.db"), database.PoolConfig{MaxOpen: 1, MaxIdle: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := store.EnsurePGPSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	pair, err := pgp.Generate("Jokes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	securityDir := filepath.Join(root, "security")
	if err := os.Mkdir(securityDir, 0o700); err != nil {
		t.Fatal(err)
	}
	publicPath := filepath.Join(securityDir, "pgp.pub.asc")
	if err := os.WriteFile(publicPath, pair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := activePGPReportKey(store, publicPath); err != nil || key != nil {
		t.Fatalf("key without metadata = %d bytes, err=%v; want no active key", len(key), err)
	}
	if err := store.SetPGPMetadata(context.Background(), database.PGPKeyMetadata{Fingerprint: pair.Fingerprint, CreatedAt: pair.CreatedAt, ExpiresAt: pair.ExpiresAt}); err != nil {
		t.Fatal(err)
	}
	key, err := activePGPReportKey(store, publicPath)
	if err != nil || string(key) != string(pair.PublicArmor) {
		t.Fatalf("matching active key = %d bytes, err=%v", len(key), err)
	}
	other, err := pgp.Generate("Other", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(publicPath, other.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := activePGPReportKey(store, publicPath); err == nil {
		t.Fatal("active report encryption accepted a public key that mismatches its metadata")
	}
}
