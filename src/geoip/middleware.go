package geoip

import (
	"log"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/server"
)

// LookupReader supplies the country record used by request filtering.
type LookupReader interface {
	Lookup(net.IP) (Record, error)
}

// Middleware applies country blocking after earlier rate-limit middleware and fails open on lookup errors.
func Middleware(manager LookupReader, configured func() (enabled bool, denyCountries, allowCountries []string, unknownBehavior, torBehavior string, contentRestrictions map[string][]string), allowlisted func(net.IP) bool) func(http.Handler) http.Handler {
	var lookupWarning sync.Once
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if configured == nil {
				next.ServeHTTP(w, r)
				return
			}
			enabled, denyCountries, allowCountries, unknownBehavior, torBehavior, contentRestrictions := configured()
			if !enabled {
				next.ServeHTTP(w, r)
				return
			}
			isTorRequest := server.OverlayRequestKind(r.Host) == "tor"
			if isTorRequest {
				if torBehavior == "block" {
					if err := server.RecordSecurityEvent(r, "security.country_blocked", map[string]any{"country_code": ""}); err != nil {
						log.Printf("WARN audit append failed event=security.country_blocked")
					}
					writeCountryBlocked(w)
					return
				}
				if hasCountryDatabase(manager) {
					r = withContentRestrictions(w, r, contentRestrictions["TOR"])
				}
				next.ServeHTTP(w, r)
				return
			}
			if manager == nil {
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
			selector := strings.ToUpper(record.CountryCode)
			if selector == "" {
				selector = "UNKNOWN"
			}
			r = withContentRestrictions(w, r, contentRestrictions[selector])
			blocked := ShouldBlock(record.CountryCode, denyCountries, allowCountries) || record.CountryCode == "" && unknownBehavior == "block"
			if blocked {
				if err := server.RecordSecurityEvent(r, "security.country_blocked", map[string]any{"country_code": record.CountryCode}); err != nil {
					log.Printf("WARN audit append failed event=security.country_blocked")
				}
				writeCountryBlocked(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func hasCountryDatabase(manager LookupReader) bool {
	if manager == nil {
		return false
	}
	if databaseState, ok := manager.(interface{ HasDatabase(string) bool }); ok {
		return databaseState.HasDatabase("user-country.mmdb")
	}
	return true
}

func withContentRestrictions(writer http.ResponseWriter, request *http.Request, denied []string) *http.Request {
	if len(denied) == 0 {
		return request
	}
	writer.Header().Set("Cache-Control", "private, no-store")
	return server.WithGeoIPDeniedContentIDs(request, denied)
}

func writeCountryBlocked(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write([]byte(`{"ok":false,"error":"FORBIDDEN","message":"Request blocked by country policy"}`))
}
