package store

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestRateLimitCounterPersistsWeightedBuckets(t *testing.T) {
	path := filepath.Join(databaseTestDir(t), "rate-limit", "server.db")
	store := openTestStore(t, path)
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	counter := NewRateLimitCounter(store)
	window := 10 * time.Minute
	first, retry, err := counter.Increment(context.Background(), "ip:192.0.2.4", window)
	if err != nil {
		t.Fatalf("first Increment() error = %v", err)
	}
	if first != 1 || retry <= 0 || retry > window {
		t.Fatalf("first Increment() = count %d, retry %v; want count 1 and positive retry within the window", first, retry)
	}
	second, _, err := counter.Increment(context.Background(), "ip:192.0.2.4", window)
	if err != nil {
		t.Fatalf("second Increment() error = %v", err)
	}
	if second != 2 {
		t.Fatalf("second Increment() count = %d, want 2", second)
	}
	current, _, err := counter.Current(context.Background(), "ip:192.0.2.4", window)
	if err != nil || current != 2 {
		t.Fatalf("Current() = %d, %v; want 2 without consuming", current, err)
	}
	third, _, err := counter.Increment(context.Background(), "ip:192.0.2.4", window)
	if err != nil || third != 3 {
		t.Fatalf("Increment() after Current() = %d, %v; want 3", third, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() before persistence check: %v", err)
	}
	store = openTestStore(t, path)
	counter = NewRateLimitCounter(store)
	afterReopen, _, err := counter.Increment(context.Background(), "ip:192.0.2.4", window)
	if err != nil {
		t.Fatalf("Increment() after reopen error = %v", err)
	}
	if afterReopen != 4 {
		t.Fatalf("Increment() after reopen count = %d, want 4", afterReopen)
	}
	separateKey, _, err := counter.Increment(context.Background(), "ip:192.0.2.5", window)
	if err != nil {
		t.Fatalf("Increment() for separate key error = %v", err)
	}
	if separateKey != 1 {
		t.Fatalf("separate key count = %d, want 1", separateKey)
	}
}

func TestRateLimitCounterRejectsInvalidInput(t *testing.T) {
	counter := NewRateLimitCounter(nil)
	if _, _, err := counter.Increment(context.Background(), "ip:192.0.2.4", time.Minute); err == nil {
		t.Fatal("Increment() with nil store succeeded")
	}
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "invalid-rate-limit", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	counter = NewRateLimitCounter(store)
	for _, test := range []struct {
		key    string
		window time.Duration
	}{
		{key: "", window: time.Minute},
		{key: "ip:192.0.2.4", window: 0},
	} {
		if _, _, err := counter.Increment(context.Background(), test.key, test.window); err == nil {
			t.Errorf("Increment(%q, %s) succeeded", test.key, test.window)
		}
	}
}

func TestRateLimitCounterAdvancesCanonicalWindow(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "window-rate-limit", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	window := time.Minute
	windowSeconds := int64(window.Seconds())
	now := time.Now().UTC().Unix()
	currentStart := now - now%windowSeconds
	key := "ip:192.0.2.9:read"
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at) VALUES (?, 7, 0, ?, ?)`, key, currentStart-windowSeconds, now-windowSeconds)
		return err
	}); err != nil {
		t.Fatalf("seed previous rate-limit window: %v", err)
	}
	count, _, err := NewRateLimitCounter(store).Increment(context.Background(), key, window)
	if err != nil {
		t.Fatalf("Increment() after window advance error = %v", err)
	}
	elapsed := now - currentStart
	want := int64(math.Ceil(1 + 7*(1-float64(elapsed)/float64(windowSeconds))))
	if count != want {
		t.Fatalf("Increment() weighted count = %d, want %d", count, want)
	}
	var storedCount, previousCount, storedStart int64
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT count, prev_count, window_start FROM rate_limits WHERE key = ?`, key).Scan(&storedCount, &previousCount, &storedStart)
	}); err != nil {
		t.Fatalf("read canonical rate-limit row: %v", err)
	}
	if storedCount != 1 || previousCount != 7 || storedStart != currentStart {
		t.Fatalf("stored rate-limit row = count %d, previous %d, start %d; want 1, 7, %d", storedCount, previousCount, storedStart, currentStart)
	}
}

func TestRateLimitCounterSnapshotPreservesPersistedBuckets(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "snapshot-rate-limit", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	key := "rate:hashed-client-class"
	windowStart := time.Now().UTC().Unix() - 60
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at) VALUES (?, 7, 3, ?, ?)`, key, windowStart, time.Now().UTC().Unix())
		return err
	}); err != nil {
		t.Fatalf("insert snapshot bucket: %v", err)
	}
	buckets, err := NewRateLimitCounter(store).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if len(buckets) != 1 || buckets[0].Key != key || buckets[0].Count != 7 || buckets[0].Previous != 3 || buckets[0].WindowStart != windowStart || buckets[0].UpdatedAt <= 0 {
		t.Fatalf("Snapshot() = %+v; want persisted bucket", buckets)
	}
	if err := NewRateLimitCounter(store).FlushSnapshot(context.Background(), []RateLimitBucket{{Key: key, Count: 8, Previous: 4, WindowStart: windowStart}}); err != nil {
		t.Fatalf("FlushSnapshot() error = %v", err)
	}
	buckets, err = NewRateLimitCounter(store).Snapshot(context.Background())
	if err != nil || len(buckets) != 1 || buckets[0].Count != 8 || buckets[0].Previous != 4 {
		t.Fatalf("Snapshot() after flush = %+v, %v; want updated bucket", buckets, err)
	}
}

func TestRateLimitCounterFlushSnapshotCleansExpiredBuckets(t *testing.T) {
	store := openTestStore(t, filepath.Join(databaseTestDir(t), "snapshot-cleanup", "server.db"))
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("EnsureSchema() error = %v", err)
	}
	cutoff := time.Now().UTC().Unix() - int64((48*time.Hour).Seconds()) - 1
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at) VALUES (?, 1, 0, ?, ?)`, "expired-counter", cutoff, cutoff)
		return err
	}); err != nil {
		t.Fatalf("insert expired bucket: %v", err)
	}
	if err := NewRateLimitCounter(store).FlushSnapshot(context.Background(), nil); err != nil {
		t.Fatalf("FlushSnapshot() error = %v", err)
	}
	var rows int
	if err := store.Read(context.Background(), func(ctx context.Context, db *sql.DB) error {
		return db.QueryRowContext(ctx, `SELECT COUNT(*) FROM rate_limits WHERE key = ?`, "expired-counter").Scan(&rows)
	}); err != nil {
		t.Fatalf("read expired bucket: %v", err)
	}
	if rows != 0 {
		t.Fatalf("expired bucket rows = %d, want 0", rows)
	}
}
