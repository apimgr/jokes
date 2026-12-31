package route

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/cache"
	"github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
	"github.com/go-chi/chi/v5"
)

func TestDebugCacheLogHidesClientKeyAndRedactsErrors(t *testing.T) {
	previousWriter, previousFlags := log.Writer(), log.Flags()
	var output bytes.Buffer
	log.SetOutput(&output)
	log.SetFlags(0)
	SetDebugCacheLogging(true)
	t.Cleanup(func() {
		SetDebugCacheLogging(false)
		log.SetOutput(previousWriter)
		log.SetFlags(previousFlags)
	})
	logCacheOperation("increment", "redis", "rate:read:192.0.2.40", true, time.Now(), 0, errors.New("token=secret-value"))
	message := output.String()
	if strings.Contains(message, "192.0.2.40") || strings.Contains(message, "secret-value") {
		t.Fatalf("debug cache log exposed sensitive data: %s", message)
	}
	if !strings.Contains(message, "operation=increment") || !strings.Contains(message, "hit=true") || !strings.Contains(message, "[REDACTED]") {
		t.Fatalf("debug cache log is missing operation or redaction metadata: %s", message)
	}
}

func TestProbeLocalRateLimitCacheDoesNotRetainProbeEntry(t *testing.T) {
	apiRateLimiter.Lock()
	previous := make(map[string]rateWindow, len(apiRateLimiter.clients))
	for key, value := range apiRateLimiter.clients {
		previous[key] = value
	}
	apiRateLimiter.Unlock()
	if err := probeLocalRateLimitCache(); err != nil {
		t.Fatalf("probe local rate-limit cache: %v", err)
	}
	apiRateLimiter.Lock()
	defer apiRateLimiter.Unlock()
	if len(apiRateLimiter.clients) != len(previous) {
		t.Fatalf("local rate-limit cache retained a health probe entry: got %d entries, before %d", len(apiRateLimiter.clients), len(previous))
	}
	for key, value := range previous {
		if apiRateLimiter.clients[key] != value {
			t.Errorf("local rate-limit cache entry %q changed during health probe", key)
		}
	}
}

type fallbackSnapshotSource struct {
	buckets []database.RateLimitBucket
}

func (source fallbackSnapshotSource) Snapshot(context.Context) ([]database.RateLimitBucket, error) {
	return source.buckets, nil
}

func TestWeightedRateFallbackSeedsAndUsesSlidingWindows(t *testing.T) {
	weightedRateFallback.Lock()
	previous := weightedRateFallback.buckets
	weightedRateFallback.buckets = make(map[string]weightedFallbackBucket)
	weightedRateFallback.Unlock()
	t.Cleanup(func() {
		weightedRateFallback.Lock()
		weightedRateFallback.buckets = previous
		weightedRateFallback.Unlock()
	})

	seedRateLimitFallback(context.Background(), fallbackSnapshotSource{buckets: []database.RateLimitBucket{{
		Key: "rate:seeded", Count: 10, Previous: 5, WindowStart: 100, UpdatedAt: 100,
	}}})
	count, _ := observeRateLimitIncrement("rate:seeded", 10*time.Second, time.Unix(109, 0))
	if count != 12 {
		t.Fatalf("weighted count before boundary = %d, want 12", count)
	}
	count, _ = observeRateLimitIncrement("rate:seeded", 10*time.Second, time.Unix(115, 0))
	if count != 7 {
		t.Fatalf("weighted count in second window = %d, want 7", count)
	}
	count, _ = observeRateLimitIncrement("rate:seeded", 10*time.Second, time.Unix(120, 0))
	if count != 2 {
		t.Fatalf("weighted count after prior window expires = %d, want 2", count)
	}
}

func TestFlushRateLimitFallbackWritesSnapshotOnlyDuringFallback(t *testing.T) {
	previousExternal := externalRateLimitCounter.Load()
	previousPersistent := persistentRateLimitCounter.Load()
	previousUnavailable := rateLimitCacheUnavailable.Load()
	previousStoreUnavailable := rateLimitStoreUnavailable.Load()
	weightedRateFallback.Lock()
	previousBuckets := weightedRateFallback.buckets
	weightedRateFallback.buckets = map[string]weightedFallbackBucket{
		"rate:test": {windowStart: 100, current: 4, previous: 2, updated: time.Now()},
	}
	weightedRateFallback.Unlock()
	t.Cleanup(func() {
		externalRateLimitCounter.Store(previousExternal)
		persistentRateLimitCounter.Store(previousPersistent)
		rateLimitCacheUnavailable.Store(previousUnavailable)
		rateLimitStoreUnavailable.Store(previousStoreUnavailable)
		weightedRateFallback.Lock()
		weightedRateFallback.buckets = previousBuckets
		weightedRateFallback.Unlock()
	})
	counter := &testRateLimitCounter{}
	SetPersistentRateLimitCounter(counter)
	SetRateLimitCounter(&testRateLimitCounter{})
	rateLimitCacheUnavailable.Store(false)
	rateLimitStoreUnavailable.Store(false)
	if err := FlushRateLimitFallback(context.Background()); err != nil {
		t.Fatalf("FlushRateLimitFallback() without fallback error = %v", err)
	}
	if len(counter.flushed) != 0 {
		t.Fatalf("healthy backend flushed fallback rows: %+v", counter.flushed)
	}
	rateLimitCacheUnavailable.Store(true)
	if err := FlushRateLimitFallback(context.Background()); err != nil {
		t.Fatalf("FlushRateLimitFallback() error = %v", err)
	}
	if len(counter.flushed) != 1 || counter.flushed[0].Key != "rate:test" || counter.flushed[0].Count != 4 || counter.flushed[0].Previous != 2 {
		t.Fatalf("flushed fallback snapshot = %+v", counter.flushed)
	}
}

func TestDefaultRateLimitUsesMemoryAndFlushesSnapshot(t *testing.T) {
	previousExternal := externalRateLimitCounter.Load()
	previousPersistent := persistentRateLimitCounter.Load()
	previousCacheUnavailable := rateLimitCacheUnavailable.Load()
	previousStoreUnavailable := rateLimitStoreUnavailable.Load()
	weightedRateFallback.Lock()
	previousBuckets := weightedRateFallback.buckets
	weightedRateFallback.buckets = make(map[string]weightedFallbackBucket)
	weightedRateFallback.Unlock()
	t.Cleanup(func() {
		externalRateLimitCounter.Store(previousExternal)
		persistentRateLimitCounter.Store(previousPersistent)
		rateLimitCacheUnavailable.Store(previousCacheUnavailable)
		rateLimitStoreUnavailable.Store(previousStoreUnavailable)
		weightedRateFallback.Lock()
		weightedRateFallback.buckets = previousBuckets
		weightedRateFallback.Unlock()
	})

	counter := &testRateLimitCounter{}
	SetRateLimitCounter(nil)
	SetPersistentRateLimitCounter(counter)
	rateLimitCacheUnavailable.Store(false)
	rateLimitStoreUnavailable.Store(false)
	first, _ := incrementRateLimit(context.Background(), "read", "default-client", time.Minute)
	second, _ := incrementRateLimit(context.Background(), "read", "default-client", time.Minute)
	if first != 1 || second != 2 {
		t.Fatalf("in-process default counts = %d, %d; want 1, 2", first, second)
	}
	if counter.increments != 0 {
		t.Fatalf("default SQLite counter received %d per-request increments", counter.increments)
	}
	if err := FlushRateLimitFallback(context.Background()); err != nil {
		t.Fatalf("FlushRateLimitFallback() error = %v", err)
	}
	if len(counter.flushed) != 1 || counter.flushed[0].Count != 2 {
		t.Fatalf("persisted default counter snapshot = %+v; want one bucket with count 2", counter.flushed)
	}
}

type testRateLimitCounter struct {
	increments int
	counts  map[string]int64
	retry   time.Duration
	err     error
	keys    []string
	flushed []database.RateLimitBucket
}

func TestHealthReportsLocalCounterFallbackOnlyWhenExternalBackendsFail(t *testing.T) {
	SetRateLimitCounter(nil)
	SetPersistentRateLimitCounter(nil)
	SetRateLimitCounter(&testRateLimitCounter{err: errors.New("external cache unavailable")})
	SetPersistentRateLimitCounter(&testRateLimitCounter{err: errors.New("database counter unavailable")})
	t.Cleanup(func() {
		SetRateLimitCounter(nil)
		SetPersistentRateLimitCounter(nil)
	})

	incrementRateLimit(context.Background(), "read", "test-client", time.Minute)
	if !server.HealthSnapshot().Features.Cache.Fallback {
		t.Fatal("health feature cache.fallback is false while local counters serve after external backends fail")
	}
}

func (counter *testRateLimitCounter) Increment(_ context.Context, key string, _ time.Duration) (int64, time.Duration, error) {
	counter.increments++
	counter.keys = append(counter.keys, key)
	if counter.counts == nil {
		counter.counts = make(map[string]int64)
	}
	counter.counts[key]++
	return counter.counts[key], counter.retry, counter.err
}

func (counter *testRateLimitCounter) FlushSnapshot(_ context.Context, buckets []database.RateLimitBucket) error {
	counter.flushed = append(counter.flushed, buckets...)
	return nil
}

func TestConfiguredRequestBodyLimit(t *testing.T) {
	previous := requestBodySizeLimit()
	SetMaxRequestBodySize(4)
	t.Cleanup(func() { SetMaxRequestBodySize(previous) })
	router := chi.NewRouter()
	SetupRoutesWithLimits(router, false, 120, time.Minute)
	router.Post("/body-limit", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	request := httptest.NewRequest(http.MethodPost, "/body-limit", strings.NewReader("12345"))
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d, want %d", response.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestMalformedGraphQLRequestUsesGraphQLErrorResponse(t *testing.T) {
	router := chi.NewRouter()
	router.Use(CanonicalJSONEnvelopeMiddleware())
	SetupRoutesWithLimits(router, false, 120, time.Minute)
	request := httptest.NewRequest(http.MethodPost, "/api/graphql", strings.NewReader("{"))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("GraphQL malformed request status = %d, body %s", response.Code, response.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode GraphQL error response: %v", err)
	}
	errorsValue, ok := payload["errors"].([]any)
	if !ok || len(errorsValue) != 1 {
		t.Fatalf("GraphQL malformed request response = %#v, want one error", payload)
	}
	graphqlError, ok := errorsValue[0].(map[string]any)
	if !ok || graphqlError["message"] == "" {
		t.Fatalf("GraphQL malformed request error = %#v, want a message", errorsValue[0])
	}
	if _, exists := payload["ok"]; exists {
		t.Fatalf("GraphQL error response used canonical envelope: %#v", payload)
	}
}

func TestDatabaseSyncMiddlewareRejectsWritesWithMaintenanceContract(t *testing.T) {
	middleware := DatabaseSyncMiddleware(func() bool { return true })
	handler := middleware(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusCreated)
	}))
	request := httptest.NewRequest(http.MethodPost, "/api/v1/contact", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") != "5" {
		t.Fatalf("database sync response = status %d, Retry-After %q", response.Code, response.Header().Get("Retry-After"))
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode sync response: %v", err)
	}
	details, ok := body["details"].(map[string]any)
	if body["error"] != "MAINTENANCE" || !ok || details["reason"] != "database_sync" {
		t.Fatalf("database sync error body = %#v", body)
	}

	readResponse := httptest.NewRecorder()
	handler.ServeHTTP(readResponse, httptest.NewRequest(http.MethodGet, "/api/v1/jokes", nil))
	if readResponse.Code != http.StatusCreated {
		t.Fatalf("database sync read status = %d, want handler status %d", readResponse.Code, http.StatusCreated)
	}
}

func init() {
}

const firstPublicJokeID = "00000000-0000-4000-8000-000000000001"

func loadFixture(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "jokes.json")

	data := models.JokesData{
		Jokes: []models.Joke{
			{ID: 1, Joke: "Chuck Norris counted to infinity twice.", Categories: []string{"dev"}},
			{ID: 2, Joke: "Chuck Norris can divide by zero.", Categories: []string{"dev"}},
		},
		Categories: []string{"dev"},
	}

	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("failed to marshal fixture: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("failed to write fixture: %v", err)
	}
	if err := models.LoadJokes(path); err != nil {
		t.Fatalf("LoadJokes() error = %v", err)
	}
	models.SetPublicIDs(map[int]string{1: firstPublicJokeID, 2: "00000000-0000-4000-8000-000000000002"})
}

func newTestRouter(t *testing.T) *chi.Mux {
	t.Helper()
	SetRateLimitCounter(nil)
	SetPersistentRateLimitCounter(nil)
	SetRateLimitPolicy(RateLimitPolicy{
		ReadRequests: 120, ReadWindow: time.Minute, WriteRequests: 10, WriteWindow: time.Minute,
		HealthRequests: 120, HealthWindow: time.Minute, StrictRequests: 10, StrictWindow: 15 * time.Minute,
		AuthFailures: 5, AuthFailureWindow: 15 * time.Minute, GlobalBurst: 240, GlobalWindow: time.Minute,
	})
	apiRateLimiter.Lock()
	apiRateLimiter.clients = make(map[string]rateWindow)
	apiRateLimiter.Unlock()
	weightedRateFallback.Lock()
	weightedRateFallback.buckets = make(map[string]weightedFallbackBucket)
	weightedRateFallback.Unlock()
	if err := server.InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	router := chi.NewRouter()
	SetupRoutes(router, 120)
	return router
}

func TestSetupRoutesRegistersEndpoints(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)

	tests := []struct {
		name   string
		method string
		path   string
	}{
		{"versioned server healthz", http.MethodGet, "/api/v1/server/healthz"},
		{"unversioned autodiscovery", http.MethodGet, "/api/autodiscover"},
		{"versioned API root", http.MethodGet, "/api/v1/"},
		{"canonical versioned API root", http.MethodGet, "/api/v1"},
		{"versioned health text", http.MethodGet, "/api/v1/server/healthz.txt"},
		{"unversioned health alias", http.MethodGet, "/api/healthz"},
		{"unversioned health text alias", http.MethodGet, "/api/healthz.txt"},
		{"openapi json", http.MethodGet, "/api/swagger"},
		{"jokes count", http.MethodGet, "/api/v1/jokes/count"},
		{"joke by opaque id text", http.MethodGet, "/api/v1/jokes/" + firstPublicJokeID + ".txt"},
		{"token list", http.MethodGet, "/api/v1/server/preferences/tokens"},
		{"token issue", http.MethodPost, "/api/v1/server/preferences/tokens/primary"},
		{"token reveal primary", http.MethodPost, "/api/v1/server/preferences/tokens/primary/reveal"},
		{"token rotate primary", http.MethodPost, "/api/v1/server/preferences/tokens/primary/rotate"},
		{"token create linked", http.MethodPost, "/api/v1/server/preferences/tokens"},
		{"token reveal linked", http.MethodPost, "/api/v1/server/preferences/tokens/018f6f2a-4f31-7c20-91a4-112233445566/reveal"},
		{"token update linked", http.MethodPatch, "/api/v1/server/preferences/tokens/018f6f2a-4f31-7c20-91a4-112233445566"},
		{"token revoke linked", http.MethodDelete, "/api/v1/server/preferences/tokens/018f6f2a-4f31-7c20-91a4-112233445566"},
		{"auth check", http.MethodGet, "/api/v1/server/auth/check"},
		{"canonical MCP", http.MethodPost, "/api/v1/server/mcp"},
		{"MCP API alias", http.MethodPost, "/api/mcp"},
		{"MCP root alias", http.MethodPost, "/mcp"},
		{"contact form submission", http.MethodPost, "/server/contact"},
		{"contact API submission", http.MethodPost, "/api/v1/server/contact"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			if w.Code == http.StatusNotFound {
				var body map[string]string
				if err := json.Unmarshal(w.Body.Bytes(), &body); err == nil && body["value"] == "Endpoint not found" {
					t.Errorf("%s %s hit the custom 404 handler, want a registered route", tt.method, tt.path)
				}
			}
		})
	}
}

func TestPrimaryTokenRevealAndRotateAPIRoutes(t *testing.T) {
	loadFixture(t)
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "tokens.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("open token database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure token schema: %v", err)
	}
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 25)
	if err != nil {
		t.Fatalf("create token manager: %v", err)
	}
	_, primary, _, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatalf("issue primary token: %v", err)
	}
	server.SetTokenManager(manager, "test_owner", "8760h")
	t.Cleanup(func() { server.SetTokenManager(nil, "", "") })
	router := newTestRouter(t)
	SetRateLimitAllowlist([]string{"192.0.2.0/24"})
	t.Cleanup(func() { SetRateLimitAllowlist(nil) })

	allowlistedRequest := httptest.NewRequest(http.MethodGet, "/api/v1/server/preferences/tokens", nil)
	allowlistedRequest.RemoteAddr = "192.0.2.44:1234"
	allowlistedRequest.Header.Set("Accept", "application/json")
	allowlistedResponse := httptest.NewRecorder()
	router.ServeHTTP(allowlistedResponse, allowlistedRequest)
	if allowlistedResponse.Code != http.StatusUnauthorized {
		t.Fatalf("allowlisted unauthenticated token list status = %d, want %d: %s", allowlistedResponse.Code, http.StatusUnauthorized, allowlistedResponse.Body.String())
	}

	request := httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/tokens/primary/reveal", nil)
	request.Header.Set("Authorization", "Bearer "+primary)
	request.Header.Set("Accept", "application/json")
	revealed := httptest.NewRecorder()
	router.ServeHTTP(revealed, request)
	if revealed.Code != http.StatusOK || !strings.Contains(revealed.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("primary reveal status/body/cache = %d/%q/%q", revealed.Code, revealed.Body.String(), revealed.Header().Get("Cache-Control"))
	}
	var revealedEnvelope struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(revealed.Body.Bytes(), &revealedEnvelope); err != nil || revealedEnvelope.Data.Token != primary {
		t.Fatalf("primary reveal envelope = %#v, err %v", revealedEnvelope, err)
	}
	identity, err := manager.Authenticate(context.Background(), primary)
	if err != nil {
		t.Fatalf("authenticate primary token: %v", err)
	}
	_, linkedRecord, err := manager.CreateLinked(context.Background(), identity.OwnerID, "route-test", "never")
	if err != nil {
		t.Fatalf("create linked token: %v", err)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/tokens/"+linkedRecord.PublicID+"/reveal", nil)
	request.Header.Set("Authorization", "Bearer "+primary)
	request.Header.Set("Accept", "application/json")
	linkedReveal := httptest.NewRecorder()
	router.ServeHTTP(linkedReveal, request)
	if linkedReveal.Code != http.StatusOK || !strings.Contains(linkedReveal.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("linked reveal status/cache = %d/%q: %s", linkedReveal.Code, linkedReveal.Header().Get("Cache-Control"), linkedReveal.Body.String())
	}

	request = httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/tokens/primary/rotate", nil)
	request.Header.Set("Authorization", "Bearer "+primary)
	request.Header.Set("Accept", "application/json")
	rotated := httptest.NewRecorder()
	router.ServeHTTP(rotated, request)
	if rotated.Code != http.StatusOK || !strings.Contains(rotated.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("primary rotate status/cache = %d/%q: %s", rotated.Code, rotated.Header().Get("Cache-Control"), rotated.Body.String())
	}
	var envelope struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rotated.Body.Bytes(), &envelope); err != nil || envelope.Data.Token == "" || envelope.Data.Token == primary {
		t.Fatalf("primary rotate response = %#v, err %v", envelope, err)
	}
	if _, err := manager.Authenticate(context.Background(), envelope.Data.Token); err != nil {
		t.Fatalf("rotated primary token is not valid: %v", err)
	}

	request = httptest.NewRequest(http.MethodPost, "/api/v1/server/preferences/tokens/primary/reveal", nil)
	request.Header.Set("Accept", "application/json")
	request.AddCookie(&http.Cookie{Name: "test_owner", Value: envelope.Data.Token})
	cookieOnly := httptest.NewRecorder()
	router.ServeHTTP(cookieOnly, request)
	if cookieOnly.Code != http.StatusForbidden {
		t.Fatalf("cookie-only API reveal status = %d, want %d", cookieOnly.Code, http.StatusForbidden)
	}
}

func TestPageJSONNegotiationUsesPairedAPIHandlers(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	server.RegisterPageRoutes(router)
	compared := 0
	for _, page := range server.RegisteredPageRoutes() {
		if page.JSONPath == "" {
			continue
		}
		pagePath := page.TestPath
		if queryIndex := strings.IndexByte(pagePath, '?'); queryIndex >= 0 {
			pagePath = pagePath[:queryIndex]
		}
		apiSegments := strings.Split(strings.Trim(page.JSONPath, "/"), "/")
		patternSegments := strings.Split(strings.Trim(page.Path, "/"), "/")
		testSegments := strings.Split(strings.Trim(pagePath, "/"), "/")
		for index, segment := range apiSegments {
			if !strings.HasPrefix(segment, "{") {
				continue
			}
			for patternIndex, patternSegment := range patternSegments {
				if segment == patternSegment && patternIndex < len(testSegments) {
					apiSegments[index] = testSegments[patternIndex]
					break
				}
			}
		}
		apiPath := server.APIBasePath() + "/" + strings.Join(apiSegments, "/")
		t.Run(page.Path, func(t *testing.T) {
			pageRequest := httptest.NewRequest(http.MethodGet, pagePath, nil)
			pageRequest.Header.Set("Accept", "application/json")
			pageResponse := httptest.NewRecorder()
			router.ServeHTTP(pageResponse, pageRequest)

			apiRequest := httptest.NewRequest(http.MethodGet, apiPath, nil)
			apiRequest.Header.Set("Accept", "application/json")
			apiResponse := httptest.NewRecorder()
			router.ServeHTTP(apiResponse, apiRequest)
			if pageResponse.Code != apiResponse.Code {
				t.Fatalf("page/API statuses differ: %d != %d", pageResponse.Code, apiResponse.Code)
			}
			if pageResponse.Header().Get("Content-Type") != apiResponse.Header().Get("Content-Type") {
				t.Fatalf("page/API Content-Type differs: %q != %q", pageResponse.Header().Get("Content-Type"), apiResponse.Header().Get("Content-Type"))
			}
			var pageJSON, apiJSON any
			if err := json.Unmarshal(pageResponse.Body.Bytes(), &pageJSON); err != nil {
				t.Fatalf("decode page JSON: %v", err)
			}
			if err := json.Unmarshal(apiResponse.Body.Bytes(), &apiJSON); err != nil {
				t.Fatalf("decode API JSON: %v", err)
			}
			if page.Path == "/server/contact" || page.Path == "/random" {
				if !reflect.DeepEqual(jsonResponseShape(pageJSON), jsonResponseShape(apiJSON)) {
					t.Fatalf("page/API JSON schemas differ:\npage: %s\napi: %s", pageResponse.Body.String(), apiResponse.Body.String())
				}
			} else {
				if page.Path == "/server/healthz" {
					for _, value := range []any{pageJSON, apiJSON} {
						object, ok := value.(map[string]any)
						if !ok {
							continue
						}
						delete(object, "uptime")
						delete(object, "timestamp")
						if stats, ok := object["stats"].(map[string]any); ok {
							delete(stats, "requests_total")
							delete(stats, "requests_24h")
						}
					}
				}
				if !reflect.DeepEqual(pageJSON, apiJSON) {
					t.Fatalf("page/API JSON differs:\npage: %s\napi: %s", pageResponse.Body.String(), apiResponse.Body.String())
				}
			}
		})
		compared++
	}
	if compared == 0 {
		t.Fatal("the registered page inventory has no API-paired pages to verify")
	}
}

func jsonResponseShape(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		shape := make(map[string]any, len(typed))
		for key, child := range typed {
			shape[key] = jsonResponseShape(child)
		}
		return shape
	case []any:
		shape := make([]any, len(typed))
		for index, child := range typed {
			shape[index] = jsonResponseShape(child)
		}
		return shape
	case nil:
		return "null"
	default:
		return reflect.TypeOf(value).String()
	}
}

func TestPageJSONNegotiationSpecialCases(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	server.RegisterPageRoutes(router)

	request := httptest.NewRequest(http.MethodGet, "/server/preferences/tokens", nil)
	request.Header.Set("Accept", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotAcceptable {
		t.Fatalf("tokens page JSON status = %d, want %d", response.Code, http.StatusNotAcceptable)
	}
	if response.Header().Get("Content-Type") != "application/json; charset=utf-8" || !strings.Contains(response.Body.String(), `"error": "NOT_ACCEPTABLE"`) {
		t.Fatalf("tokens page JSON response = %q %q", response.Header().Get("Content-Type"), response.Body.String())
	}

	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("Accept", "application/json;q=0")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("q=0 JSON preference unexpectedly selected %q", response.Header().Get("Content-Type"))
	}

	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("User-Agent", "jokes-cli/test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("own client without Accept header got %q, want JSON", response.Header().Get("Content-Type"))
	}

	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("User-Agent", "jokes-cli/test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("explicit HTML preference from own client got %q", response.Header().Get("Content-Type"))
	}

	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Lynx/2.9")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("explicit JSON preference from text browser got %q", response.Header().Get("Content-Type"))
	}

	request = httptest.NewRequest(http.MethodGet, "/server/about", nil)
	request.Header.Set("Accept", "text/plain")
	request.Header.Set("User-Agent", "w3m/0.5")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("explicit text preference from text browser got %q", response.Header().Get("Content-Type"))
	}
}

func TestRegisteredPagesHaveAPIJSONPairsOrExplicitExceptions(t *testing.T) {
	for _, page := range server.RegisteredPageRoutes() {
		switch page.Path {
		case "/server/preferences/tokens", "/server/security/report/{tracking_id}":
			continue
		}
		if page.JSONPath == "" {
			t.Errorf("page %s has no JSON API pair", page.Path)
			continue
		}
		contractPath := "/api/{api_version}" + page.JSONPath
		if _, exists := apiregistry.Default().Find(http.MethodGet, contractPath); !exists {
			t.Errorf("page %s JSON pair %s is missing from the API registry", page.Path, contractPath)
		}
	}
}

func TestSetupRoutesUsesConfiguredAPIVersion(t *testing.T) {
	server.SetDiscoveryConfig("jokes", "", "v9", 120, "", "", "", time.Time{})
	t.Cleanup(func() { server.SetDiscoveryConfig("jokes", "", "v1", 120, "", "", "", time.Time{}) })
	router := newTestRouter(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v9/server/healthz", nil))
	if response.Code == http.StatusNotFound {
		t.Fatalf("configured API route was not registered: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestGraphQLGetAliasMatchesCanonicalMissingQueryContract(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	paths := []string{"/api/v1/server/graphql", "/api/graphql"}
	responses := make([]*httptest.ResponseRecorder, 0, len(paths))
	for _, path := range paths {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		responses = append(responses, response)
	}
	canonical, alias := responses[0], responses[1]
	if canonical.Code != http.StatusUnprocessableEntity || alias.Code != canonical.Code {
		t.Fatalf("GraphQL GET status canonical/alias = %d/%d, want %d", canonical.Code, alias.Code, http.StatusUnprocessableEntity)
	}
	if canonical.Header().Get("Content-Type") != "application/graphql-response+json" || !reflect.DeepEqual(alias.Header(), canonical.Header()) {
		t.Fatalf("GraphQL GET alias headers = %#v, canonical headers = %#v", alias.Header(), canonical.Header())
	}
	if alias.Body.String() != canonical.Body.String() {
		t.Fatalf("GraphQL GET body differs between canonical and alias: %q != %q", canonical.Body.String(), alias.Body.String())
	}
}

func TestGraphQLPostAliasMatchesCanonicalResponse(t *testing.T) {
	loadFixture(t)
	paths := []string{"/api/v1/server/graphql", "/api/graphql"}
	responses := make([]*httptest.ResponseRecorder, 0, len(paths))
	for _, path := range paths {
		router := newTestRouter(t)
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"query":"{ stats { total } }"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		responses = append(responses, response)
	}
	canonical, alias := responses[0], responses[1]
	if canonical.Code != http.StatusOK {
		t.Fatalf("canonical GraphQL POST status = %d, body = %s", canonical.Code, canonical.Body.String())
	}
	if alias.Code != canonical.Code || !reflect.DeepEqual(alias.Header(), canonical.Header()) || alias.Body.String() != canonical.Body.String() {
		t.Fatalf("GraphQL POST alias differs from canonical: canonical=(%d, %v, %q), alias=(%d, %v, %q)", canonical.Code, canonical.Header(), canonical.Body.String(), alias.Code, alias.Header(), alias.Body.String())
	}
}

func TestOpenAPIAliasMatchesCanonicalResponse(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	paths := []string{"/api/v1/server/swagger", "/api/swagger"}
	responses := make([]*httptest.ResponseRecorder, 0, len(paths))
	for _, path := range paths {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		responses = append(responses, response)
	}
	canonical, alias := responses[0], responses[1]
	if alias.Code != canonical.Code || !reflect.DeepEqual(alias.Header(), canonical.Header()) || alias.Body.String() != canonical.Body.String() {
		t.Fatalf("OpenAPI alias differs from canonical route: canonical=(%d, %#v, %d bytes), alias=(%d, %#v, %d bytes)", canonical.Code, canonical.Header(), canonical.Body.Len(), alias.Code, alias.Header(), alias.Body.Len())
	}
	if !json.Valid(alias.Body.Bytes()) {
		t.Fatalf("OpenAPI alias returned invalid JSON: %s", alias.Body.String())
	}

	for _, path := range paths {
		request := httptest.NewRequest(http.MethodHead, path, nil)
		request.Header.Set("Accept", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != canonical.Code || response.Body.Len() != 0 || response.Header().Get("Content-Type") != canonical.Header().Get("Content-Type") {
			t.Errorf("HEAD %s response = status %d, body bytes %d, Content-Type %q; want GET metadata and no body", path, response.Code, response.Body.Len(), response.Header().Get("Content-Type"))
		}
	}
}

func TestMetricsAliasesMatchCanonicalResponses(t *testing.T) {
	loadFixture(t)
	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("jokes_requests_total 1\n"))
	})
	pairs := []struct{ canonical, alias string }{
		{"/api/v1/server/metrics", "/api/metrics"},
		{"/api/v1/server/metrics", "/metrics"},
		{"/api/v1/server/metrics/prometheus", "/api/metrics/prometheus"},
		{"/api/v1/server/metrics/prometheus", "/metrics/prometheus"},
	}
	for _, pair := range pairs {
		responses := make([]*httptest.ResponseRecorder, 0, 2)
		for _, path := range []string{pair.canonical, pair.alias} {
			router := newTestRouter(t)
			RegisterMetricsRoutes(map[string]http.Handler{"prometheus": handler}, true)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			responses = append(responses, response)
		}
		canonical, alias := responses[0], responses[1]
		if canonical.Code != http.StatusOK {
			t.Fatalf("canonical metrics GET %s status = %d, body = %s", pair.canonical, canonical.Code, canonical.Body.String())
		}
		if alias.Code != canonical.Code || !reflect.DeepEqual(alias.Header(), canonical.Header()) || alias.Body.String() != canonical.Body.String() {
			t.Errorf("metrics alias %s differs from canonical %s: canonical=(%d, %v, %q), alias=(%d, %v, %q)", pair.alias, pair.canonical, canonical.Code, canonical.Header(), canonical.Body.String(), alias.Code, alias.Header(), alias.Body.String())
		}
	}
}

func TestMCPAliasesShareUnauthorizedResponse(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	paths := []string{"/api/v1/server/mcp", "/api/mcp", "/mcp"}
	responses := make([]*httptest.ResponseRecorder, 0, len(paths))
	for _, path := range paths {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		responses = append(responses, response)
	}
	canonical := responses[0]
	if canonical.Code != http.StatusUnauthorized {
		t.Fatalf("canonical MCP without a token returned %d, want 401: %s", canonical.Code, canonical.Body.String())
	}
	for index, alias := range responses[1:] {
		if alias.Code != canonical.Code || !reflect.DeepEqual(alias.Header(), canonical.Header()) || alias.Body.String() != canonical.Body.String() {
			t.Errorf("MCP alias %s differs from canonical: status=%d headers=%#v body=%q; canonical status=%d headers=%#v body=%q", paths[index+1], alias.Code, alias.Header(), alias.Body.String(), canonical.Code, canonical.Header(), canonical.Body.String())
		}
	}
}

func TestMCPRejectsNonPostMethods(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	for _, path := range []string{"/api/v1/server/mcp", "/api/mcp", "/mcp"} {
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(method, path, nil))
			if response.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s status = %d, want 405", method, path, response.Code)
			}
		}
	}
}

func TestMethodNotAllowedIncludesMatchedRouteMethods(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/jokes/count", nil))
	if response.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/v1/jokes/count status = %d, want 405", response.Code)
	}
	allow := response.Header().Get("Allow")
	for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions} {
		if !strings.Contains(allow, method) {
			t.Errorf("Allow header %q does not include %s", allow, method)
		}
	}
}

func TestCORSUsesConfiguredOriginsAndCredentials(t *testing.T) {
	SetCORSConfig("https://clients.example.test")
	t.Cleanup(func() { SetCORSConfig("*") })
	router := newTestRouter(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.Header.Set("Origin", "https://clients.example.test")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "https://clients.example.test" || response.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("allowed origin headers = %q / %q", response.Header().Get("Access-Control-Allow-Origin"), response.Header().Get("Access-Control-Allow-Credentials"))
	}
	if got := response.Header().Get("Access-Control-Expose-Headers"); got != "X-Build, ETag, Retry-After" {
		t.Errorf("exposed response headers = %q", got)
	}
	if got := response.Header().Get("Access-Control-Allow-Headers"); got != "Content-Type, Accept, X-Requested-With, Authorization, X-CSRF-Token, X-XSRF-Token, MCP-Protocol-Version, Mcp-Method, Mcp-Name" {
		t.Errorf("allowed request headers = %q", got)
	}
	if got := response.Header().Get("Access-Control-Max-Age"); got != "86400" {
		t.Errorf("preflight max age = %q", got)
	}
	request = httptest.NewRequest(http.MethodOptions, "/api/v1/jokes/count", nil)
	request.Header.Set("Origin", "https://untrusted.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("disallowed preflight status = %d, want 403", response.Code)
	}
	request = httptest.NewRequest(http.MethodOptions, "/not/a/route", nil)
	request.Header.Set("Origin", "https://clients.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound || response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unknown-path preflight status/header = %d/%q, want 404/no CORS", response.Code, response.Header().Get("Access-Control-Allow-Origin"))
	}
	request = httptest.NewRequest(http.MethodOptions, "/api/v1/jokes/count", nil)
	request.Header.Set("Origin", "https://clients.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusNoContent {
		t.Fatalf("known-path preflight status = %d, want 204", response.Code)
	}
	if got := response.Header().Get("Access-Control-Allow-Methods"); got != "GET, HEAD, OPTIONS" {
		t.Errorf("known-path allowed methods = %q, want GET, HEAD, OPTIONS", got)
	}
	SetCORSConfig("")
	request = httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.Header.Set("Origin", "https://clients.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("disabled CORS emitted allow-origin %q", response.Header().Get("Access-Control-Allow-Origin"))
	}
	SetCORSConfig("*")
	request = httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.Header.Set("Origin", "https://anywhere.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Header().Get("Access-Control-Allow-Origin") != "*" || response.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Errorf("wildcard CORS headers = %q/%q, want wildcard without credentials", response.Header().Get("Access-Control-Allow-Origin"), response.Header().Get("Access-Control-Allow-Credentials"))
	}
}

func TestCORSRemotePolicyLearnsOnlyTrustedForwardedOrigin(t *testing.T) {
	server.ConfigureURLResolution("", []string{"10.1.2.3"}, "0.0.0.0", "64580")
	t.Cleanup(func() { server.ConfigureURLResolution("", nil, "", "") })
	SetCORSConfig("remote")
	t.Cleanup(func() { SetCORSConfig("*") })
	router := newTestRouter(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.RemoteAddr = "10.1.2.3:9000"
	request.Header.Set("X-Forwarded-Host", "api.example.test:8443")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("Origin", "https://api.example.test:8443")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "https://api.example.test:8443" {
		t.Fatalf("trusted learned origin = %q, want forwarded origin", got)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.RemoteAddr = "192.0.2.20:9000"
	request.Header.Set("X-Forwarded-Host", "attacker.example.test")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("Origin", "https://attacker.example.test")
	response = httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if got := response.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("untrusted forwarded origin emitted allow-origin %q", got)
	}
}

func TestSetupRoutesHasNoAdminManagement(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("/admin/dashboard status = %d, want 404 because IDEA.md excludes management routes", w.Code)
	}
}

func TestJokeByIDTextExtension(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/jokes/"+firstPublicJokeID+".txt", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/jokes/1.txt status = %d, want 200", response.Code)
	}
	if !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", response.Header().Get("Content-Type"))
	}
	if !strings.Contains(response.Body.String(), "infinity") {
		t.Errorf("plain text joke response = %q, want fixture joke", response.Body.String())
	}
}

func TestSetupRoutesCustom404(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)

	req := httptest.NewRequest(http.MethodGet, "/this/path/does/not/exist", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown path status = %d, want %d", w.Code, http.StatusNotFound)
	}

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to unmarshal 404 body: %v", err)
	}
	if body["ok"] != false || body["error"] != "NOT_FOUND" || body["message"] != "resource not found" {
		t.Errorf("404 body = %v, want canonical NOT_FOUND envelope", body)
	}
	if _, ok := body["details"].(map[string]any); !ok {
		t.Errorf("404 details = %T, want object", body["details"])
	}
}

func TestAPIRateLimitSetsRetryAfter(t *testing.T) {
	auditEvents := 0
	server.SetRequestAuditRecorder(func(request *http.Request, event string, details map[string]any) error {
		auditEvents++
		if event != "security.rate_limit_exceeded" || details["endpoint"] != "global" {
			t.Errorf("rate-limit audit event = %s %v", event, details)
		}
		if request.URL.Path != "/limited" {
			t.Errorf("rate-limit audit request path = %q", request.URL.Path)
		}
		return nil
	})
	t.Cleanup(func() { server.SetRequestAuditRecorder(nil) })
	SetRateLimitCounter(nil)
	apiRateLimiter.Lock()
	apiRateLimiter.clients = make(map[string]rateWindow)
	apiRateLimiter.Unlock()
	t.Cleanup(func() {
		apiRateLimiter.Lock()
		apiRateLimiter.clients = make(map[string]rateWindow)
		apiRateLimiter.Unlock()
	})
	router := chi.NewRouter()
	router.Use(apiRateLimit(1, time.Minute))
	router.Get("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for i, wantStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodGet, "/limited", nil)
		req.RemoteAddr = "192.0.2.10:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		if response.Code != wantStatus {
			t.Fatalf("request %d status = %d, want %d", i+1, response.Code, wantStatus)
		}
		if i == 1 && response.Header().Get("Retry-After") == "" {
			t.Fatal("rate limit response missing Retry-After")
		}
	}
	if auditEvents != 1 {
		t.Fatalf("rate-limit audit event count = %d, want one per rejected request", auditEvents)
	}
}

func TestAPIRateLimitUsesExternalCounter(t *testing.T) {
	counter := &testRateLimitCounter{retry: 2500 * time.Millisecond}
	SetRateLimitCounter(counter)
	t.Cleanup(func() { SetRateLimitCounter(nil) })
	router := chi.NewRouter()
	router.Use(apiRateLimit(1, time.Minute))
	router.Get("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for index, expectedStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		request := httptest.NewRequest(http.MethodGet, "/limited", nil)
		request.RemoteAddr = "192.0.2.17:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != expectedStatus {
			t.Fatalf("request %d status = %d, want %d", index+1, response.Code, expectedStatus)
		}
		if index == 1 && response.Header().Get("Retry-After") != "3" {
			t.Fatalf("Retry-After = %q, want rounded 3 seconds", response.Header().Get("Retry-After"))
		}
	}
	globalKey := "rate:" + server.RateLimitStorageKey("global", "ip:192.0.2.17")
	readKey := "rate:" + server.RateLimitStorageKey("read", "ip:192.0.2.17")
	if len(counter.keys) != 3 || counter.keys[0] != globalKey || counter.keys[1] != readKey || counter.keys[2] != counter.keys[0] || strings.Contains(strings.Join(counter.keys, " "), "192.0.2.17") {
		t.Fatalf("external rate-limit keys = %v", counter.keys)
	}
}

func TestRateLimitClassesAndTorIdentity(t *testing.T) {
	policy, _ := currentRateLimitPolicy()
	readLimit, readWindow, readClass := classifyRateLimit(http.MethodGet, "/api/v1/jokes", policy)
	if readClass != "read" || readLimit != 120 || readWindow != time.Minute {
		t.Fatalf("read policy = (%d, %s, %s)", readLimit, readWindow, readClass)
	}
	writeLimit, _, writeClass := classifyRateLimit(http.MethodPost, "/api/v1/jokes", policy)
	if writeClass != "write" || writeLimit != 10 {
		t.Fatalf("write policy = (%d, %s)", writeLimit, writeClass)
	}
	strictLimit, strictWindow, strictClass := classifyRateLimit(http.MethodPost, "/api/v1/server/preferences/tokens/primary/rotate", policy)
	if strictClass != "strict" || strictLimit != 10 || strictWindow != 15*time.Minute {
		t.Fatalf("strict policy = (%d, %s, %s)", strictLimit, strictWindow, strictClass)
	}
	_, _, strictClass = classifyRateLimit(http.MethodPost, "/server/preferences/token/rotate", policy)
	if strictClass != "strict" {
		t.Fatalf("web token action class = %q, want strict", strictClass)
	}
	server.SetOverlayHosts("example.onion", "example.b32.i2p")
	t.Cleanup(func() { server.SetOverlayHosts("", "") })
	request := httptest.NewRequest(http.MethodGet, "http://example.onion/api/v1/jokes", nil)
	request.RemoteAddr = "127.0.0.1:5555"
	if identity, tor := rateLimitClientIdentity(request, "127.0.0.1"); !tor || identity != "tor" {
		t.Fatalf("Tor identity = (%q, %t), want (tor, true)", identity, tor)
	}
	spoofed := httptest.NewRequest(http.MethodGet, "http://attacker.onion/api/v1/jokes", nil)
	if identity, tor := rateLimitClientIdentity(spoofed, "192.0.2.5"); tor || identity != "192.0.2.5" {
		t.Fatalf("unpublished onion host identity = (%q, %t), want clearnet IP", identity, tor)
	}
	i2p := httptest.NewRequest(http.MethodGet, "http://example.b32.i2p/api/v1/jokes", nil)
	if identity, tor := rateLimitClientIdentity(i2p, "127.0.0.1"); !tor || identity != "i2p" {
		t.Fatalf("I2P identity = (%q, %t), want (i2p, true)", identity, tor)
	}
}

func TestMalformedBearerHeadersCountAsAuthenticationAttempts(t *testing.T) {
	for _, test := range []struct {
		header   string
		wantFail bool
	}{
		{header: "Bearer", wantFail: true},
		{header: "bearer token extra", wantFail: true},
		{header: "BearerX token", wantFail: true},
		{header: "Basic token", wantFail: false},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes", nil)
		request.Header.Set("Authorization", test.header)
		_, valid, attempted, _ := requestRateIdentity(request, "192.0.2.1")
		if valid {
			t.Fatalf("header %q unexpectedly validated", test.header)
		}
		if attempted != test.wantFail {
			t.Errorf("header %q attempted=%t, want %t", test.header, attempted, test.wantFail)
		}
	}
}

func TestAPIRateLimitFallsBackLocallyWhenExternalCounterFails(t *testing.T) {
	apiRateLimiter.Lock()
	apiRateLimiter.clients = make(map[string]rateWindow)
	apiRateLimiter.Unlock()
	counter := &testRateLimitCounter{err: context.DeadlineExceeded}
	SetRateLimitCounter(counter)
	t.Cleanup(func() {
		SetRateLimitCounter(nil)
		apiRateLimiter.Lock()
		apiRateLimiter.clients = make(map[string]rateWindow)
		apiRateLimiter.Unlock()
	})
	router := chi.NewRouter()
	router.Use(apiRateLimit(1, time.Minute))
	router.Get("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for index, expectedStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		request := httptest.NewRequest(http.MethodGet, "/limited", nil)
		request.RemoteAddr = "192.0.2.18:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != expectedStatus {
			t.Fatalf("fallback request %d status = %d, want %d", index+1, response.Code, expectedStatus)
		}
	}
	var _ cache.Counter = counter
}

func TestAPIRateLimitAllowlistBypassesLimit(t *testing.T) {
	apiRateLimiter.Lock()
	apiRateLimiter.clients = make(map[string]rateWindow)
	apiRateLimiter.Unlock()
	SetRateLimitAllowlist([]string{"192.0.2.0/24"})
	t.Cleanup(func() {
		SetRateLimitAllowlist(nil)
		apiRateLimiter.Lock()
		apiRateLimiter.clients = make(map[string]rateWindow)
		apiRateLimiter.Unlock()
	})
	router := chi.NewRouter()
	router.Use(apiRateLimit(1, time.Minute))
	router.Get("/limited", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for index := 0; index < 3; index++ {
		request := httptest.NewRequest(http.MethodGet, "/limited", nil)
		request.RemoteAddr = "192.0.2.10:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("allowlisted request %d status = %d, want 200", index+1, response.Code)
		}
	}
}

func TestSetupRoutesWithLimitsRunsSecurityMiddlewareAfterRateLimit(t *testing.T) {
	apiRateLimiter.Lock()
	apiRateLimiter.clients = make(map[string]rateWindow)
	apiRateLimiter.Unlock()
	t.Cleanup(func() {
		apiRateLimiter.Lock()
		apiRateLimiter.clients = make(map[string]rateWindow)
		apiRateLimiter.Unlock()
	})
	router := chi.NewRouter()
	var securityChecks int
	SetupRoutesWithLimits(router, true, 1, time.Minute, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			securityChecks++
			next.ServeHTTP(w, r)
		})
	})
	router.Get("/ordered", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	for index, expectedStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		request := httptest.NewRequest(http.MethodGet, "/ordered", nil)
		request.RemoteAddr = "192.0.2.11:1234"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != expectedStatus {
			t.Fatalf("request %d status = %d, want %d", index+1, response.Code, expectedStatus)
		}
	}
	if securityChecks != 1 {
		t.Fatalf("security middleware ran %d times, want only the rate-limited request", securityChecks)
	}
}

func TestTextExtensionRoutesIncludingParameters(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	for _, path := range []string{
		"/api/v1/jokes/random.txt",
		"/api/v1/jokes/random/2.txt",
		"/api/v1/jokes/categories/dev.txt",
		"/api/v1/jokes/" + firstPublicJokeID + ".txt",
	} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, body=%s", path, response.Code, response.Body.String())
			}
			if contentType := response.Header().Get("Content-Type"); contentType != "text/plain; charset=utf-8" {
				t.Errorf("GET %s content type = %q", path, contentType)
			}
		})
	}
}

func TestHealthAPIUsesCanonicalStatusAndTextFormatting(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	for _, target := range []string{"/api/v1/server/healthz", "/api/healthz"} {
		t.Run(target, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, target, nil)
			request.Header.Set("Accept", "application/json")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("GET %s status = %d, want 503 while database/cache are unavailable", target, response.Code)
			}
			var payload map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil || payload["status"] != "unhealthy" || payload["project"] == nil {
				t.Fatalf("GET %s did not return the canonical health response: %s (err=%v)", target, response.Body.String(), err)
			}
		})
	}
	request := httptest.NewRequest(http.MethodGet, "/api/v1/server/healthz.txt", nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/plain") || !strings.Contains(response.Body.String(), "project.name:") {
		t.Fatalf("health .txt status/content/body = %d/%q/%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

func TestHealthAliasesMatchCanonicalResponses(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	pairs := []struct {
		name      string
		canonical string
		alias     string
		accept    string
	}{
		{name: "json", canonical: "/api/v1/server/healthz", alias: "/api/healthz", accept: "application/json"},
		{name: "text", canonical: "/api/v1/server/healthz.txt", alias: "/api/healthz.txt"},
	}
	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			responses := make([]*httptest.ResponseRecorder, 0, 2)
			for _, path := range []string{pair.canonical, pair.alias} {
				request := httptest.NewRequest(http.MethodGet, path, nil)
				if pair.accept != "" {
					request.Header.Set("Accept", pair.accept)
				}
				response := httptest.NewRecorder()
				router.ServeHTTP(response, request)
				responses = append(responses, response)
			}
			canonical, alias := responses[0], responses[1]
			if alias.Code != canonical.Code {
				t.Fatalf("health alias status = %d, canonical status = %d", alias.Code, canonical.Code)
			}
			if !reflect.DeepEqual(alias.Header(), canonical.Header()) {
				t.Fatalf("health alias headers = %#v, canonical headers = %#v", alias.Header(), canonical.Header())
			}
			if pair.name == "json" {
				var aliasDocument, canonicalDocument map[string]any
				if err := json.Unmarshal(alias.Body.Bytes(), &aliasDocument); err != nil {
					t.Fatalf("decode health alias JSON: %v", err)
				}
				if err := json.Unmarshal(canonical.Body.Bytes(), &canonicalDocument); err != nil {
					t.Fatalf("decode canonical health JSON: %v", err)
				}
				for _, document := range []map[string]any{aliasDocument, canonicalDocument} {
					delete(document, "uptime")
					delete(document, "timestamp")
					if stats, ok := document["stats"].(map[string]any); ok {
						delete(stats, "requests_total")
						delete(stats, "requests_24h")
					}
				}
				if !reflect.DeepEqual(aliasDocument, canonicalDocument) {
					t.Fatalf("health alias JSON differs from canonical route: alias=%s canonical=%s", alias.Body.String(), canonical.Body.String())
				}
				return
			}
			if alias.Body.String() != canonical.Body.String() {
				t.Fatalf("health alias body differs from canonical route: alias=%q canonical=%q", alias.Body.String(), canonical.Body.String())
			}
		})
	}
}

func TestPlainTextResponseFormatting(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"value string", `{"value":"plain"}`, "plain\n"},
		{"message fallback", `{"message":"fallback"}`, "fallback\n"},
		{"single joke", `{"value":{"joke":"one line"}}`, "one line\n"},
		{"two part joke", `{"value":{"setup":"setup","delivery":"punchline"}}`, "setup\npunchline\n"},
		{"joke list", `{"value":{"jokes":[{"joke":"first"},{"setup":"second","delivery":"last"}]}}`, "first\nsecond\nlast\n"},
		{"invalid json passthrough", "not-json", "not-json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := responseText([]byte(tt.body)); got != tt.want {
				t.Errorf("responseText() = %q, want %q", got, tt.want)
			}
		})
	}
	if got := requestIP("192.0.2.1:1234"); got != "192.0.2.1" {
		t.Errorf("requestIP(host:port) = %q", got)
	}
	if got := requestIP("2001:db8::1"); got != "2001:db8::1" {
		t.Errorf("requestIP(ip) = %q", got)
	}
	if got := requestIP("untrusted-value"); got != "unknown" {
		t.Errorf("requestIP(invalid) = %q", got)
	}
}

func TestNegotiatedTextPreservesJSONForBrowserRequests(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "browser-test")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
	}
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("content type = %q, want JSON", contentType)
	}
	var payload map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatalf("API response is invalid JSON: %s (%v)", response.Body.String(), err)
	}
	if payload["ok"] != true || payload["data"] == nil {
		t.Fatalf("API response does not use the canonical success envelope: %s", response.Body.String())
	}
}

func TestAcceptsExplicitRequiresExactAllowedMediaType(t *testing.T) {
	tests := []struct {
		name      string
		accept    string
		mediaType string
		want      bool
	}{
		{name: "exact JSON", accept: "application/json", mediaType: "application/json", want: true},
		{name: "case insensitive with parameters", accept: "Application/JSON; charset=utf-8", mediaType: "application/json", want: true},
		{name: "quality zero", accept: "application/json;q=0", mediaType: "application/json"},
		{name: "quality zero in list", accept: "application/json;q=0, text/plain", mediaType: "application/json"},
		{name: "invalid quality", accept: "text/plain;q=invalid", mediaType: "text/plain"},
		{name: "JSONP is not JSON", accept: "application/jsonp", mediaType: "application/json"},
		{name: "JSON sequence is not JSON", accept: "application/json-seq", mediaType: "application/json"},
		{name: "wildcard is not explicit", accept: "text/*", mediaType: "text/plain"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := acceptsExplicit(test.accept, test.mediaType); got != test.want {
				t.Errorf("acceptsExplicit(%q, %q) = %t, want %t", test.accept, test.mediaType, got, test.want)
			}
		})
	}
}

func TestNegotiatedTextIgnoresUnacceptedAndLookalikeMediaTypes(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	tests := []struct {
		name        string
		accept      string
		userAgent   string
		wantContent string
	}{
		{name: "CLI JSON quality zero falls back to text", accept: "application/json;q=0", userAgent: "curl/8.0", wantContent: "text/plain"},
		{name: "CLI JSONP is not an explicit JSON choice", accept: "application/jsonp", userAgent: "curl/8.0", wantContent: "text/plain"},
		{name: "empty user agent defaults to API JSON", wantContent: "application/json"},
		{name: "browser text quality zero falls back to JSON", accept: "text/plain;q=0", userAgent: "Mozilla/5.0", wantContent: "application/json"},
		{name: "browser explicit JSON remains JSON", accept: "application/json; profile=default", userAgent: "Mozilla/5.0", wantContent: "application/json"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
			request.Header.Set("Accept", test.accept)
			request.Header.Set("User-Agent", test.userAgent)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
			}
			if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, test.wantContent) {
				t.Errorf("Content-Type = %q, want prefix %q", contentType, test.wantContent)
			}
		})
	}
}

func TestNegotiatedTextExplicitJSONBeatsHTTPClientDetection(t *testing.T) {
	loadFixture(t)
	router := newTestRouter(t)
	request := httptest.NewRequest(http.MethodGet, "/api/v1/jokes/count", nil)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "Go-http-client/1.1")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", response.Code, response.Body.String())
	}
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
		t.Fatalf("content type = %q, want JSON despite the HTTP client user agent", contentType)
	}
	if !json.Valid(response.Body.Bytes()) {
		t.Fatalf("explicit JSON response is invalid: %s", response.Body.String())
	}
}

func TestFrontendTextNegotiationConvertsRenderedHTML(t *testing.T) {
	router := newTestRouter(t)
	router.Get("/text-probe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<html><body><h1>Jokes</h1><p>Read a good joke.</p><form><button>Submit</button></form></body></html>`)
	})
	request := httptest.NewRequest(http.MethodGet, "/text-probe", nil)
	request.Header.Set("Accept", "text/plain")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("status/content type = %d/%q", response.Code, response.Header().Get("Content-Type"))
	}
	if strings.Contains(response.Body.String(), "<html") || !strings.Contains(response.Body.String(), "Read a good joke.") || strings.Contains(response.Body.String(), "Submit") {
		t.Fatalf("plain-text response = %q", response.Body.String())
	}
}

func TestFrontendTextNegotiationRequiresExplicitAcceptedMediaType(t *testing.T) {
	router := newTestRouter(t)
	router.Get("/text-accept-probe", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(writer, "<html><body><h1>Jokes</h1></body></html>")
	})
	tests := []struct {
		name        string
		accept      string
		wantContent string
	}{
		{name: "JSON subtype lookalike does not select text", accept: "application/text/plainjson", wantContent: "text/html"},
		{name: "quality zero does not select text", accept: "text/plain;q=0", wantContent: "text/html"},
		{name: "plain text parameters are accepted", accept: "text/plain; charset=utf-8", wantContent: "text/plain"},
		{name: "empty user agent defaults to frontend HTML", wantContent: "text/html"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/text-accept-probe", nil)
			request.Header.Set("Accept", test.accept)
			request.Header.Set("User-Agent", "Mozilla/5.0")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if !strings.HasPrefix(response.Header().Get("Content-Type"), test.wantContent) {
				t.Errorf("Content-Type = %q, want prefix %q", response.Header().Get("Content-Type"), test.wantContent)
			}
		})
	}
}

func TestSerializeTextResponsePreservesDeclaredJSONFieldOrder(t *testing.T) {
	route := apiregistry.Route{Method: http.MethodGet, Path: "/api/{api_version}/server/about", Message: "Retrieved successfully"}
	body := []byte(`{"ok":true,"data":{"zeta":"last","alpha":"first","nested":{"second":2,"first":1}}}`)
	want := "OK: Retrieved successfully\nzeta: last\nalpha: first\nnested.second: 2\nnested.first: 1\n"
	if got := serializeTextResponse(body, route); got != want {
		t.Errorf("serializeTextResponse() = %q, want %q", got, want)
	}
}
