package urlutil

import (
	"context"
	"testing"
)

func TestValidateRemoteURLBlocksUnsafeTargets(t *testing.T) {
	config := DefaultFetchRemoteImageConfig()
	for _, value := range []string{
		"http://example.com/logo.png",
		"https://127.0.0.1/logo.png",
		"https://localhost/logo.png",
		"https://image.local/logo.png",
		"https://user:pass@example.com/logo.png",
	} {
		if err := ValidateRemoteURL(context.Background(), value, config); err == nil {
			t.Errorf("ValidateRemoteURL(%q) accepted an unsafe target", value)
		}
	}
}

func TestNormalizeFetchConfigUsesSecureDefaults(t *testing.T) {
	got := normalizeFetchConfig(FetchRemoteImageConfig{})
	if got.MaxSize != 10*1024*1024 || len(got.AllowedSchemes) != 1 || got.AllowedSchemes[0] != "https" || !isAllowedType("image/png", got.AllowedTypes) {
		t.Fatalf("normalized fetch config = %+v", got)
	}
}
