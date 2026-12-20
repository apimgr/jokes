package server

import (
	"encoding/json"
	"html/template"
	"net/http"
	"path/filepath"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/config"
)

type verificationMeta struct {
	Name     string
	Property string
	Content  string
}

var seoState = struct {
	sync.RWMutex
	seo   config.SEOConfig
	brand config.BrandingConfig
}{seo: config.SEOConfig{OpenGraph: config.OpenGraphSEOConfig{Type: "website", SiteName: "Jokes API"}, Twitter: config.TwitterSEOConfig{Card: "summary_large_image"}}, brand: config.BrandingConfig{Title: "Jokes API", Tagline: "Curated jokes for web, API, and CLI.", Description: "A public catalog of curated jokes with a server-rendered web interface, REST API, GraphQL endpoint, and command-line client."}}

var brandingAssetDir string

// SetBrandingAssetDir configures the private local asset directory used by branding.
func SetBrandingAssetDir(directory string) {
	seoState.Lock()
	defer seoState.Unlock()
	brandingAssetDir = filepath.Clean(strings.TrimSpace(directory))
}

// SetSEOConfig installs validated site metadata used by server-rendered pages.
func SetSEOConfig(seo config.SEOConfig, brand config.BrandingConfig) {
	seoState.Lock()
	defer seoState.Unlock()
	seoState.seo = seo
	seoState.brand = brand
	if seoState.brand.Title == "" {
		seoState.brand.Title = "Jokes API"
	}
	if seoState.brand.Tagline == "" {
		seoState.brand.Tagline = "Curated jokes for web, API, and CLI."
	}
	if seoState.brand.Description == "" {
		seoState.brand.Description = "A public catalog of curated jokes with a server-rendered web interface, REST API, GraphQL endpoint, and command-line client."
	}
	if seoState.seo.OpenGraph.Type == "" {
		seoState.seo.OpenGraph.Type = "website"
	}
	if seoState.seo.OpenGraph.SiteName == "" {
		seoState.seo.OpenGraph.SiteName = seoState.brand.Title
	}
	if seoState.seo.Twitter.Card == "" {
		seoState.seo.Twitter.Card = "summary_large_image"
	}
}

func snapshotSEOConfig() (config.SEOConfig, config.BrandingConfig) {
	seoState.RLock()
	defer seoState.RUnlock()
	return seoState.seo, seoState.brand
}

// SEOHeadersMiddleware marks private and machine endpoints as non-indexable.
func SEOHeadersMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			seo, _ := snapshotSEOConfig()
			if seo.NoIndex || !isPublicHTMLPath(request.URL.Path) {
				w.Header().Set("X-Robots-Tag", "noindex, nofollow")
			}
			next.ServeHTTP(w, request)
		})
	}
}

func isPublicHTMLPath(path string) bool {
	if path == "/api" || strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/.well-known/") || path == "/robots.txt" || path == "/sitemap.xml" || strings.HasPrefix(path, "/sitemap-") || path == "/feed.xml" || path == "/rss.xml" || path == "/favicon.ico" || path == "/manifest.json" || path == "/sw.js" || strings.HasPrefix(path, "/locales/") || strings.HasPrefix(path, "/static/") || path == "/server/healthz" {
		return false
	}
	for _, prefix := range []string{"/server/contact", "/server/preferences", "/server/security/report", "/server/maintenance"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return false
		}
	}
	return true
}

func pageSEO(title, description, canonical, page string) PageSEOData {
	seo, brand := snapshotSEOConfig()
	routePath := canonicalURLPath(canonical)
	separator := seo.TitleSeparator
	if separator == "" {
		separator = " - "
	}
	robots := "index,follow"
	if seo.NoIndex || !isPublicHTMLPath(routePath) || page == "contact" || page == "security-report-status" || page == "preferences" || page == "preferences-sync" || page == "tokens" || page == "maintenance" || page == "not-found" || page == "internal-error" {
		robots = "noindex,nofollow"
	}
	if seo.Canonical != "" {
		canonical = strings.TrimRight(seo.Canonical, "/") + "/" + strings.TrimLeft(canonicalURLPath(canonical), "/")
	}
	if len(seo.Keywords) == 0 {
		seo.Keywords = nil
	}
	verification := make([]verificationMeta, 0, 6+len(seo.Verification.Custom))
	for _, item := range []verificationMeta{
		{Name: "google-site-verification", Content: seo.Verification.Google},
		{Name: "msvalidate.01", Content: seo.Verification.Bing},
		{Name: "yandex-verification", Content: seo.Verification.Yandex},
		{Name: "baidu-site-verification", Content: seo.Verification.Baidu},
		{Name: "p:domain_verify", Content: seo.Verification.Pinterest},
		{Property: "fb:domain_verification", Content: seo.Verification.Facebook},
	} {
		if item.Content != "" {
			verification = append(verification, item)
		}
	}
	for key, content := range seo.Verification.Custom {
		item := verificationMeta{Content: content}
		if strings.HasPrefix(key, "property:") {
			item.Property = strings.TrimPrefix(key, "property:")
		} else {
			item.Name = strings.TrimPrefix(key, "name:")
		}
		verification = append(verification, item)
	}
	if seo.OpenGraph.Enabled != nil && !*seo.OpenGraph.Enabled {
		seo.OpenGraph.Type = ""
	}
	if seo.Twitter.Enabled != nil && !*seo.Twitter.Enabled {
		seo.Twitter.Card = ""
	}
	if brand.Title == "" {
		brand.Title = "Jokes API"
	}
	if brand.Description == "" {
		brand.Description = description
	}
	jsonLD, _ := json.Marshal(map[string]string{"@context": "https://schema.org", "@type": "WebSite", "name": brand.Title, "description": description, "url": canonical})
	return PageSEOData{
		SiteTitle: brand.Title, Tagline: brand.Tagline, LogoURL: resolveBrandingImage(brand.Logo), TitleSeparator: separator,
		MetaDescription: description, Keywords: strings.Join(seo.Keywords, ", "), Author: seo.Author,
		OGImage: resolveBrandingImage(seo.OGImage), OGType: seo.OpenGraph.Type, OGSiteName: seo.OpenGraph.SiteName,
		OGEnabled:   seo.OpenGraph.Enabled == nil || *seo.OpenGraph.Enabled,
		TwitterCard: seo.Twitter.Card, TwitterCreator: seo.Twitter.Creator, TwitterHandle: seo.TwitterHandle,
		TwitterEnabled:  seo.Twitter.Enabled == nil || *seo.Twitter.Enabled,
		RobotsDirective: robots, Verification: verification, MetaTags: seo.MetaTags,
		JSONLD: template.JS(jsonLD), CanonicalURL: canonical, NoIndex: seo.NoIndex,
	}
}

func resolveBrandingImage(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.HasPrefix(value, "https://") {
		return value
	}
	if strings.HasPrefix(value, "data:") {
		comma := strings.IndexByte(value, ',')
		if comma < 0 || len(value) > 256*1024 {
			return ""
		}
		mediaType := strings.TrimSuffix(strings.SplitN(value[5:comma], ";", 2)[0], ";base64")
		switch mediaType {
		case "image/png", "image/jpeg", "image/webp", "image/x-icon", "image/svg+xml":
			return value
		default:
			return ""
		}
	}
	seoState.RLock()
	directory := brandingAssetDir
	seoState.RUnlock()
	if filepath.Base(value) != value || !allowedBrandAsset(value) || directory == "" || directory == "." {
		return ""
	}
	return "/branding/assets/" + value
}

func allowedBrandAsset(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".svg", ".png", ".ico", ".webp", ".jpg", ".jpeg":
		return true
	default:
		return false
	}
}

type PageSEOData struct {
	SiteTitle       string
	Tagline         string
	LogoURL         string
	TitleSeparator  string
	MetaDescription string
	Keywords        string
	Author          string
	OGImage         string
	OGType          string
	OGSiteName      string
	OGEnabled       bool
	TwitterCard     string
	TwitterCreator  string
	TwitterHandle   string
	TwitterEnabled  bool
	RobotsDirective string
	Verification    []verificationMeta
	MetaTags        map[string]string
	JSONLD          template.JS
	CanonicalURL    string
	NoIndex         bool
}

func canonicalURLPath(value string) string {
	request, err := http.NewRequest(http.MethodGet, value, nil)
	if err != nil || request.URL == nil {
		return "/"
	}
	return request.URL.Path
}
