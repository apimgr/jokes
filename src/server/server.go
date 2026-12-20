package server

import (
	"crypto/tls"
	"net/http"

	"github.com/apimgr/jokes/src/config"
)

// NewHTTPServer applies the shared listener timeouts and header limit.
func NewHTTPServer(address string, handler http.Handler, tlsConfig *tls.Config, limits config.RequestLimitsConfig) *http.Server {
	return &http.Server{
		Addr: address, Handler: handler, TLSConfig: tlsConfig,
		ReadHeaderTimeout: limits.ReadTimeoutDuration(), ReadTimeout: limits.ReadTimeoutDuration(),
		WriteTimeout: limits.WriteTimeoutDuration(), IdleTimeout: limits.IdleTimeoutDuration(),
		MaxHeaderBytes: 1 << 20,
	}
}

// WithRequestLimits returns a fresh listener with the reloaded timeout values.
func WithRequestLimits(previous *http.Server, limits config.RequestLimitsConfig) *http.Server {
	if previous == nil {
		return nil
	}
	return &http.Server{
		Addr: previous.Addr, Handler: previous.Handler, TLSConfig: previous.TLSConfig,
		ReadHeaderTimeout: limits.ReadTimeoutDuration(), ReadTimeout: limits.ReadTimeoutDuration(),
		WriteTimeout: limits.WriteTimeoutDuration(), IdleTimeout: limits.IdleTimeoutDuration(),
		MaxHeaderBytes: previous.MaxHeaderBytes, ErrorLog: previous.ErrorLog,
	}
}
