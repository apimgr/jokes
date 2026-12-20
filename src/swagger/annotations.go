package swagger

import (
	"strings"

	"github.com/apimgr/jokes/src/apiregistry"
	"github.com/apimgr/jokes/src/server"
)

// Operation is the compatibility name for the route contract type.
type Operation = apiregistry.Route

func resp(description string) map[string]any { return map[string]any{"description": description} }
func pp(name, kind string) map[string]any {
	return map[string]any{"name": name, "in": "path", "required": true, "type": kind}
}

func qp(name, kind string, required bool) map[string]any {
	return map[string]any{"name": name, "in": "query", "required": required, "type": kind}
}

func bp(schema map[string]any) map[string]any {
	return map[string]any{"name": "body", "in": "body", "required": true, "schema": schema}
}

func obj(properties map[string]any) map[string]any {
	return map[string]any{"type": "object", "properties": properties}
}
func ref(name string) map[string]any { return map[string]any{"$ref": "#/definitions/" + name} }
func schemaResp(description string, schema map[string]any) map[string]any {
	return map[string]any{"description": description, "schema": schema}
}

func successResp(description string, data map[string]any) map[string]any {
	return schemaResp(description, obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{true}}, "data": data}))
}

func healthChecksSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"database":        map[string]any{"type": "string", "enum": []string{"ok", "error"}},
			"cache":           map[string]any{"type": "string", "enum": []string{"ok", "error"}},
			"disk":            map[string]any{"type": "string", "enum": []string{"ok", "error"}},
			"scheduler":       map[string]any{"type": "string", "enum": []string{"ok", "error"}},
			"tor":             map[string]any{"type": "string", "enum": []string{"ok", "degraded"}},
			"i2p":             map[string]any{"type": "string", "enum": []string{"ok", "degraded"}},
			"geoip_country":   map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
			"geoip_asn":       map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
			"geoip_city_ipv4": map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
			"geoip_city_ipv6": map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
			"data_jokes":      map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
		},
		"additionalProperties": map[string]any{"type": "string", "enum": []string{"ok", "degraded", "error"}},
		"required":             []string{"database", "cache", "disk", "scheduler", "data_jokes"},
	}
}

func healthResponseSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"project":         obj(map[string]any{"name": map[string]any{"type": "string"}, "tagline": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}}),
			"status":          map[string]any{"type": "string", "enum": []string{"healthy", "degraded", "unhealthy", "restart_required", "maintenance", "shutting_down"}},
			"pending_restart": map[string]any{"type": "boolean"},
			"restart_reason":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
			"maintenance":     ref("HealthMaintenance"),
			"version":         map[string]any{"type": "string"},
			"go_version":      map[string]any{"type": "string"},
			"build":           obj(map[string]any{"commit": map[string]any{"type": "string"}, "date": map[string]any{"type": "string", "format": "date-time"}}),
			"uptime":          map[string]any{"type": "string"},
			"mode":            map[string]any{"type": "string", "enum": []string{"production", "development", "debug"}},
			"timestamp":       map[string]any{"type": "string", "format": "date-time"},
			"features":        obj(map[string]any{"tor": ref("HealthOverlay"), "i2p": ref("HealthI2P"), "geoip": map[string]any{"type": "boolean"}, "cache": obj(map[string]any{"fallback": map[string]any{"type": "boolean"}})}),
			"checks":          ref("HealthChecks"),
			"stats":           obj(map[string]any{"requests_total": map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "requests_24h": map[string]any{"type": "integer", "format": "int64", "minimum": 0}, "active_connections": map[string]any{"type": "integer", "minimum": 0}, "jokes_total": map[string]any{"type": "integer", "minimum": 0}}),
		},
		"required": []string{"project", "status", "version", "go_version", "build", "uptime", "mode", "timestamp", "features", "checks", "stats"},
	}
}

// Definitions describe the concrete JSON shapes shared by API operations.
var Definitions = map[string]any{
	"Joke":                     obj(map[string]any{"id": map[string]any{"type": "string", "format": "uuid"}, "type": map[string]any{"type": "string", "enum": []string{"single", "twopart"}}, "joke": map[string]any{"type": "string"}, "setup": map[string]any{"type": "string"}, "delivery": map[string]any{"type": "string"}, "categories": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}),
	"JokeEnvelope":             obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{true}}, "data": ref("Joke")}),
	"PaginationMeta":           obj(map[string]any{"total_in_database": map[string]any{"type": "integer"}, "total_matching": map[string]any{"type": "integer"}, "returned": map[string]any{"type": "integer"}, "query": map[string]any{"type": "string"}, "page": map[string]any{"type": "integer"}, "limit": map[string]any{"type": "integer"}, "limited_to_categories": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "excluded_categories": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}),
	"JokeListEnvelope":         obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{true}}, "data": obj(map[string]any{"jokes": map[string]any{"type": "array", "items": ref("Joke")}, "category": map[string]any{"type": "string"}, "meta": ref("PaginationMeta")})}),
	"CategoryCountsEnvelope":   successArray(obj(map[string]any{"category": map[string]any{"type": "string"}, "count": map[string]any{"type": "integer"}})),
	"CollectionCountsEnvelope": successResp("", obj(map[string]any{"total": map[string]any{"type": "integer"}, "categories": map[string]any{"type": "array", "items": obj(map[string]any{"name": map[string]any{"type": "string"}, "count": map[string]any{"type": "integer"}})}}))["schema"],
	"HomepageEnvelope": successResp("", obj(map[string]any{
		"title": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"},
		"badge":          map[string]any{"anyOf": []any{obj(map[string]any{"label": map[string]any{"type": "string"}, "status": map[string]any{"type": "string", "enum": []string{"ok", "info", "warning", "neutral"}}}), map[string]any{"type": "null"}}},
		"lead_component": map[string]any{"type": "string", "x-nullable": true},
		"actions":        map[string]any{"type": "array", "items": obj(map[string]any{"id": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "url": map[string]any{"type": "string"}, "primary": map[string]any{"type": "boolean"}})},
		"stats":          map[string]any{"type": "array", "items": obj(map[string]any{"id": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "value": map[string]any{"type": "string"}})},
		"sections":       map[string]any{"type": "array", "items": obj(map[string]any{"id": map[string]any{"type": "string"}, "title": map[string]any{"type": "string"}, "description": map[string]any{"type": "string"}, "items": map[string]any{"type": "array"}, "commands": map[string]any{"type": "array"}, "component": map[string]any{"type": "string"}})},
	}))["schema"],
	"TokenView": obj(map[string]any{
		"id": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"},
		"kind": map[string]any{"type": "string"}, "scope": map[string]any{"type": "string"},
		"token_masked": map[string]any{"type": "string"},
		"created_at":   map[string]any{"type": "string", "format": "date-time"},
		"last_used_at": map[string]any{"type": "string", "format": "date-time", "x-nullable": true},
		"expires_at":   map[string]any{"type": "string", "format": "date-time", "x-nullable": true},
		"status":       map[string]any{"type": "string"},
	}),
	"HealthOverlay":              obj(map[string]any{"enabled": map[string]any{"type": "boolean"}, "running": map[string]any{"type": "boolean"}, "state": map[string]any{"type": "string"}, "status": map[string]any{"type": "string"}, "hostname": map[string]any{"type": "string"}}),
	"HealthI2P":                  obj(map[string]any{"enabled": map[string]any{"type": "boolean"}, "running": map[string]any{"type": "boolean"}, "state": map[string]any{"type": "string"}, "status": map[string]any{"type": "string"}, "hostname": map[string]any{"type": "string"}, "provider": map[string]any{"type": "string"}}),
	"HealthChecks":               healthChecksSchema(),
	"HealthMaintenance":          obj(map[string]any{"reason": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}, "since": map[string]any{"type": "string", "format": "date-time"}, "self_healing": ref("SelfHealingInfo")}),
	"SelfHealingInfo":            obj(map[string]any{"enabled": map[string]any{"type": "boolean"}, "exhausted": map[string]any{"type": "boolean"}, "attempts": map[string]any{"type": "integer", "minimum": 0}, "last_attempt": map[string]any{"type": "string", "format": "date-time", "x-nullable": true}, "next_attempt": map[string]any{"type": "string", "format": "date-time", "x-nullable": true}}),
	"HealthResponse":             healthResponseSchema(),
	"ErrorEnvelope":              obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{false}}, "error": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}}),
	"APIRootEnvelope":            successResp("", obj(map[string]any{"message": map[string]any{"type": "string"}, "version": map[string]any{"type": "string"}, "stats": obj(map[string]any{"total_jokes": map[string]any{"type": "integer"}, "categories": map[string]any{"type": "integer"}}), "endpoints": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}}}))["schema"],
	"TokenSecretEnvelope":        successResp("", obj(map[string]any{"token": map[string]any{"type": "string"}}))["schema"],
	"TokenUpdatedEnvelope":       successResp("", obj(map[string]any{"updated": map[string]any{"type": "boolean"}}))["schema"],
	"TokenRevokedEnvelope":       successResp("", obj(map[string]any{"revoked": map[string]any{"type": "boolean"}}))["schema"],
	"OwnerRevokedEnvelope":       successResp("", obj(map[string]any{"tokens": map[string]any{"type": "integer"}, "resources": map[string]any{"type": "integer"}}))["schema"],
	"TokenAuthEnvelope":          successResp("", obj(map[string]any{"kind": map[string]any{"type": "string"}, "owner_id": map[string]any{"type": "string"}}))["schema"],
	"ContactField":               obj(map[string]any{"name": map[string]any{"type": "string"}, "label": map[string]any{"type": "string"}, "type": map[string]any{"type": "string"}, "required": map[string]any{"type": "boolean"}, "default": map[string]any{"type": "string"}, "max_length": map[string]any{"type": "integer"}, "options": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "required_when": map[string]any{"type": "object"}}),
	"ContactCaptcha":             obj(map[string]any{"provider": map[string]any{"type": "string"}, "captcha_id": map[string]any{"type": "string"}, "question": map[string]any{"type": "string"}}),
	"ContactDefinition":          obj(map[string]any{"fields": map[string]any{"type": "array", "items": ref("ContactField")}, "captcha": ref("ContactCaptcha"), "form_token": map[string]any{"type": "string"}, "types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "security_url": map[string]any{"type": "string"}, "abuse_email": map[string]any{"type": "string"}}),
	"ContactRequest":             map[string]any{"type": "object", "properties": map[string]any{"type": map[string]any{"type": "string", "enum": []string{"abuse", "dmca", "privacy", "security"}}, "email": map[string]any{"type": "string", "format": "email"}, "name": map[string]any{"type": "string"}, "security_id": map[string]any{"type": "string"}, "captcha_id": map[string]any{"type": "string"}, "captcha_answer": map[string]any{"type": "string"}, "form_token": map[string]any{"type": "string"}, "review_token": map[string]any{"type": "string"}, "confirmed": map[string]any{"type": "boolean"}, "website": map[string]any{"type": "string"}, "subject": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}}, "additionalProperties": map[string]any{"type": "string"}},
	"ContactSuccessEnvelope":     successResp("", obj(map[string]any{"message": map[string]any{"type": "string"}, "tracking_id": map[string]any{"type": "string"}}))["schema"],
	"ContactErrorEnvelope":       obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{false}}, "error": map[string]any{"type": "string"}, "message": map[string]any{"type": "string"}, "field": map[string]any{"type": "string"}, "captcha": ref("ContactCaptcha"), "form_token": map[string]any{"type": "string"}}),
	"PreferenceMutationEnvelope": successResp("", obj(map[string]any{"theme": map[string]any{"type": "string", "enum": []string{"dark", "light", "auto"}}, "lang": map[string]any{"type": "string"}, "prefs": obj(map[string]any{}), "applied": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "ignored": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "consent_required": map[string]any{"type": "boolean"}}))["schema"],
	"GraphQLResponse":            obj(map[string]any{"data": map[string]any{"type": "object"}, "errors": map[string]any{"type": "array", "items": obj(map[string]any{"message": map[string]any{"type": "string"}, "locations": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, "path": map[string]any{"type": "array"}, "extensions": obj(map[string]any{"code": map[string]any{"type": "string"}})})}}),
	"JSONRPCResponse":            obj(map[string]any{"jsonrpc": map[string]any{"type": "string", "enum": []string{"2.0"}}, "id": map[string]any{}, "result": map[string]any{"type": "object"}, "error": obj(map[string]any{"code": map[string]any{"type": "integer"}, "message": map[string]any{"type": "string"}, "data": map[string]any{}})}),
	"ServerAbout":                obj(map[string]any{"title": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "format": map[string]any{"type": "string"}}),
	"ServerHelp":                 obj(map[string]any{"title": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "format": map[string]any{"type": "string"}, "pages": map[string]any{"type": "array", "items": obj(map[string]any{"title": map[string]any{"type": "string"}, "path": map[string]any{"type": "string"}})}}),
	"ServerPrivacy":              obj(map[string]any{"summary": map[string]any{"type": "object"}, "cookies": map[string]any{"type": "object"}, "data": map[string]any{"type": "object"}, "tracking": map[string]any{"type": "object"}, "retention": map[string]any{"type": "object"}, "third_party": map[string]any{"type": "object"}, "ccpa": map[string]any{"type": "object"}, "content": map[string]any{"type": "object"}}),
	"ServerTerms":                obj(map[string]any{"acceptance": map[string]any{"type": "string"}, "acceptable_use": map[string]any{"type": "string"}, "liability": map[string]any{"type": "string"}, "governing_law": map[string]any{"type": "string"}}),
	"ServerDPO":                  obj(map[string]any{"name": map[string]any{"type": "string"}, "email": map[string]any{"type": "string", "format": "email"}, "privacy_url": map[string]any{"type": "string", "format": "uri"}}),
	"ServerMCPHelp":              obj(map[string]any{"enabled": map[string]any{"type": "boolean"}, "url": map[string]any{"type": "string", "format": "uri"}, "aliases": map[string]any{"type": "array", "items": map[string]any{"type": "string", "format": "uri"}}, "auth": map[string]any{"type": "object"}, "tools": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}, "project": map[string]any{"type": "string"}}),
	"ServerSecurity":             obj(map[string]any{"policy_url": map[string]any{"type": "string", "format": "uri"}, "reporting_url": map[string]any{"type": "string", "format": "uri"}, "security_txt_url": map[string]any{"type": "string", "format": "uri"}, "security_report_url": map[string]any{"type": "string", "format": "uri"}, "abuse_url": map[string]any{"type": "string", "format": "uri"}, "dmca_url": map[string]any{"type": "string", "format": "uri"}, "privacy_url": map[string]any{"type": "string", "format": "uri"}, "thanks_url": map[string]any{"type": "string", "format": "uri"}}),
	"ServerSecurityPolicy":       obj(map[string]any{"policy": map[string]any{"type": "string"}}),
	"ServerSecurityThanks":       obj(map[string]any{"entries": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}}),
	"GenericDataEnvelope":        obj(map[string]any{"ok": map[string]any{"type": "boolean", "enum": []bool{true}}, "data": map[string]any{"type": "object", "additionalProperties": true}}),
	"OpenAPIDocument":            obj(map[string]any{"swagger": map[string]any{"type": "string"}, "info": map[string]any{"type": "object", "additionalProperties": true}, "host": map[string]any{"type": "string"}, "basePath": map[string]any{"type": "string"}, "schemes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "consumes": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "produces": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}, "paths": map[string]any{"type": "object", "additionalProperties": true}, "definitions": map[string]any{"type": "object", "additionalProperties": true}, "securityDefinitions": map[string]any{"type": "object", "additionalProperties": true}}),
	"AutodiscoverEnvelope":       successResp("", obj(map[string]any{"name": map[string]any{"type": "string"}, "version": map[string]any{"type": "string"}, "api": obj(map[string]any{"current_version": map[string]any{"type": "string"}}), "urls": map[string]any{"type": "array", "items": map[string]any{"type": "string", "format": "uri"}}, "onion": map[string]any{"type": "string"}, "i2p": map[string]any{"type": "string"}, "cli_versions": map[string]any{"type": "object"}, "cli_min_version": map[string]any{"type": "string"}}))["schema"],
}

func successArray(item map[string]any) map[string]any {
	return successResp("", map[string]any{"type": "array", "items": item})["schema"].(map[string]any)
}

// Annotations are the generator input for the current HTTP API contract.
var Annotations = []Operation{
	{Method: "get", Path: "/api/{api_version}", Summary: "Get API service information", Responses: map[string]any{"200": schemaResp("API service information", ref("APIRootEnvelope"))}},
	{Method: "get", Path: "/homepage", Summary: "Get localized homepage content", Responses: map[string]any{"200": schemaResp("Homepage content", ref("HomepageEnvelope"))}},
	{Method: "get", Path: "/server/healthz", Summary: "Check service health", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": schemaResp("Health status", ref("HealthResponse")), "503": schemaResp("Service is unhealthy", ref("HealthResponse"))}},
	{Method: "get", Path: "/server/healthz.txt", Summary: "Check service health as plain text", Produces: []string{"text/plain"}, Responses: map[string]any{"200": schemaResp("Dot-notation health status", map[string]any{"type": "string"}), "503": schemaResp("Service is unhealthy", map[string]any{"type": "string"})}},
	{Method: "get", Path: "/server/preferences/tokens", Summary: "List owner tokens", Security: true, Responses: map[string]any{"200": successResp("Masked token records", obj(map[string]any{"primary": ref("TokenView"), "linked": map[string]any{"type": "array", "items": ref("TokenView")}, "max_linked": map[string]any{"type": "integer"}})), "403": resp("Primary token required")}},
	{Method: "post", Path: "/server/preferences/tokens/primary", Summary: "Issue primary owner token", Responses: map[string]any{"201": successResp("Primary token issued", obj(map[string]any{"owner_token": map[string]any{"type": "string"}, "token": ref("TokenView")})), "409": resp("A valid token is already presented")}},
	{Method: "post", Path: "/server/preferences/tokens/primary/reveal", Summary: "Reveal the primary owner token", Security: true, Responses: map[string]any{"200": schemaResp("Primary token secret; not cacheable", ref("TokenSecretEnvelope")), "403": resp("Primary token required"), "404": resp("Token not found")}},
	{Method: "post", Path: "/server/preferences/tokens/primary/rotate", Summary: "Rotate the primary owner token in place", Security: true, Responses: map[string]any{"200": schemaResp("New primary token secret; not cacheable", ref("TokenSecretEnvelope")), "403": resp("Primary token required"), "404": resp("Token not found")}},
	{Method: "delete", Path: "/server/preferences/tokens/primary", Summary: "Revoke primary owner token", Security: true, Parameters: []any{bp(obj(map[string]any{"confirm": map[string]any{"type": "string"}}))}, Responses: map[string]any{"200": schemaResp("Primary token revoked", ref("OwnerRevokedEnvelope")), "400": resp("Confirmation did not match"), "403": resp("Primary token required")}},
	{Method: "post", Path: "/server/preferences/tokens", Summary: "Create linked owner token", Security: true, Parameters: []any{bp(obj(map[string]any{"name": map[string]any{"type": "string"}, "expires": map[string]any{"type": "string"}, "scope": map[string]any{"type": "string"}}))}, Responses: map[string]any{"201": successResp("Token secret and record", obj(map[string]any{"id": map[string]any{"type": "string"}, "name": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "scope": map[string]any{"type": "string"}, "token_masked": map[string]any{"type": "string"}, "created_at": map[string]any{"type": "string", "format": "date-time"}, "last_used_at": map[string]any{"type": "string", "format": "date-time", "x-nullable": true}, "expires_at": map[string]any{"type": "string", "format": "date-time", "x-nullable": true}, "status": map[string]any{"type": "string"}, "linked_token": map[string]any{"type": "string"}})), "400": resp("Invalid token request"), "403": resp("Primary token required")}},
	{Method: "post", Path: "/server/preferences/tokens/{token_id}/reveal", Summary: "Reveal linked token", Security: true, Parameters: []any{pp("token_id", "string")}, Responses: map[string]any{"200": schemaResp("Token secret; not cacheable", ref("TokenSecretEnvelope")), "403": resp("Primary token required"), "404": resp("Token not found")}},
	{Method: "post", Path: "/server/preferences/tokens/{token_id}/rotate", Summary: "Rotate linked token", Security: true, Parameters: []any{pp("token_id", "string")}, Responses: map[string]any{"200": schemaResp("New token secret; not cacheable", ref("TokenSecretEnvelope")), "403": resp("Primary token required"), "404": resp("Token not found")}},
	{Method: "patch", Path: "/server/preferences/tokens/{token_id}", Summary: "Update linked token", Security: true, Parameters: []any{pp("token_id", "string"), bp(obj(map[string]any{"name": map[string]any{"type": "string"}, "expires": map[string]any{"type": "string"}}))}, Responses: map[string]any{"200": schemaResp("Token updated", ref("TokenUpdatedEnvelope")), "400": resp("Invalid request"), "403": resp("Primary token required")}},
	{Method: "delete", Path: "/server/preferences/tokens/{token_id}", Summary: "Revoke linked token", Security: true, Parameters: []any{pp("token_id", "string")}, Responses: map[string]any{"200": schemaResp("Token revoked", ref("TokenRevokedEnvelope")), "403": resp("Primary token required"), "404": resp("Token not found")}},
	{Method: "get", Path: "/server/auth/check", Summary: "Validate owner token", Security: true, Responses: map[string]any{"200": schemaResp("Token kind and owner identity", ref("TokenAuthEnvelope")), "401": resp("Invalid token")}},
	{Method: "post", Path: "/server/contact", Summary: "Submit contact request", Consumes: []string{"application/json", "application/x-www-form-urlencoded"}, Parameters: []any{bp(ref("ContactRequest"))}, Responses: map[string]any{"200": schemaResp("Contact request accepted", ref("ContactSuccessEnvelope")), "400": schemaResp("Contact validation error", ref("ContactErrorEnvelope"))}},
	{Method: "post", Path: "/server/mcp", Summary: "Send MCP JSON-RPC request", Security: true, Consumes: []string{"application/json"}, Parameters: []any{bp(obj(map[string]any{"jsonrpc": map[string]any{"type": "string", "enum": []string{"2.0"}}, "id": map[string]any{}, "method": map[string]any{"type": "string"}, "params": map[string]any{"type": "object"}}))}, Responses: map[string]any{"200": schemaResp("JSON-RPC response", ref("JSONRPCResponse")), "400": schemaResp("Invalid request", ref("ErrorEnvelope")), "401": schemaResp("Invalid token", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/random", Summary: "Get random joke", Produces: []string{"application/json", "text/plain"}, Parameters: []any{qp("category", "string", false), qp("limitTo", "string", false), qp("exclude", "string", false), qp("firstName", "string", false), qp("lastName", "string", false)}, Responses: map[string]any{"200": schemaResp("Joke envelope", ref("JokeEnvelope")), "400": schemaResp("Invalid filters", ref("ErrorEnvelope")), "404": schemaResp("No matching joke", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/random/{count}", Summary: "Get random jokes", Produces: []string{"application/json", "text/plain"}, Parameters: []any{pp("count", "integer"), qp("category", "string", false), qp("limitTo", "string", false), qp("exclude", "string", false)}, Responses: map[string]any{"200": schemaResp("Joke list envelope", ref("JokeListEnvelope")), "400": schemaResp("Invalid count or filters", ref("ErrorEnvelope")), "404": schemaResp("No matching joke", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/search", Summary: "Search jokes", Produces: []string{"application/json", "text/plain"}, Parameters: []any{qp("q", "string", true), qp("category", "string", false), qp("page", "integer", false), qp("limit", "integer", false)}, Responses: map[string]any{"200": schemaResp("Paginated joke results", ref("JokeListEnvelope")), "400": schemaResp("Invalid query", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/categories", Summary: "List categories", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": schemaResp("Category names and counts", ref("CategoryCountsEnvelope"))}},
	{Method: "get", Path: "/jokes/categories/{category}", Summary: "Browse category jokes", Produces: []string{"application/json", "text/plain"}, Parameters: []any{pp("category", "string"), qp("page", "integer", false), qp("limit", "integer", false)}, Responses: map[string]any{"200": schemaResp("Paginated joke results", ref("JokeListEnvelope")), "400": schemaResp("Unknown category", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/count", Summary: "Get collection totals", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": schemaResp("Total and category counts", ref("CollectionCountsEnvelope"))}},
	{Method: "get", Path: "/jokes/all", Summary: "Browse jokes", Produces: []string{"application/json", "text/plain"}, Parameters: []any{qp("page", "integer", false), qp("limit", "integer", false), qp("q", "string", false), qp("category", "string", false), qp("limitTo", "string", false), qp("exclude", "string", false)}, Responses: map[string]any{"200": schemaResp("Paginated joke results", ref("JokeListEnvelope")), "400": schemaResp("Invalid query", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/jokes/{id}", Summary: "Get joke by opaque ID", Produces: []string{"application/json", "text/plain"}, Parameters: []any{pp("id", "string")}, Responses: map[string]any{"200": schemaResp("Joke envelope", ref("JokeEnvelope")), "404": schemaResp("Joke not found", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/server/swagger", Summary: "Get OpenAPI document", Produces: []string{"application/json"}, Responses: map[string]any{"200": schemaResp("Request-specific Swagger JSON", ref("OpenAPIDocument"))}},
	{Method: "post", Path: "/server/graphql", Summary: "Execute GraphQL query", Consumes: []string{"application/json", "application/x-www-form-urlencoded"}, Parameters: []any{bp(obj(map[string]any{"query": map[string]any{"type": "string"}, "operationName": map[string]any{"type": "string"}, "variables": map[string]any{"type": "object"}}))}, Responses: map[string]any{"200": schemaResp("GraphQL data or errors", ref("GraphQLResponse")), "400": schemaResp("Invalid GraphQL request", ref("GraphQLResponse"))}},
	{Method: "get", Path: "/server/graphql", Summary: "Execute a GraphQL query over GET", Produces: []string{"application/graphql-response+json"}, Parameters: []any{qp("query", "string", true), qp("variables", "string", false), qp("operationName", "string", false)}, Responses: map[string]any{"200": schemaResp("GraphQL data or errors", ref("GraphQLResponse")), "422": schemaResp("Missing required query parameter", ref("GraphQLResponse")), "400": schemaResp("Invalid GraphQL request", ref("GraphQLResponse"))}},
	{Method: "get", Path: "/server/preferences", Summary: "Read guest preferences", Responses: map[string]any{"200": successResp("Preference values", obj(map[string]any{"theme": map[string]any{"type": "string", "enum": []string{"dark", "light", "auto"}}, "lang": map[string]any{"type": "string"}, "prefs": obj(map[string]any{})}))}},
	{Method: "post", Path: "/server/preferences", Summary: "Save guest preferences", Parameters: []any{bp(obj(map[string]any{"theme": map[string]any{"type": "string"}, "lang": map[string]any{"type": "string"}}))}, Responses: map[string]any{"200": schemaResp("Applied or consent-gated preferences", ref("PreferenceMutationEnvelope")), "400": schemaResp("Invalid preference request", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/server/preferences/sync", Summary: "Export guest preferences", Produces: []string{"application/json", "text/plain", "text/html"}, Responses: map[string]any{"200": successResp("Preference state and sync code", obj(map[string]any{"theme": map[string]any{"type": "string"}, "lang": map[string]any{"type": "string"}, "prefs": obj(map[string]any{}), "url": map[string]any{"type": "string", "format": "uri"}, "code": map[string]any{"type": "string"}}))}},
	{Method: "get", Path: "/server/preferences/sync/import", Summary: "Import preferences by link", Produces: []string{"application/json", "text/html"}, Responses: map[string]any{"200": schemaResp("Imported or consent-gated preferences", ref("PreferenceMutationEnvelope")), "303": resp("Web redirect to import result")}},
	{Method: "get", Path: "/server/about", Summary: "Read service information", Responses: map[string]any{"200": successResp("Service information", ref("ServerAbout"))}},
	{Method: "get", Path: "/server/help", Summary: "Read service help", Responses: map[string]any{"200": successResp("Help pages", ref("ServerHelp"))}},
	{Method: "get", Path: "/server/contact", Summary: "Read contact information", Responses: map[string]any{"200": successResp("Contact form definition", ref("ContactDefinition")), "404": resp("Contact page disabled")}},
	{Method: "get", Path: "/server/help/mcp", Summary: "Read MCP help", Responses: map[string]any{"200": successResp("MCP connection details", ref("ServerMCPHelp"))}},
	{Method: "get", Path: "/server/privacy", Summary: "Read privacy policy", Responses: map[string]any{"200": successResp("Privacy data and deployment policy", ref("ServerPrivacy"))}},
	{Method: "get", Path: "/server/terms", Summary: "Read terms of service", Responses: map[string]any{"200": successResp("Terms of service", ref("ServerTerms"))}},
	{Method: "get", Path: "/server/dpo", Summary: "Read DPO contact information", Responses: map[string]any{"200": successResp("Data protection officer contact", ref("ServerDPO"))}},
	{Method: "get", Path: "/server/security", Summary: "Read security information", Responses: map[string]any{"200": successResp("Security reporting links", ref("ServerSecurity"))}},
	{Method: "get", Path: "/server/security/policy", Summary: "Read disclosure policy", Responses: map[string]any{"200": successResp("Responsible disclosure policy", ref("ServerSecurityPolicy"))}},
	{Method: "get", Path: "/server/security/thanks", Summary: "Read security acknowledgments", Responses: map[string]any{"200": successResp("Security acknowledgments", ref("ServerSecurityThanks"))}},
	{Method: "post", Path: "/server/reports/{name}", Summary: "Ingest browser reports", Parameters: []any{map[string]any{"name": "name", "in": "path", "required": true, "type": "string", "enum": []string{"csp", "nel", "default"}}}, Consumes: []string{"application/reports+json", "application/csp-report"}, Responses: map[string]any{"204": resp("Report accepted or discarded"), "404": resp("Unknown report group"), "415": resp("Unsupported media type"), "429": resp("Report rate limit exceeded")}},
	{Method: "get", Path: "/api/healthz", Summary: "Check service health", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": schemaResp("Health status", ref("HealthResponse")), "503": schemaResp("Service is unhealthy", ref("HealthResponse"))}},
	{Method: "get", Path: "/api/healthz.txt", Summary: "Check health as plain text", Produces: []string{"text/plain"}, Responses: map[string]any{"200": schemaResp("Dot-notation health status", map[string]any{"type": "string"}), "503": schemaResp("Service is unhealthy", map[string]any{"type": "string"})}},
	{Method: "get", Path: "/api/swagger", Summary: "Get OpenAPI document", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": schemaResp("Request-specific Swagger JSON", ref("OpenAPIDocument"))}},
	{Method: "post", Path: "/api/graphql", Summary: "Execute GraphQL query", Consumes: []string{"application/json", "application/x-www-form-urlencoded"}, Parameters: []any{bp(obj(map[string]any{"query": map[string]any{"type": "string"}, "operationName": map[string]any{"type": "string"}, "variables": map[string]any{"type": "object"}}))}, Responses: map[string]any{"200": schemaResp("GraphQL data or errors", ref("GraphQLResponse")), "400": schemaResp("Invalid GraphQL request", ref("GraphQLResponse"))}},
	{Method: "get", Path: "/api/graphql", Summary: "Execute a GraphQL query over GET", Produces: []string{"application/graphql-response+json"}, Parameters: []any{qp("query", "string", true), qp("variables", "string", false), qp("operationName", "string", false)}, Responses: map[string]any{"200": schemaResp("GraphQL data or errors", ref("GraphQLResponse")), "422": schemaResp("Missing required query parameter", ref("GraphQLResponse")), "400": schemaResp("Invalid GraphQL request", ref("GraphQLResponse"))}},
	{Method: "post", Path: "/api/mcp", Summary: "Send MCP JSON-RPC request", Security: true, Consumes: []string{"application/json"}, Parameters: []any{bp(obj(map[string]any{"jsonrpc": map[string]any{"type": "string"}, "id": map[string]any{}, "method": map[string]any{"type": "string"}, "params": map[string]any{"type": "object"}}))}, Responses: map[string]any{"200": schemaResp("JSON-RPC response", ref("JSONRPCResponse")), "400": schemaResp("Invalid request", ref("ErrorEnvelope")), "401": schemaResp("Invalid token", ref("ErrorEnvelope"))}},
	{Method: "post", Path: "/mcp", Summary: "Send MCP JSON-RPC request", Security: true, Consumes: []string{"application/json"}, Parameters: []any{bp(obj(map[string]any{"jsonrpc": map[string]any{"type": "string"}, "id": map[string]any{}, "method": map[string]any{"type": "string"}, "params": map[string]any{"type": "object"}}))}, Responses: map[string]any{"200": schemaResp("JSON-RPC response", ref("JSONRPCResponse")), "400": schemaResp("Invalid request", ref("ErrorEnvelope")), "401": schemaResp("Invalid token", ref("ErrorEnvelope"))}},
	{Method: "get", Path: "/api/{api_version}/cli/binaries/{filename}", Summary: "Download a verified client binary", Binary: "application/octet-stream", Produces: []string{"application/octet-stream"}, Responses: map[string]any{"200": map[string]any{"description": "Verified client binary", "schema": map[string]any{"type": "file"}}}},
	{Method: "get", Path: "/api/autodiscover", Summary: "Discover API routes and client binaries", Responses: map[string]any{"200": schemaResp("API discovery metadata", ref("AutodiscoverEnvelope"))}},
}

func init() {
	for path, summary := range map[string]string{
		"/jokes/random.txt":     "Get random joke as text",
		"/jokes/search.txt":     "Search jokes as text",
		"/jokes/categories.txt": "List categories as text",
		"/jokes/count.txt":      "Get collection totals as text",
		"/jokes/all.txt":        "Browse jokes as text",
		"/api/swagger.txt":      "Get OpenAPI document as text",
	} {
		Annotations = append(Annotations, Operation{Method: "get", Path: path, Summary: summary, Produces: []string{"text/plain"}, Responses: map[string]any{"200": map[string]any{"description": "Plain text response", "schema": map[string]any{"type": "string"}}}})
	}
	for _, path := range []string{"/server/metrics", "/server/metrics/{service}", "/api/metrics", "/api/metrics/{service}"} {
		Annotations = append(Annotations, Operation{Method: "get", Path: path, Summary: "Read authenticated metrics", Security: true, MountedWhen: "server.metrics.enabled", Responses: map[string]any{"200": resp("Prometheus metrics, Grafana dashboard JSON, or Loki streams"), "401": resp("Metrics bearer token required")}})
	}
	for _, path := range []string{"/metrics", "/metrics/{service}"} {
		Annotations = append(Annotations, Operation{Method: "get", Path: path, Alias: true, Summary: "Read authenticated root metrics alias", Security: true, MountedWhen: "server.metrics.enabled && server.metrics.root.enabled", Responses: map[string]any{"200": resp("Metrics service response"), "401": resp("Metrics bearer token required")}})
	}
	for _, path := range []string{"/server/metrics", "/server/metrics/{service}"} {
		Annotations = append(Annotations, Operation{Method: "get", Path: path, Alias: true, Summary: "Read authenticated metrics", Security: true, MountedWhen: "server.metrics.enabled", Responses: map[string]any{"200": resp("Metrics service response"), "401": resp("Metrics bearer token required")}})
	}
	Annotations = append(Annotations, Operation{Method: "get", Path: "/healthz", Alias: true, Summary: "Check service health through root alias", MountedWhen: "server.healthz.root.enabled", Produces: []string{"application/json", "text/plain"}, Responses: map[string]any{"200": resp("Health status"), "503": resp("Service is unhealthy")}})
	registry := apiregistry.Default()
	registry.SetDefinitions(Definitions)
	for index := range Annotations {
		route := Annotations[index]
		route.Path = contractPath(route.Path, route.Alias)
		if route.OperationID == "" {
			route.OperationID = operationID(route.Method, route.Path, route.Alias)
		}
		route.Auth = contractAuth(route.Path)
		route.CacheSafe = cacheSafeRoute(route)
		route.UsesDatabase = strings.EqualFold(route.Method, "GET") && route.Path == "/api/{api_version}/server/security/thanks"
		route.Listed = route.Auth != "service" && !strings.Contains(route.Path, "/metrics") && route.Path != "/healthz"
		route.Internal = strings.Contains(route.Path, "/metrics")
		route.Primary = contractPrimary(route.Path)
		route.Message = defaultMessage(route)
		route.Request = requestSchema(route.Parameters)
		route.Response = responseSchema(route.Responses["200"])
		route.Parameters = nonBodyParameters(route.Parameters)
		Annotations[index] = route
		if err := registry.Add(route); err != nil {
			panic(err)
		}
	}
}

func cacheSafeRoute(route Operation) bool {
	if !strings.EqualFold(route.Method, "GET") || route.Auth != "none" || route.Security || route.Internal {
		return false
	}
	path := route.Path
	if strings.HasSuffix(path, "/server/healthz") || strings.HasSuffix(path, "/server/healthz.txt") ||
		strings.HasSuffix(path, "/server/contact") || strings.HasSuffix(path, "/server/security") ||
		strings.HasSuffix(path, "/server/preferences/sync/import") || path == "/api/{api_version}/graphql" {
		return false
	}
	return true
}

func contractPath(path string, alias bool) string {
	if alias {
		return path
	}
	defaultPrefix := "/api/" + server.DefaultAPIVersion
	if path == defaultPrefix {
		return "/api/{api_version}"
	}
	if strings.HasPrefix(path, defaultPrefix+"/") {
		return "/api/{api_version}" + strings.TrimPrefix(path, defaultPrefix)
	}
	if strings.HasPrefix(path, "/api/") || path == "/mcp" {
		return path
	}
	return "/api/{api_version}" + path
}

func operationID(method, path string, alias bool) string {
	path = strings.TrimPrefix(path, "/api/{api_version}")
	path = strings.NewReplacer("{", "", "}", "").Replace(path)
	parts := []string{strings.ToLower(method)}
	for _, part := range strings.FieldsFunc(strings.Trim(path, "/{}:."), func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == '.'
	}) {
		if part == "api_version" {
			part = "apiVersion"
		}
		if part == "txt" {
			part = "text"
		}
		if part == "" {
			continue
		}
		part = strings.ToUpper(part[:1]) + part[1:]
		parts = append(parts, part)
	}
	if alias {
		parts = append(parts, "Alias")
	}
	return strings.Join(parts, "")
}

func contractAuth(path string) string {
	switch {
	case strings.Contains(path, "/metrics"):
		return "service"
	case path == "/mcp" || path == "/api/mcp" || strings.HasSuffix(path, "/server/mcp"):
		return "token"
	case strings.Contains(path, "/server/preferences/tokens") || strings.HasSuffix(path, "/server/auth/check"):
		return "owner"
	default:
		return "none"
	}
}

func contractPrimary(path string) string {
	if strings.Contains(path, "/jokes/random/{count}") || strings.HasSuffix(path, "/jokes/random/{count}") {
		return ""
	}
	if strings.HasSuffix(path, "/jokes/random") || strings.HasSuffix(path, "/jokes/random.txt") || strings.HasSuffix(path, "/jokes/{id}") {
		return "joke"
	}
	return ""
}

func defaultMessage(route Operation) string {
	switch strings.ToUpper(route.Method) {
	case "GET":
		return "Retrieved successfully"
	case "POST":
		if _, creates := route.Responses["201"]; creates {
			return "Created successfully"
		}
		return "OK"
	case "PUT", "PATCH":
		return "Updated successfully"
	case "DELETE":
		return "Deleted successfully"
	default:
		return "OK"
	}
}

func requestSchema(parameters []any) any {
	for _, parameter := range parameters {
		value, ok := parameter.(map[string]any)
		if !ok || value["in"] != "body" {
			continue
		}
		return value["schema"]
	}
	return nil
}

func responseSchema(value any) any {
	response, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	return response["schema"]
}

func nonBodyParameters(parameters []any) []any {
	filtered := make([]any, 0, len(parameters))
	for _, parameter := range parameters {
		value, ok := parameter.(map[string]any)
		if ok && value["in"] == "body" {
			continue
		}
		filtered = append(filtered, parameter)
	}
	return filtered
}
