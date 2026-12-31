package server

import (
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/go-chi/chi/v5"
)

// PageRoute describes a server-rendered page and a representative request path
// used by the page conformance suite.
type PageRoute struct {
	Path           string
	TestPath       string
	JSONPath       string
	Class          string
	Handler        func(*RequestContext)
	CacheSafe      bool
	Hub            string
	TitleKey       string
	DescriptionKey string
	Order          int
	Enabled        func() bool
	FooterLink     bool
	Sitemap        bool
}

func pageRouteRegistry() []PageRoute {
	return []PageRoute{
		{Path: "/", TestPath: "/", JSONPath: "/homepage", Handler: ServeHome, Sitemap: true},
		{Path: "/browse", TestPath: "/browse", JSONPath: "/jokes/all", Handler: ServeBrowse, Sitemap: true},
		{Path: "/search", TestPath: "/search", JSONPath: "/jokes/search", Handler: ServeSearch, Sitemap: true},
		{Path: "/random", TestPath: "/random", JSONPath: "/jokes/random", Handler: ServeRandom, Sitemap: true},
		{Path: "/jokes/{id}", TestPath: "/jokes/11111111-1111-4111-8111-111111111111", JSONPath: "/jokes/{id}", Handler: ServeJokeByID, Sitemap: true},
		{Path: "/categories", TestPath: "/categories", JSONPath: "/jokes/categories", Handler: ServeCategories, Sitemap: true},
		{Path: "/categories/{category}", TestPath: "/categories/dev", JSONPath: "/jokes/categories/{category}", Handler: ServeCategory, Sitemap: true},
		{Path: "/server/about", TestPath: "/server/about", JSONPath: "/server/about", Handler: ServeServerInfo},
		{Path: "/server/help", TestPath: "/server/help", JSONPath: "/server/help", Handler: ServeServerInfo, TitleKey: "common.help", FooterLink: true},
		{Path: "/server/healthz", TestPath: "/server/healthz", JSONPath: "/server/healthz", Handler: ServeHealth},
		{Path: "/server/privacy", TestPath: "/server/privacy", JSONPath: "/server/privacy", Handler: ServeServerInfo},
		{Path: "/server/terms", TestPath: "/server/terms", JSONPath: "/server/terms", Handler: ServeServerInfo},
		{Path: "/server/dpo", TestPath: "/server/dpo", JSONPath: "/server/dpo", Handler: ServeDPO},
		{Path: "/server/contact", TestPath: "/server/contact", JSONPath: "/server/contact", Handler: ServeContact},
		{Path: "/server/security", TestPath: "/server/security", JSONPath: "/server/security", Handler: ServeServerInfo},
		{Path: "/server/security/policy", TestPath: "/server/security/policy", JSONPath: "/server/security/policy", Handler: ServeServerInfo},
		{Path: "/server/security/thanks", TestPath: "/server/security/thanks", JSONPath: "/server/security/thanks", Handler: ServeServerInfo},
		{Path: "/server/security/report/{tracking_id}", TestPath: "/server/security/report/sec_0123456789abcdef?token=conformance-status-token", Handler: ServeSecurityReportStatus},
		{Path: "/server/help/mcp", TestPath: "/server/help/mcp", JSONPath: "/server/help/mcp", Handler: ServeServerInfo, Hub: "/server/help", TitleKey: "help.mcp_title", DescriptionKey: "help.mcp_description", Order: 1, Enabled: func() bool { return true }},
		{Path: "/server/preferences", TestPath: "/server/preferences", JSONPath: "/server/preferences", Handler: ServePreferences, TitleKey: "common.preferences", FooterLink: true},
		{Path: "/server/preferences/tokens", TestPath: "/server/preferences/tokens", Handler: ServeOwnerTokens, Hub: "/server/preferences", TitleKey: "tokens.title", DescriptionKey: "tokens.lead", Order: 2, Enabled: func() bool { return true }},
		{Path: "/server/preferences/sync", TestPath: "/server/preferences/sync", JSONPath: "/server/preferences/sync", Handler: ServePreferenceSync, Hub: "/server/preferences", TitleKey: "sync.title", DescriptionKey: "sync.lead", Order: 1, Enabled: func() bool { return true }},
		{Path: "/server/docs/swagger", TestPath: "/server/docs/swagger", JSONPath: "/server/swagger", Handler: ServeAPIDocs, Sitemap: true},
		{Path: "/server/docs/graphql", TestPath: "/server/docs/graphql", JSONPath: "/server/graphql", Handler: ServeGraphQLDocs, Sitemap: true},
	}
}

var pageAPIResolverState struct {
	sync.RWMutex
	resolve func(method, path string) (http.Handler, bool)
}

// SetPageAPIHandlerResolver supplies the mounted API handlers used by page JSON negotiation.
func SetPageAPIHandlerResolver(resolve func(method, path string) (http.Handler, bool)) {
	pageAPIResolverState.Lock()
	pageAPIResolverState.resolve = resolve
	pageAPIResolverState.Unlock()
}

// RegisteredPageRoutes returns the server-rendered page registry in mount
// order. Callers receive a copy so the canonical registry cannot be mutated.
func RegisteredPageRoutes() []PageRoute {
	registry := pageRouteRegistry()
	pages := make([]PageRoute, 0, len(registry))
	for _, page := range registry {
		if page.Enabled == nil || page.Enabled() {
			pages = append(pages, page)
		}
	}
	return pages
}

// RegisteredHubPages returns the enabled direct-child pages for one hub in
// their configured display order.
func RegisteredHubPages(hub, language string) []PageLink {
	pages := make([]PageLink, 0)
	for _, page := range RegisteredPageRoutes() {
		if page.Hub != hub {
			continue
		}
		pages = append(pages, PageLink{Path: page.Path, TitleKey: page.TitleKey, DescriptionKey: page.DescriptionKey, Order: page.Order})
	}
	return localizedPageLinks(pages, language)
}

// RegisteredFooterHubLinks returns the registered help and preferences hubs
// with their localized labels for the shared footer.
func RegisteredFooterHubLinks(language string) map[string]PageLink {
	links := make(map[string]PageLink)
	for _, page := range RegisteredPageRoutes() {
		if page.FooterLink {
			links[page.Path] = PageLink{Path: page.Path, Title: i18n.T(language, page.TitleKey)}
		}
	}
	return links
}

// RegisterPageRoutes mounts every server-rendered page from the canonical
// registry.
func RegisterPageRoutes(router chi.Router) {
	for _, page := range pageRouteRegistry() {
		if page.Enabled != nil && !page.Enabled() {
			continue
		}
		htmlHandler := http.Handler(ContextHandler(page.Handler))
		if page.Class != "" && page.Class != "standard" {
			htmlHandler = RequestTimeoutMiddleware(page.Class)(htmlHandler)
		}
		handler := pageContentNegotiation(page, htmlHandler)
		router.Method(http.MethodGet, page.Path, handler)
		router.Method(http.MethodHead, page.Path, HeadOnlyHandler(handler))
	}
}

// HeadOnlyHandler keeps GET response metadata while suppressing its body and cookies.
func HeadOnlyHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		response := &headOnlyResponseWriter{ResponseWriter: writer}
		next.ServeHTTP(response, request)
		response.Header().Del("Set-Cookie")
		if response.bytesWritten > 0 && response.Header().Get("Content-Length") == "" {
			response.Header().Set("Content-Length", strconv.FormatInt(response.bytesWritten, 10))
		}
		if response.status == 0 {
			response.status = http.StatusOK
		}
		writer.WriteHeader(response.status)
	})
}

type headOnlyResponseWriter struct {
	http.ResponseWriter
	status       int
	bytesWritten int64
	written      bool
}

func (writer *headOnlyResponseWriter) WriteHeader(status int) {
	if !writer.written {
		writer.status = status
		writer.written = true
	}
}

func (writer *headOnlyResponseWriter) Write(body []byte) (int, error) {
	if !writer.written {
		writer.status = http.StatusOK
		writer.written = true
	}
	writer.bytesWritten += int64(len(body))
	return len(body), nil
}

func pageContentNegotiation(page PageRoute, htmlHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		addPageVary(writer.Header(), "Accept")
		accept := request.Header.Get("Accept")
		wantsJSON := acceptsMediaType(accept, "application/json")
		if !wantsJSON && commonhttputil.IsOurCLIClient(request) && !hasExplicitPageFormat(accept) {
			wantsJSON = true
		}
		if !wantsJSON {
			htmlHandler.ServeHTTP(writer, request)
			return
		}
		if page.Path == "/server/preferences/tokens" {
			body, _ := json.MarshalIndent(map[string]any{"ok": false, "error": "NOT_ACCEPTABLE", "message": "This page has no JSON representation", "details": map[string]any{}}, "", "  ")
			writer.Header().Set("Content-Type", "application/json; charset=utf-8")
			writer.WriteHeader(http.StatusNotAcceptable)
			_, _ = writer.Write(append(body, '\n'))
			return
		}
		if page.JSONPath == "" {
			htmlHandler.ServeHTTP(writer, request)
			return
		}
		apiPath := APIBasePath() + expandPageJSONPath(page.JSONPath, request)
		contractPath := "/api/{api_version}" + page.JSONPath
		pageAPIResolverState.RLock()
		resolver := pageAPIResolverState.resolve
		pageAPIResolverState.RUnlock()
		var apiHandler http.Handler
		var found bool
		if resolver != nil {
			apiHandler, found = resolver(http.MethodGet, contractPath)
		}
		if !found || apiHandler == nil {
			body, _ := json.MarshalIndent(map[string]any{"ok": false, "error": "INTERNAL_ERROR", "message": "The requested representation is unavailable", "details": map[string]any{}}, "", "  ")
			writer.Header().Set("Content-Type", "application/json; charset=utf-8")
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = writer.Write(append(body, '\n'))
			return
		}
		jsonRequest := request.Clone(request.Context())
		urlCopy := *request.URL
		urlCopy.Path = apiPath
		urlCopy.RawPath = ""
		jsonRequest.URL = &urlCopy
		apiHandler.ServeHTTP(writer, jsonRequest)
	})
}

func hasExplicitPageFormat(header string) bool {
	return mentionsMediaType(header, "application/json") || mentionsMediaType(header, "text/html") || mentionsMediaType(header, "text/plain")
}

func mentionsMediaType(header, mediaType string) bool {
	for _, part := range strings.Split(header, ",") {
		candidate, _, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err == nil && strings.EqualFold(candidate, mediaType) {
			return true
		}
	}
	return false
}

func acceptsMediaType(header, mediaType string) bool {
	for _, part := range strings.Split(header, ",") {
		candidate, parameters, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || !strings.EqualFold(candidate, mediaType) {
			continue
		}
		if rawQuality, exists := parameters["q"]; exists {
			quality, err := strconv.ParseFloat(rawQuality, 64)
			if err != nil || quality <= 0 {
				continue
			}
		}
		return true
	}
	return false
}

func addPageVary(header http.Header, value string) {
	for _, existing := range header.Values("Vary") {
		for _, candidate := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(candidate), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

func expandPageJSONPath(pattern string, request *http.Request) string {
	for _, name := range []string{"id", "category"} {
		placeholder := "{" + name + "}"
		if strings.Contains(pattern, placeholder) {
			pattern = strings.ReplaceAll(pattern, placeholder, url.PathEscape(chi.URLParam(request, name)))
		}
	}
	return pattern
}

func matchPagePath(pattern, path string) bool {
	patternParts, pathParts := strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(strings.Trim(path, "/"), "/")
	if len(patternParts) != len(pathParts) {
		return false
	}
	for index, part := range patternParts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			if pathParts[index] == "" {
				return false
			}
			continue
		}
		if part != pathParts[index] {
			return false
		}
	}
	return true
}

// IsCacheSafePageRequest reports whether a server-rendered GET page is
// explicitly reviewed as independent of secrets and eligible for cache reads.
func IsCacheSafePageRequest(method, path string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	for _, page := range RegisteredPageRoutes() {
		if page.CacheSafe && matchPagePath(page.Path, path) {
			return true
		}
	}
	return false
}
