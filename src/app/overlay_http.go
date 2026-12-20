package app

import (
	"net/http"
	"strings"

	"github.com/apimgr/jokes/src/server"
)

// overlayBackendHandler prevents routes gated by the immediate TCP peer from
// treating a local Tor or I2P forwarding process as the operator's loopback.
func overlayBackendHandler(next http.Handler, network string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/server/tor" || strings.HasPrefix(request.URL.Path, "/server/tor/") {
			http.NotFound(writer, request)
			return
		}
		request = server.WithOverlayNetwork(request, network)
		next.ServeHTTP(writer, request)
	})
}
