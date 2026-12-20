package route

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/ipblock"
	"github.com/go-chi/chi/v5"
)

func TestIPBlockMiddlewareHonorsAllowlistAndTemporaryBlocks(t *testing.T) {
	manager := ipblock.NewManager(nil)
	manager.Configure(
		[]ipblock.Entry{{CIDR: "192.0.2.1"}},
		[]ipblock.Entry{{CIDR: "192.0.2.0/24", Description: "configured block"}},
		ipblock.FloodSettings{},
	)
	if _, _, err := manager.BlockTemporary(t.Context(), "198.51.100.10", "request flood", time.Hour, time.Now()); err != nil {
		t.Fatalf("BlockTemporary() error = %v", err)
	}
	SetIPBlockManager(manager)
	t.Cleanup(func() { SetIPBlockManager(nil) })

	router := chi.NewRouter()
	router.Use(IPBlockMiddleware())
	router.Get("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	for _, test := range []struct {
		name string
		ip   string
		want int
	}{
		{name: "allowlisted address bypasses permanent CIDR", ip: "192.0.2.1:1234", want: http.StatusNoContent},
		{name: "non-allowlisted address matches permanent CIDR", ip: "192.0.2.2:1234", want: http.StatusForbidden},
		{name: "temporary database block is enforced", ip: "198.51.100.10:1234", want: http.StatusForbidden},
		{name: "unblocked address proceeds", ip: "203.0.113.7:1234", want: http.StatusNoContent},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/", nil)
			request.RemoteAddr = test.ip
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("GET / from %s status = %d, want %d", test.ip, response.Code, test.want)
			}
		})
	}
}

func TestRequestFloodMiddlewareCountsRateLimitedRequests(t *testing.T) {
	previousPolicy, _ := currentRateLimitPolicy()
	rateLimitAllowlist.RLock()
	previousAllowlist := make([]string, 0, len(rateLimitAllowlist.prefixes))
	for _, prefix := range rateLimitAllowlist.prefixes {
		previousAllowlist = append(previousAllowlist, prefix.String())
	}
	rateLimitAllowlist.RUnlock()
	SetRateLimitPolicy(RateLimitPolicy{
		ReadRequests: 1, ReadWindow: time.Minute,
		WriteRequests: 10, WriteWindow: time.Minute,
		HealthRequests: 10, HealthWindow: time.Minute,
		StrictRequests: 1, StrictWindow: time.Minute,
		AuthFailures: 5, AuthFailureWindow: time.Minute,
		GlobalBurst: 100, GlobalWindow: time.Minute,
	})
	SetRateLimitAllowlist(nil)
	manager := ipblock.NewManager(nil)
	manager.Configure(nil, nil, ipblock.FloodSettings{AutoBlock: true, Multiplier: 2, Window: time.Minute, BlockDuration: time.Hour})
	var floodEvents int
	manager.SetCallbacks(nil, nil, func(ipblock.FloodEvent) { floodEvents++ })
	SetIPBlockManager(manager)
	t.Cleanup(func() {
		SetIPBlockManager(nil)
		SetRateLimitPolicy(previousPolicy)
		SetRateLimitAllowlist(previousAllowlist)
	})

	router := chi.NewRouter()
	router.Use(RequestFloodMiddleware(), apiRateLimit(120, time.Minute))
	router.Get("/read", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for index, want := range []int{http.StatusNoContent, http.StatusTooManyRequests, http.StatusTooManyRequests} {
		request := httptest.NewRequest(http.MethodGet, "/read", nil)
		request.RemoteAddr = "198.51.100.77:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != want {
			t.Fatalf("request %d status = %d, want %d", index+1, response.Code, want)
		}
	}
	if floodEvents != 1 {
		t.Fatalf("flood events = %d, want one after counting 429 requests", floodEvents)
	}
	if _, blocked := manager.IsBlocked("198.51.100.77"); !blocked {
		t.Fatal("flood did not persist a temporary block after counted 429 requests")
	}
}
