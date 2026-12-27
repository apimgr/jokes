package graphql

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	projectserver "github.com/apimgr/jokes/src/server"
	models "github.com/apimgr/jokes/src/server/model"
	"github.com/apimgr/jokes/src/swagger"
)

func TestExecutableSchemaParses(t *testing.T) {
	if _, err := ParseSchema(); err != nil {
		t.Fatalf("ParseSchema() error = %v", err)
	}
}

func TestSchemaSnapshotMatchesCodeFirstSource(t *testing.T) {
	if strings.TrimSpace(schemaSnapshot) != strings.TrimSpace(Schema) {
		t.Fatal("schema.graphql does not match the code-first Schema source")
	}
}

func TestHealthCheckStatusMatchesOpenAPIValues(t *testing.T) {
	if !strings.Contains(Schema, "enum HealthCheckStatus { ok degraded error }") {
		t.Fatal("GraphQL health check status does not match the OpenAPI status enum")
	}
	if !strings.Contains(Schema, "type HealthCheckEntry { name: String! status: HealthCheckStatus! message: String! }") {
		t.Fatal("GraphQL health check status is not typed with HealthCheckStatus")
	}
}

func TestHealthGraphQLFieldsMatchDatabaseAndGeoIPContract(t *testing.T) {
	if !strings.Contains(Schema, "type HealthFeatures { tor: HealthOverlay! i2p: HealthI2P! geoip: String! cache: HealthCache! database: HealthDatabase }") {
		t.Fatal("GraphQL health GeoIP field is not the required active string")
	}
	if !strings.Contains(Schema, "type HealthDatabase { fallback: Boolean! }") {
		t.Fatal("GraphQL health database fallback type is missing")
	}
	if !strings.Contains(Schema, "dbType: HealthDatabaseType! dbLocality: HealthDatabaseLocality!") {
		t.Fatal("GraphQL health schema omits required database identity fields")
	}
	data := &HealthData{payload: projectserver.HealthResponse{DBType: "sqlite", DBLocality: "local", Features: projectserver.HealthFeatures{GeoIP: "active"}}}
	if data.DbType() != "sqlite" || data.DbLocality() != "local" {
		t.Fatalf("GraphQL health database fields = %q/%q", data.DbType(), data.DbLocality())
	}
	if data.Features().Geoip() != "active" {
		t.Fatalf("GraphQL health GeoIP = %q, want active", data.Features().Geoip())
	}
	remote := &HealthData{payload: projectserver.HealthResponse{DBLocality: "remote", Features: projectserver.HealthFeatures{Database: &projectserver.HealthDatabase{Fallback: true}}}}
	if remote.Features().Database() == nil || !remote.Features().Database().Fallback() {
		t.Fatal("GraphQL remote database fallback is missing")
	}
	local := &HealthData{payload: projectserver.HealthResponse{DBLocality: "local"}}
	if local.Features().Database() != nil {
		t.Fatal("GraphQL local database unexpectedly exposes a fallback")
	}
}

func TestHealthGraphQLEnumsMatchOpenAPIHealthValues(t *testing.T) {
	for _, declaration := range []string{
		"enum HealthStatus { healthy degraded unhealthy restart_required maintenance shutting_down }",
		"enum HealthMode { production development debug }",
		"enum HealthDatabaseType { sqlite libsql postgres mysql mssql }",
		"enum HealthDatabaseLocality { local remote }",
		"enum HealthDegradedReason { server_token_invalid secrets_unreadable config_conflict config_migration_failed }",
		"type Health { project: HealthProject! status: HealthStatus!",
		"degradedReasons: [HealthDegradedReason!] maintenance: HealthMaintenance",
		"mode: HealthMode! dbType: HealthDatabaseType! dbLocality: HealthDatabaseLocality!",
	} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL health schema omits enum contract %q", declaration)
		}
	}
	schema, err := ParseSchema()
	if err != nil {
		t.Fatalf("ParseSchema() error = %v", err)
	}
	result := Execute(context.Background(), schema, `{ health { status mode dbType dbLocality degradedReasons features { geoip } } }`, "", nil)
	if len(result.Errors) != 0 {
		t.Fatalf("health enum query errors = %v", result.Errors)
	}
	var data map[string]map[string]interface{}
	if err := json.Unmarshal(result.Data, &data); err != nil {
		t.Fatalf("health enum query data = %#v", result.Data)
	}
	health := data["health"]
	if health == nil {
		t.Fatalf("health enum query data = %#v", result.Data)
	}
	features, ok := health["features"].(map[string]interface{})
	if !ok || features["geoip"] != "active" {
		t.Fatalf("health enum feature data = %#v", health["features"])
	}
}

func TestGraphQLQueryFieldsMatchPublicOpenAPIReads(t *testing.T) {
	queryFields := make(map[string]bool)
	queryArguments := make(map[string]map[string]string)
	schemaParts := strings.SplitN(Schema, "type Query {", 2)
	if len(schemaParts) != 2 {
		t.Fatal("code-first schema has no Query type")
	}
	queryBlock, _, found := strings.Cut(schemaParts[1], "\n\t}")
	if !found {
		t.Fatal("code-first schema has no complete Query type")
	}
	for _, line := range strings.Split(queryBlock, "\n") {
		declaration := strings.TrimSpace(line)
		if declaration == "" {
			continue
		}
		name := declaration
		if index := strings.IndexAny(name, "(:"); index >= 0 {
			name = name[:index]
		}
		queryFields[name] = true
		arguments := make(map[string]string)
		if open := strings.Index(declaration, "("); open >= 0 {
			close := strings.Index(declaration[open+1:], ")")
			if close < 0 {
				t.Fatalf("GraphQL field %q has an unterminated argument list", name)
			}
			for _, argument := range strings.Split(declaration[open+1:open+1+close], ",") {
				parts := strings.SplitN(strings.TrimSpace(argument), ":", 2)
				if len(parts) != 2 {
					t.Fatalf("GraphQL field %q has invalid argument declaration %q", name, argument)
				}
				arguments[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
			}
		}
		queryArguments[name] = arguments
	}

	expected := make(map[string]bool)
	expectedArguments := make(map[string]map[string]string)
	for _, operation := range swagger.Annotations {
		if !strings.EqualFold(operation.Method, "get") || operation.Internal || operation.Binary != "" || operation.Auth != "none" || operation.Security {
			continue
		}
		field := graphqlFieldForOperation(operation.OperationID)
		switch operation.Path {
		case "/api/graphql", "/api/{api_version}/server/graphql":
			continue
		case "/api/swagger", "/api/{api_version}/server/swagger":
			continue
		case "/api/{api_version}/server/contact", "/api/{api_version}/server/preferences", "/api/{api_version}/server/preferences/sync", "/api/{api_version}/server/preferences/sync/import":
			continue
		}
		if strings.Contains(operation.Path, "/healthz") {
			field = "health"
		}
		expected[field] = true
		arguments := make(map[string]string)
		for _, rawParameter := range operation.Parameters {
			parameter, ok := rawParameter.(map[string]any)
			if !ok || (parameter["in"] != "path" && parameter["in"] != "query") {
				continue
			}
			name, _ := parameter["name"].(string)
			kind, _ := parameter["type"].(string)
			graphqlType := map[string]string{"string": "String", "integer": "Int", "boolean": "Boolean"}[kind]
			if name == "" || graphqlType == "" {
				t.Errorf("OpenAPI read %s %s has unsupported parameter %#v", operation.Method, operation.Path, parameter)
				continue
			}
			if required, _ := parameter["required"].(bool); required {
				graphqlType += "!"
			}
			arguments[name] = graphqlType
		}
		expectedArguments[field] = arguments
	}

	for field := range expected {
		if !queryFields[field] {
			t.Errorf("public OpenAPI read has no GraphQL Query field %q", field)
		}
	}
	for field := range queryFields {
		if !expected[field] {
			t.Errorf("GraphQL Query field %q has no eligible public OpenAPI read", field)
		}
	}
	for field, expected := range expectedArguments {
		actual := queryArguments[field]
		if len(actual) != len(expected) {
			t.Errorf("GraphQL field %q has arguments %v, want %v", field, actual, expected)
			continue
		}
		for name, expectedType := range expected {
			if actual[name] != expectedType {
				t.Errorf("GraphQL field %q argument %q has type %q, want %q", field, name, actual[name], expectedType)
			}
		}
	}
}

func TestGraphQLJokeAndHomepageResultsMatchOpenAPI(t *testing.T) {
	objectProperties := func(name string, schema any) map[string]any {
		t.Helper()
		object, ok := schema.(map[string]any)
		if !ok || object["type"] != "object" {
			t.Fatalf("OpenAPI %s schema is not an object: %#v", name, schema)
		}
		properties, ok := object["properties"].(map[string]any)
		if !ok {
			t.Fatalf("OpenAPI %s schema has no properties: %#v", name, schema)
		}
		return properties
	}
	requiredFields := func(name string, schema map[string]any, want ...string) {
		t.Helper()
		got, ok := schema["required"].([]string)
		if !ok || !slices.Equal(got, want) {
			t.Fatalf("OpenAPI %s required fields = %#v, want %v", name, schema["required"], want)
		}
	}
	arrayItems := func(name string, schema any) map[string]any {
		t.Helper()
		array, ok := schema.(map[string]any)
		if !ok || array["type"] != "array" {
			t.Fatalf("OpenAPI %s is not an array: %#v", name, schema)
		}
		item, ok := array["items"].(map[string]any)
		if !ok {
			t.Fatalf("OpenAPI %s has no typed items: %#v", name, schema)
		}
		return item
	}

	joke := swagger.Definitions["Joke"].(map[string]any)
	requiredFields("Joke", joke, "id", "type", "categories")
	jokeProperties := objectProperties("Joke", joke)
	if jokeProperties["id"].(map[string]any)["type"] != "string" || jokeProperties["type"].(map[string]any)["type"] != "string" {
		t.Fatal("OpenAPI Joke id and type must be strings as declared by GraphQL")
	}
	categoryItems := arrayItems("Joke.categories", jokeProperties["categories"])
	if categoryItems["type"] != "string" {
		t.Fatalf("OpenAPI Joke.categories item schema = %#v, want string", categoryItems)
	}
	for _, declaration := range []string{"id: String!", "type: String!", "categories: [String!]!"} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL Joke result omits OpenAPI required field declaration %q", declaration)
		}
	}

	homepageEnvelope := objectProperties("HomepageEnvelope", swagger.Definitions["HomepageEnvelope"])
	homepageData := objectProperties("HomepageEnvelope.data", homepageEnvelope["data"])
	homepageObject := homepageEnvelope["data"].(map[string]any)
	requiredFields("HomepageEnvelope.data", homepageObject, "title", "description", "badge", "lead_component", "actions", "stats", "sections")
	for _, field := range []string{"actions", "stats", "sections"} {
		if _, ok := homepageData[field]; !ok {
			t.Fatalf("OpenAPI Homepage data omits %q", field)
		}
	}
	actionItems := arrayItems("Homepage.actions", homepageData["actions"])
	requiredFields("HomepageAction", actionItems, "id", "label", "url", "primary")
	statItems := arrayItems("Homepage.stats", homepageData["stats"])
	requiredFields("HomepageStat", statItems, "id", "label", "value")
	sectionItems := arrayItems("Homepage.sections", homepageData["sections"])
	requiredFields("HomepageSection", sectionItems, "id", "title", "description", "items", "commands")
	sectionProperties := objectProperties("HomepageSection", sectionItems)
	homepageItem := arrayItems("HomepageSection.items", sectionProperties["items"])
	requiredFields("HomepageItem", homepageItem, "id", "label", "url", "description")
	homepageCommand := arrayItems("HomepageSection.commands", sectionProperties["commands"])
	requiredFields("HomepageCommand", homepageCommand, "id", "lang", "command")
	for _, declaration := range []string{
		"type HomepageAction {", "type HomepageStat {", "type HomepageSection {",
		"items: [HomepageItem!]!", "commands: [HomepageCommand!]!", "type HomepageItem {", "type HomepageCommand {",
	} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL homepage result omits OpenAPI-backed declaration %q", declaration)
		}
	}

	security := swagger.Definitions["ServerSecurity"].(map[string]any)
	requiredFields("ServerSecurity", security, "contacts", "expires", "pgp", "policy_url", "thanks_url")
	securityProperties := objectProperties("ServerSecurity", security)
	securityContacts := arrayItems("ServerSecurity.contacts", securityProperties["contacts"])
	requiredFields("SecurityContact", securityContacts, "type", "value")
	securityContactProperties := objectProperties("SecurityContact", securityContacts)
	if securityContactProperties["type"].(map[string]any)["type"] != "string" || securityContactProperties["value"].(map[string]any)["type"] != "string" {
		t.Fatal("OpenAPI SecurityContact must expose string type and value fields directly")
	}
	securityPGP := objectProperties("SecurityPGP", securityProperties["pgp"])
	requiredFields("SecurityPGP", securityProperties["pgp"].(map[string]any), "available", "url", "fingerprint")
	for _, field := range []string{"url", "fingerprint"} {
		if securityPGP[field].(map[string]any)["x-nullable"] != true {
			t.Errorf("OpenAPI SecurityPGP.%s must be nullable", field)
		}
	}
	for _, declaration := range []string{
		"type SecurityContact { type: String! value: String! }",
		"type SecurityPGP { available: Boolean! url: String fingerprint: String }",
		"type ServerSecurity { contacts: [SecurityContact!]!",
	} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL server security result omits declaration %q", declaration)
		}
	}

	privacy := swagger.Definitions["ServerPrivacy"].(map[string]any)
	requiredFields("ServerPrivacy", privacy, "summary", "cookies", "data", "tracking", "retention", "third_party", "ccpa", "content")
	privacyProperties := objectProperties("ServerPrivacy", privacy)
	privacyData := objectProperties("PrivacyData", privacyProperties["data"])
	requiredFields("PrivacyData", privacyProperties["data"].(map[string]any), "sold", "stored_on_server", "sharing")
	privacySharing := arrayItems("PrivacyData.sharing", privacyData["sharing"])
	requiredFields("PrivacySharing", privacySharing, "condition", "when", "data")
	for _, declaration := range []string{
		"type PrivacySharing { condition: String! when: String! data: String! }",
		"type ServerPrivacy { summary: PrivacySummary! cookies: PrivacyCookies!",
	} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL privacy result omits declaration %q", declaration)
		}
	}

	autodiscoverEnvelope := objectProperties("AutodiscoverEnvelope", swagger.Definitions["AutodiscoverEnvelope"])
	autodiscover := objectProperties("AutodiscoverEnvelope.data", autodiscoverEnvelope["data"])
	requiredFields("AutodiscoverEnvelope.data", autodiscoverEnvelope["data"].(map[string]any), "name", "version", "api", "urls", "cli_versions")
	autodiscoverAPISchema := autodiscover["api"].(map[string]any)
	_ = objectProperties("Autodiscover.api", autodiscoverAPISchema)
	requiredFields("AutodiscoverAPI", autodiscoverAPISchema, "current_version")
	cliVersions := autodiscover["cli_versions"].(map[string]any)["additionalProperties"]
	requiredFields("CLIBinaryVersion", cliVersions.(map[string]any), "version", "sha256")
	for _, declaration := range []string{
		"type AutodiscoverAPI { currentVersion: String! }",
		"type CLIBinaryVersion { version: String! sha256: String! }",
		"type Autodiscover { name: String! version: String! api: AutodiscoverAPI!",
	} {
		if !strings.Contains(Schema, declaration) {
			t.Errorf("GraphQL autodiscover result omits declaration %q", declaration)
		}
	}

	serverInfoRequirements := []struct {
		name        string
		properties  []string
		declaration string
	}{
		{"ServerAbout", []string{"title", "content", "format"}, "type ServerAbout { title: String! content: String! format: String! }"},
		{"ServerHelp", []string{"title", "content", "format", "pages"}, "type ServerHelp { title: String! content: String! format: String! pages: [ServerHelpPage!]! }"},
		{"ServerDPO", []string{"name", "email", "privacy_url"}, "type ServerDPO { name: String! email: String! privacyUrl: String! }"},
		{"ServerMCPHelp", []string{"enabled", "url", "aliases", "auth", "tools", "project"}, "type ServerMCPHelp { enabled: Boolean! url: String! aliases: [String!]!"},
		{"ServerTerms", []string{"acceptance", "acceptable_use", "liability", "governing_law"}, "type ServerTerms { acceptableUse: String! acceptance: String! governingLaw: String! liability: String! }"},
		{"ServerSecurityPolicy", []string{"policy"}, "type ServerSecurityPolicy { policy: String! }"},
		{"ServerSecurityThanks", []string{"entries"}, "type ServerSecurityThanks { entries: [ServerSecurityThanksEntry!]! }"},
	}
	for _, requirement := range serverInfoRequirements {
		schema := swagger.Definitions[requirement.name].(map[string]any)
		requiredFields(requirement.name, schema, requirement.properties...)
		if !strings.Contains(Schema, requirement.declaration) {
			t.Errorf("GraphQL server-info result %s omits declaration %q", requirement.name, requirement.declaration)
		}
	}
	helpProperties := objectProperties("ServerHelp", swagger.Definitions["ServerHelp"])
	helpPages := arrayItems("ServerHelp.pages", helpProperties["pages"])
	requiredFields("ServerHelpPage", helpPages, "title", "path")
	mcpHelp := objectProperties("ServerMCPHelp", swagger.Definitions["ServerMCPHelp"])
	mcpAuth := objectProperties("ServerMCPHelp.auth", mcpHelp["auth"])
	requiredFields("ServerMCPAuth", mcpHelp["auth"].(map[string]any), "scheme")
	if mcpAuth["scheme"].(map[string]any)["type"] != "string" {
		t.Fatal("OpenAPI ServerMCPAuth.scheme must be a string")
	}
	mcpTools := arrayItems("ServerMCPHelp.tools", mcpHelp["tools"])
	requiredFields("ServerMCPTool", mcpTools, "name", "description")
	thanks := objectProperties("ServerSecurityThanks", swagger.Definitions["ServerSecurityThanks"])
	thanksEntries := arrayItems("ServerSecurityThanks.entries", thanks["entries"])
	requiredFields("ServerSecurityThanksEntry", thanksEntries, "credit", "date", "severity")
}

func graphqlFieldForOperation(operationID string) string {
	for _, prefix := range []string{"get", "list", "read", "fetch"} {
		if strings.HasPrefix(operationID, prefix) && len(operationID) > len(prefix) {
			operationID = operationID[len(prefix):]
			break
		}
	}
	if operationID == "" {
		return ""
	}
	return strings.ToLower(operationID[:1]) + operationID[1:]
}

func TestQueryResolverAndFields(t *testing.T) {
	loadFixture(t)
	resolver := QueryResolver{}
	id := "00000000-0000-4000-8000-000000000001"
	firstName := "Ada"
	if got, err := resolver.JokesId(context.Background(), struct {
		ID        string
		FirstName *string
		LastName  *string
	}{ID: id, FirstName: &firstName}); err != nil || got == nil || got.ID() != id || got.Joke() == nil || !strings.Contains(*got.Joke(), firstName) {
		t.Fatalf("JokesId() = %#v, %v, want the matching public joke", got, err)
	}
	if got, err := resolver.JokesId(context.Background(), struct {
		ID        string
		FirstName *string
		LastName  *string
	}{ID: "missing"}); got != nil || err == nil {
		t.Fatalf("JokesId() for a missing ID = %#v, %v, want a not-found error", got, err)
	}

	category := "dev"
	exclude := "explicit"
	limited, err := resolver.JokesRandom(context.Background(), struct {
		Category  *string
		LimitTo   *string
		Exclude   *string
		FirstName *string
		LastName  *string
	}{Category: &category, Exclude: &exclude})
	if err != nil || limited == nil || !strings.Contains(strings.Join(limited.Categories(), ","), "dev") {
		t.Fatalf("JokesRandom() with filters = %#v, %v", limited, err)
	}
	missingCategory := "missing-category"
	if got, err := resolver.JokesRandom(context.Background(), struct {
		Category  *string
		LimitTo   *string
		Exclude   *string
		FirstName *string
		LastName  *string
	}{Category: &missingCategory}); got != nil || err == nil {
		t.Fatalf("JokesRandom() for an invalid category = %#v, %v, want a bad-request error", got, err)
	}
	if got, err := resolver.JokesRandomCount(context.Background(), struct {
		Count     int32
		Category  *string
		LimitTo   *string
		Exclude   *string
		FirstName *string
		LastName  *string
	}{Count: 2, FirstName: &firstName}); err != nil || got == nil || len(*got) != 2 || (*got)[0].Joke() == nil || !strings.Contains(*(*got)[0].Joke(), firstName) {
		count := 0
		if got != nil {
			count = len(*got)
		}
		t.Fatalf("JokesRandomCount(2) = %d items, %v", count, err)
	}
	if got, err := resolver.JokesRandomCount(context.Background(), struct {
		Count     int32
		Category  *string
		LimitTo   *string
		Exclude   *string
		FirstName *string
		LastName  *string
	}{Count: 101}); got != nil || err == nil {
		t.Fatalf("JokesRandomCount(101) = %#v, %v, want a bad-request error", got, err)
	}
	list, err := resolver.JokesAll(context.Background(), struct {
		Page      *int32
		Limit     *int32
		Q         *string
		Category  *string
		LimitTo   *string
		Exclude   *string
		FirstName *string
		LastName  *string
	}{LimitTo: &category, Exclude: &exclude, FirstName: &firstName})
	if err != nil || list == nil || len(list.Jokes()) != 2 || list.Meta().TotalMatching() == nil || *list.Meta().TotalMatching() != 2 {
		t.Fatalf("JokesAll() = %#v, %v, want two matching dev jokes", list, err)
	}
	if list.Jokes()[0].Joke() == nil || !strings.Contains(*list.Jokes()[0].Joke(), firstName) {
		t.Fatalf("JokesAll() name replacement = %#v, want %q in the first joke", list.Jokes()[0].Joke(), firstName)
	}
	query := "joke"
	searched, err := resolver.JokesSearch(context.Background(), struct {
		Q        string
		Category *string
		Page     *int32
		Limit    *int32
	}{Q: query})
	if err != nil || searched == nil || searched.Meta().Query() == nil || *searched.Meta().Query() != query {
		t.Fatalf("JokesSearch() = %#v, %v, want query metadata", searched, err)
	}
	if got := resolver.JokesCategories(context.Background()); len(got) != 3 {
		t.Fatalf("JokesCategories() returned %d categories", len(got))
	}
	categoryList, err := resolver.JokesCategoriesCategory(context.Background(), struct {
		Category string
		Page     *int32
		Limit    *int32
	}{Category: "nerdy"})
	if err != nil || categoryList == nil || len(categoryList.Jokes()) != 1 || categoryList.Category() == nil || *categoryList.Category() != "nerdy" {
		t.Fatalf("JokesCategoriesCategory() = %#v, %v, want the nerdy category page", categoryList, err)
	}
	counts := resolver.JokesCount(context.Background())
	if counts.Total() != 3 || len(counts.Categories()) != 3 {
		t.Fatalf("JokesCount() total=%d categories=%d", counts.Total(), len(counts.Categories()))
	}

	fields := &JokeFieldResolver{joke: &models.Joke{
		PublicID: "00000000-0000-4000-8000-000000000004", Type: "twopart",
		Setup: "Why?", Delivery: "Because.", Categories: []string{"dev"},
	}}
	if fields.ID() == "" || fields.Type() != "twopart" || fields.Joke() != nil || fields.Setup() == nil || fields.Delivery() == nil || len(fields.Categories()) != 1 {
		t.Fatalf("two-part joke fields were not resolved: id=%q type=%q", fields.ID(), fields.Type())
	}
	fields.joke.Joke = "One line."
	fields.joke.Setup, fields.joke.Delivery = "", ""
	if fields.Joke() == nil || *fields.Joke() != "One line." || fields.Setup() != nil || fields.Delivery() != nil {
		t.Fatal("single-line joke fields were not resolved")
	}
}

func TestExecuteUsesSchemaAndReturnsGraphQLResponse(t *testing.T) {
	loadFixture(t)
	schema, err := ParseSchema()
	if err != nil {
		t.Fatal(err)
	}
	response := Execute(context.Background(), schema, `{ jokesCount { total categories { name count } } jokesCategories { category count } }`, "", nil)
	if len(response.Errors) != 0 || response.Data == nil || !strings.Contains(string(response.Data), `"total":3`) {
		t.Fatalf("Execute() response = %+v", response)
	}
	failed := Execute(context.Background(), schema, `{ jokesId(id:"missing") { id } }`, "", nil)
	if len(failed.Errors) != 1 {
		t.Fatalf("not-found GraphQL errors = %#v, want one error", failed.Errors)
	}
	if failed.Errors[0].Extensions["code"] != "NOT_FOUND" || failed.Errors[0].Extensions["status"] != 404 {
		t.Fatalf("not-found GraphQL error = %#v, want REST code and status extensions", failed.Errors[0])
	}
}

func TestExecuteAppliesGeoIPContentRestrictions(t *testing.T) {
	loadFixture(t)
	schema, err := ParseSchema()
	if err != nil {
		t.Fatal(err)
	}
	id := "00000000-0000-4000-8000-000000000001"
	request := httptest.NewRequest("GET", "http://jokes.example.test/api/v1/server/graphql", nil)
	request = projectserver.WithGeoIPDeniedContentIDs(request, []string{"joke:" + id})
	ctx := WithHTTPRequest(request.Context(), request)
	response := Execute(ctx, schema, `{ jokesId(id: "`+id+`") { id } jokesAll(limit: 10) { jokes { id } } }`, "", nil)
	if len(response.Errors) != 1 || !strings.Contains(response.Errors[0].Message, "Joke not found") {
		t.Fatalf("restricted GraphQL UUID errors = %#v, want one not-found error", response.Errors)
	}
	if strings.Contains(string(response.Data), id) {
		t.Fatalf("restricted GraphQL UUID was returned in data: %s", response.Data)
	}
}

func TestSelectionComplexityIgnoresCommentsStringsAndArguments(t *testing.T) {
	query := `query Test($value: String) { alias: jokesSearch(q: "text { not a field }") { total categories { name count } } } # { ignored }`
	if got, want := selectionComplexity(query), 6; got != want {
		t.Fatalf("selectionComplexity() = %d, want %d", got, want)
	}
}

func TestExecuteRejectsQueriesOverComplexityLimit(t *testing.T) {
	schema, err := ParseSchema()
	if err != nil {
		t.Fatalf("ParseSchema() error = %v", err)
	}
	var query strings.Builder
	query.WriteByte('{')
	for index := 0; index < maxSelectionComplexity/3+1; index++ {
		_, _ = fmt.Fprintf(&query, " alias%d: jokesCount { total }", index)
	}
	query.WriteByte('}')
	response := Execute(context.Background(), schema, query.String(), "", nil)
	if len(response.Errors) != 1 || response.Errors[0].Extensions["code"] != "QUERY_COMPLEXITY_EXCEEDED" {
		t.Fatalf("Execute() high-complexity response = %+v", response)
	}
}

func TestExecuteExposesTextReadsAndNameReplacement(t *testing.T) {
	loadFixture(t)
	schema, err := ParseSchema()
	if err != nil {
		t.Fatal(err)
	}
	response := Execute(context.Background(), schema, `{ jokesRandomCount(count:1,firstName:"Ada") { joke } jokesId(id:"00000000-0000-4000-8000-000000000001",firstName:"Ada") { joke } jokesRandomText(firstName:"Ada") jokesAllText(firstName:"Ada") jokesSearchText(q:"joke") jokesCategoriesText jokesCountText }`, "", nil)
	if len(response.Errors) != 0 || response.Data == nil {
		t.Fatalf("text read query returned errors: %+v", response.Errors)
	}
	for _, expected := range []string{`"jokesRandomCount"`, `"jokesId"`, `"jokesRandomText"`, `"jokesAllText"`, `"jokesSearchText"`, `"jokesCategoriesText"`, `"jokesCountText"`, "Ada"} {
		if !strings.Contains(string(response.Data), expected) {
			t.Errorf("GraphQL text read response omitted %q: %s", expected, response.Data)
		}
	}
}

func TestExecuteCoversPublicServerReadFields(t *testing.T) {
	loadFixture(t)
	schema, err := ParseSchema()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest("POST", "https://jokes.example.test/api/v1/server/graphql", nil)
	query := `{ get { message stats { totalJokes categories } endpoints { key value } } apiAutodiscover { name version api { currentVersion } urls cliVersions { key value { version sha256 } } } serverAbout { title format } serverDpo { name email privacyUrl } serverHelp { title pages { title path } } serverHelpMcp { enabled url auth { scheme } tools { name description } } serverPrivacy { summary { dataSold } ccpa { applicable } } serverSecurity { contacts { type value } policyUrl } serverSecurityPolicy { policy } serverSecurityThanks { entries { credit date severity } } serverTerms { acceptance } health { status checks { name status message } stats { name value } } }`
	response := Execute(WithHTTPRequest(context.Background(), request), schema, query, "", nil)
	if len(response.Errors) != 0 || response.Data == nil {
		t.Fatalf("public server read query returned errors: %+v", response.Errors)
	}
	for _, field := range []string{`"get"`, `"apiAutodiscover"`, `"serverAbout"`, `"serverDpo"`, `"serverHelp"`, `"serverHelpMcp"`, `"serverPrivacy"`, `"serverSecurity"`, `"serverSecurityPolicy"`, `"serverSecurityThanks"`, `"serverTerms"`, `"health"`} {
		if !strings.Contains(string(response.Data), field) {
			t.Errorf("GraphQL response omitted %s: %s", field, response.Data)
		}
	}
}

func TestHealthPendingRestartMatchesOptionalOpenAPIField(t *testing.T) {
	withoutRestart := (&HealthData{payload: projectserver.HealthResponse{}}).PendingRestart()
	if withoutRestart != nil {
		t.Fatalf("PendingRestart() without a pending restart = %v, want nil", *withoutRestart)
	}

	withRestart := (&HealthData{payload: projectserver.HealthResponse{PendingRestart: true}}).PendingRestart()
	if withRestart == nil || !*withRestart {
		t.Fatalf("PendingRestart() with a pending restart = %v, want true", withRestart)
	}
}
