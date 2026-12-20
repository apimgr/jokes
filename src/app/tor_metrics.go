package app

import (
	"net/http"

	"github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/server"
)

func torRequestMetricsMiddleware(recorder *metrics.Metrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if server.OverlayRequestKind(r.Host) == "tor" {
				recorder.RecordTorRequest()
			}
			next.ServeHTTP(w, r)
		})
	}
}
