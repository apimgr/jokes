package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
)

func TestClientCacheKeyUsesEffectiveAuthorization(t *testing.T) {
	endpoint, err := url.Parse("https://example.test/api/v1/jokes/all")
	if err != nil {
		t.Fatal(err)
	}
	first, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := http.NewRequest(http.MethodGet, endpoint.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	first.Header.Set("Authorization", "Bearer own_first")
	second.Header.Set("Authorization", "Bearer own_second")
	if clientCachePath(first) == clientCachePath(second) {
		t.Fatal("different effective tokens shared a response-cache key")
	}
	second.Header.Set("Authorization", first.Header.Get("Authorization"))
	if clientCachePath(first) != clientCachePath(second) {
		t.Fatal("same request and token produced different response-cache keys")
	}
}

func TestClientResponseCacheZeroExpiryBypassesStorage(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(writer, "response")
	}))
	defer server.Close()

	cfg := defaultClientConfig()
	cfg.Cache.ResponseExpiry = "0"
	for range 2 {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := doClientRequest(request.Context(), server.Client(), request, 0, 0, cfg)
		if err != nil {
			t.Fatalf("doClientRequest() error = %v", err)
		}
		_ = response.Body.Close()
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("requests = %d, want 2 when response caching is disabled", got)
	}
}

func TestClientResponseCacheUsesHTTPFreshnessAndRequestVariants(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		writer.Header().Set("Cache-Control", "max-age=60")
		_, _ = fmt.Fprint(writer, request.Header.Get("Accept-Language"))
	}))
	defer server.Close()

	cfg := defaultClientConfig()
	for _, language := range []string{"en", "en", "fr"} {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Accept-Language", language)
		response, err := doClientRequest(request.Context(), server.Client(), request, 0, 0, cfg)
		if err != nil {
			t.Fatalf("doClientRequest() error = %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != language {
			t.Fatalf("response body = %q, err = %v", body, err)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("network requests = %d, want 2 for two request variants", got)
	}
}

func TestClientResponseCacheRevalidatesExpiredEntries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			writer.Header().Set("Cache-Control", "max-age=0")
			writer.Header().Set("ETag", `"fixture-v1"`)
			_, _ = fmt.Fprint(writer, "cached answer")
			return
		}
		if request.Header.Get("If-None-Match") != `"fixture-v1"` {
			t.Errorf("If-None-Match = %q", request.Header.Get("If-None-Match"))
		}
		writer.Header().Set("Cache-Control", "max-age=60")
		writer.WriteHeader(http.StatusNotModified)
	}))
	defer server.Close()

	cfg := defaultClientConfig()
	for range 3 {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := doClientRequest(request.Context(), server.Client(), request, 0, 0, cfg)
		if err != nil {
			t.Fatalf("doClientRequest() error = %v", err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || string(body) != "cached answer" {
			t.Fatalf("response body = %q, err = %v", body, err)
		}
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("network requests = %d, want initial fetch plus one revalidation", got)
	}
}

func TestClientMutationInvalidatesServerAndTokenCacheEntries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests.Add(1)
		if request.Method == http.MethodGet {
			writer.Header().Set("Cache-Control", "max-age=60")
			_, _ = fmt.Fprint(writer, "answer")
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	cfg := defaultClientConfig()
	newRequest := func(method string) *http.Request {
		request, err := http.NewRequestWithContext(context.Background(), method, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer cache-test")
		return request
	}
	first, err := doClientRequest(context.Background(), server.Client(), newRequest(http.MethodGet), 0, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = first.Body.Close()
	mutation, err := doClientRequest(context.Background(), server.Client(), newRequest(http.MethodPost), 0, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = mutation.Body.Close()
	second, err := doClientRequest(context.Background(), server.Client(), newRequest(http.MethodGet), 0, 0, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = second.Body.Close()
	if got := requests.Load(); got != 3 {
		t.Fatalf("network requests = %d, want 3 after mutation invalidates cached GET", got)
	}
}

func TestClientResponseCacheDoesNotStoreNoStoreResponses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		writer.Header().Set("Cache-Control", "private, no-store")
		_, _ = fmt.Fprint(writer, "private")
	}))
	defer server.Close()

	cfg := defaultClientConfig()
	for range 2 {
		request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := doClientRequest(request.Context(), server.Client(), request, 0, 0, cfg)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("network requests = %d, want 2 for no-store", got)
	}
	entries, err := os.ReadDir(clientHTTPCacheDir())
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("cache files = %d, want none", len(entries))
	}
}
