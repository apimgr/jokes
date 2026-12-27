package swagger

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/server"
)

func TestEmbeddedSpecMatchesCurrentAnnotations(t *testing.T) {
	want := append(GenerateJSON(), '\n')
	if !bytes.Equal(SwaggerJSON, want) {
		t.Fatal("embedded OpenAPI document is stale; run go generate ./src/swagger")
	}
}

func TestGeneratedSpecUsesConfiguredAPIVersion(t *testing.T) {
	server.SetDiscoveryConfig("jokes", "", "v9", 120, "", "", "", time.Time{})
	t.Cleanup(func() { server.SetDiscoveryConfig("jokes", "", server.DefaultAPIVersion, 120, "", "", "", time.Time{}) })
	document := string(GenerateJSON())
	for _, path := range []string{`"/api/v9/jokes/random"`, `"/api/v9/server/healthz"`} {
		if !strings.Contains(document, path) {
			t.Errorf("generated OpenAPI document omitted configured path %s", path)
		}
	}
	if strings.Contains(document, `"/api/v9/server/metrics"`) {
		t.Error("generated OpenAPI document exposed an internal metrics route")
	}
	if strings.Contains(document, `"/api/v1/jokes/random"`) {
		t.Error("generated OpenAPI document retained the default API version")
	}
}

func TestOperationIDsAreUniqueCamelCaseIdentifiers(t *testing.T) {
	seen := make(map[string]struct{}, len(Annotations))
	for _, route := range Annotations {
		id := route.OperationID
		if id == "" || id[0] < 'a' || id[0] > 'z' {
			t.Errorf("operation ID %q must begin with a lowercase letter", id)
		}
		for _, character := range id {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') {
				t.Errorf("operation ID %q contains a non-alphanumeric character", id)
				break
			}
		}
		if _, exists := seen[id]; exists {
			t.Errorf("duplicate operation ID %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestTextJokeOperationsExposeTheirJSONQueryParameters(t *testing.T) {
	want := map[string]map[string]bool{
		"/jokes/random.txt":     {"category": false, "limitTo": false, "exclude": false, "firstName": false, "lastName": false},
		"/jokes/search.txt":     {"q": true, "category": false, "page": false, "limit": false},
		"/jokes/categories.txt": {},
		"/jokes/count.txt":      {},
		"/jokes/all.txt":        {"page": false, "limit": false, "q": false, "category": false, "limitTo": false, "exclude": false, "firstName": false, "lastName": false},
	}
	for path, expected := range want {
		var parameters []any
		found := false
		for _, operation := range Annotations {
			if operation.Method == "get" && strings.HasSuffix(operation.Path, path) {
				parameters = operation.Parameters
				found = true
				break
			}
		}
		if !found {
			t.Errorf("GET %s is missing from the OpenAPI annotations", path)
			continue
		}
		if len(parameters) != len(expected) {
			t.Errorf("GET %s has %d query parameters, want %d", path, len(parameters), len(expected))
			continue
		}
		for _, rawParameter := range parameters {
			parameter, ok := rawParameter.(map[string]any)
			if !ok {
				t.Errorf("GET %s has non-object query parameter %#v", path, rawParameter)
				continue
			}
			name, _ := parameter["name"].(string)
			required, _ := parameter["required"].(bool)
			if parameter["in"] != "query" || expected[name] != required {
				t.Errorf("GET %s query parameter %#v does not match its JSON operation", path, parameter)
			}
			if _, exists := expected[name]; !exists {
				t.Errorf("GET %s has undocumented query parameter %q", path, name)
			}
		}
	}
}

func TestJokeOperationsExposeNameReplacementQueryParameters(t *testing.T) {
	for _, path := range []string{"/jokes/random/{count}", "/jokes/{id}"} {
		var parameters []any
		for _, operation := range Annotations {
			if operation.Method == "get" && strings.HasSuffix(operation.Path, path) {
				parameters = operation.Parameters
				break
			}
		}
		for _, name := range []string{"firstName", "lastName"} {
			found := false
			for _, rawParameter := range parameters {
				parameter, ok := rawParameter.(map[string]any)
				if !ok || parameter["name"] != name {
					continue
				}
				found = parameter["in"] == "query" && parameter["type"] == "string" && parameter["required"] == false
				break
			}
			if !found {
				t.Errorf("GET %s omits optional string query parameter %q", path, name)
			}
		}
	}
}

func TestRandomCountResponseDocumentsJokeArray(t *testing.T) {
	for _, operation := range Annotations {
		if operation.Method != "get" || operation.Path != "/api/{api_version}/jokes/random/{count}" {
			continue
		}
		responses, ok := operation.Responses["200"].(map[string]any)
		if !ok {
			t.Fatal("random-count success response is not documented")
		}
		schema, ok := responses["schema"].(map[string]any)
		if !ok {
			t.Fatal("random-count response schema is missing")
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatal("random-count response does not use the canonical envelope")
		}
		data, ok := properties["data"].(map[string]any)
		if !ok || data["type"] != "array" {
			t.Fatalf("random-count data schema = %#v, want an array", properties["data"])
		}
		items, ok := data["items"].(map[string]any)
		if !ok || items["$ref"] != "#/definitions/Joke" {
			t.Fatalf("random-count array items = %#v, want Joke", data["items"])
		}
		return
	}
	t.Fatal("random-count GET operation is missing")
}

func TestHealthSchemaDocumentsRuntimeChecksAndMaintenance(t *testing.T) {
	health, ok := Definitions["HealthResponse"].(map[string]any)
	if !ok {
		t.Fatal("HealthResponse definition is not an object")
	}
	properties, ok := health["properties"].(map[string]any)
	if !ok {
		t.Fatal("HealthResponse properties are missing")
	}
	if _, ok := properties["maintenance"]; !ok {
		t.Fatal("HealthResponse schema omits maintenance state")
	}
	checks, ok := Definitions["HealthChecks"].(map[string]any)
	checkProperties, propertiesOK := checks["properties"].(map[string]any)
	databaseCheck, checkOK := checkProperties["database"].(map[string]any)
	databaseStatuses, statusesOK := databaseCheck["enum"].([]string)
	if !ok || !propertiesOK || !checkOK || databaseCheck["type"] != "string" || !statusesOK || len(databaseStatuses) != 3 || databaseStatuses[0] != "ok" || databaseStatuses[1] != "degraded" || databaseStatuses[2] != "error" {
		t.Fatalf("HealthChecks.database schema = %#v, want [ok degraded error]", checkProperties["database"])
	}
	for _, name := range []string{"db_type", "db_locality"} {
		if _, ok := properties[name]; !ok {
			t.Errorf("HealthResponse schema omits %q", name)
		}
	}
	for name, want := range map[string][]string{
		"status":      {"healthy", "degraded", "unhealthy", "restart_required", "maintenance", "shutting_down"},
		"mode":        {"production", "development", "debug"},
		"db_type":     {"sqlite", "libsql", "postgres", "mysql", "mssql"},
		"db_locality": {"local", "remote"},
	} {
		property, ok := properties[name].(map[string]any)
		values, valuesOK := property["enum"].([]string)
		if !ok || property["type"] != "string" || !valuesOK || len(values) != len(want) {
			t.Errorf("HealthResponse %s schema = %#v, want string enum %v", name, properties[name], want)
			continue
		}
		for index := range want {
			if values[index] != want[index] {
				t.Errorf("HealthResponse %s enum = %v, want %v", name, values, want)
				break
			}
		}
	}
	reasons, ok := properties["degraded_reasons"].(map[string]any)
	if !ok || reasons["type"] != "array" {
		t.Fatalf("HealthResponse degraded_reasons schema = %#v, want optional array", properties["degraded_reasons"])
	}
	reasonItems, ok := reasons["items"].(map[string]any)
	reasonValues, valuesOK := reasonItems["enum"].([]string)
	wantReasons := []string{"server_token_invalid", "secrets_unreadable", "config_conflict", "config_migration_failed"}
	if !ok || !valuesOK || len(reasonValues) != len(wantReasons) {
		t.Fatalf("HealthResponse degraded reason enum = %#v, want %v", reasons["items"], wantReasons)
	}
	for index := range wantReasons {
		if reasonValues[index] != wantReasons[index] {
			t.Fatalf("HealthResponse degraded reason enum = %v, want %v", reasonValues, wantReasons)
		}
	}
	features, ok := properties["features"].(map[string]any)
	if !ok {
		t.Fatal("HealthResponse schema has no features object")
	}
	featureProperties, ok := features["properties"].(map[string]any)
	if !ok {
		t.Fatal("HealthResponse feature properties are missing")
	}
	geoip, ok := featureProperties["geoip"].(map[string]any)
	geoipValues, valuesOK := geoip["enum"].([]string)
	if !ok || geoip["type"] != "string" || !valuesOK || len(geoipValues) != 1 || geoipValues[0] != "active" {
		t.Fatalf("HealthResponse features.geoip schema = %#v, want string enum [active]", featureProperties["geoip"])
	}
	databaseFeature, ok := featureProperties["database"].(map[string]any)
	databaseProperties, propertiesOK := databaseFeature["properties"].(map[string]any)
	fallback, fallbackOK := databaseProperties["fallback"].(map[string]any)
	if !ok || !propertiesOK || !fallbackOK || fallback["type"] != "boolean" {
		t.Fatalf("HealthResponse features.database schema = %#v, want fallback boolean", featureProperties["database"])
	}
	featureRequired, ok := features["required"].([]string)
	if !ok {
		t.Fatalf("HealthResponse features required fields = %#v", features["required"])
	}
	for _, name := range featureRequired {
		if name == "database" {
			t.Fatalf("HealthResponse features requires database even for local primaries: %#v", featureRequired)
		}
	}
	required, ok := health["required"].([]string)
	dbTypeRequired, dbLocalityRequired := false, false
	if ok {
		for _, name := range required {
			dbTypeRequired = dbTypeRequired || name == "db_type"
			dbLocalityRequired = dbLocalityRequired || name == "db_locality"
		}
	}
	if !ok || !dbTypeRequired || !dbLocalityRequired {
		t.Fatalf("HealthResponse required fields = %#v, want db_type and db_locality", health["required"])
	}
	stats, ok := properties["stats"].(map[string]any)
	statProperties, propertiesOK := stats["properties"].(map[string]any)
	if !ok || !propertiesOK {
		t.Fatalf("HealthResponse stats schema = %#v, want an object", properties["stats"])
	}
	for _, name := range []string{"requests_total", "requests_24h", "active_connections", "jokes_total"} {
		stat, ok := statProperties[name].(map[string]any)
		if !ok || stat["type"] != "integer" || stat["format"] != "int64" {
			t.Errorf("HealthResponse stats.%s schema = %#v, want an int64 integer matching GraphQL HealthStatEntry.value", name, statProperties[name])
		}
	}
	checks, ok = Definitions["HealthChecks"].(map[string]any)
	if !ok {
		t.Fatal("HealthChecks definition is not an object")
	}
	checkProperties, ok = checks["properties"].(map[string]any)
	if !ok {
		t.Fatal("HealthChecks properties are missing")
	}
	for _, name := range []string{"database", "cache", "disk", "scheduler", "geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6", "data_jokes"} {
		if _, ok := checkProperties[name]; !ok {
			t.Errorf("HealthChecks schema omits %q", name)
		}
	}
	additional, ok := checks["additionalProperties"].(map[string]any)
	if !ok {
		t.Fatal("HealthChecks schema does not allow registered dynamic checks")
	}
	wantStatuses := []string{"ok", "degraded", "error"}
	gotStatuses, ok := additional["enum"].([]string)
	if !ok || strings.Join(gotStatuses, ",") != strings.Join(wantStatuses, ",") {
		t.Errorf("dynamic health check statuses = %v, want %v", additional["enum"], wantStatuses)
	}
}
