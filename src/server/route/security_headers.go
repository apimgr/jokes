package route

import (
	"bufio"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	appmode "github.com/apimgr/jokes/src/mode"
	"github.com/apimgr/jokes/src/server"
)

// SecurityHeaderSettings is the effective, reloadable browser security policy.
type SecurityHeaderSettings struct {
	HSTSEnabled, HSTSIncludeSubdomains, HSTSPreload                    bool
	HSTSMaxAge                                                         int64
	COOP, COEP, CORP, CrossDomainPolicies, DNSPrefetchControl          string
	OriginAgentCluster                                                 bool
	CSPEnabled, CSPReportsEnabled                                      bool
	HonorSecGPC, HonorDNT, SecFetchValidation, ServerTimingInDebugOnly bool
	CSPMode                                                            string
	CSPDirectives                                                      map[string]CSPDirectiveSetting
	ReportRateLimitPerMinute, ReportRateLimitIPBurst                   int
	CSPReportsSampleRate                                               float64
	NEL                                                                NELHeaderSettings
}

// CSPDirectiveSetting supplies an optional complete directive replacement and
// additional source expressions for the project's baseline policy.
type CSPDirectiveSetting struct{ Override, Extra string }

// NELHeaderSettings describes the Network Error Logging policy.
type NELHeaderSettings struct {
	Enabled, IncludeSubdomains bool
	MaxAge                     int64
	SampleRate                 float64
}

var securityHeadersState = struct {
	sync.RWMutex
	settings SecurityHeaderSettings
}{settings: SecurityHeaderSettings{
	HSTSEnabled: true, HSTSIncludeSubdomains: true, HSTSPreload: true, HSTSMaxAge: 63072000,
	COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin", CrossDomainPolicies: "none", OriginAgentCluster: true,
	CSPEnabled: true, CSPReportsEnabled: true,
	CSPReportsSampleRate:     1,
	ReportRateLimitPerMinute: 60, ReportRateLimitIPBurst: 10,
	CSPDirectives: map[string]CSPDirectiveSetting{},
	NEL:           NELHeaderSettings{Enabled: true, IncludeSubdomains: true, MaxAge: 2592000, SampleRate: 1},
}}

// SetSecurityHeaderSettings replaces the effective policy after startup or reload.
func SetSecurityHeaderSettings(settings SecurityHeaderSettings) {
	securityHeadersState.Lock()
	settings.CSPDirectives = cloneCSPDirectives(settings.CSPDirectives)
	securityHeadersState.settings = settings
	securityHeadersState.Unlock()
}

func cloneCSPDirectives(source map[string]CSPDirectiveSetting) map[string]CSPDirectiveSetting {
	copyOf := make(map[string]CSPDirectiveSetting, len(source))
	for key, value := range source {
		copyOf[key] = value
	}
	return copyOf
}

func currentSecurityHeaderSettings() SecurityHeaderSettings {
	securityHeadersState.RLock()
	settings := securityHeadersState.settings
	settings.CSPDirectives = cloneCSPDirectives(settings.CSPDirectives)
	securityHeadersState.RUnlock()
	return settings
}

// SecurityHeadersMiddleware applies the project-wide security policy before
// routing, so successful and error responses receive the same headers.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		settings := currentSecurityHeaderSettings()
		applySecurityHeaders(writer.Header(), request, settings)
		responseWriter := writer
		if settings.ServerTimingInDebugOnly && !appmode.IsAppModeProd() && appmode.IsDebugEnabled() {
			request = request.WithContext(commonhttputil.WithServerTiming(request.Context()))
			responseWriter = &serverTimingResponseWriter{ResponseWriter: writer, request: request, started: time.Now()}
		}
		signal := ""
		if settings.HonorSecGPC && strings.TrimSpace(request.Header.Get("Sec-GPC")) == "1" {
			signal = "gpc"
		}
		if signal == "" && settings.HonorDNT && strings.TrimSpace(request.Header.Get("DNT")) == "1" {
			signal = "dnt"
		}
		if signal != "" {
			request = server.WithPrivacySignal(request, signal)
			clientIP := ""
			if address := server.ResolveClientIP(request); address != nil {
				clientIP = address.String()
			}
			if err := server.RecordPrivacySignal(request.Context(), signal, clientIP); err != nil {
				log.Printf("WARN compliance privacy signal audit write failed")
			}
		}
		if settings.SecFetchValidation && !validateSecFetchRequest(responseWriter, request, settings) {
			return
		}
		next.ServeHTTP(responseWriter, request)
	})
}

type serverTimingResponseWriter struct {
	http.ResponseWriter
	request     *http.Request
	started     time.Time
	wroteHeader bool
}

func (writer *serverTimingResponseWriter) addTiming() {
	if writer.wroteHeader {
		return
	}
	writer.wroteHeader = true
	parts := commonhttputil.ServerTiming(writer.request.Context())
	parts = append(parts, fmt.Sprintf("total;dur=%.1f", float64(time.Since(writer.started).Microseconds())/1000))
	writer.Header().Set("Server-Timing", strings.Join(parts, ", "))
}
func (writer *serverTimingResponseWriter) WriteHeader(status int) {
	writer.addTiming()
	writer.ResponseWriter.WriteHeader(status)
}
func (writer *serverTimingResponseWriter) Write(body []byte) (int, error) {
	writer.addTiming()
	return writer.ResponseWriter.Write(body)
}
func (writer *serverTimingResponseWriter) Flush() {
	writer.addTiming()
	_ = http.NewResponseController(writer.ResponseWriter).Flush()
}
func (writer *serverTimingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	writer.addTiming()
	return http.NewResponseController(writer.ResponseWriter).Hijack()
}
func (writer *serverTimingResponseWriter) Push(target string, options *http.PushOptions) error {
	writer.addTiming()
	pusher, ok := writer.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}
func (writer *serverTimingResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

func validateSecFetchRequest(writer http.ResponseWriter, request *http.Request, settings SecurityHeaderSettings) bool {
	requestPath := request.URL.Path
	if strings.HasPrefix(requestPath, "/api/") || requestPath == "/mcp" || requestPath == "/api/mcp" || isRegisteredAPIPath(requestPath) {
		return true
	}
	stateChanging := request.Method == http.MethodPost || request.Method == http.MethodPut || request.Method == http.MethodPatch || request.Method == http.MethodDelete
	if stateChanging {
		bearer := strings.Fields(request.Header.Get("Authorization"))
		hasBearer := len(bearer) == 2 && strings.EqualFold(bearer[0], "Bearer")
		if strings.EqualFold(strings.TrimSpace(request.Header.Get("Sec-Fetch-Site")), "cross-site") && !hasBearer && !server.IsCSRFPathExempt(requestPath) {
			writeJSON(writer, http.StatusForbidden, map[string]any{"ok": false, "error": "REQUEST_REJECTED", "message": "Cross-site request rejected", "details": map[string]any{}})
			return false
		}
	}
	if strings.EqualFold(strings.TrimSpace(request.Header.Get("Sec-Fetch-Dest")), "iframe") && isDocumentOrMediaEndpoint(requestPath) && !frameAncestorAllowsRequest(request, settings) {
		writeJSON(writer, http.StatusForbidden, map[string]any{"ok": false, "error": "REQUEST_REJECTED", "message": "Embedded request rejected", "details": map[string]any{}})
		return false
	}
	if stateChanging && strings.TrimSpace(request.Header.Get("Sec-Fetch-User")) == "?0" {
		authorization := strings.Fields(request.Header.Get("Authorization"))
		if len(authorization) == 2 && strings.EqualFold(authorization[0], "Bearer") && server.ValidateOperatorToken(authorization[1]) && (strings.HasPrefix(requestPath, "/debug/") || strings.HasPrefix(requestPath, "/server/preferences/tokens")) {
			writeJSON(writer, http.StatusForbidden, map[string]any{"ok": false, "error": "REQUEST_REJECTED", "message": "User navigation required", "details": map[string]any{}})
			return false
		}
	}
	return true
}

func isDocumentOrMediaEndpoint(requestPath string) bool {
	for _, page := range server.RegisteredPageRoutes() {
		if page.Path == requestPath {
			return true
		}
	}
	if requestPath == "/" || strings.HasPrefix(requestPath, "/static/") || strings.HasPrefix(requestPath, "/branding/assets/") || strings.HasPrefix(requestPath, "/.well-known/") {
		return true
	}
	switch strings.ToLower(path.Ext(requestPath)) {
	case ".html", ".htm", ".pdf", ".svg", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".mp4", ".webm", ".mp3", ".ogg", ".wav":
		return true
	default:
		return false
	}
}

func frameAncestorAllowsRequest(request *http.Request, settings SecurityHeaderSettings) bool {
	setting := settings.CSPDirectives["frame_ancestors"]
	sources := setting.Override
	if sources == "" {
		sources = appendCSP("'self'", setting.Extra)
	}
	sources = appendCSP(sources, strings.Join(domainCSPSources(), " "))
	parent := request.Header.Get("Origin")
	if parent == "" {
		if referer, err := url.Parse(request.Referer()); err == nil {
			parent = referer.Scheme + "://" + referer.Host
		}
	}
	if parent == "" {
		return false
	}
	parentURL, err := url.Parse(parent)
	if err != nil || parentURL.Host == "" {
		return false
	}
	selfURL, err := url.Parse(server.BuildURL(request, "/"))
	if err != nil {
		return false
	}
	for _, source := range strings.Fields(sanitizeCSPValue(sources)) {
		if source == "*" {
			return true
		}
		if source == "'self'" && strings.EqualFold(parentURL.Scheme, selfURL.Scheme) && strings.EqualFold(parentURL.Host, selfURL.Host) {
			return true
		}
		if source == "https:" && parentURL.Scheme == "https" || source == "http:" && parentURL.Scheme == "http" {
			return true
		}
		parsed, parseErr := url.Parse(source)
		if parseErr != nil || parsed.Hostname() == "" {
			continue
		}
		host := strings.TrimPrefix(parsed.Hostname(), "*.")
		parentHost := strings.ToLower(parentURL.Hostname())
		matchesHost := strings.EqualFold(parentHost, host) || strings.HasPrefix(parsed.Hostname(), "*.") && strings.HasSuffix(parentHost, "."+strings.ToLower(host))
		matchesScheme := parsed.Scheme == "" || strings.EqualFold(parsed.Scheme, parentURL.Scheme)
		if matchesHost && matchesScheme {
			return true
		}
	}
	return false
}

func applySecurityHeaders(header http.Header, request *http.Request, settings SecurityHeaderSettings) {
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("X-Frame-Options", "SAMEORIGIN")
	header.Set("X-XSS-Protection", "1; mode=block")
	header.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	header.Set("X-Permitted-Cross-Domain-Policies", safeHeaderValue(settings.CrossDomainPolicies, "none"))
	if settings.OriginAgentCluster {
		header.Set("Origin-Agent-Cluster", "?1")
	}
	header.Set("Cross-Origin-Opener-Policy", safeHeaderValue(settings.COOP, "unsafe-none"))
	header.Set("Cross-Origin-Embedder-Policy", safeHeaderValue(settings.COEP, "unsafe-none"))
	header.Set("Cross-Origin-Resource-Policy", safeHeaderValue(settings.CORP, "cross-origin"))
	header.Set("Permissions-Policy", "accelerometer=(), camera=(), display-capture=(), geolocation=(), gyroscope=(), hid=(), idle-detection=(), magnetometer=(), microphone=(), midi=(), screen-wake-lock=(), serial=(), usb=(), xr-spatial-tracking=(), autoplay=(self), encrypted-media=(self), fullscreen=(self), payment=(self), picture-in-picture=(self), publickey-credentials-get=(self), storage-access=(self)")
	if settings.DNSPrefetchControl == "off" || settings.DNSPrefetchControl == "on" {
		header.Set("X-DNS-Prefetch-Control", settings.DNSPrefetchControl)
	} else {
		header.Del("X-DNS-Prefetch-Control")
	}
	requestID := request.Header.Get("X-Request-ID")
	if requestID != "" {
		header.Set("X-Request-ID", requestID)
	}

	publicURL := server.BuildURL(request, "/")
	secure := request.TLS != nil || strings.HasPrefix(publicURL, "https://")
	overlay := server.OverlayRequestKind(request.Host) != ""
	if settings.HSTSEnabled && settings.HSTSMaxAge > 0 && secure && !overlay {
		value := fmt.Sprintf("max-age=%d", settings.HSTSMaxAge)
		if settings.HSTSIncludeSubdomains {
			value += "; includeSubDomains"
		}
		if settings.HSTSPreload {
			value += "; preload"
		}
		header.Set("Strict-Transport-Security", value)
	} else {
		header.Del("Strict-Transport-Security")
	}
	if settings.CSPEnabled {
		applyCSPHeader(header, request, settings, secure && !overlay)
	} else {
		header.Del("Content-Security-Policy")
		header.Del("Content-Security-Policy-Report-Only")
	}
	apiBase := server.APIBasePath()
	defaultURL := server.BuildURL(request, apiBase+"/server/reports/default")
	nelURL := server.BuildURL(request, apiBase+"/server/reports/nel")
	header.Set("Reporting-Endpoints", `default="`+defaultURL+`", nel="`+nelURL+`"`)
	header.Set("Report-To", `{"group":"default","max_age":10886400,"endpoints":[{"url":"`+defaultURL+`"}]}, {"group":"nel","max_age":10886400,"endpoints":[{"url":"`+nelURL+`"}]}`)
	if settings.NEL.Enabled {
		nel := fmt.Sprintf(`{"report_to":"nel","max_age":%d,"include_subdomains":%t,"success_fraction":0,"failure_fraction":%.3f}`, settings.NEL.MaxAge, settings.NEL.IncludeSubdomains, clampSampleRate(settings.NEL.SampleRate))
		header.Set("NEL", nel)
	} else {
		header.Del("NEL")
	}
}

func applyCSPHeader(header http.Header, request *http.Request, settings SecurityHeaderSettings, secure bool) {
	order := []struct{ name, base, key string }{
		{"default-src", "'self'", "default_src"}, {"script-src", "'self'", "script_src"},
		{"style-src", "'self' 'unsafe-inline'", "style_src"}, {"img-src", "'self' data: blob: https:", "img_src"},
		{"font-src", "'self' data: https:", "font_src"}, {"connect-src", "'self'", "connect_src"},
		{"media-src", "'self' blob:", "media_src"}, {"worker-src", "'self' blob:", "worker_src"},
		{"manifest-src", "'self'", "manifest_src"}, {"frame-src", "'self'", "frame_src"},
		{"frame-ancestors", "'self'", "frame_ancestors"}, {"base-uri", "'self'", "base_uri"},
		{"form-action", "'self'", "form_action"}, {"object-src", "'none'", "object_src"},
	}
	parts := make([]string, 0, len(order)+3)
	trackingScript, trackingConnect := server.TrackingCSPSources(request)
	if origin, err := url.Parse(server.BuildURL(request, "/")); err == nil && origin.Scheme != "" && origin.Host != "" {
		domainSources := append(domainCSPSources(), origin.Scheme+"://"+origin.Host)
		learnedCORSOrigins.RLock()
		for learned := range learnedCORSOrigins.values {
			domainSources = append(domainSources, learned)
		}
		learnedCORSOrigins.RUnlock()
		sort.Strings(domainSources)
		trackingConnect = appendCSP(trackingConnect, strings.Join(domainSources, " "))
		frameAncestors := settings.CSPDirectives["frame_ancestors"]
		frameAncestors.Extra = appendCSP(frameAncestors.Extra, strings.Join(domainSources, " "))
		settings.CSPDirectives["frame_ancestors"] = frameAncestors
		formAction := settings.CSPDirectives["form_action"]
		formAction.Extra = appendCSP(formAction.Extra, strings.Join(domainSources, " "))
		settings.CSPDirectives["form_action"] = formAction
	}
	captchaScript, captchaConnect, captchaFrame := contactCaptchaCSP(request.URL.Path, request.Host)
	for _, directive := range order {
		value := directive.base
		setting := settings.CSPDirectives[directive.key]
		if setting.Override != "" {
			value = sanitizeCSPValue(setting.Override)
		}
		if directive.key == "script_src" {
			value = appendCSP(value, trackingScript, captchaScript)
		}
		if directive.key == "connect_src" {
			value = appendCSP(value, trackingConnect, captchaConnect)
		}
		if directive.key == "frame_src" {
			value = appendCSP(value, captchaFrame)
		}
		value = appendCSP(value, setting.Extra)
		if value != "" {
			parts = append(parts, directive.name+" "+value)
		}
	}
	if secure {
		parts = append(parts, "upgrade-insecure-requests")
	}
	if settings.CSPReportsEnabled {
		parts = append(parts, "report-to default")
		parts = append(parts, "report-uri "+server.BuildURL(request, server.APIBasePath()+"/server/reports/csp"))
	}
	mode := settings.CSPMode
	if mode == "" {
		if os.Getenv("DEBUG") == "1" {
			mode = "report-only"
		} else {
			mode = "enforce"
		}
	}
	if mode == "report-only" {
		header.Del("Content-Security-Policy")
		header.Set("Content-Security-Policy-Report-Only", strings.Join(parts, "; "))
	} else {
		header.Del("Content-Security-Policy-Report-Only")
		header.Set("Content-Security-Policy", strings.Join(parts, "; "))
	}
}

func appendCSP(current string, values ...string) string {
	for _, value := range values {
		for _, token := range strings.Fields(sanitizeCSPValue(value)) {
			if token != "" && !hasCSPToken(current, token) {
				current = strings.TrimSpace(current + " " + token)
			}
		}
	}
	return current
}

func hasCSPToken(value, token string) bool {
	for _, existing := range strings.Fields(value) {
		if existing == token {
			return true
		}
	}
	return false
}

func sanitizeCSPValue(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == ';' || r == ',' {
			return -1
		}
		return r
	}, value)
}

func safeHeaderValue(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return fallback
	}
	return value
}

func domainCSPSources() []string {
	values := strings.FieldsFunc(os.Getenv("DOMAIN"), func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' })
	sources := make([]string, 0, len(values))
	for _, value := range values {
		parsed, err := url.Parse(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		host := parsed.Host
		if host == "" {
			host = parsed.Path
		}
		host = strings.Trim(strings.TrimSpace(host), "/")
		if host != "" && !strings.ContainsAny(host, "\r\n;'") {
			sources = append(sources, host)
		}
	}
	return sources
}
