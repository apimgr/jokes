package geoip

import (
	"log"
	"net"
	"net/http"
	"sync"

	"github.com/apimgr/jokes/src/server"
)

// LookupReader supplies the country record used by request filtering.
type LookupReader interface {
	Lookup(net.IP) (Record, error)
}

// Middleware applies country blocking after earlier rate-limit middleware and fails open on lookup errors.
func Middleware(manager LookupReader, configured func() (enabled bool, denyCountries, allowCountries []string), allowlisted func(net.IP) bool) func(http.Handler) http.Handler {
	var lookupWarning sync.Once
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if configured == nil {
				next.ServeHTTP(w, r)
				return
			}
			enabled, denyCountries, allowCountries := configured()
			if !enabled || manager == nil {
				next.ServeHTTP(w, r)
				return
			}
			ip := server.ResolveClientIP(r)
			if IsPrivateIP(ip) || allowlisted != nil && allowlisted(ip) {
				next.ServeHTTP(w, r)
				return
			}
			record, err := manager.Lookup(ip)
			if err != nil {
				lookupWarning.Do(func() { log.Printf("WARN GeoIP lookup unavailable; continuing without country decision") })
				next.ServeHTTP(w, r)
				return
			}
			if ShouldBlock(record.CountryCode, denyCountries, allowCountries) {
				if err := server.RecordSecurityEvent(r, "security.country_blocked", map[string]any{"country_code": record.CountryCode}); err != nil {
					log.Printf("WARN audit append failed event=security.country_blocked")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"ok":false,"error":"FORBIDDEN","message":"Request blocked by country policy"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
