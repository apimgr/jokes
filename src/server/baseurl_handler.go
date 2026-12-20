package server

import (
	"net/http"
	"net/url"
	"strings"
)

// BaseURLHandler removes the configured or trusted proxy prefix before route
// dispatch. A proxy that already removed its advertised prefix may pass the
// unprefixed path through unchanged.
func BaseURLHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		urlConfigMu.RLock()
		config := urlResolutionConfig{
			trustedProxies: append([]string(nil), urlConfig.trustedProxies...),
			baseURL:        urlConfig.baseURL,
		}
		urlConfigMu.RUnlock()

		prefix := requestBaseURLPrefix(request, config)
		_, trustedForwarded := trustedForwardedBaseURLPrefix(request, config)
		if prefix != "/" {
			decodedPrefix, err := url.PathUnescape(prefix)
			if err == nil && (request.URL.Path == decodedPrefix || strings.HasPrefix(request.URL.Path, decodedPrefix+"/")) {
				request.URL.Path = strings.TrimPrefix(request.URL.Path, decodedPrefix)
				if request.URL.Path == "" {
					request.URL.Path = "/"
				}
				request.URL.RawPath = ""
			} else if !trustedForwarded {
				http.NotFound(writer, request)
				return
			}
		}
		next.ServeHTTP(writer, request)
	})
}
