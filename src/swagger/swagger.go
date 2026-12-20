// Package swagger generates its served OpenAPI document from annotations.go.
//
//go:generate go run ./cmd/openapi-gen -output openapi.json
package swagger

import (
	_ "embed"
	"encoding/json"
	"strings"
	"sync"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/server"
)

// SwaggerJSON is generated from annotations.go before each project build.
//
//go:embed openapi.json
var SwaggerJSON []byte

var mountedConditions = struct {
	sync.RWMutex
	values map[string]bool
}{values: map[string]bool{"server.metrics.enabled": false, "server.metrics.root.enabled": true, "server.healthz.root.enabled": false}}

// SetMountedConditions publishes the effective optional-route settings from
// server startup so the served spec matches the routes mounted for this run.
func SetMountedConditions(values map[string]bool) {
	mountedConditions.Lock()
	mountedConditions.values = make(map[string]bool, len(values))
	for name, enabled := range values {
		mountedConditions.values[name] = enabled
	}
	mountedConditions.Unlock()
}

// GenerateServedJSON removes optional operations disabled for this process.
func GenerateServedJSON() []byte {
	var document map[string]any
	if err := json.Unmarshal(GenerateJSON(), &document); err != nil {
		panic(err)
	}
	mountedConditions.RLock()
	conditions := make(map[string]bool, len(mountedConditions.values))
	for name, enabled := range mountedConditions.values {
		conditions[name] = enabled
	}
	mountedConditions.RUnlock()
	paths := document["paths"].(map[string]any)
	for path, rawItem := range paths {
		item := rawItem.(map[string]any)
		for method, rawOperation := range item {
			operation := rawOperation.(map[string]any)
			condition, _ := operation["x-mounted-when"].(string)
			if condition == "" {
				continue
			}
			enabled := true
			for _, name := range strings.Split(condition, " && ") {
				if !conditions[name] {
					enabled = false
					break
				}
			}
			if !enabled {
				delete(item, method)
			}
		}
		if len(item) == 0 {
			delete(paths, path)
		}
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		panic(err)
	}
	return encoded
}

// GenerateJSON serializes the API annotations as a Swagger 2.0 document. Full
// paths are used so compatibility aliases can coexist with versioned routes.
func GenerateJSON() []byte {
	document := map[string]any{
		"swagger":             "2.0",
		"info":                map[string]any{"title": "Jokes API", "description": "Jokes service API.", "version": "1.0.0"},
		"basePath":            "",
		"consumes":            []string{"application/json"},
		"produces":            []string{"application/json"},
		"securityDefinitions": map[string]any{"BearerAuth": map[string]any{"type": "apiKey", "name": "Authorization", "in": "header", "description": "Use: Bearer <token>"}},
		"definitions":         apiregistry.Default().Definitions(),
		"paths":               make(map[string]any),
	}
	paths := document["paths"].(map[string]any)
	for _, annotation := range apiregistry.Default().Routes() {
		if annotation.Internal || !annotation.Listed {
			continue
		}
		path := strings.Replace(annotation.Path, "/api/{api_version}", server.APIBasePath(), 1)
		item, _ := paths[path].(map[string]any)
		if item == nil {
			item = make(map[string]any)
			paths[path] = item
		}
		responses := responsesWithCanonicalErrors(annotation.Responses)
		if annotation.Response != nil {
			if response, ok := responses["200"].(map[string]any); ok {
				response["schema"] = annotation.Response
			}
		}
		operation := map[string]any{"operationId": annotation.OperationID, "summary": annotation.Summary, "responses": responses}
		if annotation.Parameters != nil {
			operation["parameters"] = append([]any(nil), annotation.Parameters...)
		}
		if annotation.Request != nil {
			parameters, _ := operation["parameters"].([]any)
			parameters = append(parameters, map[string]any{"name": "body", "in": "body", "required": true, "schema": annotation.Request})
			operation["parameters"] = parameters
		}
		if annotation.Produces != nil {
			operation["produces"] = annotation.Produces
		}
		if annotation.Consumes != nil {
			operation["consumes"] = annotation.Consumes
		}
		if annotation.Auth != "none" {
			operation["security"] = []any{map[string]any{"BearerAuth": []string{}}}
		}
		if annotation.MountedWhen != "" {
			operation["x-mounted-when"] = annotation.MountedWhen
		}
		item[strings.ToLower(annotation.Method)] = operation
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		panic(err)
	}
	return encoded
}

func responsesWithCanonicalErrors(source map[string]any) map[string]any {
	responses := make(map[string]any, len(source))
	for status, raw := range source {
		response, ok := raw.(map[string]any)
		if !ok {
			responses[status] = raw
			continue
		}
		copyResponse := make(map[string]any, len(response)+1)
		for key, value := range response {
			copyResponse[key] = value
		}
		if (strings.HasPrefix(status, "4") || strings.HasPrefix(status, "5")) && copyResponse["schema"] == nil {
			copyResponse["schema"] = ref("ErrorEnvelope")
		}
		responses[status] = copyResponse
	}
	return responses
}
