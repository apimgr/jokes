package route

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/metrics"
	"github.com/apimgr/jokes/src/server"
)

var sensitiveURLQueryParameters = map[string]struct{}{
	"token": {}, "session": {}, "code": {}, "key": {}, "password": {}, "secret": {},
	"auth": {}, "pwd": {}, "api_key": {}, "apikey": {}, "access_token": {}, "refresh_token": {},
}

func sanitizePublicJSON(body []byte, requestPath, method string, status int) ([]byte, error) {
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return nil, err
	}
	registry := apiregistry.Default()
	if registry == nil {
		return json.Marshal(sanitizeSchemaValue(value, nil, nil, "production", ""))
	}
	schema := responseSchema(registry, requestPath, method, status)
	if schema == nil {
		if requestPath == "/healthz" || requestPath == "/api/healthz" {
			schema = registry.Definitions()["HealthResponse"]
		} else if object, ok := value.(map[string]any); ok {
			if _, canonical := object["ok"]; canonical {
				schema = map[string]any{"type": "object", "properties": map[string]any{
					"ok": map[string]any{}, "data": map[string]any{}, "error": map[string]any{},
					"message": map[string]any{}, "details": map[string]any{},
				}}
			}
		}
	}
	return json.Marshal(sanitizeSchemaValue(value, schema, registry.Definitions(), server.HealthSnapshot().Mode, ""))
}

func responseSchema(registry *apiregistry.Registry, requestPath, method string, status int) any {
	for _, route := range registry.Routes() {
		if !strings.EqualFold(route.Method, method) || !matchesRoutePath(route.Path, requestPath) {
			continue
		}
		response, ok := route.Responses[strconv.Itoa(status)]
		if !ok {
			response = route.Responses["default"]
		}
		if responseMap, ok := response.(map[string]any); ok {
			return responseMap["schema"]
		}
	}
	return nil
}

func matchesRoutePath(routePath, requestPath string) bool {
	routePath = strings.Replace(routePath, "/api/{api_version}", server.APIBasePath(), 1)
	routeParts := strings.Split(strings.Trim(routePath, "/"), "/")
	requestParts := strings.Split(strings.Trim(requestPath, "/"), "/")
	if len(routeParts) != len(requestParts) {
		return false
	}
	for index, routePart := range routeParts {
		if strings.HasPrefix(routePart, "{") && strings.HasSuffix(routePart, "}") {
			if requestParts[index] == "" {
				return false
			}
			continue
		}
		if routePart != requestParts[index] {
			return false
		}
	}
	return true
}

func sanitizeSchemaValue(value, schema any, definitions map[string]any, mode, key string) any {
	schemaMap, _ := schema.(map[string]any)
	if reference, ok := schemaMap["$ref"].(string); ok {
		name := strings.TrimPrefix(reference, "#/definitions/")
		if definition, exists := definitions[name]; exists {
			schema = definition
			schemaMap, _ = schema.(map[string]any)
		}
	}
	if object, ok := value.(map[string]any); ok {
		properties, _ := schemaMap["properties"].(map[string]any)
		additional, _ := schemaMap["additionalProperties"].(bool)
		result := make(map[string]any, len(object))
		for key, field := range object {
			fieldSchema, allowed := properties[key]
			if len(properties) > 0 && !allowed && !additional {
				continue
			}
			if fieldMap, ok := fieldSchema.(map[string]any); ok && strings.EqualFold(mode, "production") && strings.EqualFold(strings.TrimSpace(stringValue(fieldMap["dev_only"])), "true") {
				continue
			}
			result[key] = sanitizeSchemaValue(field, fieldSchema, definitions, mode, key)
		}
		return result
	}
	if values, ok := value.([]any); ok {
		itemSchema := schemaMap["items"]
		result := make([]any, len(values))
		for index, item := range values {
			result[index] = sanitizeSchemaValue(item, itemSchema, definitions, mode, key)
		}
		return result
	}
	if text, ok := value.(string); ok {
		return sanitizePublicString(text, key, schemaMap)
	}
	return value
}

func stringValue(value any) string {
	text, _ := value.(string)
	return text
}

func sanitizePublicString(value, key string, schema map[string]any) string {
	format, _ := schema["format"].(string)
	urlField := strings.Contains(strings.ToLower(key), "url") || strings.Contains(strings.ToLower(key), "uri") || format == "uri"
	if urlField {
		value = redactSensitiveURL(value)
	}
	value = metrics.SanitizeLogMessage(value)
	limit := 0
	lowerKey := strings.ToLower(key)
	switch {
	case urlField:
		limit = 256
	case strings.Contains(lowerKey, "stack"):
		limit = 2048
	case strings.Contains(lowerKey, "message"), strings.Contains(lowerKey, "sample"):
		limit = 200
	}
	if limit > 0 {
		characters := []rune(value)
		if len(characters) > limit {
			value = string(characters[:limit])
		}
	}
	return value
}

func redactSensitiveURL(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return "[redacted]"
	}
	if parsed.RawQuery == "" {
		return value
	}
	query, queryErr := url.ParseQuery(parsed.RawQuery)
	if queryErr != nil {
		return "[redacted]"
	}
	changed := false
	for key := range query {
		if _, sensitive := sensitiveURLQueryParameters[strings.ToLower(key)]; sensitive {
			query[key] = []string{"[redacted]"}
			changed = true
		}
	}
	if !changed {
		return value
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func minimumSensitiveResponseDelay(start time.Time) {
	const minimum = 100 * time.Millisecond
	if elapsed := time.Since(start); elapsed < minimum {
		time.Sleep(minimum - elapsed)
	}
}
