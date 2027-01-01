package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/health"
	"github.com/go-chi/chi/v5"
	"golang.org/x/net/html"

	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
)

func TestRegisteredServerPagesMeetSharedShell(t *testing.T) {
	if err := InitTemplates(); err != nil {
		t.Fatalf("InitTemplates() error = %v", err)
	}
	loadFixture(t)
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "conformance.db"), database.PoolConfig{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := store.EnsureSchema(context.Background()); err != nil {
		t.Fatalf("ensure test database schema: %v", err)
	}
	statusToken := "conformance-status-token"
	tokenHash := sha256.Sum256([]byte(statusToken))
	if err := store.CreateSecurityReport(context.Background(), database.SecurityReportInput{
		TrackingID: "sec_0123456789abcdef", IDWindow: time.Now().UTC().Unix() / 172800,
		Severity: "low", Component: "conformance", Body: []byte("encrypted-body-placeholder"),
		Contact: []byte("encrypted-contact-placeholder"), CreditPreference: "no",
		TokenHash: hex.EncodeToString(tokenHash[:]),
	}); err != nil {
		t.Fatalf("create status page fixture: %v", err)
	}
	oldReportStore, oldReportKey := securityReportStorage()
	SetSecurityReportStorage(store, []byte("abcdef0123456789abcdef0123456789"))
	t.Cleanup(func() { SetSecurityReportStorage(oldReportStore, oldReportKey) })
	manager, err := token.NewManager(store, []byte("0123456789abcdef0123456789abcdef"), 10)
	if err != nil {
		t.Fatalf("create token manager: %v", err)
	}
	oldManager, oldCookieName, oldCookieAge := tokenManager, ownerCookieName, ownerCookieMaxAge
	SetTokenManager(manager, "test_owner", "8760h")
	t.Cleanup(func() { tokenManager, ownerCookieName, ownerCookieMaxAge = oldManager, oldCookieName, oldCookieAge })
	router := chi.NewRouter()
	registerContextGET := func(path string, handler func(*RequestContext)) {
		router.Get(path, ContextHandler(handler))
	}
	RegisterPageRoutes(router)
	registerContextGET("/api/v1/jokes/count", func(c *RequestContext) { c.Status(http.StatusOK) })
	registerContextGET("/api/v1/jokes/categories", func(c *RequestContext) { c.Status(http.StatusOK) })
	registerContextGET("/api/v1/server/swagger", func(c *RequestContext) { c.Status(http.StatusOK) })
	registerContextGET("/.well-known/security.txt", func(c *RequestContext) { c.Status(http.StatusOK) })
	registerContextGET("/debug/components", ServeComponentGallery)
	registerContextGET("/server/maintenance", ServeMaintenance)
	registerContextGET("/test-internal-error", ServeInternalError)
	errorPaths := make(map[string]int)
	getRoutePatterns := make([]string, 0, len(pageRouteRegistry())+8)
	for _, page := range RegisteredPageRoutes() {
		getRoutePatterns = append(getRoutePatterns, page.Path)
	}
	getRoutePatterns = append(getRoutePatterns, "/api/v1/jokes/count", "/api/v1/jokes/categories", "/api/v1/server/swagger", "/.well-known/security.txt", "/debug/components", "/server/maintenance", "/test-internal-error")
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusUnauthorized, http.StatusForbidden, http.StatusBadGateway} {
		statusCode := status
		pagePath := "/server/error/" + strconv.Itoa(statusCode)
		errorPaths[pagePath] = statusCode
		getRoutePatterns = append(getRoutePatterns, pagePath)
		registerContextGET(pagePath, func(c *RequestContext) { c.AbortWithStatus(statusCode) })
	}
	router.NotFound(ContextHandler(ServeNotFound))

	paths := make([]string, 0, len(pageRouteRegistry())+4+len(errorPaths))
	for _, page := range RegisteredPageRoutes() {
		paths = append(paths, page.TestPath)
	}
	paths = append(paths, "/server/maintenance", "/test-internal-error", "/missing")
	paths = append(paths, "/debug/components")
	for pagePath := range errorPaths {
		paths = append(paths, pagePath)
	}
	registeredPageTests := make(map[string]bool)
	for _, page := range RegisteredPageRoutes() {
		registeredPageTests[page.TestPath] = true
	}
	for _, pagePath := range paths {
		t.Run(pagePath, func(t *testing.T) {
			var headResponse *httptest.ResponseRecorder
			if registeredPageTests[pagePath] {
				headResponse = httptest.NewRecorder()
				headRequest := httptest.NewRequest(http.MethodHead, pagePath, nil)
				headRequest.Header.Set("Accept", "text/html")
				router.ServeHTTP(headResponse, headRequest)
			}
			response := httptest.NewRecorder()
			pageRequest := httptest.NewRequest(http.MethodGet, pagePath, nil)
			pageRequest.Header.Set("Accept", "text/html")
			router.ServeHTTP(response, pageRequest)
			wantStatus := http.StatusOK
			switch pagePath {
			case "/server/healthz":
				if response.Code != http.StatusOK && response.Code != http.StatusServiceUnavailable {
					t.Fatalf("GET %s returned %d", pagePath, response.Code)
				}
			case "/server/maintenance":
				wantStatus = http.StatusServiceUnavailable
			case "/test-internal-error":
				wantStatus = http.StatusInternalServerError
			case "/missing":
				wantStatus = http.StatusNotFound
			}
			if errorStatus, ok := errorPaths[pagePath]; ok {
				wantStatus = errorStatus
			}
			if strings.HasPrefix(pagePath, "/server/security/report/") && response.Code != http.StatusOK {
				_, lookupErr := store.SecurityReportStatus(context.Background(), "sec_0123456789abcdef", statusToken, time.Now())
				t.Fatalf("GET %s returned %d; direct fixture lookup error: %v", pagePath, response.Code, lookupErr)
			}
			if pagePath != "/server/healthz" && response.Code != wantStatus {
				t.Fatalf("GET %s returned %d, want %d: %s", pagePath, response.Code, wantStatus, response.Body.String())
			}
			if registeredPageTests[pagePath] {
				assertPageHEADConformance(t, pagePath, headResponse, response)
			}
			root, err := html.Parse(strings.NewReader(response.Body.String()))
			if err != nil {
				t.Fatalf("parse HTML: %v", err)
			}
			installActions := make([]*html.Node, 0, 1)
			for _, button := range findElements(root, "button") {
				if _, ok := attribute(button, "data-install-action"); ok {
					installActions = append(installActions, button)
				}
			}
			if pagePath == "/server/help" {
				if len(installActions) != 1 {
					t.Errorf("%s has %d install actions, want one", pagePath, len(installActions))
				} else if _, hidden := attribute(installActions[0], "hidden"); !hidden {
					t.Errorf("%s install action is not hidden before browser support is detected", pagePath)
				}
			} else if len(installActions) != 0 {
				t.Errorf("%s exposes %d install actions outside the Help page", pagePath, len(installActions))
			}
			assertPageConformance(t, root, pagePath)
			assertExamplePageConformance(t, root, pagePath)
			assertJavaScriptHooksHaveDataAttributes(t, root, pagePath)
			assertSubmitButtonConformance(t, root, pagePath)
			assertHeaderConformance(t, root, pagePath)
			assertInternalLinksResolve(t, root, getRoutePatterns, pagePath)
			if pagePath == "/debug/components" {
				assertGalleryInputStates(t, root)
			}
			if pagePath == "/server/docs/swagger" {
				vars := findElements(root, "var")
				if len(vars) != 4 {
					t.Errorf("API parameter placeholder markup has %d <var> elements, want 4", len(vars))
				}
			}
			if pagePath == "/server/help/mcp" {
				vars := findElements(root, "var")
				if len(vars) != 4 {
					t.Errorf("MCP token placeholder markup has %d <var> elements, want 4", len(vars))
				}
			}
			for _, userAgent := range []string{"Lynx/2.9", "w3m/0.5"} {
				noJSResponse := httptest.NewRecorder()
				noJSRequest := httptest.NewRequest(http.MethodGet, pagePath, nil)
				noJSRequest.Header.Set("Accept", "text/html")
				noJSRequest.Header.Set("User-Agent", userAgent)
				router.ServeHTTP(noJSResponse, noJSRequest)
				if !strings.HasPrefix(noJSResponse.Header().Get("Content-Type"), "text/html") {
					t.Errorf("text browser %s received %q for %s, want HTML", userAgent, noJSResponse.Header().Get("Content-Type"), pagePath)
					continue
				}
				noJSRoot, parseErr := html.Parse(strings.NewReader(noJSResponse.Body.String()))
				if parseErr != nil {
					t.Errorf("parse %s no-JS HTML: %v", pagePath, parseErr)
					continue
				}
				assertNoJavaScriptVariant(t, noJSRoot, pagePath)
				if pagePath == "/server/docs/graphql" {
					forms := findElements(noJSRoot, "form")
					fallbackForms := 0
					for _, form := range forms {
						if id, _ := attribute(form, "id"); id != "graphql-form-fallback" {
							continue
						}
						fallbackForms++
						method, _ := attribute(form, "method")
						action, _ := attribute(form, "action")
						if method != "get" || !strings.HasSuffix(action, "/server/graphql") {
							t.Errorf("GraphQL no-JS fallback method/action = %q/%q, want GET GraphQL endpoint", method, action)
						}
						if len(findElements(form, "textarea")) != 1 {
							t.Error("GraphQL no-JS fallback must have one query textarea")
						}
						for _, input := range findElements(form, "input") {
							if name, _ := attribute(input, "name"); name == "csrf_token" {
								t.Error("GraphQL GET fallback must not include a state-changing CSRF field")
							}
						}
					}
					if fallbackForms != 1 {
						t.Errorf("GraphQL no-JS page has %d GET query forms, want one", fallbackForms)
					}
					if !strings.Contains(strings.ToLower(textContent(noJSRoot)), "json") {
						t.Error("GraphQL no-JS page does not explain that the answer is JSON")
					}
				}
			}
			if pagePath == "/browse" {
				filteredResponse := httptest.NewRecorder()
				filteredRequest := httptest.NewRequest(http.MethodGet, "/browse?q=programming&category=dev", nil)
				filteredRequest.Header.Set("Accept", "text/html")
				router.ServeHTTP(filteredResponse, filteredRequest)
				if filteredResponse.Code != http.StatusOK {
					t.Fatalf("combined browse filters returned %d", filteredResponse.Code)
				}
				filteredRoot, parseErr := html.Parse(strings.NewReader(filteredResponse.Body.String()))
				if parseErr != nil {
					t.Fatalf("parse combined-filter browse page: %v", parseErr)
				}
				removalLinks := make(map[string]bool)
				for _, link := range findElements(filteredRoot, "a") {
					if hasClass(link, "tag--removable") {
						href, _ := attribute(link, "href")
						removalLinks[href] = true
					}
				}
				for _, want := range []string{"/browse?category=dev", "/browse?q=programming"} {
					if !removalLinks[want] {
						t.Errorf("removable filters omit %q; links = %#v", want, removalLinks)
					}
				}
				emptyState := false
				for _, node := range findElementsWithAttribute(filteredRoot, "class") {
					if hasClass(node, "empty-state") && strings.Contains(textContent(node), "programming") {
						emptyState = true
						break
					}
				}
				if !emptyState {
					t.Error("empty browse state does not repeat the search term")
				}
				clearLink := false
				for _, link := range findElements(filteredRoot, "a") {
					if hasClass(link, "btn-ghost") {
						if href, _ := attribute(link, "href"); href == "/browse" {
							clearLink = true
						}
					}
				}
				if !clearLink {
					t.Error("empty browse state is missing a bare-URL clear-filter action")
				}
			}
		})
	}
}

func assertPageHEADConformance(t *testing.T, pagePath string, headResponse, getResponse *httptest.ResponseRecorder) {
	t.Helper()
	if headResponse.Code != getResponse.Code {
		t.Errorf("HEAD %s returned %d, want GET status %d", pagePath, headResponse.Code, getResponse.Code)
	}
	if headResponse.Body.Len() != 0 {
		t.Errorf("HEAD %s wrote %d response bytes", pagePath, headResponse.Body.Len())
	}
	if headResponse.Header().Get("Set-Cookie") != "" {
		t.Errorf("HEAD %s set a cookie", pagePath)
	}
	for _, header := range []string{"Content-Type", "Cache-Control", "ETag", "Vary", "X-Build", "X-Robots-Tag"} {
		if got, want := headResponse.Header().Get(header), getResponse.Header().Get(header); got != want {
			t.Errorf("HEAD %s %s = %q, want GET value %q", pagePath, header, got, want)
		}
	}
}

func assertNoJavaScriptVariant(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	var document *html.Node
	for _, node := range findElements(root, "html") {
		document = node
		break
	}
	if document == nil || !hasClass(document, "no-js") {
		t.Errorf("text browser page %s is missing the no-js document class", pagePath)
	}
	for _, script := range findElements(root, "script") {
		typeName, _ := attribute(script, "type")
		if strings.EqualFold(typeName, "application/ld+json") {
			continue
		}
		t.Errorf("text browser page %s includes executable script element", pagePath)
		break
	}
}

func assertGalleryInputStates(t *testing.T, root *html.Node) {
	t.Helper()
	var invalidCase, readOnlyCase *html.Node
	for _, article := range findElements(root, "article") {
		state, _ := attribute(article, "data-gallery-state")
		if state == "invalid" && invalidCase == nil && len(findElements(article, "select")) == 1 && len(findElements(article, "textarea")) == 1 {
			invalidCase = article
		}
		if state == "read-only" && readOnlyCase == nil && len(findElements(article, "select")) == 1 && len(findElements(article, "textarea")) == 1 {
			readOnlyCase = article
		}
	}
	for _, size := range []string{"default", "sm", "lg"} {
		var sizeCase *html.Node
		for _, article := range findElements(root, "article") {
			if articleSize, ok := attribute(article, "data-gallery-size"); ok && articleSize == size && len(findElements(article, "input")) == 1 && len(findElements(article, "select")) == 1 && len(findElements(article, "textarea")) == 1 {
				sizeCase = article
				break
			}
		}
		if sizeCase == nil {
			t.Errorf("component gallery is missing input controls at %q size", size)
			continue
		}
		for _, tag := range []string{"input", "select", "textarea"} {
			classes, _ := attribute(findElements(sizeCase, tag)[0], "class")
			if size == "default" {
				if hasClass(findElements(sizeCase, tag)[0], "input-sm") || hasClass(findElements(sizeCase, tag)[0], "input-lg") {
					t.Errorf("default-size gallery %s unexpectedly has a size class: %q", tag, classes)
				}
			} else if !hasClass(findElements(sizeCase, tag)[0], "input-"+size) {
				t.Errorf("%q-size gallery %s classes = %q, missing input-%s", size, tag, classes, size)
			}
		}
	}
	seenToggleCases := make(map[string]bool)
	for _, article := range findElements(root, "article") {
		var toggle *html.Node
		for _, input := range findElements(article, "input") {
			if role, _ := attribute(input, "role"); role == "switch" {
				toggle = input
				break
			}
		}
		if toggle == nil {
			continue
		}
		state, _ := attribute(article, "data-gallery-state")
		size, _ := attribute(article, "data-gallery-size")
		checked := state == "on" || state == "on-disabled"
		disabled := state == "off-disabled" || state == "on-disabled"
		ariaChecked, _ := attribute(toggle, "aria-checked")
		_, hasChecked := attribute(toggle, "checked")
		_, hasDisabled := attribute(toggle, "disabled")
		wantAriaChecked := "false"
		if checked {
			wantAriaChecked = "true"
		}
		key := size + "/" + state
		seenToggleCases[key] = true
		if ariaChecked != wantAriaChecked || hasChecked != checked || hasDisabled != disabled {
			t.Errorf("gallery toggle %s state aria-checked=%q checked=%t disabled=%t; want %q/%t/%t", key, ariaChecked, hasChecked, hasDisabled, wantAriaChecked, checked, disabled)
		}
	}
	for _, size := range []string{"default", "sm", "lg"} {
		for _, state := range []string{"off", "on", "focus", "off-disabled", "on-disabled"} {
			if !seenToggleCases[size+"/"+state] {
				t.Errorf("component gallery is missing switch state %s/%s", size, state)
			}
		}
	}
	if invalidCase == nil || readOnlyCase == nil {
		t.Fatal("component gallery is missing invalid or read-only input examples")
	}
	for _, tag := range []string{"input", "select", "textarea"} {
		controls := findElements(invalidCase, tag)
		if len(controls) != 1 {
			t.Errorf("invalid gallery case has %d %s controls, want one", len(controls), tag)
			continue
		}
		if value, ok := attribute(controls[0], "aria-invalid"); !ok || value != "true" {
			t.Errorf("invalid gallery %s aria-invalid = %q/%t, want true", tag, value, ok)
		}
		if _, ok := attribute(controls[0], "aria-describedby"); !ok {
			t.Errorf("invalid gallery %s is missing its error description", tag)
		}
	}
	if !hasDescendantRole(invalidCase, "alert") {
		t.Error("invalid gallery case is missing its visible error message")
	}
	for _, tag := range []string{"input", "select", "textarea"} {
		controls := findElements(readOnlyCase, tag)
		if len(controls) != 1 {
			t.Errorf("read-only gallery case has %d %s controls, want one", len(controls), tag)
			continue
		}
		if tag == "select" {
			if value, ok := attribute(controls[0], "aria-readonly"); !ok || value != "true" {
				t.Errorf("read-only gallery select aria-readonly = %q/%t, want true", value, ok)
			}
			continue
		}
		if _, ok := attribute(controls[0], "readonly"); !ok {
			t.Errorf("read-only gallery %s is missing readonly", tag)
		}
	}
}

func hasDescendantRole(node *html.Node, role string) bool {
	if value, ok := attribute(node, "role"); ok && value == role {
		return true
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if hasDescendantRole(child, role) {
			return true
		}
	}
	return false
}

func TestStaticJavaScriptUsesDataAttributesForComponentHooks(t *testing.T) {
	script, err := EmbeddedFiles.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	selectorCalls := regexp.MustCompile(`(?:querySelector(?:All)?|closest)\(\s*['"]([^'"]+)['"]`)
	classSelector := regexp.MustCompile(`(?:^|[\s>+~])\.[A-Za-z_-]`)
	for _, match := range selectorCalls.FindAllSubmatch(script, -1) {
		selector := string(match[1])
		if classSelector.MatchString(selector) {
			t.Errorf("JavaScript selector %q uses a class hook; use a data-js-* attribute", selector)
		}
	}
}

func TestSharedToastCSSProvidesNoJavaScriptFlashFallback(t *testing.T) {
	style, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	for _, required := range []string{
		".toast[data-js-flash-toast] { animation: toastAutoFade",
		`.toast[data-js-flash-toast]:where(body[data-toast-duration="0"] *) { animation: none; }`,
		"@keyframes toastAutoFade",
	} {
		if !strings.Contains(string(style), required) {
			t.Errorf("shared toast CSS is missing flash fallback rule %q", required)
		}
	}
	script, err := EmbeddedFiles.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read application script: %v", err)
	}
	for _, required := range []string{
		"function showToast(message, type = 'info')",
		"function dismissToast(id)",
		"function dismissAllToasts()",
		"container.querySelectorAll('[data-js-toast]:not([data-js-toast-removing])').length < 5",
		"state.remaining = Math.max(0, state.deadline - Date.now())",
		"event.key === 'Escape'",
	} {
		if !strings.Contains(string(script), required) {
			t.Errorf("shared toast JavaScript is missing behavior %q", required)
		}
	}
}

func TestSubmitLoadingEnhancementKeepsNativeFormsAndStableButtonWidth(t *testing.T) {
	style, err := EmbeddedFiles.ReadFile("static/css/components.css")
	if err != nil {
		t.Fatalf("read component stylesheet: %v", err)
	}
	script, err := EmbeddedFiles.ReadFile("static/js/app.js")
	if err != nil {
		t.Fatalf("read application script: %v", err)
	}
	for _, required := range []string{
		`.btn[data-js-submit-button] { display: inline-grid`,
		`[data-js-submit-label],`,
		`grid-area: submit-label;`,
		`.btn[data-js-submit-button][aria-busy="true"] > [data-js-submit-loading] { visibility: visible; }`,
		`.btn-icon[data-js-submit-button][aria-busy="true"]::after`,
	} {
		if !strings.Contains(string(style), required) {
			t.Errorf("submit loading CSS is missing stable-width rule %q", required)
		}
	}
	for _, required := range []string{
		`event.submitter instanceof HTMLButtonElement`,
		`button.disabled = true;`,
		`button.setAttribute('aria-busy', 'true');`,
		`window.addEventListener('pageshow', resetSubmitButtons);`,
	} {
		if !strings.Contains(string(script), required) {
			t.Errorf("submit loading JavaScript is missing lifecycle behavior %q", required)
		}
	}
}

func assertJavaScriptHooksHaveDataAttributes(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	for _, element := range findElements(root, "button") {
		_, hasCopyData := attribute(element, "data-copy")
		_, hasClipboardTarget := attribute(element, "data-clipboard-target")
		if hasClass(element, "copy-btn") || hasCopyData || hasClipboardTarget {
			if _, ok := attribute(element, "data-js-copy"); !ok {
				t.Errorf("%s copy control is missing data-js-copy", pagePath)
			}
		}
	}
	for _, form := range findElements(root, "form") {
		if hasClass(form, "theme-toggle-form") {
			if _, ok := attribute(form, "data-js-theme-toggle"); !ok {
				t.Errorf("%s theme toggle is missing data-js-theme-toggle", pagePath)
			}
		}
	}
}

func assertSubmitButtonConformance(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	if pagePath == "/debug/components" {
		return
	}
	for _, form := range findElements(root, "form") {
		if method, _ := attribute(form, "method"); method == "dialog" {
			continue
		}
		for _, button := range findElements(form, "button") {
			buttonType, _ := attribute(button, "type")
			if buttonType != "submit" {
				continue
			}
			if _, ok := attribute(button, "data-js-submit-button"); !ok {
				t.Errorf("%s server form submit button is missing data-js-submit-button", pagePath)
				continue
			}
			if busy, _ := attribute(button, "aria-busy"); busy != "false" {
				t.Errorf("%s submit button initial aria-busy = %q, want false", pagePath, busy)
			}
			if len(findElements(button, "span")) < 2 {
				t.Errorf("%s submit button must reserve its normal and loading labels", pagePath)
				continue
			}
			labels := findElementsWithAttribute(button, "data-js-submit-label")
			loading := findElementsWithAttribute(button, "data-js-submit-loading")
			if len(labels) != 1 || len(loading) != 1 {
				t.Errorf("%s submit button has %d normal and %d loading labels, want one each", pagePath, len(labels), len(loading))
				continue
			}
			if hidden, _ := attribute(loading[0], "aria-hidden"); hidden != "true" {
				t.Errorf("%s submit loading label aria-hidden = %q, want true before submission", pagePath, hidden)
			}
			if strings.TrimSpace(textContent(loading[0])) == "" {
				t.Errorf("%s submit loading label is empty", pagePath)
			}
		}
	}
}

func TestPreferencesFormAndResetPopoverWorkWithoutJavaScript(t *testing.T) {
	router := newTestRouter(t)
	router.GET("/server/preferences", ServePreferences)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/server/preferences", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /server/preferences = %d", response.Code)
	}
	document, err := html.Parse(strings.NewReader(response.Body.String()))
	if err != nil {
		t.Fatalf("parse preferences page: %v", err)
	}
	var form *html.Node
	for _, candidate := range findElements(document, "form") {
		action, _ := attribute(candidate, "action")
		if action == "/server/preferences" {
			if form != nil {
				t.Fatal("preferences page rendered more than one settings form")
			}
			form = candidate
		}
	}
	if form == nil {
		t.Fatal("preferences page did not render its canonical settings form")
	}
	method, _ := attribute(form, "method")
	if !strings.EqualFold(method, http.MethodPost) || !firstFormFieldIsCSRF(form) {
		t.Fatal("preferences form must POST with csrf_token as its first field")
	}
	buttons := findElements(form, "button")
	if len(buttons) != 4 {
		t.Fatalf("preferences form has %d buttons, want Save, Reset, and the two popover controls", len(buttons))
	}
	var popover *html.Node
	for _, element := range findElements(form, "div") {
		if _, ok := attribute(element, "popover"); ok {
			popover = element
			break
		}
	}
	if popover == nil || countElements(popover, "button") != 2 || !strings.Contains(textContent(popover), "Reset clears this site's theme and language cookies") {
		t.Fatal("reset warning and native popover controls are missing")
	}
	resetTrigger, resetConfirm, dismissControl := false, false, false
	for _, button := range buttons {
		typeValue, _ := attribute(button, "type")
		name, _ := attribute(button, "name")
		value, _ := attribute(button, "value")
		popoverTarget, _ := attribute(button, "popovertarget")
		popoverAction, _ := attribute(button, "popovertargetaction")
		resetTrigger = resetTrigger || typeValue == "button" && popoverTarget == "reset-preferences"
		resetConfirm = resetConfirm || typeValue == "submit" && name == "action" && value == "reset"
		dismissControl = dismissControl || typeValue == "button" && popoverTarget == "reset-preferences" && popoverAction == "hide"
	}
	if !resetTrigger || !resetConfirm || !dismissControl {
		t.Fatal("reset must use native popovertarget controls and submit action=reset")
	}
	var cancelLink bool
	for _, link := range findElements(form, "a") {
		href, _ := attribute(link, "href")
		cancelLink = cancelLink || href == "/server/preferences"
	}
	if !cancelLink {
		t.Fatal("Cancel must be a no-write link to the preferences page")
	}
}

func TestServerPageJSONMirrorsUseDocumentedSchemas(t *testing.T) {
	previousContactEnabled := contactEnabled
	SetContactEnabled(true)
	t.Cleanup(func() { SetContactEnabled(previousContactEnabled) })
	for _, test := range []struct {
		page string
		keys []string
	}{
		{page: "about", keys: []string{"title", "content", "format"}},
		{page: "help", keys: []string{"title", "content", "format", "pages"}},
		{page: "help/mcp", keys: []string{"enabled", "url", "aliases", "auth", "tools", "project"}},
		{page: "contact", keys: []string{"fields", "captcha", "form_token", "types", "security_url", "abuse_email"}},
		{page: "terms", keys: []string{"title", "content", "format"}},
		{page: "dpo", keys: []string{"name", "email", "privacy_url"}},
		{page: "security", keys: []string{"contacts", "expires", "pgp", "policy_url", "thanks_url"}},
		{page: "security/policy", keys: []string{"policy"}},
		{page: "security/thanks", keys: []string{"entries"}},
	} {
		t.Run(test.page, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/api/v1/server/"+test.page, nil)
			context := &RequestContext{Writer: response}
			context.Request = request
			ServeServerInfoJSON(context)

			var envelope struct {
				OK   bool           `json:"ok"`
				Data map[string]any `json:"data"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
				t.Fatalf("decode page mirror: %v", err)
			}
			if response.Code != http.StatusOK || !envelope.OK {
				t.Fatalf("page mirror status/envelope = %d/%t", response.Code, envelope.OK)
			}
			for _, key := range test.keys {
				if _, ok := envelope.Data[key]; !ok {
					t.Errorf("page mirror is missing %q", key)
				}
			}
			expectedFields := len(test.keys)
			if test.page == "security" && contactEnabled {
				expectedFields++
			}
			if len(envelope.Data) != expectedFields {
				t.Errorf("%s page mirror has undocumented fields: %#v", test.page, envelope.Data)
			}
			if test.page == "security" {
				_, hasReportURL := envelope.Data["report_url"]
				if hasReportURL != contactEnabled {
					t.Errorf("security report_url presence = %t, contact enabled = %t", hasReportURL, contactEnabled)
				}
			}
			if test.page == "security/thanks" {
				entries, ok := envelope.Data["entries"].([]any)
				if !ok || len(entries) != 0 {
					t.Fatalf("empty security acknowledgments = %#v, want an empty array", envelope.Data["entries"])
				}
			}
		})
	}
}

func TestHealthCheckLabelsUseStableKeysAndLocalizedFallback(t *testing.T) {
	if got := healthCheckLabel("en", "database", "Database"); got != "Database" {
		t.Fatalf("database label = %q", got)
	}
	if got := healthCheckLabel("fr", "dataset_custom", ""); got != "Vérification : dataset_custom" {
		t.Fatalf("unknown French check label = %q", got)
	}
}

func TestHealthCheckLabelsUseRegisteredKindTranslations(t *testing.T) {
	original := health.Registrations()
	t.Cleanup(func() {
		if err := health.Replace(original); err != nil {
			t.Errorf("restore health registry: %v", err)
		}
	})
	if err := health.Replace(nil); err != nil {
		t.Fatal(err)
	}
	if err := health.Register("blocklist_ads", false, func() string { return "ok" }); err != nil {
		t.Fatal(err)
	}
	for _, language := range []string{"en", "ar", "de", "es", "fr", "it"} {
		if got, want := healthCheckLabel(language, "blocklist_ads", ""), i18n.TranslateFormat(language, "health.check_kind.blocklist", map[string]string{"id": "ads"}); got != want {
			t.Errorf("%s blocklist label = %q, want %q", language, got, want)
		}
	}
	if got := healthCheckLabel("en", "geoip_country", ""); got != i18n.T("en", "health.check.geoip_country") {
		t.Fatalf("explicit check translation = %q", got)
	}
}

func assertExamplePageConformance(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	assertContainer := func() {
		containers := make([]*html.Node, 0, 1)
		for _, node := range findElementsWithAttribute(root, "class") {
			if hasClass(node, "container-lg") {
				containers = append(containers, node)
			}
		}
		if len(containers) != 1 {
			t.Errorf("%s has %d container-lg blocks, want one", pagePath, len(containers))
		}
	}
	switch pagePath {
	case "/browse", "/search", "/categories/general":
		assertContainer()
		var filterForm, resetLink *html.Node
		for _, form := range findElements(root, "form") {
			if hasClass(form, "search-form") {
				if filterForm != nil {
					t.Errorf("%s has more than one filter form", pagePath)
				}
				filterForm = form
			}
		}
		if filterForm == nil {
			t.Errorf("%s is missing its shared GET filter form", pagePath)
		} else {
			filterBars := 0
			for _, node := range findElementsWithAttribute(filterForm, "class") {
				if hasClass(node, "filter-bar") {
					filterBars++
				}
			}
			if filterBars != 1 {
				t.Errorf("%s has %d shared filter bars, want one", pagePath, filterBars)
			}
			method, _ := attribute(filterForm, "method")
			wantAction := "/browse"
			if pagePath == "/search" {
				wantAction = "/search"
			}
			action, _ := attribute(filterForm, "action")
			if method != "get" || action != wantAction {
				t.Errorf("%s filter form method/action = %q/%q, want get/%q", pagePath, method, action, wantAction)
			}
		}
		details := findElements(root, "details")
		if len(details) != 1 || !hasClass(details[0], "filter-bar-toggle") {
			t.Errorf("%s has %d filter disclosure details, want one filter-bar-toggle", pagePath, len(details))
		} else if _, open := attribute(details[0], "open"); open {
			t.Errorf("%s filter-bar-toggle must render closed for a fresh mobile view", pagePath)
		}
		categoryControls := 0
		for _, selectNode := range findElements(root, "select") {
			if id, _ := attribute(selectNode, "id"); id == "joke-category" {
				categoryControls++
			}
		}
		if categoryControls != 1 {
			t.Errorf("%s has %d category filter controls, want one", pagePath, categoryControls)
		}
		applyButtons := 0
		if filterForm != nil {
			for _, button := range findElements(filterForm, "button") {
				if hasClass(button, "btn-primary") {
					applyButtons++
				}
			}
		}
		if applyButtons != 1 {
			t.Errorf("%s has %d filter Apply controls, want one", pagePath, applyButtons)
		}
		wantReset := "/browse"
		if pagePath == "/search" {
			wantReset = "/search"
		}
		for _, link := range findElements(root, "a") {
			if hasClass(link, "btn-ghost") {
				if href, _ := attribute(link, "href"); href == wantReset {
					resetLink = link
				}
			}
		}
		if resetLink == nil {
			t.Errorf("%s is missing the bare-URL reset link", pagePath)
		} else if href, _ := attribute(resetLink, "href"); href != wantReset {
			t.Errorf("%s reset link = %q, want bare URL %q", pagePath, href, wantReset)
		}
		resultLists := 0
		for _, list := range findElements(root, "ol") {
			if hasClass(list, "result-list") && hasClass(list, "result-list--grid") {
				resultLists++
			}
		}
		if resultLists != 1 {
			t.Errorf("%s has %d responsive result lists, want one", pagePath, resultLists)
		}
		statusCount := 0
		mains := findElements(root, "main")
		if len(mains) == 1 {
			for _, node := range findElementsWithAttribute(mains[0], "role") {
				role, _ := attribute(node, "role")
				if role == "status" {
					statusCount++
				}
			}
		}
		if statusCount != 1 {
			t.Errorf("%s has %d announced result counts, want one", pagePath, statusCount)
		}
		if pagePath == "/categories/general" {
			activeTags := 0
			for _, node := range findElementsWithAttribute(root, "class") {
				if hasClass(node, "tag--removable") {
					activeTags++
				}
			}
			if activeTags != 1 {
				t.Errorf("%s has %d active removable filter tags, want category only", pagePath, activeTags)
			}
		}
	case "/categories":
		assertContainer()
		found := false
		for _, list := range findElements(root, "ul") {
			if hasClass(list, "category-list") && hasClass(list, "result-list--grid") {
				found = true
			}
		}
		if !found {
			t.Error("/categories is missing its responsive result grid")
		}
	case "/jokes/11111111-1111-4111-8111-111111111111":
		assertContainer()
		grids, asides, mains := 0, 0, 0
		for _, node := range findElementsWithAttribute(root, "class") {
			if hasClass(node, "page-grid--aside") {
				grids++
			}
			if hasClass(node, "page-grid-aside") {
				asides++
			}
			if hasClass(node, "page-grid-main") {
				mains++
			}
		}
		if grids != 1 || asides != 1 || mains != 1 {
			t.Errorf("joke detail grid/main/aside = %d/%d/%d, want one each", grids, mains, asides)
		}
	case "/server/about":
		headings := findElements(root, "h1")
		if len(headings) != 1 || strings.TrimSpace(textContent(headings[0])) != "About" {
			t.Errorf("about page heading = %q, want one About heading", pageHeading(headings))
		}
		aboutArticles := 0
		for _, article := range findElements(root, "article") {
			if hasClass(article, "about-page") {
				aboutArticles++
			}
		}
		if aboutArticles != 1 {
			t.Errorf("about page has %d about-page articles, want one", aboutArticles)
		}
	case "/server/privacy":
		noSaleNotice, summaryGrid, privacyArticles, alertCards := false, false, 0, 0
		for _, node := range findElementsWithAttribute(root, "id") {
			if id, _ := attribute(node, "id"); id == "ccpa-notice" {
				noSaleNotice = true
			}
		}
		for _, node := range findElementsWithAttribute(root, "class") {
			if node.Data == "article" && hasClass(node, "privacy-policy") {
				privacyArticles++
			}
			if hasClass(node, "key-points") && hasClass(node, "grid") {
				summaryGrid = true
			}
			if hasClass(node, "key-point") && hasClass(node, "alert") {
				alertCards++
			}
		}
		if !noSaleNotice || !summaryGrid || privacyArticles != 1 || alertCards != 3 {
			t.Errorf("privacy example no-sale/grid/article/alert-card state = %t/%t/%d/%d, want true/true/1/3", noSaleNotice, summaryGrid, privacyArticles, alertCards)
		}
	}
}

func pageHeading(headings []*html.Node) string {
	if len(headings) == 0 {
		return ""
	}
	return strings.TrimSpace(textContent(headings[0]))
}

func assertPageConformance(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	toastContainers := make([]*html.Node, 0, 1)
	for _, element := range findElements(root, "div") {
		if id, _ := attribute(element, "id"); id == "toast-container" {
			toastContainers = append(toastContainers, element)
		}
	}
	if len(toastContainers) != 1 {
		t.Errorf("%s renders %d toast containers, want exactly one shared container", pagePath, len(toastContainers))
	} else if label, _ := attribute(toastContainers[0], "aria-label"); strings.TrimSpace(label) == "" {
		t.Errorf("%s shared toast container has no accessible label", pagePath)
	}
	for _, svg := range findElements(root, "svg") {
		if !hasClass(svg, "icon") && !hasClass(svg, "icon-sm") && !hasClass(svg, "icon-lg") && !hasClass(svg, "icon-xl") && !hasClass(svg, "icon-hero") && !hasClass(svg, "illustration") {
			t.Errorf("%s has an SVG without a cataloged size role", pagePath)
		}
		if hidden, _ := attribute(svg, "aria-hidden"); hidden == "true" {
			if focusable, _ := attribute(svg, "focusable"); focusable != "false" {
				t.Errorf("%s decorative SVG is missing focusable=false", pagePath)
			}
		} else {
			role, _ := attribute(svg, "role")
			label, hasLabel := attribute(svg, "aria-label")
			if role != "img" || !hasLabel || strings.TrimSpace(label) == "" {
				t.Errorf("%s meaningful SVG must have role=img and an accessible name", pagePath)
			}
		}
	}
	htmlElement := findElement(root, "html")
	if htmlElement == nil || (!hasClass(htmlElement, "theme-dark") && !hasClass(htmlElement, "theme-light") && !hasClass(htmlElement, "theme-auto")) {
		t.Errorf("%s must render its resolved theme class on the html element", pagePath)
	}
	mainCount, h1Count, pageTitleCount := 0, 0, 0
	previousHeadingLevel := 0
	breadcrumbLinks := 0
	documentOrder := 0
	breadcrumbOrder, titleOrder := 0, 0
	cards := make([]*html.Node, 0)
	controls := make([]*html.Node, 0)
	controlIDs := make(map[string]bool)
	allIDs := make(map[string]bool)
	forLabels := make(map[string]bool)
	var visit func(*html.Node, bool, bool, bool)
	visit = func(node *html.Node, insideTableWrapper, insideLabel, insideFormGroup bool) {
		if node.Type == html.ElementNode {
			documentOrder++
			if id, ok := attribute(node, "id"); ok && id != "" {
				allIDs[id] = true
			}
			switch node.Data {
			case "main":
				mainCount++
				classes, _ := attribute(node, "class")
				hasPageHook := false
				for _, className := range strings.Fields(classes) {
					if strings.HasPrefix(className, "page-") {
						hasPageHook = true
						break
					}
				}
				if !hasPageHook {
					t.Errorf("%s main element is missing its page hook class", pagePath)
				}
			case "h1":
				h1Count++
				titleOrder = documentOrder
				if hasClass(node, "page-title") {
					pageTitleCount++
				}
			case "h2":
				if strings.HasPrefix(pagePath, "/server/") {
					insideCard := false
					for ancestor := node.Parent; ancestor != nil; ancestor = ancestor.Parent {
						if hasClass(ancestor, "section-card") {
							insideCard = true
							break
						}
					}
					if !insideCard {
						t.Errorf("%s has an h2 outside a labelled section card", pagePath)
					}
				}
			case "label":
				insideLabel = true
			case "table":
				if !insideTableWrapper {
					t.Errorf("%s has a table outside .table-wrapper", pagePath)
				}
				if !hasDescendant(node, "thead") {
					t.Errorf("%s has a table without thead", pagePath)
				}
			case "img":
				if _, ok := attribute(node, "alt"); !ok {
					t.Errorf("%s has an image without alt", pagePath)
				}
			case "style":
				t.Errorf("%s contains a style element", pagePath)
			case "script":
				if _, external := attribute(node, "src"); !external && strings.TrimSpace(textContent(node)) != "" {
					typeValue, _ := attribute(node, "type")
					if typeValue != "application/ld+json" {
						t.Errorf("%s contains executable inline script", pagePath)
					}
				}
			}
			if len(node.Data) == 2 && node.Data[0] == 'h' && node.Data[1] >= '1' && node.Data[1] <= '6' {
				level := int(node.Data[1] - '0')
				if previousHeadingLevel != 0 && level > previousHeadingLevel+1 {
					t.Errorf("%s skips heading level from h%d to h%d", pagePath, previousHeadingLevel, level)
				}
				previousHeadingLevel = level
			}
			if hasClass(node, "section-card") {
				cards = append(cards, node)
			}
			if node.Data == "div" && hasClass(node, "table-wrapper") {
				insideTableWrapper = true
			}
			if hasClass(node, "form-group") {
				insideFormGroup = true
			}
			if node.Data == "label" {
				if target, ok := attribute(node, "for"); ok {
					forLabels[target] = true
				}
			}
			if node.Data == "nav" && hasClass(node, "breadcrumb") {
				breadcrumbLinks += countElements(node, "a")
				breadcrumbOrder = documentOrder
			}
			for _, attr := range node.Attr {
				if strings.HasPrefix(strings.ToLower(attr.Key), "on") {
					t.Errorf("%s has inline event handler %s", pagePath, attr.Key)
				}
				if attr.Key == "style" {
					t.Errorf("%s has inline style attribute", pagePath)
				}
			}
			if node.Data == "form" {
				method, _ := attribute(node, "method")
				if pagePath != "/debug/components" && strings.EqualFold(method, http.MethodPost) && !firstFormFieldIsCSRF(node) {
					t.Errorf("%s has POST form without csrf_token as its first field", pagePath)
				}
			}
			if node.Data == "input" || node.Data == "select" || node.Data == "textarea" {
				typeValue, _ := attribute(node, "type")
				if node.Data != "input" || typeValue != "hidden" {
					id, _ := attribute(node, "id")
					controls = append(controls, node)
					if strings.HasPrefix(pagePath, "/server/") && id != "nav-toggle" {
						if !insideFormGroup {
							t.Errorf("%s has a form control outside .form-group", pagePath)
						}
						if node.Data != "input" || (typeValue != "checkbox" && typeValue != "radio") {
							if !hasClass(node, "input") {
								t.Errorf("%s has a form control without .input", pagePath)
							}
						}
					}
					if insideLabel {
						controlIDs["labelled:"+id] = true
					}
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child, insideTableWrapper, insideLabel, insideFormGroup)
		}
	}
	visit(root, false, false, false)
	if mainCount != 1 {
		t.Errorf("%s has %d main elements, want one", pagePath, mainCount)
	}
	if h1Count != 1 {
		t.Errorf("%s has %d h1 elements, want one", pagePath, h1Count)
	}
	if pageTitleCount != 1 {
		t.Errorf("%s has %d h1.page-title elements, want one", pagePath, pageTitleCount)
	}
	lastUpdateRows := make([]*html.Node, 0, 1)
	for _, paragraph := range findElements(root, "p") {
		if hasClass(paragraph, "footer-last-update") {
			lastUpdateRows = append(lastUpdateRows, paragraph)
		}
	}
	if len(lastUpdateRows) != 1 {
		t.Errorf("%s has %d footer build timestamp rows, want one", pagePath, len(lastUpdateRows))
	} else {
		links := findElements(lastUpdateRows[0], "a")
		times := findElements(lastUpdateRows[0], "time")
		if len(links) != 1 || len(times) != 1 {
			t.Errorf("%s footer build timestamp must be one linked time element", pagePath)
		} else {
			if href, _ := attribute(links[0], "href"); href != "/server/healthz" {
				t.Errorf("%s footer build timestamp links to %q, want /server/healthz", pagePath, href)
			}
			if datetime, _ := attribute(times[0], "datetime"); datetime == "" || strings.TrimSpace(textContent(times[0])) == "" {
				t.Errorf("%s footer build timestamp has no machine or human-readable value", pagePath)
			}
		}
	}
	if strings.HasPrefix(pagePath, "/server/") {
		pageHeaders := findElements(root, "header")
		pageHeaderCount, pageLeadCount := 0, 0
		for _, header := range pageHeaders {
			if hasClass(header, "page-header") {
				pageHeaderCount++
			}
		}
		for _, paragraph := range findElements(root, "p") {
			if hasClass(paragraph, "page-lead") {
				pageLeadCount++
			}
		}
		if pageHeaderCount != 1 || pageLeadCount != 1 {
			t.Errorf("%s has %d page headers and %d page leads, want one each", pagePath, pageHeaderCount, pageLeadCount)
		}
		if breadcrumbLinks > 0 && (breadcrumbOrder == 0 || titleOrder == 0 || breadcrumbOrder >= titleOrder) {
			t.Errorf("%s breadcrumb must appear above its page title", pagePath)
		}
	}
	if strings.HasPrefix(pagePath, "/server/") || pagePath == "/missing" || pagePath == "/test-internal-error" || pagePath == "/debug/components" {
		main := findElement(root, "main")
		children := elementChildren(main)
		contentChildren := make([]*html.Node, 0, len(children))
		for _, child := range children {
			if child.Data != "script" {
				contentChildren = append(contentChildren, child)
			}
		}
		if len(contentChildren) != 1 || !hasClass(contentChildren[0], "container") {
			t.Errorf("%s main must contain one shared page container", pagePath)
		} else {
			widthModifiers := 0
			classValue, _ := attribute(contentChildren[0], "class")
			for _, class := range strings.Fields(classValue) {
				if class == "container-sm" || class == "container-md" || class == "container-lg" {
					widthModifiers++
				}
			}
			if widthModifiers != 1 {
				t.Errorf("%s page container has %d width modifiers, want exactly one", pagePath, widthModifiers)
			}
		}
	}
	for _, control := range controls {
		id, _ := attribute(control, "id")
		ariaLabel, _ := attribute(control, "aria-label")
		ariaLabelledBy, _ := attribute(control, "aria-labelledby")
		_, insideLabel := controlIDs["labelled:"+id]
		_, explicitLabel := forLabels[id]
		labelledByValid := ariaLabelledBy != "" && hasIDs(allIDs, strings.Fields(ariaLabelledBy))
		if ariaLabel == "" && !insideLabel && !explicitLabel && !labelledByValid {
			t.Errorf("%s contains a form control without an associated label", pagePath)
		}
	}
	for _, card := range cards {
		if card.Data != "section" {
			t.Errorf("%s uses .section-card on <%s>, want a section element", pagePath, card.Data)
		}
		headings := findElements(card, "h2")
		label, labelled := attribute(card, "aria-labelledby")
		if len(headings) != 1 {
			t.Errorf("%s section card has %d h2 elements, want exactly one", pagePath, len(headings))
		} else if headingID, ok := attribute(headings[0], "id"); !labelled || !ok || label != headingID {
			t.Errorf("%s section card is not labelled by its h2", pagePath)
		}
		if hasDescendantClass(card, "section-card") {
			t.Errorf("%s contains a section card nested inside another card", pagePath)
		}
	}
	needsBreadcrumb := strings.HasPrefix(pagePath, "/server/preferences/") || strings.HasPrefix(pagePath, "/server/help/")
	if needsBreadcrumb && breadcrumbLinks != 1 {
		t.Errorf("%s has %d breadcrumb links, want one", pagePath, breadcrumbLinks)
	}
	if !needsBreadcrumb && breadcrumbLinks != 0 {
		t.Errorf("%s is a hub or public page with %d breadcrumb links", pagePath, breadcrumbLinks)
	}
	if needsBreadcrumb {
		wantHub := "/server/preferences"
		if strings.HasPrefix(pagePath, "/server/help/") {
			wantHub = "/server/help"
		}
		for _, breadcrumb := range findElements(root, "nav") {
			if !hasClass(breadcrumb, "breadcrumb") {
				continue
			}
			links := findElements(breadcrumb, "a")
			if len(links) == 1 {
				if href, _ := attribute(links[0], "href"); href != wantHub {
					t.Errorf("%s breadcrumb target = %q, want %q", pagePath, href, wantHub)
				}
			}
		}
	}
	body := findElement(root, "body")
	focusable := focusableElements(body)
	if len(focusable) < 2 || !hasClass(focusable[0], "skip-link") || !hasClass(focusable[1], "skip-link") {
		t.Errorf("%s does not begin with the two skip links", pagePath)
	} else {
		first, _ := attribute(focusable[0], "href")
		second, _ := attribute(focusable[1], "href")
		if first != "#main-content" || second != "#site-navigation" {
			t.Errorf("%s skip-link targets = %q, %q", pagePath, first, second)
		}
	}
}

func assertHeaderConformance(t *testing.T, root *html.Node, pagePath string) {
	t.Helper()
	headers := findElements(root, "header")
	siteHeaders := make([]*html.Node, 0, 1)
	for _, header := range headers {
		if hasClass(header, "site-header") {
			if pagePath == "/debug/components" {
				insideMain := false
				for ancestor := header.Parent; ancestor != nil; ancestor = ancestor.Parent {
					if ancestor.Data == "main" {
						insideMain = true
						break
					}
				}
				if insideMain {
					continue
				}
			}
			siteHeaders = append(siteHeaders, header)
		}
	}
	if len(siteHeaders) != 1 {
		t.Errorf("%s has %d shared site headers, want one", pagePath, len(siteHeaders))
		return
	}
	navToggles := findElements(root, "input")
	for _, toggle := range navToggles {
		id, _ := attribute(toggle, "id")
		if id != "nav-toggle" {
			continue
		}
		attributes := make(map[string]bool, len(toggle.Attr))
		for _, attr := range toggle.Attr {
			attributes[attr.Key] = true
		}
		for _, name := range []string{"type", "id", "class", "aria-label"} {
			if !attributes[name] {
				t.Errorf("%s navigation checkbox is missing required %s attribute", pagePath, name)
			}
		}
		if len(attributes) != 4 {
			t.Errorf("%s navigation checkbox has attributes %v, want only type, id, class, and aria-label", pagePath, attributes)
		}
		if got, _ := attribute(toggle, "type"); got != "checkbox" {
			t.Errorf("%s navigation checkbox type = %q, want checkbox", pagePath, got)
		}
	}
	containers := elementChildren(siteHeaders[0])
	if len(containers) != 1 || !hasClass(containers[0], "container") {
		t.Errorf("%s header must contain only its shared container", pagePath)
		return
	}
	items := elementChildren(containers[0])
	if len(items) != 4 || !hasClass(items[0], "logo") || items[1].Data != "nav" || !hasClass(items[1], "nav-links") || items[2].Data != "label" || !hasClass(items[2], "mobile-menu-toggle") || !hasClass(items[3], "site-header-actions") {
		t.Errorf("%s header elements do not match the shared brand, nav, menu toggle, and actions order", pagePath)
		return
	}
	brands := findElements(items[0], "a")
	if len(brands) != 1 {
		t.Errorf("%s header has %d brand links, want one", pagePath, len(brands))
	} else if href, _ := attribute(brands[0], "href"); href != "/" {
		t.Errorf("%s brand link target = %q, want /", pagePath, href)
	}
	brandImages := findElements(items[0], "img")
	if len(brandImages) != 1 {
		t.Errorf("%s brand has %d logos, want one", pagePath, len(brandImages))
	} else if alt, _ := attribute(brandImages[0], "alt"); alt != "Jokes API" {
		t.Errorf("%s brand logo alt = %q, want application name", pagePath, alt)
	}
	navLinks := findElements(items[1], "a")
	if len(navLinks) != 4 {
		t.Errorf("%s application nav has %d links, want four project sections", pagePath, len(navLinks))
	}
	if direct := elementChildren(items[1]); len(direct) != len(navLinks) {
		t.Errorf("%s application nav contains non-link or nested menu elements", pagePath)
	}
	pageURL, _ := url.Parse(pagePath)
	expectedActive := ""
	switch {
	case pageURL.Path == "/":
		expectedActive = "/"
	case pageURL.Path == "/browse" || pageURL.Path == "/search" || strings.HasPrefix(pageURL.Path, "/categories/"):
		expectedActive = "/browse"
	case pageURL.Path == "/random":
		expectedActive = "/random"
	case pageURL.Path == "/categories":
		expectedActive = "/categories"
	}
	currentCount := 0
	for _, link := range navLinks {
		if parent := findAncestor(link, "nav"); parent != items[1] {
			t.Errorf("%s application nav contains a non-direct link", pagePath)
		}
		href, _ := attribute(link, "href")
		_, current := attribute(link, "aria-current")
		if current {
			currentCount++
		}
		if href == expectedActive && expectedActive != "" {
			if !current {
				t.Errorf("%s current section link %q lacks aria-current", pagePath, href)
			}
		} else if current {
			t.Errorf("%s non-current nav link %q is marked current", pagePath, href)
		}
	}
	if expectedActive != "" && currentCount != 1 {
		t.Errorf("%s has %d current nav links, want one", pagePath, currentCount)
	}
	preferencesPage := pageURL.Path == "/server/preferences"
	forms := findElements(items[3], "form")
	wantForms := 1
	if preferencesPage {
		wantForms = 0
	}
	if len(forms) != wantForms {
		t.Errorf("%s header has %d theme-toggle forms, want %d", pagePath, len(forms), wantForms)
	}
	if len(findElements(items[3], "a")) != 1 {
		t.Errorf("%s header actions must contain exactly one preferences link", pagePath)
	}
	actions := elementChildren(items[3])
	if preferencesPage {
		if len(actions) != 1 || actions[0].Data != "a" {
			t.Errorf("%s header actions must contain only the preferences link", pagePath)
		}
	} else if len(actions) != 2 || actions[0].Data != "a" || actions[1].Data != "form" {
		t.Errorf("%s header actions do not contain only preferences followed by the theme form", pagePath)
	}
	if len(forms) == 1 {
		method, _ := attribute(forms[0], "method")
		if !strings.EqualFold(method, http.MethodPost) {
			t.Errorf("%s theme control method = %q, want POST", pagePath, method)
		}
		if !hasDescendantInput(forms[0], "theme") {
			t.Errorf("%s theme form has no server-computed next-theme field", pagePath)
		}
	}
}

func assertInternalLinksResolve(t *testing.T, root *html.Node, routePatterns []string, pagePath string) {
	t.Helper()
	ids := make(map[string]int)
	var collectIDs func(*html.Node)
	collectIDs = func(node *html.Node) {
		if id, ok := attribute(node, "id"); ok {
			ids[id]++
			if ids[id] > 1 {
				t.Errorf("%s repeats id %q", pagePath, id)
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			collectIDs(child)
		}
	}
	collectIDs(root)
	pageURL, err := url.Parse(pagePath)
	if err != nil {
		t.Fatalf("parse test page URL: %v", err)
	}
	var visit func(*html.Node)
	visit = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "a" {
			if href, ok := attribute(node, "href"); ok {
				link, parseErr := url.Parse(href)
				if parseErr != nil {
					t.Errorf("%s has invalid href %q", pagePath, href)
				} else if link.Scheme == "" && link.Host == "" {
					resolved := pageURL.ResolveReference(link)
					if link.Fragment != "" && resolved.Path == pageURL.Path && ids[link.Fragment] != 1 {
						t.Errorf("%s has fragment link %q resolving to %d elements, want one", pagePath, href, ids[link.Fragment])
					}
					if link.Path != "" && resolved.Path != "" && !hasGETRoute(routePatterns, resolved.Path) {
						t.Errorf("%s has unresolved internal link %q", pagePath, href)
					}
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(root)
}

func hasGETRoute(routePatterns []string, path string) bool {
	for _, pattern := range routePatterns {
		if routePatternMatches(pattern, path) {
			return true
		}
	}
	return false
}

func routePatternMatches(pattern, path string) bool {
	patternParts, pathParts := strings.Split(strings.Trim(pattern, "/"), "/"), strings.Split(strings.Trim(path, "/"), "/")
	if pattern == "/" || path == "/" {
		return pattern == path
	}
	for i, part := range patternParts {
		if strings.HasPrefix(part, "*") {
			return i < len(pathParts)
		}
		if i >= len(pathParts) {
			return false
		}
		isParameter := strings.HasPrefix(part, ":") || strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}")
		if !isParameter && part != pathParts[i] {
			return false
		}
	}
	return len(patternParts) == len(pathParts)
}

func elementChildren(node *html.Node) []*html.Node {
	var children []*html.Node
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode {
			children = append(children, child)
		}
	}
	return children
}

func findElements(node *html.Node, tag string) []*html.Node {
	var elements []*html.Node
	if node.Type == html.ElementNode && node.Data == tag {
		elements = append(elements, node)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		elements = append(elements, findElements(child, tag)...)
	}
	return elements
}

func findElementsWithAttribute(node *html.Node, name string) []*html.Node {
	var elements []*html.Node
	if node.Type == html.ElementNode {
		if _, ok := attribute(node, name); ok {
			elements = append(elements, node)
		}
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		elements = append(elements, findElementsWithAttribute(child, name)...)
	}
	return elements
}

func findAncestor(node *html.Node, tag string) *html.Node {
	for parent := node.Parent; parent != nil; parent = parent.Parent {
		if parent.Type == html.ElementNode && parent.Data == tag {
			return parent
		}
	}
	return nil
}

func hasIDs(ids map[string]bool, required []string) bool {
	if len(required) == 0 {
		return false
	}
	for _, id := range required {
		if !ids[id] {
			return false
		}
	}
	return true
}

func hasClass(node *html.Node, class string) bool {
	classes, _ := attribute(node, "class")
	for _, item := range strings.Fields(classes) {
		if item == class {
			return true
		}
	}
	return false
}

func countElements(node *html.Node, tag string) int {
	count := 0
	if node.Type == html.ElementNode && node.Data == tag {
		count++
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		count += countElements(child, tag)
	}
	return count
}

func findElement(node *html.Node, tag string) *html.Node {
	if node == nil {
		return nil
	}
	if node.Type == html.ElementNode && node.Data == tag {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findElement(child, tag); found != nil {
			return found
		}
	}
	return nil
}

func focusableElements(node *html.Node) []*html.Node {
	var found []*html.Node
	var visit func(*html.Node)
	visit = func(current *html.Node) {
		if current.Type == html.ElementNode {
			switch current.Data {
			case "a", "button", "select", "textarea":
				found = append(found, current)
			case "input":
				typeValue, _ := attribute(current, "type")
				if typeValue != "hidden" {
					found = append(found, current)
				}
			}
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			visit(child)
		}
	}
	visit(node)
	return found
}

func attribute(node *html.Node, name string) (string, bool) {
	for _, attr := range node.Attr {
		if attr.Key == name {
			return attr.Val, true
		}
	}
	return "", false
}

func hasDescendant(node *html.Node, tag string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == tag || hasDescendant(child, tag) {
			return true
		}
	}
	return false
}

func hasDescendantClass(node *html.Node, class string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && hasClass(child, class) || hasDescendantClass(child, class) {
			return true
		}
	}
	return false
}

func hasDescendantInput(node *html.Node, name string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.ElementNode && child.Data == "input" {
			if value, ok := attribute(child, "name"); ok && value == name {
				return true
			}
		}
		if hasDescendantInput(child, name) {
			return true
		}
	}
	return false
}

func firstFormFieldIsCSRF(form *html.Node) bool {
	for child := form.FirstChild; child != nil; child = child.NextSibling {
		if child.Type != html.ElementNode {
			continue
		}
		if child.Data != "input" {
			return false
		}
		name, ok := attribute(child, "name")
		return ok && name == "csrf_token"
	}
	return false
}

func textContent(node *html.Node) string {
	if node.Type == html.TextNode {
		return node.Data
	}
	var value strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		value.WriteString(textContent(child))
	}
	return value.String()
}
