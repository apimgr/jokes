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
	if !ok {
		t.Fatal("HealthChecks definition is not an object")
	}
	checkProperties, ok := checks["properties"].(map[string]any)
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
