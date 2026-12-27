package server

import (
	"encoding/json"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// TrackingSettings describes an optional analytics provider. Tracking runs
// only after analytics consent and is never enabled on overlay hosts.
type TrackingSettings struct {
	Type string
	ID   string
	URL  string
}

var trackingState struct {
	sync.RWMutex
	settings TrackingSettings
}

// SetTrackingSettings installs the validated analytics provider settings.
func SetTrackingSettings(settings TrackingSettings) {
	settings.Type = strings.ToLower(strings.TrimSpace(settings.Type))
	if settings.Type == "none" {
		settings.Type = ""
	}
	settings.ID = strings.TrimSpace(settings.ID)
	settings.URL = strings.TrimRight(strings.TrimSpace(settings.URL), "/")
	trackingState.Lock()
	trackingState.settings = settings
	trackingState.Unlock()
}

// CurrentTrackingSettings returns the active analytics provider settings.
func CurrentTrackingSettings() TrackingSettings {
	trackingState.RLock()
	defer trackingState.RUnlock()
	return trackingState.settings
}

type tracker struct {
	tags string
	body string
}

func jsString(value string) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func trackingProviderName(provider string) string {
	switch provider {
	case "google":
		return "Google Analytics"
	case "matomo":
		return "Matomo"
	case "piwik":
		return "Piwik"
	case "owa":
		return "Open Web Analytics"
	case "fathom":
		return "Fathom Analytics"
	case "plausible":
		return "Plausible Analytics"
	case "umami":
		return "Umami"
	case "simple":
		return "Simple Analytics"
	case "cloudflare":
		return "Cloudflare Web Analytics"
	default:
		return ""
	}
}

func trackerFor(settings TrackingSettings) (tracker, bool) {
	id := html.EscapeString(settings.ID)
	base := strings.TrimRight(settings.URL, "/")
	switch settings.Type {
	case "google":
		if strings.HasPrefix(settings.ID, "G-") {
			return tracker{
				tags: `<script async src="https://www.googletagmanager.com/gtag/js?id=` + url.QueryEscape(settings.ID) + `"></script>`,
				body: "window.dataLayer=window.dataLayer||[];function gtag(){dataLayer.push(arguments);}" +
					"gtag('js',new Date());gtag('config'," + jsString(settings.ID) + ");",
			}, true
		}
		return tracker{
			tags: `<script async src="https://www.google-analytics.com/analytics.js"></script>`,
			body: "window.ga=window.ga||function(){(ga.q=ga.q||[]).push(arguments)};ga.l=+new Date;" +
				"ga('create'," + jsString(settings.ID) + ",'auto');ga('send','pageview');",
		}, true
	case "matomo", "piwik":
		return tracker{body: "var _paq=window._paq=window._paq||[];_paq.push(['trackPageView']);" +
			"_paq.push(['enableLinkTracking']);_paq.push(['setTrackerUrl'," + jsString(base+"/matomo.php") + "]);" +
			"_paq.push(['setSiteId'," + jsString(settings.ID) + "]);var g=document.createElement('script');" +
			"g.async=true;g.src=" + jsString(base+"/matomo.js") + ";document.head.appendChild(g);"}, true
	case "owa":
		return tracker{body: "var owa_baseUrl=" + jsString(base+"/") + ";var owa_cmds=window.owa_cmds=window.owa_cmds||[];" +
			"owa_cmds.push(['setSiteId'," + jsString(settings.ID) + "]);owa_cmds.push(['trackPageView']);owa_cmds.push(['trackClicks']);" +
			"var o=document.createElement('script');o.async=true;" +
			"o.src=owa_baseUrl+'modules/base/js/owa.tracker-combined-min.js';document.head.appendChild(o);"}, true
	case "fathom":
		source := "https://cdn.usefathom.com/script.js"
		if base != "" {
			source = base + "/tracker.js"
		}
		return tracker{tags: `<script src="` + html.EscapeString(source) + `" data-site="` + id + `" defer></script>`}, true
	case "plausible":
		source := "https://plausible.io/js/script.js"
		if base != "" {
			source = base + "/js/script.js"
		}
		return tracker{tags: `<script defer data-domain="` + id + `" src="` + html.EscapeString(source) + `"></script>`}, true
	case "umami":
		return tracker{tags: `<script defer src="` + html.EscapeString(base) + `/script.js" data-website-id="` + id + `"></script>`}, true
	case "simple":
		return tracker{tags: `<script async defer src="https://scripts.simpleanalyticscdn.com/latest.js"></script>`}, true
	case "cloudflare":
		return tracker{tags: `<script defer src="https://static.cloudflareinsights.com/beacon.min.js" data-cf-beacon='{"token": "` + id + `"}'></script>`}, true
	case "", "none":
		return tracker{}, false
	default:
		return tracker{}, false
	}
}

// TrackingScript returns safe external script tags for the configured provider.
func TrackingScript(request *http.Request) template.HTML {
	current, ok := trackerFor(CurrentTrackingSettings())
	if !ok {
		return ""
	}
	markup := current.tags
	if current.body != "" {
		markup += `<script async src="` + html.EscapeString(PathURL(request, "/server/tracking.js")) + `"></script>`
	}
	return template.HTML(markup)
}

// TrackingNoscript returns Simple Analytics' optional consent-gated pixel.
func TrackingNoscript() template.HTML {
	if CurrentTrackingSettings().Type != "simple" {
		return ""
	}
	return template.HTML(`<noscript><img src="https://queue.simpleanalyticscdn.com/noscript.gif" alt="" referrerpolicy="no-referrer-when-downgrade" /></noscript>`)
}

// ServeTrackingJavaScript serves provider initialization only after consent.
func ServeTrackingJavaScript(w http.ResponseWriter, request *http.Request) {
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	addPageVary(w.Header(), "Cookie")
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	privacy, _ := currentPrivacySettings()
	if isOverlayHost(request.Host) || !privacy.AnalyticsEnabled || !consentForRequest(request).Analytics {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	current, ok := trackerFor(CurrentTrackingSettings())
	if !ok || current.body == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(current.body))
}

// TrackingCSPSources reports only the configured provider's script and request
// hosts, and only while analytics consent is active on a clearnet request.
func TrackingCSPSources(request *http.Request) (string, string) {
	if request == nil || isOverlayHost(request.Host) {
		return "", ""
	}
	privacy, _ := currentPrivacySettings()
	if !privacy.AnalyticsEnabled || !consentForRequest(request).Analytics {
		return "", ""
	}
	settings := CurrentTrackingSettings()
	hosts := func(raw string) string {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
			return ""
		}
		return "https://" + parsed.Host
	}
	switch settings.Type {
	case "google":
		if strings.HasPrefix(settings.ID, "G-") {
			return "https://www.googletagmanager.com", "https://www.google-analytics.com"
		}
		return "https://www.google-analytics.com", "https://www.google-analytics.com"
	case "matomo", "piwik", "owa", "umami":
		origin := hosts(settings.URL)
		return origin, origin
	case "fathom":
		if settings.URL != "" {
			origin := hosts(settings.URL)
			return origin, origin
		}
		return "https://cdn.usefathom.com", "https://api.usefathom.com"
	case "plausible":
		if settings.URL != "" {
			origin := hosts(settings.URL)
			return origin, origin
		}
		return "https://plausible.io", "https://plausible.io"
	case "simple":
		return "https://scripts.simpleanalyticscdn.com", "https://queue.simpleanalyticscdn.com"
	case "cloudflare":
		return "https://static.cloudflareinsights.com", "https://cloudflareinsights.com"
	default:
		return "", ""
	}
}

// TrackingEnabled reports whether a provider is configured.
func TrackingEnabled() bool {
	_, ok := trackerFor(CurrentTrackingSettings())
	return ok
}
