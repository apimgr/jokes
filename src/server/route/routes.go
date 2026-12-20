package route

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/cache"
	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/ipblock"
	"github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/overlay"
	"github.com/apimgr/jokes/src/server"
	handlers "github.com/apimgr/jokes/src/server/handler"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/apimgr/jokes/src/token"
	"github.com/go-chi/chi/v5"
)

type rateWindow struct {
	started time.Time
	count   int
}

type rateLimitAddr string

func (address rateLimitAddr) Network() string { return "tcp" }
func (address rateLimitAddr) String() string  { return string(address) }

// RateLimitPolicy holds the independently configurable endpoint limits.
type RateLimitPolicy struct {
	ReadRequests      int
	ReadWindow        time.Duration
	WriteRequests     int
	WriteWindow       time.Duration
	HealthRequests    int
	HealthWindow      time.Duration
	StrictRequests    int
	StrictWindow      time.Duration
	AuthFailures      int
	AuthFailureWindow time.Duration
	GlobalBurst       int
	GlobalWindow      time.Duration
}

var rateLimitPolicyState = struct {
	sync.RWMutex
	policy RateLimitPolicy
	set    bool
}{policy: RateLimitPolicy{
	ReadRequests: 120, ReadWindow: time.Minute,
	WriteRequests: 10, WriteWindow: time.Minute,
	HealthRequests: 120, HealthWindow: time.Minute,
	StrictRequests: 10, StrictWindow: 15 * time.Minute,
	AuthFailures: 5, AuthFailureWindow: 15 * time.Minute,
	GlobalBurst: 240, GlobalWindow: time.Minute,
}}

var apiRateLimiter = struct {
	sync.Mutex
	clients map[string]rateWindow
}{clients: make(map[string]rateWindow)}

type rateLimitCounterHolder struct{ counter cache.Counter }

var (
	externalRateLimitCounter   atomic.Pointer[rateLimitCounterHolder]
	persistentRateLimitCounter atomic.Pointer[rateLimitCounterHolder]
	rateLimitCacheUnavailable  atomic.Bool
	rateLimitStoreUnavailable  atomic.Bool
	rateLimitCacheConfigError  atomic.Bool
	debugCacheLogging          atomic.Bool
	activeIPBlockManager       atomic.Pointer[ipblock.Manager]
)

// SetDebugCacheLogging enables privacy-preserving rate-limit cache diagnostics.
func SetDebugCacheLogging(enabled bool) { debugCacheLogging.Store(enabled) }

func logCacheOperation(operation, backend, _ string, hit bool, started time.Time, evictions int, err error) {
	if !debugCacheLogging.Load() {
		return
	}
	errorText := ""
	if err != nil {
		errorText = metrics.SanitizeLogMessage(err.Error())
	}
	log.Printf("DEBUG cache operation=%s backend=%s hit=%t evictions=%d duration_ms=%d error=%q", operation, backend, hit, evictions, time.Since(started).Milliseconds(), errorText)
}

// writeJSON writes an API response with a stable JSON content type.
func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

// SetIPBlockManager configures the persisted IP block and abuse-detection runtime.
func SetIPBlockManager(manager *ipblock.Manager) {
	activeIPBlockManager.Store(manager)
}

// IPBlockMiddleware rejects blocked clients while allowing configured trusted addresses.
func IPBlockMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			manager := activeIPBlockManager.Load()
			if manager == nil {
				next.ServeHTTP(w, request)
				return
			}
			resolvedIP := server.ResolveClientIP(request)
			clientIP := ""
			if resolvedIP != nil {
				clientIP = resolvedIP.String()
			}
			if manager.IsAllowlisted(clientIP) {
				next.ServeHTTP(w, request)
				return
			}
			block, blocked := manager.IsBlocked(clientIP)
			if !blocked {
				next.ServeHTTP(w, request)
				return
			}
			log.Printf("WARN security.ip_blocked client_ip=%s block_type=%s", clientIP, block.Type)
			writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "FORBIDDEN", "message": i18n.T(i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language")), "errors.forbidden")})
		})
	}
}

// RequestFloodMiddleware counts every non-allowlisted IP request, including requests
// that a later middleware rejects before the API rate limiter can run.
func RequestFloodMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			manager := activeIPBlockManager.Load()
			if manager == nil {
				next.ServeHTTP(w, request)
				return
			}
			resolvedIP := server.ResolveClientIP(request)
			ip := ""
			if resolvedIP != nil {
				ip = resolvedIP.String()
			}
			if isRateLimitAllowlisted(ip) {
				next.ServeHTTP(w, request)
				return
			}
			policy, _ := currentRateLimitPolicy()
			classLimit, _, class := classifyRateLimit(request.Method, request.URL.Path, policy)
			if class == "strict" {
				class = "write"
				classLimit = policy.WriteRequests
			}
			if _, err := manager.ObserveRequest(request.Context(), ip, class, classLimit, policy.GlobalBurst, time.Now().UTC()); err != nil {
				log.Printf("WARN security.request_flood_tracking_failed client_ip=%s", ip)
			}
			next.ServeHTTP(w, request)
		})
	}
}

// SetRateLimitCounter configures an external atomic rate-limit counter. A nil
// counter keeps requests on the local fallback counter.
func SetRateLimitCounter(counter cache.Counter) {
	if counter == nil {
		externalRateLimitCounter.Store(nil)
		rateLimitCacheUnavailable.Store(false)
		rateLimitCacheConfigError.Store(false)
		server.SetHealthCacheFallback(false)
		if !rateLimitStoreUnavailable.Load() {
			server.SetHealthCacheStatus("ok")
		}
		return
	}
	rateLimitCacheConfigError.Store(false)
	externalRateLimitCounter.Store(&rateLimitCounterHolder{counter: counter})
	server.SetHealthCacheFallback(false)
	server.SetHealthCacheStatus("ok")
}

// SetRateLimitCacheConfigurationError marks an invalid configured external backend.
func SetRateLimitCacheConfigurationError(invalid bool) {
	rateLimitCacheConfigError.Store(invalid)
	if invalid {
		server.SetHealthCacheStatus("error")
	} else if !rateLimitCacheUnavailable.Load() && !rateLimitStoreUnavailable.Load() {
		server.SetHealthCacheStatus("ok")
	}
}

// RateLimitCacheStatus reports whether rate-limit counters currently use a fallback backend.
func RateLimitCacheStatus() string {
	if rateLimitCacheConfigError.Load() {
		return "error"
	}
	return "ok"
}

// ProbeRateLimitCache verifies the local fallback and configured external cache
// without recording a client request.
func ProbeRateLimitCache(ctx context.Context) error {
	if err := probeLocalRateLimitCache(); err != nil {
		server.SetHealthCacheStatus("error")
		return err
	}
	if holder := externalRateLimitCounter.Load(); holder != nil {
		prober, ok := holder.counter.(interface{ Probe(context.Context) error })
		if !ok {
			if rateLimitCacheUnavailable.CompareAndSwap(false, true) {
				log.Printf("WARN rate-limit external cache unavailable; using in-process fallback")
			}
			server.SetHealthCacheFallback(true)
			server.SetHealthCacheStatus("ok")
			return nil
		}
		if err := prober.Probe(ctx); err != nil {
			if rateLimitCacheUnavailable.CompareAndSwap(false, true) {
				log.Printf("WARN rate-limit external cache unavailable; using in-process fallback")
			}
			server.SetHealthCacheFallback(true)
			server.SetHealthCacheStatus("ok")
			return nil
		}
		rateLimitCacheUnavailable.Store(false)
	}
	if rateLimitCacheStatus := RateLimitCacheStatus(); rateLimitCacheStatus == "degraded" {
		server.SetHealthCacheStatus("degraded")
	} else {
		server.SetHealthCacheStatus("ok")
	}
	return nil
}

func probeLocalRateLimitCache() error {
	const key = "\x00healthz:probe"
	now := time.Now()
	apiRateLimiter.Lock()
	previous, existed := apiRateLimiter.clients[key]
	apiRateLimiter.clients[key] = rateWindow{started: now, count: 1}
	probe, found := apiRateLimiter.clients[key]
	delete(apiRateLimiter.clients, key)
	if existed {
		apiRateLimiter.clients[key] = previous
	}
	apiRateLimiter.Unlock()
	if !found || !probe.started.Equal(now) || probe.count != 1 {
		return errors.New("in-process rate-limit cache health probe failed")
	}
	weighted, retry := observeRateLimitIncrement(key, time.Minute, now)
	weightedRateFallback.Lock()
	delete(weightedRateFallback.buckets, key)
	weightedRateFallback.Unlock()
	if weighted != 1 || retry <= 0 || retry > time.Minute {
		return errors.New("weighted in-process rate-limit fallback probe failed")
	}
	return nil
}

// SetPersistentRateLimitCounter configures server.db as the default counter
// backend when no external cache is active.
func SetPersistentRateLimitCounter(counter cache.Counter) {
	if counter == nil {
		persistentRateLimitCounter.Store(nil)
		rateLimitStoreUnavailable.Store(false)
		return
	}
	if rateLimitStoreUnavailable.Load() {
		if writer, ok := counter.(interface {
			FlushSnapshot(context.Context, []database.RateLimitBucket) error
		}); ok {
			rateLimitFallbackFlushMu.Lock()
			if err := persistWeightedRateFallback(context.Background(), writer); err != nil {
				log.Printf("WARN rate-limit fallback recovery flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
			}
			rateLimitFallbackFlushMu.Unlock()
		}
	}
	seedRateLimitFallback(context.Background(), counter)
	rateLimitStoreUnavailable.Store(false)
	persistentRateLimitCounter.Store(&rateLimitCounterHolder{counter: counter})
	if !rateLimitCacheUnavailable.Load() {
		server.SetHealthCacheStatus("ok")
	}
}

// SetRateLimitPolicy replaces endpoint limits. Non-positive values keep the
// corresponding AI.md defaults so a partial configuration cannot disable a limit.
func SetRateLimitPolicy(policy RateLimitPolicy) {
	rateLimitPolicyState.RLock()
	defaults := rateLimitPolicyState.policy
	rateLimitPolicyState.RUnlock()
	if policy.ReadRequests <= 0 {
		policy.ReadRequests = defaults.ReadRequests
	}
	if policy.ReadWindow <= 0 {
		policy.ReadWindow = defaults.ReadWindow
	}
	if policy.WriteRequests <= 0 {
		policy.WriteRequests = defaults.WriteRequests
	}
	if policy.WriteWindow <= 0 {
		policy.WriteWindow = defaults.WriteWindow
	}
	if policy.HealthRequests <= 0 {
		policy.HealthRequests = defaults.HealthRequests
	}
	if policy.HealthWindow <= 0 {
		policy.HealthWindow = defaults.HealthWindow
	}
	if policy.StrictRequests <= 0 {
		policy.StrictRequests = defaults.StrictRequests
	}
	if policy.StrictWindow <= 0 {
		policy.StrictWindow = defaults.StrictWindow
	}
	if policy.AuthFailures <= 0 {
		policy.AuthFailures = defaults.AuthFailures
	}
	if policy.AuthFailureWindow <= 0 {
		policy.AuthFailureWindow = defaults.AuthFailureWindow
	}
	if policy.GlobalBurst <= 0 {
		policy.GlobalBurst = defaults.GlobalBurst
	}
	if policy.GlobalWindow <= 0 {
		policy.GlobalWindow = defaults.GlobalWindow
	}
	rateLimitPolicyState.Lock()
	rateLimitPolicyState.policy = policy
	rateLimitPolicyState.set = true
	rateLimitPolicyState.Unlock()
}

var corsOrigins = struct {
	sync.RWMutex
	values []string
}{}

var rateLimitAllowlist = struct {
	sync.RWMutex
	prefixes []netip.Prefix
}{}

var (
	routeMetrics       atomic.Pointer[metrics.Metrics]
	maxRequestBodySize atomic.Int64
)

func SetMetrics(recorder *metrics.Metrics) { routeMetrics.Store(recorder) }

var contactCaptchaProviderState struct {
	sync.RWMutex
	provider string
}

// SetContactCaptchaProvider configures provider-specific sources for the contact page CSP.
func SetContactCaptchaProvider(provider string) {
	contactCaptchaProviderState.Lock()
	contactCaptchaProviderState.provider = strings.ToLower(strings.TrimSpace(provider))
	contactCaptchaProviderState.Unlock()
}

func contactCaptchaCSP(pathname, host string) (script, connect, frame string) {
	if pathname != "/server/contact" {
		return "", "", ""
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = strings.ToLower(parsedHost)
	}
	if strings.HasSuffix(host, ".onion") || strings.HasSuffix(host, ".i2p") {
		return "", "", ""
	}
	contactCaptchaProviderState.RLock()
	provider := contactCaptchaProviderState.provider
	contactCaptchaProviderState.RUnlock()
	switch provider {
	case "recaptcha":
		return "https://www.google.com/recaptcha/ https://www.gstatic.com/recaptcha/", "https://www.google.com/recaptcha/ https://www.gstatic.com/recaptcha/", "https://www.google.com/recaptcha/ https://recaptcha.google.com/recaptcha/"
	case "hcaptcha":
		return "https://js.hcaptcha.com https://hcaptcha.com https://*.hcaptcha.com", "https://hcaptcha.com https://*.hcaptcha.com", "https://hcaptcha.com https://*.hcaptcha.com"
	default:
		return "", "", ""
	}
}

// SetMaxRequestBodySize updates the shared HTTP request body cap without
// rebuilding the router.
func SetMaxRequestBodySize(size int64) {
	if size <= 0 {
		size = 10 * 1000 * 1000
	}
	maxRequestBodySize.Store(size)
}

func requestBodySizeLimit() int64 {
	if size := maxRequestBodySize.Load(); size > 0 {
		return size
	}
	return 10 * 1000 * 1000
}

// SetCORSAllowedOrigins replaces the configured browser-origin allow-list.
func SetCORSAllowedOrigins(origins []string) {
	cleaned := make([]string, 0, len(origins))
	for _, origin := range origins {
		origin = strings.TrimSpace(origin)
		if origin != "" && !strings.ContainsAny(origin, "\r\n") {
			cleaned = append(cleaned, origin)
		}
	}
	corsOrigins.Lock()
	corsOrigins.values = cleaned
	corsOrigins.Unlock()
}

// SetRateLimitAllowlist replaces the configured IP ranges that bypass request rate limiting.
func SetRateLimitAllowlist(entries []string) {
	prefixes := make([]netip.Prefix, 0, len(entries))
	for _, entry := range entries {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry))
		if err != nil {
			if address, addressErr := netip.ParseAddr(strings.TrimSpace(entry)); addressErr == nil {
				bits := 128
				if address.Is4() {
					bits = 32
				}
				prefix = netip.PrefixFrom(address, bits)
			} else {
				continue
			}
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	rateLimitAllowlist.Lock()
	rateLimitAllowlist.prefixes = prefixes
	rateLimitAllowlist.Unlock()
}

func isRateLimitAllowlisted(value string) bool {
	address, err := netip.ParseAddr(value)
	if err != nil {
		return false
	}
	address = address.Unmap()
	rateLimitAllowlist.RLock()
	defer rateLimitAllowlist.RUnlock()
	for _, prefix := range rateLimitAllowlist.prefixes {
		if prefix.Contains(address) {
			return true
		}
	}
	return false
}

func requestIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		if address := net.ParseIP(host); address != nil {
			return address.String()
		}
	}
	if address := net.ParseIP(remoteAddr); address != nil {
		return address.String()
	}
	return "unknown"
}

// SetupRoutes configures public API routes and applies shared protections.
func SetupRoutes(router chi.Router, rateLimit int) {
	SetupRoutesWithLimits(router, true, rateLimit, time.Minute)
}

// SetupRoutesWithLimits configures public routes and the operator-selected limiter.
func SetupRoutesWithLimits(router chi.Router, enabled bool, rateLimit int, window time.Duration, afterRateLimit ...func(http.Handler) http.Handler) {
	router.Use(frontendTextNegotiation())
	if rateLimit <= 0 {
		rateLimit = 120
	}
	if window <= 0 {
		window = time.Minute
	}
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if origin := request.Header.Get("Origin"); origin != "" {
				allowed, wildcard := apiOriginAllowed(origin)
				if allowed {
					w.Header().Add("Vary", "Origin")
					if wildcard {
						w.Header().Set("Access-Control-Allow-Origin", "*")
					} else {
						w.Header().Set("Access-Control-Allow-Origin", origin)
						w.Header().Set("Access-Control-Allow-Credentials", "true")
					}
					w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS, POST, PUT, PATCH, DELETE")
					w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, MCP-Protocol-Version, Mcp-Method")
					w.Header().Set("Access-Control-Expose-Headers", "X-Build, ETag, Retry-After")
				} else if request.Method == http.MethodOptions {
					writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "FORBIDDEN", "message": "Origin not allowed"})
					return
				}
			}
			if request.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if request.Body != nil {
				request.Body = http.MaxBytesReader(w, request.Body, requestBodySizeLimit())
			}
			next.ServeHTTP(w, request)
		})
	})
	// Rate limiting is a mandatory protection. The legacy enabled argument is
	// retained for source compatibility but cannot disable it.
	router.Use(apiRateLimit(rateLimit, window))
	for _, middleware := range afterRateLimit {
		if middleware != nil {
			router.Use(middleware)
		}
	}

	installAPIRegistry(router)

	router.NotFound(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":      false,
			"error":   "NOT_FOUND",
			"message": "resource not found",
			"details": map[string]any{},
		})
	}))
	router.MethodNotAllowed(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/mcp") || request.URL.Path == "/mcp" {
			w.Header().Set("Allow", http.MethodPost)
		}
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "METHOD_NOT_ALLOWED", "message": "Method not allowed"})
	}))
}

func apiTokenScopeMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		header := strings.Fields(request.Header.Get("Authorization"))
		if len(header) != 2 || !strings.EqualFold(header[0], "Bearer") || server.ValidateOperatorToken(header[1]) {
			next.ServeHTTP(w, request)
			return
		}
		identity, err := server.AuthenticateBearer(request.Context(), header[1])
		if err != nil || identity.Kind != "linked" || identity.Record.Scope != "read" || isReadOnlyMethod(request.Method) {
			next.ServeHTTP(w, request)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		language := i18n.ResolveLanguage("", "", request.Header.Get("Accept-Language"))
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "INSUFFICIENT_SCOPE", "message": i18n.T(language, "errors.insufficient_scope"), "details": map[string]any{}})
	})
}

func isReadOnlyMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

var activeRegistryState = struct {
	sync.RWMutex
	registry *apiregistry.Registry
	handlers map[string]http.Handler
}{}

func installAPIRegistry(router chi.Router) {
	mountedHandlers := make(map[string]http.Handler)
	registry := apiregistry.New(func(route apiregistry.Route) error {
		var handler http.Handler = route.Handler
		if route.CacheSafe && (route.Method == http.MethodGet || route.Method == http.MethodHead) {
			handler = cacheReadPermissionMiddleware(handler)
		}
		if route.Auth == "owner" {
			handler = apiTokenScopeMiddleware(handler)
		}
		if route.Binary == "" && !route.Internal {
			handler = negotiatedText(route, handler)
		}
		mountedHandlers[route.Method+" "+route.Path] = CanonicalJSONEnvelopeMiddleware()(handler)
		router.Method(route.Method, chiPath(route.Path), handler)
		return nil
	})
	registry.SetDefinitions(apiregistry.Default().Definitions())
	for _, definition := range swagger.Annotations {
		if definition.Internal || definition.MountedWhen != "" {
			continue
		}
		definition.Method = strings.ToUpper(definition.Method)
		handler := handlers.ResolveAPIRoute(definition)
		if definition.Path == "/api/{api_version}/server/reports/{name}" && definition.Method == http.MethodPost {
			handler = reportIngestionHandler()
		}
		if handler == nil {
			panic("API registry route has no handler: " + definition.Method + " " + definition.Path)
		}
		definition.Handler = handler
		if err := registry.Add(definition); err != nil {
			panic(err)
		}
	}
	activeRegistryState.Lock()
	activeRegistryState.registry = registry
	activeRegistryState.handlers = mountedHandlers
	activeRegistryState.Unlock()
	server.SetPageAPIHandlerResolver(func(method, path string) (http.Handler, bool) {
		activeRegistryState.RLock()
		handler, exists := activeRegistryState.handlers[strings.ToUpper(method)+" "+path]
		activeRegistryState.RUnlock()
		return handler, exists
	})
	apiregistry.SetDefault(registry)
}

func reportIngestionHandler() http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		name := chi.URLParam(request, "name")
		if name != "csp" && name != "nel" && name != "default" {
			writeJSON(writer, http.StatusNotFound, map[string]any{"ok": false, "error": "NOT_FOUND", "message": "Report endpoint not found", "details": map[string]any{}})
			return
		}
		mediaType, _, mediaErr := mime.ParseMediaType(request.Header.Get("Content-Type"))
		expected := "application/reports+json"
		if name == "csp" {
			expected = "application/csp-report"
		}
		if mediaErr != nil || !strings.EqualFold(mediaType, expected) {
			writeJSON(writer, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "error": "UNSUPPORTED_MEDIA_TYPE", "message": "Unsupported media type", "details": map[string]any{}})
			return
		}
		const maxReportBytes = 64 * 1024
		body, readErr := io.ReadAll(io.LimitReader(request.Body, maxReportBytes+1))
		if readErr != nil || len(body) > maxReportBytes {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		var decoded any
		decoder := json.NewDecoder(strings.NewReader(string(body)))
		decoder.UseNumber()
		if decoder.Decode(&decoded) != nil {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		count := 0
		valid := false
		if expected == "application/csp-report" {
			if envelope, ok := decoded.(map[string]any); ok {
				if report, ok := envelope["csp-report"].(map[string]any); ok && nonEmptyString(report["document-uri"]) && nonEmptyString(report["violated-directive"]) {
					valid, count = true, 1
				}
			}
		} else if reports, ok := decoded.([]any); ok {
			for _, candidate := range reports {
				report, ok := candidate.(map[string]any)
				body, bodyOK := report["body"].(map[string]any)
				if ok && nonEmptyString(report["type"]) && bodyOK && len(body) > 0 {
					valid = true
					count++
				}
			}
		}
		settings := currentSecurityHeaderSettings()
		if valid && (expected != "application/csp-report" || rand.Float64() < clampSampleRate(settings.CSPReportsSampleRate)) {
			ip := ""
			if resolved := server.ResolveClientIP(request); resolved != nil {
				ip = resolved.String()
			}
			routeName := name
			event := "security.browser_report"
			if routeName == "csp" {
				event = "security.csp_violation"
			}
			log.Printf("INFO %s route=%s media_type=%s report_count=%d client_ip=%s", event, routeName, expected, count, ip)
			if event == "security.browser_report" {
				if err := server.RecordSecurityEvent(request, event, map[string]any{
					"ip": ip, "route_name": routeName, "media_type": expected, "report_count": count,
				}); err != nil {
					log.Printf("WARN security browser report audit event could not be recorded")
				}
			}
		}
		writer.WriteHeader(http.StatusNoContent)
	}
}

func nonEmptyString(value any) bool {
	text, ok := value.(string)
	return ok && strings.TrimSpace(text) != ""
}

func clampSampleRate(rate float64) float64 {
	if rate < 0 {
		return 0
	}
	if rate > 1 {
		return 1
	}
	return rate
}

func cacheReadPermissionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		next.ServeHTTP(writer, request.WithContext(database.WithCacheReadPermission(request.Context())))
	})
}

// IsCacheSafeRequest reports whether the registered request is explicitly
// marked as secret-free and eligible for the local database replica.
func IsCacheSafeRequest(method, requestPath string) bool {
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	registry := apiregistry.Default()
	if registry == nil {
		return false
	}
	path := strings.TrimSuffix(requestPath, ".txt")
	for _, route := range registry.Routes() {
		if route.CacheSafe && (route.Method == method || method == http.MethodHead && route.Method == http.MethodGet) && matchesRoutePath(route.Path, path) {
			return true
		}
	}
	return false
}

// RequiresDatabaseCache reports whether an explicitly cache-safe route reads
// persistent data rather than in-memory/configuration data.
func RequiresDatabaseCache(method, requestPath string) bool {
	if !IsCacheSafeRequest(method, requestPath) {
		return false
	}
	path := strings.TrimSuffix(requestPath, ".txt")
	registry := apiregistry.Default()
	if registry == nil {
		return false
	}
	for _, route := range registry.Routes() {
		if route.CacheSafe && route.UsesDatabase && (route.Method == method || method == http.MethodHead && route.Method == http.MethodGet) && matchesRoutePath(route.Path, path) {
			return true
		}
	}
	return false
}

func chiPath(path string) string {
	return strings.Replace(path, "/api/{api_version}", server.APIBasePath(), 1)
}

// RegisterMetricsRoutes mounts only the metrics services enabled by the
// application through the same registry used by the API contract.
func RegisterMetricsRoutes(handlersByService map[string]http.Handler, rootAliases bool) {
	activeRegistryState.RLock()
	registry := activeRegistryState.registry
	activeRegistryState.RUnlock()
	if registry == nil {
		panic("API route registry is not initialized")
	}
	for _, definition := range swagger.Annotations {
		if !definition.Internal || !strings.Contains(definition.Path, "/metrics") {
			continue
		}
		if strings.Contains(definition.MountedWhen, "server.metrics.root.enabled") && !rootAliases {
			continue
		}
		definition.Method = strings.ToUpper(definition.Method)
		definition.Handler = metricsHTTPHandler(handlersByService, strings.Contains(definition.Path, "{service}"))
		if err := registry.Add(definition); err != nil {
			panic(err)
		}
	}
}

// RegisterRootHealthAlias conditionally mounts the registry-defined root
// health alias.
func RegisterRootHealthAlias(enabled bool) {
	if !enabled {
		return
	}
	activeRegistryState.RLock()
	registry := activeRegistryState.registry
	activeRegistryState.RUnlock()
	if registry == nil {
		panic("API route registry is not initialized")
	}
	for _, definition := range swagger.Annotations {
		if definition.Path != "/healthz" || !strings.EqualFold(definition.Method, http.MethodGet) || definition.MountedWhen != "server.healthz.root.enabled" {
			continue
		}
		definition.Method = http.MethodGet
		definition.Handler = server.ContextHandler(server.ServeHealth)
		if err := registry.Add(definition); err != nil {
			panic(err)
		}
		return
	}
	panic("root health route is missing from the API registry")
}

func metricsHTTPHandler(handlersByService map[string]http.Handler, serviceFromPath bool) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		service := "prometheus"
		if serviceFromPath {
			if chi.RouteContext(request.Context()) == nil {
				http.Error(writer, "request context unavailable", http.StatusInternalServerError)
				return
			}
			service = chi.URLParam(request, "service")
		}
		handler := handlersByService[service]
		if handler == nil {
			http.NotFound(writer, request)
			return
		}
		handler.ServeHTTP(writer, request)
	}
}

func apiOriginAllowed(value string) (bool, bool) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false, false
	}
	origin := strings.ToLower(parsed.Scheme + "://" + parsed.Host)
	corsOrigins.RLock()
	configured := append([]string(nil), corsOrigins.values...)
	corsOrigins.RUnlock()
	if len(configured) == 0 {
		return true, true
	}
	for _, candidate := range configured {
		candidate = strings.ToLower(strings.TrimSpace(candidate))
		if candidate == "*" {
			return true, true
		}
		if candidate == value || strings.EqualFold(candidate, origin) {
			return true, false
		}
		if strings.HasPrefix(candidate, "https://*.") || strings.HasPrefix(candidate, "http://*.") {
			prefix, suffix, found := strings.Cut(candidate, "*.")
			if found && strings.EqualFold(parsed.Scheme+"://", prefix) && strings.HasSuffix(strings.ToLower(parsed.Hostname()), "."+strings.ToLower(strings.TrimSuffix(suffix, "/"))) {
				return true, false
			}
		}
	}
	return false, false
}

func negotiatedText(route apiregistry.Route, handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, ".txt") {
			if routeContext := chi.RouteContext(request.Context()); routeContext != nil {
				for index := range routeContext.URLParams.Values {
					routeContext.URLParams.Values[index] = strings.TrimSuffix(routeContext.URLParams.Values[index], ".txt")
				}
			}
		}
		if !isTextRequest(request) {
			handler.ServeHTTP(w, request)
			return
		}
		buffer := newBufferedResponseWriter(w)
		handler.ServeHTTP(buffer, request)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Del("Content-Length")
		w.WriteHeader(buffer.status)
		_, _ = w.Write([]byte(serializeTextResponse(buffer.body.Bytes(), route)))
	})
}

func isTextRequest(r *http.Request) bool {
	if strings.HasSuffix(r.URL.Path, ".txt") {
		return true
	}
	accept := r.Header.Get("Accept")
	if strings.Contains(accept, "application/json") {
		return false
	}
	if strings.Contains(accept, "text/plain") {
		return true
	}
	return isNonInteractiveClient(r) || isTextBrowser(r)
}

func frontendTextNegotiation() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if strings.HasPrefix(request.URL.Path, "/api/") {
				next.ServeHTTP(w, request)
				return
			}
			accept := strings.ToLower(request.Header.Get("Accept"))
			wantText := strings.Contains(accept, "text/plain") || (accept == "" && isNonInteractiveClient(request))
			if !wantText || request.Method == http.MethodHead {
				next.ServeHTTP(w, request)
				return
			}
			buffered := newBufferedResponseWriter(w)
			next.ServeHTTP(buffered, request)
			if !strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/html") {
				w.WriteHeader(buffered.status)
				if body := buffered.body.Bytes(); len(body) > 0 {
					_, _ = w.Write(body)
				}
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Del("Content-Length")
			w.WriteHeader(buffered.status)
			if buffered.body.Len() > 0 {
				text := commonhttputil.HTML2TextConverter(buffered.body.String(), 80)
				_, _ = w.Write([]byte(text))
			}
		})
	}
}

func isTextBrowser(r *http.Request) bool {
	return commonhttputil.IsTextBrowser(r)
}

func isNonInteractiveClient(r *http.Request) bool {
	return commonhttputil.IsNonInteractiveClient(r)
}

func responseText(body []byte) string {
	var envelope map[string]any
	if err := json.Unmarshal(body, &envelope); err != nil {
		return string(body)
	}
	value := envelope["value"]
	if value == nil {
		value = envelope["data"]
	}
	if value == nil {
		value = envelope["message"]
	}
	return formatTextValue(value)
}

func serializeTextResponse(body []byte, route apiregistry.Route) string {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoded, err := decodeOrderedJSON(decoder)
	envelope, ok := decoded.(orderedObject)
	if err != nil || !ok {
		return string(body)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return string(body)
	}
	if ok, present := envelope.values["ok"].(bool); present && !ok {
		code, _ := envelope.values["error"].(string)
		message, _ := envelope.values["message"].(string)
		if code == "" {
			code = "ERROR"
		}
		return "ERROR: " + code + ": " + message + "\n"
	}
	value, exists := envelope.values["data"]
	if !exists {
		value, exists = envelope.values["value"]
	}
	healthRoute := strings.HasSuffix(strings.TrimSuffix(route.Path, ".txt"), "/server/healthz") || strings.TrimSuffix(route.Path, ".txt") == "/api/healthz"
	if !exists && healthRoute {
		value = envelope
	}
	message, _ := envelope.values["message"].(string)
	if message == "" {
		message = route.Message
	}
	if route.Primary != "" {
		if object, ok := objectValues(value); ok {
			if primary, found := object[route.Primary]; found && primary != nil {
				return formatTextValue(primary)
			}
			if setup, found := object["setup"].(string); found {
				delivery, _ := object["delivery"].(string)
				return setup + "\n" + delivery + "\n"
			}
		}
	}
	if healthRoute {
		return strings.Join(textFields(value, ""), "\n") + "\n"
	}
	if value == nil {
		if message == "" {
			message = "OK"
		}
		return "OK: " + message + "\n"
	}
	if object, ok := objectValues(value); ok {
		if joke, found := object["joke"].(string); found && route.Primary == "" {
			return joke + "\n"
		}
		if message == "" {
			message = "OK"
		}
		return "OK: " + message + "\n" + strings.Join(textFields(value, ""), "\n") + "\n"
	}
	if values, ok := value.([]any); ok {
		return formatTextList(values)
	}
	return formatTextValue(value)
}

func formatTextList(values []any) string {
	message := fmt.Sprintf("%d items found", len(values))
	var output strings.Builder
	output.WriteString("OK: " + message + "\n")
	for index, value := range values {
		if index > 0 {
			output.WriteByte('\n')
		}
		if _, ok := objectValues(value); ok {
			output.WriteString(strings.Join(textFields(value, ""), "\n"))
		} else {
			output.WriteString(strings.TrimSuffix(formatTextValue(value), "\n"))
		}
		output.WriteByte('\n')
	}
	return output.String()
}

type orderedObject struct {
	keys   []string
	values map[string]any
}

func objectValues(value any) (map[string]any, bool) {
	switch object := value.(type) {
	case orderedObject:
		return object.values, true
	case map[string]any:
		return object, true
	default:
		return nil, false
	}
}

func decodeOrderedJSON(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := orderedObject{keys: make([]string, 0), values: make(map[string]any)}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, fmt.Errorf("JSON object key is not a string")
			}
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			object.keys = append(object.keys, key)
			object.values[key] = value
		}
		_, err := decoder.Token()
		return object, err
	case '[':
		values := make([]any, 0)
		for decoder.More() {
			value, err := decodeOrderedJSON(decoder)
			if err != nil {
				return nil, err
			}
			values = append(values, value)
		}
		_, err := decoder.Token()
		return values, err
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
}

func textFields(value any, prefix string) []string {
	values, valid := objectValues(value)
	if !valid {
		return nil
	}
	var keys []string
	if object, ok := value.(orderedObject); ok {
		keys = object.keys
	} else {
		keys = make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
	}
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		value := values[key]
		name := key
		if prefix != "" {
			name = prefix + "." + key
		}
		switch nested := value.(type) {
		case orderedObject, map[string]any:
			lines = append(lines, textFields(nested, name)...)
		case []any:
			if scalarList(nested) {
				parts := make([]string, 0, len(nested))
				for _, item := range nested {
					parts = append(parts, fmt.Sprint(item))
				}
				lines = append(lines, name+": "+strings.Join(parts, ", "))
			} else {
				for _, child := range nested {
					if _, ok := objectValues(child); ok {
						lines = append(lines, textFields(child, name)...)
					}
				}
			}
		default:
			lines = append(lines, name+": "+fmt.Sprint(value))
		}
	}
	return lines
}

func scalarList(values []any) bool {
	for _, value := range values {
		switch value.(type) {
		case orderedObject, map[string]any, []any:
			return false
		}
	}
	return true
}

func formatTextValue(value any) string {
	switch result := value.(type) {
	case string:
		return result + "\n"
	case []any:
		lines := make([]string, 0, len(result))
		for _, item := range result {
			lines = append(lines, strings.TrimSuffix(formatTextValue(item), "\n"))
		}
		return strings.Join(lines, "\n") + "\n"
	case map[string]any:
		if jokes, ok := result["jokes"].([]any); ok {
			return formatTextValue(jokes)
		}
		if setup, ok := result["setup"].(string); ok {
			delivery, _ := result["delivery"].(string)
			return setup + "\n" + delivery + "\n"
		}
		if joke, ok := result["joke"].(string); ok {
			return joke + "\n"
		}
		encoded, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return fmt.Sprint(value) + "\n"
		}
		return string(encoded) + "\n"
	default:
		return fmt.Sprint(value) + "\n"
	}
}

func apiRateLimit(limit int, window time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			resolvedIP := server.ResolveClientIP(request)
			ip := ""
			if resolvedIP != nil {
				ip = resolvedIP.String()
			}
			clientID, torRequest := rateLimitClientIdentity(request, ip)
			if strings.Contains(strings.ToLower(request.URL.Path), "/server/reports/") && !enforceBrowserReportLimits(w, request, clientID) {
				return
			}
			if !torRequest && isRateLimitAllowlisted(ip) {
				next.ServeHTTP(w, request)
				return
			}
			policy, _ := currentRateLimitPolicy()
			// Direct callers of the legacy middleware retain their requested limit.
			if limit > 0 && limit != 120 {
				policy.ReadRequests, policy.WriteRequests, policy.HealthRequests, policy.GlobalBurst = limit, limit, limit, limit
			}
			if window > 0 && window != time.Minute && limit != 120 {
				policy.ReadWindow, policy.WriteWindow, policy.HealthWindow, policy.GlobalWindow = window, window, window, window
			}
			identity, validBearer, hasBearer, ownerID := requestRateIdentity(request, clientID)
			if locked, retry := checkAuthFailureLockout(request.Context(), clientID, policy.AuthFailures, policy.AuthFailureWindow); locked {
				auditRateLimitRejection(request, "auth_failures", policy.AuthFailures)
				rejectRateLimitedRequest(w, request, retry)
				return
			}
			if hasBearer && !validBearer {
				count, retry := incrementRateLimit(request.Context(), "auth_failures", clientID, policy.AuthFailureWindow)
				if count >= int64(policy.AuthFailures) {
					auditRateLimitRejection(request, "auth_failures", policy.AuthFailures)
					rejectRateLimitedRequest(w, request, retry)
					return
				}
			}
			classLimit, classWindow, class := classifyRateLimit(request.Method, request.URL.Path, policy)
			if class == "strict" && validBearer {
				identity = "owner:" + identityOwner(identity, ownerID)
			} else if class == "strict" && request.Header.Get("Authorization") == "" && strictCookieRequest(request) {
				if owner, err := server.IdentifyOwnerCookie(request.Context(), request); err == nil && owner.Kind == "primary" {
					identity = "owner:" + owner.OwnerID
				}
			}
			if !enforceRateLimit(w, request, "global", identity, policy.GlobalBurst, policy.GlobalWindow) {
				return
			}
			if !enforceRateLimit(w, request, class, identity, classLimit, classWindow) {
				return
			}
			next.ServeHTTP(w, request)
		})
	}
}

func enforceBrowserReportLimits(writer http.ResponseWriter, request *http.Request, identity string) bool {
	settings := currentSecurityHeaderSettings()
	minuteLimit, burstLimit := settings.ReportRateLimitPerMinute, settings.ReportRateLimitIPBurst
	if minuteLimit <= 0 {
		minuteLimit = 60
	}
	if burstLimit <= 0 {
		burstLimit = 10
	}
	minuteCount, minuteRetry := incrementRateLimit(request.Context(), "reports_minute", identity, time.Minute)
	burstCount, burstRetry := incrementRateLimit(request.Context(), "reports_burst", identity, 10*time.Second)
	if minuteCount <= int64(minuteLimit) && burstCount <= int64(burstLimit) {
		return true
	}
	if err := server.RecordSecurityEvent(request, "security.rate_limit_exceeded", map[string]any{
		"endpoint": "reports", "limit_per_minute": minuteLimit, "limit_per_ip_burst": burstLimit,
	}); err != nil {
		log.Printf("WARN audit append failed event=security.rate_limit_exceeded")
	}
	retry := minuteRetry
	if burstCount > int64(burstLimit) && burstRetry > retry {
		retry = burstRetry
	}
	seconds := int((retry + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	writer.Header().Set("Retry-After", strconv.Itoa(seconds))
	writer.WriteHeader(http.StatusTooManyRequests)
	return false
}

func strictCookieRequest(request *http.Request) bool {
	path := strings.ToLower(request.URL.Path)
	return strings.HasPrefix(path, "/server/preferences/token/") || strings.HasPrefix(path, "/server/preferences/tokens")
}

func rateLimitClientIdentity(request *http.Request, ip string) (string, bool) {
	if circuit, ok := overlay.TorCircuitID(rateLimitAddr(request.RemoteAddr)); ok {
		if circuit == "" {
			return "tor", true
		}
		return "tor:" + circuit, true
	}
	switch server.OverlayRequestKind(request.Host) {
	case "tor":
		return "tor", true
	case "i2p":
		return "i2p", true
	}
	return ip, false
}

func currentRateLimitPolicy() (RateLimitPolicy, bool) {
	rateLimitPolicyState.RLock()
	defer rateLimitPolicyState.RUnlock()
	return rateLimitPolicyState.policy, rateLimitPolicyState.set
}

func classifyRateLimit(method, path string, policy RateLimitPolicy) (int, time.Duration, string) {
	lower := strings.ToLower(path)
	if strings.Contains(lower, "/server/healthz") || strings.HasSuffix(lower, "/healthz") || strings.HasSuffix(lower, "/healthz.txt") {
		return policy.HealthRequests, policy.HealthWindow, "health"
	}
	if strings.Contains(lower, "/restore") || strings.Contains(lower, "/server/backup/restore") ||
		strings.HasPrefix(lower, "/server/preferences/token/create") ||
		strings.HasPrefix(lower, "/server/preferences/token/restore") ||
		strings.HasPrefix(lower, "/server/preferences/token/reveal") ||
		strings.HasPrefix(lower, "/server/preferences/token/rotate") ||
		strings.HasPrefix(lower, "/server/preferences/token/revoke") ||
		strings.Contains(lower, "/server/preferences/tokens/") && (strings.HasSuffix(lower, "/reveal") || strings.HasSuffix(lower, "/rotate")) ||
		strings.Contains(lower, "/server/preferences/tokens/primary") && method == http.MethodDelete ||
		strings.Contains(lower, "/server/preferences/tokens") && method == http.MethodPost {
		return policy.StrictRequests, policy.StrictWindow, "strict"
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		return policy.ReadRequests, policy.ReadWindow, "read"
	default:
		return policy.WriteRequests, policy.WriteWindow, "write"
	}
}

func requestRateIdentity(request *http.Request, ip string) (string, bool, bool, string) {
	identity := "ip:" + ip
	header := strings.TrimSpace(request.Header.Get("Authorization"))
	if header == "" {
		return identity, false, false, ""
	}
	parts := strings.Fields(header)
	if !strings.HasPrefix(strings.ToLower(header), "bearer") {
		return identity, false, false, ""
	}
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || parts[1] == "" {
		return identity, false, true, ""
	}
	if server.ValidateOperatorToken(parts[1]) {
		return "owner:operator", true, true, "operator"
	}
	owner, err := server.IdentifyBearer(request.Context(), parts[1])
	if err != nil {
		if errors.Is(err, token.ErrInvalid) {
			return identity, false, true, ""
		}
		return identity, false, false, ""
	}
	return "token:" + strconv.FormatInt(owner.TokenID, 10), true, true, owner.OwnerID
}

func identityOwner(identity, ownerID string) string {
	if identity == "owner:operator" {
		return "operator"
	}
	if ownerID != "" {
		return ownerID
	}
	return identity
}

func enforceRateLimit(w http.ResponseWriter, request *http.Request, class, identity string, limit int, window time.Duration) bool {
	count, retry := incrementRateLimit(request.Context(), class, identity, window)
	blocked := count > int64(limit)
	if recorder := routeMetrics.Load(); recorder != nil {
		recorder.RecordRateLimit(class, blocked)
	}
	if blocked {
		auditRateLimitRejection(request, class, limit)
		rejectRateLimitedRequest(w, request, retry)
		return false
	}
	return true
}

func auditRateLimitRejection(request *http.Request, class string, limit int) {
	if err := server.RecordSecurityEvent(request, "security.rate_limit_exceeded", map[string]any{
		"endpoint": class, "limit": limit,
	}); err != nil {
		log.Printf("WARN audit append failed event=security.rate_limit_exceeded")
	}
}

func incrementRateLimit(ctx context.Context, class, identity string, window time.Duration) (int64, time.Duration) {
	key := "rate:" + server.RateLimitStorageKey(class, identity)
	if holder := externalRateLimitCounter.Load(); holder != nil {
		if count, retry, handled := tryConfiguredRateLimit(ctx, holder, key, window, true); handled {
			observeRateLimitIncrement(key, window, time.Now())
			return count, retry
		}
		server.SetHealthCacheFallback(true)
		server.SetHealthCacheStatus("ok")
		return observeRateLimitIncrement(key, window, time.Now())
	}
	if holder := persistentRateLimitCounter.Load(); holder != nil {
		if count, retry, handled := tryConfiguredRateLimit(ctx, holder, key, window, false); handled {
			observeRateLimitIncrement(key, window, time.Now())
			return count, retry
		}
	}
	server.SetHealthCacheFallback(persistentRateLimitCounter.Load() != nil && rateLimitStoreUnavailable.Load())
	server.SetHealthCacheStatus("ok")
	return observeRateLimitIncrement(key, window, time.Now())
}

func tryConfiguredRateLimit(ctx context.Context, holder *rateLimitCounterHolder, key string, window time.Duration, external bool) (int64, time.Duration, bool) {
	started := time.Now()
	backend := "database"
	if external {
		backend = "redis"
	}
	count, retry, err := holder.counter.Increment(ctx, key, window)
	if err != nil {
		logCacheOperation("increment", backend, key, false, started, 0, err)
		if external {
			if rateLimitCacheUnavailable.CompareAndSwap(false, true) {
				log.Printf("WARN rate-limit external cache unavailable; using in-process fallback")
			}
		} else if rateLimitStoreUnavailable.CompareAndSwap(false, true) {
			log.Printf("WARN rate-limit database counter unavailable; using local fallback")
		}
		return 0, 0, false
	}
	logCacheOperation("increment", backend, key, count > 1, started, 0, nil)
	if external && rateLimitCacheUnavailable.Load() {
		if err := FlushRateLimitFallback(ctx); err != nil {
			log.Printf("WARN rate-limit fallback recovery flush failed: %s", metrics.SanitizeLogMessage(err.Error()))
		}
	}
	if external && rateLimitCacheUnavailable.Swap(false) {
		log.Printf("INFO rate-limit external cache recovered")
		if !rateLimitStoreUnavailable.Load() {
			server.SetHealthCacheStatus("ok")
		}
	}
	if !external {
		wasUnavailable := rateLimitStoreUnavailable.Swap(false)
		if wasUnavailable && !rateLimitCacheUnavailable.Load() {
			server.SetHealthCacheStatus("ok")
		}
	}
	server.SetHealthCacheFallback(externalRateLimitCounter.Load() != nil && rateLimitCacheUnavailable.Load())
	server.SetHealthCacheStatus("ok")
	return count, retry, true
}

func checkAuthFailureLockout(ctx context.Context, ip string, limit int, window time.Duration) (bool, time.Duration) {
	key := "rate:" + server.RateLimitStorageKey("auth_failures", ip)
	if holder := externalRateLimitCounter.Load(); holder != nil {
		if reader, ok := holder.counter.(cache.CounterReader); ok {
			started := time.Now()
			count, retry, err := reader.Current(ctx, key, window)
			if err == nil {
				logCacheOperation("current", "redis", key, count > 0, started, 0, nil)
				if rateLimitCacheUnavailable.Swap(false) {
					log.Printf("INFO rate-limit external cache recovered")
				}
				if !rateLimitStoreUnavailable.Load() {
					server.SetHealthCacheStatus("ok")
				}
				if count >= int64(limit) {
					return true, retry
				}
			} else {
				logCacheOperation("current", "redis", key, false, started, 0, err)
				markRateLimitBackendUnavailable(true)
			}
		}
	}
	if holder := persistentRateLimitCounter.Load(); holder != nil {
		if reader, ok := holder.counter.(cache.CounterReader); ok {
			started := time.Now()
			count, retry, err := reader.Current(ctx, key, window)
			if err == nil {
				logCacheOperation("current", "database", key, count > 0, started, 0, nil)
				wasUnavailable := rateLimitStoreUnavailable.Swap(false)
				if wasUnavailable && !rateLimitCacheUnavailable.Load() {
					server.SetHealthCacheStatus("ok")
				}
				if count >= int64(limit) {
					return true, retry
				}
			} else {
				logCacheOperation("current", "database", key, false, started, 0, err)
				markRateLimitBackendUnavailable(false)
			}
		}
	}
	count, retry := currentRateLimitFallback(key, window, time.Now())
	return count >= int64(limit), retry
}

func markRateLimitBackendUnavailable(external bool) {
	if external {
		if rateLimitCacheUnavailable.CompareAndSwap(false, true) {
			log.Printf("WARN rate-limit external cache unavailable; using persistent fallback")
		}
	} else if rateLimitStoreUnavailable.CompareAndSwap(false, true) {
		log.Printf("WARN rate-limit database counter unavailable; using local fallback")
	}
	server.SetHealthCacheFallback(true)
	server.SetHealthCacheStatus("ok")
}

func rejectRateLimitedRequest(w http.ResponseWriter, request *http.Request, retry time.Duration) {
	seconds := int((retry + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	if request != nil && strings.Contains(strings.ToLower(request.URL.Path), "/server/reports/") {
		w.WriteHeader(http.StatusTooManyRequests)
		return
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "RATE_LIMITED", "message": "Too many requests"})
}
