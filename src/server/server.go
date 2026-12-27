package server

import (
	"crypto/tls"
	"net/http"
	"sync/atomic"

	"github.com/apimgr/jokes/src/config"
)

type requestLimitHandler struct {
	next   http.Handler
	active atomic.Int64
	limit  atomic.Int64
}

func (h *requestLimitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for {
		active := h.active.Load()
		if active >= h.limit.Load() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		if h.active.CompareAndSwap(active, active+1) {
			defer h.active.Add(-1)
			h.next.ServeHTTP(w, r)
			return
		}
	}
}

func limitHandler(handler http.Handler, limit int) *requestLimitHandler {
	if existing, ok := handler.(*requestLimitHandler); ok {
		existing.limit.Store(int64(limit))
		return existing
	}
	limited := &requestLimitHandler{next: handler}
	limited.limit.Store(int64(limit))
	return limited
}

// NewHTTPServer applies the shared listener timeouts and header limit.
func NewHTTPServer(address string, handler http.Handler, tlsConfig *tls.Config, limits config.RequestLimitsConfig) *http.Server {
	return &http.Server{
		Addr: address, Handler: limitHandler(handler, limits.MaxActiveRequestsValue()), TLSConfig: tlsConfig,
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
		Addr: previous.Addr, Handler: limitHandler(previous.Handler, limits.MaxActiveRequestsValue()), TLSConfig: previous.TLSConfig,
		ReadHeaderTimeout: limits.ReadTimeoutDuration(), ReadTimeout: limits.ReadTimeoutDuration(),
		WriteTimeout: limits.WriteTimeoutDuration(), IdleTimeout: limits.IdleTimeoutDuration(),
		MaxHeaderBytes: previous.MaxHeaderBytes, ErrorLog: previous.ErrorLog,
	}
}
