package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/apimgr/jokes/src/token"
	"github.com/go-chi/chi/v5"
)

func TestMCPTokenScopeFiltersOnlyOwnerOperations(t *testing.T) {
	call := func(context.Context, string, map[string]any) (any, error) { return nil, nil }
	ownerWrite := apiregistry.Route{Method: http.MethodPost, Auth: "owner", MCPCall: call}
	ownerRead := apiregistry.Route{Method: http.MethodGet, Auth: "owner", MCPCall: call}
	publicWrite := apiregistry.Route{Method: http.MethodPost, Auth: "none", MCPCall: call}
	if mcpRouteAllowed(ownerWrite, "linked", "read") {
		t.Fatal("read-scoped linked token was allowed an owner write operation")
	}
	if !mcpRouteAllowed(ownerRead, "linked", "read") {
		t.Fatal("read-scoped linked token was denied an owner read operation")
	}
	if !mcpRouteAllowed(ownerWrite, "linked", "read-write") {
		t.Fatal("read-write linked token was denied an owner write operation")
	}
	if !mcpRouteAllowed(publicWrite, "linked", "read") {
		t.Fatal("read-scoped linked token was denied a public operation")
	}
}

func TestBrowserReportIntakeIsNotExposedAsMCPTool(t *testing.T) {
	route := apiregistry.Route{Method: http.MethodPost, Path: "/api/{api_version}/server/reports/{name}"}
	if mcpToolEligible(route) {
		t.Errorf("report intake route %s was exposed as an MCP tool", route.Path)
	}
}

func loadTestJokes(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "jokes.json")
	data := models.JokesData{
		Jokes: []models.Joke{
			{ID: 1, Joke: "Chuck Norris counted to infinity twice.", Categories: []string{"dev", "nerdy"}},
			{ID: 2, Joke: "Chuck Norris can divide by zero.", Categories: []string{"dev"}},
			{ID: 3, Joke: "An explicit joke about Chuck Norris.", Categories: []string{"explicit"}},
		},
		Categories: []string{"dev", "nerdy", "explicit"},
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
	models.SetPublicIDs(map[int]string{
		1: "00000000-0000-4000-8000-000000000001",
		2: "00000000-0000-4000-8000-000000000002",
		3: "00000000-0000-4000-8000-000000000003",
	})
}

func newTestContext(method, target string, body []byte) (*http.Request, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	var reqBody *bytes.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	} else {
		reqBody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reqBody)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	routeContext := chi.NewRouteContext()
	segments := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	if len(segments) >= 2 && segments[len(segments)-2] == "random" {
		routeContext.URLParams.Add("count", segments[len(segments)-1])
	}
	if len(segments) >= 2 && segments[len(segments)-2] == "jokes" {
		routeContext.URLParams.Add("id", segments[len(segments)-1])
	}
	if len(segments) >= 2 && segments[len(segments)-2] == "categories" {
		routeContext.URLParams.Add("category", segments[len(segments)-1])
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeContext))
	return req, w
}

func decodeResponse(t *testing.T, w *httptest.ResponseRecorder) APIResponse {
	t.Helper()
	var resp APIResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode response body %q: %v", w.Body.String(), err)
	}
	return resp
}

func TestResponseUsesCanonicalAPIEnvelope(t *testing.T) {
	tests := []struct {
		name       string
		response   APIResponse
		wantOK     bool
		wantError  string
		wantAbsent string
	}{
		{name: "success", response: APIResponse{Type: "success", Value: map[string]string{"joke": "hello"}}, wantOK: true, wantAbsent: "error"},
		{name: "not found", response: APIResponse{Type: "error", Value: "Joke not found"}, wantError: "NOT_FOUND", wantAbsent: "data"},
		{name: "validation", response: APIResponse{Type: "error", Value: "Count must be between 1 and 100"}, wantError: "VALIDATION_FAILED", wantAbsent: "data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			encoded, err := json.Marshal(tt.response)
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			var envelope map[string]any
			if err := json.Unmarshal(encoded, &envelope); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			if envelope["ok"] != tt.wantOK {
				t.Errorf("ok = %v, want %v", envelope["ok"], tt.wantOK)
			}
			if tt.wantError != "" && envelope["error"] != tt.wantError {
				t.Errorf("error = %v, want %q", envelope["error"], tt.wantError)
			}
			if _, exists := envelope[tt.wantAbsent]; exists {
				t.Errorf("unexpected %q field in %s envelope: %s", tt.wantAbsent, tt.name, encoded)
			}
			if tt.wantError != "" && envelope["message"] != tt.response.Value {
				t.Errorf("message = %v, want %q", envelope["message"], tt.response.Value)
			}
		})
	}
}

func TestHealthCheckJSON(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/api/v1/server/healthz", nil)
	c.Header.Set("Accept", "application/json")
	HealthCheckJSON(w, c)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d while the required database/cache are unavailable", w.Code, http.StatusServiceUnavailable)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("failed to decode body: %v", err)
	}
	if body["status"] != "unhealthy" {
		t.Errorf("status = %v, want unhealthy", body["status"])
	}
	if body["project"] == nil || body["build"] == nil || body["checks"] == nil || body["stats"] == nil {
		t.Errorf("health response is missing a required PART 13 section: %#v", body)
	}
	features, ok := body["features"].(map[string]any)
	if !ok {
		t.Fatalf("health features = %#v, want object", body["features"])
	}
	cacheFeature, ok := features["cache"].(map[string]any)
	if !ok {
		t.Fatalf("health cache feature = %#v, want object", features["cache"])
	}
	if _, ok := cacheFeature["fallback"].(bool); !ok {
		t.Errorf("health cache fallback = %#v, want boolean", cacheFeature["fallback"])
	}
}

func TestHealthCheckTextNegotiation(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/api/v1/server/healthz", nil)
	c.Header.Set("Accept", "text/plain")
	HealthCheckJSON(w, c)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", w.Header().Get("Content-Type"))
	}
	if !strings.Contains(w.Body.String(), "project.name:") || !strings.Contains(w.Body.String(), "checks.database:") || strings.HasPrefix(w.Body.String(), "<nil>") {
		t.Fatalf("health text is not the PART 13 dot-notation format: %q", w.Body.String())
	}
}

func TestHealthCheckAcceptRequiresExactAcceptedMediaType(t *testing.T) {
	loadTestJokes(t)
	tests := []struct {
		name        string
		path        string
		accept      string
		wantContent string
	}{
		{name: "text quality zero defaults to JSON", path: "/api/v1/server/healthz", accept: "text/plain;q=0", wantContent: "application/json"},
		{name: "lookalike media type defaults to JSON", path: "/api/v1/server/healthz", accept: "application/text/plain", wantContent: "application/json"},
		{name: "text parameters are accepted", path: "/api/v1/server/healthz", accept: "text/plain; charset=utf-8", wantContent: "text/plain"},
		{name: "txt path always returns text", path: "/api/v1/server/healthz.txt", accept: "text/plain;q=0", wantContent: "text/plain"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, response := newTestContext(http.MethodGet, test.path, nil)
			request.Header.Set("Accept", test.accept)
			HealthCheckJSON(response, request)
			if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, test.wantContent) {
				t.Errorf("Content-Type = %q, want prefix %q", contentType, test.wantContent)
			}
		})
	}
}

func TestHealthCheckDefaultsToJSONWithoutNegotiation(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/api/v1/server/healthz", nil)
	HealthCheckJSON(w, c)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("Content-Type = %q, want JSON by default", w.Header().Get("Content-Type"))
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["status"] == nil {
		t.Fatalf("default health response is not JSON: %q (%v)", w.Body.String(), err)
	}
}

func TestGetRandomJoke(t *testing.T) {
	loadTestJokes(t)

	t.Run("no filters returns a joke", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
		resp := decodeResponse(t, w)
		if resp.Type != "success" {
			t.Errorf("Type = %q, want success", resp.Type)
		}
	})

	t.Run("valid category filters jokes", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?category=explicit", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
	})

	t.Run("invalid limitTo category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?limitTo=[nonexistent]", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("invalid exclude category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?exclude=nonexistent", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("limitTo with no matches returns 404", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?limitTo=[explicit]&exclude=explicit", nil)
		GetRandomJoke(w, c)
		// limitTo=explicit then exclude=explicit removes everything
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want %d, body=%s", w.Code, http.StatusNotFound, w.Body.String())
		}
	})

	t.Run("name replacement applied", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?firstName=Bruce&lastName=Lee&category=dev", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
	})

	t.Run("invalid category value returns a validation error", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random?category=bogus", nil)
		GetRandomJoke(w, c)

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d, body=%s", w.Code, http.StatusBadRequest, w.Body.String())
		}
	})

	t.Run("operator restriction hides denied UUID", func(t *testing.T) {
		id := "00000000-0000-4000-8000-000000000001"
		request, response := newTestContext(http.MethodGet, "/api/v1/jokes/"+id, nil)
		request = server.WithGeoIPDeniedContentIDs(request, []string{"joke:" + id})
		GetJokeByID(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("restricted UUID status = %d, want 404", response.Code)
		}
	})
}

func TestGetRandomJokesHandler(t *testing.T) {
	loadTestJokes(t)

	tests := []struct {
		name       string
		count      string
		wantStatus int
	}{
		{"valid count", "2", http.StatusOK},
		{"count exceeds total but within limit", "10", http.StatusOK},
		{"zero count is invalid", "0", http.StatusBadRequest},
		{"negative count is invalid", "-1", http.StatusBadRequest},
		{"count over 100 is invalid", "101", http.StatusBadRequest},
		{"non-numeric count is invalid", "abc", http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random/"+tt.count, nil)
			GetRandomJokes(w, c)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d, body=%s", w.Code, tt.wantStatus, w.Body.String())
			}
		})
	}

	t.Run("invalid limitTo category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random/2?limitTo=[nope]", nil)
		GetRandomJokes(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("invalid exclude category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random/2?exclude=nope", nil)
		GetRandomJokes(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("name replacement applied to results", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/random/2?firstName=Bruce&lastName=Lee", nil)
		GetRandomJokes(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
	})
}

func TestGetJokeByID(t *testing.T) {
	loadTestJokes(t)

	tests := []struct {
		name       string
		id         string
		wantStatus int
	}{
		{"existing UUID", "00000000-0000-4000-8000-000000000001", http.StatusOK},
		{"second UUID", "00000000-0000-4000-8000-000000000002", http.StatusOK},
		{"unknown UUID", "00000000-0000-4000-8000-000000000099", http.StatusNotFound},
		{"numeric ID is not public", "1", http.StatusNotFound},
		{"malformed ID is not revealed", "abc", http.StatusNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, w := newTestContext(http.MethodGet, "/api/v1/jokes/"+tt.id, nil)
			GetJokeByID(w, c)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d, body=%s", w.Code, tt.wantStatus, w.Body.String())
			}
		})
	}

	t.Run("name replacement applied", func(t *testing.T) {
		id := "00000000-0000-4000-8000-000000000001"
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/"+id+"?firstName=Bruce&lastName=Lee", nil)
		GetJokeByID(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
	})
}

func TestGetAllJokes(t *testing.T) {
	loadTestJokes(t)

	t.Run("no filters returns all jokes", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		resp := decodeResponse(t, w)
		value := resp.Value.(map[string]interface{})
		jokes := value["jokes"].([]interface{})
		if len(jokes) != 3 {
			t.Errorf("returned %d jokes, want 3", len(jokes))
		}
	})

	t.Run("limitTo filters jokes", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?limitTo=[dev]", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		resp := decodeResponse(t, w)
		value := resp.Value.(map[string]interface{})
		jokes := value["jokes"].([]interface{})
		if len(jokes) != 2 {
			t.Errorf("returned %d jokes, want 2", len(jokes))
		}
	})

	t.Run("category filters jokes", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?category=dev", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		response := decodeResponse(t, w)
		value := response.Value.(map[string]interface{})
		jokes := value["jokes"].([]interface{})
		if len(jokes) != 2 {
			t.Errorf("returned %d jokes, want 2", len(jokes))
		}
	})

	t.Run("invalid category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?category=nope", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("invalid limitTo category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?limitTo=[nope]", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("invalid exclude category returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?exclude=nope", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})

	t.Run("name replacement applied", func(t *testing.T) {
		c, w := newTestContext(http.MethodGet, "/api/v1/jokes/all?firstName=Bruce&lastName=Lee", nil)
		GetAllJokes(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
	})

	t.Run("operator restrictions apply before visitor filters", func(t *testing.T) {
		id := "00000000-0000-4000-8000-000000000001"
		request, response := newTestContext(http.MethodGet, "/api/v1/jokes/all?category=dev&firstName=Ada", nil)
		request = server.WithGeoIPDeniedContentIDs(request, []string{"joke:" + id})
		GetAllJokes(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("restricted collection status = %d, want 200", response.Code)
		}
		result := decodeResponse(t, response).Value.(map[string]any)
		jokes := result["jokes"].([]any)
		if len(jokes) != 1 {
			t.Fatalf("visible joke count = %d, want 1", len(jokes))
		}
		if got := jokes[0].(map[string]any)["id"]; got == id {
			t.Fatalf("restricted joke %q was returned", id)
		}
	})
}

func TestGetCategories(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/api/v1/jokes/categories", nil)
	GetCategories(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	resp := decodeResponse(t, w)
	cats := resp.Value.([]interface{})
	if len(cats) != 3 {
		t.Errorf("returned %d categories, want 3", len(cats))
	}
}

func TestGetCount(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/api/v1/jokes/count", nil)
	GetCount(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	resp := decodeResponse(t, w)
	value := resp.Value.(map[string]interface{})
	if value["total"].(float64) != 3 {
		t.Errorf("total = %v, want 3", value["total"])
	}
}

func TestGetDocs(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/docs", nil)
	GetDocs(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
}

func TestGetRoot(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/", nil)
	GetRoot(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	response := decodeResponse(t, w)
	data, ok := response.Value.(map[string]any)
	if !ok {
		t.Fatalf("root data = %#v, want object", response.Value)
	}
	endpoints, ok := data["endpoints"].(map[string]any)
	if !ok {
		t.Fatalf("root endpoints = %#v, want object", data["endpoints"])
	}
	if _, exists := endpoints["/docs"]; exists {
		t.Error("root API advertises unregistered /docs endpoint")
	}
	if _, exists := endpoints["/healthz"]; exists {
		t.Error("root API advertises optional /healthz alias while it is disabled by default")
	}
	for _, path := range []string{"/api/v1/server/healthz", "/api/v1/server/swagger", "/api/v1/jokes/search", "/api/v1/jokes/categories/:category"} {
		if _, exists := endpoints[path]; !exists {
			t.Errorf("root API does not advertise registered endpoint %s", path)
		}
	}
}

func TestParseCategoryList(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"bracketed multiple", "[dev,nerdy]", []string{"dev", "nerdy"}},
		{"no brackets single", "dev", []string{"dev"}},
		{"empty brackets", "[]", []string{}},
		{"empty string", "", []string{}},
		{"whitespace around entries", "[ dev , nerdy ]", []string{"dev", "nerdy"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseCategoryList(tt.input)
			if len(got) != len(tt.want) {
				t.Fatalf("parseCategoryList(%q) = %v, want %v", tt.input, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("parseCategoryList(%q)[%d] = %q, want %q", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestValidateCategories(t *testing.T) {
	loadTestJokes(t)

	t.Run("all valid returns true and writes nothing", func(t *testing.T) {
		_, w := newTestContext(http.MethodGet, "/", nil)
		if !validateCategories(w, []string{"dev", "nerdy"}) {
			t.Error("validateCategories() = false, want true")
		}
		if w.Code != http.StatusOK {
			t.Errorf("status = %d, want default 200 (untouched)", w.Code)
		}
	})

	t.Run("invalid category returns false and writes 400", func(t *testing.T) {
		_, w := newTestContext(http.MethodGet, "/", nil)
		if validateCategories(w, []string{"nope"}) {
			t.Error("validateCategories() = true, want false")
		}
		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
	})
}

func TestServeOpenAPIJSON(t *testing.T) {
	c, w := newTestContext(http.MethodGet, "/api/v1/server/swagger", nil)
	ServeOpenAPIJSON(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

func TestHandleGraphQL(t *testing.T) {
	loadTestJokes(t)

	t.Run("invalid JSON body returns 400", func(t *testing.T) {
		c, w := newTestContext(http.MethodPost, "/api/v1/server/graphql", []byte("{not json"))
		HandleGraphQL(w, c)

		if w.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		assertGraphQLRequestErrorExtensions(t, w.Body.Bytes())
	})

	t.Run("empty query returns a coded 400 error", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{"query": "  "})
		c, w := newTestContext(http.MethodPost, "/api/v1/server/graphql", body)
		HandleGraphQL(w, c)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusBadRequest)
		}
		assertGraphQLRequestErrorExtensions(t, w.Body.Bytes())
	})

	t.Run("valid query returns 200", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{"query": "{ jokesCategories { category count } }"})
		c, w := newTestContext(http.MethodPost, "/api/v1/server/graphql", body)
		HandleGraphQL(w, c)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
		}
	})

	t.Run("GraphQL syntax errors are returned by the standard executor", func(t *testing.T) {
		body, _ := json.Marshal(map[string]interface{}{"query": "{ jokesCategories"})
		c, w := newTestContext(http.MethodPost, "/api/v1/server/graphql", body)
		HandleGraphQL(w, c)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"errors"`) {
			t.Fatalf("syntax error response status=%d body=%s", w.Code, w.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode syntax error response: %v", err)
		}
		errors, ok := response["errors"].([]any)
		if !ok || len(errors) == 0 {
			t.Fatalf("syntax errors = %#v", response["errors"])
		}
		errorExtensions, ok := errors[0].(map[string]any)["extensions"].(map[string]any)
		if !ok || errorExtensions["code"] == "" || errorExtensions["status"] != float64(http.StatusOK) {
			t.Fatalf("syntax error extensions = %#v, want a code and status 200", errors[0])
		}
	})
}

func assertGraphQLRequestErrorExtensions(t *testing.T, raw []byte) {
	t.Helper()
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatalf("decode GraphQL request error: %v", err)
	}
	errors, ok := response["errors"].([]any)
	if !ok || len(errors) != 1 {
		t.Fatalf("GraphQL errors = %#v, want one error", response["errors"])
	}
	errorObject, ok := errors[0].(map[string]any)
	if !ok {
		t.Fatalf("GraphQL error = %#v", errors[0])
	}
	extensions, ok := errorObject["extensions"].(map[string]any)
	if !ok || extensions["code"] != "GRAPHQL_REQUEST_ERROR" || extensions["status"] != float64(http.StatusBadRequest) {
		t.Fatalf("GraphQL error extensions = %#v, want GRAPHQL_REQUEST_ERROR and status 400", errorObject["extensions"])
	}
}

func TestHandleGraphQLGetExecutesQueryParameters(t *testing.T) {
	loadTestJokes(t)
	query := `query Other { jokesCategories { category count } } query Selected($id: String!) { jokesId(id: $id) { id } }`
	parameters := url.Values{
		"query":         {query},
		"operationName": {"Selected"},
		"variables":     {`{"id":"00000000-0000-4000-8000-000000000001"}`},
	}
	c, w := newTestContext(http.MethodGet, "/api/v1/server/graphql?"+parameters.Encode(), nil)
	HandleGraphQLGet(w, c)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d, body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode GraphQL GET response: %v", err)
	}
	data, ok := response["data"].(map[string]any)
	if !ok {
		t.Fatalf("GraphQL GET data = %#v, want object", response["data"])
	}
	joke, ok := data["jokesId"].(map[string]any)
	if !ok || joke["id"] != "00000000-0000-4000-8000-000000000001" {
		t.Fatalf("GraphQL GET selected operation result = %#v", data["jokesId"])
	}
}

func TestHandleGraphQLGetRequiresQuery(t *testing.T) {
	cases := []string{
		"/api/v1/server/graphql",
		"/api/graphql",
	}
	for _, path := range cases {
		t.Run(path, func(t *testing.T) {
			c, w := newTestContext(http.MethodGet, path, nil)
			HandleGraphQLGet(w, c)
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusUnprocessableEntity)
			}
			if got := w.Header().Get("Content-Type"); got != "application/graphql-response+json" {
				t.Fatalf("Content-Type = %q, want application/graphql-response+json", got)
			}
			var response map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if _, exists := response["data"]; exists {
				t.Fatalf("response unexpectedly includes data: %#v", response)
			}
			errors, ok := response["errors"].([]any)
			if !ok || len(errors) != 1 || errors[0].(map[string]any)["message"] != "Missing required query parameter: query" {
				t.Fatalf("errors = %#v", response["errors"])
			}
			errorObject, ok := errors[0].(map[string]any)
			if !ok {
				t.Fatalf("GraphQL error = %#v", errors[0])
			}
			extensions, ok := errorObject["extensions"].(map[string]any)
			if !ok || extensions["code"] != "VALIDATION_FAILED" || extensions["status"] != float64(http.StatusUnprocessableEntity) {
				t.Fatalf("GraphQL error extensions = %#v, want VALIDATION_FAILED and status 422", errorObject["extensions"])
			}
		})
	}
}

func TestHandleGraphQLGetInvalidVariablesIncludesHTTPStatus(t *testing.T) {
	parameters := url.Values{
		"query":     {"{ jokesCount { total } }"},
		"variables": {"not-json"},
	}
	request, response := newTestContext(http.MethodGet, "/api/v1/server/graphql?"+parameters.Encode(), nil)
	HandleGraphQLGet(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", response.Code, http.StatusBadRequest)
	}
	var body map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode GraphQL error response: %v", err)
	}
	errors, ok := body["errors"].([]any)
	if !ok || len(errors) != 1 {
		t.Fatalf("GraphQL errors = %#v, want one error", body["errors"])
	}
	errorObject, ok := errors[0].(map[string]any)
	if !ok {
		t.Fatalf("GraphQL error = %#v", errors[0])
	}
	extensions, ok := errorObject["extensions"].(map[string]any)
	if !ok || extensions["code"] != "GRAPHQL_REQUEST_ERROR" || extensions["status"] != float64(http.StatusBadRequest) {
		t.Fatalf("GraphQL error extensions = %#v, want GRAPHQL_REQUEST_ERROR and status 400", errorObject["extensions"])
	}
}

func TestExecuteGraphQL(t *testing.T) {
	loadTestJokes(t)

	tests := []struct {
		name      string
		query     string
		variables map[string]interface{}
		wantKey   string
	}{
		{"random joke query", "{ jokesRandom { id joke } }", nil, "jokesRandom"},
		{"random jokes query", "{ jokesRandomCount(count: 2) { id } }", nil, "jokesRandomCount"},
		{"categories query", "{ jokesCategories { category count } }", nil, "jokesCategories"},
		{"counts query", "{ jokesCount { total categories { name count } } }", nil, "jokesCount"},
		{"all jokes query", "{ jokesAll { jokes { id } } }", nil, "jokesAll"},
		{"joke by opaque ID with variable", "query($id: String!) { jokesId(id: $id) { id } }", map[string]interface{}{"id": "00000000-0000-4000-8000-000000000001"}, "jokesId"},
		{"joke without id variable", "{ jokesId(id: \"00000000-0000-4000-8000-000000000001\") { id } }", nil, "jokesId"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := executeGraphQL(tt.query, tt.variables)
			data, ok := result["data"].(map[string]interface{})
			if !ok {
				t.Fatalf("executeGraphQL(%q) = %#v, want a data map", tt.query, result)
			}
			if _, ok := data[tt.wantKey]; !ok {
				t.Errorf("executeGraphQL(%q) data = %#v, want key %q", tt.query, data, tt.wantKey)
			}
		})
	}

	t.Run("unsupported query returns errors", func(t *testing.T) {
		result := executeGraphQL("{ somethingUnsupported }", nil)
		if _, ok := result["errors"]; !ok {
			t.Errorf("executeGraphQL(unsupported) = %#v, want errors key", result)
		}
	})

	t.Run("introspection exposes the executable query schema", func(t *testing.T) {
		result := executeGraphQL(`{ __schema { queryType { name } } }`, nil)
		data, ok := result["data"].(map[string]interface{})
		if !ok {
			t.Fatalf("introspection data = %#v, want object", result["data"])
		}
		schema, ok := data["__schema"].(map[string]interface{})
		if !ok || schema["queryType"].(map[string]interface{})["name"] != "Query" {
			t.Fatalf("introspection schema = %#v, want Query root", data["__schema"])
		}
	})

	t.Run("operation name selects one operation", func(t *testing.T) {
		result := executeGraphQLRequest(context.Background(), `query Categories { jokesCategories { category count } } query Count { jokesCount { total } }`, "Count", nil)
		data, ok := result["data"].(map[string]interface{})
		if !ok || data["jokesCount"] == nil || data["jokesCategories"] != nil {
			t.Fatalf("named operation result = %#v, want only jokesCount", result)
		}
	})
}

func TestServeMetrics(t *testing.T) {
	loadTestJokes(t)
	c, w := newTestContext(http.MethodGet, "/metrics", nil)
	ServeMetrics(w, c)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if !bytes.Contains(w.Body.Bytes(), []byte("jokes_total 3")) {
		t.Errorf("metrics body missing jokes_total: %s", w.Body.String())
	}
}

func TestServeOpenAPIJSONUsesRequestOriginAndIncludesAPIInventory(t *testing.T) {
	server.ConfigureURLResolution("docs.example.test", nil, "127.0.0.1", "")
	t.Cleanup(func() { server.ConfigureURLResolution("", nil, "", "") })
	var superset struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(swagger.GenerateJSON(), &superset); err != nil {
		t.Fatalf("decode generated OpenAPI superset: %v", err)
	}
	if _, exposed := superset.Paths["/healthz"]; exposed {
		t.Fatal("OpenAPI superset exposed the root health page alias")
	}
	if _, exposed := superset.Paths["/metrics"]; exposed {
		t.Fatal("OpenAPI superset exposed the internal root metrics route")
	}
	c, w := newTestContext(http.MethodGet, "https://docs.example.test/api/v1/server/swagger", nil)
	ServeOpenAPIJSON(w, c)
	if w.Code != http.StatusOK {
		t.Fatalf("ServeOpenAPIJSON status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var document struct {
		Swagger     string                                `json:"swagger"`
		Host        string                                `json:"host"`
		Schemes     []string                              `json:"schemes"`
		Definitions map[string]json.RawMessage            `json:"definitions"`
		Paths       map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil {
		t.Fatalf("decode served OpenAPI document: %v", err)
	}
	if document.Swagger != "2.0" || document.Host != "docs.example.test" || len(document.Schemes) != 1 || document.Schemes[0] != "https" {
		t.Fatalf("served request-specific OpenAPI origin = version %q host %q schemes %#v", document.Swagger, document.Host, document.Schemes)
	}
	if _, ok := document.Paths["/healthz"]["get"]; ok {
		t.Error("disabled root health alias remains in served OpenAPI document")
	}
	if _, ok := document.Paths["/api/v1/server/metrics"]; ok {
		t.Error("disabled metrics operations remain in served OpenAPI document")
	}
	// This expected table is deliberately independent of the annotations so
	// deleting or renaming a generated operation fails the route contract check.
	want := map[string][]string{
		"/api/v1/server/healthz": {"get"}, "/api/v1/server/healthz.txt": {"get"},
		"/api/v1/server/preferences/tokens":                   {"get", "post"},
		"/api/v1/server/preferences/tokens/primary":           {"post", "delete"},
		"/api/v1/server/preferences/tokens/{token_id}":        {"patch", "delete"},
		"/api/v1/server/preferences/tokens/{token_id}/reveal": {"post"},
		"/api/v1/server/preferences/tokens/{token_id}/rotate": {"post"},
		"/api/v1/server/auth/check":                           {"get"}, "/api/v1/server/contact": {"post"},
		"/api/v1/server/mcp":   {"post"},
		"/api/v1/jokes/random": {"get"}, "/api/v1/jokes/random/{count}": {"get"},
		"/api/v1/jokes/random.txt": {"get"},
		"/api/v1/jokes/search":     {"get"}, "/api/v1/jokes/categories": {"get"},
		"/api/v1/jokes/search.txt": {"get"}, "/api/v1/jokes/categories.txt": {"get"},
		"/api/v1/jokes/categories/{category}": {"get"}, "/api/v1/jokes/count": {"get"},
		"/api/v1/jokes/count.txt": {"get"},
		"/api/v1/jokes/all":       {"get"}, "/api/v1/jokes/{id}": {"get"},
		"/api/v1/jokes/all.txt":  {"get"},
		"/api/v1/server/swagger": {"get"}, "/api/v1/server/graphql": {"get", "post"},
		"/api/v1/server/preferences":             {"get", "post"},
		"/api/v1/server/preferences/sync":        {"get"},
		"/api/v1/server/preferences/sync/import": {"get"},
		"/api/v1/server/about":                   {"get"}, "/api/v1/server/help": {"get"},
		"/api/v1/server/help/mcp": {"get"},
		"/api/v1/server/privacy":  {"get"}, "/api/v1/server/terms": {"get"},
		"/api/v1/server/dpo": {"get"}, "/api/v1/server/security": {"get"},
		"/api/v1/server/security/policy": {"get"}, "/api/v1/server/security/thanks": {"get"},
		"/api/healthz": {"get"}, "/api/healthz.txt": {"get"}, "/api/swagger": {"get"},
		"/api/graphql": {"get", "post"}, "/api/mcp": {"post"}, "/mcp": {"post"},
		"/api/autodiscover": {"get"},
	}
	for path, methods := range want {
		for _, method := range methods {
			if _, ok := document.Paths[path][method]; !ok {
				t.Errorf("generated OpenAPI inventory lacks %s %s", strings.ToUpper(method), path)
			}
		}
	}
	if _, exists := document.Paths["/api/swagger.txt"]; exists {
		t.Error("OpenAPI text-suffix path must not be registered")
	}
	for _, path := range []string{"/api/v1/jokes/random.txt", "/api/v1/jokes/search.txt", "/api/v1/jokes/categories.txt", "/api/v1/jokes/count.txt", "/api/v1/jokes/all.txt"} {
		var operation map[string]any
		if err := json.Unmarshal(document.Paths[path]["get"], &operation); err != nil {
			t.Fatalf("decode %s operation: %v", path, err)
		}
		produces, _ := operation["produces"].([]any)
		if len(produces) != 1 || produces[0] != "text/plain" {
			t.Errorf("%s produces = %#v, want [text/plain]", path, produces)
		}
	}
	for _, path := range []string{"/api/v1/server/preferences/tokens", "/api/v1/server/preferences/tokens/{token_id}", "/api/v1/server/mcp", "/api/mcp", "/mcp"} {
		for method := range document.Paths[path] {
			var operation map[string]any
			if err := json.Unmarshal(document.Paths[path][method], &operation); err != nil {
				t.Fatal(err)
			}
			if _, ok := operation["security"]; !ok {
				t.Errorf("owner operation %s %s has no bearer security", method, path)
			}
		}
	}
	for _, name := range []string{"ContactRequest", "ContactErrorEnvelope", "GraphQLResponse", "HealthResponse", "ServerPrivacy", "TokenView"} {
		if _, ok := document.Definitions[name]; !ok {
			t.Errorf("generated OpenAPI definitions lack %s", name)
		}
	}
}

func TestMCPToolsAndAuthenticatedProtocolFlow(t *testing.T) {
	loadTestJokes(t)
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "mcp.db"), database.PoolConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatal(err)
	}
	owner, primary, _, err := manager.Issue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	linked, _, err := manager.CreateLinked(context.Background(), owner, "MCP client", "never")
	if err != nil {
		t.Fatal(err)
	}
	server.SetTokenManager(manager, "mcp_test_owner", "8760h")
	t.Cleanup(func() { server.SetTokenManager(nil, "", "") })
	server.SetOperatorToken("mcp-operator-test")
	t.Cleanup(func() { server.SetOperatorToken("") })
	SetMCPAllowedOrigins([]string{"https://trusted.example", "not-a-url", "javascript://bad"})
	SetMCPAllowedOrigins(nil)
	SetMCPAllowedOrigins([]string{"https://trusted.example"})

	for _, test := range []struct {
		name string
		args map[string]any
	}{
		{"getJokesRandom", map[string]any{}},
		{"getJokesRandomCount", map[string]any{"count": 2}},
		{"getJokesSearch", map[string]any{"q": "Chuck Norris", "category": "dev"}},
		{"getJokesCategories", map[string]any{}},
		{"getJokesCategoriesCategory", map[string]any{"category": "dev"}},
		{"getJokesCount", map[string]any{}},
		{"getJokesAll", map[string]any{"page": 1, "limit": 2}},
		{"getJokesId", map[string]any{"id": "00000000-0000-4000-8000-000000000001"}},
	} {
		if result, callErr := callMCPTool(test.name, test.args); callErr != nil || result == nil {
			t.Errorf("callMCPTool(%q) = %#v, %v", test.name, result, callErr)
		}
	}
	if _, err := callMCPTool("unknown", nil); err == nil {
		t.Fatal("callMCPTool accepted an unknown tool")
	}
	primaryTools := mcpToolsForKind("primary")
	if len(primaryTools) <= 8 {
		t.Fatalf("MCPTools() returned %d tools, want registry-derived tools beyond the legacy joke set", len(primaryTools))
	}
	toolNames := make(map[string]bool, len(primaryTools))
	for _, tool := range primaryTools {
		toolNames[tool["name"].(string)] = true
	}
	for _, name := range []string{"getJokesRandom", "getJokesId", "getServerHealthz"} {
		if !toolNames[name] {
			t.Errorf("primary MCP tools omit registered route %q", name)
		}
	}
	for _, excluded := range []string{"getServerPreferences", "getServerPreferencesTokens", "getServerAuthCheck"} {
		if toolNames[excluded] {
			t.Errorf("MCP tools unexpectedly include excluded route %q", excluded)
		}
	}
	for _, tool := range primaryTools {
		if tool["name"] == "getJokesRandom" {
			annotations, ok := tool["annotations"].(map[string]any)
			if !ok || annotations["readOnlyHint"] != true {
				t.Errorf("read tool annotations = %#v, want readOnlyHint", tool["annotations"])
			}
		}
	}
	if linkedTools := mcpToolsForKind("linked"); len(linkedTools) != len(primaryTools) {
		t.Errorf("linked MCP token sees %d tools, want the same owner tools as primary (%d)", len(linkedTools), len(primaryTools))
	}
	if operatorTools := mcpToolsForKind("operator"); len(operatorTools) < len(primaryTools) {
		t.Errorf("operator MCP token sees %d tools, want at least primary owner tools (%d)", len(operatorTools), len(primaryTools))
	}
	if mcpBearer("Basic token") != "" || mcpBearer("Bearer linked-token") != "linked-token" {
		t.Fatal("mcpBearer() did not parse the Bearer scheme")
	}

	makeRequest := func(method, name, authorization, origin string) (*http.Request, *httptest.ResponseRecorder) {
		body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":{"name":"` + name + `","arguments":{}},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`
		context, recorder := newTestContext(http.MethodPost, "http://example.test/api/v1/server/mcp", []byte(body))
		context.Header.Set("MCP-Protocol-Version", "2026-07-28")
		context.Header.Set("Mcp-Method", method)
		if name != "" {
			context.Header.Set("Mcp-Name", name)
		}
		if authorization != "" {
			context.Header.Set("Authorization", authorization)
		}
		if origin != "" {
			context.Header.Set("Origin", origin)
		}
		return context, recorder
	}

	unauthorized, unauthorizedRecorder := makeRequest("tools/list", "", "", "")
	HandleMCP(unauthorizedRecorder, unauthorized)
	if unauthorizedRecorder.Code != http.StatusUnauthorized || unauthorizedRecorder.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauthorized MCP response = %d, headers %v", unauthorizedRecorder.Code, unauthorizedRecorder.Header())
	}

	for _, test := range []struct {
		method, name, origin string
		want                 int
	}{
		{"tools/list", "", "https://evil.example", http.StatusForbidden},
		{"tools/list", "", "https://trusted.example", http.StatusOK},
		{"tools/call", "getJokesCount", "", http.StatusOK},
		{"tools/call", "", "", http.StatusBadRequest},
		{"unknown/method", "", "", http.StatusNotFound},
	} {
		context, recorder := makeRequest(test.method, test.name, "Bearer "+linked, test.origin)
		HandleMCP(recorder, context)
		if recorder.Code != test.want {
			t.Errorf("MCP %s/%s response = %d, want %d: %s", test.method, test.name, recorder.Code, test.want, recorder.Body.String())
		}
	}

	primaryContext, primaryRecorder := makeRequest("tools/list", "", "Bearer "+primary, "")
	HandleMCP(primaryRecorder, primaryContext)
	if primaryRecorder.Code != http.StatusOK {
		t.Fatalf("primary-token MCP response = %d, want 200", primaryRecorder.Code)
	}
	operatorContext, operatorRecorder := makeRequest("tools/list", "", "Bearer mcp-operator-test", "")
	HandleMCP(operatorRecorder, operatorContext)
	if operatorRecorder.Code != http.StatusOK {
		t.Fatalf("operator-token MCP response = %d, want 200", operatorRecorder.Code)
	}
	methodContext, methodRecorder := newTestContext(http.MethodGet, "/mcp", nil)
	HandleMCP(methodRecorder, methodContext)
	if methodRecorder.Code != http.StatusMethodNotAllowed || methodRecorder.Header().Get("Allow") != "POST" {
		t.Fatalf("MCP method response = %d, allow=%q", methodRecorder.Code, methodRecorder.Header().Get("Allow"))
	}
}
