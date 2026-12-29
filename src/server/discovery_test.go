package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/pgp"
	models "github.com/apimgr/jokes/src/server/model"
	"github.com/go-chi/chi/v5"
)

func TestSitemapIncludesPublicPagesAndOpaqueJokeIDsOnly(t *testing.T) {
	loadFixture(t)
	models.SetPublicIDs(map[int]string{1: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", 2: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"})
	SetDiscoveryRoutes([]DiscoveryRoute{
		{Method: http.MethodGet, Path: "/"},
		{Method: http.MethodGet, Path: "/browse"},
		{Method: http.MethodGet, Path: "/jokes/:id"},
		{Method: http.MethodGet, Path: "/server/about"},
		{Method: http.MethodGet, Path: "/server/privacy"},
		{Method: http.MethodGet, Path: "/server/terms"},
		{Method: http.MethodGet, Path: "/server/help"},
		{Method: http.MethodGet, Path: "/server/help/mcp"},
		{Method: http.MethodGet, Path: "/server/preferences"},
		{Method: http.MethodGet, Path: "/server/preferences/sync"},
		{Method: http.MethodGet, Path: "/server/preferences/tokens"},
		{Method: http.MethodGet, Path: "/server/docs/swagger"},
		{Method: http.MethodGet, Path: "/server/docs/graphql"},
		{Method: http.MethodGet, Path: "/server/contact"},
		{Method: http.MethodGet, Path: "/server/preferences/tokens"},
		{Method: http.MethodGet, Path: "/server/preferences/sync/import"},
		{Method: http.MethodGet, Path: "/server/help/mcp"},
		{Method: http.MethodGet, Path: "/api/v1/jokes/:id"},
		{Method: http.MethodGet, Path: "/robots.txt"},
		{Method: http.MethodGet, Path: "/feed.xml"},
		{Method: http.MethodGet, Path: "/favicon.ico"},
		{Method: http.MethodGet, Path: "/static/*filepath"},
	})
	ConfigureURLResolution("jokes.example.test", nil, "0.0.0.0", "64580")
	SetRobotsRules([]string{"/"}, nil)
	t.Cleanup(func() {
		SetDiscoveryRoutes(nil)
		ConfigureURLResolution("", nil, "", "")
		SetRobotsRules(nil, nil)
	})

	router := chi.NewRouter()
	router.Get("/sitemap.xml", ServeSitemap)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/sitemap.xml", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("sitemap status = %d, want 200", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		"http://jokes.example.test:64580/",
		"http://jokes.example.test:64580/browse",
		"http://jokes.example.test:64580/server/docs/swagger",
		"http://jokes.example.test:64580/server/docs/graphql",
		"http://jokes.example.test:64580/jokes/aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sitemap missing %q", want)
		}
	}
	if strings.Contains(body, "<lastmod>") {
		t.Errorf("sitemap added a lastmod value without a page-specific authoritative timestamp: %s", body)
	}
	for _, forbidden := range []string{"/server/contact", "/server/preferences", "/server/preferences/sync", "/server/preferences/tokens", "/server/help", "/server/help/mcp", "/server/about", "/server/privacy", "/server/terms", "/server/preferences/sync/import", "/api/", "/robots.txt", "/feed.xml", "/favicon.ico", "/static/", "/jokes/1</loc>", "/jokes/2</loc>"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("sitemap contains forbidden location %q", forbidden)
		}
	}
}

func TestSitemapOmitsGeoIPRestrictedJokeIDs(t *testing.T) {
	loadFixture(t)
	firstID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	secondID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	models.SetPublicIDs(map[int]string{1: firstID, 2: secondID})
	SetDiscoveryRoutes([]DiscoveryRoute{{Method: http.MethodGet, Path: "/jokes/:id"}})
	t.Cleanup(func() { SetDiscoveryRoutes(nil) })
	request := httptest.NewRequest(http.MethodGet, "http://jokes.example.test/sitemap.xml", nil)
	request = WithGeoIPDeniedContentIDs(request, []string{"joke:" + firstID})
	var foundFirst, foundSecond bool
	for _, entry := range sitemapURLs(request) {
		foundFirst = foundFirst || strings.Contains(entry.Location, firstID)
		foundSecond = foundSecond || strings.Contains(entry.Location, secondID)
	}
	if foundFirst || !foundSecond {
		t.Fatalf("sitemap restricted=%t allowed=%t; want restricted absent and allowed present", foundFirst, foundSecond)
	}
}

func TestSitemapIndexSplitsAndBoundsLargeSitemaps(t *testing.T) {
	ConfigureURLResolution("jokes.example.test", nil, "0.0.0.0", "80")
	SetRobotsRules([]string{"/"}, nil)
	SetSitemapMaxURLs(2)
	SetDiscoveryRoutes([]DiscoveryRoute{
		{Method: http.MethodGet, Path: "/"},
		{Method: http.MethodGet, Path: "/browse"},
		{Method: http.MethodGet, Path: "/server/about"},
		{Method: http.MethodGet, Path: "/server/docs/swagger"},
	})
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetRobotsRules(nil, nil)
		SetSitemapMaxURLs(50000)
		SetDiscoveryRoutes(nil)
	})
	router := chi.NewRouter()
	router.Get("/sitemap.xml", ServeSitemap)
	router.Head("/sitemap.xml", ServeSitemap)
	router.Get("/sitemap-{part}.xml", ServeSitemapPart)
	router.Head("/sitemap-{part}.xml", ServeSitemapPart)
	index := httptest.NewRecorder()
	router.ServeHTTP(index, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/sitemap.xml", nil))
	if index.Code != http.StatusOK || !strings.Contains(index.Body.String(), "/sitemap-1.xml") || !strings.Contains(index.Body.String(), "/sitemap-2.xml") {
		t.Fatalf("sitemap index = %d: %s", index.Code, index.Body.String())
	}
	part := httptest.NewRecorder()
	router.ServeHTTP(part, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/sitemap-1.xml", nil))
	if part.Code != http.StatusOK || strings.Count(part.Body.String(), "<url>") != 2 {
		t.Fatalf("first sitemap part = %d with %d URLs: %s", part.Code, strings.Count(part.Body.String(), "<url>"), part.Body.String())
	}
	missing := httptest.NewRecorder()
	router.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/sitemap-3.xml", nil))
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing sitemap part status = %d, want 404", missing.Code)
	}
	for _, path := range []string{"/sitemap-0.xml", "/sitemap-x.xml", "/sitemap-999999999999999999999999.xml"} {
		invalid := httptest.NewRecorder()
		router.ServeHTTP(invalid, httptest.NewRequest(http.MethodGet, "http://jokes.example.test"+path, nil))
		if invalid.Code != http.StatusNotFound {
			t.Errorf("invalid sitemap part %q status = %d, want 404", path, invalid.Code)
		}
	}
}

func TestRobotsAndSecurityDiscoveryUseResolvedURLs(t *testing.T) {
	ConfigureURLResolution("public.example.test", []string{"10.2.3.4"}, "0.0.0.0", "64580")
	SetDiscoveryConfig("Jokes API", "Curated jokes.", "v1", 120, "https://github.com/apimgr/jokes/issues", "security@example.test", "https://github.com/apimgr/jokes/security/advisories/new", time.Time{})
	SetSecurityInstallationSecret([]byte("test-only-installation-secret"))
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetDiscoveryConfig("Jokes API", "", "v1", 120, "", "", "", time.Time{})
		SetSecurityInstallationSecret(nil)
	})

	router := chi.NewRouter()
	router.Get("/robots.txt", ServeRobotsTxt)
	router.Get("/.well-known/security.txt", ServeSecurityTxt)
	request := httptest.NewRequest(http.MethodGet, "https://public.example.test/.well-known/security.txt", nil)
	request.RemoteAddr = "10.2.3.4:9000"
	request.Header.Set("X-Forwarded-Host", "proxy.example.test")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Port", "443")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("security.txt status = %d, want 200", response.Code)
	}
	for _, want := range []string{
		"Contact: https://github.com/apimgr/jokes/security/advisories/new",
		"Contact: https://proxy.example.test/server/contact?security_id=",
		"Contact: mailto:security@example.test",
		"Policy: https://proxy.example.test/server/security/policy",
		"Expires: ",
	} {
		if !strings.Contains(response.Body.String(), want) {
			t.Errorf("security.txt missing %q", want)
		}
	}

	robots := httptest.NewRecorder()
	router.ServeHTTP(robots, httptest.NewRequest(http.MethodGet, "http://public.example.test/robots.txt", nil))
	if !strings.Contains(robots.Body.String(), "Sitemap: http://public.example.test:64580/sitemap.xml") {
		t.Errorf("robots.txt sitemap URL did not use the resolved request: %s", robots.Body.String())
	}
}

func TestGPCDiscoveryReflectsConfiguredPrivacySignal(t *testing.T) {
	discoveryMu.RLock()
	previousEnabled := discovery.gpcEnabled
	discoveryMu.RUnlock()
	healthStateMu.Lock()
	previousBuildDate := healthBuildDate
	healthBuildDate = "2026-11-29T12:34:56Z"
	healthStateMu.Unlock()
	SetGPCJSONEnabled(true)
	t.Cleanup(func() {
		healthStateMu.Lock()
		healthBuildDate = previousBuildDate
		healthStateMu.Unlock()
		SetGPCJSONEnabled(previousEnabled)
	})

	router := chi.NewRouter()
	router.Get("/.well-known/gpc.json", ServeGPCJSON)
	router.Head("/.well-known/gpc.json", ServeGPCJSON)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gpc.json", nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("GPC discovery response = %d %q", response.Code, response.Header().Get("Content-Type"))
	}
	var document map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode GPC discovery response: %v", err)
	}
	if document["gpc"] != true || document["lastUpdate"] != "2026-11-29" {
		t.Fatalf("GPC discovery document = %#v", document)
	}

	SetGPCJSONEnabled(false)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gpc.json", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled GPC discovery status = %d, want 404", response.Code)
	}
}

func TestPGPPublicKeyPublicationRequiresAnActiveKeyAndPolicy(t *testing.T) {
	configureTestPublicDomain(t, "jokes.example")
	keyPath := filepath.Join(t.TempDir(), "pgp.pub.asc")
	if err := os.Chmod(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	SetSecurityPublicKey(keyPath, true)
	t.Cleanup(func() { SetSecurityPublicKey("", false) })

	router := chi.NewRouter()
	router.Get("/.well-known/pgp-key.asc", ServePGPPublicKey)
	router.Get("/.well-known/security.txt", ServeSecurityTxt)
	request := httptest.NewRequest(http.MethodGet, "https://jokes.example/.well-known/pgp-key.asc", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("missing key status = %d, want 404", response.Code)
	}
	pair, err := pgp.Generate("Security Key", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	keyText := string(pair.PublicArmor)
	if err := os.WriteFile(keyPath, pair.PublicArmor, 0o600); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/pgp-keys" {
		t.Fatalf("published key response status=%d content-type=%q", response.Code, response.Header().Get("Content-Type"))
	}
	if fingerprint := pgpPublicFingerprint([]byte(keyText)); len(fingerprint) != 40 {
		t.Fatalf("v4 PGP fingerprint = %q, want 40 uppercase hex characters", fingerprint)
	}
	pgpData, ok := securityPageAPIData(request)["pgp"]
	if !ok {
		t.Fatal("security API omitted PGP data")
	}
	pgp, ok := pgpData.(map[string]any)
	fingerprint, _ := pgp["fingerprint"].(string)
	if !ok || pgp["available"] != true || pgp["url"] != "https://jokes.example/.well-known/pgp-key.asc" || len(fingerprint) != 40 {
		t.Fatalf("security API PGP data = %#v", pgpData)
	}
	securityTxt := httptest.NewRecorder()
	router.ServeHTTP(securityTxt, httptest.NewRequest(http.MethodGet, "https://jokes.example/.well-known/security.txt", nil))
	if !strings.Contains(securityTxt.Body.String(), "Encryption: https://jokes.example/.well-known/pgp-key.asc") {
		t.Fatalf("security.txt omitted the configured public key URL: %s", securityTxt.Body.String())
	}
	SetSecurityPublicKey(keyPath, false)
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled key publication status = %d, want 404", response.Code)
	}
}

func TestBrandingAssetsServeOnlyValidatedLocalImages(t *testing.T) {
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	SetBrandingAssetDir(directory)
	t.Cleanup(func() { SetBrandingAssetDir("") })
	if err := os.WriteFile(filepath.Join(directory, "logo.png"), []byte("png-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "oversized.png"), make([]byte, brandingImageLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "logo.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "unsafe.svg"), []byte(`<svg><script>alert(1)</script></svg>`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := resolveBrandingImage("logo.png"); got != "/branding/assets/logo.png" {
		t.Fatalf("resolveBrandingImage() = %q", got)
	}
	if got := resolveBrandingImage("logo.svg"); got != "/branding/assets/logo.svg" {
		t.Fatalf("resolveBrandingImage(valid SVG) = %q", got)
	}
	if got := resolveBrandingImage("unsafe.svg"); got != "" {
		t.Fatalf("resolveBrandingImage(unsafe SVG) = %q, want empty", got)
	}
	router := chi.NewRouter()
	router.Get("/branding/assets/{name}", ServeBrandingAsset)
	for _, test := range []struct {
		path string
		want int
	}{{"/branding/assets/logo.png", http.StatusOK}, {"/branding/assets/logo.svg", http.StatusOK}, {"/branding/assets/unsafe.svg", http.StatusNotFound}, {"/branding/assets/oversized.png", http.StatusNotFound}, {"/branding/assets/../secret", http.StatusNotFound}, {"/branding/assets/missing.png", http.StatusNotFound}} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.want {
			dirInfo, _ := os.Stat(directory)
			fileInfo, _ := os.Stat(filepath.Join(directory, "logo.png"))
			t.Errorf("GET %s status = %d, want %d (dir=%v file=%v body=%q)", test.path, response.Code, test.want, dirInfo.Mode(), fileInfo.Mode(), response.Body.String())
		}
		if test.path == "/branding/assets/logo.svg" && (response.Header().Get("X-Content-Type-Options") != "nosniff" || response.Header().Get("Content-Security-Policy") != "default-src 'none'; style-src 'unsafe-inline'; sandbox") {
			t.Errorf("SVG security headers are missing: %v", response.Header())
		}
	}
}

func TestBrandingSVGRejectsActiveAndExternalContent(t *testing.T) {
	for _, test := range []struct {
		name string
		svg  string
		want bool
	}{
		{name: "valid", svg: `<svg xmlns="http://www.w3.org/2000/svg"><rect width="1" height="1"/></svg>`, want: true},
		{name: "script", svg: `<svg><script/></svg>`},
		{name: "foreign object", svg: `<svg><foreignObject/></svg>`},
		{name: "event handler", svg: `<svg><rect onload="run()"/></svg>`},
		{name: "external href", svg: `<svg><image href="https://example.test/image.png"/></svg>`},
		{name: "external xlink href", svg: `<svg xmlns:xlink="http://www.w3.org/1999/xlink"><image xlink:href="//example.test/image.png"/></svg>`},
		{name: "fragment href", svg: `<svg><use href="#shape"/></svg>`, want: true},
		{name: "malformed", svg: `<svg><rect></svg>`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := validBrandingSVG([]byte(test.svg)); got != test.want {
				t.Errorf("validBrandingSVG() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestResolveBrandingImageEnforcesDecodedDataURILimit(t *testing.T) {
	valid := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, brandingImageLimit))
	if got := resolveBrandingImage(valid); got != valid {
		t.Fatal("resolveBrandingImage rejected a data URI at the image limit")
	}
	oversized := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, brandingImageLimit+1))
	if got := resolveBrandingImage(oversized); got != "" {
		t.Fatal("resolveBrandingImage accepted a data URI above the decoded image limit")
	}
}

func TestFeedsUseAbsoluteURLsAndSupportCachingAndHead(t *testing.T) {
	configureTestPublicDomain(t, "jokes.example.test")
	router := chi.NewRouter()
	router.Get("/feed.xml", ServeAtomFeed)
	router.Head("/feed.xml", ServeAtomFeed)
	router.Get("/rss.xml", ServeRSSFeed)
	router.Head("/rss.xml", ServeRSSFeed)

	atom := httptest.NewRecorder()
	router.ServeHTTP(atom, httptest.NewRequest(http.MethodGet, "https://jokes.example.test/feed.xml", nil))
	if atom.Code != http.StatusOK || atom.Header().Get("Content-Type") != "application/atom+xml; charset=utf-8" {
		t.Fatalf("Atom response = %d %q", atom.Code, atom.Header().Get("Content-Type"))
	}
	for _, want := range []string{`xmlns="http://www.w3.org/2005/Atom"`, "https://jokes.example.test/", "https://jokes.example.test/feed.xml"} {
		if !strings.Contains(atom.Body.String(), want) {
			t.Errorf("Atom feed missing %q: %s", want, atom.Body.String())
		}
	}
	if strings.Contains(atom.Body.String(), "<entry>") {
		t.Fatal("feed invented joke items without creation timestamps")
	}
	conditional := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "https://jokes.example.test/feed.xml", nil)
	request.Header.Set("If-None-Match", atom.Header().Get("ETag"))
	router.ServeHTTP(conditional, request)
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional Atom status = %d, want 304", conditional.Code)
	}
	head := httptest.NewRecorder()
	router.ServeHTTP(head, httptest.NewRequest(http.MethodHead, "https://jokes.example.test/rss.xml", nil))
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Type") != "application/rss+xml; charset=utf-8" {
		t.Fatalf("RSS HEAD response = %d, body %d, content-type %q", head.Code, head.Body.Len(), head.Header().Get("Content-Type"))
	}
	rss := httptest.NewRecorder()
	router.ServeHTTP(rss, httptest.NewRequest(http.MethodGet, "https://jokes.example.test/rss.xml", nil))
	if rss.Code != http.StatusOK || !strings.Contains(rss.Body.String(), "<channel>") || !strings.Contains(rss.Body.String(), "<link>https://jokes.example.test/</link>") {
		t.Fatalf("RSS GET response = %d: %s", rss.Code, rss.Body.String())
	}
	if strings.Contains(rss.Body.String(), "<lastBuildDate>") {
		t.Fatalf("empty RSS feed must omit lastBuildDate: %s", rss.Body.String())
	}
	lastModified := httptest.NewRecorder()
	modifiedRequest := httptest.NewRequest(http.MethodGet, "https://jokes.example.test/rss.xml", nil)
	modifiedRequest.Header.Set("If-Modified-Since", rss.Header().Get("Last-Modified"))
	router.ServeHTTP(lastModified, modifiedRequest)
	if lastModified.Code != http.StatusNotModified {
		t.Fatalf("If-Modified-Since response = %d, want 304", lastModified.Code)
	}
	atomHead := httptest.NewRecorder()
	router.ServeHTTP(atomHead, httptest.NewRequest(http.MethodHead, "https://jokes.example.test/feed.xml", nil))
	if atomHead.Code != http.StatusOK || atomHead.Body.Len() != 0 {
		t.Fatalf("Atom HEAD response = %d, body %d", atomHead.Code, atomHead.Body.Len())
	}
}

func TestServeFaviconReturnsCachedICO(t *testing.T) {
	SetFaviconSource("", "", "")
	t.Cleanup(func() { SetFaviconSource("", "", "") })
	router := chi.NewRouter()
	router.Get("/favicon.ico", ServeFavicon)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/favicon.ico", nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "image/x-icon" || len(response.Body.Bytes()) < 22 {
		t.Fatalf("favicon response = %d, %q, %d bytes", response.Code, response.Header().Get("Content-Type"), response.Body.Len())
	}
	if got := response.Body.Bytes()[:4]; got[0] != 0 || got[1] != 0 || got[2] != 1 || got[3] != 0 {
		t.Fatalf("favicon does not contain an ICO header: %v", got)
	}
	conditional := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/favicon.ico", nil)
	request.Header.Set("If-None-Match", response.Header().Get("ETag"))
	router.ServeHTTP(conditional, request)
	if conditional.Code != http.StatusNotModified {
		t.Fatalf("conditional favicon status = %d, want 304", conditional.Code)
	}
}

func TestServeFaviconUsesConfiguredDataURIAndLocalAsset(t *testing.T) {
	t.Cleanup(func() { SetFaviconSource("", "", "") })
	configDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(configDir, "assets"), 0o700); err != nil {
		t.Fatal(err)
	}
	SetFaviconSource("data:image/png;base64,iVBORw0KGgo=", filepath.Join(configDir, "assets"), filepath.Join(configDir, "cache"))
	data, mediaType := currentFavicon()
	if mediaType != "image/png" || string(data) != "\x89PNG\r\n\x1a\n" {
		t.Fatalf("data URI favicon = %q, %q", mediaType, data)
	}
	if err := os.WriteFile(filepath.Join(configDir, "assets", "custom.ico"), []byte("custom ico"), 0o600); err != nil {
		t.Fatal(err)
	}
	SetFaviconSource("custom.ico", filepath.Join(configDir, "assets"), filepath.Join(configDir, "cache"))
	data, mediaType = currentFavicon()
	if mediaType != "image/x-icon" || string(data) != "custom ico" {
		t.Fatalf("local favicon = %q, %q", mediaType, data)
	}
	SetFaviconSource("../outside.ico", filepath.Join(configDir, "assets"), filepath.Join(configDir, "cache"))
	data, mediaType = currentFavicon()
	if mediaType != "image/x-icon" || len(data) < 22 || string(data) == "custom ico" {
		t.Fatalf("path escape did not fall back to embedded icon: %q, %d bytes", mediaType, len(data))
	}
	SetFaviconSource("", "", "")
}

func TestAutodiscoverVerifiesPublishedCLIBinaryChecksum(t *testing.T) {
	ConfigureURLResolution("jokes.example.test,api.example.test", nil, "127.0.0.1", "8080")
	SetDiscoveryConfig("jokes", "", "v1", 120, "", "", "", time.Time{})
	SetDiscoveryVersion("1.2.3")
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetDiscoveryVersion("")
	})
	directory := t.TempDir()
	binary := []byte("release binary")
	name := "jokes-cli-linux-amd64"
	if err := os.WriteFile(filepath.Join(directory, name), binary, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	checksum := hex.EncodeToString(sum[:]) + "  " + name + "\n"
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(checksum), 0o600); err != nil {
		t.Fatal(err)
	}
	ConfigureCLIDiscovery(directory, "1.0.0")
	t.Cleanup(func() { ConfigureCLIDiscovery("", "") })

	router := chi.NewRouter()
	router.Get("/api/autodiscover", ServeAutodiscover)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/api/autodiscover", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("autodiscover status = %d, want 200", response.Code)
	}
	if !strings.Contains(response.Body.String(), `"linux-amd64":{"sha256":"`+hex.EncodeToString(sum[:])+`","version":"1.2.3"}`) {
		t.Errorf("autodiscover did not publish the verified binary: %s", response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"cli_min_version":"1.0.0"`) {
		t.Errorf("autodiscover omitted the configured minimum version: %s", response.Body.String())
	}
	for _, field := range []string{`"name":"jokes"`, `"version":"1.2.3"`, `"current_version":"v1"`, `"urls":["http://jokes.example.test:8080","http://api.example.test:8080"]`} {
		if !strings.Contains(response.Body.String(), field) {
			t.Errorf("autodiscover omitted %s: %s", field, response.Body.String())
		}
	}
	for _, forbidden := range []string{`"server":`, `"options":`, `"configuration":`, `"api_schema_url":`} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Errorf("autodiscover exposed forbidden field %s: %s", forbidden, response.Body.String())
		}
	}
}

func TestAutodiscoverOmitsInvalidCLIMinimumVersionAndWarnsOnce(t *testing.T) {
	directory := t.TempDir()
	binary := []byte("release binary")
	name := "jokes-cli-linux-amd64"
	if err := os.WriteFile(filepath.Join(directory, name), binary, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	previousWriter := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previousWriter) })
	ConfigureCLIDiscovery(directory, "20261222120000-beta")
	if got := strings.Count(logged.String(), "WARN cli.minimum_version_invalid"); got != 1 {
		t.Fatalf("invalid minimum warning count after configuration = %d, want 1", got)
	}
	t.Cleanup(func() { ConfigureCLIDiscovery("", "") })

	router := chi.NewRouter()
	router.Get("/api/autodiscover", ServeAutodiscover)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/api/autodiscover", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("autodiscover status = %d, want 200", response.Code)
	}
	if strings.Contains(response.Body.String(), `"cli_min_version"`) {
		t.Errorf("autodiscover published an invalid minimum version: %s", response.Body.String())
	}
}

func TestCLIMinimumVersionMustMatchPublishedFormat(t *testing.T) {
	directory := t.TempDir()
	binary := []byte("release binary")
	name := "jokes-cli-linux-amd64"
	if err := os.WriteFile(filepath.Join(directory, name), binary, 0o600); err != nil {
		t.Fatal(err)
	}
	writeRelease := func(version string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte(version+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(binary)
		if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct {
		published string
		minimum   string
		want      string
	}{
		{published: "1.2.3", minimum: "1.0.0", want: "1.0.0"},
		{published: "20261223120000-beta", minimum: "20261222120000-beta", want: "20261222120000-beta"},
		{published: "1.2.3-beta", minimum: "1.0.0-beta", want: "1.0.0-beta"},
		{published: "abcdef0", minimum: "abcdef0", want: "abcdef0"},
		{published: "1.2.3", minimum: "20261222120000-beta"},
		{published: "1.2.3", minimum: "not-a-version"},
	} {
		writeRelease(test.published)
		if got := validatedCLIMinimumVersion(directory, test.minimum); got != test.want {
			t.Errorf("validatedCLIMinimumVersion(%q, %q) = %q, want %q", test.published, test.minimum, got, test.want)
		}
	}
}

func TestAutodiscoverPublishesOnlyExplicitlyExposedHealthyOverlays(t *testing.T) {
	router := chi.NewRouter()
	router.Get("/api/autodiscover", ServeAutodiscover)
	request := func() string {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "http://jokes.example.test/api/autodiscover", nil))
		if response.Code != http.StatusOK {
			t.Fatalf("autodiscover status = %d", response.Code)
		}
		return response.Body.String()
	}
	SetOverlayDiscovery("abc.onion", "xyz.b32.i2p", false, false)
	t.Cleanup(func() { SetOverlayDiscovery("", "", false, false) })
	if body := request(); strings.Contains(body, ".onion") || strings.Contains(body, ".b32.i2p") {
		t.Fatalf("unexposed overlay addresses were published: %s", body)
	}
	SetOverlayDiscovery("abc.onion", "xyz.b32.i2p", true, false)
	if body := request(); !strings.Contains(body, `"onion":"abc.onion"`) || strings.Contains(body, ".b32.i2p") {
		t.Fatalf("overlay exposure settings were not applied: %s", body)
	}
}

func TestAutodiscoverOmitsClearnetOriginsForOverlayRequests(t *testing.T) {
	ConfigureURLResolution("jokes.example.test,api.example.test", nil, "127.0.0.1", "8080")
	SetOverlayHosts("abc.onion", "xyz.b32.i2p")
	SetOverlayDiscovery("abc.onion", "xyz.b32.i2p", true, true)
	t.Cleanup(func() {
		ConfigureURLResolution("", nil, "", "")
		SetOverlayHosts("", "")
		SetOverlayDiscovery("", "", false, false)
	})
	router := chi.NewRouter()
	router.Get("/api/autodiscover", ServeAutodiscover)
	for _, host := range []string{"abc.onion", "xyz.b32.i2p"} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/autodiscover", nil)
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"urls":[]`) {
			t.Errorf("overlay autodiscovery for %s leaked clearnet origins: status=%d body=%s", host, response.Code, response.Body.String())
		}
	}
}

func TestServeCLIBinaryStreamsOnlyVerifiedArtifacts(t *testing.T) {
	directory := t.TempDir()
	binary := []byte("verified release binary")
	name := "jokes-cli-linux-amd64"
	if err := os.WriteFile(filepath.Join(directory, name), binary, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(binary)
	if err := os.WriteFile(filepath.Join(directory, "version.txt"), []byte("1.2.3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "sha256.txt"), []byte(hex.EncodeToString(sum[:])+"  "+name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ConfigureCLIDiscovery(directory, "")
	SetCLIBinaryDownloadRequireAuth(false)
	t.Cleanup(func() {
		ConfigureCLIDiscovery("", "")
		SetCLIBinaryDownloadRequireAuth(false)
	})
	router := chi.NewRouter()
	router.Get("/api/v1/cli/binaries/{filename}", ServeCLIBinary)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/cli/binaries/"+name, nil))
	if response.Code != http.StatusOK || response.Body.String() != string(binary) || response.Header().Get("X-Checksum-SHA256") != hex.EncodeToString(sum[:]) || response.Header().Get("X-CLI-Version") != "1.2.3" {
		t.Fatalf("verified CLI response status=%d headers=%v body=%q", response.Code, response.Header(), response.Body.String())
	}

	if err := os.WriteFile(filepath.Join(directory, name), []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/cli/binaries/"+name, nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("tampered CLI artifact status = %d, want 404", response.Code)
	}
}

func TestServeCLIBinaryCanRequireBearerAuthentication(t *testing.T) {
	SetCLIBinaryDownloadRequireAuth(true)
	t.Cleanup(func() { SetCLIBinaryDownloadRequireAuth(false) })
	router := chi.NewRouter()
	router.Get("/api/v1/cli/binaries/{filename}", ServeCLIBinary)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/cli/binaries/jokes-cli-linux-amd64", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated CLI download status = %d, want 401", response.Code)
	}
}
