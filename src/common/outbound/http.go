// Package outbound selects the server's configured outbound HTTP route.
package outbound

import (
	"errors"
	"net/http"
	"sync"
)

var torRoute = struct {
	sync.RWMutex
	enabled  bool
	provider func() *http.Client
}{}

// SetTorRoute configures the shared server-side Tor transport provider.
func SetTorRoute(enabled bool, provider func() *http.Client) {
	torRoute.Lock()
	torRoute.enabled = enabled
	torRoute.provider = provider
	torRoute.Unlock()
}

// Client returns base for direct mode or a copy routed through Tor when enabled.
// A missing Tor transport is an error; it never falls back to clearnet.
func Client(base *http.Client) (*http.Client, error) {
	torRoute.RLock()
	enabled, provider := torRoute.enabled, torRoute.provider
	torRoute.RUnlock()
	if base == nil {
		base = http.DefaultClient
	}
	if !enabled {
		return base, nil
	}
	if provider == nil {
		return nil, errors.New("tor outbound network is unavailable")
	}
	torClient := provider()
	if torClient == nil || torClient.Transport == nil {
		return nil, errors.New("tor outbound network is unavailable")
	}
	client := *base
	client.Transport = torClient.Transport
	return &client, nil
}
