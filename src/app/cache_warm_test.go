package app

import (
	"context"
	"net/netip"
	"testing"

	"github.com/apimgr/jokes/src/blocklist"
	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/geoip"
)

func TestWarmDerivedCachePublishesBlocklistAndGeoIPMetadata(t *testing.T) {
	store := cache.NewMemoryStore()
	blocklists := &BlocklistRuntime{entries: map[string]*blocklist.Entries{
		"feed": {Type: blocklist.TypeIP, IPs: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}, ValidCount: 1},
	}}
	geoIPManager := geoip.New(t.TempDir())
	if err := warmDerivedCache(context.Background(), store, blocklists, geoIPManager); err != nil {
		t.Fatalf("warmDerivedCache() error = %v", err)
	}
	var cachedBlocklists map[string]blocklist.Entries
	if err := store.Get(context.Background(), "security:blocklist", &cachedBlocklists); err != nil {
		t.Fatalf("get cached blocklists: %v", err)
	}
	entries := cachedBlocklists["feed"]
	if entries.ValidCount != 1 || len(entries.IPs) != 1 || entries.IPs[0].String() != "192.0.2.0/24" {
		t.Fatalf("cached blocklist = %+v", entries)
	}
	var cachedGeoInfo []geoip.DatabaseInfo
	if err := store.Get(context.Background(), "geoip:info", &cachedGeoInfo); err != nil {
		t.Fatalf("get cached GeoIP metadata: %v", err)
	}
	if len(cachedGeoInfo) != 4 {
		t.Fatalf("cached GeoIP metadata has %d entries, want four metadata records", len(cachedGeoInfo))
	}
	for _, info := range cachedGeoInfo {
		if info.SizeBytes != 0 || !info.ModifiedAt.IsZero() {
			t.Errorf("missing database unexpectedly has file metadata: %+v", info)
		}
	}
}
