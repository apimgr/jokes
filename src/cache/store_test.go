package cache

import (
	"context"
	"errors"
	"testing"
	"time"
)

type testCacheMetrics struct {
	hits      int
	misses    int
	evictions int
	size      int
	bytes     int64
}

func (m *testCacheMetrics) RecordCacheOutcome(_ string, hit bool) {
	if hit {
		m.hits++
	} else {
		m.misses++
	}
}

func (m *testCacheMetrics) RecordCacheEviction(string) { m.evictions++ }

func (m *testCacheMetrics) SetCacheStats(_ string, size int, bytes int64) {
	m.size = size
	m.bytes = bytes
}

func TestMemoryStoreRoundTripAndExpiration(t *testing.T) {
	store := NewMemoryStore()
	if err := store.Set(context.Background(), "derived:key", map[string]int{"count": 3}, time.Second); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	var got map[string]int
	if err := store.Get(context.Background(), "derived:key", &got); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if got["count"] != 3 {
		t.Fatalf("Get() = %#v, want count 3", got)
	}
	if err := store.Set(context.Background(), "expired:key", "value", time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if err := store.Get(context.Background(), "expired:key", new(string)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expired Get() error = %v, want ErrCacheMiss", err)
	}
}

func TestMemoryStoreRejectsInvalidWritesAndCanceledContext(t *testing.T) {
	store := NewMemoryStore()
	for _, test := range []struct {
		key string
		ttl time.Duration
	}{
		{key: "", ttl: time.Minute},
		{key: "key", ttl: 0},
	} {
		if err := store.Set(context.Background(), test.key, "value", test.ttl); err == nil {
			t.Errorf("Set(%q, %s) unexpectedly succeeded", test.key, test.ttl)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.Set(ctx, "key", "value", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Set() error = %v, want context.Canceled", err)
	}
}

func TestMemoryStoreReportsOutcomesEvictionsAndSize(t *testing.T) {
	store := NewMemoryStore()
	metrics := &testCacheMetrics{}
	store.SetMetricsObserver(metrics, "derived")
	if err := store.Set(context.Background(), "key", "value", time.Second); err != nil {
		t.Fatal(err)
	}
	if metrics.size != 1 || metrics.bytes == 0 {
		t.Fatalf("cache stats after Set() = %d items, %d bytes", metrics.size, metrics.bytes)
	}
	var value string
	if err := store.Get(context.Background(), "key", &value); err != nil {
		t.Fatal(err)
	}
	if err := store.Get(context.Background(), "missing", &value); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("missing Get() error = %v, want ErrCacheMiss", err)
	}
	if metrics.hits != 1 || metrics.misses != 1 {
		t.Fatalf("cache outcomes = %d hits, %d misses", metrics.hits, metrics.misses)
	}
	if err := store.Set(context.Background(), "expired", "value", time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	if err := store.Get(context.Background(), "expired", &value); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("expired Get() error = %v, want ErrCacheMiss", err)
	}
	if metrics.evictions != 1 || metrics.size != 1 {
		t.Fatalf("cache eviction stats = %d evictions, %d items; want 1 eviction and original key", metrics.evictions, metrics.size)
	}
}
