package cache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/jokes/src/common/boolparse"
	"github.com/apimgr/jokes/src/common/units"
	redis "github.com/redis/go-redis/v9"
)

// CacheBackendConfig describes the optional Valkey or Redis cache.
type CacheBackendConfig struct {
	Dir           string `yaml:"dir"`
	Type          string `yaml:"type"`
	URL           string `yaml:"url"`
	Host          string `yaml:"host"`
	Port          int    `yaml:"port"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	DB            int    `yaml:"db"`
	TLS           bool   `yaml:"tls"`
	TLSSkipVerify bool   `yaml:"tls_skip_verify"`
	TLSCA         string `yaml:"tls_ca"`
	TLSCert       string `yaml:"tls_cert"`
	TLSKey        string `yaml:"tls_key"`
	PoolSize      int    `yaml:"pool_size"`
	MinIdle       int    `yaml:"min_idle"`
	Timeout       string `yaml:"timeout"`
	Prefix        string `yaml:"prefix"`
	TTL           string `yaml:"ttl"`
}

// Counter atomically records one request and returns its resulting count and
// the time remaining in the sliding window.
type Counter interface {
	Increment(context.Context, string, time.Duration) (int64, time.Duration, error)
}

// CounterReader reads the current weighted count without consuming a request.
type CounterReader interface {
	Current(context.Context, string, time.Duration) (int64, time.Duration, error)
}

// RedisCounter uses Redis-compatible EVAL to maintain sliding-window counts.
type RedisCounter struct {
	client      *redis.Client
	timeout     time.Duration
	prefix      string
	metricsMu   sync.Mutex
	metrics     MetricsObserver
	metricsName string
	knownValues map[string]cacheValue
}

const slidingWindowScript = `
local now = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local member = ARGV[3]
redis.call('ZREMRANGEBYSCORE', KEYS[1], '-inf', now - window)
local count = redis.call('ZCARD', KEYS[1])
local oldest = redis.call('ZRANGE', KEYS[1], 0, 0, 'WITHSCORES')
local retry = 0
if count > 0 then retry = math.max(1, tonumber(oldest[2]) + window - now) end
if member ~= '' then redis.call('ZADD', KEYS[1], now, member) end
redis.call('PEXPIRE', KEYS[1], window)
local result = count
if member ~= '' then result = result + 1 end
return {result, retry}
`

// Normalize validates a cache configuration and fills safe defaults.
func Normalize(cfg CacheBackendConfig) (CacheBackendConfig, error) {
	cfg.Type = strings.ToLower(strings.TrimSpace(cfg.Type))
	if cfg.Type == "" {
		cfg.Type = "memory"
	}
	switch cfg.Type {
	case "none", "memory":
		return cfg, nil
	case "valkey", "redis":
	default:
		return cfg, fmt.Errorf("unsupported cache type %q", cfg.Type)
	}
	if cfg.URL != "" {
		if err := parseCacheURL(&cfg, cfg.URL); err != nil {
			return cfg, err
		}
	} else {
		cfg.Host = strings.TrimSpace(cfg.Host)
		if cfg.Host == "" {
			cfg.Host = "localhost"
		}
		if cfg.Port == 0 {
			cfg.Port = 6379
		}
		if cfg.Port < 1 || cfg.Port > 65535 {
			return cfg, errors.New("cache port must be between 1 and 65535")
		}
	}
	if cfg.DB < 0 {
		return cfg, errors.New("cache db must be non-negative")
	}
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = 10
	}
	if cfg.MinIdle == 0 {
		cfg.MinIdle = min(2, cfg.PoolSize)
	}
	if cfg.MinIdle < 0 || cfg.MinIdle > cfg.PoolSize {
		return cfg, errors.New("cache min_idle must be between 0 and pool_size")
	}
	timeout, err := units.ParseDuration(cfg.Timeout, units.Second)
	if err != nil || timeout <= 0 {
		cfg.Timeout = "5s"
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "jokes:"
	}
	ttl, err := units.ParseDuration(cfg.TTL, "")
	if err != nil || ttl <= 0 {
		cfg.TTL = "1h"
	}
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return cfg, errors.New("cache TLS client certificate and key must be set together")
	}
	return cfg, nil
}

func parseCacheURL(cfg *CacheBackendConfig, raw string) error {
	schemeEnd := strings.Index(raw, "://")
	if schemeEnd < 1 {
		return errors.New("cache URL must contain a valid host")
	}
	scheme := strings.ToLower(raw[:schemeEnd])
	switch scheme {
	case "redis", "rediss", "valkey", "valkeys":
	default:
		return errors.New("cache URL scheme must be redis, rediss, valkey, or valkeys")
	}
	if scheme == "valkey" || scheme == "valkeys" {
		cfg.Type = "valkey"
	} else {
		cfg.Type = "redis"
	}
	remainder := raw[schemeEnd+3:]
	userinfo := ""
	hasUserinfo := false
	if at := strings.LastIndexByte(remainder, '@'); at >= 0 {
		userinfo = remainder[:at]
		remainder = remainder[at+1:]
		hasUserinfo = true
	}
	query := ""
	if queryAt := strings.IndexByte(remainder, '?'); queryAt >= 0 {
		query = remainder[queryAt+1:]
		remainder = remainder[:queryAt]
	}
	if strings.Contains(remainder, "#") || strings.Contains(query, "#") {
		return errors.New("cache URL cannot contain a fragment")
	}
	authority := remainder
	path := ""
	if hasUserinfo {
		if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
			cfg.Username = decodeCacheUserinfo(userinfo[:colon])
			cfg.Password = decodeCacheUserinfo(userinfo[colon+1:])
		} else {
			cfg.Password = decodeCacheUserinfo(userinfo)
			cfg.Username = ""
		}
	}
	if slash := strings.IndexByte(authority, '/'); slash >= 0 {
		path = authority[slash+1:]
		authority = authority[:slash]
	}
	if authority == "" {
		return errors.New("cache URL must contain a valid host")
	}
	parsed, err := url.Parse("cache://" + authority)
	if err != nil || parsed.Hostname() == "" {
		return errors.New("cache URL must contain a valid host")
	}
	cfg.Host = parsed.Hostname()
	cfg.Port = 6379
	if parsed.Port() != "" {
		port, portErr := strconv.Atoi(parsed.Port())
		if portErr != nil || port < 1 || port > 65535 {
			return errors.New("cache URL port is invalid")
		}
		cfg.Port = port
	}
	if path != "" {
		database, parseErr := strconv.Atoi(path)
		if parseErr != nil || database < 0 {
			return errors.New("cache URL database must be a non-negative integer")
		}
		cfg.DB = database
	}
	if scheme == "rediss" || scheme == "valkeys" {
		cfg.TLS = true
	}
	if query != "" {
		for _, pair := range strings.Split(query, "&") {
			key, value, hasValue := strings.Cut(pair, "=")
			if !hasValue {
				return errors.New("cache URL query contains an invalid option")
			}
			if decodedKey, decodeErr := url.QueryUnescape(key); decodeErr == nil {
				key = decodedKey
			}
			switch strings.ToLower(key) {
			case "tls":
				tlsEnabled, parseErr := boolparse.Parse(value, cfg.TLS)
				if parseErr != nil {
					return errors.New("cache URL tls option must be a valid boolean")
				}
				cfg.TLS = tlsEnabled
			case "password", "pwd", "token", "authtoken":
				cfg.Password = value
			default:
				return errors.New("cache URL contains an unsupported query option")
			}
		}
	}
	return nil
}

func decodeCacheUserinfo(value string) string {
	var decoded strings.Builder
	for index := 0; index < len(value); index++ {
		if value[index] == '%' && index+2 < len(value) {
			byteValue, err := strconv.ParseUint(value[index+1:index+3], 16, 8)
			if err == nil {
				decoded.WriteByte(byte(byteValue))
				index += 2
				continue
			}
		}
		decoded.WriteByte(value[index])
	}
	return decoded.String()
}

// NewRedisCounter builds an external counter from validated settings.
func NewRedisCounter(input CacheBackendConfig, configDir string) (*RedisCounter, error) {
	cfg, err := Normalize(input)
	if err != nil {
		return nil, err
	}
	if cfg.Type != "redis" && cfg.Type != "valkey" {
		return nil, errors.New("external rate-limit cache requires type valkey or redis")
	}
	timeout := durationOrDefault(cfg.Timeout, 5*time.Second)
	var tlsConfig *tls.Config
	if cfg.TLS {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: cfg.Host, InsecureSkipVerify: cfg.TLSSkipVerify}
		if cfg.TLSCA != "" {
			path := cfg.TLSCA
			if !filepathIsAbsolute(path) {
				path = filepath.Join(configDir, "ssl", path)
			}
			caPEM, readErr := os.ReadFile(path)
			if readErr != nil {
				return nil, fmt.Errorf("read cache TLS CA: %w", readErr)
			}
			roots, poolErr := x509.SystemCertPool()
			if poolErr != nil || roots == nil {
				roots = x509.NewCertPool()
			}
			if !roots.AppendCertsFromPEM(caPEM) {
				return nil, errors.New("cache TLS CA file contains no certificates")
			}
			tlsConfig.RootCAs = roots
		}
		if cfg.TLSCert != "" {
			certPath, keyPath := cfg.TLSCert, cfg.TLSKey
			if !filepathIsAbsolute(certPath) {
				certPath = filepath.Join(configDir, "ssl", certPath)
			}
			if !filepathIsAbsolute(keyPath) {
				keyPath = filepath.Join(configDir, "ssl", keyPath)
			}
			cert, certErr := tls.LoadX509KeyPair(certPath, keyPath)
			if certErr != nil {
				return nil, fmt.Errorf("load cache TLS client certificate: %w", certErr)
			}
			tlsConfig.Certificates = []tls.Certificate{cert}
		}
	}
	client := redis.NewClient(&redis.Options{
		Addr:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Username: cfg.Username, Password: cfg.Password, DB: cfg.DB,
		PoolSize: cfg.PoolSize, MinIdleConns: cfg.MinIdle,
		DialTimeout: timeout, ReadTimeout: timeout, WriteTimeout: timeout,
		TLSConfig: tlsConfig, Protocol: 2, MaxRetries: 0, DisableIdentity: true,
	})
	return &RedisCounter{client: client, timeout: timeout, prefix: cfg.Prefix}, nil
}

// Increment atomically adds a member to a Redis sorted-set sliding window.
func (c *RedisCounter) Increment(parent context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	return c.count(parent, key, window, true)
}

// Current reports the current counter without recording a request.
func (c *RedisCounter) Current(parent context.Context, key string, window time.Duration) (int64, time.Duration, error) {
	return c.count(parent, key, window, false)
}

func (c *RedisCounter) Set(parent context.Context, key string, value any, ttl time.Duration) error {
	if c == nil || c.client == nil {
		return errors.New("cache is unavailable")
	}
	if key == "" || ttl <= 0 {
		return errors.New("cache key and positive TTL are required")
	}
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	if err := c.client.Set(ctx, c.prefix+key, data, ttl).Err(); err != nil {
		return err
	}
	c.trackValue(key, data, ttl)
	return nil
}

func (c *RedisCounter) Get(parent context.Context, key string, target any) error {
	if c == nil || c.client == nil {
		return errors.New("cache is unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	data, err := c.client.Get(ctx, c.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		c.recordCacheOutcome(false)
		return ErrCacheMiss
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, target); err != nil {
		return err
	}
	c.recordCacheOutcome(true)
	return nil
}

func (c *RedisCounter) SetMetricsObserver(observer MetricsObserver, name string) {
	c.metricsMu.Lock()
	c.metrics = observer
	if name != "" {
		c.metricsName = name
	}
	if c.knownValues == nil {
		c.knownValues = make(map[string]cacheValue)
	}
	c.metricsMu.Unlock()
}

func (c *RedisCounter) trackValue(key string, data []byte, ttl time.Duration) {
	c.metricsMu.Lock()
	if c.knownValues == nil {
		c.knownValues = make(map[string]cacheValue)
	}
	now := time.Now()
	evicted := c.purgeKnownValues(now)
	c.knownValues[key] = cacheValue{data: append([]byte(nil), data...), expiresAt: now.Add(ttl)}
	observer, name, count, size := c.metrics, c.metricsName, len(c.knownValues), c.knownSize()
	c.metricsMu.Unlock()
	if observer != nil {
		for range evicted {
			observer.RecordCacheEviction(name)
		}
		observer.SetCacheStats(name, count, size)
	}
}

func (c *RedisCounter) recordCacheOutcome(hit bool) {
	c.metricsMu.Lock()
	evicted := c.purgeKnownValues(time.Now())
	observer, name, count, size := c.metrics, c.metricsName, len(c.knownValues), c.knownSize()
	c.metricsMu.Unlock()
	if observer != nil {
		observer.RecordCacheOutcome(name, hit)
		for range evicted {
			observer.RecordCacheEviction(name)
		}
		observer.SetCacheStats(name, count, size)
	}
}

func (c *RedisCounter) purgeKnownValues(now time.Time) int {
	evicted := 0
	for key, value := range c.knownValues {
		if !now.Before(value.expiresAt) {
			delete(c.knownValues, key)
			evicted++
		}
	}
	return evicted
}

func (c *RedisCounter) knownSize() int64 {
	var size int64
	for _, value := range c.knownValues {
		size += int64(len(value.data))
	}
	return size
}

// Probe validates the configured Redis-compatible cache with a bounded SET,
// GET, and DEL round trip using the health probe key.
func (c *RedisCounter) Probe(parent context.Context) error {
	if c == nil || c.client == nil {
		return errors.New("cache is unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	var randomValue [16]byte
	if _, err := rand.Read(randomValue[:]); err != nil {
		return errors.New("generate cache health probe value")
	}
	key := c.prefix + "healthz:probe"
	value := hex.EncodeToString(randomValue[:])
	if err := c.client.Set(ctx, key, value, 10*time.Second).Err(); err != nil {
		return err
	}
	got, getErr := c.client.Get(ctx, key).Result()
	deleteResult, deleteErr := c.client.Del(ctx, key).Result()
	if getErr != nil {
		return getErr
	}
	if deleteErr != nil {
		return deleteErr
	}
	if got != value || deleteResult != 1 {
		return errors.New("cache health probe returned an unexpected result")
	}
	return nil
}

func (c *RedisCounter) count(parent context.Context, key string, window time.Duration, increment bool) (int64, time.Duration, error) {
	if window <= 0 {
		return 0, 0, errors.New("rate-limit window must be positive")
	}
	if c == nil || c.client == nil {
		return 0, 0, errors.New("cache is unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	member := ""
	if increment {
		unique := make([]byte, 16)
		if _, err := rand.Read(unique); err != nil {
			return 0, 0, err
		}
		member = hex.EncodeToString(unique)
	}
	now := time.Now().UnixMilli()
	body := strings.TrimSpace(slidingWindowScript)
	keyDigest := sha256.Sum256([]byte(key))
	result, err := c.client.Eval(ctx, body, []string{c.prefix + hex.EncodeToString(keyDigest[:])},
		now, window.Milliseconds(), member).Result()
	if err != nil {
		return 0, 0, err
	}
	values, ok := result.([]interface{})
	if !ok || len(values) != 2 {
		return 0, 0, errors.New("cache returned an invalid rate-limit result")
	}
	count, okCount := values[0].(int64)
	retryMS, okRetry := values[1].(int64)
	if !okCount || !okRetry {
		return 0, 0, errors.New("cache returned a non-integer rate-limit result")
	}
	return count, time.Duration(retryMS) * time.Millisecond, nil
}

// Close releases cached connections after the server has stopped accepting work.
func (c *RedisCounter) Close() error {
	if c == nil || c.client == nil {
		return nil
	}
	return c.client.Close()
}

func filepathIsAbsolute(value string) bool {
	return strings.HasPrefix(value, "/") || len(value) > 2 && value[1] == ':'
}

func durationOrDefault(value string, fallback time.Duration) time.Duration {
	duration, err := units.ParseDuration(value, units.Second)
	if err != nil || duration <= 0 {
		return fallback
	}
	return duration
}
