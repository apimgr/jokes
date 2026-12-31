// Package apiregistry owns the framework-neutral metadata and mounting
// contract for HTTP API routes.
package apiregistry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

// Route describes one mounted HTTP API operation and every surface that
// publishes or serializes it.
type Route struct {
	Method       string
	Path         string
	OperationID  string
	Summary      string
	Auth         string
	Security     bool
	CacheSafe    bool
	UsesDatabase bool
	Listed       bool
	Internal     bool
	DebugOnly    bool
	Request      any
	Response     any
	Primary      string
	Message      string
	Binary       string
	Class        string
	Handler      http.HandlerFunc
	MCPName      string
	MCPCall      func(context.Context, string, map[string]any) (any, error)

	Parameters  []any
	Responses   map[string]any
	Produces    []string
	Consumes    []string
	MountedWhen string
	Alias       bool
}

// MountFunc installs a route in the active HTTP server. Keeping this adapter
// in the caller lets the registry remain independent of the server framework.
type MountFunc func(Route) error

// Registry validates and stores route definitions. When a mount function is
// supplied, Add mounts each accepted route exactly once before recording it.
type Registry struct {
	mu     sync.RWMutex
	routes []Route
	byKey  map[string]int
	ids    map[string]struct{}
	mount  MountFunc
	defs   map[string]any
}

var (
	defaultMu sync.RWMutex
	defaultDB = New(nil)
)

// New creates an empty registry. A nil mount function is useful to construct
// the immutable contract used by documentation generators.
func New(mount MountFunc) *Registry {
	return &Registry{
		byKey: make(map[string]int),
		ids:   make(map[string]struct{}),
		mount: mount,
		defs:  make(map[string]any),
	}
}

// Add validates, mounts and records one route definition.
func (r *Registry) Add(route Route) error {
	if r == nil {
		return errors.New("API route registry is nil")
	}
	route.Method = strings.ToUpper(strings.TrimSpace(route.Method))
	route.Path = strings.TrimSpace(route.Path)
	route.OperationID = strings.TrimSpace(route.OperationID)
	route.Summary = strings.TrimSpace(route.Summary)
	route.Auth = strings.ToLower(strings.TrimSpace(route.Auth))
	if route.Method == "" || route.Path == "" || route.OperationID == "" || route.Summary == "" {
		return fmt.Errorf("API route requires method, path, operation ID, and summary")
	}
	switch route.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
	default:
		return fmt.Errorf("API route %s %s has unsupported method", route.Method, route.Path)
	}
	if !strings.HasPrefix(route.Path, "/") || strings.ContainsAny(route.Path, "?#") {
		return fmt.Errorf("API route %s %s must be an absolute path without query or fragment", route.Method, route.Path)
	}
	switch route.Auth {
	case "none", "owner", "operator", "token", "service":
	default:
		return fmt.Errorf("API route %s %s has unsupported auth mode %q", route.Method, route.Path, route.Auth)
	}
	if route.Internal {
		route.Listed = false
	}
	if route.Auth == "operator" || route.Auth == "service" {
		route.Listed = false
	}
	switch strings.ToLower(strings.TrimSpace(route.Class)) {
	case "":
		route.Class = "standard"
	case "standard", "upload", "download", "stream", "job":
		route.Class = strings.ToLower(strings.TrimSpace(route.Class))
	default:
		return fmt.Errorf("API route %s %s has unsupported timeout class %q", route.Method, route.Path, route.Class)
	}
	if route.Binary != "" && !strings.Contains(route.Binary, "/") {
		return fmt.Errorf("API route %s %s has invalid binary media type %q", route.Method, route.Path, route.Binary)
	}
	key := route.Method + " " + route.Path
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byKey[key]; exists {
		return fmt.Errorf("duplicate API route %s", key)
	}
	if _, exists := r.ids[route.OperationID]; exists {
		return fmt.Errorf("duplicate API operation ID %q", route.OperationID)
	}
	if r.mount != nil {
		if route.Handler == nil {
			return fmt.Errorf("API route %s has no handler", key)
		}
		if err := r.mount(route); err != nil {
			return fmt.Errorf("mount API route %s: %w", key, err)
		}
	}
	r.byKey[key] = len(r.routes)
	r.ids[route.OperationID] = struct{}{}
	r.routes = append(r.routes, cloneRoute(route))
	return nil
}

// Routes returns an independent snapshot in registration order.
func (r *Registry) Routes() []Route {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	routes := make([]Route, len(r.routes))
	for index, route := range r.routes {
		routes[index] = cloneRoute(route)
	}
	return routes
}

// Find resolves a registered route by HTTP method and framework-neutral path.
func (r *Registry) Find(method, path string) (Route, bool) {
	if r == nil {
		return Route{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	index, ok := r.byKey[strings.ToUpper(method)+" "+path]
	if !ok {
		return Route{}, false
	}
	return cloneRoute(r.routes[index]), true
}

// SetDefinitions stores the reusable OpenAPI schema definitions associated
// with this route contract.
func (r *Registry) SetDefinitions(definitions map[string]any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defs = make(map[string]any, len(definitions))
	for name, value := range definitions {
		r.defs[name] = value
	}
}

// Definitions returns a shallow copy of the registered OpenAPI definitions.
func (r *Registry) Definitions() map[string]any {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	definitions := make(map[string]any, len(r.defs))
	for name, value := range r.defs {
		definitions[name] = value
	}
	return definitions
}

// SetDefault replaces the registry consumed by API documentation and
// discovery integrations.
func SetDefault(registry *Registry) {
	if registry == nil {
		return
	}
	defaultMu.Lock()
	defaultDB = registry
	defaultMu.Unlock()
}

// Default returns the registry currently used by API documentation and
// discovery integrations.
func Default() *Registry {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultDB
}

func cloneRoute(route Route) Route {
	route.Parameters = append([]any(nil), route.Parameters...)
	route.Produces = append([]string(nil), route.Produces...)
	route.Consumes = append([]string(nil), route.Consumes...)
	if route.Responses != nil {
		responses := make(map[string]any, len(route.Responses))
		for status, response := range route.Responses {
			responses[status] = response
		}
		route.Responses = responses
	}
	return route
}
