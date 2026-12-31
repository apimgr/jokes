package route

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"time"

	database "github.com/apimgr/jokes/src/server/store"
)

type weightedFallbackBucket struct {
	windowStart int64
	current     int64
	previous    int64
	updated     time.Time
}

var weightedRateFallback = struct {
	sync.Mutex
	buckets map[string]weightedFallbackBucket
}{buckets: make(map[string]weightedFallbackBucket)}

var rateLimitFallbackFlushMu sync.Mutex

type rateLimitSnapshotter interface {
	Snapshot(context.Context) ([]database.RateLimitBucket, error)
}

func seedRateLimitFallback(ctx context.Context, counter any) {
	snapshotter, ok := counter.(rateLimitSnapshotter)
	if !ok {
		return
	}
	buckets, err := snapshotter.Snapshot(ctx)
	if err != nil {
		return
	}
	seeded := make(map[string]weightedFallbackBucket, len(buckets))
	for _, bucket := range buckets {
		if bucket.Key == "" || bucket.Count < 0 || bucket.Previous < 0 || bucket.WindowStart <= 0 || bucket.UpdatedAt <= 0 {
			continue
		}
		seeded[bucket.Key] = weightedFallbackBucket{
			windowStart: bucket.WindowStart, current: bucket.Count,
			previous: bucket.Previous, updated: time.Unix(bucket.UpdatedAt, 0),
		}
	}
	weightedRateFallback.Lock()
	for key, candidate := range seeded {
		current, exists := weightedRateFallback.buckets[key]
		if !exists || candidate.windowStart > current.windowStart {
			weightedRateFallback.buckets[key] = candidate
			continue
		}
		if candidate.windowStart == current.windowStart {
			if candidate.current > current.current {
				current.current = candidate.current
			}
			if candidate.previous > current.previous {
				current.previous = candidate.previous
			}
			weightedRateFallback.buckets[key] = current
		}
	}
	weightedRateFallback.Unlock()
}

func observeRateLimitIncrement(key string, window time.Duration, now time.Time) (int64, time.Duration) {
	started := time.Now()
	seconds := int64(math.Ceil(window.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	nowSeconds := now.UTC().Unix()
	windowStart := nowSeconds - nowSeconds%seconds
	elapsed := nowSeconds - windowStart
	weightedRateFallback.Lock()
	evictions := 0
	if len(weightedRateFallback.buckets) >= 100_000 {
		for candidate, bucket := range weightedRateFallback.buckets {
			if now.Sub(bucket.updated) >= 48*time.Hour {
				delete(weightedRateFallback.buckets, candidate)
				evictions++
			}
		}
	}
	bucket := weightedRateFallback.buckets[key]
	if bucket.windowStart == 0 && len(weightedRateFallback.buckets) >= 100_000 {
		weightedRateFallback.Unlock()
		logCacheOperation("increment", "memory", key, false, now, 0, errors.New("weighted rate-limit fallback is at capacity"))
		return int64(^uint64(0) >> 1), time.Second
	}
	if bucket.windowStart == 0 || windowStart > bucket.windowStart {
		if bucket.windowStart == windowStart-seconds {
			bucket.previous = bucket.current
		} else {
			bucket.previous = 0
		}
		bucket.current = 0
		bucket.windowStart = windowStart
	}
	bucket.current++
	bucket.updated = now
	weightedRateFallback.buckets[key] = bucket
	weighted := int64(math.Ceil(float64(bucket.current) + float64(bucket.previous)*(1-float64(elapsed)/float64(seconds))))
	retry := time.Duration(seconds-elapsed) * time.Second
	if retry <= 0 {
		retry = time.Second
	}
	weightedRateFallback.Unlock()
	logCacheOperation("increment", "memory", key, bucket.current > 1, started, evictions, nil)
	return weighted, retry
}

func currentRateLimitFallback(key string, window time.Duration, now time.Time) (int64, time.Duration) {
	started := time.Now()
	seconds := int64(math.Ceil(window.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	nowSeconds := now.UTC().Unix()
	windowStart := nowSeconds - nowSeconds%seconds
	elapsed := nowSeconds - windowStart
	weightedRateFallback.Lock()
	bucket := weightedRateFallback.buckets[key]
	weightedRateFallback.Unlock()
	current, previous := bucket.current, bucket.previous
	if bucket.windowStart == 0 || bucket.windowStart < windowStart-seconds {
		current, previous = 0, 0
	} else if bucket.windowStart < windowStart {
		previous, current = current, 0
	} else if bucket.windowStart > windowStart {
		current, previous = 0, 0
	}
	weighted := int64(math.Ceil(float64(current) + float64(previous)*(1-float64(elapsed)/float64(seconds))))
	retry := time.Duration(seconds-elapsed) * time.Second
	if retry <= 0 {
		retry = time.Second
	}
	logCacheOperation("current", "memory", key, weighted > 0, started, 0, nil)
	return weighted, retry
}

// FlushRateLimitFallback persists the active process-local counter snapshot.
// It is the primary persistence path without an external cache and the fallback
// persistence path while a configured external cache is unavailable.
func FlushRateLimitFallback(ctx context.Context) error {
	rateLimitFallbackFlushMu.Lock()
	defer rateLimitFallbackFlushMu.Unlock()
	if externalRateLimitCounter.Load() != nil && !rateLimitCacheUnavailable.Load() {
		return nil
	}
	holder := persistentRateLimitCounter.Load()
	if holder == nil {
		return nil
	}
	writer, ok := holder.counter.(interface {
		FlushSnapshot(context.Context, []database.RateLimitBucket) error
	})
	if !ok {
		return nil
	}
	return persistWeightedRateFallback(ctx, writer)
}

func persistWeightedRateFallback(ctx context.Context, writer interface {
	FlushSnapshot(context.Context, []database.RateLimitBucket) error
}) error {
	now := time.Now()
	weightedRateFallback.Lock()
	for key, bucket := range weightedRateFallback.buckets {
		if now.Sub(bucket.updated) > 48*time.Hour {
			delete(weightedRateFallback.buckets, key)
		}
	}
	buckets := make([]database.RateLimitBucket, 0, len(weightedRateFallback.buckets))
	for key, bucket := range weightedRateFallback.buckets {
		if now.Sub(bucket.updated) > 48*time.Hour || bucket.windowStart <= 0 {
			continue
		}
		buckets = append(buckets, database.RateLimitBucket{Key: key, Count: bucket.current, Previous: bucket.previous, WindowStart: bucket.windowStart, UpdatedAt: bucket.updated.UTC().Unix()})
	}
	weightedRateFallback.Unlock()
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Key < buckets[j].Key })
	return writer.FlushSnapshot(ctx, buckets)
}
