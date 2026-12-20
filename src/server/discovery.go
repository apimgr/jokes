package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	models "github.com/apimgr/jokes/src/server/model"
	"github.com/go-chi/chi/v5"
)

// ConfigureCLIDiscovery installs the directory containing operator-provided
// CLI releases. Invalid or incomplete release files are omitted from discovery.
var cliVersionsCache = struct {
	sync.Mutex
	directory   string
	fingerprint string
	versions    map[string]map[string]any
}{versions: make(map[string]map[string]any)}

func ConfigureCLIDiscovery(directory, minimumVersion string) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	if directory != "" {
		directory = filepath.Clean(directory)
	}
	discovery.cliDirectory = directory
	discovery.cliMinimumVersion = strings.TrimSpace(minimumVersion)
	cliVersionsCache.Lock()
	cliVersionsCache.directory = ""
	cliVersionsCache.fingerprint = ""
	cliVersionsCache.versions = make(map[string]map[string]any)
	cliVersionsCache.Unlock()
}

// SetCLIBinaryDownloadRequireAuth controls optional authentication for published CLI artifacts.
func SetCLIBinaryDownloadRequireAuth(required bool) {
	discoveryMu.Lock()
	discovery.cliRequireAuth = required
	discoveryMu.Unlock()
}

// ServeRobotsTxt emits the shared crawler policy and the current request URL.
func ServeRobotsTxt(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	allow := append([]string(nil), robotsAllow...)
	deny := append([]string(nil), robotsDeny...)
	discoveryMu.RUnlock()
	var body strings.Builder
	body.WriteString("User-agent: *\n")
	for _, rule := range allow {
		body.WriteString("Allow: " + rule + "\n")
	}
	for _, rule := range deny {
		body.WriteString("Disallow: " + rule + "\n")
	}
	body.WriteString("Sitemap: " + BuildURL(r, "/sitemap.xml") + "\n")
	writeDiscoveryText(w, r, body.String())
}

// ServeGPCJSON publishes the Global Privacy Control discovery document when the
// server is configured to honor Sec-GPC.
func ServeGPCJSON(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	enabled := discovery.gpcEnabled
	discoveryMu.RUnlock()
	if !enabled {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	healthStateMu.RLock()
	buildDate := healthBuildDate
	healthStateMu.RUnlock()
	lastUpdate := ""
	if parsed, err := time.Parse(time.RFC3339, buildDate); err == nil {
		lastUpdate = parsed.UTC().Format("2006-01-02")
	}
	w.Header().Set("Cache-Control", "public, max-age=300")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		return
	}
	writeDiscoveryJSON(w, http.StatusOK, map[string]any{"gpc": true, "lastUpdate": lastUpdate})
}

// ServeSecurityTxt emits the required RFC 9116 contacts and policy URL.
func ServeSecurityTxt(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	config := discovery
	discoveryMu.RUnlock()
	now := time.Now().UTC()
	var body strings.Builder
	if isHTTPSURL(config.reportURL) {
		body.WriteString("Contact: " + config.reportURL + "\n")
	}
	if securityID := CurrentSecurityID(now); contactEnabled && securityID != "" {
		contactPath := "/server/contact?security_id=" + url.QueryEscape(securityID)
		body.WriteString("Contact: " + BuildURL(r, contactPath) + "\n")
	}
	securityContact := config.securityContact
	if validEmail(securityContact) {
		body.WriteString("Contact: mailto:" + securityContact + "\n")
	}
	body.WriteString("Policy: " + BuildURL(r, "/server/security/policy") + "\n")
	body.WriteString("Expires: " + securityExpiry(config, now).UTC().Format("2006-01-02T15:04:05.000Z") + "\n")
	if config.publishPGPKey && activePGPPublicKey(config.pgpPublicKeyPath) != nil {
		body.WriteString("Encryption: " + BuildURL(r, "/.well-known/pgp-key.asc") + "\n")
	}
	writeDiscoveryText(w, r, body.String())
}

// ServePGPPublicKey publishes the active ASCII-armored security key when present.
func ServePGPPublicKey(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	path, publish := discovery.pgpPublicKeyPath, discovery.publishPGPKey
	discoveryMu.RUnlock()
	if !publish {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	key := activePGPPublicKey(path)
	if key == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/pgp-keys")
	w.Header().Set("Cache-Control", "public, max-age=300")
	sum := sha256.Sum256(key)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeDiscoveryData(w, http.StatusOK, "application/pgp-keys", []byte(key))
}

func activePGPPublicKey(path string) []byte {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	directoryInfo, err := os.Lstat(filepath.Dir(path))
	if err != nil || !directoryInfo.IsDir() || directoryInfo.Mode()&os.ModeSymlink != 0 || directoryInfo.Mode().Perm() != 0o700 {
		return nil
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 128*1024 {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil
	}
	key, err := io.ReadAll(io.LimitReader(file, 128*1024+1))
	if err != nil || len(key) > 128*1024 || pgpPublicFingerprint(key) == "" {
		return nil
	}
	return key
}

func pgpPublicFingerprint(armor []byte) string {
	fingerprint, err := pgp.Fingerprint(armor)
	if err != nil {
		return ""
	}
	return fingerprint
}

func ServeBrandingAsset(w http.ResponseWriter, r *http.Request) {
	name := chi.URLParam(r, "name")
	if filepath.Base(name) != name || !allowedBrandAsset(name) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	seoState.RLock()
	directory := brandingAssetDir
	seoState.RUnlock()
	if directory == "" || directory == "." {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	dirInfo, err := os.Lstat(directory)
	if err != nil || !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 || dirInfo.Mode().Perm() != 0o700 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path := filepath.Join(directory, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 2*1024*1024 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", mime.TypeByExtension(filepath.Ext(name)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("ETag", `"`+strconv.FormatInt(info.Size(), 16)+"-"+strconv.FormatInt(info.ModTime().Unix(), 16)+`"`)
	http.ServeContent(w, r, name, info.ModTime(), file)
}

// ServeLLMSTxt describes the real public API and registered routes.
func ServeLLMSTxt(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	config := discovery
	routes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	discoveryMu.RUnlock()
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path == routes[j].Path {
			return routes[i].Method < routes[j].Method
		}
		return routes[i].Path < routes[j].Path
	})
	var body strings.Builder
	body.WriteString("# " + cleanText(config.projectName) + "\n\n")
	if config.description != "" {
		body.WriteString("> " + cleanText(config.description) + "\n\n")
	}
	body.WriteString("## API\n\n")
	body.WriteString("Base URL: " + BuildURL(r, APIBasePath()) + "\n")
	body.WriteString("Authentication: none for public read-only joke data; Bearer tokens identify owners and are required for MCP.\n")
	_, _ = fmt.Fprintf(&body, "Rate limit: %d requests per minute\n", config.rateLimit)
	body.WriteString("MCP: " + BuildURL(r, "/mcp") + " (Streamable HTTP; Bearer token required)\n\n")
	body.WriteString("## Endpoints\n\n")
	for _, route := range routes {
		if route.Method == "" || route.Path == "" || !route.Listed || route.Internal || route.Auth == "operator" || route.Auth == "service" {
			continue
		}
		path := strings.Replace(route.Path, "/api/{api_version}", APIBasePath(), 1)
		if strings.HasPrefix(path, "/api/") && !strings.HasPrefix(path, APIBasePath()+"/") {
			continue
		}
		if strings.Contains(path, "/metrics") {
			continue
		}
		body.WriteString("- " + route.Method + " " + path)
		if route.Summary != "" {
			body.WriteString(" - " + cleanText(route.Summary))
		}
		switch route.Auth {
		case "owner":
			body.WriteString(" (Bearer owner token required)")
		case "token":
			body.WriteString(" (Bearer token required)")
		}
		body.WriteByte('\n')
	}
	body.WriteString("\n## Capabilities\n\n- Browse, search, and retrieve curated jokes\n- Filter by category and retrieve category counts\n- Query the public API with REST, GraphQL, or the companion CLI\n\n## Contact\n\n")
	if config.apiContact != "" {
		body.WriteString("API issues: " + cleanText(config.apiContact) + "\n")
	}
	if securityContact := config.securityContact; securityContact != "" {
		body.WriteString("Security: " + cleanText(securityContact) + "\n")
	}
	writeDiscoveryText(w, r, body.String())
}

// ServeSitemap generates absolute URLs for public HTML pages and joke details.
func ServeSitemap(w http.ResponseWriter, r *http.Request) {
	urls := sitemapURLs(r)
	discoveryMu.RLock()
	limit := sitemapMaxURLs
	lastModified := sitemapLastModified
	discoveryMu.RUnlock()
	if limit <= 0 || limit > 50000 {
		limit = 50000
	}
	if len(urls) > limit {
		pages := (len(urls) + limit - 1) / limit
		entries := make([]sitemapIndexEntry, 0, pages)
		for page := 1; page <= pages; page++ {
			entries = append(entries, sitemapIndexEntry{Location: BuildURL(r, fmt.Sprintf("/sitemap-%d.xml", page)), LastModified: lastModified})
		}
		body, err := xml.MarshalIndent(sitemapIndexDocument{XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9", Sitemaps: entries}, "", "  ")
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeDiscoveryXML(w, r, append([]byte(xml.Header), body...))
		return
	}
	writeSitemapPage(w, r, urls)
}

// ServeSitemapPart emits one bounded sitemap referenced by /sitemap.xml.
func ServeSitemapPart(w http.ResponseWriter, r *http.Request) {
	part, err := strconv.Atoi(strings.TrimSuffix(chi.URLParam(r, "part"), ".xml"))
	if err != nil || part < 1 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	urls := sitemapURLs(r)
	discoveryMu.RLock()
	limit := sitemapMaxURLs
	discoveryMu.RUnlock()
	if limit <= 0 || limit > 50000 {
		limit = 50000
	}
	start := (part - 1) * limit
	if start >= len(urls) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	end := start + limit
	if end > len(urls) {
		end = len(urls)
	}
	writeSitemapPage(w, r, urls[start:end])
}

func sitemapURLs(r *http.Request) []sitemapEntry {
	discoveryMu.RLock()
	routes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	allow := append([]string(nil), robotsAllow...)
	deny := append([]string(nil), robotsDeny...)
	lastModified := sitemapLastModified
	discoveryMu.RUnlock()
	paths := make(map[string]string)
	for _, route := range routes {
		if route.Method != http.MethodGet || !isSitemapRoute(route.Path) {
			continue
		}
		if strings.Contains(route.Path, ":id") || strings.Contains(route.Path, "{id}") {
			for _, joke := range models.GetAllJokes() {
				if joke.PublicID != "" {
					paths["/jokes/"+url.PathEscape(joke.PublicID)] = "0.6"
				}
			}
			continue
		}
		if strings.Contains(route.Path, ":category") || strings.Contains(route.Path, "{category}") {
			for _, category := range models.GetCategories() {
				paths["/categories/"+url.PathEscape(category)] = "0.6"
			}
			continue
		}
		priority := "0.8"
		if route.Path == "/" {
			priority = "1.0"
		} else if strings.HasPrefix(route.Path, "/server/docs/") {
			priority = "0.7"
		}
		paths[route.Path] = priority
	}
	urls := make([]sitemapEntry, 0, len(paths))
	for path, priority := range paths {
		if !robotsAllows(path, allow, deny) {
			continue
		}
		urls = append(urls, sitemapEntry{Location: BuildURL(r, path), LastModified: lastModified, ChangeFrequency: "weekly", Priority: priority})
		if path == "/" {
			urls[len(urls)-1].ChangeFrequency = "daily"
		}
	}
	sort.Slice(urls, func(i, j int) bool { return urls[i].Location < urls[j].Location })
	return urls
}

func writeSitemapPage(w http.ResponseWriter, r *http.Request, urls []sitemapEntry) {
	body, err := xml.MarshalIndent(sitemapDocument{XMLNS: "http://www.sitemaps.org/schemas/sitemap/0.9", URLs: urls}, "", "  ")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	writeDiscoveryXML(w, r, append([]byte(xml.Header), body...))
}

type sitemapDocument struct {
	XMLName xml.Name       `xml:"urlset"`
	XMLNS   string         `xml:"xmlns,attr"`
	URLs    []sitemapEntry `xml:"url"`
}

type sitemapEntry struct {
	Location        string `xml:"loc"`
	LastModified    string `xml:"lastmod,omitempty"`
	ChangeFrequency string `xml:"changefreq"`
	Priority        string `xml:"priority"`
}

type sitemapIndexDocument struct {
	XMLName  xml.Name            `xml:"sitemapindex"`
	XMLNS    string              `xml:"xmlns,attr"`
	Sitemaps []sitemapIndexEntry `xml:"sitemap"`
}

type sitemapIndexEntry struct {
	Location     string `xml:"loc"`
	LastModified string `xml:"lastmod,omitempty"`
}

func isSitemapRoute(path string) bool {
	for _, page := range RegisteredPageRoutes() {
		if matchPagePath(page.Path, path) {
			return page.Sitemap
		}
	}
	if path == "/server" || strings.HasPrefix(path, "/server/") || strings.HasPrefix(path, "/api/") || path == "/mcp" || strings.HasPrefix(path, "/static/") || strings.HasPrefix(path, "/branding/assets/") || strings.HasPrefix(path, "/.well-known/") || strings.HasPrefix(path, "/locales/") || path == "/robots.txt" || path == "/sitemap.xml" || strings.HasPrefix(path, "/sitemap-") || path == "/feed.xml" || path == "/rss.xml" || path == "/favicon.ico" || path == "/manifest.json" || path == "/sw.js" || strings.Contains(path, "*") {
		return false
	}
	if strings.Contains(path, ":") && path != "/jokes/:id" && path != "/categories/:category" {
		return false
	}
	if strings.ContainsAny(path, "{}") && path != "/jokes/{id}" && path != "/categories/{category}" {
		return false
	}
	return true
}

func robotsAllows(path string, allow, deny []string) bool {
	allowed := false
	for _, rule := range allow {
		if rule == "/" || path == rule || strings.HasPrefix(path, strings.TrimSuffix(rule, "*")) {
			allowed = true
		}
	}
	for _, rule := range deny {
		pattern := strings.TrimSuffix(rule, "*")
		if rule != "" && (path == rule || strings.HasPrefix(path, pattern)) {
			return false
		}
	}
	return allowed
}

// ServeAutodiscover returns machine-readable public settings and verified CLI
// release checksums before the client knows the API version.
func ServeAutodiscover(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	config := discovery
	discoveryMu.RUnlock()
	data := map[string]any{
		"name":            config.projectName,
		"version":         config.version,
		"api":             map[string]any{"current_version": config.apiVersion},
		"urls":            publicOrigins(r),
		"cli_versions":    availableCLIVersions(config.cliDirectory),
		"cli_min_version": config.cliMinimumVersion,
	}
	if config.exposeOnion && config.onionAddress != "" {
		data["onion"] = config.onionAddress
	}
	if config.exposeI2P && config.i2pAddress != "" {
		data["i2p"] = config.i2pAddress
	}
	writeDiscoveryJSON(w, http.StatusOK, map[string]any{"ok": true, "data": data})
}

func publicOrigins(request *http.Request) []string {
	urlConfigMu.RLock()
	domainSetting := urlConfig.domain
	onionAddress := urlConfig.onionAddress
	i2pAddress := urlConfig.i2pAddress
	urlConfigMu.RUnlock()
	if request != nil {
		requestHost, _ := splitHostPort(request.Host)
		requestHost = strings.TrimSuffix(strings.ToLower(requestHost), ".")
		if requestHost == onionAddress || requestHost == i2pAddress || strings.HasSuffix(requestHost, ".onion") || strings.HasSuffix(requestHost, ".b32.i2p") {
			return []string{}
		}
	}

	origins := make([]string, 0, len(configuredDomains(domainSetting))+1)
	seen := make(map[string]struct{})
	appendOrigin := func(scheme, host, port string) {
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
		if !validHostname(host) || strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".b32.i2p") {
			return
		}
		if scheme != "http" && scheme != "https" {
			return
		}
		origin := scheme + "://" + host
		if port != "" && (scheme != "http" || port != "80") && (scheme != "https" || port != "443") {
			origin += ":" + port
		}
		if _, exists := seen[origin]; !exists {
			seen[origin] = struct{}{}
			origins = append(origins, origin)
		}
	}

	scheme, port := "http", ""
	if request != nil && request.TLS != nil {
		scheme = "https"
	}
	if request != nil {
		if resolved, err := url.Parse(BuildURL(request, "/")); err == nil {
			if resolved.Scheme == "http" || resolved.Scheme == "https" {
				scheme = resolved.Scheme
			}
			if resolved.Hostname() != "" {
				appendOrigin(scheme, resolved.Hostname(), resolved.Port())
				port = resolved.Port()
			}
		}
	}
	for _, domain := range configuredDomains(domainSetting) {
		appendOrigin(scheme, domain, port)
	}
	return origins
}

// ServeLocale publishes one of the embedded translation catalogs to the web client.
func ServeLocale(w http.ResponseWriter, r *http.Request) {
	localeName := strings.TrimSuffix(chi.URLParam(r, "lang"), ".json")
	locale, ok := i18n.LocaleJSON(localeName)
	if !ok {
		writeDiscoveryJSON(w, http.StatusNotFound, map[string]any{"ok": false, "error": "NOT_FOUND", "message": "Locale not found"})
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	writeDiscoveryData(w, http.StatusOK, "application/json; charset=utf-8", locale)
}

// ServeCLIBinary streams a verified operator-provided CLI release artifact.
func ServeCLIBinary(w http.ResponseWriter, r *http.Request) {
	discoveryMu.RLock()
	config := discovery
	discoveryMu.RUnlock()
	if config.cliRequireAuth {
		if tokenManager == nil {
			writeDiscoveryJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "UNAUTHORIZED", "message": "Bearer token required"})
			return
		}
		if _, err := tokenManager.Authenticate(r.Context(), requestBearerToken(r)); err != nil {
			writeDiscoveryJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "UNAUTHORIZED", "message": "Bearer token is invalid"})
			return
		}
	}
	name, pathErr := paths.SafeResourcePath(chi.URLParam(r, "filename"))
	if pathErr != nil || name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\\`) || !strings.HasPrefix(name, "jokes-cli-") {
		http.NotFound(w, r)
		return
	}
	platform := strings.TrimSuffix(name, ".exe")
	platform = strings.TrimPrefix(platform, "jokes-cli-")
	parts := strings.Split(platform, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || (strings.HasSuffix(name, ".exe") && parts[0] != "windows") {
		http.NotFound(w, r)
		return
	}
	release, published := availableCLIVersions(config.cliDirectory)[platform]
	if !published {
		http.NotFound(w, r)
		return
	}
	path, err := paths.SafeFilePath(config.cliDirectory, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = file.Close() }()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		http.NotFound(w, r)
		return
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	checksum := hex.EncodeToString(hash.Sum(nil))
	expected, _ := release["sha256"].(string)
	if checksum != expected {
		log.Printf("WARN cli.binary_checksum_mismatch platform=%s", platform)
		http.NotFound(w, r)
		return
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	version, _ := release["version"].(string)
	clientIP := ""
	if resolvedIP := ResolveClientIP(r); resolvedIP != nil {
		clientIP = resolvedIP.String()
	}
	log.Printf("INFO cli.update_started os_arch=%s version=%s client_ip=%s", platform, version, clientIP)
	if tokenManager != nil {
		_ = tokenManager.AuditEvent(r.Context(), "cli", "cli.update_started", map[string]string{
			"os_arch":   platform,
			"version":   version,
			"client_ip": clientIP,
		})
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("X-Checksum-SHA256", checksum)
	w.Header().Set("X-CLI-Version", version)
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func availableCLIVersions(directory string) map[string]map[string]any {
	cliVersionsCache.Lock()
	defer cliVersionsCache.Unlock()
	fingerprint := cliDirectoryFingerprint(directory)
	if directory == cliVersionsCache.directory && fingerprint != "" && fingerprint == cliVersionsCache.fingerprint {
		return cloneCLIVersions(cliVersionsCache.versions)
	}
	versions := computeCLIVersions(directory)
	cliVersionsCache.directory = directory
	cliVersionsCache.fingerprint = fingerprint
	cliVersionsCache.versions = versions
	return cloneCLIVersions(versions)
}

func computeCLIVersions(directory string) map[string]map[string]any {
	versions := make(map[string]map[string]any)
	if directory == "" {
		return versions
	}
	versionData, err := os.ReadFile(filepath.Join(directory, "version.txt"))
	if err != nil {
		return versions
	}
	version := strings.TrimSpace(string(versionData))
	if version == "" || strings.ContainsAny(version, "\r\n") {
		return versions
	}
	checksumData, err := os.ReadFile(filepath.Join(directory, "sha256.txt"))
	if err != nil {
		return versions
	}
	expected := parseChecksums(string(checksumData))
	if len(expected) == 0 {
		return versions
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return versions
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(name, "jokes-cli-") {
			continue
		}
		platform := strings.TrimPrefix(name, "jokes-cli-")
		platform = strings.TrimSuffix(platform, ".exe")
		parts := strings.Split(platform, "-")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			continue
		}
		wantHash := expected[name]
		if wantHash == "" {
			wantHash = expected["*"]
		}
		if len(wantHash) != sha256.Size*2 {
			continue
		}
		if _, err := hex.DecodeString(wantHash); err != nil {
			continue
		}
		binary, err := os.Open(filepath.Join(directory, name))
		if err != nil {
			continue
		}
		info, statErr := binary.Stat()
		if statErr != nil || !info.Mode().IsRegular() {
			_ = binary.Close()
			continue
		}
		actual := sha256.New()
		_, copyErr := io.Copy(actual, binary)
		closeErr := binary.Close()
		if copyErr != nil || closeErr != nil {
			continue
		}
		if hex.EncodeToString(actual.Sum(nil)) == wantHash {
			versions[platform] = map[string]any{"version": version, "sha256": wantHash}
		} else {
			log.Printf("WARN cli.binary_checksum_mismatch platform=%s", platform)
		}
	}
	return versions
}

func cliDirectoryFingerprint(directory string) string {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return ""
	}
	var signature strings.Builder
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		signature.WriteString(entry.Name())
		signature.WriteByte(':')
		_, _ = fmt.Fprintf(&signature, "%d:%d;", info.Size(), info.ModTime().UnixNano())
	}
	return signature.String()
}

func cloneCLIVersions(source map[string]map[string]any) map[string]map[string]any {
	clone := make(map[string]map[string]any, len(source))
	for platform, release := range source {
		copyRelease := make(map[string]any, len(release))
		for key, value := range release {
			copyRelease[key] = value
		}
		clone[platform] = copyRelease
	}
	return clone
}

func parseChecksums(contents string) map[string]string {
	checksums := make(map[string]string)
	for _, line := range strings.Split(contents, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 1 {
			checksums["*"] = strings.ToLower(fields[0])
			continue
		}
		if len(fields) >= 2 {
			filename := strings.TrimPrefix(strings.TrimPrefix(fields[1], "*"), "./")
			checksums[filepath.Base(filename)] = strings.ToLower(fields[0])
		}
	}
	return checksums
}

func isHTTPSURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Host != "" && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
}

func validEmail(value string) bool {
	return value != "" && !strings.ContainsAny(value, "\r\n ") && strings.Count(value, "@") == 1
}

func cleanText(value string) string {
	return strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.TrimSpace(value))
}

func requestBearerToken(request *http.Request) string {
	if request == nil {
		return ""
	}
	header := request.Header.Get("Authorization")
	if len(header) < 8 || !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func writeDiscoveryJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeDiscoveryData(w http.ResponseWriter, status int, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeDiscoveryText(w http.ResponseWriter, r *http.Request, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeDiscoveryData(w, http.StatusOK, "text/plain; charset=utf-8", []byte(body))
}

func writeDiscoveryXML(w http.ResponseWriter, r *http.Request, body []byte) {
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	writeDiscoveryData(w, http.StatusOK, "application/xml; charset=utf-8", body)
}
