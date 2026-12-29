package server

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
)

// DefaultAPIVersion is the current API prefix used when no version is configured.
const DefaultAPIVersion = "v1"

type urlResolutionConfig struct {
	domain         string
	trustedProxies []string
	baseURL        string
	listenAddress  string
	listenPort     string
	httpPort       string
	httpsPort      string
	publicIPv4     string
	publicIPv6     string
	onionAddress   string
	i2pAddress     string
}

// SetBaseURLPrefix configures the fallback path prefix used when a trusted
// reverse proxy does not provide its own prefix.
func SetBaseURLPrefix(prefix string) {
	prefix = strings.TrimSpace(prefix)
	if !safePrefix(prefix) {
		prefix = "/"
	}
	if prefix == "" {
		prefix = "/"
	}
	if prefix != "/" {
		prefix = strings.TrimSuffix(prefix, "/")
	}
	urlConfigMu.Lock()
	urlConfig.baseURL = prefix
	urlConfigMu.Unlock()
}

// PathURL returns an origin-relative path with the request's detected or
// configured deployment prefix applied.
func PathURL(request *http.Request, requestPath string) string {
	urlConfigMu.RLock()
	config := urlResolutionConfig{trustedProxies: append([]string(nil), urlConfig.trustedProxies...), baseURL: urlConfig.baseURL}
	urlConfigMu.RUnlock()
	prefix := requestBaseURLPrefix(request, config)
	parsed, err := url.Parse(requestPath)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") || strings.Contains(parsed.Path, "\\") {
		return "/"
	}
	if prefix != "/" && safePrefix(prefix) {
		prefix = strings.TrimSuffix(prefix, "/")
		if parsed.Path != prefix && !strings.HasPrefix(parsed.Path, prefix+"/") {
			parsed.Path = prefix + "/" + strings.TrimPrefix(parsed.Path, "/")
		}
	}
	result := parsed.RequestURI()
	if parsed.Fragment != "" {
		result += "#" + parsed.EscapedFragment()
	}
	return result
}

type discoveryConfig struct {
	projectName          string
	description          string
	apiVersion           string
	version              string
	rateLimit            int
	apiContact           string
	securityContact      string
	reportURL            string
	expires              time.Time
	pgpPublicKeyPath     string
	publishPGPKey        bool
	securityPolicy       string
	cliDirectory         string
	cliMinimumVersion    string
	cliRequireAuth       bool
	gpcEnabled           bool
	llmsIncludeEndpoints bool
	llmsIncludeSchemas   bool
	llmsCustomSections   []LLMSSection
	onionAddress         string
	i2pAddress           string
	exposeOnion          bool
	exposeI2P            bool
}

// APIBasePath returns the configured versioned API prefix.
func APIBasePath() string {
	discoveryMu.RLock()
	version := discovery.apiVersion
	discoveryMu.RUnlock()
	if version == "" {
		version = DefaultAPIVersion
	}
	return "/api/" + strings.Trim(version, "/")
}

// SetDiscoveryVersion supplies the running application version for autodiscovery.
func SetDiscoveryVersion(version string) {
	discoveryMu.Lock()
	discovery.version = strings.TrimSpace(version)
	discoveryMu.Unlock()
}

// SetSecurityPolicy supplies the operator-configured Markdown disclosure policy.
func SetSecurityPolicy(policy string) {
	discoveryMu.Lock()
	discovery.securityPolicy = strings.TrimSpace(policy)
	discoveryMu.Unlock()
}

// SetOverlayDiscovery controls which healthy overlay addresses are public in
// autodiscovery. URL resolution continues to recognize both overlay hosts.
func SetOverlayDiscovery(onionAddress, i2pAddress string, exposeOnion, exposeI2P bool) {
	discoveryMu.Lock()
	discovery.onionAddress = strings.TrimSpace(onionAddress)
	discovery.i2pAddress = strings.TrimSpace(i2pAddress)
	discovery.exposeOnion = exposeOnion
	discovery.exposeI2P = exposeI2P
	discoveryMu.Unlock()
}

// SetSecurityPublicKey configures the active public key path and publication policy.
func SetSecurityPublicKey(path string, publish bool) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	discovery.pgpPublicKeyPath = strings.TrimSpace(path)
	discovery.publishPGPKey = publish
}

func discoveryPublicKeyPath() string {
	discoveryMu.RLock()
	defer discoveryMu.RUnlock()
	return discovery.pgpPublicKeyPath
}

type DiscoveryRoute struct {
	Method   string
	Path     string
	Summary  string
	Auth     string
	Listed   bool
	Internal bool
	Request  any
	Response any
}

// LLMSSection is one operator-authored Markdown section appended to llms.txt.
type LLMSSection struct {
	Title   string
	Content string
}

var (
	urlConfigMu         sync.RWMutex
	urlConfig           urlResolutionConfig
	trustedProxyCacheMu sync.Mutex
	trustedProxyNames   []string
	trustedProxyRules   []string
	trustedProxyExpires time.Time
	discoveryMu         sync.RWMutex
	discovery           = discoveryConfig{projectName: "Jokes API", apiVersion: DefaultAPIVersion, rateLimit: 120, apiContact: "https://github.com/apimgr/jokes/issues", reportURL: "https://github.com/apimgr/jokes/security/advisories/new", gpcEnabled: true, llmsIncludeEndpoints: true}
	discoveryRoutes     []DiscoveryRoute
	robotsAllow         = []string{"/", "/api"}
	robotsDeny          []string
	sitemapMaxURLs      = 50000
	sitemapLastModified string
)

// ConfigureURLResolution installs the per-process inputs used to resolve
// public URLs. Forwarded headers are still trusted only per request peer.
func ConfigureURLResolution(domain string, trustedProxies []string, listenAddress, listenPort string) {
	urlConfigMu.Lock()
	defer urlConfigMu.Unlock()
	urlConfig.domain = domain
	urlConfig.trustedProxies = append([]string(nil), trustedProxies...)
	urlConfig.listenAddress = listenAddress
	urlConfig.listenPort = listenPort
	urlConfig.httpPort = listenPort
	urlConfig.httpsPort = listenPort
	refreshTrustedProxyRules(trustedProxies)
}

// ConfigureURLResolutionPorts sets distinct local listener ports for each scheme.
func ConfigureURLResolutionPorts(domain string, trustedProxies []string, listenAddress, httpPort, httpsPort string) {
	ConfigureURLResolution(domain, trustedProxies, listenAddress, "")
	urlConfigMu.Lock()
	urlConfig.httpPort = httpPort
	urlConfig.httpsPort = httpsPort
	urlConfigMu.Unlock()
}

// SetPublicIPAddresses updates the cached public addresses used only after
// configured domains and hostnames fail to resolve a display URL.
func SetPublicIPAddresses(ipv4, ipv6 string) {
	urlConfigMu.Lock()
	urlConfig.publicIPv4 = cleanPublicIP(ipv4, false)
	urlConfig.publicIPv6 = cleanPublicIP(ipv6, true)
	urlConfigMu.Unlock()
}

// PublicIPAddresses returns the current family-specific public address snapshot.
func PublicIPAddresses() (ipv4, ipv6 string) {
	urlConfigMu.RLock()
	defer urlConfigMu.RUnlock()
	return urlConfig.publicIPv4, urlConfig.publicIPv6
}

func cleanPublicIP(value string, ipv6 bool) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil || ip.IsPrivate() || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return ""
	}
	if ipv6 && ip.To4() != nil || !ipv6 && ip.To4() == nil {
		return ""
	}
	return ip.String()
}

// SetOverlayHosts installs published overlay hostnames for URL resolution.
func SetOverlayHosts(onionAddress, i2pAddress string) {
	urlConfigMu.Lock()
	defer urlConfigMu.Unlock()
	urlConfig.onionAddress = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(onionAddress)), ".")
	urlConfig.i2pAddress = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(i2pAddress)), ".")
	i18n.SetTorHostMatcher(func(host string) bool { return OverlayRequestKind(host) == "tor" })
}

// OverlayRequestKind reports whether the Host matches a currently published
// overlay address. Unpublished or spoofed suffixes are treated as clearnet.
func OverlayRequestKind(host string) string {
	requestHost, _ := splitHostPort(host)
	requestHost = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(requestHost)), ".")
	urlConfigMu.RLock()
	defer urlConfigMu.RUnlock()
	if requestHost != "" && requestHost == urlConfig.onionAddress {
		return "tor"
	}
	if requestHost != "" && requestHost == urlConfig.i2pAddress {
		return "i2p"
	}
	return ""
}

func isOverlayHost(host string) bool { return OverlayRequestKind(host) != "" }

// SetDiscoveryConfig supplies public project and contact metadata. Expiry is
// zero to renew the generated security.txt expiry one year from each request.
func SetDiscoveryConfig(projectName, description, apiVersion string, rateLimit int, apiContact, securityContact, reportURL string, expires time.Time) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	if strings.TrimSpace(projectName) != "" {
		discovery.projectName = strings.TrimSpace(projectName)
	}
	discovery.description = strings.TrimSpace(description)
	if discovery.description == "" {
		discovery.description = "Curated jokes across multiple categories, served through a read-only API and web catalog."
	}
	if strings.TrimSpace(apiVersion) != "" {
		discovery.apiVersion = strings.Trim(strings.TrimSpace(apiVersion), "/")
	}
	if rateLimit > 0 {
		discovery.rateLimit = rateLimit
	}
	discovery.apiContact = strings.TrimSpace(apiContact)
	if discovery.apiContact == "" {
		discovery.apiContact = "https://github.com/apimgr/jokes/issues"
	}
	discovery.securityContact = strings.TrimSpace(securityContact)
	discovery.reportURL = strings.TrimSpace(reportURL)
	if discovery.reportURL == "" {
		discovery.reportURL = "https://github.com/apimgr/jokes/security/advisories/new"
	}
	discovery.expires = expires
}

// SetLLMSConfig updates llms.txt settings with an isolated section snapshot.
func SetLLMSConfig(includeEndpoints, includeSchemas bool, sections []LLMSSection) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	discovery.llmsIncludeEndpoints = includeEndpoints
	discovery.llmsIncludeSchemas = includeSchemas
	discovery.llmsCustomSections = append([]LLMSSection(nil), sections...)
}

// SetGPCJSONEnabled controls whether the optional GPC discovery document exists.
func SetGPCJSONEnabled(enabled bool) {
	discoveryMu.Lock()
	discovery.gpcEnabled = enabled
	discoveryMu.Unlock()
}

// SetCLIMinimumVersion sets the minimum client version announced during discovery.
func SetCLIMinimumVersion(version string) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	discovery.cliMinimumVersion = strings.TrimSpace(version)
}

// SetDiscoveryRoutes snapshots the route table used to generate llms.txt and
// the public-page sitemap.
func SetDiscoveryRoutes(routes []DiscoveryRoute) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	discoveryRoutes = append([]DiscoveryRoute(nil), routes...)
}

// SetRobotsRules configures the generated crawler directives and sitemap
// filter. An empty allow list restores the required default rules.
func SetRobotsRules(allow, deny []string) {
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	if len(allow) == 0 {
		allow = []string{"/", "/api"}
	}
	robotsAllow = cleanRules(allow)
	robotsDeny = cleanRules(deny)
}

// SetSitemapMaxURLs limits each generated sitemap file to the configured
// protocol maximum. Values outside the supported range use the default.
func SetSitemapMaxURLs(limit int) {
	if limit < 1 || limit > 50000 {
		limit = 50000
	}
	discoveryMu.Lock()
	sitemapMaxURLs = limit
	discoveryMu.Unlock()
}

// SetSitemapLastModified supplies the build timestamp of the currently served
// page and embedded dataset; invalid or unknown build times are omitted.
func SetSitemapLastModified(value string) {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	lastModified := ""
	if err == nil {
		lastModified = parsed.UTC().Format("2006-01-02")
	}
	discoveryMu.Lock()
	sitemapLastModified = lastModified
	discoveryMu.Unlock()
}

func cleanRules(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "//") && !strings.ContainsAny(value, "\r\n") {
			out = append(out, value)
		}
	}
	return out
}

// BuildURL resolves a public absolute URL from the request and trusted
// deployment configuration. The request path must be an origin-relative path.
func BuildURL(request *http.Request, requestPath string) string {
	urlConfigMu.RLock()
	config := urlResolutionConfig{
		domain: urlConfig.domain, trustedProxies: append([]string(nil), urlConfig.trustedProxies...),
		baseURL:       urlConfig.baseURL,
		listenAddress: urlConfig.listenAddress, listenPort: urlConfig.listenPort,
		httpPort: urlConfig.httpPort, httpsPort: urlConfig.httpsPort,
		publicIPv4: urlConfig.publicIPv4, publicIPv6: urlConfig.publicIPv6,
		onionAddress: urlConfig.onionAddress, i2pAddress: urlConfig.i2pAddress,
	}
	urlConfigMu.RUnlock()

	domains := configuredDomains(config.domain)
	proto, host, hostPort := "http", "", ""
	trusted := request != nil && isTrustedProxy(request.RemoteAddr, config)
	if request != nil {
		if request.TLS != nil {
			proto = "https"
		}
		requestHost, requestPort := splitHostPort(request.Host)
		if requestHost != "" && requestHost == config.onionAddress {
			host, proto = config.onionAddress, "http"
		} else if requestHost != "" && requestHost == config.i2pAddress {
			host, proto = config.i2pAddress, "http"
		} else {
			if trusted {
				for _, header := range []string{"X-Forwarded-Host", "X-Real-Host", "X-Original-Host"} {
					if forwardedHost, forwardedPort := splitHostPort(firstHeaderValue(request.Header.Get(header))); forwardedHost != "" {
						host, hostPort = forwardedHost, forwardedPort
						break
					}
				}
				for _, header := range []string{"X-Forwarded-Proto", "X-Forwarded-Ssl", "X-Url-Scheme"} {
					value := strings.ToLower(firstHeaderValue(request.Header.Get(header)))
					switch {
					case header == "X-Forwarded-Ssl" && value == "on":
						proto = "https"
					case header != "X-Forwarded-Ssl" && (value == "http" || value == "https"):
						proto = value
					}
					if value == "http" || value == "https" || header == "X-Forwarded-Ssl" && value == "on" {
						break
					}
				}
				if value := firstHeaderValue(request.Header.Get("X-Forwarded-Port")); validPort(value) {
					hostPort = value
				}
			}
			ownHost := hostAllowed(requestHost, domains) || len(domains) == 0 && selfIdentityHost(requestHost)
			if !ownHost && validHostname(requestHost) {
				ownHost = IsCustomDomainAcceptedForRequest(requestHost, request)
			}
			if host == "" && validHostname(requestHost) && ownHost {
				host, hostPort = requestHost, requestPort
			}
		}
	}

	if host == "" {
		host = resolveStaticURLHost(config, systemHostname(), os.Getenv("HOSTNAME"))
	}
	if host == "" {
		return ""
	}

	if trusted && request != nil && hostPort == "" {
		if forwardedPort := firstHeaderValue(request.Header.Get("X-Forwarded-Port")); validPort(forwardedPort) {
			hostPort = forwardedPort
		}
	}
	if hostPort == "" && request != nil {
		_, hostPort = splitHostPort(request.Host)
	}
	if hostPort == "" {
		if proto == "https" && config.httpsPort != "" {
			hostPort = config.httpsPort
		} else if proto == "http" && config.httpPort != "" {
			hostPort = config.httpPort
		} else {
			hostPort = config.listenPort
		}
	}
	if !validPort(hostPort) || proto == "http" && hostPort == "80" || proto == "https" && hostPort == "443" {
		hostPort = ""
	}
	if proto != "http" && proto != "https" {
		proto = "http"
	}

	requestedURL, err := url.ParseRequestURI(safeURLPath(requestPath))
	if err != nil {
		requestedURL = &url.URL{Path: "/"}
	}
	prefix := requestBaseURLPrefix(request, config)
	if safePrefix(prefix) && prefix != "/" && requestedURL.Path != prefix && !strings.HasPrefix(requestedURL.Path, strings.TrimSuffix(prefix, "/")+"/") {
		requestedURL.Path = strings.TrimSuffix(prefix, "/") + "/" + strings.TrimPrefix(requestedURL.Path, "/")
	}
	urlHost := host
	if strings.Contains(host, ":") {
		urlHost = "[" + host + "]"
	}
	if hostPort != "" {
		urlHost = net.JoinHostPort(host, hostPort)
	}
	requestedURL.Scheme = proto
	requestedURL.Host = urlHost
	requestedURL.User = nil
	return requestedURL.String()
}

func resolveStaticURLHost(config urlResolutionConfig, hostname, environmentHostname string) string {
	if host := primaryDomain(configuredDomains(config.domain)); host != "" {
		return host
	}
	for _, candidate := range []string{hostname, environmentHostname} {
		if validHostname(candidate) {
			return strings.ToLower(strings.TrimSpace(candidate))
		}
	}
	if config.publicIPv6 != "" {
		return config.publicIPv6
	}
	return config.publicIPv4
}

func systemHostname() string {
	hostname, _ := os.Hostname()
	return hostname
}

// TrustedForwardedOrigin returns an origin reported by a configured trusted
// proxy. When the proxy omits its scheme, HTTPS is the safe learned default.
func TrustedForwardedOrigin(request *http.Request) (string, bool) {
	if request == nil {
		return "", false
	}
	urlConfigMu.RLock()
	config := urlResolutionConfig{
		trustedProxies: append([]string(nil), urlConfig.trustedProxies...),
		listenAddress:  urlConfig.listenAddress,
	}
	urlConfigMu.RUnlock()
	if !isTrustedProxy(request.RemoteAddr, config) {
		return "", false
	}
	host, port := splitHostPort(firstHeaderValue(request.Header.Get("X-Forwarded-Host")))
	if host == "" || !validHostname(host) {
		return "", false
	}
	scheme := strings.ToLower(firstHeaderValue(request.Header.Get("X-Forwarded-Proto")))
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	if forwardedPort := firstHeaderValue(request.Header.Get("X-Forwarded-Port")); validPort(forwardedPort) {
		port = forwardedPort
	}
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return scheme + "://" + strings.ToLower(host), true
}

func safeURLPath(pathValue string) string {
	if pathValue == "" {
		return "/"
	}
	parsed, err := url.ParseRequestURI(pathValue)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") {
		return "/"
	}
	parsed.Path = strings.ReplaceAll(parsed.Path, "\\", "/")
	return parsed.RequestURI()
}

func safePublicRequestURI(pathValue string) string {
	parsed, err := url.ParseRequestURI(safeURLPath(pathValue))
	if err != nil {
		return "/"
	}
	query := parsed.Query()
	for key := range query {
		switch strings.ToLower(key) {
		case "token", "session", "code", "key", "password", "secret", "auth", "pwd", "api_key", "apikey", "access_token", "refresh_token":
			query[key] = []string{"[redacted]"}
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.RequestURI()
}

func safePrefix(value string) bool {
	if value == "" || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.Contains(value, "//") || strings.ContainsAny(value, "\\?#\r\n") {
		return false
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(decoded, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

func requestBaseURLPrefix(request *http.Request, config urlResolutionConfig) string {
	prefix := config.baseURL
	if !safePrefix(prefix) {
		prefix = "/"
	}
	if forwarded, ok := trustedForwardedBaseURLPrefix(request, config); ok {
		return forwarded
	}
	return prefix
}

func trustedForwardedBaseURLPrefix(request *http.Request, config urlResolutionConfig) (string, bool) {
	if request == nil || !isTrustedProxy(request.RemoteAddr, config) {
		return "", false
	}
	for _, header := range []string{"X-Forwarded-Prefix", "X-Forwarded-Path", "X-Script-Name"} {
		candidate := firstHeaderValue(request.Header.Get(header))
		if candidate == "" {
			continue
		}
		if !safePrefix(candidate) {
			return "", false
		}
		if candidate != "/" {
			candidate = strings.TrimSuffix(candidate, "/")
		}
		return candidate, true
	}
	return "", false
}

func firstHeaderValue(value string) string {
	value = strings.TrimSpace(strings.Split(value, ",")[0])
	if strings.ContainsAny(value, "\r\n") {
		return ""
	}
	return value
}

func splitHostPort(value string) (string, string) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\r\n/@\\") {
		return "", ""
	}
	host, port, err := net.SplitHostPort(value)
	if err == nil {
		host = strings.Trim(host, "[]")
		if validHostname(host) && validPort(port) {
			return strings.ToLower(host), port
		}
		return "", ""
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		value = strings.Trim(value, "[]")
	}
	if strings.Count(value, ":") > 1 {
		if net.ParseIP(value) != nil {
			return strings.ToLower(value), ""
		}
		return "", ""
	}
	if net.ParseIP(value) != nil || validHostname(value) {
		return strings.ToLower(value), ""
	}
	return "", ""
}

func validHostname(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || len(host) > 253 || strings.ContainsAny(host, "\r\n/@\\%") {
		return false
	}
	if net.ParseIP(strings.Trim(host, "[]")) != nil {
		return true
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			lowercase := r >= 'a' && r <= 'z'
			digit := r >= '0' && r <= '9'
			if !lowercase && !digit && r != '-' {
				return false
			}
		}
	}
	return true
}

func validPort(port string) bool {
	value, err := strconv.Atoi(port)
	return err == nil && value > 0 && value <= 65535
}

func configuredDomains(value string) []string {
	var result []string
	for _, domain := range strings.Split(value, ",") {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if validHostname(domain) {
			result = append(result, strings.TrimSuffix(domain, "."))
		}
	}
	return result
}

func primaryDomain(domains []string) string {
	if len(domains) > 0 {
		return domains[0]
	}
	return ""
}

func hostAllowed(host string, domains []string) bool {
	if len(domains) == 0 {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, domain := range domains {
		if host == domain {
			return true
		}
	}
	for _, domain := range domains {
		if strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

func selfIdentityHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" || host == "localhost" {
		return false
	}
	if hostname, err := os.Hostname(); err == nil && strings.EqualFold(host, strings.TrimSuffix(strings.TrimSpace(hostname), ".")) {
		return true
	}
	if hostname := strings.TrimSuffix(strings.TrimSpace(os.Getenv("HOSTNAME")), "."); hostname != "" && strings.EqualFold(host, hostname) {
		return true
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return false
	}
	for _, iface := range interfaces {
		addresses, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, address := range addresses {
			var ip net.IP
			switch value := address.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ip != nil && strings.EqualFold(host, ip.String()) && !ip.IsLoopback() {
				return true
			}
		}
	}
	return false
}

// IsOwnOrigin reports whether origin belongs to this server's configured or
// DNS-verified own-origin set for the request's effective scheme and port.
func IsOwnOrigin(request *http.Request, origin string) bool {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	current, err := url.Parse(BuildURL(request, "/"))
	if err != nil || !strings.EqualFold(parsed.Scheme, current.Scheme) {
		return false
	}
	if strings.EqualFold(parsed.Host, current.Host) {
		return true
	}
	if effectiveURLPort(parsed) != effectiveURLPort(current) {
		return false
	}
	urlConfigMu.RLock()
	domains := configuredDomains(urlConfig.domain)
	urlConfigMu.RUnlock()
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if hostAllowed(host, domains) || len(domains) == 0 && selfOriginIdentityHost(host) {
		return true
	}
	if IsCustomDomainAcceptedForRequest(host, request) {
		return true
	}
	forwarded, trusted := TrustedForwardedOrigin(request)
	return trusted && strings.EqualFold(forwarded, strings.ToLower(parsed.Scheme+"://"+parsed.Host))
}

func selfOriginIdentityHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.IsLoopback() {
		return true
	}
	urlConfigMu.RLock()
	overlay := host == urlConfig.onionAddress || host == urlConfig.i2pAddress
	urlConfigMu.RUnlock()
	return overlay || selfIdentityHost(host)
}

func effectiveURLPort(value *url.URL) string {
	if value.Port() != "" {
		return value.Port()
	}
	if strings.EqualFold(value.Scheme, "https") {
		return "443"
	}
	return "80"
}

func isTrustedProxy(remoteAddress string, config urlResolutionConfig) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddress))
	if err != nil {
		host = strings.Trim(remoteAddress, "[]")
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	ip = normalizeIP(ip)
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() {
		return true
	}
	if listenIP := net.ParseIP(strings.Trim(config.listenAddress, "[]")); listenIP != nil {
		if listenIP.To4() != nil && ip.To4() != nil {
			mask := net.CIDRMask(24, 32)
			if listenIP.Mask(mask).Equal(ip.Mask(mask)) {
				return true
			}
		} else if listenIP.To4() == nil && ip.To4() == nil {
			mask := net.CIDRMask(64, 128)
			if listenIP.Mask(mask).Equal(ip.Mask(mask)) {
				return true
			}
		}
	}
	for _, rule := range cachedTrustedProxyRules(config.trustedProxies) {
		rule = strings.TrimSpace(rule)
		if parsed := net.ParseIP(rule); parsed != nil && normalizeIP(parsed).Equal(ip) {
			return true
		}
		_, network, err := net.ParseCIDR(rule)
		if err == nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

func refreshTrustedProxyRules(rules []string) {
	trustedProxyCacheMu.Lock()
	defer trustedProxyCacheMu.Unlock()
	trustedProxyNames = append([]string(nil), rules...)
	trustedProxyRules = make([]string, 0, len(rules))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, rule := range rules {
		rule = strings.TrimSpace(rule)
		if net.ParseIP(rule) != nil {
			trustedProxyRules = append(trustedProxyRules, rule)
			continue
		}
		if _, _, err := net.ParseCIDR(rule); err == nil {
			trustedProxyRules = append(trustedProxyRules, rule)
			continue
		}
		if !validHostname(rule) {
			continue
		}
		addresses, err := net.DefaultResolver.LookupIPAddr(ctx, rule)
		if err != nil {
			continue
		}
		for _, address := range addresses {
			trustedProxyRules = append(trustedProxyRules, address.IP.String())
		}
	}
	trustedProxyExpires = time.Now().Add(5 * time.Minute)
}

func cachedTrustedProxyRules(configured []string) []string {
	trustedProxyCacheMu.Lock()
	defer trustedProxyCacheMu.Unlock()
	if time.Now().Before(trustedProxyExpires) && sameStringSlice(trustedProxyNames, configured) {
		return append([]string(nil), trustedProxyRules...)
	}
	trustedProxyNames = append([]string(nil), configured...)
	trustedProxyRules = make([]string, 0, len(configured))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, rule := range configured {
		rule = strings.TrimSpace(rule)
		if net.ParseIP(rule) != nil {
			trustedProxyRules = append(trustedProxyRules, rule)
			continue
		}
		if _, _, err := net.ParseCIDR(rule); err == nil {
			trustedProxyRules = append(trustedProxyRules, rule)
			continue
		}
		if !validHostname(rule) {
			continue
		}
		addresses, err := net.DefaultResolver.LookupIPAddr(ctx, rule)
		if err != nil {
			continue
		}
		for _, address := range addresses {
			trustedProxyRules = append(trustedProxyRules, address.IP.String())
		}
	}
	trustedProxyExpires = time.Now().Add(5 * time.Minute)
	return append([]string(nil), trustedProxyRules...)
}

func sameStringSlice(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func normalizeIP(ip net.IP) net.IP {
	if ipv4 := ip.To4(); ipv4 != nil {
		return ipv4
	}
	return ip
}

func securityExpiry(config discoveryConfig, now time.Time) time.Time {
	if !config.expires.IsZero() {
		return config.expires
	}
	return now.AddDate(1, 0, 0)
}
