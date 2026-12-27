package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/common/i18n"
	graphqlruntime "github.com/apimgr/jokes/src/graphql"
	"github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/apimgr/jokes/src/token"
	"github.com/go-chi/chi/v5"
)

type APIResponse struct {
	Type  string
	Value interface{}
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writeJSONWithContentType(writer, status, "application/json; charset=utf-8", value)
}

func writeJSONWithContentType(writer http.ResponseWriter, status int, contentType string, value any) {
	writer.Header().Set("Content-Type", contentType)
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}

func writeBody(writer http.ResponseWriter, status int, contentType string, body []byte) {
	writer.Header().Set("Content-Type", contentType)
	writer.WriteHeader(status)
	_, _ = writer.Write(body)
}

func writeText(writer http.ResponseWriter, status int, body string) {
	writeBody(writer, status, "text/plain; charset=utf-8", []byte(body))
}

// MarshalJSON emits the project's canonical API envelope while retaining the
// legacy Go field names used by existing handler call sites.
func (r APIResponse) MarshalJSON() ([]byte, error) {
	if r.Type == "success" {
		return json.Marshal(struct {
			OK   bool        `json:"ok"`
			Data interface{} `json:"data"`
		}{OK: true, Data: r.Value})
	}
	message, _ := r.Value.(string)
	code := "BAD_REQUEST"
	lowerMessage := strings.ToLower(message)
	switch {
	case strings.Contains(lowerMessage, "not found"):
		code = "NOT_FOUND"
	case strings.Contains(lowerMessage, "invalid categor"), strings.Contains(lowerMessage, "must be"), strings.Contains(lowerMessage, "is required"):
		code = "VALIDATION_FAILED"
	}
	return json.Marshal(struct {
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}{OK: false, Error: code, Message: message})
}

// UnmarshalJSON supports test helpers and internal callers that still use the
// Go Type/Value pair while reading canonical wire responses.
func (r *APIResponse) UnmarshalJSON(data []byte) error {
	var envelope struct {
		OK      bool            `json:"ok"`
		Data    json.RawMessage `json:"data"`
		Error   string          `json:"error"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if envelope.OK {
		r.Type = "success"
		return json.Unmarshal(envelope.Data, &r.Value)
	}
	r.Type = "error"
	r.Value = envelope.Message
	return nil
}

var mcpOrigins = struct {
	sync.RWMutex
	values   map[string]struct{}
	wildcard bool
	remote   bool
}{values: make(map[string]struct{})}

// SetMCPAllowedOrigins installs explicit public/CORS origins authorized for MCP.
func SetMCPAllowedOrigins(origins []string) {
	next := make(map[string]struct{}, len(origins))
	wildcard := false
	remote := false
	disabled := len(origins) == 1 && strings.TrimSpace(origins[0]) == ""
	wildcard = len(origins) == 1 && strings.TrimSpace(origins[0]) == "*"
	if !disabled {
		domains := strings.FieldsFunc(os.Getenv("DOMAIN"), func(value rune) bool { return value == ',' || value == ' ' || value == '\t' || value == '\n' })
		for _, domain := range domains {
			origins = append(origins, "https://"+strings.TrimSpace(domain))
		}
	}
	for _, origin := range origins {
		if strings.TrimSpace(origin) == "*" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(origin), "fqdn") {
			origin = strings.TrimRight(server.BuildURL(nil, "/"), "/")
		}
		if strings.EqualFold(strings.TrimSpace(origin), "remote") {
			remote = true
			continue
		}
		if parsed, err := url.Parse(strings.TrimSpace(origin)); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" && parsed.Path == "" {
			next[strings.ToLower(parsed.Scheme+"://"+parsed.Host)] = struct{}{}
		}
	}
	if !wildcard {
		for _, origin := range origins {
			if strings.TrimSpace(origin) != "" {
				remote = true
				break
			}
		}
	}
	mcpOrigins.Lock()
	mcpOrigins.values = next
	mcpOrigins.wildcard = wildcard
	mcpOrigins.remote = remote
	mcpOrigins.Unlock()
}

func mcpOriginAllowed(r *http.Request, origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	canonical := strings.ToLower(parsed.Scheme + "://" + parsed.Host)
	if server.IsOwnOrigin(r, origin) {
		return true
	}
	mcpOrigins.RLock()
	_, ok := mcpOrigins.values[canonical]
	ok = ok || mcpOrigins.wildcard
	remote := mcpOrigins.remote
	mcpOrigins.RUnlock()
	if !ok && remote {
		if forwarded, trusted := server.TrustedForwardedOrigin(r); trusted && strings.EqualFold(forwarded, canonical) {
			ok = true
		}
	}
	return ok
}

type mcpRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id"`
	Method  string `json:"method"`
	Params  struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"params"`
	Meta map[string]any `json:"_meta"`
}

func mcpError(w http.ResponseWriter, status int, id any, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	writeJSON(w, status, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

// HandleMCP implements the stateless JSON-RPC Streamable HTTP endpoint.
func HandleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		mcpError(w, http.StatusMethodNotAllowed, nil, -32600, "Method not allowed")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !mcpOriginAllowed(r, origin) {
		mcpError(w, http.StatusForbidden, nil, -32000, "Origin rejected")
		return
	}
	rawToken := mcpBearer(r.Header.Get("Authorization"))
	identity, authErr := server.AuthenticateBearer(r.Context(), rawToken)
	if authErr != nil && server.ValidateOperatorToken(rawToken) {
		identity = token.Identity{Kind: "operator"}
		authErr = nil
	}
	kind := identity.Kind
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", "Bearer")
		mcpError(w, http.StatusUnauthorized, nil, -32001, "Unauthorized")
		return
	}
	if kind != "primary" && kind != "linked" && kind != "operator" {
		mcpError(w, http.StatusForbidden, nil, -32000, "Token is not permitted to use MCP")
		return
	}
	_ = server.AuditMCPRequest(r.Context(), identity)
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		mcpError(w, http.StatusBadRequest, nil, -32700, "Parse error")
		return
	}
	var req mcpRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" {
		mcpError(w, http.StatusBadRequest, nil, -32700, "Parse error")
		return
	}
	protocolVersion := r.Header.Get("MCP-Protocol-Version")
	version, hasVersion := req.Meta["io.modelcontextprotocol/protocolVersion"].(string)
	if req.Method == "initialize" || protocolVersion != "2026-07-28" {
		mcpError(w, http.StatusBadRequest, req.ID, -32002, "Unsupported protocol version; supported version: 2026-07-28")
		return
	}
	if !hasVersion || version != protocolVersion {
		mcpError(w, http.StatusBadRequest, req.ID, -32020, "HeaderMismatch")
		return
	}
	if r.Header.Get("Mcp-Method") == "" || r.Header.Get("Mcp-Method") != req.Method {
		mcpError(w, http.StatusBadRequest, req.ID, -32020, "HeaderMismatch")
		return
	}
	if req.Method == "tools/call" {
		if r.Header.Get("Mcp-Name") == "" || r.Header.Get("Mcp-Name") != req.Params.Name {
			mcpError(w, http.StatusBadRequest, req.ID, -32020, "HeaderMismatch")
			return
		}
	}
	if req.Method != "tools/list" && req.Method != "tools/call" {
		mcpError(w, http.StatusNotFound, req.ID, -32601, "Method not found")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if req.Method == "tools/list" {
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": mcpToolsForScope(kind, identity.Record.Scope)}})
		return
	}
	route, routeAllowed := mcpRouteForIdentity(req.Params.Name, kind, "read-write")
	if routeAllowed && route.Auth == "owner" && identity.Record.Scope == "read" && !mcpReadMethod(route.Method) {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope"`)
		language := i18n.ResolveLanguage("", "", r.Header.Get("Accept-Language"))
		mcpError(w, http.StatusForbidden, req.ID, -32003, i18n.T(language, "errors.insufficient_scope"))
		return
	}
	result, callErr := callMCPToolForIdentity(req.Params.Name, req.Params.Arguments, kind, rawToken, r.Context(), identity.Record.Scope)
	if callErr != nil {
		var apiError any
		if err := json.Unmarshal([]byte(callErr.Error()), &apiError); err != nil {
			apiError = map[string]any{"ok": false, "error": "INTERNAL_ERROR", "message": "Tool call failed", "details": map[string]any{}}
		}
		encodedError, _ := json.Marshal(apiError)
		writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": string(encodedError)}}, "isError": true}})
		return
	}
	encoded, _ := json.Marshal(result)
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": string(encoded)}}, "isError": false, "_meta": map[string]any{"token_kind": kind}}})
}

func mcpBearer(header string) string {
	if len(header) < 7 || !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func mcpReadMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	default:
		return false
	}
}

func mcpRouteAllowed(route apiregistry.Route, kind string, scopes ...string) bool {
	if route.Internal || route.Auth == "service" || route.MCPCall == nil {
		return false
	}
	if route.Auth == "operator" && kind != "operator" {
		return false
	}
	if route.Auth == "owner" && kind != "primary" && kind != "linked" && kind != "operator" {
		return false
	}
	if route.Auth == "owner" && kind == "linked" && len(scopes) > 0 && scopes[0] == "read" && !mcpReadMethod(route.Method) {
		return false
	}
	return true
}

func mcpToolsForKind(kind string) []map[string]any {
	return mcpToolsForScope(kind, "read-write")
}

func mcpToolsForScope(kind, scope string) []map[string]any {
	routes := apiregistry.Default().Routes()
	tools := make([]map[string]any, 0, len(routes))
	for _, route := range routes {
		if !mcpRouteAllowed(route, kind, scope) {
			continue
		}
		tools = append(tools, map[string]any{
			"name": route.OperationID, "description": route.Summary,
			"inputSchema": mcpInputSchema(route), "annotations": mcpToolAnnotations(route.Method),
		})
	}
	return tools
}

func mcpRouteForIdentity(name, kind, scope string) (apiregistry.Route, bool) {
	for _, route := range apiregistry.Default().Routes() {
		if route.MCPName == name && mcpRouteAllowed(route, kind, scope) {
			return route, true
		}
	}
	return apiregistry.Route{}, false
}

func mcpToolAnnotations(method string) map[string]any {
	annotations := map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false}
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		annotations["readOnlyHint"] = true
	case http.MethodDelete:
		annotations["destructiveHint"] = true
		annotations["idempotentHint"] = true
	case http.MethodPut:
		annotations["idempotentHint"] = true
	}
	return annotations
}

func mcpInputSchema(route apiregistry.Route) map[string]any {
	properties := make(map[string]any)
	required := make([]string, 0)
	for _, parameter := range route.Parameters {
		definition, ok := parameter.(map[string]any)
		if !ok {
			continue
		}
		name, _ := definition["name"].(string)
		kind, _ := definition["type"].(string)
		if name == "" {
			continue
		}
		property := map[string]any{"type": kind}
		if kind == "" {
			property["type"] = "string"
		}
		if format, ok := definition["format"].(string); ok {
			property["format"] = format
		}
		properties[name] = property
		if definition["in"] == "path" || definition["required"] == true {
			required = append(required, name)
		}
	}
	if request, ok := route.Request.(map[string]any); ok {
		if requestProperties, ok := request["properties"].(map[string]any); ok {
			for name, schema := range requestProperties {
				properties[name] = schema
			}
			if values, ok := request["required"].([]any); ok {
				for _, value := range values {
					if name, ok := value.(string); ok {
						required = append(required, name)
					}
				}
			}
		} else if len(request) > 0 {
			properties["body"] = request
			required = append(required, "body")
		}
	}
	schema := map[string]any{"type": "object", "properties": properties}
	if len(required) > 0 {
		schema["required"] = uniqueStrings(required)
	}
	return schema
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

// MCPTools returns the primary-owner tool view from the active route contract.
func MCPTools() []map[string]any { return mcpToolsForKind("primary") }

func callMCPTool(name string, args map[string]any) (any, error) {
	return callMCPToolForIdentity(name, args, "primary", "", context.Background())
}

func callMCPToolForIdentity(name string, args map[string]any, kind, bearer string, requestContext context.Context, scopes ...string) (any, error) {
	for _, route := range apiregistry.Default().Routes() {
		if route.MCPName != name || !mcpRouteAllowed(route, kind, scopes...) {
			continue
		}
		return route.MCPCall(requestContext, bearer, args)
	}
	return nil, errors.New(`{"ok":false,"error":"NOT_FOUND","message":"Tool not found or unauthorized","details":{}}`)
}

// HealthCheckJSON handles health check endpoint returning JSON
func HealthCheckJSON(w http.ResponseWriter, r *http.Request) {
	health := server.CachedHealthSnapshot()
	status := http.StatusOK
	if health.Status == "unhealthy" || health.Status == "maintenance" || health.Status == "shutting_down" {
		status = http.StatusServiceUnavailable
	}
	textResponse := strings.HasSuffix(r.URL.Path, ".txt") || acceptsExplicitMediaType(r.Header.Get("Accept"), "text/plain")
	if textResponse {
		writeBody(w, status, "text/plain; charset=utf-8", []byte(server.FormatHealthAPIText(health)))
		return
	}
	writeJSON(w, status, health)
}

func acceptsExplicitMediaType(accept, mediaType string) bool {
	for _, part := range strings.Split(accept, ",") {
		candidate, parameters, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || !strings.EqualFold(candidate, mediaType) {
			continue
		}
		if rawQuality, exists := parameters["q"]; exists {
			quality, err := strconv.ParseFloat(rawQuality, 64)
			if err != nil || quality <= 0 {
				continue
			}
		}
		return true
	}
	return false
}

// GetRandomJoke returns a random joke
func GetRandomJoke(w http.ResponseWriter, r *http.Request) {
	jokes, ok := jokeCandidates(w, r)
	if !ok {
		return
	}
	selected := models.RandomJokesFrom(jokes, 1)
	if len(selected) == 0 {
		writeJSON(w, http.StatusNotFound, APIResponse{Type: "error", Value: "No jokes found matching the criteria"})
		return
	}
	joke := replaceJokeNames(selected[0], r.URL.Query().Get("firstName"), r.URL.Query().Get("lastName"))
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: joke})
}

// GetRandomJokes returns multiple random jokes
func GetRandomJokes(w http.ResponseWriter, r *http.Request) {
	count, err := strconv.Atoi(chi.URLParam(r, "count"))
	if err != nil || count < 1 || count > 100 {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "Count must be a number between 1 and 100"})
		return
	}
	jokes, ok := jokeCandidates(w, r)
	if !ok {
		return
	}
	jokes = models.RandomJokesFrom(jokes, count)
	for i := range jokes {
		jokes[i] = replaceJokeNames(jokes[i], r.URL.Query().Get("firstName"), r.URL.Query().Get("lastName"))
	}
	if len(jokes) == 0 {
		writeJSON(w, http.StatusNotFound, APIResponse{Type: "error", Value: "No jokes found matching the criteria"})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: jokes})
}

func jokeCandidates(w http.ResponseWriter, r *http.Request) ([]models.Joke, bool) {
	jokes := server.FilterGeoIPRestrictedJokes(r, models.GetAllJokes())
	category := strings.TrimSpace(r.URL.Query().Get("category"))
	if category != "" {
		if !validateCategories(w, []string{category}) {
			return nil, false
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}
	limitTo := strings.TrimSpace(r.URL.Query().Get("limitTo"))
	if limitTo != "" {
		include := parseCategoryList(limitTo)
		if !validateCategories(w, include) {
			return nil, false
		}
		jokes = models.FilterJokesByCategories(jokes, include, nil)
	}
	excludeValue := strings.TrimSpace(r.URL.Query().Get("exclude"))
	if excludeValue != "" {
		exclude := splitCategoryList(excludeValue)
		if !validateCategories(w, exclude) {
			return nil, false
		}
		jokes = models.FilterJokesByCategories(jokes, nil, exclude)
	}
	return jokes, true
}

func splitCategoryList(value string) []string {
	values := strings.Split(strings.Trim(value, "[]"), ",")
	result := make([]string, 0, len(values))
	for _, item := range values {
		if item = strings.TrimSpace(item); item != "" {
			result = append(result, item)
		}
	}
	return result
}

func replaceJokeNames(joke models.Joke, firstName, lastName string) models.Joke {
	if firstName == "" && lastName == "" {
		return joke
	}
	joke.Joke = models.ReplaceNameInJoke(joke.Joke, firstName, lastName)
	joke.Setup = models.ReplaceNameInJoke(joke.Setup, firstName, lastName)
	joke.Delivery = models.ReplaceNameInJoke(joke.Delivery, firstName, lastName)
	return joke
}

// GetJokeByID returns a specific joke by ID
func GetJokeByID(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	if server.GeoIPContentRestricted(r, "joke", idStr) {
		writeJSON(w, http.StatusNotFound, APIResponse{Type: "error", Value: "Joke not found"})
		return
	}
	joke := models.GetJokeByPublicID(idStr)
	if joke == nil {
		writeJSON(w, http.StatusNotFound, APIResponse{
			Type:  "error",
			Value: "Joke not found",
		})
		return
	}

	firstName := r.URL.Query().Get("firstName")
	lastName := r.URL.Query().Get("lastName")

	updated := replaceJokeNames(*joke, firstName, lastName)
	writeJSON(w, http.StatusOK, APIResponse{
		Type:  "success",
		Value: updated,
	})
}

// GetAllJokes returns all jokes with optional filtering
func GetAllJokes(w http.ResponseWriter, r *http.Request) {
	firstName := r.URL.Query().Get("firstName")
	lastName := r.URL.Query().Get("lastName")
	exclude := r.URL.Query().Get("exclude")
	limitTo := r.URL.Query().Get("limitTo")
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > 200 {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "q must be 200 characters or fewer"})
		return
	}
	page, pageOK := boundedIntQuery(r, "page", 1, 1, 1_000_000)
	limit, limitOK := boundedIntQuery(r, "limit", 25, 1, 100)
	if !pageOK || !limitOK {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "page must be positive and limit must be between 1 and 100"})
		return
	}

	category := strings.TrimSpace(r.URL.Query().Get("category"))
	jokes := server.FilterGeoIPRestrictedJokes(r, models.GetAllJokes())
	if category != "" {
		if !validateCategories(w, []string{category}) {
			return
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}

	var limitToCategories []string
	if limitTo != "" {
		limitToCategories = parseCategoryList(limitTo)
		if !validateCategories(w, limitToCategories) {
			return
		}
	}

	var excludeCategories []string
	if exclude != "" {
		excludeCategories = strings.Split(exclude, ",")
		for i := range excludeCategories {
			excludeCategories[i] = strings.TrimSpace(excludeCategories[i])
		}
		if !validateCategories(w, excludeCategories) {
			return
		}
	}

	jokes = models.FilterJokesByCategories(jokes, limitToCategories, excludeCategories)
	jokes = models.SearchJokes(jokes, query)
	total := len(jokes)
	jokes = models.Paginate(jokes, (page-1)*limit, limit)

	// Replace names if requested
	if firstName != "" || lastName != "" {
		for i := range jokes {
			jokes[i] = replaceJokeNames(jokes[i], firstName, lastName)
		}
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Type: "success",
		Value: map[string]any{
			"jokes": jokes,
			"meta": map[string]any{
				"total_in_database":     models.GetJokesCount(),
				"total_matching":        total,
				"returned":              len(jokes),
				"page":                  page,
				"limit":                 limit,
				"limited_to_categories": limitToCategories,
				"excluded_categories":   excludeCategories,
			},
		},
	})
}

// SearchJokes returns a bounded page of case-insensitive text matches.
func SearchJokes(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "q is required"})
		return
	}
	if len(query) > 200 {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "q must be 200 characters or fewer"})
		return
	}
	jokes := server.FilterGeoIPRestrictedJokes(r, models.GetAllJokes())
	if category := strings.TrimSpace(r.URL.Query().Get("category")); category != "" {
		if !validateCategories(w, []string{category}) {
			return
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}
	jokes = models.SearchJokes(jokes, query)
	total := len(jokes)
	page, pageOK := boundedIntQuery(r, "page", 1, 1, 1_000_000)
	limit, limitOK := boundedIntQuery(r, "limit", 25, 1, 100)
	if !pageOK || !limitOK {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "page must be positive and limit must be between 1 and 100"})
		return
	}
	jokes = models.Paginate(jokes, (page-1)*limit, limit)
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: map[string]any{"jokes": jokes, "meta": map[string]any{"query": query, "total_matching": total, "page": page, "limit": limit}}})
}

// GetJokesByCategory returns one bounded page of a category's jokes.
func GetJokesByCategory(w http.ResponseWriter, r *http.Request) {
	category := chi.URLParam(r, "category")
	if !validateCategories(w, []string{category}) {
		return
	}
	jokes := server.FilterGeoIPRestrictedJokes(r, models.GetJokesByCategory(category))
	total := len(jokes)
	page, pageOK := boundedIntQuery(r, "page", 1, 1, 1_000_000)
	limit, limitOK := boundedIntQuery(r, "limit", 25, 1, 100)
	if !pageOK || !limitOK {
		writeJSON(w, http.StatusBadRequest, APIResponse{Type: "error", Value: "page must be positive and limit must be between 1 and 100"})
		return
	}
	jokes = models.Paginate(jokes, (page-1)*limit, limit)
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: map[string]any{"category": category, "jokes": jokes, "meta": map[string]any{"total_matching": total, "page": page, "limit": limit}}})
}

func boundedIntQuery(r *http.Request, name string, fallback, minimum, maximum int) (int, bool) {
	value := r.URL.Query().Get(name)
	if value == "" {
		return fallback, true
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed < minimum || parsed > maximum {
		return 0, false
	}
	return parsed, true
}

// GetCategories returns all available categories
func GetCategories(w http.ResponseWriter, r *http.Request) {
	categories := models.GetCategories()
	result := make([]map[string]any, 0, len(categories))
	for _, category := range categories {
		result = append(result, map[string]any{"category": category, "count": len(models.GetJokesByCategory(category))})
	}
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: result})
}

// GetCount returns joke count and statistics
func GetCount(w http.ResponseWriter, r *http.Request) {
	categories := models.GetCategories()
	categoryStats := []map[string]any{}

	for _, cat := range categories {
		jokes := models.GetJokesByCategory(cat)
		categoryStats = append(categoryStats, map[string]any{
			"name":  cat,
			"count": len(jokes),
		})
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Type: "success",
		Value: map[string]any{
			"total":      models.GetJokesCount(),
			"categories": categoryStats,
		},
	})
}

// GetDocs returns API documentation
func GetDocs(w http.ResponseWriter, r *http.Request) {
	apiBasePath := server.APIBasePath()
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: map[string]any{
		"title":       "JOKES API Documentation",
		"version":     server.AssetVersion,
		"description": "A comprehensive jokes API with 5000+ jokes across multiple categories",
		"base_url":    server.RequestOriginFromRequest(r),
		"endpoints": map[string]any{
			"/healthz":                                   "Health check endpoint",
			apiBasePath + "/jokes/random":                "Get a random joke",
			apiBasePath + "/jokes/random/:count":         "Get multiple random jokes (1-100)",
			apiBasePath + "/jokes/:id":                   "Get a specific joke by ID",
			apiBasePath + "/jokes/all":                   "Browse jokes with filtering and pagination",
			apiBasePath + "/jokes/search":                "Search jokes by text",
			apiBasePath + "/jokes/categories/{category}": "Browse a category",
			apiBasePath + "/jokes/categories":            "Get all available categories",
			apiBasePath + "/jokes/count":                 "Get total number of jokes and category stats",
		},
		"query_parameters": map[string]any{
			"firstName": "Replace 'Chuck' with this name",
			"lastName":  "Replace 'Norris' with this name",
			"limitTo":   "Array of categories to limit to. Format: [category] or [category1,category2]",
			"exclude":   "Comma-separated categories to exclude",
			"category":  "Filter by category",
			"q":         "Search joke text or category names (up to 200 characters)",
			"page":      "One-based result page (default 1)",
			"limit":     "Results per page, 1-100 (default 25)",
		},
		"categories": models.GetCategories(),
	}})
}

// GetRoot returns root API information
func GetRoot(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, APIResponse{Type: "success", Value: server.GraphQLAPIRootData()})
}

// Helper functions

func parseCategoryList(limitTo string) []string {
	// Remove brackets and parse
	limitTo = strings.Trim(limitTo, "[]")
	limitTo = strings.TrimSpace(limitTo)

	if limitTo == "" {
		return []string{}
	}

	categories := strings.Split(limitTo, ",")
	result := []string{}
	for _, cat := range categories {
		cat = strings.TrimSpace(cat)
		if cat != "" {
			result = append(result, cat)
		}
	}
	return result
}

func validateCategories(w http.ResponseWriter, categories []string) bool {
	invalidCats := []string{}
	for _, cat := range categories {
		if !models.IsCategoryValid(cat) {
			invalidCats = append(invalidCats, cat)
		}
	}

	if len(invalidCats) > 0 {
		writeJSON(w, http.StatusBadRequest, APIResponse{
			Type:  "error",
			Value: "Invalid categories: " + strings.Join(invalidCats, ", ") + ". Available categories: " + strings.Join(models.GetCategories(), ", "),
		})
		return false
	}

	return true
}

// ServeOpenAPIJSON serves the OpenAPI specification as JSON
func ServeOpenAPIJSON(w http.ResponseWriter, r *http.Request) {
	var document map[string]any
	if err := json.Unmarshal(swagger.GenerateServedJSON(), &document); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "SERVER_ERROR", "message": "OpenAPI document is unavailable"})
		return
	}
	origin, err := url.Parse(server.RequestOriginFromRequest(r))
	if err != nil || origin.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "BAD_REQUEST", "message": "Request host is invalid"})
		return
	}
	document["host"] = origin.Host
	document["schemes"] = []string{origin.Scheme}
	if info, ok := document["info"].(map[string]any); ok {
		info["version"] = server.AssetVersion
	}
	writeJSON(w, http.StatusOK, document)
}

// GraphQL handlers

// HandleGraphQL handles GraphQL queries via POST
func HandleGraphQL(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var request struct {
		Query         string                 `json:"query" form:"query"`
		OperationName string                 `json:"operationName" form:"operationName"`
		Variables     map[string]interface{} `json:"variables"`
	}
	formRequest := strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded")
	var bindErr error
	if formRequest {
		bindErr = r.ParseForm()
		if bindErr == nil {
			request.Query = r.Form.Get("query")
			request.OperationName = r.Form.Get("operationName")
		}
	} else {
		bindErr = json.NewDecoder(r.Body).Decode(&request)
	}
	if bindErr != nil || strings.TrimSpace(request.Query) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]any{{
			"message": "Invalid request",
			"extensions": map[string]any{
				"code":   "GRAPHQL_REQUEST_ERROR",
				"status": http.StatusBadRequest,
			},
		}}})
		return
	}

	result := executeGraphQLRequest(graphqlruntime.WithHTTPRequest(r.Context(), r), request.Query, request.OperationName, request.Variables)
	ensureGraphQLErrorCodes(result)
	writeJSON(w, http.StatusOK, result)
}

// HandleGraphQLGet executes query-only GraphQL requests using URL parameters.
func HandleGraphQLGet(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if query == "" {
		writeJSONWithContentType(w, http.StatusUnprocessableEntity, "application/graphql-response+json", map[string]any{
			"errors": []map[string]any{{
				"message": "Missing required query parameter: query",
				"extensions": map[string]any{
					"code":   "VALIDATION_FAILED",
					"status": http.StatusUnprocessableEntity,
				},
			}},
		})
		return
	}
	variables := map[string]interface{}(nil)
	if rawVariables := strings.TrimSpace(r.URL.Query().Get("variables")); rawVariables != "" {
		if err := json.Unmarshal([]byte(rawVariables), &variables); err != nil || variables == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"errors": []map[string]any{{"message": "GraphQL variables must be a JSON object", "extensions": map[string]any{"code": "GRAPHQL_REQUEST_ERROR", "status": http.StatusBadRequest}}}})
			return
		}
	}
	result := executeGraphQLRequest(graphqlruntime.WithHTTPRequest(r.Context(), r), query, r.URL.Query().Get("operationName"), variables)
	ensureGraphQLErrorCodes(result)
	writeJSON(w, http.StatusOK, result)
}

func ensureGraphQLErrorCodes(response map[string]any) {
	errorsList, ok := response["errors"].([]any)
	if !ok {
		return
	}
	for _, rawError := range errorsList {
		graphqlError, ok := rawError.(map[string]any)
		if !ok {
			continue
		}
		extensions, ok := graphqlError["extensions"].(map[string]any)
		if !ok {
			extensions = make(map[string]any)
			graphqlError["extensions"] = extensions
		}
		if code, ok := extensions["code"].(string); !ok || strings.TrimSpace(code) == "" {
			extensions["code"] = "GRAPHQL_ERROR"
		}
		if _, ok := extensions["status"]; !ok {
			extensions["status"] = http.StatusOK
		}
	}
}

// executeGraphQL executes a GraphQL query with the shared schema and resolver.
func executeGraphQL(query string, variables map[string]interface{}) map[string]any {
	return executeGraphQLRequest(context.Background(), query, "", variables)
}

func executeGraphQLRequest(ctx context.Context, query, operationName string, variables map[string]interface{}) map[string]any {
	schema, err := graphqlruntime.ParseSchema()
	if err != nil {
		return map[string]any{"errors": []map[string]any{{"message": "GraphQL schema is unavailable"}}}
	}
	response := graphqlruntime.Execute(ctx, schema, query, operationName, variables)
	encoded, err := json.Marshal(response)
	if err != nil {
		return map[string]any{"errors": []map[string]any{{"message": "GraphQL response could not be encoded"}}}
	}
	result := make(map[string]any)
	if err := json.Unmarshal(encoded, &result); err != nil {
		return map[string]any{"errors": []map[string]any{{"message": "GraphQL response could not be decoded"}}}
	}
	return result
}

// Metrics handler

// ServeMetrics serves Prometheus-compatible metrics
func ServeMetrics(w http.ResponseWriter, r *http.Request) {
	jokesCount := models.GetJokesCount()
	categoriesCount := len(models.GetCategories())

	metrics := `# HELP jokes_total Total number of jokes in database
# TYPE jokes_total gauge
jokes_total ` + strconv.Itoa(jokesCount) + `

# HELP jokes_categories_total Total number of joke categories
# TYPE jokes_categories_total gauge
jokes_categories_total ` + strconv.Itoa(categoriesCount) + `

# HELP jokes_api_info API version information
# TYPE jokes_api_info gauge
jokes_api_info{version="1.0.0"} 1

# HELP jokes_api_up API health status (1 = up, 0 = down)
# TYPE jokes_api_up gauge
jokes_api_up 1
`
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	writeText(w, http.StatusOK, metrics)
}
