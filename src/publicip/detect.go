package publicip

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

var lookupURLs = []string{
	"https://ifcfg.us/",
	"https://ifconfig.co/ip",
	"https://ifconfig.me/ip",
	"https://api.ipify.org/",
	"https://icanhazip.com/",
	"https://checkip.amazonaws.com/",
}

// Detect returns one public address per family. IPv6 interfaces are the
// fallback only when every external IPv6 lookup fails.
func Detect(ctx context.Context) (string, string, error) {
	type result struct {
		family string
		ip     string
	}
	results := make(chan result, 2)
	for _, family := range []string{"tcp4", "tcp6"} {
		go func(family string) {
			results <- result{family: family, ip: lookupFamily(ctx, family)}
		}(family)
	}
	ipv4, ipv6 := "", ""
	for range 2 {
		found := <-results
		if found.family == "tcp4" {
			ipv4 = found.ip
		} else {
			ipv6 = found.ip
		}
	}
	if ipv6 == "" {
		ipv6 = interfaceIPv6()
	}
	if ipv4 == "" && ipv6 == "" {
		return "", "", fmt.Errorf("public address lookup failed for IPv4 and IPv6")
	}
	return ipv4, ipv6, nil
}

func lookupFamily(ctx context.Context, network string) string {
	transport := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 15 * time.Second}).DialContext,
	}
	transport.DialContext = func(ctx context.Context, _, address string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, address)
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 4 * time.Second}
	return lookupEndpoints(ctx, network, lookupURLs, client)
}

func lookupEndpoints(ctx context.Context, network string, endpoints []string, client *http.Client) string {
	for _, endpoint := range endpoints {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		request.Header.Set("User-Agent", "jokes-public-ip/1")
		response, err := client.Do(request)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 128))
		_ = response.Body.Close()
		if readErr != nil || response.StatusCode != http.StatusOK {
			continue
		}
		if address := validPublicAddress(strings.TrimSpace(string(body)), network); address != "" {
			return address
		}
	}
	return ""
}

func validPublicAddress(value, network string) string {
	address, err := netip.ParseAddr(value)
	if err != nil || address.Is4In6() || !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() {
		return ""
	}
	if network == "tcp4" && !address.Is4() || network == "tcp6" && !address.Is6() {
		return ""
	}
	return address.String()
}

func interfaceIPv6() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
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
			if ip == nil || ip.To4() != nil {
				continue
			}
			if parsed, ok := netip.AddrFromSlice(ip); ok {
				if result := validPublicAddress(parsed.String(), "tcp6"); result != "" {
					return result
				}
			}
		}
	}
	return ""
}
