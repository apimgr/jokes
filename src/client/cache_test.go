package main

import (
	"net/http"
	"net/url"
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
