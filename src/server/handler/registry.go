package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/server"
	"github.com/apimgr/jokes/src/swagger"
	"github.com/go-chi/chi/v5"
)

func init() {
	registry := apiregistry.New(nil)
	registry.SetDefinitions(apiregistry.Default().Definitions())
	for index, route := range swagger.Annotations {
		if mcpToolEligible(route) {
			handler := ResolveAPIRoute(route)
			if handler != nil {
				route.MCPName = mcpToolName(route)
				route.MCPCall = invokeMCPRoute(handler, route)
			}
		}
		swagger.Annotations[index] = route
		if err := registry.Add(route); err != nil {
			panic(err)
		}
	}
	apiregistry.SetDefault(registry)
}

// ResolveAPIRoute resolves the handler for a route contract. The registry
// remains framework-neutral; the active chi router installs this standard HTTP
// handler using the route's method and path.
func ResolveAPIRoute(route apiregistry.Route) http.HandlerFunc {
	path := route.Path
	if path == "/api/{api_version}" || path == "/api/" {
		return GetRoot
	}
	switch path {
	case "/api/{api_version}/homepage":
		return server.ContextHandler(server.ServeHomepageJSON)
	case "/api/{api_version}/server/healthz", "/api/{api_version}/server/healthz.txt", "/api/healthz", "/api/healthz.txt":
		return HealthCheckJSON
	case "/api/{api_version}/server/preferences/tokens":
		if strings.EqualFold(route.Method, http.MethodGet) {
			return server.ContextHandler(server.APIListTokens)
		}
		return server.ContextHandler(server.APICreateLinked)
	case "/api/{api_version}/server/preferences/tokens/primary":
		if strings.EqualFold(route.Method, http.MethodPost) {
			return server.ContextHandler(server.APIIssuePrimary)
		}
		return server.ContextHandler(server.APIRevokePrimary)
	case "/api/{api_version}/server/preferences/tokens/primary/reveal":
		return server.ContextHandler(server.APIRevealPrimary)
	case "/api/{api_version}/server/preferences/tokens/primary/rotate":
		return server.ContextHandler(server.APIRotatePrimary)
	case "/api/{api_version}/server/preferences/tokens/{token_id}/reveal":
		return server.ContextHandler(func(c *server.RequestContext) { server.APITokenAction(c, "reveal") })
	case "/api/{api_version}/server/preferences/tokens/{token_id}/rotate":
		return server.ContextHandler(func(c *server.RequestContext) { server.APITokenAction(c, "rotate") })
	case "/api/{api_version}/server/preferences/tokens/{token_id}":
		if strings.EqualFold(route.Method, http.MethodPatch) {
			return server.ContextHandler(func(c *server.RequestContext) { server.APITokenAction(c, "update") })
		}
		return server.ContextHandler(func(c *server.RequestContext) { server.APITokenAction(c, "revoke") })
	case "/api/{api_version}/server/auth/check":
		return server.ContextHandler(server.APIAuthCheck)
	case "/api/{api_version}/server/contact":
		if strings.EqualFold(route.Method, http.MethodPost) {
			return server.ContextHandler(server.SubmitContactAPI)
		}
		return server.ContextHandler(server.ServeServerInfoJSON)
	case "/server/contact":
		return server.ContextHandler(server.SubmitContact)
	case "/api/{api_version}/server/mcp", "/api/mcp", "/mcp":
		return HandleMCP
	case "/api/{api_version}/server/graphql", "/api/graphql":
		if strings.EqualFold(route.Method, http.MethodGet) {
			return HandleGraphQLGet
		}
		return HandleGraphQL
	case "/api/{api_version}/server/swagger", "/api/swagger", "/api/swagger.txt":
		return ServeOpenAPIJSON
	case "/api/autodiscover":
		return http.HandlerFunc(server.ServeAutodiscover)
	case "/api/{api_version}/cli/binaries/{filename}":
		return http.HandlerFunc(server.ServeCLIBinary)
	case "/api/{api_version}/server/preferences":
		if strings.EqualFold(route.Method, http.MethodGet) {
			return server.ContextHandler(server.ServePreferencesJSON)
		}
		return server.ContextHandler(server.SavePreferencesAPI)
	case "/api/{api_version}/server/preferences/sync":
		if strings.EqualFold(route.Method, http.MethodPost) {
			return server.ContextHandler(server.ImportPreferenceSync)
		}
		return server.ContextHandler(server.ServePreferenceSync)
	case "/api/{api_version}/server/preferences/sync/import":
		return server.ContextHandler(server.ImportPreferenceSync)
	case "/api/{api_version}/jokes/random", "/api/{api_version}/jokes/random.txt":
		return GetRandomJoke
	case "/api/{api_version}/jokes/random/{count}", "/api/{api_version}/jokes/random/{count}.txt":
		return GetRandomJokes
	case "/api/{api_version}/jokes/search", "/api/{api_version}/jokes/search.txt":
		return SearchJokes
	case "/api/{api_version}/jokes/categories", "/api/{api_version}/jokes/categories.txt":
		return GetCategories
	case "/api/{api_version}/jokes/categories/{category}":
		return GetJokesByCategory
	case "/api/{api_version}/jokes/count", "/api/{api_version}/jokes/count.txt":
		return GetCount
	case "/api/{api_version}/jokes/all", "/api/{api_version}/jokes/all.txt":
		return GetAllJokes
	case "/api/{api_version}/jokes/{id}":
		return GetJokeByID
	case "/api/{api_version}/server/about", "/api/{api_version}/server/help", "/api/{api_version}/server/help/mcp", "/api/{api_version}/server/privacy", "/api/{api_version}/server/terms", "/api/{api_version}/server/dpo", "/api/{api_version}/server/security", "/api/{api_version}/server/security/policy", "/api/{api_version}/server/security/thanks":
		return server.ContextHandler(server.ServeServerInfoJSON)
	default:
		return nil
	}
}

func mcpToolEligible(route apiregistry.Route) bool {
	if route.Alias || route.Internal || route.Binary != "" || strings.HasSuffix(route.Path, ".txt") {
		return false
	}
	if route.Path == "/mcp" || route.Path == "/api/mcp" || strings.HasSuffix(route.Path, "/server/mcp") || strings.HasSuffix(route.Path, "/server/auth/check") {
		return false
	}
	if strings.Contains(route.Path, "/server/reports/") {
		return false
	}
	return route.Path != "/api/{api_version}/server/preferences" && !strings.HasPrefix(route.Path, "/api/{api_version}/server/preferences/")
}

func mcpToolName(route apiregistry.Route) string {
	return route.OperationID
}

func invokeMCPRoute(handler http.HandlerFunc, route apiregistry.Route) func(context.Context, string, map[string]any) (any, error) {
	return func(requestContext context.Context, bearer string, arguments map[string]any) (any, error) {
		if arguments == nil {
			arguments = map[string]any{}
		}
		path := strings.Replace(route.Path, "/api/{api_version}", server.APIBasePath(), 1)
		params := make(map[string]string)
		pathArguments := make(map[string]struct{})
		parts := strings.Split(path, "/")
		for index, part := range parts {
			if !strings.HasPrefix(part, "{") || !strings.HasSuffix(part, "}") {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
			value, exists := arguments[name]
			if !exists {
				return nil, errors.New(`{"ok":false,"error":"VALIDATION_FAILED","message":"A required tool argument is missing","details":{}}`)
			}
			textValue := fmt.Sprint(value)
			parts[index] = url.PathEscape(textValue)
			params[name] = textValue
			pathArguments[name] = struct{}{}
		}
		path = strings.Join(parts, "/")
		query := url.Values{}
		for _, parameter := range route.Parameters {
			definition, ok := parameter.(map[string]any)
			if !ok || definition["in"] != "query" {
				continue
			}
			name, _ := definition["name"].(string)
			if value, exists := arguments[name]; exists {
				query.Set(name, fmt.Sprint(value))
			}
		}
		if encoded := query.Encode(); encoded != "" {
			path += "?" + encoded
		}
		body := bytes.NewReader(nil)
		if route.Request != nil {
			payload := make(map[string]any, len(arguments))
			for key, value := range arguments {
				if _, isPath := pathArguments[key]; !isPath {
					payload[key] = value
				}
			}
			if nested, ok := payload["body"].(map[string]any); ok && len(payload) == 1 {
				payload = nested
			}
			encoded, err := json.Marshal(payload)
			if err != nil {
				return nil, errors.New(`{"ok":false,"error":"VALIDATION_FAILED","message":"Tool arguments could not be encoded","details":{}}`)
			}
			body = bytes.NewReader(encoded)
		}
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(route.Method, path, body).WithContext(requestContext)
		routeContext := chi.NewRouteContext()
		for name, value := range params {
			routeContext.URLParams.Add(name, value)
		}
		request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeContext))
		request.Header.Set("Accept", "application/json")
		if route.Request != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		handler(recorder, request)
		var result any
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
			return nil, err
		}
		if recorder.Code >= http.StatusBadRequest {
			encodedError, err := json.Marshal(result)
			if err != nil {
				return nil, errors.New(`{"ok":false,"error":"INTERNAL_ERROR","message":"Tool call failed","details":{}}`)
			}
			return nil, errors.New(string(encodedError))
		}
		return result, nil
	}
}
