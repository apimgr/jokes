package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/server"
	routes "github.com/apimgr/jokes/src/server/route"
	"github.com/apimgr/jokes/src/swagger"
)

type documentedRoute struct {
	Method    string
	Path      string
	Prefix    bool
	Class     string
	Optional  bool
	Condition string
}

var documentedMethods = map[string]bool{
	"GET": true, "HEAD": true, "POST": true, "PUT": true,
	"PATCH": true, "DELETE": true, "OPTIONS": true,
}

var pathCellPattern = regexp.MustCompile("^`((?:/[^`]*|\\{base\\}/[^`]+))`$")
var routeConditionPattern = regexp.MustCompile(`(?:server|web|cli|healthz|metrics)\.[a-zA-Z0-9_.]+`)

// parseDocumentedRoutes reads only methoded Markdown inventory tables.
func parseDocumentedRoutes(markdown string) ([]documentedRoute, error) {
	var routes []documentedRoute
	var tableHeader []string
	var prose []string
	inFence := false
	lines := strings.Split(markdown, "\n")
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inFence = !inFence
			tableHeader = nil
			prose = append(prose, line)
			continue
		}
		if inFence {
			continue
		}
		if !strings.HasPrefix(line, "|") {
			tableHeader = nil
			if strings.HasPrefix(line, "#") {
				prose = nil
			}
			if line != "" {
				prose = append(prose, line)
				if len(prose) > 8 {
					prose = prose[len(prose)-8:]
				}
			}
			continue
		}
		cells := markdownTableCells(line)
		if len(cells) == 0 || markdownSeparatorRow(cells) {
			continue
		}
		if tableHeader == nil {
			tableHeader = cells
			continue
		}
		methodColumn := findHeader(tableHeader, "method", "methods")
		pathColumn := findHeader(tableHeader, "endpoint", "path", "route")
		if methodColumn < 0 || pathColumn < 0 || len(cells) <= methodColumn || len(cells) <= pathColumn {
			tableHeader = nil
			continue
		}
		pathMatch := pathCellPattern.FindStringSubmatch(strings.TrimSpace(cells[pathColumn]))
		if len(pathMatch) != 2 {
			continue
		}
		path := pathMatch[1]
		rowContext := strings.ToLower(strings.Join(prose, " ") + " " + strings.Join(cells, " "))
		if illustrativeInventoryContext(rowContext) {
			continue
		}
		condition := ""
		if match := routeConditionPattern.FindString(rowContext); match != "" {
			condition = match
		}
		optional := strings.Contains(rowContext, "optional") || condition != ""
		methods, prefix, err := parseDocumentedMethods(strings.TrimSpace(cells[methodColumn]), path)
		if err != nil {
			return nil, err
		}
		if prefix {
			routes = append(routes, documentedRoute{Path: path, Prefix: true, Class: documentedRouteClass(path), Optional: optional, Condition: condition})
			continue
		}
		for _, expandedPath := range expandOptionalPath(path) {
			for _, method := range methods {
				routes = append(routes, documentedRoute{Method: method, Path: expandedPath, Class: documentedRouteClass(expandedPath), Optional: optional, Condition: condition})
			}
		}
	}
	return routes, nil
}

func illustrativeInventoryContext(context string) bool {
	for _, marker := range []string{"illustrative example", "illustrative table", "example inventory", "example route table", "generic rest row"} {
		if strings.Contains(context, marker) {
			return true
		}
	}
	return false
}

func documentedRouteClass(path string) string {
	if documentedInternalPath(path) {
		return "internal"
	}
	if strings.HasPrefix(path, "/api/") || path == "/mcp" {
		return "api"
	}
	return "page"
}

func documentedInternalPath(path string) bool {
	return path == "/metrics" || strings.HasPrefix(path, "/metrics/") ||
		path == "/server/metrics" || strings.HasPrefix(path, "/server/metrics/") ||
		path == "/api/metrics" || strings.HasPrefix(path, "/api/metrics/") ||
		strings.Contains(path, "/server/metrics") || path == "/debug" ||
		strings.HasPrefix(path, "/debug/") || path == "/server/tor" ||
		strings.HasPrefix(path, "/server/tor/")
}

func markdownTableCells(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	parts := strings.Split(line, "|")
	for index := range parts {
		parts[index] = strings.TrimSpace(parts[index])
	}
	return parts
}

func markdownSeparatorRow(cells []string) bool {
	if len(cells) == 0 {
		return false
	}
	for _, cell := range cells {
		if strings.Trim(cell, ":- ") != "" {
			return false
		}
	}
	return true
}

func findHeader(headers []string, aliases ...string) int {
	for index, header := range headers {
		normalized := strings.ToLower(strings.TrimSpace(strings.Trim(header, "*` ")))
		for _, alias := range aliases {
			if normalized == alias {
				return index
			}
		}
	}
	return -1
}

func parseDocumentedMethods(value, path string) ([]string, bool, error) {
	if value == "ALL" {
		if !strings.HasSuffix(path, "/*") {
			return nil, false, fmt.Errorf("ALL method is only valid for a prefix route: %s", path)
		}
		return nil, true, nil
	}
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == '/' || r == ',' })
	if len(parts) == 0 {
		return nil, false, fmt.Errorf("route %s has no explicit method", path)
	}
	methods := make([]string, 0, len(parts))
	for _, method := range parts {
		method = strings.ToUpper(strings.TrimSpace(method))
		if !documentedMethods[method] {
			return nil, false, fmt.Errorf("route %s has unsupported method %q", path, method)
		}
		methods = append(methods, method)
	}
	return methods, false, nil
}

func expandOptionalPath(path string) []string {
	open := strings.IndexByte(path, '[')
	if open < 0 {
		return []string{path}
	}
	close := strings.IndexByte(path[open+1:], ']')
	if close < 0 {
		return []string{path}
	}
	close += open + 1
	without := path[:open] + path[close+1:]
	with := path[:open] + path[open+1:close] + path[close+1:]
	return append(expandOptionalPath(without), expandOptionalPath(with)...)
}

func TestParseDocumentedRoutesHonorsInventoryFormat(t *testing.T) {
	input := "" +
		"```go\n| Method | Path |\n| GET | `/ignored` |\n```\n" +
		"| Purpose | Methods | Route |\n" +
		"|---|---|---|\n" +
		"| Home | GET | `/` |\n" +
		"| Health | GET/HEAD | `/server/healthz` |\n" +
		"| Metrics | ALL | `/metrics/*` |\n" +
		"| Optional metrics | GET | `/metrics[/{service}]` |\n" +
		"| Illustrative unbackticked | GET | /example |\n"
	got, err := parseDocumentedRoutes(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []documentedRoute{
		{Method: "GET", Path: "/", Class: "page"},
		{Method: "GET", Path: "/server/healthz", Class: "page"},
		{Method: "HEAD", Path: "/server/healthz", Class: "page"},
		{Path: "/metrics/*", Prefix: true, Class: "internal"},
		{Method: "GET", Path: "/metrics", Class: "internal", Optional: true},
		{Method: "GET", Path: "/metrics/{service}", Class: "internal", Optional: true},
	}
	if len(got) != len(want) {
		t.Fatalf("parsed routes = %#v, want %#v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("route[%d] = %#v, want %#v", index, got[index], want[index])
		}
	}
}

func TestParseDocumentedRoutesRejectsInvalidALL(t *testing.T) {
	_, err := parseDocumentedRoutes("| Method | Path |\n|---|---|\n| ALL | `/metrics` |\n")
	if err == nil {
		t.Fatal("ALL route without a /* prefix was accepted")
	}
}

func TestParseDocumentedRoutesSkipsIllustrationsAndClassifiesOptionalAliases(t *testing.T) {
	illustration := "This table is an illustrative example, not a route inventory.\n\n" +
		"| Path | Method |\n|---|---|\n| `/api/{api_version}/{resource}` | GET |\n\n"
	actual := "### Route inventory\n\n" +
		"| Path | Method | Condition |\n|---|---|---|\n" +
		"| `/healthz` | GET | exists when `healthz.root.enabled` is true |\n" +
		"| `/debug/config` | GET | optional debug route |\n" +
		"| `GET /api/{api_version}/ignored` | - | example notation |\n"
	got, err := parseDocumentedRoutes(illustration + actual)
	if err != nil {
		t.Fatal(err)
	}
	want := []documentedRoute{
		{Method: "GET", Path: "/healthz", Class: "page", Optional: true, Condition: "healthz.root.enabled"},
		{Method: "GET", Path: "/debug/config", Class: "internal", Optional: true},
	}
	if len(got) != len(want) {
		t.Fatalf("parsed routes = %#v, want %#v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Errorf("route[%d] = %#v, want %#v", index, got[index], want[index])
		}
	}
}

func TestDocumentedAPIRoutesMatchOpenAPIRouterAndPagePairs(t *testing.T) {
	loadMainFixture(t)
	server.SetDiscoveryConfig("jokes", "", server.DefaultAPIVersion, 120, "", "", "", time.Time{})
	conditions := map[string]bool{
		"server.metrics.enabled": true, "server.metrics.root.enabled": true,
		"healthz.root.enabled": false,
	}
	swagger.SetMountedConditions(conditions)
	t.Cleanup(func() {
		server.SetDiscoveryConfig("jokes", "", server.DefaultAPIVersion, 120, "", "", "", time.Time{})
		swagger.SetMountedConditions(conditions)
	})
	router := newAppTestRouter()
	routes.SetupRoutesWithLimits(router, true, 120, time.Minute)
	setupWebRoutes(router)
	metricHandler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) { writer.WriteHeader(http.StatusOK) })
	routes.RegisterMetricsRoutes(map[string]http.Handler{
		"prometheus": metricHandler, "grafana": metricHandler, "loki": metricHandler,
	}, true)
	registerDebugRoutes(router, true)
	if err := routes.RegisterImplicitHeadRoutes(router); err != nil {
		t.Fatalf("register implicit HEAD routes: %v", err)
	}

	aiContents, err := os.ReadFile(filepath.Join("..", "..", "AI.md"))
	if err != nil {
		t.Fatalf("read AI.md route contract: %v", err)
	}
	ideaContents, err := os.ReadFile(filepath.Join("..", "..", "IDEA.md"))
	if err != nil {
		t.Fatalf("read IDEA.md route contract: %v", err)
	}
	templateRoutes, err := parseDocumentedRoutes(string(aiContents))
	if err != nil {
		t.Fatalf("parse AI.md route contract: %v", err)
	}
	projectSection, found := markdownSection(string(ideaContents), "### API routes")
	if !found {
		t.Fatal("IDEA.md has no ### API routes project contract")
	}
	projectRoutes, err := parseDocumentedRoutes(projectSection)
	if err != nil {
		t.Fatalf("parse IDEA.md API routes: %v", err)
	}
	projectPageSection, found := markdownSection(string(ideaContents), "### Page routes")
	if !found {
		t.Fatal("IDEA.md has no ### Page routes project contract")
	}
	projectPageRoutes, err := parseDocumentedRoutes(projectPageSection)
	if err != nil {
		t.Fatalf("parse IDEA.md page routes: %v", err)
	}
	for _, route := range projectPageRoutes {
		if route.Prefix || route.Class != "page" {
			t.Errorf("IDEA.md page inventory contains non-page route %q", route.Path)
		}
	}

	registered := make(map[string]bool)
	for _, route := range appTestRoutes(router) {
		registered[routeKey(route.Method, canonicalDocumentedPath(route.Path))] = true
	}
	for key := range registered {
		method, path, found := strings.Cut(key, " ")
		if found && method == http.MethodGet && !registered[routeKey(http.MethodHead, path)] {
			t.Errorf("registered GET route %s has no implicit HEAD route", path)
		}
	}
	allDocumented := make(map[string]bool)
	var prefixes []documentedRoute
	expectedAPI := make(map[string]bool)
	for _, route := range append(append(templateRoutes, projectRoutes...), projectPageRoutes...) {
		if route.Prefix {
			prefixes = append(prefixes, route)
			continue
		}
		key := routeKey(route.Method, canonicalDocumentedPath(route.Path))
		allDocumented[key] = true
		if !documentedRouteRegistered(key, registered) && !route.Optional {
			t.Errorf("documented route %s is not registered", key)
		}
		if route.Class != "api" {
			continue
		}
		expectedAPI[key] = true
		if route.Method == http.MethodGet {
			expectedAPI[routeKey(http.MethodHead, canonicalDocumentedPath(route.Path))] = true
		}
	}
	for _, prefix := range prefixes {
		prefixPath := strings.TrimSuffix(canonicalDocumentedPath(prefix.Path), "*")
		found := false
		for key := range registered {
			space := strings.IndexByte(key, ' ')
			if space < 0 || !strings.HasPrefix(key[space+1:], prefixPath) {
				continue
			}
			found = true
			if !documentedRouteMatches(key, allDocumented) {
				t.Errorf("registered route %s under documented prefix %s has no explicit inventory row", key, prefix.Path)
			}
		}
		if !found {
			t.Errorf("documented prefix %s has no registered routes", prefix.Path)
		}
	}

	var generated struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(swagger.GenerateJSON(), &generated); err != nil {
		t.Fatalf("decode generated OpenAPI: %v", err)
	}
	openAPI := make(map[string]bool)
	for path, operations := range generated.Paths {
		for method := range operations {
			openAPI[routeKey(method, canonicalDocumentedPath(path))] = true
		}
	}
	for key := range expectedAPI {
		if !openAPI[key] {
			t.Errorf("documented API route %s is missing from generated OpenAPI", key)
		}
	}
	for key := range openAPI {
		if !expectedAPI[key] {
			t.Errorf("generated OpenAPI route %s is absent from AI.md and IDEA.md inventories", key)
		}
	}

	for _, page := range server.RegisteredPageRoutes() {
		pagePath := normalizeChiTestPath(page.Path)
		pageKey := routeKey(http.MethodGet, canonicalDocumentedPath(pagePath))
		if !documentedRouteMatches(pageKey, allDocumented) {
			t.Errorf("registered page route GET %s is missing from AI.md and IDEA.md inventories", page.Path)
		}
		allDocumented[pageKey] = true
		if !registered[routeKey(http.MethodGet, canonicalDocumentedPath(pagePath))] {
			t.Errorf("page registry route GET %s is not mounted in the router", page.Path)
		}
		if page.JSONPath != "" {
			apiKey := routeKey(http.MethodGet, canonicalDocumentedPath(server.APIBasePath()+page.JSONPath))
			if !openAPI[apiKey] {
				t.Errorf("page %s has API mirror %s missing from OpenAPI", page.Path, apiKey)
			}
		}
	}
	for key := range registered {
		space := strings.IndexByte(key, ' ')
		if space < 0 {
			continue
		}
		path := key[space+1:]
		if (documentedRouteClass(path) == "api" || documentedRouteClass(path) == "internal") && !documentedRouteMatches(key, allDocumented) {
			t.Errorf("registered %s route %s is missing from AI.md and IDEA.md inventories", documentedRouteClass(path), key)
		}
	}
}

func documentedRouteRegistered(documented string, registered map[string]bool) bool {
	method, path, found := strings.Cut(documented, " ")
	if !found {
		return false
	}
	for candidate := range registered {
		registeredMethod, template, found := strings.Cut(candidate, " ")
		if found && registeredMethod == method && routePathMatchesTemplate(template, path) {
			return true
		}
	}
	return false
}

func documentedRouteMatches(registered string, documented map[string]bool) bool {
	method, template, found := strings.Cut(registered, " ")
	if !found {
		return false
	}
	for candidate := range documented {
		documentedMethod, path, found := strings.Cut(candidate, " ")
		if found && (documentedMethod == method || method == http.MethodHead && documentedMethod == http.MethodGet) && routePathMatchesTemplate(template, path) {
			return true
		}
	}
	return false
}

func routePathMatchesTemplate(template, path string) bool {
	templateParts := strings.Split(strings.Trim(template, "/"), "/")
	pathParts := strings.Split(strings.Trim(path, "/"), "/")
	if len(templateParts) != len(pathParts) {
		return false
	}
	for index, part := range templateParts {
		if strings.Contains(part, "{") && strings.Contains(part, "}") {
			open := strings.IndexByte(part, '{')
			close := strings.IndexByte(part[open+1:], '}') + open + 1
			if close <= open+1 || !strings.HasPrefix(pathParts[index], part[:open]) || !strings.HasSuffix(pathParts[index], part[close+1:]) {
				return false
			}
			value := strings.TrimSuffix(strings.TrimPrefix(pathParts[index], part[:open]), part[close+1:])
			if value == "" {
				return false
			}
			continue
		}
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			if pathParts[index] == "" {
				return false
			}
			continue
		}
		if part != pathParts[index] {
			return false
		}
	}
	return true
}

func markdownSection(markdown, heading string) (string, bool) {
	lines := strings.Split(markdown, "\n")
	var section []string
	collecting := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == heading {
			collecting = true
			section = append(section, line)
			continue
		}
		if collecting && strings.HasPrefix(trimmed, "## ") {
			break
		}
		if collecting {
			section = append(section, line)
		}
	}
	return strings.Join(section, "\n"), collecting
}

func canonicalDocumentedPath(path string) string {
	path = strings.Replace(path, "/api/{api_version}", server.APIBasePath(), 1)
	path = strings.TrimSuffix(path, ".txt")
	return path
}

func routeKey(method, path string) string {
	return strings.ToUpper(method) + " " + path
}

func normalizeChiTestPath(path string) string {
	return strings.ReplaceAll(path, ":tracking_id", "{tracking_id}")
}
