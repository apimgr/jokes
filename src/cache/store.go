package cache

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

var ErrCacheMiss = errors.New("cache key not found")

type ValueStore interface {
	Set(context.Context, string, any, time.Duration) error
	Get(context.Context, string, any) error
}

type MetricsObserver interface {
	RecordCacheOutcome(string, bool)
	RecordCacheEviction(string)
	SetCacheStats(string, int, int64)
}

type cacheValue struct {
	data      []byte
	expiresAt time.Time
}

type MemoryStore struct {
	mu       sync.Mutex
	values   map[string]cacheValue
	observer MetricsObserver
	name     string
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{values: make(map[string]cacheValue), name: "derived"}
}

func (s *MemoryStore) SetMetricsObserver(observer MetricsObserver, name string) {
	s.mu.Lock()
	s.observer = observer
	if name != "" {
		s.name = name
	}
	s.mu.Unlock()
}

func (s *MemoryStore) Set(ctx context.Context, key string, value any, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if key == "" || ttl <= 0 {
		return errors.New("cache key and positive TTL are required")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	s.mu.Lock()
	evicted := s.purgeExpired(time.Now())
	s.values[key] = cacheValue{data: data, expiresAt: time.Now().Add(ttl)}
	observer, name, count, size := s.observer, s.name, len(s.values), s.sizeBytes()
	s.mu.Unlock()
	if observer != nil {
		for range evicted {
			observer.RecordCacheEviction(name)
		}
		observer.SetCacheStats(name, count, size)
	}
	return nil
}

func (s *MemoryStore) Get(ctx context.Context, key string, target any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	value, ok := s.values[key]
	expired := false
	if ok && !time.Now().Before(value.expiresAt) {
		delete(s.values, key)
		ok = false
		expired = true
	}
	observer, name := s.observer, s.name
	count, size := len(s.values), s.sizeBytes()
	s.mu.Unlock()
	if observer != nil {
		observer.RecordCacheOutcome(name, ok)
		if expired {
			observer.RecordCacheEviction(name)
		}
		observer.SetCacheStats(name, count, size)
	}
	if !ok {
		return ErrCacheMiss
	}
	return json.Unmarshal(value.data, target)
}

func (s *MemoryStore) purgeExpired(now time.Time) int {
	evicted := 0
	for key, value := range s.values {
		if !now.Before(value.expiresAt) {
			delete(s.values, key)
			evicted++
		}
	}
	return evicted
}

func (s *MemoryStore) sizeBytes() int64 {
	var size int64
	for _, value := range s.values {
		size += int64(len(value.data))
	}
	return size
}
