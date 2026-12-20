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
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type cachedHTTPResponse struct {
	StoredAt time.Time   `json:"stored_at"`
	Status   int         `json:"status"`
	Header   http.Header `json:"header"`
	Body     []byte      `json:"body"`
}

func doClientRequest(ctx context.Context, client *http.Client, request *http.Request, retries int, delay time.Duration, cfg clientConfig) (*http.Response, error) {
	if !cfg.Cache.Enabled || request.Method != http.MethodGet {
		return doWithRetry(ctx, client, request, retries, delay)
	}
	ttl, err := time.ParseDuration(cfg.Cache.TTL)
	if err != nil || ttl <= 0 {
		return nil, errors.New("cache.ttl in cli.yml must be a positive duration")
	}
	maxBytes, err := parseClientSize(cfg.Cache.MaxSize)
	if err != nil {
		return nil, fmt.Errorf("cache.max_size in cli.yml: %w", err)
	}
	path := clientCachePath(request)
	if cached, cacheErr := readCachedResponse(path, ttl); cacheErr == nil {
		return cachedResponse(request, cached), nil
	}
	response, err := doWithRetry(ctx, client, request, retries, delay)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK || cacheControlDisablesStorage(response.Header.Get("Cache-Control")) {
		return response, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if err != nil {
		return nil, fmt.Errorf("read response for cache: %w", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	if int64(len(body)) <= maxBytes {
		cached := cachedHTTPResponse{StoredAt: time.Now().UTC(), Status: response.StatusCode, Header: response.Header.Clone(), Body: body}
		if err := writeCachedResponse(path, cached, maxBytes); err != nil {
			logClient("warn", "cli.cache_write_failed", map[string]any{"error": err.Error()})
		}
	}
	return response, nil
}

func clientCachePath(request *http.Request) string {
	credential := strings.TrimSpace(request.Header.Get("Authorization"))
	digest := sha256.Sum256([]byte(request.Method + "\n" + request.URL.String() + "\n" + fmt.Sprintf("%x", sha256.Sum256([]byte(credential)))))
	return filepath.Join(clientCacheDir(), hex.EncodeToString(digest[:])+".json")
}

func readCachedResponse(path string, ttl time.Duration) (*cachedHTTPResponse, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cached cachedHTTPResponse
	if err := json.Unmarshal(data, &cached); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	if cached.Status != http.StatusOK || cached.StoredAt.IsZero() || time.Since(cached.StoredAt) > ttl {
		_ = os.Remove(path)
		return nil, errors.New("cached response expired or invalid")
	}
	return &cached, nil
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
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(cached)
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cache-*.tmp")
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
	return trimClientCache(filepath.Dir(path), maxBytes)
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
		directive = strings.TrimSpace(directive)
		if directive == "no-store" || directive == "no-cache" || directive == "private" {
			return true
		}
	}
	return false
}
