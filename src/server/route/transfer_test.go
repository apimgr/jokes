package route

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestTransferConcurrencyMiddlewareRejectsExcessClientRequests(t *testing.T) {
	previousLimit := int(maxTransfersPerClient.Load())
	rateLimitAllowlist.RLock()
	previousAllowlist := append([]netip.Prefix(nil), rateLimitAllowlist.prefixes...)
	rateLimitAllowlist.RUnlock()
	SetMaxTransfersPerClient(1)
	SetRateLimitAllowlist(nil)
	t.Cleanup(func() {
		SetMaxTransfersPerClient(previousLimit)
		entries := make([]string, 0, len(previousAllowlist))
		for _, prefix := range previousAllowlist {
			entries = append(entries, prefix.String())
		}
		SetRateLimitAllowlist(entries)
	})
	started := make(chan struct{})
	release := make(chan struct{})
	handler := TransferConcurrencyMiddleware(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		writer.WriteHeader(http.StatusNoContent)
	}))
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		request := httptest.NewRequest(http.MethodGet, "/download", nil)
		request.RemoteAddr = "192.0.2.10:1234"
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first transfer did not start")
	}
	second := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/download", nil)
	request.RemoteAddr = "192.0.2.10:5678"
	handler.ServeHTTP(second, request)
	if second.Code != http.StatusTooManyRequests || second.Header().Get("Retry-After") == "" {
		t.Fatalf("excess transfer response = %d, Retry-After %q", second.Code, second.Header().Get("Retry-After"))
	}
	close(release)
	<-firstDone
}
