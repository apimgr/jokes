package server

import (
	"context"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/paths"
	"golang.org/x/net/publicsuffix"
)

const (
	customDomainSuccessTTL = time.Hour
	customDomainFailureTTL = 5 * time.Minute
	customDomainLookupTTL  = 3 * time.Second
	customDomainCacheLimit = 4096
)

type customDomainCacheEntry struct {
	accepted bool
	expires  time.Time
}

var customDomainState = struct {
	sync.Mutex
	enabled bool
	max     int
	cache   map[string]customDomainCacheEntry
	lookup  func(context.Context, string) ([]net.IP, error)
	public  func() []net.IP
}{
	cache:  make(map[string]customDomainCacheEntry),
	lookup: lookupCustomDomainIPs,
	public: serverInterfaceIPs,
}

// ConfigureCustomDomains installs the runtime DNS validation policy.
func ConfigureCustomDomains(enabled bool, maximum int) {
	if maximum < 0 {
		maximum = 50
	}
	customDomainState.Lock()
	if customDomainState.enabled == enabled && customDomainState.max == maximum {
		customDomainState.Unlock()
		return
	}
	customDomainState.enabled = enabled
	customDomainState.max = maximum
	customDomainState.cache = make(map[string]customDomainCacheEntry)
	customDomainState.Unlock()
}

// IsCustomDomainAccepted validates a custom host for URL and TLS use.
func IsCustomDomainAccepted(host string) bool {
	host = normalizeCustomDomain(host)
	if !validCustomDomain(host) {
		return false
	}

	customDomainState.Lock()
	if !customDomainState.enabled {
		customDomainState.Unlock()
		return false
	}
	if cached, ok := customDomainState.cache[host]; ok && time.Now().Before(cached.expires) {
		customDomainState.Unlock()
		return cached.accepted
	}
	lookup := customDomainState.lookup
	public := customDomainState.public
	customDomainState.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), customDomainLookupTTL)
	addresses, err := lookup(ctx, host)
	cancel()
	accepted := err == nil && resolvesToPublicServer(addresses, public())
	ttl := customDomainSuccessTTL
	if !accepted {
		ttl = customDomainFailureTTL
	}

	customDomainState.Lock()
	defer customDomainState.Unlock()
	if !customDomainState.enabled {
		return false
	}
	if existing, ok := customDomainState.cache[host]; ok && time.Now().Before(existing.expires) {
		return existing.accepted
	}
	if accepted && customDomainState.max > 0 && acceptedCustomDomainCountLocked() >= customDomainState.max {
		accepted = false
		ttl = customDomainFailureTTL
		log.Printf("WARN custom domain rejected key=web.custom_domains.max host=%s", host)
	}
	if len(customDomainState.cache) >= customDomainCacheLimit {
		pruneCustomDomainCacheLocked(time.Now())
	}
	if len(customDomainState.cache) < customDomainCacheLimit {
		customDomainState.cache[host] = customDomainCacheEntry{accepted: accepted, expires: time.Now().Add(ttl)}
	}
	return accepted
}

// IsCustomDomainAcceptedForRequest excludes DNS-rebinding origins on direct
// connections whose local destination is private, loopback, or link-local.
func IsCustomDomainAcceptedForRequest(host string, request *http.Request) bool {
	if !IsCustomDomainAccepted(host) {
		return false
	}
	return request == nil || !requestUsesPrivateLocalAddress(request)
}

func acceptedCustomDomainCountLocked() int {
	now := time.Now()
	count := 0
	for host, entry := range customDomainState.cache {
		if now.After(entry.expires) {
			delete(customDomainState.cache, host)
			continue
		}
		if entry.accepted {
			count++
		}
	}
	return count
}

func pruneCustomDomainCacheLocked(now time.Time) {
	for host, entry := range customDomainState.cache {
		if now.After(entry.expires) {
			delete(customDomainState.cache, host)
		}
	}
}

func normalizeCustomDomain(host string) string {
	host, _ = splitHostPort(strings.TrimSpace(host))
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func validCustomDomain(host string) bool {
	if !validHostname(host) || net.ParseIP(host) != nil || !strings.Contains(host, ".") {
		return false
	}
	if host == "localhost" {
		return false
	}
	for _, suffix := range []string{
		"localhost", "test", "example", "invalid", "local", "lan", "internal", "home",
		"localdomain", "home.arpa", "intranet", "corp", "private", "onion", "i2p", "exit",
	} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return false
		}
	}
	projectName := strings.ToLower(strings.TrimSpace(paths.GetInternalName()))
	if projectName != "" && (host == projectName || strings.HasSuffix(host, "."+projectName)) {
		return false
	}
	suffix, icann := publicsuffix.PublicSuffix(host)
	if !icann {
		return false
	}
	if _, err := publicsuffix.EffectiveTLDPlusOne(host); err != nil {
		return false
	}
	return suffix != ""
}

func lookupCustomDomainIPs(ctx context.Context, host string) ([]net.IP, error) {
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addresses))
	for _, address := range addresses {
		ips = append(ips, address.IP)
	}
	return ips, nil
}

func resolvesToPublicServer(resolved, serverIPs []net.IP) bool {
	if len(resolved) == 0 || len(serverIPs) == 0 {
		return false
	}
	serverSet := make(map[string]struct{}, len(serverIPs))
	for _, address := range serverIPs {
		if isServerInterfaceIP(address) {
			serverSet[normalizeIP(address).String()] = struct{}{}
		}
	}
	matched := false
	for _, address := range resolved {
		_, ownInterface := serverSet[normalizeIP(address).String()]
		if !isPublicServerIP(address) && !ownInterface {
			return false
		}
		if ownInterface {
			matched = true
		}
	}
	return matched
}

func isPublicServerIP(address net.IP) bool {
	return address != nil && address.IsGlobalUnicast() && !address.IsPrivate() && !address.IsLoopback() && !address.IsLinkLocalUnicast()
}

func isServerInterfaceIP(address net.IP) bool {
	return address != nil && address.IsGlobalUnicast() && !address.IsLoopback() && !address.IsLinkLocalUnicast()
}

func serverInterfaceIPs() []net.IP {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var result []net.IP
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
			if isServerInterfaceIP(ip) {
				result = append(result, normalizeIP(ip))
			}
		}
	}
	return result
}

func requestUsesPrivateLocalAddress(request *http.Request) bool {
	address, ok := request.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok || address == nil {
		return false
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		host = address.String()
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip == nil || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()
}
