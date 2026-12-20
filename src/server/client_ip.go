package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

var clientIPHeader = "auto"

// SetClientIPHeader selects the trusted proxy header used by ResolveClientIP.
func SetClientIPHeader(header string) {
	header = strings.TrimSpace(header)
	if header == "" {
		header = "auto"
	}
	urlConfigMu.Lock()
	clientIPHeader = strings.ToLower(header)
	urlConfigMu.Unlock()
}

// ResolveClientIP returns a normalized client address. Forwarding headers are
// considered only when the original TCP peer is a configured trusted proxy.
func ResolveClientIP(request *http.Request) net.IP {
	if request == nil {
		return nil
	}
	peer, ok := normalizeClientAddress(request.RemoteAddr)
	if !ok {
		return nil
	}
	urlConfigMu.RLock()
	config := urlResolutionConfig{trustedProxies: append([]string(nil), urlConfig.trustedProxies...), listenAddress: urlConfig.listenAddress}
	header := clientIPHeader
	urlConfigMu.RUnlock()
	if !isTrustedProxy(request.RemoteAddr, config) {
		return net.ParseIP(peer.String())
	}
	for _, name := range clientIPHeaderCandidates(header) {
		values := request.Header.Values(name)
		if len(values) == 0 {
			continue
		}
		if name != "X-Forwarded-For" && name != "Forwarded" {
			for _, value := range values {
				if address, valid := normalizeClientAddress(value); valid {
					return net.ParseIP(address.String())
				}
			}
			continue
		}
		var hops []string
		for _, value := range values {
			for _, item := range splitForwardingList(value) {
				if name == "Forwarded" {
					item = forwardedForValue(item)
				}
				hops = append(hops, item)
			}
		}
		if len(hops) > 32 {
			hops = hops[len(hops)-32:]
		}
		nearest := peer
		validHop := false
		for index := len(hops) - 1; index >= 0; index-- {
			address, valid := normalizeClientAddress(hops[index])
			if !valid {
				break
			}
			validHop = true
			nearest = address
			if !isTrustedProxy(address.String(), config) {
				break
			}
		}
		if validHop {
			return net.ParseIP(nearest.String())
		}
	}
	return net.ParseIP(peer.String())
}

func splitForwardingList(value string) []string {
	parts := make([]string, 0, strings.Count(value, ",")+1)
	start := 0
	quoted, escaped := false, false
	for index, character := range value {
		if escaped {
			escaped = false
			continue
		}
		if quoted && character == '\\' {
			escaped = true
			continue
		}
		if character == '"' {
			quoted = !quoted
			continue
		}
		if character == ',' && !quoted {
			parts = append(parts, value[start:index])
			start = index + 1
		}
	}
	return append(parts, value[start:])
}

func clientIPHeaderCandidates(configured string) []string {
	if configured != "" && configured != "auto" {
		return []string{http.CanonicalHeaderKey(configured)}
	}
	return []string{"X-Forwarded-For", "Forwarded", "CF-Connecting-IP", "True-Client-IP", "X-Real-IP", "X-Client-IP"}
}

func forwardedForValue(element string) string {
	for _, parameter := range strings.Split(element, ";") {
		key, value, found := strings.Cut(strings.TrimSpace(parameter), "=")
		if found && strings.EqualFold(strings.TrimSpace(key), "for") {
			value = strings.TrimSpace(value)
			if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
				value = value[1 : len(value)-1]
			}
			return value
		}
	}
	return ""
}

func normalizeClientAddress(value string) (netip.Addr, bool) {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "unknown") || strings.HasPrefix(value, "_") {
		return netip.Addr{}, false
	}
	value = strings.Trim(value, `"`)
	if parsed, err := netip.ParseAddr(value); err == nil {
		return parsed.WithZone("").Unmap(), true
	}
	if address, err := netip.ParseAddrPort(value); err == nil {
		return address.Addr().WithZone("").Unmap(), true
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		if address, parseErr := netip.ParseAddr(strings.Trim(host, "[]")); parseErr == nil {
			return address.WithZone("").Unmap(), true
		}
	}
	if strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		if address, err := netip.ParseAddr(strings.Trim(value, "[]")); err == nil {
			return address.WithZone("").Unmap(), true
		}
	}
	return netip.Addr{}, false
}
