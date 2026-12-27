package server

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/apimgr/jokes/src/config"
)

func TestRequestLimitRejectsOverflowAndReloads(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	limits := config.RequestLimitsConfig{MaxActiveRequests: 1}
	srv := NewHTTPServer(":0", handler, nil, limits)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	<-started
	second := httptest.NewRecorder()
	srv.Handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/", nil))
	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Retry-After") != "1" {
		t.Fatalf("overflow response = %d, Retry-After %q", second.Code, second.Header().Get("Retry-After"))
	}
	WithRequestLimits(srv, config.RequestLimitsConfig{MaxActiveRequests: 2})
	thirdDone := make(chan struct{})
	go func() {
		defer close(thirdDone)
		srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	<-started
	once.Do(func() { close(release) })
	<-firstDone
	<-thirdDone
}
