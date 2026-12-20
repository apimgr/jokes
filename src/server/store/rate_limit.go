package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apimgr/jokes/src/cache"
)

// RateLimitCounter stores the canonical current and previous window buckets.
type RateLimitCounter struct {
	store       *Store
	lastCleanup atomic.Int64
}

// RateLimitBucket is one persisted sliding-window counter snapshot.
type RateLimitBucket struct {
	Key         string
	Count       int64
	Previous    int64
	WindowStart int64
	UpdatedAt   int64
}

// Snapshot returns a bounded snapshot of counters updated within the previous
// 48 hours so the in-process fallback can preserve active weighted windows.
func (counter *RateLimitCounter) Snapshot(ctx context.Context) ([]RateLimitBucket, error) {
	if counter == nil || counter.store == nil {
		return nil, errors.New("rate-limit database counter is unavailable")
	}
	const maximumRows = 100_000
	cutoff := time.Now().UTC().Add(-48 * time.Hour).Unix()
	var buckets []RateLimitBucket
	err := counter.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT key, count, prev_count, window_start, updated_at FROM rate_limits WHERE updated_at >= ? ORDER BY updated_at DESC LIMIT ?`, cutoff, maximumRows)
		if err != nil {
			return fmt.Errorf("read rate-limit fallback snapshot: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var bucket RateLimitBucket
			if err := rows.Scan(&bucket.Key, &bucket.Count, &bucket.Previous, &bucket.WindowStart, &bucket.UpdatedAt); err != nil {
				return fmt.Errorf("scan rate-limit fallback snapshot: %w", err)
			}
			buckets = append(buckets, bucket)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return buckets, nil
}

// FlushSnapshot persists the in-process weighted fallback snapshot.
func (counter *RateLimitCounter) FlushSnapshot(ctx context.Context, buckets []RateLimitBucket) error {
	if counter == nil || counter.store == nil {
		return errors.New("rate-limit database counter is unavailable")
	}
	const batchSize = 500
	for start := 0; start < len(buckets); start += batchSize {
		end := start + batchSize
		if end > len(buckets) {
			end = len(buckets)
		}
		batch := buckets[start:end]
		if err := counter.store.Write(ctx, func(tx *sql.Tx) error {
			for _, bucket := range batch {
				if bucket.Key == "" || bucket.Count < 0 || bucket.Previous < 0 || bucket.WindowStart <= 0 {
					continue
				}
				updatedAt := bucket.UpdatedAt
				if updatedAt <= 0 {
					updatedAt = time.Now().UTC().Unix()
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET count=excluded.count, prev_count=excluded.prev_count, window_start=excluded.window_start, updated_at=excluded.updated_at`, bucket.Key, bucket.Count, bucket.Previous, bucket.WindowStart, updatedAt); err != nil {
					return fmt.Errorf("persist rate-limit fallback snapshot: %w", err)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// NewRateLimitCounter returns a server.db-backed counter.
func NewRateLimitCounter(store *Store) *RateLimitCounter {
	return &RateLimitCounter{store: store}
}

// Increment counts a request and returns the weighted sliding-window count.
func (counter *RateLimitCounter) Increment(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	if counter == nil || counter.store == nil {
		return 0, 0, errors.New("rate-limit database counter is unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 512 {
		return 0, 0, errors.New("rate-limit counter key is invalid")
	}
	if window <= 0 {
		return 0, 0, errors.New("rate-limit window must be positive")
	}
	windowSeconds := int64(math.Ceil(window.Seconds()))
	if windowSeconds < 1 {
		windowSeconds = 1
	}
	now := time.Now().UTC().Unix()
	windowStart := now - now%windowSeconds
	elapsed := now - windowStart
	retryAfter := time.Duration(windowSeconds-elapsed) * time.Second
	var weighted int64
	err := counter.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at)
			VALUES (?, 1, 0, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				prev_count = CASE
					WHEN rate_limits.window_start < excluded.window_start AND rate_limits.window_start = excluded.window_start - ?
						THEN rate_limits.count
					WHEN rate_limits.window_start < excluded.window_start THEN 0
					ELSE rate_limits.prev_count
				END,
				count = CASE
					WHEN rate_limits.window_start < excluded.window_start THEN 1
					ELSE rate_limits.count + 1
				END,
				window_start = MAX(rate_limits.window_start, excluded.window_start),
				updated_at = excluded.updated_at`, key, windowStart, now, windowSeconds)
		if err != nil {
			return fmt.Errorf("increment rate-limit counter: %w", err)
		}
		var current, previous int64
		if err := tx.QueryRowContext(ctx, `SELECT count, prev_count FROM rate_limits WHERE key = ?`, key).Scan(&current, &previous); err != nil {
			return fmt.Errorf("read rate-limit counter: %w", err)
		}
		weighted = int64(math.Ceil(float64(current) + float64(previous)*(1-float64(elapsed)/float64(windowSeconds))))
		if counter.cleanupDue(now) {
			if _, err := tx.ExecContext(ctx, `DELETE FROM rate_limits WHERE updated_at < ?`, now-int64((48*time.Hour).Seconds())); err != nil {
				return fmt.Errorf("clean expired rate-limit counters: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return weighted, retryAfter, nil
}

// Current reads a weighted rate-limit count without consuming a request.
func (counter *RateLimitCounter) Current(ctx context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	if counter == nil || counter.store == nil {
		return 0, 0, errors.New("rate-limit database counter is unavailable")
	}
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 512 || window <= 0 {
		return 0, 0, errors.New("rate-limit counter input is invalid")
	}
	windowSeconds := int64(math.Ceil(window.Seconds()))
	if windowSeconds < 1 {
		windowSeconds = 1
	}
	now := time.Now().UTC().Unix()
	windowStart := now - now%windowSeconds
	elapsed := now - windowStart
	var current, previous, storedStart int64
	err := counter.store.Read(ctx, func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count, prev_count, window_start FROM rate_limits WHERE key = ?`, key).Scan(&current, &previous, &storedStart)
	})
	if errors.Is(err, sql.ErrNoRows) {
		current, previous = 0, 0
	} else if err != nil {
		return 0, 0, fmt.Errorf("read rate-limit counter: %w", err)
	}
	if storedStart < windowStart-windowSeconds {
		current, previous = 0, 0
	} else if storedStart < windowStart {
		previous, current = current, 0
	}
	weighted := int64(math.Ceil(float64(current) + float64(previous)*(1-float64(elapsed)/float64(windowSeconds))))
	retryAfter := time.Duration(windowSeconds-elapsed) * time.Second
	if retryAfter <= 0 {
		retryAfter = time.Second
	}
	return weighted, retryAfter, nil
}

func (counter *RateLimitCounter) cleanupDue(now int64) bool {
	for {
		last := counter.lastCleanup.Load()
		if now-last < 300 {
			return false
		}
		if counter.lastCleanup.CompareAndSwap(last, now) {
			return true
		}
	}
}

var _ cache.Counter = (*RateLimitCounter)(nil)
