package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/common/units"
)

type cachedHTTPResponse struct {
	StoredAt  time.Time   `json:"stored_at"`
	Server    string      `json:"server"`
	TokenHash string      `json:"token_hash"`
	Status    int         `json:"status"`
	Header    http.Header `json:"header"`
	Body      []byte      `json:"body"`
}

func doClientRequest(ctx context.Context, client *http.Client, request *http.Request, retries int, delay time.Duration, cfg clientConfig) (*http.Response, error) {
	if request.Method != http.MethodGet {
		response, err := doWithRetry(ctx, client, request, retries, delay)
		if err == nil && request.Method != http.MethodHead && response.StatusCode >= 200 && response.StatusCode < 300 {
			if err := invalidateClientCache(request); err != nil {
				logClient("warn", "cli.cache_invalidate_failed", map[string]any{"error": err.Error()})
			}
		}
		return response, err
	}
	ttl, err := units.ParseDuration(cfg.Cache.ResponseExpiry, units.Minute)
	if err != nil || ttl < 0 {
		return nil, errors.New("cache.response_expiry in cli.yml must be a non-negative duration")
	}
	if ttl == 0 {
		return doWithRetry(ctx, client, request, retries, delay)
	}
	maxBytes, err := parseClientSize(cfg.Cache.MaxSize)
	if err != nil {
		return nil, fmt.Errorf("cache.max_size in cli.yml: %w", err)
	}
	path := clientCachePath(request)
	cached, cacheErr := readCachedResponse(path)
	if cacheErr == nil && responseIsFresh(cached, ttl, time.Now()) {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return cachedResponse(request, cached), nil
	}
	if cacheErr != nil && !errors.Is(cacheErr, os.ErrNotExist) {
		_ = os.Remove(path)
		cached = nil
	}
	networkRequest := request.Clone(ctx)
	networkRequest.Header = request.Header.Clone()
	if cached != nil {
		if validator := cached.Header.Get("ETag"); validator != "" {
			networkRequest.Header.Set("If-None-Match", validator)
		} else if validator := cached.Header.Get("Last-Modified"); validator != "" {
			networkRequest.Header.Set("If-Modified-Since", validator)
		}
	}
	response, err := doWithRetry(ctx, client, networkRequest, retries, delay)
	if err != nil {
		return nil, err
	}
	if response.StatusCode == http.StatusNotModified && cached != nil {
		mergeRevalidatedHeaders(cached.Header, response.Header)
		cached.StoredAt = time.Now().UTC()
		_ = response.Body.Close()
		if err := writeCachedResponse(path, *cached, maxBytes); err != nil {
			logClient("warn", "cli.cache_write_failed", map[string]any{"error": err.Error()})
		}
		return cachedResponse(request, cached), nil
	}
	if response.StatusCode != http.StatusOK || cacheControlDisablesStorage(response.Header.Get("Cache-Control")) {
		_ = os.Remove(path)
		return response, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		_ = response.Body.Close()
		return nil, fmt.Errorf("read response for cache: %w", err)
	}
	if int64(len(body)) > maxBytes {
		response.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), response.Body))
		return response, nil
	}
	_ = response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(body))
	cached = &cachedHTTPResponse{
		StoredAt:  time.Now().UTC(),
		Server:    clientCacheServer(request.URL),
		TokenHash: clientTokenHash(request),
		Status:    response.StatusCode,
		Header:    response.Header.Clone(),
		Body:      body,
	}
	if err := writeCachedResponse(path, *cached, maxBytes); err != nil {
		logClient("warn", "cli.cache_write_failed", map[string]any{"error": err.Error()})
	}
	return response, nil
}

func clientCachePath(request *http.Request) string {
	key := strings.Join([]string{
		request.Method,
		request.URL.String(),
		request.Header.Get("Accept"),
		request.Header.Get("Accept-Language"),
		clientTokenHash(request),
	}, "\n")
	digest := sha256.Sum256([]byte(key))
	return filepath.Join(clientHTTPCacheDir(), hex.EncodeToString(digest[:])+".json")
}

func clientHTTPCacheDir() string { return filepath.Join(clientCacheDir(), "http") }

func clientTokenHash(request *http.Request) string {
	token := strings.TrimSpace(request.Header.Get("Authorization"))
	if scheme, credential, ok := strings.Cut(token, " "); ok && strings.EqualFold(scheme, "Bearer") {
		token = strings.TrimSpace(credential)
	}
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:])
}

func clientCacheServer(target *url.URL) string {
	return strings.ToLower(target.Scheme) + "://" + strings.ToLower(target.Host)
}

func readCachedResponse(path string) (*cachedHTTPResponse, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("cached response is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cached cachedHTTPResponse
	if err := json.Unmarshal(data, &cached); err != nil {
		return nil, err
	}
	if cached.Status != http.StatusOK || cached.StoredAt.IsZero() || cached.Header == nil {
		return nil, errors.New("cached response is invalid")
	}
	return &cached, nil
}

func responseIsFresh(cached *cachedHTTPResponse, fallback time.Duration, now time.Time) bool {
	cacheControl := strings.ToLower(cached.Header.Get("Cache-Control"))
	if strings.Contains(cacheControl, "no-cache") {
		return false
	}
	lifetime := fallback
	maxAgeSet := false
	for _, directive := range strings.Split(cacheControl, ",") {
		name, value, found := strings.Cut(strings.TrimSpace(directive), "=")
		if !found || strings.TrimSpace(name) != "max-age" {
			continue
		}
		seconds, err := strconv.ParseInt(strings.Trim(strings.TrimSpace(value), "\""), 10, 64)
		if err == nil && seconds >= 0 {
			lifetime = time.Duration(seconds) * time.Second
			maxAgeSet = true
		}
		break
	}
	if expires := cached.Header.Get("Expires"); expires != "" && !maxAgeSet {
		if expiry, err := http.ParseTime(expires); err == nil {
			base := cached.StoredAt
			if date := cached.Header.Get("Date"); date != "" {
				if parsed, dateErr := http.ParseTime(date); dateErr == nil {
					base = parsed
				}
			}
			lifetime = expiry.Sub(base)
		}
	}
	if age := cached.Header.Get("Age"); age != "" {
		if seconds, err := strconv.ParseInt(strings.TrimSpace(age), 10, 64); err == nil && seconds > 0 {
			lifetime -= time.Duration(seconds) * time.Second
		}
	}
	return lifetime > 0 && now.Before(cached.StoredAt.Add(lifetime))
}

func cachedResponse(request *http.Request, cached *cachedHTTPResponse) *http.Response {
	return &http.Response{
		Status:        fmt.Sprintf("%d %s", cached.Status, http.StatusText(cached.Status)),
		StatusCode:    cached.Status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        cached.Header.Clone(),
		Body:          io.NopCloser(bytes.NewReader(cached.Body)),
		ContentLength: int64(len(cached.Body)),
		Request:       request,
	}
}

func writeCachedResponse(path string, cached cachedHTTPResponse, maxBytes int64) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(directory, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return nil
	}
	tmp, err := os.CreateTemp(directory, ".cache-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	return trimClientCache(directory, maxBytes)
}

func invalidateClientCache(request *http.Request) error {
	directory := clientHTTPCacheDir()
	entries, err := os.ReadDir(directory)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	server := clientCacheServer(request.URL)
	tokenHash := clientTokenHash(request)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(directory, entry.Name())
		cached, err := readCachedResponse(path)
		if err != nil {
			_ = os.Remove(path)
			continue
		}
		if cached.Server == server && cached.TokenHash == tokenHash {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

func mergeRevalidatedHeaders(cached, update http.Header) {
	for name, values := range update {
		cached.Del(name)
		for _, value := range values {
			cached.Add(name, value)
		}
	}
}

func trimClientCache(directory string, maxBytes int64) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	type cacheFile struct {
		path string
		mod  time.Time
		size int64
	}
	files := make([]cacheFile, 0, len(entries))
	var total int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, cacheFile{path: filepath.Join(directory, entry.Name()), mod: info.ModTime(), size: info.Size()})
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	for _, file := range files {
		if total <= maxBytes {
			break
		}
		if err := os.Remove(file.path); err != nil && !os.IsNotExist(err) {
			return err
		}
		total -= file.size
	}
	return nil
}

func cacheControlDisablesStorage(value string) bool {
	for _, directive := range strings.Split(strings.ToLower(value), ",") {
		if strings.TrimSpace(directive) == "no-store" {
			return true
		}
	}
	return false
}
