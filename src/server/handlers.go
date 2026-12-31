package server

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	templatehtml "html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	commonformat "github.com/apimgr/jokes/src/common/format"
	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/common/i18n"
	"github.com/apimgr/jokes/src/common/outbound"
	"github.com/apimgr/jokes/src/common/units"
	"github.com/apimgr/jokes/src/common/urlutil"
	"github.com/apimgr/jokes/src/config"
	"github.com/apimgr/jokes/src/health"
	"github.com/apimgr/jokes/src/paths"
	"github.com/apimgr/jokes/src/pgp"
	models "github.com/apimgr/jokes/src/server/model"
	database "github.com/apimgr/jokes/src/server/store"
	"github.com/apimgr/jokes/src/token"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	xhtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

var (
	AssetVersion = "1.0.1"
	AssetStamp   = "1.0.1-dev"
)

func init() {
	_ = health.Register("data_jokes", true, func() string {
		if models.GetJokesCount() == 0 {
			return "error"
		}
		return "ok"
	})
}

const buildCookieName = "jokes_build"

var (
	mcpToolCatalog     []MCPToolInfo
	mcpProjectText     = ""
	pageContentMu      sync.RWMutex
	pageContent        = config.BrandingContentConfig{}
	helpPageContent    any
	announcementsMu    sync.RWMutex
	announcements      config.AnnouncementsConfig
	announcementID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	blockedContactLink = regexp.MustCompile(`(?i)href\s*=\s*("[^"]*/server/contact[^"]*"|'[^']*/server/contact[^']*')`)
	brandingIdentity   = struct{ Name, Tagline, Description string }{Name: "Jokes API", Tagline: "Curated jokes for web, API, and CLI.", Description: "A public, read-only jokes catalog and API with a companion command-line client."}
)

// SetBrandingIdentity installs the operator's public application identity.
func SetBrandingIdentity(name, tagline, description string) {
	pageContentMu.Lock()
	brandingIdentity.Name = strings.TrimSpace(name)
	brandingIdentity.Tagline = strings.TrimSpace(tagline)
	brandingIdentity.Description = strings.TrimSpace(description)
	if brandingIdentity.Name == "" {
		brandingIdentity.Name = "Jokes API"
	}
	if brandingIdentity.Tagline == "" {
		brandingIdentity.Tagline = "Curated jokes for web, API, and CLI."
	}
	if brandingIdentity.Description == "" {
		brandingIdentity.Description = "A public, read-only jokes catalog and API with a companion command-line client."
	}
	pageContentMu.Unlock()
	RefreshHealthSnapshot()
}

func currentBrandingIdentity() (name, tagline, description string) {
	pageContentMu.RLock()
	defer pageContentMu.RUnlock()
	return brandingIdentity.Name, brandingIdentity.Tagline, brandingIdentity.Description
}

func SetPageContentConfig(content config.BrandingContentConfig, help any) {
	pageContentMu.Lock()
	content.Header = clonePageContentEntry(content.Header)
	content.About = clonePageContentEntry(content.About)
	content.Privacy = clonePageContentEntry(content.Privacy)
	content.Terms = clonePageContentEntry(content.Terms)
	content.Footer = clonePageContentEntry(content.Footer)
	pageContent = content
	if values, ok := help.(map[string]any); ok {
		copyValues := make(map[string]any, len(values))
		for key, value := range values {
			copyValues[key] = value
		}
		help = copyValues
	}
	helpPageContent = help
	pageContentMu.Unlock()
}

func clonePageContentEntry(entry config.PageContentEntry) config.PageContentEntry {
	if values, ok := entry.Body.(map[string]any); ok {
		copyValues := make(map[string]any, len(values))
		for key, value := range values {
			copyValues[key] = value
		}
		entry.Body = copyValues
	}
	return entry
}

// OperatorHTML renders one configured branding body as sanitized HTML.
func OperatorHTML(request *http.Request, name string) templatehtml.HTML {
	pageContentMu.RLock()
	var entry config.PageContentEntry
	switch name {
	case "header":
		entry = pageContent.Header
	case "about":
		entry = pageContent.About
	case "privacy":
		entry = pageContent.Privacy
	case "terms":
		entry = pageContent.Terms
	case "footer":
		entry = pageContent.Footer
	}
	pageContentMu.RUnlock()
	body := localizedPageContent(entry.Body, request)
	if strings.TrimSpace(body) == "" || len(body) > 256*1024 {
		return ""
	}
	body = expandPageContentVariables(body, request, requestLanguage(request))
	format := strings.ToLower(strings.TrimSpace(entry.Format))
	if format == "" {
		format = "md"
	}
	if (name == "header" || name == "footer") && format != "html" {
		return ""
	}
	strict := name == "header" || name == "footer"
	if format == "txt" {
		body = plainTextHTML(body)
	}
	if format == "md" {
		body = renderPageMarkdown(body)
	}
	return templatehtml.HTML(sanitizeOperatorFragment(body, strict))
}

func expandPageContentVariables(body string, request *http.Request, language string) string {
	healthStateMu.RLock()
	buildDateValue := healthBuildDate
	features := healthFeatures
	healthStateMu.RUnlock()
	buildDate := ""
	if parsed, err := time.Parse(time.RFC3339, buildDateValue); err == nil {
		if request != nil {
			buildDate = i18n.FormatTime(request, parsed, language)
		} else {
			buildDate = i18n.FormatTimeInZone(parsed, language, i18n.ConfiguredServerTimezone())
		}
	}
	onionAddress := ""
	if features.Tor.Enabled && features.Tor.Running {
		onionAddress = features.Tor.Hostname
	}
	i2pAddress := ""
	if features.I2P.Enabled && features.I2P.Running {
		i2pAddress = features.I2P.Hostname
	}
	return strings.NewReplacer(
		"{current_year}", strconv.Itoa(i18n.TimeInRequestZone(request, time.Now()).Year()),
		"{project_name}", "jokes",
		"{project_org}", "apimgr",
		"{project_version}", AssetVersion,
		"{build_datetime}", buildDate,
		"{onion_address}", onionAddress,
		"{i2p_address}", i2pAddress,
	).Replace(body)
}

func configuredHelpHTML(request *http.Request) templatehtml.HTML {
	pageContentMu.RLock()
	content := localizedPageContent(helpPageContent, request)
	pageContentMu.RUnlock()
	if strings.TrimSpace(content) == "" {
		return ""
	}
	content = expandPageContentVariables(content, request, requestLanguage(request))
	return templatehtml.HTML(sanitizeOperatorFragment(renderPageMarkdown(content), false))
}

func renderConfiguredMarkdown(request *http.Request, language, source string) templatehtml.HTML {
	if strings.TrimSpace(source) == "" {
		return ""
	}
	return templatehtml.HTML(sanitizeOperatorFragment(renderPageMarkdown(expandPageContentVariables(source, request, language)), false))
}

func requestLanguage(request *http.Request) string {
	if request == nil {
		return "en"
	}
	return i18n.ResolveLanguage(request.URL.Query().Get("lang"), cookieValueForRequest(request, "lang"), request.Header.Get("Accept-Language"))
}

func localizedPageContent(body any, request *http.Request) string {
	switch value := body.(type) {
	case string:
		return value
	case map[string]any:
		language := "en"
		if request != nil {
			language = i18n.ResolveLanguage(request.URL.Query().Get("lang"), cookieValueForRequest(request, "lang"), request.Header.Get("Accept-Language"))
		}
		if text, ok := value[language].(string); ok {
			return text
		}
		if text, ok := value["default"].(string); ok {
			return text
		}
	case map[string]string:
		language := "en"
		if request != nil {
			language = i18n.ResolveLanguage(request.URL.Query().Get("lang"), cookieValueForRequest(request, "lang"), request.Header.Get("Accept-Language"))
		}
		if text, ok := value[language]; ok {
			return text
		}
		return value["default"]
	}
	return ""
}

func cookieValueForRequest(request *http.Request, name string) string {
	if cookie, err := request.Cookie(name); err == nil {
		return cookie.Value
	}
	return ""
}

func currentPageContent(name string) config.PageContentEntry {
	pageContentMu.RLock()
	defer pageContentMu.RUnlock()
	switch name {
	case "header":
		return pageContent.Header
	case "about":
		return pageContent.About
	case "privacy":
		return pageContent.Privacy
	case "terms":
		return pageContent.Terms
	case "footer":
		return pageContent.Footer
	default:
		return config.PageContentEntry{}
	}
}

func operatorContentConfigured(name string) bool {
	entry := currentPageContent(name)
	return entry.Body != nil
}

func publicContentFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "html":
		return "html"
	case "txt":
		return "text"
	default:
		return "markdown"
	}
}

func renderPageMarkdown(source string) string {
	markdown := goldmark.New(goldmark.WithExtensions(extension.GFM))
	document := markdown.Parser().Parse(text.NewReader([]byte(source)))
	if err := ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			if heading, ok := node.(*ast.Heading); ok && heading.Level == 1 {
				heading.Level = 2
			}
		}
		return ast.WalkContinue, nil
	}); err != nil {
		return source
	}
	var rendered bytes.Buffer
	if err := markdown.Renderer().Render(&rendered, []byte(source), document); err != nil {
		return html.EscapeString(source)
	}
	return rendered.String()
}

func plainTextHTML(source string) string {
	paragraphs := strings.Split(strings.TrimSpace(source), "\n\n")
	for index, paragraph := range paragraphs {
		paragraphs[index] = "<p>" + html.EscapeString(strings.ReplaceAll(paragraph, "\n", " ")) + "</p>"
	}
	return strings.Join(paragraphs, "")
}

func sanitizeOperatorFragment(source string, strict bool) string {
	policy := bluemonday.NewPolicy()
	policy.AllowElements("p", "br", "span", "div", "strong", "b", "em", "i", "u", "s", "small", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "li")
	policy.AllowAttrs("href", "title", "target", "rel").OnElements("a")
	policy.AllowAttrs("src", "alt", "title", "width", "height").OnElements("img")
	policy.AllowAttrs("class", "id").Globally()
	policy.AllowURLSchemes("https")
	policy.AllowRelativeURLs(true)
	policy.RequireNoReferrerOnLinks(true)
	if !strict {
		policy.AllowElements("table", "thead", "tbody", "tr", "th", "td", "pre", "code", "blockquote", "hr", "dl", "dt", "dd", "sup", "sub")
	}
	sanitized := policy.Sanitize(blockedContactLink.ReplaceAllString(source, ""))
	return omitImagesWithoutAlt(sanitized)
}

func omitImagesWithoutAlt(source string) string {
	context := &xhtml.Node{Type: xhtml.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := xhtml.ParseFragment(strings.NewReader(source), context)
	if err != nil {
		return ""
	}
	root := &xhtml.Node{Type: xhtml.ElementNode, Data: "div", DataAtom: atom.Div}
	for _, node := range nodes {
		root.AppendChild(node)
	}
	var filter func(*xhtml.Node)
	filter = func(parent *xhtml.Node) {
		for child := parent.FirstChild; child != nil; {
			next := child.NextSibling
			if child.Type == xhtml.ElementNode && child.Data == "img" {
				hasAlt := false
				for _, attribute := range child.Attr {
					if attribute.Key == "alt" {
						hasAlt = true
						break
					}
				}
				if !hasAlt {
					parent.RemoveChild(child)
					child = next
					continue
				}
			}
			filter(child)
			child = next
		}
	}
	filter(root)
	var output bytes.Buffer
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		if err := xhtml.Render(&output, child); err != nil {
			return ""
		}
	}
	return output.String()
}

func SetMCPToolCatalog(tools []MCPToolInfo) {
	mcpToolCatalog = append([]MCPToolInfo(nil), tools...)
}

func SetMCPProjectText(value string) {
	mcpProjectText = strings.TrimSpace(value)
}

func localizedMCPProjectText(request *http.Request) string {
	if mcpProjectText != "" {
		return mcpProjectText
	}
	language := "en"
	if request != nil {
		language = i18n.ResolveLanguage(request.URL.Query().Get("lang"), cookieValueForRequest(request, "lang"), request.Header.Get("Accept-Language"))
	}
	return i18n.T(language, "server_info.mcp.project_description")
}

var (
	tokenManager          *token.Manager
	ownerCookieName       = "jokes_owner_token_wnggjttn"
	ownerCookieMaxAge     = time.Hour * 24 * 365
	cookieSigningKey      []byte
	cookiePreviousKey     []byte
	cookiePreviousUntil   time.Time
	cookieSigningMu       sync.RWMutex
	csrfTokenSecret       []byte
	csrfTokenSecretMu     sync.RWMutex
	operatorTokenDigest   []byte
	contactDPOName        string
	contactDPOEmail       string
	contactGeneralEmail   string
	privacySettingsMu     sync.RWMutex
	clearSiteDataMu       sync.RWMutex
	clearSiteDataSettings = config.ClearSiteDataConfig{OnTokenRevocation: true, OnConsentWithdrawal: true}
)

// PrivacySettings contains deployment-owned content used by the privacy page
// and consent controls.
type PrivacySettings struct {
	Sold, StoredOnServer, ExportAvailable, DeletionAvailable           bool
	RetentionPeriod, ConsentMessage, PolicyText, PolicyURL             string
	RetentionPeriods                                                   map[string]string
	DeclineText, AcceptText, PreferencesText                           string
	ShowConsent, ShowPreferences                                       bool
	EssentialDescription, PreferencesDescription, AnalyticsDescription string
	AnalyticsSuffix                                                    string
	PreferencesEnabled, AnalyticsEnabled                               bool
	Sharing                                                            []PrivacySharing
	ThirdParty                                                         []PrivacyService
	Tracking                                                           TrackingSettings
}

type (
	PrivacyService struct{ Name, Purpose, DataSent, PolicyURL string }
	PrivacySharing struct{ Condition, When, Data string }
)

var privacySettings = PrivacySettings{StoredOnServer: true, ExportAvailable: true, DeletionAvailable: true, ShowConsent: true, ShowPreferences: true, PreferencesEnabled: true, AnalyticsEnabled: true, PolicyText: "Privacy Policy", PolicyURL: "/server/privacy", DeclineText: "Decline", AcceptText: "I Agree", PreferencesText: "Manage Preferences", ConsentMessage: "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data is stored on our servers and is never sold."}

var defaultThemeState = struct {
	sync.RWMutex
	value string
}{value: "dark"}

// SetDefaultTheme configures the theme used when a visitor has no theme cookie.
func SetDefaultTheme(value string) {
	if value != "dark" && value != "light" && value != "auto" {
		value = "dark"
	}
	defaultThemeState.Lock()
	defaultThemeState.value = value
	defaultThemeState.Unlock()
}

func defaultTheme() string {
	defaultThemeState.RLock()
	defer defaultThemeState.RUnlock()
	if defaultThemeState.value == "" {
		return "dark"
	}
	return defaultThemeState.value
}

func SetPrivacySettings(settings PrivacySettings) {
	privacySettingsMu.Lock()
	settings.Sharing = append([]PrivacySharing(nil), settings.Sharing...)
	settings.ThirdParty = append([]PrivacyService(nil), settings.ThirdParty...)
	if settings.RetentionPeriods != nil {
		periods := make(map[string]string, len(settings.RetentionPeriods))
		for key, value := range settings.RetentionPeriods {
			periods[key] = value
		}
		settings.RetentionPeriods = periods
	}
	privacySettings = settings
	privacySettingsMu.Unlock()
}

// SetClearSiteDataSettings installs the current privacy-state clearing policy.
func SetClearSiteDataSettings(settings config.ClearSiteDataConfig) {
	clearSiteDataMu.Lock()
	clearSiteDataSettings = settings
	clearSiteDataMu.Unlock()
}

// ClearSiteDataValue returns the configured safe directives for a response action.
func ClearSiteDataValue(action string) string {
	clearSiteDataMu.RLock()
	settings := clearSiteDataSettings
	clearSiteDataMu.RUnlock()
	enabled := action == "token_revocation" && settings.OnTokenRevocation || action == "consent_withdrawal" && settings.OnConsentWithdrawal
	if !enabled {
		return ""
	}
	value := `"cache", "storage"`
	if action == "token_revocation" && settings.ExecutionContexts {
		value += `, "executionContexts"`
	}
	return value
}

func currentPrivacySettings() (PrivacySettings, bool) {
	privacySettingsMu.RLock()
	defer privacySettingsMu.RUnlock()
	return privacySettings, privacySettings.Sold
}

// SetCCPAEnabled controls whether public CCPA opt-out controls are rendered.
func SetCCPAEnabled(enabled bool) {
	privacySettingsMu.Lock()
	privacySettings.Sold = enabled
	privacySettingsMu.Unlock()
}

var (
	securityInstallationSecret        []byte
	securityInstallationPrevious      []byte
	securityInstallationPreviousUntil time.Time
	securitySecretMu                  sync.RWMutex
	consentAuditMu                    sync.RWMutex
	consentAuditRecorder              func(*http.Request, string, any) error
)

// SetConsentAuditRecorder connects consent changes to the application's
// append-only audit log without coupling handlers to its storage package.
func SetConsentAuditRecorder(recorder func(*http.Request, string, any) error) {
	consentAuditMu.Lock()
	consentAuditRecorder = recorder
	consentAuditMu.Unlock()
}

func recordConsentChange(request *http.Request, consentType string, value any) {
	consentAuditMu.RLock()
	recorder := consentAuditRecorder
	consentAuditMu.RUnlock()
	if recorder == nil {
		return
	}
	if err := recorder(request, consentType, value); err != nil {
		log.Printf("WARN compliance consent audit write failed")
	}
}

// SetTokenManager connects persistent owner-token management to web handlers.
func SetTokenManager(manager *token.Manager, cookieName, cookieMaxAge string) {
	tokenManager = manager
	if cookieName != "" {
		ownerCookieName = cookieName
	}
	if age, err := parseCookieAge(cookieMaxAge); err == nil && age > 0 {
		ownerCookieMaxAge = age
	}
}

// RecordPrivacySignal writes a compliance audit event when the active token
// manager is available. Request processing remains available if audit storage
// is temporarily unavailable; callers should log a generic failure.
func RecordPrivacySignal(ctx context.Context, signal, clientIP string) error {
	if tokenManager == nil {
		return errors.New("audit store unavailable")
	}
	action := "compliance.gpc_honored"
	if signal == "dnt" {
		action = "compliance.dnt_honored"
	}
	return tokenManager.AuditEvent(ctx, "system", action, map[string]string{"signal": signal, "client_ip": clientIP})
}

// SetCookieSigningKeys configures the current and grace-period keys for one-use browser values.
func SetCookieSigningKeys(current, previous []byte, previousUntil time.Time) {
	cookieSigningMu.Lock()
	for index := range cookieSigningKey {
		cookieSigningKey[index] = 0
	}
	for index := range cookiePreviousKey {
		cookiePreviousKey[index] = 0
	}
	cookieSigningKey = append(cookieSigningKey[:0], current...)
	cookiePreviousKey = append(cookiePreviousKey[:0], previous...)
	cookiePreviousUntil = previousUntil.UTC()
	cookieSigningMu.Unlock()
}

// SetCSRFTokenSecret configures the HMAC key used to authenticate double-submit tokens.
func SetCSRFTokenSecret(secret []byte) {
	csrfTokenSecretMu.Lock()
	for index := range csrfTokenSecret {
		csrfTokenSecret[index] = 0
	}
	csrfTokenSecret = append(csrfTokenSecret[:0], secret...)
	csrfTokenSecretMu.Unlock()
}

// CSRFMiddleware protects only state-changing frontend routes.
func CSRFMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if !csrfRequestRequiresValidationHTTP(request) {
				next.ServeHTTP(writer, request)
				return
			}
			cookie, err := request.Cookie(csrfCookieName)
			submitted := csrfSubmittedTokenHTTP(request)
			cookieValue := ""
			if err == nil {
				cookieValue = cookie.Value
			}
			if reason := csrfFailureReason(request, cookieValue, submitted, csrfSubmissionConflictHTTP(request)); reason == "" {
				next.ServeHTTP(writer, request)
				return
			}
			reason := csrfFailureReason(request, cookieValue, submitted, csrfSubmissionConflictHTTP(request))
			clientIP := requestClientIPString(request)
			recordCSRFFailure(request, reason)
			log.Printf("security.csrf_failure endpoint=%s remote=%s reason=%s", request.URL.Path, clientIP, reason)
			ServeCSRFFailure(&RequestContext{Writer: writer, Request: request})
		})
	}
}

func csrfRequestRequiresValidationHTTP(request *http.Request) bool {
	if request == nil {
		return false
	}
	switch request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	if strings.TrimSpace(request.Header.Get("Authorization")) != "" || strings.EqualFold(request.Header.Get("Upgrade"), "websocket") {
		return false
	}
	requestPath := request.URL.Path
	if isBackendPath(requestPath) {
		return false
	}
	if isSetupTokenEntryPath(requestPath) {
		return false
	}
	return true
}

func isSetupTokenEntryPath(requestPath string) bool {
	return strings.HasPrefix(requestPath, "/server/") && strings.HasSuffix(requestPath, "/setup")
}

func recordCSRFFailure(request *http.Request, reasons ...string) {
	reason := "no_cookie"
	if len(reasons) > 0 && reasons[0] != "" {
		reason = reasons[0]
	}
	recordCSRFFailureReason(request, reason)
}

func recordCSRFFailureReason(request *http.Request, reason string) {
	if err := RecordSecurityEvent(request, "security.csrf_failure", map[string]any{
		"ip": requestClientIPString(request), "endpoint": request.URL.Path, "reason": reason,
	}); err != nil {
		log.Printf("WARN audit append failed event=security.csrf_failure")
	}
}

func csrfSubmittedTokenHTTP(request *http.Request) string {
	header := strings.TrimSpace(request.Header.Get("X-CSRF-Token"))
	if err := request.ParseForm(); err != nil {
		return ""
	}
	form := strings.TrimSpace(request.PostForm.Get("csrf_token"))
	if header != "" && form != "" && subtle.ConstantTimeCompare([]byte(header), []byte(form)) != 1 {
		return ""
	}
	if header != "" {
		return header
	}
	return form
}

func csrfSubmissionConflictHTTP(request *http.Request) bool {
	if request == nil {
		return false
	}
	if request.ParseForm() != nil {
		return false
	}
	header := strings.TrimSpace(request.Header.Get("X-CSRF-Token"))
	form := strings.TrimSpace(request.PostForm.Get("csrf_token"))
	return header != "" && form != "" && subtle.ConstantTimeCompare([]byte(header), []byte(form)) != 1
}

func csrfFailureReason(request *http.Request, cookie, submitted string, conflicting bool) string {
	if crossSiteFrontendWrite(request) {
		return "cross_site"
	}
	if cookie == "" {
		return "no_cookie"
	}
	if !validCSRFToken(cookie) {
		return "bad_signature"
	}
	if conflicting {
		return "mismatch"
	}
	if submitted == "" {
		return "no_field"
	}
	if subtle.ConstantTimeCompare([]byte(cookie), []byte(submitted)) != 1 {
		return "mismatch"
	}
	return ""
}

func crossSiteFrontendWrite(request *http.Request) bool {
	if request == nil {
		return false
	}
	site := strings.TrimSpace(request.Header.Get("Sec-Fetch-Site"))
	if site != "" {
		return strings.EqualFold(site, "cross-site")
	}
	origin := strings.TrimSpace(request.Header.Get("Origin"))
	if origin == "" {
		origin = strings.TrimSpace(request.Header.Get("Referer"))
	}
	if origin == "" || strings.EqualFold(origin, "null") {
		return false
	}
	return !IsOwnOrigin(request, origin)
}

func validateFrontendCSRF(c *RequestContext) bool {
	if !csrfRequestRequiresValidation(c) {
		return true
	}
	cookie, err := c.Cookie(csrfCookieName)
	submitted := csrfSubmittedToken(c)
	if err != nil {
		cookie = ""
	}
	reason := csrfFailureReason(c.Request, cookie, submitted, csrfSubmissionConflict(c))
	if reason != "" {
		recordCSRFFailureReason(c.Request, reason)
		return false
	}
	return true
}

func csrfSubmittedToken(c *RequestContext) string {
	header := strings.TrimSpace(c.GetHeader("X-CSRF-Token"))
	form := strings.TrimSpace(c.PostForm("csrf_token"))
	if header != "" && form != "" && subtle.ConstantTimeCompare([]byte(header), []byte(form)) != 1 {
		return ""
	}
	if header != "" {
		return header
	}
	return form
}

func csrfSubmissionConflict(c *RequestContext) bool {
	if c == nil {
		return false
	}
	header := strings.TrimSpace(c.GetHeader("X-CSRF-Token"))
	form := strings.TrimSpace(c.PostForm("csrf_token"))
	return header != "" && form != "" && subtle.ConstantTimeCompare([]byte(header), []byte(form)) != 1
}

func csrfRequestRequiresValidation(c *RequestContext) bool {
	if c == nil || c.Request == nil {
		return false
	}
	switch c.Request.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	if strings.TrimSpace(c.GetHeader("Authorization")) != "" || strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
		return false
	}
	requestPath := c.Request.URL.Path
	routePath := c.FullPath()
	if isBackendPath(requestPath) || isBackendPath(routePath) {
		return false
	}
	if isSetupTokenEntryPath(requestPath) || isSetupTokenEntryPath(routePath) {
		return false
	}
	return true
}

func isBackendPath(value string) bool {
	for _, segment := range strings.Split(strings.Trim(value, "/"), "/") {
		if strings.EqualFold(segment, "api") || strings.EqualFold(segment, "compat") || strings.EqualFold(segment, "compatibility") {
			return true
		}
	}
	return false
}

// SetOperatorToken stores only the digest used for constant-time comparisons.
func SetOperatorToken(raw string) {
	if raw == "" {
		operatorTokenDigest = nil
		return
	}
	digest := sha256.Sum256([]byte(raw))
	operatorTokenDigest = append(operatorTokenDigest[:0], digest[:]...)
}

// ValidateOperatorToken compares the configured operator credential without exposing it.
func ValidateOperatorToken(raw string) bool {
	if raw == "" {
		return false
	}
	digest := sha256.Sum256([]byte(raw))
	return len(operatorTokenDigest) == len(digest) && subtle.ConstantTimeCompare(operatorTokenDigest, digest[:]) == 1
}

// SetSecurityInstallationSecret supplies the persistent secret used for the rotating report-form identifier.
func SetSecurityInstallationSecret(secret []byte) {
	securitySecretMu.Lock()
	securityInstallationSecret = append(securityInstallationSecret[:0], secret...)
	securitySecretMu.Unlock()
}

// RateLimitStorageKey returns an HMAC-SHA-256 storage key for a canonical
// limiter identity and endpoint class without exposing either value.
func RateLimitStorageKey(class, identity string) string {
	securitySecretMu.RLock()
	key := append([]byte(nil), securityInstallationSecret...)
	securitySecretMu.RUnlock()
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(class))
	_, _ = mac.Write([]byte{0})
	_, _ = mac.Write([]byte(identity))
	return hex.EncodeToString(mac.Sum(nil))
}

// SetPreviousInstallationSecret installs the grace-period key used to validate in-flight HMACs.
func SetPreviousInstallationSecret(secret []byte, until time.Time) {
	securitySecretMu.Lock()
	for index := range securityInstallationPrevious {
		securityInstallationPrevious[index] = 0
	}
	securityInstallationPrevious = append(securityInstallationPrevious[:0], secret...)
	securityInstallationPreviousUntil = until.UTC()
	securitySecretMu.Unlock()
	contactSecretMu.Lock()
	for index := range contactPreviousSecret {
		contactPreviousSecret[index] = 0
	}
	contactPreviousSecret = append(contactPreviousSecret[:0], secret...)
	contactPreviousUntil = until.UTC()
	contactSecretMu.Unlock()
}

// CurrentSecurityID returns the current 48-hour security report identifier.
func CurrentSecurityID(now time.Time) string {
	securitySecretMu.RLock()
	secret := append([]byte(nil), securityInstallationSecret...)
	securitySecretMu.RUnlock()
	if len(secret) == 0 {
		return ""
	}
	window := now.Unix() / 172800
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// ValidSecurityID accepts the current and previous 48-hour identifier windows.
func ValidSecurityID(value string, now time.Time) bool {
	securitySecretMu.RLock()
	secret := append([]byte(nil), securityInstallationSecret...)
	previous := append([]byte(nil), securityInstallationPrevious...)
	previousUntil := securityInstallationPreviousUntil
	securitySecretMu.RUnlock()
	if len(value) != 16 || len(secret) == 0 {
		return false
	}
	secrets := [][]byte{secret}
	if len(previous) > 0 && now.Before(previousUntil) {
		secrets = append(secrets, previous)
	}
	for _, candidate := range secrets {
		for offset := int64(0); offset <= 1; offset++ {
			window := now.Unix()/172800 - offset
			mac := hmac.New(sha256.New, candidate)
			_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
			want, err := hex.DecodeString(hex.EncodeToString(mac.Sum(nil))[:16])
			got, decodeErr := hex.DecodeString(value)
			if err == nil && decodeErr == nil && subtle.ConstantTimeCompare(got, want) == 1 {
				return true
			}
		}
	}
	return false
}

func parseCookieAge(value string) (time.Duration, error) {
	duration, err := units.ParseDuration(value, units.Day)
	if err != nil || duration <= 0 {
		return 0, errors.New("invalid cookie lifetime")
	}
	return duration, nil
}

// SetVersion supplies the linker-stamped build version to HTML and static routes.
func SetVersion(version string) {
	if version != "" {
		AssetVersion = version
		AssetStamp = version + "-dev"
	}
}

// SetBuildStamp supplies the release and short commit used to invalidate cached assets.
func SetBuildStamp(version, commit string) {
	SetVersion(version)
	commit = strings.ToLower(strings.TrimSpace(commit))
	if len(commit) > 7 {
		commit = commit[:7]
	}
	if commit == "" || commit == "n/a" {
		commit = "dev"
	}
	AssetStamp = AssetVersion + "-" + commit
}

type CategoryData struct {
	Name  string
	Count int
}

type ContentSection struct {
	Title     string
	Body      string
	Example   string
	LinkLabel string
	LinkURL   string
}

type SecurityContactLink struct {
	TypeKey string
	URL     string
}

type PageLink struct {
	Title          string      `json:"title"`
	Description    string      `json:"description,omitempty"`
	Path           string      `json:"path"`
	TitleKey       string      `json:"-"`
	DescriptionKey string      `json:"-"`
	Order          int         `json:"-"`
	Enabled        func() bool `json:"-"`
}

func localizedPageLinks(registry []PageLink, language string) []PageLink {
	ordered := append([]PageLink(nil), registry...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Order < ordered[j].Order })
	links := make([]PageLink, 0, len(ordered))
	for _, entry := range ordered {
		if entry.Enabled != nil && !entry.Enabled() {
			continue
		}
		entry.Title = i18n.T(language, entry.TitleKey)
		entry.Description = i18n.T(language, entry.DescriptionKey)
		links = append(links, entry)
	}
	return links
}

type MCPToolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type PageData struct {
	Request                         *http.Request
	NoJS                            bool
	SEO                             PageSEOData
	Title                           string
	Description                     string
	Homepage                        HomepageData
	Content                         string
	Sections                        []ContentSection
	HubLinks                        []PageLink
	FooterHubLinks                  map[string]PageLink
	Announcements                   []AnnouncementView
	ParentHub                       string
	MCPURL                          string
	MCPAliases                      []string
	MCPTools                        []MCPToolInfo
	MCPProjectText                  string
	SecurityReportURL               string
	SecurityPolicy                  string
	SecurityContacts                []SecurityContactLink
	SecurityExpires                 time.Time
	SecurityExpiresDisplay          string
	SecurityReportDisclosureDisplay string
	SecurityReportUpdatedDisplay    string
	SecurityEncryptionURL           string
	SecurityOtherReportURL          string
	ContactAbuseURL                 string
	ContactDMCAURL                  string
	ContactPrivacyURL               string
	DPOName                         string
	DPOEmail                        string
	Theme                           string
	OfflineVariant                  string
	Page                            string
	ServerPage                      string
	Year                            int
	Version                         string
	BuildDate                       string
	BuildDateDisplay                string
	BrandName                       string
	BrandTagline                    string
	BrandDescription                string
	TorEnabled                      bool
	TorAddress                      string
	I2PEnabled                      bool
	I2PAddress                      string
	AssetStamp                      string
	RuntimeStamp                    string
	ServerOrigin                    string
	RequestFQDN                     string
	TotalJokes                      int
	TotalCategories                 int
	RandomJoke                      *models.Joke
	Jokes                           []models.Joke
	Categories                      []CategoryData
	Query                           string
	Category                        string
	PageNumber                      int
	Limit                           int
	PreviousPage                    int
	NextPage                        int
	HasPrevious                     bool
	HasNext                         bool
	CSRFToken                       string
	NextTheme                       string
	PagePath                        string
	CanonicalURL                    string
	Language                        string
	LanguagePreference              string
	LanguageDirection               string
	LanguageName                    string
	LanguageOptions                 []i18n.Language
	ConsentPreferences              bool
	ConsentAnalytics                bool
	CCPAOptOut                      bool
	CCPAEnabled                     bool
	PrivacySignalNotice             string
	Privacy                         PrivacySettings
	HasConsentCookie                bool
	ConsentRequiredNotice           bool
	SyncURL                         string
	SyncCode                        string
	Health                          *HealthResponse
	Maintenance                     *MaintenanceInfo
	HealthChecks                    []HealthCheck
	HealthFeatures                  []HealthFeature
	HealthStatRows                  []HealthStat
	OwnerToken                      bool
	TokenRecords                    []TokenView
	ResourceLabelPlural             string
	LinkedTokenCount                int
	RevealedToken                   string
	RevealedTokenID                 int64
	TokenError                      string
	FlashMessage                    string
	ToastDuration                   int
	ToastWarningDuration            int
	ContactType                     string
	ContactTypes                    []string
	ContactFields                   []ContactField
	ContactCaptcha                  ContactCaptcha
	ContactHoneypotEnabled          bool
	ContactFormToken                string
	ContactSecurityID               string
	ContactError                    string
	ContactErrorField               string
	ContactReviewToken              string
	ContactReview                   bool
	ContactAbuseEmail               string
	ContactValues                   map[string]string
	ContactSent                     bool
	ContactSuccess                  string
	ErrorCode                       int
	ErrorMessage                    string
	ErrorReturnPath                 string
	SecurityReportStatus            *database.SecurityReportStatus
	SecurityReportStatusLabel       string
	SecurityThanks                  []database.SecurityThanksEntry
}

// AnnouncementView contains the safe display and dismissal state for a banner.
type AnnouncementView struct {
	ID              string
	Type            string
	Icon            string
	Role            string
	Title           string
	Message         string
	Dismissible     bool
	ShowDismissForm bool
	CSRFToken       string
	CurrentPath     string
}

// SetAnnouncements replaces the scheduled public banner configuration.
func SetAnnouncements(settings config.AnnouncementsConfig) {
	settings.Messages = append([]config.AnnouncementConfig(nil), settings.Messages...)
	announcementsMu.Lock()
	announcements = settings
	announcementsMu.Unlock()
}

func configuredAnnouncements() config.AnnouncementsConfig {
	announcementsMu.RLock()
	defer announcementsMu.RUnlock()
	settings := announcements
	settings.Messages = append([]config.AnnouncementConfig(nil), announcements.Messages...)
	return settings
}

func activeAnnouncements(request *http.Request, page string, csrf string, now time.Time) []AnnouncementView {
	settings := configuredAnnouncements()
	if !settings.Enabled || request == nil {
		return nil
	}
	dismissed := make(map[string]struct{})
	if cookie, err := request.Cookie("dismissed_announcements"); err == nil {
		if value, decodeErr := url.QueryUnescape(cookie.Value); decodeErr == nil {
			for _, id := range strings.Split(value, ",") {
				if announcementID.MatchString(id) {
					dismissed[id] = struct{}{}
				}
			}
		}
	}
	views := make([]AnnouncementView, 0, len(settings.Messages))
	for _, item := range settings.Messages {
		id := strings.TrimSpace(item.ID)
		message := strings.TrimSpace(item.Message)
		if !announcementID.MatchString(id) || message == "" {
			continue
		}
		if _, hidden := dismissed[id]; hidden {
			continue
		}
		start, end := time.Time{}, time.Time{}
		var err error
		if strings.TrimSpace(item.Start) != "" {
			start, err = time.Parse(time.RFC3339, strings.TrimSpace(item.Start))
			if err != nil {
				continue
			}
		}
		if strings.TrimSpace(item.End) != "" {
			end, err = time.Parse(time.RFC3339, strings.TrimSpace(item.End))
			if err != nil {
				continue
			}
		}
		if !start.IsZero() && now.Before(start) || !end.IsZero() && !now.Before(end) || !start.IsZero() && !end.IsZero() && !end.After(start) {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(item.Type))
		if kind == "" {
			kind = "info"
		}
		role, icon := "status", "ℹ"
		switch kind {
		case "info":
		case "success":
			icon = "✓"
		case "warning":
			role, icon = "alert", "⚠"
		case "error":
			role, icon = "alert", "✗"
		default:
			continue
		}
		views = append(views, AnnouncementView{
			ID: id, Type: kind, Icon: icon, Role: role, Title: strings.TrimSpace(item.Title), Message: message,
			Dismissible: item.Dismissible, ShowDismissForm: item.Dismissible && page != "preferences", CSRFToken: csrf,
			CurrentPath: safePublicRequestURI(request.URL.RequestURI()),
		})
	}
	return views
}

// DismissAnnouncement records a visitor's dismissal for an active banner.
func DismissAnnouncement(c *RequestContext) {
	if !validateFrontendCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	id := strings.TrimSpace(c.PostForm("id"))
	valid := false
	for _, item := range activeAnnouncements(c.Request, "", "", time.Now().UTC()) {
		if item.Dismissible && item.ID == id {
			valid = true
			break
		}
	}
	if valid && PrivacySignal(c.Request) == "" {
		ids := make([]string, 0, 8)
		if cookie, err := c.Cookie("dismissed_announcements"); err == nil {
			if value, decodeErr := url.QueryUnescape(cookie); decodeErr == nil {
				ids = append(ids, strings.Split(value, ",")...)
			}
		}
		found := false
		for _, existing := range ids {
			if existing == id {
				found = true
				break
			}
		}
		if !found {
			ids = append(ids, id)
		}
		value := url.QueryEscape(strings.Join(ids, ","))
		if len(value) <= 3800 {
			http.SetCookie(c.Writer, &http.Cookie{Name: "dismissed_announcements", Value: value, Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		}
	}
	if !valid || PrivacySignal(c.Request) != "" {
		c.Header("X-Form-Flash-Suppress", "1")
	}
	c.Header("Cache-Control", "no-store")
	target := safeRedirectForRequest(c.Request, c.PostForm("return_to"))
	if target == "" {
		target = PathURL(c.Request, "/")
	}
	c.Redirect(http.StatusSeeOther, target)
}

type ContactField struct {
	Name          string           `json:"name"`
	Label         string           `json:"label"`
	Type          string           `json:"type"`
	Required      bool             `json:"required"`
	Default       string           `json:"default,omitempty"`
	MaxLength     *int             `json:"max_length"`
	Options       []string         `json:"options,omitempty"`
	RequiredWhen  map[string]any   `json:"required_when"`
	MaxLen        int              `json:"-"`
	MaxLengthWhen []map[string]any `json:"max_length_when"`
}

type ContactCaptcha struct {
	Provider string          `json:"provider"`
	SiteKey  string          `json:"site_key,omitempty"`
	ID       string          `json:"captcha_id,omitempty"`
	Question string          `json:"question,omitempty"`
	Fallback *ContactCaptcha `json:"fallback,omitempty"`
}

type TokenView struct {
	ID       int64  `json:"id"`
	Kind     string `json:"kind"`
	Name     string `json:"name,omitempty"`
	Scope    string `json:"scope"`
	Masked   string `json:"masked"`
	Last4    string `json:"last4"`
	Created  string `json:"created_at"`
	LastUsed string `json:"last_used_at,omitempty"`
	Expires  string `json:"expires_at,omitempty"`
	Status   string `json:"status"`
}

type apiTokenView struct {
	ID          string     `json:"id"`
	Name        string     `json:"name,omitempty"`
	Kind        string     `json:"kind"`
	Scope       string     `json:"scope"`
	TokenMasked string     `json:"token_masked"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Status      string     `json:"status"`
}

type apiLinkedTokenCreated struct {
	apiTokenView
	LinkedToken string `json:"linked_token"`
}

// HealthResponse is the canonical, public-safe health payload shared by HTML
// and API handlers. Keep fields in the order required by AI.md PART 13.
type HealthResponse struct {
	Project          HealthProject    `json:"project"`
	Status           string           `json:"status"`
	PendingRestart   bool             `json:"pending_restart,omitempty"`
	RestartReason    []string         `json:"restart_reason,omitempty"`
	DegradedReasons  []string         `json:"degraded_reasons,omitempty"`
	Maintenance      *MaintenanceInfo `json:"maintenance,omitempty"`
	Version          string           `json:"version"`
	GoVersion        string           `json:"go_version"`
	Build            HealthBuild      `json:"build"`
	Uptime           string           `json:"uptime"`
	UptimeDisplay    string           `json:"-"`
	Mode             string           `json:"mode"`
	DBType           string           `json:"db_type"`
	DBLocality       string           `json:"db_locality"`
	Timestamp        time.Time        `json:"timestamp"`
	TimestampDisplay string           `json:"-"`
	Features         HealthFeatures   `json:"features"`
	Checks           HealthChecks     `json:"checks"`
	Stats            HealthStats      `json:"stats"`
}

type MaintenanceInfo struct {
	Reason       string          `json:"reason"`
	Message      string          `json:"message"`
	Since        string          `json:"since"`
	SinceDisplay string          `json:"-"`
	SelfHealing  SelfHealingInfo `json:"self_healing"`
}

type SelfHealingInfo struct {
	Enabled            bool    `json:"enabled"`
	Exhausted          bool    `json:"exhausted"`
	Attempts           int     `json:"attempts"`
	LastAttempt        *string `json:"last_attempt"`
	NextAttempt        *string `json:"next_attempt"`
	LastAttemptDisplay *string `json:"-"`
	NextAttemptDisplay *string `json:"-"`
}

type HealthProject struct {
	Name        string `json:"name"`
	Tagline     string `json:"tagline"`
	Description string `json:"description"`
}

type HealthBuild struct {
	Commit      string `json:"commit"`
	Date        string `json:"date"`
	DisplayDate string `json:"-"`
}

type HealthFeatures struct {
	Tor      HealthOverlay   `json:"tor"`
	I2P      HealthI2P       `json:"i2p"`
	GeoIP    string          `json:"geoip"`
	Cache    HealthCache     `json:"cache"`
	Database *HealthDatabase `json:"database,omitempty"`
}

type HealthDatabase struct {
	Fallback bool `json:"fallback"`
}

type HealthCache struct {
	Fallback bool `json:"fallback"`
}

type HealthOverlay struct {
	Enabled  bool   `json:"enabled"`
	Running  bool   `json:"running"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Hostname string `json:"hostname"`
}

type HealthI2P struct {
	Enabled  bool   `json:"enabled"`
	Running  bool   `json:"running"`
	State    string `json:"state"`
	Status   string `json:"status"`
	Hostname string `json:"hostname"`
	Provider string `json:"provider"`
}

type HealthChecks struct {
	Database     string            `json:"database"`
	Cache        string            `json:"cache"`
	Disk         string            `json:"disk"`
	Scheduler    string            `json:"scheduler"`
	Tor          string            `json:"tor,omitempty"`
	I2P          string            `json:"i2p,omitempty"`
	GeoIPCountry string            `json:"geoip_country,omitempty"`
	GeoIPASN     string            `json:"geoip_asn,omitempty"`
	GeoIPCityV4  string            `json:"geoip_city_ipv4,omitempty"`
	GeoIPCityV6  string            `json:"geoip_city_ipv6,omitempty"`
	DataJokes    string            `json:"data_jokes"`
	Datasets     map[string]string `json:"-"`
	DatasetOrder []string          `json:"-"`
}

func (checks HealthChecks) MarshalJSON() ([]byte, error) {
	entries := []struct {
		key   string
		value string
	}{
		{"database", checks.Database},
		{"cache", checks.Cache},
		{"disk", checks.Disk},
		{"scheduler", checks.Scheduler},
	}
	if checks.Tor != "" {
		entries = append(entries, struct {
			key   string
			value string
		}{"tor", checks.Tor})
	}
	if checks.I2P != "" {
		entries = append(entries, struct {
			key   string
			value string
		}{"i2p", checks.I2P})
	}
	seen := make(map[string]struct{}, len(checks.DatasetOrder)+len(checks.Datasets))
	for _, key := range healthDatasetKeys(checks) {
		value, ok := healthDatasetStatus(checks, key)
		if !ok || value == "" {
			continue
		}
		entries = append(entries, struct {
			key   string
			value string
		}{key, value})
		seen[key] = struct{}{}
	}
	remaining := make([]string, 0, len(checks.Datasets))
	for key := range checks.Datasets {
		if _, ok := seen[key]; !ok {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	for _, key := range remaining {
		entries = append(entries, struct {
			key   string
			value string
		}{key, checks.Datasets[key]})
	}
	var output bytes.Buffer
	output.WriteByte('{')
	for index, entry := range entries {
		if index > 0 {
			output.WriteByte(',')
		}
		key, err := json.Marshal(entry.key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(entry.value)
		if err != nil {
			return nil, err
		}
		output.Write(key)
		output.WriteByte(':')
		output.Write(value)
	}
	output.WriteByte('}')
	return output.Bytes(), nil
}

func healthDatasetStatus(checks HealthChecks, key string) (string, bool) {
	switch key {
	case "data_jokes":
		return checks.DataJokes, checks.DataJokes != ""
	case "geoip_country":
		return checks.GeoIPCountry, checks.GeoIPCountry != ""
	case "geoip_asn":
		return checks.GeoIPASN, checks.GeoIPASN != ""
	case "geoip_city_ipv4":
		return checks.GeoIPCityV4, checks.GeoIPCityV4 != ""
	case "geoip_city_ipv6":
		return checks.GeoIPCityV6, checks.GeoIPCityV6 != ""
	default:
		value, ok := checks.Datasets[key]
		return value, ok
	}
}

func healthDatasetKeys(checks HealthChecks) []string {
	keys := make([]string, 0, len(checks.DatasetOrder)+len(checks.Datasets))
	seen := make(map[string]struct{}, cap(keys))
	for _, key := range checks.DatasetOrder {
		if _, ok := healthDatasetStatus(checks, key); ok {
			if _, exists := seen[key]; !exists {
				keys = append(keys, key)
				seen[key] = struct{}{}
			}
		}
	}
	for _, key := range []string{"data_jokes", "geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6"} {
		if _, exists := seen[key]; exists {
			continue
		}
		if _, ok := healthDatasetStatus(checks, key); ok {
			keys = append(keys, key)
			seen[key] = struct{}{}
		}
	}
	remaining := make([]string, 0, len(checks.Datasets))
	for key := range checks.Datasets {
		if _, exists := seen[key]; !exists {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	keys = append(keys, remaining...)
	return keys
}

type HealthStats struct {
	RequestsTotal int64 `json:"requests_total"`
	Requests24h   int64 `json:"requests_24h"`
	ActiveConns   int   `json:"active_connections"`
	JokesTotal    int   `json:"jokes_total"`
}

type HealthCheck struct {
	Key    string
	Name   string
	Status string
}

type HealthFeature struct {
	Key       string
	Name      string
	Enabled   bool
	Status    string
	Details   string
	Provider  string
	Address   string
	AddressID string
}

type HealthStat struct {
	Name  string
	Value string
}

var (
	healthStartedAt         = time.Now()
	healthMode              = "production"
	healthCommit            = "unknown"
	healthBuildDate         = "unknown"
	healthChecks            = HealthChecks{Database: "error", Cache: "error", Disk: "error", Scheduler: "ok"}
	healthOperationalStatus string
	healthPendingRestart    bool
	healthRestartReasons    []string
	healthDegradedReasons   []string
	healthMaintenance       *MaintenanceInfo
	healthFeatures          HealthFeatures
	healthCacheFallback     bool
	healthStateMu           sync.RWMutex
	healthDBType            = "sqlite"
	healthDBLocality        = "local"
)

const healthRequestBucketCount = 24

type healthRequestBucket struct {
	hour  int64
	count int64
}

var healthMetrics struct {
	sync.Mutex
	total   int64
	active  int64
	buckets [healthRequestBucketCount]healthRequestBucket
}

var cachedHealthSnapshot struct {
	sync.RWMutex
	value  HealthResponse
	loaded bool
}

// HealthStatsMiddleware maintains bounded request aggregates for persistence.
func HealthStatsMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			hour := time.Now().Unix() / 3600
			countRequest := !healthStatsExcluded(request.URL.Path)
			healthMetrics.Lock()
			healthMetrics.active++
			if countRequest {
				healthMetrics.total++
				bucket := &healthMetrics.buckets[hour%healthRequestBucketCount]
				if bucket.hour != hour {
					bucket.hour = hour
					bucket.count = 0
				}
				bucket.count++
			}
			healthMetrics.Unlock()
			defer func() {
				healthMetrics.Lock()
				healthMetrics.active--
				healthMetrics.Unlock()
			}()
			next.ServeHTTP(writer, request)
		})
	}
}

func healthStatsExcluded(pathname string) bool {
	pathname = strings.TrimSuffix(pathname, ".txt")
	if pathname == "/healthz" || pathname == "/server/healthz" || pathname == "/server/metrics" {
		return true
	}
	return strings.HasPrefix(pathname, "/api/") && strings.HasSuffix(pathname, "/healthz")
}

func currentHealthStats() HealthStats {
	currentHour := time.Now().Unix() / 3600
	firstHour := currentHour - healthRequestBucketCount + 1
	healthMetrics.Lock()
	defer healthMetrics.Unlock()
	var lastDay int64
	for _, bucket := range healthMetrics.buckets {
		if bucket.hour >= firstHour && bucket.hour <= currentHour {
			lastDay += bucket.count
		}
	}
	return HealthStats{RequestsTotal: healthMetrics.total, Requests24h: lastDay, ActiveConns: int(healthMetrics.active)}
}

// HealthRequestStatsSnapshot returns a bounded copy suitable for persistence.
func HealthRequestStatsSnapshot() (int64, []database.HealthRequestBucket) {
	currentHour := time.Now().Unix() / 3600
	firstHour := currentHour - healthRequestBucketCount + 1
	healthMetrics.Lock()
	defer healthMetrics.Unlock()
	buckets := make([]database.HealthRequestBucket, 0, healthRequestBucketCount)
	for _, bucket := range healthMetrics.buckets {
		if bucket.hour >= firstHour && bucket.hour <= currentHour && bucket.count > 0 {
			buckets = append(buckets, database.HealthRequestBucket{Hour: bucket.hour, Count: bucket.count})
		}
	}
	return healthMetrics.total, buckets
}

// AddPersistedHealthRequestStats adds the database baseline without discarding
// requests counted while the database was unavailable during startup.
func AddPersistedHealthRequestStats(total int64, buckets []database.HealthRequestBucket) {
	healthMetrics.Lock()
	defer healthMetrics.Unlock()
	if total > 0 && healthMetrics.total <= int64(^uint64(0)>>1)-total {
		healthMetrics.total += total
	}
	currentHour := time.Now().Unix() / 3600
	firstHour := currentHour - healthRequestBucketCount + 1
	for _, persisted := range buckets {
		if persisted.Hour < firstHour || persisted.Hour > currentHour || persisted.Count < 0 {
			continue
		}
		bucket := &healthMetrics.buckets[persisted.Hour%healthRequestBucketCount]
		if bucket.hour != persisted.Hour {
			bucket.hour = persisted.Hour
			bucket.count = 0
		}
		if bucket.count <= int64(^uint64(0)>>1)-persisted.Count {
			bucket.count += persisted.Count
		}
	}
}

// SetHealthRuntime records build and runtime metadata supplied by main.
func SetHealthRuntime(mode, commit, buildDate string) {
	healthStateMu.Lock()
	if mode != "" {
		healthMode = mode
	}
	if commit != "" && commit != "N/A" {
		healthCommit = commit
	}
	if buildDate != "" && buildDate != "N/A" {
		healthBuildDate = buildDate
	}
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthDatabase records the normalized active database identity without exposing connection details.
func SetHealthDatabase(driver, locality string) {
	healthStateMu.Lock()
	if driver != "" {
		healthDBType = driver
	}
	if locality != "" {
		healthDBLocality = locality
	}
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthDegradedReasons stores only the documented public-safe degraded reason keys.
func SetHealthDegradedReasons(reasons []string) {
	allowed := map[string]struct{}{
		"server_token_invalid": {},
		"secrets_unreadable":   {},
	}
	unique := make(map[string]struct{}, len(reasons))
	for _, reason := range reasons {
		if _, ok := allowed[reason]; ok {
			unique[reason] = struct{}{}
		}
	}
	ordered := make([]string, 0, len(unique))
	for reason := range unique {
		ordered = append(ordered, reason)
	}
	sort.Strings(ordered)
	healthStateMu.Lock()
	healthDegradedReasons = ordered
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthOverlays publishes the current Tor and I2P manager snapshots.
func SetHealthOverlays(torEnabled, torRunning bool, torState, onion string, i2pEnabled, i2pRunning bool, i2pState, address, provider string) {
	healthStateMu.Lock()
	if torState == "" {
		torState = "disabled"
	}
	if i2pState == "" {
		i2pState = "disabled"
	}
	if i2pState == "no_provider" {
		i2pEnabled = false
		i2pRunning = false
		address = ""
		provider = "none"
	}
	if provider == "" {
		provider = "none"
	}
	statusFor := func(enabled, running bool, state string) string {
		if !enabled {
			return "disabled"
		}
		if running {
			return "healthy"
		}
		if state == "error" || state == "unavailable" {
			return "unavailable"
		}
		return "starting"
	}
	healthFeatures.Tor = HealthOverlay{Enabled: torEnabled, Running: torRunning, State: torState, Status: statusFor(torEnabled, torRunning, torState), Hostname: onion}
	healthFeatures.I2P = HealthI2P{Enabled: i2pEnabled, Running: i2pRunning, State: i2pState, Status: statusFor(i2pEnabled, i2pRunning, i2pState), Hostname: address, Provider: provider}
	healthChecks.Tor = overlayHealthCheck(torEnabled, torRunning, torState)
	healthChecks.I2P = overlayHealthCheck(i2pEnabled, i2pRunning, i2pState)
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

func overlayHealthCheck(enabled, running bool, state string) string {
	if !enabled {
		return ""
	}
	if running || state == "starting" {
		return "ok"
	}
	return "degraded"
}

// SetHealthChecks supplies current safe component states from runtime managers.
func SetHealthChecks(database, cache, disk, scheduler string) {
	healthStateMu.Lock()
	if database == "ok" || database == "degraded" || database == "error" {
		healthChecks.Database = database
	}
	if cache == "ok" || cache == "degraded" || cache == "error" {
		healthChecks.Cache = cache
	}
	if disk == "ok" || disk == "error" {
		healthChecks.Disk = disk
	}
	if scheduler == "ok" || scheduler == "error" {
		healthChecks.Scheduler = scheduler
	}
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthCacheStatus updates the counter backend health independently of
// the other runtime checks.
func SetHealthCacheStatus(status string) {
	if status != "ok" && status != "degraded" && status != "error" {
		return
	}
	healthStateMu.Lock()
	healthChecks.Cache = status
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthCacheFallback reports when external cache failure forces counters
// onto the in-process fallback instead of a configured persistent backend.
func SetHealthCacheFallback(fallback bool) {
	healthStateMu.Lock()
	healthCacheFallback = fallback
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

// SetHealthGeoIP updates GeoIP feature state and its cached dataset checks.
func SetHealthGeoIP(enabled bool, checks map[string]string) {
	healthStateMu.Lock()
	healthChecks.GeoIPCountry = ""
	healthChecks.GeoIPASN = ""
	healthChecks.GeoIPCityV4 = ""
	healthChecks.GeoIPCityV6 = ""
	if !enabled {
		healthStateMu.Unlock()
		for _, key := range []string{"geoip_country", "geoip_asn", "geoip_city_ipv4", "geoip_city_ipv6"} {
			health.Unregister(key)
		}
		RefreshHealthSnapshot()
		return
	}
	geoIPStatuses := map[string]string{
		"geoip_country": checks["geoip_country"], "geoip_asn": checks["geoip_asn"],
		"geoip_city_ipv4": checks["geoip_city_ipv4"], "geoip_city_ipv6": checks["geoip_city_ipv6"],
	}
	healthChecks.GeoIPCountry = geoIPStatuses["geoip_country"]
	healthChecks.GeoIPASN = geoIPStatuses["geoip_asn"]
	healthChecks.GeoIPCityV4 = geoIPStatuses["geoip_city_ipv4"]
	healthChecks.GeoIPCityV6 = geoIPStatuses["geoip_city_ipv6"]
	healthStateMu.Unlock()
	for _, key := range []string{"geoip_country", "geoip_city_ipv4", "geoip_city_ipv6", "geoip_asn"} {
		status := geoIPStatuses[key]
		if status == "" {
			health.Unregister(key)
			continue
		}
		cachedStatus := status
		_ = health.Register(key, false, func() string { return cachedStatus })
	}
	RefreshHealthSnapshot()
}

// SetHealthDatasets updates dynamically registered security and data checks.
func SetHealthDatasets(checks map[string]string) {
	order := make([]string, 0, len(checks))
	for key := range checks {
		order = append(order, key)
	}
	sort.Strings(order)
	SetHealthDatasetsOrdered(checks, order)
}

func SetHealthDatasetsOrdered(checks map[string]string, order []string) {
	copyOfChecks := make(map[string]string, len(checks))
	for key, status := range checks {
		copyOfChecks[key] = status
	}
	ordered := make([]string, 0, len(copyOfChecks))
	seen := make(map[string]struct{}, len(copyOfChecks))
	for _, key := range order {
		if _, ok := copyOfChecks[key]; ok {
			if _, exists := seen[key]; !exists {
				ordered = append(ordered, key)
				seen[key] = struct{}{}
			}
		}
	}
	remaining := make([]string, 0, len(copyOfChecks)-len(ordered))
	for key := range copyOfChecks {
		if _, exists := seen[key]; !exists {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	ordered = append(ordered, remaining...)
	healthStateMu.Lock()
	previous := make([]string, 0, len(healthChecks.Datasets))
	for key := range healthChecks.Datasets {
		previous = append(previous, key)
	}
	healthChecks.Datasets = copyOfChecks
	healthChecks.DatasetOrder = ordered
	healthStateMu.Unlock()
	for _, key := range previous {
		health.Unregister(key)
	}
	for _, key := range ordered {
		cachedStatus := copyOfChecks[key]
		_ = health.Register(key, false, func() string { return cachedStatus })
	}
	RefreshHealthSnapshot()
}

// SetHealthOperationalState reports maintenance, shutdown, or restart state.
func SetHealthOperationalState(status string, pendingRestart bool, reasons []string) {
	healthStateMu.Lock()
	if status == "maintenance" || status == "shutting_down" {
		healthOperationalStatus = status
	} else {
		healthOperationalStatus = ""
	}
	healthPendingRestart = pendingRestart
	healthRestartReasons = append([]string(nil), reasons...)
	if status != "maintenance" {
		healthMaintenance = nil
	} else if healthMaintenance == nil {
		now := time.Now().UTC()
		next := now.Add(30 * time.Second).Format(time.RFC3339)
		healthMaintenance = &MaintenanceInfo{
			Reason: "operator_maintenance", Message: "Service is in maintenance mode", Since: now.Format(time.RFC3339),
			SelfHealing: SelfHealingInfo{Enabled: true, LastAttempt: nil, NextAttempt: &next},
		}
	}
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

func SetHealthMaintenanceInfo(info *MaintenanceInfo) {
	healthStateMu.Lock()
	if info == nil {
		healthMaintenance = nil
		healthStateMu.Unlock()
		RefreshHealthSnapshot()
		return
	}
	copyOfInfo := *info
	copyOfInfo.SelfHealing = cloneSelfHealingInfo(info.SelfHealing)
	healthMaintenance = &copyOfInfo
	healthStateMu.Unlock()
	RefreshHealthSnapshot()
}

func cloneSelfHealingInfo(info SelfHealingInfo) SelfHealingInfo {
	if info.LastAttempt != nil {
		last := *info.LastAttempt
		info.LastAttempt = &last
	}
	if info.NextAttempt != nil {
		next := *info.NextAttempt
		info.NextAttempt = &next
	}
	return info
}

// HealthSnapshot returns the same health data used by the SSR health page.
func HealthSnapshot() HealthResponse {
	jokeCount := models.GetJokesCount()
	pageContentMu.RLock()
	project := HealthProject{Name: brandingIdentity.Name, Tagline: brandingIdentity.Tagline, Description: brandingIdentity.Description}
	pageContentMu.RUnlock()
	healthStateMu.RLock()
	checks := healthChecks
	if healthChecks.Datasets != nil {
		checks.Datasets = make(map[string]string, len(healthChecks.Datasets))
		for key, status := range healthChecks.Datasets {
			checks.Datasets[key] = status
		}
	}
	mode, commit, buildDate := healthMode, healthCommit, healthBuildDate
	dbType, dbLocality := healthDBType, healthDBLocality
	operationalStatus, pendingRestart := healthOperationalStatus, healthPendingRestart
	degradedReasons := append([]string(nil), healthDegradedReasons...)
	var maintenance *MaintenanceInfo
	if healthMaintenance != nil {
		copyOfInfo := *healthMaintenance
		copyOfInfo.SelfHealing = cloneSelfHealingInfo(healthMaintenance.SelfHealing)
		maintenance = &copyOfInfo
	}
	features := healthFeatures
	cacheFallback := healthCacheFallback
	restartReasons := append([]string(nil), healthRestartReasons...)
	healthStateMu.RUnlock()
	checks.Datasets = make(map[string]string)
	checks.DatasetOrder = nil
	criticalDatasetFailure := false
	for _, registered := range health.Snapshot() {
		checks.DatasetOrder = append(checks.DatasetOrder, registered.Key)
		switch registered.Key {
		case "data_jokes":
			checks.DataJokes = registered.Status
		case "geoip_country":
			checks.GeoIPCountry = registered.Status
		case "geoip_asn":
			checks.GeoIPASN = registered.Status
		case "geoip_city_ipv4":
			checks.GeoIPCityV4 = registered.Status
		case "geoip_city_ipv6":
			checks.GeoIPCityV6 = registered.Status
		default:
			checks.Datasets[registered.Key] = registered.Status
		}
		criticalDatasetFailure = criticalDatasetFailure || registered.Critical && registered.Status == "error"
	}
	if !pendingRestart {
		restartReasons = nil
	}
	status := "healthy"
	if checks.Database == "error" || checks.Disk == "error" || criticalDatasetFailure {
		status = "unhealthy"
	} else if checks.Database == "degraded" || checks.Cache == "degraded" || checks.Cache == "error" || checks.Scheduler == "error" || healthDatasetDegraded(checks) {
		status = "degraded"
	}
	if operationalStatus != "" {
		status = operationalStatus
	} else if pendingRestart && status == "healthy" {
		status = "restart_required"
	}
	if (status == "healthy" || status == "restart_required") && len(degradedReasons) > 0 {
		status = "degraded"
	}
	if status != "degraded" {
		degradedReasons = nil
	}
	if status != "maintenance" {
		maintenance = nil
	}
	var databaseFeature *HealthDatabase
	if dbLocality == "remote" {
		databaseFeature = &HealthDatabase{Fallback: checks.Database == "degraded"}
	}
	return HealthResponse{
		Project:         project,
		Status:          status,
		PendingRestart:  pendingRestart,
		RestartReason:   restartReasons,
		DegradedReasons: degradedReasons,
		Maintenance:     maintenance,
		Version:         AssetVersion,
		GoVersion:       runtime.Version(),
		Build:           HealthBuild{Commit: commit, Date: buildDate},
		Uptime:          formatCompactHealthUptime(time.Since(healthStartedAt)),
		Mode:            mode,
		DBType:          dbType,
		DBLocality:      dbLocality,
		Timestamp:       time.Now().UTC().Truncate(time.Second),
		Features:        HealthFeatures{Tor: features.Tor, I2P: features.I2P, GeoIP: "active", Cache: HealthCache{Fallback: cacheFallback}, Database: databaseFeature},
		Checks:          checks,
		Stats:           withJokeCount(currentHealthStats(), jokeCount),
	}
}

// RefreshHealthSnapshot publishes one stable health document for the next
// scheduler interval, including a single active-connection sample.
func RefreshHealthSnapshot() {
	snapshot := HealthSnapshot()
	cachedHealthSnapshot.Lock()
	cachedHealthSnapshot.value = snapshot
	cachedHealthSnapshot.loaded = true
	cachedHealthSnapshot.Unlock()
}

// CachedHealthSnapshot returns the shared document without changing its sampled
// fields until the next refresh.
func CachedHealthSnapshot() HealthResponse {
	cachedHealthSnapshot.RLock()
	loaded := cachedHealthSnapshot.loaded
	snapshot := cloneHealthResponse(cachedHealthSnapshot.value)
	cachedHealthSnapshot.RUnlock()
	if !loaded {
		RefreshHealthSnapshot()
		cachedHealthSnapshot.RLock()
		snapshot = cloneHealthResponse(cachedHealthSnapshot.value)
		cachedHealthSnapshot.RUnlock()
	}
	return snapshot
}

func cloneHealthResponse(snapshot HealthResponse) HealthResponse {
	snapshot.RestartReason = append([]string(nil), snapshot.RestartReason...)
	snapshot.DegradedReasons = append([]string(nil), snapshot.DegradedReasons...)
	snapshot.Checks.DatasetOrder = append([]string(nil), snapshot.Checks.DatasetOrder...)
	if snapshot.Checks.Datasets != nil {
		checks := make(map[string]string, len(snapshot.Checks.Datasets))
		for key, status := range snapshot.Checks.Datasets {
			checks[key] = status
		}
		snapshot.Checks.Datasets = checks
	}
	if snapshot.Maintenance != nil {
		maintenance := *snapshot.Maintenance
		maintenance.SelfHealing = cloneSelfHealingInfo(snapshot.Maintenance.SelfHealing)
		snapshot.Maintenance = &maintenance
	}
	if snapshot.Features.Database != nil {
		database := *snapshot.Features.Database
		snapshot.Features.Database = &database
	}
	return snapshot
}

func healthDatasetDegraded(checks HealthChecks) bool {
	for _, status := range []string{checks.GeoIPCountry, checks.GeoIPASN, checks.GeoIPCityV4, checks.GeoIPCityV6} {
		if status == "degraded" || status == "error" {
			return true
		}
	}
	for _, status := range checks.Datasets {
		if status == "degraded" || status == "error" {
			return true
		}
	}
	return false
}

func withJokeCount(stats HealthStats, count int) HealthStats {
	stats.JokesTotal = count
	return stats
}

func formatCompactHealthUptime(uptime time.Duration) string {
	if uptime < 0 {
		uptime = 0
	}
	seconds := int64(uptime.Seconds())
	if seconds < 60 {
		return strconv.FormatInt(seconds, 10) + "s"
	}
	days := seconds / 86400
	seconds %= 86400
	hours := seconds / 3600
	seconds %= 3600
	minutes := seconds / 60
	parts := make([]string, 0, 3)
	if days > 0 {
		parts = append(parts, strconv.FormatInt(days, 10)+"d")
	}
	if hours > 0 {
		parts = append(parts, strconv.FormatInt(hours, 10)+"h")
	}
	if minutes > 0 {
		parts = append(parts, strconv.FormatInt(minutes, 10)+"m")
	}
	return strings.Join(parts, " ")
}

func formatHealthDate(value string, request *http.Request, language string) string {
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return i18n.FormatTime(request, parsed, language)
	}
	return "Unknown"
}

func formatLocalizedTimestamp(value string, request *http.Request, language string) string {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, value)
	}
	if err != nil {
		return value
	}
	return i18n.FormatTime(request, parsed, language)
}

func localizeHealthDisplay(health *HealthResponse, request *http.Request, language string) {
	if health == nil {
		return
	}
	health.Build.DisplayDate = formatHealthDate(health.Build.Date, request, language)
	health.TimestampDisplay = i18n.FormatTime(request, health.Timestamp, language)
	health.UptimeDisplay = commonformat.Duration(time.Since(healthStartedAt), language)
	if health.Maintenance == nil {
		return
	}
	health.Maintenance.SinceDisplay = formatLocalizedTimestamp(health.Maintenance.Since, request, language)
	if value := health.Maintenance.SelfHealing.LastAttempt; value != nil {
		display := formatLocalizedTimestamp(*value, request, language)
		health.Maintenance.SelfHealing.LastAttemptDisplay = &display
	}
	if value := health.Maintenance.SelfHealing.NextAttempt; value != nil {
		display := formatLocalizedTimestamp(*value, request, language)
		health.Maintenance.SelfHealing.NextAttemptDisplay = &display
	}
}

// ServeHome serves the home page
func ServeHome(c *RequestContext) {
	theme := getTheme(c)
	homepage, err := homepageData(c.Request)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	data := commonPageData(c, homepage.Title, homepage.Description, "home")
	data.Theme = theme
	data.Homepage = homepage

	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeServerInfo renders public server information pages defined by IDEA.md.
func ServeServerInfo(c *RequestContext) {
	page := path.Base(c.Request.URL.Path)
	if page == "healthz" {
		ServeHealth(c)
		return
	}
	pageLanguage := requestLanguage(c.Request)
	content := map[string]struct {
		title, description string
		sections           []ContentSection
	}{
		"about": {"About", "About Jokes", []ContentSection{
			{Title: "What Jokes does", Body: "Jokes is a public, read-only API and web catalog for more than 5,160 curated jokes across 16 categories. It supports one-line jokes and setup/punchline pairs."},
			{Title: "Features", Body: "Browse and search jokes, filter by category, retrieve a joke by ID, use REST or GraphQL, or query the service with the jokes-cli companion."},
			{Title: "Version", Body: "Running version " + AssetVersion + "."},
			{Title: "Project", Body: "Source code and issue tracking are available at https://github.com/apimgr/jokes."},
		}},
		"help": {"Help", "How to use Jokes", []ContentSection{
			{Title: "Getting started", Body: "Open Browse to search or filter the curated collection, or use this live endpoint for one random joke.", Example: "curl -q -LSsf " + BuildURL(c.Request, APIBasePath()+"/jokes/random")},
			{Title: "API access", Body: "The versioned API is available under " + APIBasePath() + "/. Joke retrieval is public and read-only; no token is required. Start at the Swagger or GraphQL reference below to inspect the full API."},
			{Title: "Plain text", Body: "For supported joke GET endpoints, append .txt or send Accept: text/plain to receive plain text."},
			{Title: "Features", Body: "Use Browse to search by keyword or choose a category, open any joke to copy its UUID, and use the versioned REST or GraphQL API from a script. MCP clients use the MCP help page and a linked owner token; the jokes-cli client supports shell workflows.", Example: "curl -q -LSsf '" + BuildURL(c.Request, APIBasePath()+"/jokes/search?q=programming") + "'\ncurl -q -LSsf '" + BuildURL(c.Request, APIBasePath()+"/jokes/categories/nerdy") + "'\ncurl -q -LSsf -H 'Accept: text/plain' '" + BuildURL(c.Request, APIBasePath()+"/jokes/random") + "'\ncurl -q -LSsf -X POST '" + BuildURL(c.Request, APIBasePath()+"/server/graphql") + "' -H 'Content-Type: application/json' --data '{\"query\":\"{ randomJoke { id joke setup delivery categories } }\"}'"},
			{Title: "FAQ", Body: "Do I need a token? No, public joke retrieval is read-only and requires no token. Can I submit or edit jokes? No, the curated catalog is maintained by project releases. Which API should I use? REST is suitable for simple requests, GraphQL for selecting fields, and MCP for compatible assistants using a linked owner token."},
			{Title: "Troubleshooting", Body: "A 404 for a joke UUID means that identifier is not in the active collection; use a UUID from a current response. A 429 means the request limit was reached; wait for the Retry-After interval before retrying. For plain text, use a supported GET route with .txt or Accept: text/plain. MCP accepts POST and requires a linked Bearer token; check the MCP protocol headers if a request is rejected."},
		}},
		"healthz": {"Service health", "Jokes service health", []ContentSection{
			{Title: "Status", Body: "The service is responding to HTTP requests."},
			{Title: "Collection", Body: commonformat.Count(int64(models.GetJokesCount()), pageLanguage) + " jokes in " + commonformat.Count(int64(len(models.GetCategories())), pageLanguage) + " categories."},
			{Title: "Version", Body: "Running version " + AssetVersion + "."},
		}},
		"dpo":     {"Data protection officer", "Data protection contact information", nil},
		"privacy": {"Privacy", "Jokes privacy information", nil},
		"terms": {"Terms", "Jokes service terms", []ContentSection{
			{Title: "Acceptance", Body: "Using Jokes means accepting these terms. Stop using the service if you do not agree."},
			{Title: "Acceptable use", Body: "Do not use the service unlawfully, abuse other people, attempt to bypass rate limits or access controls, or test beyond the security policy at /server/security/policy."},
			{Title: "Liability", Body: "The service is provided as is, without warranty of any kind. To the extent permitted by law, the operator is not liable for loss arising from its use."},
			{Title: "Changes", Body: "The terms may change; the current text on this page applies from the moment it is published."},
			{Title: "Governing law", Body: "The laws of the United States apply, without regard to conflict-of-law rules, unless the operator's own terms name another jurisdiction."},
		}},
		"security": {"Security", "Security reporting and disclosure policy", []ContentSection{
			{Title: "Reporting a vulnerability", Body: "Please report security vulnerabilities privately. Do not include secrets or personal data in a public issue.", LinkLabel: "Open a private GitHub security advisory", LinkURL: "https://github.com/apimgr/jokes/security/advisories/new"},
			{Title: "Disclosure policy", Body: "Reports should describe a reproducible security issue affecting this application. Do not test systems or data that you do not own.", LinkLabel: "Read the disclosure policy", LinkURL: "/server/security/policy"},
			{Title: "Acknowledgments", Body: "Researchers may request attribution in a private report.", LinkLabel: "View security acknowledgments", LinkURL: "/server/security/thanks"},
		}},
		"policy": {"Security policy", "Responsible vulnerability disclosure policy", []ContentSection{
			{Title: "Scope", Body: "The application served at {fqdn} and its API are in scope, along with other configured DOMAIN hosts and Tor or I2P addresses when published."},
			{Title: "Out of scope", Body: "Denial of service and volumetric testing, social engineering of operators or users, physical attacks, findings in third-party services or dependencies without an exploitable path here, automated scanner output without demonstrated impact, and missing best-practice headers on non-sensitive pages are out of scope."},
			{Title: "Coordinated disclosure", Body: "Please report privately through /server/security and allow 90 days from the report to publish. The window ends early once a fix is released and may be extended by agreement."},
			{Title: "Safe harbor", Body: "Good-faith research that follows this policy, avoids privacy violations and service disruption, accesses only what is needed to show the issue, and stops once it has done so is authorized. No legal action will be taken for such research."},
			{Title: "Reporting", Body: "Report a vulnerability privately using the contact options on /server/security."},
		}},
		"thanks": {"Security acknowledgments", "Acknowledgments for security reports", []ContentSection{
			{Title: "Recognition", Body: "No public acknowledgments have been published. Researchers may request attribution in a private report."},
		}},
		"mcp": {"MCP integration", "Connect an MCP client to Jokes", []ContentSection{
			{Title: "Transport", Body: "Jokes supports stateless Streamable HTTP JSON-RPC using protocol revision 2026-07-28. The /api/mcp and /mcp paths are aliases. MCP requires a linked owner Bearer token; browser cookies and operator tokens are not accepted."},
			{Title: "Behavior and limits", Body: "MCP accepts POST requests only, validates Origin, and uses the same API rate limits. The token determines which owner-scoped tools are available; public joke tools are read-only."},
		}},
	}
	pageContent, ok := content[page]
	if !ok {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	data := commonPageData(c, pageContent.title, pageContent.description, "server-info")
	data.ServerPage = page
	data.Sections = pageContent.sections
	if page == "about" {
		data.Title, data.Description = data.BrandName, data.BrandDescription
		data.SEO = pageSEO(data.BrandName, data.BrandDescription, RequestOrigin(c)+c.Request.URL.Path, page)
		data.CanonicalURL = data.SEO.CanonicalURL
		data.Sections = []ContentSection{
			{Title: "About", Body: data.BrandDescription},
			{Title: "Features", Body: fmt.Sprintf("Browse and search %s curated jokes across %s categories; filter by category; retrieve jokes by UUID; use REST, GraphQL, or the authenticated read-only MCP endpoint; run the jokes-cli client; receive HTML, JSON, or plain-text responses.", commonformat.Count(int64(data.TotalJokes), data.Language), commonformat.Count(int64(data.TotalCategories), data.Language))},
			{Title: "Version", Body: fmt.Sprintf("%s (built %s)", data.Version, data.BuildDateDisplay)},
			{Title: "GitHub", LinkLabel: i18n.T(data.Language, "server_info.about.section.3"), LinkURL: "https://github.com/apimgr/jokes"},
			{Title: "Documentation", LinkLabel: i18n.T(data.Language, "server_info.help.api_docs_heading"), LinkURL: "https://github.com/apimgr/jokes/tree/main/docs"},
		}
	}
	if page == "help" {
		features := HealthSnapshot().Features
		data.TorEnabled, data.TorAddress = features.Tor.Enabled && features.Tor.Running && features.Tor.Hostname != "", features.Tor.Hostname
		data.I2PEnabled, data.I2PAddress = features.I2P.Enabled && features.I2P.Running && features.I2P.Hostname != "", features.I2P.Hostname
	}
	if page == "policy" {
		discoveryMu.RLock()
		data.SecurityPolicy = discovery.securityPolicy
		discoveryMu.RUnlock()
		if data.SecurityPolicy != "" {
			data.Sections = nil
		} else {
			for index := range data.Sections {
				data.Sections[index].Body = strings.ReplaceAll(data.Sections[index].Body, "{fqdn}", data.RequestFQDN)
			}
		}
	}
	if page == "security" {
		discoveryMu.RLock()
		securitySettings := discovery
		discoveryMu.RUnlock()
		if securitySettings.reportURL != "" {
			data.SecurityContacts = append(data.SecurityContacts, SecurityContactLink{TypeKey: "server_info.security.contact_github", URL: securitySettings.reportURL})
		}
		if securityID := CurrentSecurityID(time.Now()); contactEnabled && securityID != "" {
			data.SecurityContacts = append(data.SecurityContacts, SecurityContactLink{TypeKey: "server_info.security.contact_form", URL: BuildURL(c.Request, "/server/contact?security_id="+url.QueryEscape(securityID))})
		}
		if validEmail(securitySettings.securityContact) {
			data.SecurityContacts = append(data.SecurityContacts, SecurityContactLink{TypeKey: "server_info.security.contact_email", URL: "mailto:" + securitySettings.securityContact})
		}
		data.SecurityExpires = securityExpiry(securitySettings, time.Now()).UTC()
		data.SecurityExpiresDisplay = i18n.FormatDateForRequest(c.Request, data.SecurityExpires, data.Language)
		if key := activePGPPublicKey(securitySettings.pgpPublicKeyPath); securitySettings.publishPGPKey && key != nil {
			data.SecurityEncryptionURL = BuildURL(c.Request, "/.well-known/pgp-key.asc")
		}
		if contactEnabled {
			data.SecurityOtherReportURL = BuildURL(c.Request, "/server/contact")
		}
	}
	if page == "privacy" {
		data.Sections = []ContentSection{
			{Title: i18n.T(data.Language, "server_info.privacy.cookie_policy"), Body: privacyCookieText(data.Privacy, data.Language)},
			{Title: i18n.T(data.Language, "server_info.privacy.data_collection_heading"), Body: i18n.T(data.Language, "server_info.privacy.data_collection")},
			{Title: i18n.T(data.Language, "server_info.privacy.data_usage_heading"), Body: privacyDataUsage(data.Privacy.Sold, data.Language)},
			{Title: i18n.T(data.Language, "server_info.privacy.data_security_heading"), Body: privacySecurityText(c, data.Language)},
			{Title: i18n.T(data.Language, "server_info.privacy.storage_heading"), Body: privacyStorageText(data.Privacy.StoredOnServer, data.Language) + "\n\n" + i18n.T(data.Language, "server_info.privacy.data_sharing") + ":\n" + privacySharingText(data.Privacy.Sharing, data.Language)},
			{Title: i18n.T(data.Language, "server_info.privacy.retention_heading"), Body: privacyRetentionText(data.Privacy, data.Language)},
		}
	}
	if page == "help" {
		data.HubLinks = RegisteredHubPages("/server/help", data.Language)
	} else if page == "mcp" {
		data.ParentHub = "help"
		data.MCPURL = BuildURL(c.Request, APIBasePath()+"/server/mcp")
		data.MCPAliases = []string{BuildURL(c.Request, "/api/mcp"), BuildURL(c.Request, "/mcp")}
		data.MCPTools = append([]MCPToolInfo(nil), mcpToolCatalog...)
		data.MCPProjectText = localizedMCPProjectText(c.Request)
	} else if page == "security" && contactEnabled {
		if securityID := CurrentSecurityID(time.Now()); securityID != "" {
			data.SecurityReportURL = BuildURL(c.Request, "/server/contact?security_id="+url.QueryEscape(securityID))
		}
		data.ContactAbuseURL = BuildURL(c.Request, "/server/contact?type=abuse")
		data.ContactDMCAURL = BuildURL(c.Request, "/server/contact?type=dmca")
		data.ContactPrivacyURL = BuildURL(c.Request, "/server/contact?type=privacy")
	} else if page == "thanks" {
		if store, _ := securityReportStorage(); store != nil {
			entries, err := store.SecurityThanks(c.Request.Context())
			if err != nil {
				log.Printf("WARN security.thanks_read_failed")
			} else {
				data.SecurityThanks = entries
				if len(entries) > 0 && len(data.Sections) > 0 {
					data.Sections[0].Body = "Researchers who opted in to public acknowledgment are listed below."
				}
			}
		}
	}
	c.HTML(http.StatusOK, "base.tmpl", data)
}

func privacyDataUsage(sold bool, language string) string {
	key := "server_info.privacy.data_usage"
	if sold {
		key = "server_info.privacy.data_usage_if_sold"
	}
	return i18n.T(language, key)
}

func privacySecurityText(c *RequestContext, language string) string {
	connectionKey := "server_info.privacy.data_security_http"
	if requestIsHTTPS(c) {
		connectionKey = "server_info.privacy.data_security_https"
	}
	return i18n.T(language, "server_info.privacy.data_security") + "\n\n" + i18n.T(language, connectionKey)
}

func privacyStorageText(stored bool, language string) string {
	if stored {
		return i18n.T(language, "server_info.privacy.storage_server")
	}
	return i18n.T(language, "server_info.privacy.storage_external")
}

func privacyRetentionText(settings PrivacySettings, language string) string {
	period := ""
	if settings.RetentionPeriods != nil {
		period = strings.TrimSpace(settings.RetentionPeriods[language])
		if period == "" {
			period = strings.TrimSpace(settings.RetentionPeriods["default"])
		}
	}
	if period == "" {
		period = strings.TrimSpace(settings.RetentionPeriod)
	}
	if period == "" {
		period = i18n.T(language, "server_info.privacy.retention_default")
	}
	return period
}

func privacySharingText(entries []PrivacySharing, language string) string {
	if len(entries) == 0 {
		return i18n.T(language, "server_info.privacy.no_sharing")
	}
	var lines []string
	for _, entry := range entries {
		lines = append(lines, i18n.TranslateFormat(language, "server_info.privacy.data_sharing_entry", map[string]string{"condition": entry.Condition, "when": entry.When, "data": entry.Data}))
	}
	return strings.Join(lines, "\n")
}

func privacyCookieText(settings PrivacySettings, language string) string {
	settings.EssentialDescription = i18n.T(language, "privacy.cookies.essential")
	settings.PreferencesDescription = i18n.T(language, "privacy.cookies.preferences")
	settings.AnalyticsDescription = i18n.T(language, "privacy.cookies.analytics")
	if settings.Sold {
		settings.AnalyticsSuffix = i18n.T(language, "privacy.cookies.analytics_suffix_sold")
	} else {
		settings.AnalyticsSuffix = i18n.T(language, "privacy.cookies.analytics_suffix_not_sold")
	}
	lines := []string{i18n.TranslateFormat(language, "server_info.privacy.cookie_essential", map[string]string{"description": settings.EssentialDescription})}
	if settings.PreferencesEnabled {
		lines = append(lines, i18n.TranslateFormat(language, "server_info.privacy.cookie_preferences", map[string]string{"description": settings.PreferencesDescription}))
	}
	if settings.AnalyticsEnabled && trackingProviderName(settings.Tracking.Type) != "" {
		lines = append(lines, i18n.TranslateFormat(language, "server_info.privacy.cookie_analytics_provider", map[string]string{"description": settings.AnalyticsDescription, "provider": trackingProviderName(settings.Tracking.Type)}))
	} else if settings.AnalyticsEnabled {
		lines = append(lines, i18n.T(language, "server_info.privacy.cookie_analytics_unconfigured"))
	} else {
		lines = append(lines, i18n.T(language, "server_info.privacy.cookie_analytics_disabled"))
	}
	return strings.Join(lines, "\n")
}

// ServeSecurityReportStatus renders the token-gated, non-sensitive report state.
func ServeSecurityReportStatus(c *RequestContext) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Robots-Tag", "noindex, nofollow")
	tokenValue := c.Query("token")
	c.Request.URL.RawQuery = ""
	c.Request.URL.ForceQuery = false
	c.Request.RequestURI = c.Request.URL.Path
	store, _ := securityReportStorage()
	if store == nil {
		ServeNotFound(c)
		return
	}
	var status database.SecurityReportStatus
	var err error
	if c.Request.Method == http.MethodHead {
		status, err = store.SecurityReportStatusHead(c.Request.Context(), c.Param("tracking_id"), tokenValue, time.Now())
	} else {
		status, err = store.SecurityReportStatus(c.Request.Context(), c.Param("tracking_id"), tokenValue, time.Now())
	}
	if err != nil {
		ServeNotFound(c)
		return
	}
	data := commonPageData(c, "Report status", "Private status for your security report", "security-report-status")
	data.SecurityReportStatus = &status
	if status.DisclosureDate != "" {
		data.SecurityReportDisclosureDisplay = status.DisclosureDate
		if disclosure, parseErr := time.Parse("2006-01-02", status.DisclosureDate); parseErr == nil {
			data.SecurityReportDisclosureDisplay = i18n.FormatDateInZone(disclosure, data.Language, "UTC")
		}
	}
	data.SecurityReportUpdatedDisplay = i18n.FormatTime(c.Request, status.UpdatedAt, data.Language)
	data.SecurityReportStatusLabel = securityReportStatusLabel(status.Status)
	c.HTML(http.StatusOK, "base.tmpl", data)
}

func securityReportStatusLabel(status string) string {
	switch status {
	case "received":
		return "Received"
	case "triaged":
		return "Triaged"
	case "confirmed":
		return "Confirmed"
	case "patching":
		return "Patching"
	case "disclosed":
		return "Disclosed"
	case "wont_fix":
		return "Won't Fix"
	default:
		return "Received"
	}
}

// ServeHealth renders the same public-safe health snapshot as JSON, text, or HTML.
func ServeHealth(c *RequestContext) {
	health := CachedHealthSnapshot()
	accept := c.GetHeader("Accept")
	if acceptsMediaType(accept, "application/json") || accept == "" && commonhttputil.IsOurCLIClient(c.Request) {
		c.JSON(healthHTTPStatus(health.Status), health)
		return
	}
	if healthTextClient(c, accept) {
		language := i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language"))
		localizeHealthDisplay(&health, c.Request, language)
		c.Data(healthHTTPStatus(health.Status), "text/plain; charset=utf-8", []byte(formatHealthText(health, language)))
		return
	}
	data := commonPageData(c, "Jokes - Health Status", "Public service health and component status", "health")
	localizeHealthDisplay(&health, c.Request, data.Language)
	data.Health = &health
	data.Maintenance = health.Maintenance
	data.HealthChecks = []HealthCheck{
		{Key: "database", Name: "Database", Status: health.Checks.Database},
		{Key: "cache", Name: "Cache", Status: health.Checks.Cache},
		{Key: "disk", Name: "Disk", Status: health.Checks.Disk},
		{Key: "scheduler", Name: "Scheduler", Status: health.Checks.Scheduler},
	}
	if health.Features.Tor.Enabled {
		data.HealthChecks = append(data.HealthChecks, HealthCheck{Key: "tor", Name: "Tor", Status: health.Checks.Tor})
	}
	if health.Features.I2P.Enabled {
		data.HealthChecks = append(data.HealthChecks, HealthCheck{Key: "i2p", Name: "I2P", Status: health.Checks.I2P})
	}
	for _, key := range healthDatasetKeys(health.Checks) {
		if status, ok := healthDatasetStatus(health.Checks, key); ok {
			data.HealthChecks = append(data.HealthChecks, HealthCheck{Key: key, Name: key, Status: status})
		}
	}
	data.HealthFeatures = []HealthFeature{
		{Key: "tor", Name: "Tor", Enabled: health.Features.Tor.Enabled, Status: health.Features.Tor.Status, Details: health.Features.Tor.State, Address: health.Features.Tor.Hostname, AddressID: "health-tor-address"},
		{Key: "i2p", Name: "I2P", Enabled: health.Features.I2P.Enabled, Status: health.Features.I2P.Status, Details: health.Features.I2P.State, Provider: health.Features.I2P.Provider, Address: health.Features.I2P.Hostname, AddressID: "health-i2p-address"},
		{Key: "geoip", Name: "GeoIP", Enabled: true, Status: boolFeatureStatus(true)},
	}
	if health.Features.Database != nil {
		fallback := health.Features.Database.Fallback
		data.HealthFeatures = append(data.HealthFeatures, HealthFeature{
			Key: "database", Name: "Database fallback", Enabled: fallback, Status: boolFeatureStatus(fallback),
		})
	}
	data.HealthStatRows = []HealthStat{
		{Name: "Total requests", Value: commonformat.Count(health.Stats.RequestsTotal, data.Language)},
		{Name: "Requests in the last 24 hours", Value: commonformat.Count(health.Stats.Requests24h, data.Language)},
		{Name: "Active connections", Value: commonformat.Count(int64(health.Stats.ActiveConns), data.Language)},
		{Name: "Jokes", Value: commonformat.Count(int64(health.Stats.JokesTotal), data.Language)},
	}
	c.HTML(healthHTTPStatus(health.Status), "base.tmpl", data)
}

func healthTextClient(c *RequestContext, accept string) bool {
	if acceptsMediaType(accept, "application/json") || acceptsMediaType(accept, "text/html") {
		return false
	}
	if acceptsMediaType(accept, "text/plain") {
		return true
	}
	return commonhttputil.IsNonInteractiveClient(c.Request)
}

func healthHTTPStatus(status string) int {
	if status == "unhealthy" || status == "maintenance" || status == "shutting_down" {
		return http.StatusServiceUnavailable
	}
	return http.StatusOK
}

func boolFeatureStatus(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

func formatHealthText(health HealthResponse, language ...string) string {
	lang := "en"
	if len(language) != 0 && language[0] != "" {
		lang = language[0]
	}
	translate := func(key string) string { return i18n.T(lang, key) }
	translateOr := func(key, fallback string) string {
		if i18n.HasTranslation(lang, key) {
			return translate(key)
		}
		return fallback
	}
	buildDateDisplay := health.Build.DisplayDate
	if buildDateDisplay == "" {
		buildDateDisplay = formatHealthDate(health.Build.Date, nil, lang)
	}
	timestampDisplay := health.TimestampDisplay
	if timestampDisplay == "" {
		timestampDisplay = i18n.FormatTimeInZone(health.Timestamp, lang, i18n.ConfiguredServerTimezone())
	}
	projectLine := health.Project.Name
	if health.Project.Tagline != "" {
		projectLine += " - " + health.Project.Tagline
	}
	statusLabel := translateOr("health.status."+health.Status, "Unknown")
	featureStatus := func(status string) string {
		key := "health.feature.status." + status
		if i18n.HasTranslation(lang, key) {
			return translate(key)
		}
		return status
	}
	featureLine := func(name, status, hostname string) string {
		line := "  " + name + ": " + featureStatus(status)
		if hostname != "" {
			line += " - " + hostname
		}
		return line
	}
	lines := []string{
		projectLine,
		"",
		"Status: " + statusLabel,
	}
	if len(health.DegradedReasons) > 0 {
		lines = append(lines, translate("health.degraded_reasons_title"))
		for _, reason := range health.DegradedReasons {
			lines = append(lines, "  "+translate("health.degraded_reasons."+reason))
		}
	}
	if health.PendingRestart {
		lines = append(lines, translate("health.restart_required"))
		if len(health.RestartReason) > 0 {
			lines = append(lines, "  "+translate("health.restart_reasons")+": "+translate("health.restart_reason_message"))
		}
	}
	if health.Maintenance != nil {
		maintenance := health.Maintenance
		enabledLabel := "disabled"
		if maintenance.SelfHealing.Enabled {
			enabledLabel = "enabled"
		}
		exhaustedLabel := "health.self_healing_not_exhausted"
		if maintenance.SelfHealing.Exhausted {
			exhaustedLabel = "health.self_healing_exhausted"
		}
		lines = append(lines,
			translate("health.maintenance_heading"),
			"  "+translate("health.maintenance_reason")+": "+maintenance.Reason,
			"  "+translate("health.maintenance_message")+": "+maintenance.Message,
			"  "+translate("health.maintenance_since")+": "+maintenance.SinceDisplay,
			"  "+translate("health.self_healing_enabled")+": "+translate("health.feature.status."+enabledLabel),
			"  "+translate("health.self_healing_exhausted")+": "+translate(exhaustedLabel),
			"  "+translate("health.self_healing_attempts")+": "+strconv.Itoa(maintenance.SelfHealing.Attempts),
			"  "+translate("health.self_healing_last_attempt")+": "+optionalDisplayValue(maintenance.SelfHealing.LastAttemptDisplay),
			"  "+translate("health.self_healing_next_attempt")+": "+optionalDisplayValue(maintenance.SelfHealing.NextAttemptDisplay),
		)
	}
	lines = append(lines,
		"Version: "+health.Version,
		"Go version: "+health.GoVersion,
		"Build commit: "+health.Build.Commit,
		"Build date: "+buildDateDisplay,
		"Uptime: "+health.UptimeDisplay,
		"Mode: "+health.Mode,
		"Checked: "+timestampDisplay,
		translate("health.features"),
		featureLine(translate("health.feature.name.tor"), health.Features.Tor.Status, health.Features.Tor.Hostname),
		featureLine(translate("health.feature.name.i2p"), health.Features.I2P.Status, health.Features.I2P.Hostname),
		featureLine(translate("health.feature.name.geoip"), boolFeatureStatus(true), ""),
		translate("health.component_status"),
	)
	appendCheck := func(key, status string) {
		label := healthCheckLabel(lang, key, key)
		statusLabel := translateOr("health.check_status."+status, status)
		lines = append(lines, "  "+label+": "+statusLabel)
	}
	appendCheck("database", health.Checks.Database)
	appendCheck("cache", health.Checks.Cache)
	appendCheck("disk", health.Checks.Disk)
	appendCheck("scheduler", health.Checks.Scheduler)
	if health.Features.Tor.Enabled {
		appendCheck("tor", health.Checks.Tor)
	}
	if health.Features.I2P.Enabled {
		appendCheck("i2p", health.Checks.I2P)
	}
	for _, key := range healthDatasetKeys(health.Checks) {
		if status, ok := healthDatasetStatus(health.Checks, key); ok {
			appendCheck(key, status)
		}
	}
	lines = append(lines,
		translate("health.statistics"),
		"  "+translate("health.stats.total_requests")+": "+commonformat.Count(health.Stats.RequestsTotal, lang),
		"  "+translate("health.stats.requests_24h")+": "+commonformat.Count(health.Stats.Requests24h, lang),
		"  "+translate("health.stats.active_connections")+": "+commonformat.Count(int64(health.Stats.ActiveConns), lang),
		"  "+translate("health.stats.jokes")+": "+commonformat.Count(int64(health.Stats.JokesTotal), lang),
	)
	return strings.Join(lines, "\n") + "\n"
}

func optionalDisplayValue(value *string) string {
	if value == nil {
		return "—"
	}
	return *value
}

// FormatHealthAPIText returns the machine-oriented PART13 flat text format.
func FormatHealthAPIText(health HealthResponse) string {
	lines := []string{
		"project.name: " + health.Project.Name,
		"project.tagline: " + health.Project.Tagline,
		"project.description: " + health.Project.Description,
		"status: " + health.Status,
	}
	if len(health.DegradedReasons) > 0 {
		lines = append(lines, "degraded_reasons: "+strings.Join(health.DegradedReasons, ", "))
	}
	if health.PendingRestart {
		lines = append(lines, "pending_restart: true")
		if len(health.RestartReason) > 0 {
			lines = append(lines, "restart_reason: "+strings.Join(health.RestartReason, ", "))
		}
	}
	if health.Maintenance != nil {
		maintenance := health.Maintenance
		lines = append(lines,
			"maintenance.reason: "+maintenance.Reason,
			"maintenance.message: "+maintenance.Message,
			"maintenance.since: "+maintenance.Since,
			"maintenance.self_healing.enabled: "+strconv.FormatBool(maintenance.SelfHealing.Enabled),
			"maintenance.self_healing.exhausted: "+strconv.FormatBool(maintenance.SelfHealing.Exhausted),
			"maintenance.self_healing.attempts: "+strconv.Itoa(maintenance.SelfHealing.Attempts),
			"maintenance.self_healing.last_attempt: "+optionalTextValue(maintenance.SelfHealing.LastAttempt),
			"maintenance.self_healing.next_attempt: "+optionalTextValue(maintenance.SelfHealing.NextAttempt),
		)
	}
	lines = append(lines,
		"version: "+health.Version,
		"go_version: "+health.GoVersion,
		"build.commit: "+health.Build.Commit,
		"build.date: "+health.Build.Date,
		"uptime: "+health.Uptime,
		"mode: "+health.Mode,
		"timestamp: "+health.Timestamp.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z"),
		"features.tor: "+apiOverlayStatus(health.Features.Tor.Status, health.Features.Tor.Hostname, "", ""),
		"features.i2p: "+apiOverlayStatus(health.Features.I2P.Status, health.Features.I2P.Hostname, health.Features.I2P.Provider, health.Features.I2P.State),
		"features.geoip: "+health.Features.GeoIP,
		"features.cache.fallback: "+strconv.FormatBool(health.Features.Cache.Fallback),
		"checks.database: "+health.Checks.Database,
		"checks.cache: "+health.Checks.Cache,
		"checks.disk: "+health.Checks.Disk,
		"checks.scheduler: "+health.Checks.Scheduler,
	)
	if health.Features.Database != nil {
		lines = append(lines, "features.database.fallback: "+strconv.FormatBool(health.Features.Database.Fallback))
	}
	if health.Checks.Tor != "" {
		lines = append(lines, "checks.tor: "+health.Checks.Tor)
	}
	if health.Checks.I2P != "" {
		lines = append(lines, "checks.i2p: "+health.Checks.I2P)
	}
	for _, key := range healthDatasetKeys(health.Checks) {
		if status, ok := healthDatasetStatus(health.Checks, key); ok {
			lines = append(lines, "checks."+key+": "+status)
		}
	}
	lines = append(lines,
		"stats.requests_total: "+strconv.FormatInt(health.Stats.RequestsTotal, 10),
		"stats.requests_24h: "+strconv.FormatInt(health.Stats.Requests24h, 10),
		"stats.active_connections: "+strconv.Itoa(health.Stats.ActiveConns),
		"stats.jokes_total: "+strconv.Itoa(health.Stats.JokesTotal),
	)
	return strings.Join(lines, "\n") + "\n"
}

func optionalTextValue(value *string) string {
	if value == nil {
		return "null"
	}
	return *value
}

func apiOverlayStatus(status, hostname, provider, state string) string {
	if status == "" {
		status = "disabled"
	}
	parts := []string{status}
	if hostname != "" {
		parts = append(parts, hostname)
	}
	if provider != "" && provider != "none" {
		parts = append(parts, "provider="+provider)
	}
	if state != "" {
		parts = append(parts, "state="+state)
	}
	return strings.Join(parts, " ")
}

// ServeServerInfoJSON mirrors the public server information pages as JSON.
func ServeServerInfoJSON(c *RequestContext) {
	page := strings.TrimPrefix(c.Request.URL.Path, APIBasePath()+"/server/")
	if page == "contact" && !contactEnabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	data := map[string]any{"title": page, "url": "/server/" + page}
	switch page {
	case "about":
		brandName, brandTagline, brandDescription := currentBrandingIdentity()
		health := HealthSnapshot()
		language := i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language"))
		entry := currentPageContent("about")
		content := localizedPageContent(entry.Body, c.Request)
		content = expandPageContentVariables(content, c.Request, language)
		if strings.TrimSpace(content) == "" {
			content = fmt.Sprintf("# %s\n\n%s\n\n%s\n\n## Features\nThe catalog contains %s jokes across %s categories. Browse and search jokes, filter by category, retrieve records by UUID, or use the versioned REST API, GraphQL, and authenticated read-only MCP endpoint. The companion `jokes-cli` supports shell workflows.\n\n## Version\n%s (built %s).\n\n## Links\n[Source code and issue tracking](https://github.com/apimgr/jokes) · [Documentation](https://github.com/apimgr/jokes/tree/main/docs).\n\n## Third-party attribution\n[IP Geolocation by DB-IP](https://db-ip.com/).", brandName, brandTagline, brandDescription, commonformat.Count(int64(models.GetJokesCount()), language), commonformat.Count(int64(len(models.GetCategories())), language), AssetVersion, formatHealthDate(health.Build.Date, c.Request, language))
			entry.Format = "md"
		}
		data = map[string]any{"title": brandName, "content": content, "format": publicContentFormat(entry.Format)}
	case "help":
		pageContentMu.RLock()
		helpContent := localizedPageContent(helpPageContent, c.Request)
		pageContentMu.RUnlock()
		if strings.TrimSpace(helpContent) == "" {
			helpContent = "# Help\n\n## Getting started\nFetch a random joke with `curl -q -LSsf " + BuildURL(c.Request, APIBasePath()+"/jokes/random") + "`. Joke retrieval is public and read-only.\n\n## Features\nSearch jokes with `" + BuildURL(c.Request, APIBasePath()+"/jokes/search?q=programming") + "` or list categories with `" + BuildURL(c.Request, APIBasePath()+"/jokes/categories") + "`. Browse a category at `" + BuildURL(c.Request, APIBasePath()+"/jokes/categories/nerdy") + "`. For plain text, send `Accept: text/plain` to a supported joke GET endpoint. Use GraphQL for selected fields, MCP for compatible assistants with a linked owner token, and `jokes-cli` for shell workflows. API references: [Swagger](" + BuildURL(c.Request, "/server/docs/swagger") + ") and [GraphQL](" + BuildURL(c.Request, "/server/docs/graphql") + ").\n\n## FAQ\nPublic joke retrieval is free and requires no token. The catalog is curated and updated through releases; visitors cannot submit or edit jokes.\n\n## Troubleshooting\nA missing joke UUID returns 404; use a UUID from a current response. A 429 means the request limit was reached; wait for `Retry-After` before retrying. Append `.txt` or send `Accept: text/plain` for plain text on supported GET routes. MCP accepts POST and requires a linked Bearer token."
		}
		registeredHelpPages := RegisteredHubPages("/server/help", i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language")))
		pages := make([]map[string]string, 0, len(registeredHelpPages))
		for _, item := range registeredHelpPages {
			pages = append(pages, map[string]string{"title": item.Title, "path": item.Path})
		}
		health := HealthSnapshot()
		if health.Features.Tor.Enabled && health.Features.Tor.Running && health.Features.Tor.Hostname != "" {
			helpContent += "\n\n## Tor access\nUse Tor Browser to open the published onion address: " + health.Features.Tor.Hostname + ". Tor requests stay on the overlay and use the built-in contact challenge."
		}
		if health.Features.I2P.Enabled && health.Features.I2P.Running && health.Features.I2P.Hostname != "" {
			helpContent += "\n\n## I2P access\nConfigure an I2P router and address book, then open the published I2P address: " + health.Features.I2P.Hostname + ". I2P requests use the built-in contact challenge."
		}
		data = map[string]any{"title": "Help", "content": helpContent, "format": "markdown", "pages": pages}
	case "privacy":
		settings, _ := currentPrivacySettings()
		language := i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language"))
		retention := settings.RetentionPeriod
		if value := settings.RetentionPeriods[language]; value != "" {
			retention = value
		} else if value := settings.RetentionPeriods["default"]; value != "" {
			retention = value
		}
		if retention == "" {
			retention = privacyRetentionText(settings, language)
		}
		analyticsDescription := i18n.T(language, "privacy.cookies.analytics")
		if settings.Sold {
			analyticsDescription += " " + i18n.T(language, "privacy.cookies.analytics_suffix_sold")
		} else {
			analyticsDescription += " " + i18n.T(language, "privacy.cookies.analytics_suffix_not_sold")
		}
		services := make([]map[string]string, 0, len(settings.ThirdParty))
		for _, service := range settings.ThirdParty {
			services = append(services, map[string]string{"name": service.Name, "purpose": service.Purpose, "data_sent": service.DataSent, "policy_url": service.PolicyURL})
		}
		tracking := CurrentTrackingSettings()
		if trackingProviderName(tracking.Type) != "" {
			found := false
			for _, service := range services {
				if strings.EqualFold(service["name"], trackingProviderName(tracking.Type)) {
					found = true
					break
				}
			}
			if !found {
				services = append(services, map[string]string{"name": trackingProviderName(tracking.Type), "purpose": "Analytics", "data_sent": "Anonymized page views, browser type, country", "policy_url": ""})
			}
		}
		sharing := make([]map[string]string, 0, len(settings.Sharing))
		for _, entry := range settings.Sharing {
			sharing = append(sharing, map[string]string{"condition": entry.Condition, "when": entry.When, "data": entry.Data})
		}
		consentMessage := settings.ConsentMessage
		if settings.Sold && strings.Contains(consentMessage, "In accordance with the EU GDPR law") {
			consentMessage = i18n.T(language, "consent.message") + " " + i18n.T(language, "consent.ccpa_enabled")
		}
		if !settings.Sold && strings.Contains(consentMessage, "In accordance with the EU GDPR law") {
			consentMessage = i18n.T(language, "consent.message") + " " + i18n.T(language, "consent.ccpa_disabled")
		}
		data = map[string]any{
			"summary": map[string]any{"data_stored_on_server": settings.StoredOnServer, "data_sold": settings.Sold, "user_control": true},
			"cookies": map[string]any{
				"essential":   map[string]any{"enabled": true, "description": i18n.T(language, "privacy.cookies.essential")},
				"preferences": map[string]any{"enabled": settings.PreferencesEnabled, "description": i18n.T(language, "privacy.cookies.preferences")},
				"analytics":   map[string]any{"enabled": settings.AnalyticsEnabled, "description": analyticsDescription},
			},
			"data":        map[string]any{"sold": settings.Sold, "stored_on_server": settings.StoredOnServer, "sharing": sharing},
			"tracking":    map[string]any{"enabled": trackingProviderName(tracking.Type) != "" && settings.AnalyticsEnabled, "type": tracking.Type, "type_name": trackingProviderName(tracking.Type)},
			"retention":   map[string]any{"period": retention, "export_available": settings.ExportAvailable, "deletion_available": settings.DeletionAvailable},
			"third_party": map[string]any{"services": services},
			"ccpa":        map[string]any{"applicable": settings.Sold, "opt_out_url": "/server/privacy#ccpa-opt-out", "user_opted_out": cookieValue(c, "ccpa_opt_out") == "true" || PrivacySignal(c.Request) == "gpc"},
			"content":     map[string]any{"consent_message": consentMessage, "data_usage": privacyDataUsage(settings.Sold, language), "operator": expandPageContentVariables(localizedPageContent(currentPageContent("privacy").Body, c.Request), c.Request, language), "format": publicContentFormat(currentPageContent("privacy").Format)},
		}
	case "terms":
		entry := currentPageContent("terms")
		content := localizedPageContent(entry.Body, c.Request)
		content = expandPageContentVariables(content, c.Request, requestLanguage(c.Request))
		if strings.TrimSpace(content) == "" {
			content = "# Terms of Service\n\n## Acceptance\nUsing Jokes means accepting these terms. Stop using it if you do not agree.\n\n## Acceptable use\nDo not use the service unlawfully, abuse other people, attempt to bypass rate limits or access controls, or test beyond the security policy at /server/security/policy.\n\n## Liability\nThe service is provided as is, without warranty of any kind. To the extent permitted by law, the operator is not liable for loss arising from its use.\n\n## Changes\nThe terms may change; the current text on this page applies from the moment it is published.\n\n## Governing law\nThe laws of the United States apply, without regard to conflict-of-law rules, unless the operator's own terms name another jurisdiction."
			entry.Format = "md"
		}
		data = map[string]any{
			"title":   "Terms of Service",
			"content": content,
			"format":  publicContentFormat(entry.Format),
		}
	case "dpo":
		data = map[string]any{"name": contactDPOName, "email": resolvedDPOEmail(), "privacy_url": BuildURL(c.Request, "/server/privacy")}
	case "help/mcp":
		data = map[string]any{"enabled": true, "url": BuildURL(c.Request, APIBasePath()+"/server/mcp"), "aliases": []string{BuildURL(c.Request, "/api/mcp"), BuildURL(c.Request, "/mcp")}, "auth": map[string]string{"scheme": "Bearer"}, "tools": append([]MCPToolInfo(nil), mcpToolCatalog...), "project": localizedMCPProjectText(c.Request)}
	case "contact":
		data = contactDefinition(c)
	case "security":
		data = securityPageAPIData(c.Request)
	case "security/policy":
		data = map[string]any{"policy": "Report vulnerabilities privately through GitHub Security Advisories. Avoid accessing, modifying, or disrupting data or systems belonging to other people."}
	case "security/thanks":
		entries := make([]database.SecurityThanksEntry, 0)
		if store, _ := securityReportStorage(); store != nil {
			var err error
			entries, err = store.SecurityThanks(c.Request.Context())
			if err != nil {
				log.Printf("WARN security.thanks_read_failed")
				entries = make([]database.SecurityThanksEntry, 0)
			}
		}
		publicEntries := make([]map[string]string, 0, len(entries))
		for _, entry := range entries {
			publicEntries = append(publicEntries, map[string]string{
				"credit":   entry.Credit,
				"date":     entry.DisclosedOn,
				"severity": entry.Severity,
			})
		}
		data = map[string]any{"entries": publicEntries}
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": data})
}

func securityPageAPIData(request *http.Request) map[string]any {
	discoveryMu.RLock()
	settings := discovery
	discoveryMu.RUnlock()

	contacts := make([]map[string]string, 0, 3)
	if settings.reportURL != "" {
		contacts = append(contacts, map[string]string{"type": "github", "value": settings.reportURL})
	}
	if reportURL := securityReportURL(request); reportURL != "" {
		contacts = append(contacts, map[string]string{"type": "contact_form", "value": reportURL})
	}
	if settings.securityContact != "" {
		contacts = append(contacts, map[string]string{"type": "email", "value": settings.securityContact})
	}

	pgp := map[string]any{"available": false, "url": nil, "fingerprint": nil}
	if settings.publishPGPKey {
		if key := activePGPPublicKey(settings.pgpPublicKeyPath); key != nil {
			if fingerprint := pgpPublicFingerprint(key); fingerprint != "" {
				pgp = map[string]any{"available": true, "url": BuildURL(request, "/.well-known/pgp-key.asc"), "fingerprint": fingerprint}
			}
		}
	}
	result := map[string]any{
		"contacts":   contacts,
		"expires":    securityExpiry(settings, time.Now()).UTC().Format(time.RFC3339),
		"pgp":        pgp,
		"policy_url": BuildURL(request, "/server/security/policy"),
		"thanks_url": BuildURL(request, "/server/security/thanks"),
	}
	if contactEnabled {
		result["report_url"] = BuildURL(request, "/server/contact")
	}
	return result
}

// ServeDPO renders the privacy contact page with the configured operator contact.
func ServeDPO(c *RequestContext) {
	ServeServerInfo(c)
}

// ServeContact displays the currently supported private contact channels.
func ServeContact(c *RequestContext) {
	if !contactEnabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Cache-Control", "private, no-store")
	securityID := c.Query("security_id")
	securityMode := securityID != "" && ValidSecurityID(securityID, time.Now())
	if securityID != "" && !securityMode {
		logInvalidSecurityID(c, securityID)
	}
	data := commonPageData(c, "Contact", "Report security issues, terms violations, DMCA notices, or privacy requests", "contact")
	sent, parseErr := config.ParseBool(c.Query("sent"), false)
	if parseErr != nil {
		c.AbortWithStatusJSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": "sent must be a boolean"})
		return
	}
	data.ContactSent = sent
	if data.ContactSent {
		data.ContactSuccess = i18n.T(data.Language, "contact.success")
		if trackingID := strings.TrimSpace(c.Query("tracking_id")); validSecurityTrackingID(trackingID) {
			data.ContactSuccess = i18n.TranslateFormat(data.Language, "contact.success_tracking", map[string]string{"tracking_id": trackingID})
			acknowledged, parseErr := config.ParseBool(c.Query("ack"), false)
			if parseErr != nil {
				c.AbortWithStatusJSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": "ack must be a boolean"})
				return
			}
			if acknowledged {
				data.ContactSuccess += " " + i18n.T(data.Language, "contact.success_acknowledged")
			}
		}
	}
	data.ContactAbuseEmail = contactAbuseEmail
	data.ContactHoneypotEnabled = currentContactAntispamConfig().Honeypot
	data.ContactTypes = []string{"abuse", "dmca", "privacy"}
	if securityMode {
		data.ContactTypes = append(data.ContactTypes, "security")
		data.ContactSecurityID = securityID
	}
	typeName := strings.ToLower(strings.TrimSpace(c.Query("type")))
	if securityMode {
		typeName = "security"
	}
	if !containsContactType(data.ContactTypes, typeName) {
		data.ContactType = ""
	} else {
		data.ContactType = typeName
		data.ContactFields = contactFields(typeName)
		data.ContactValues = contactDefaultValues(typeName)
		data.ContactCaptcha = localizedContactCaptcha(c, data.Language)
		data.ContactFormToken = newContactFormToken(time.Now())
	}
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeContactAPI returns the machine-readable report-form definition.
func ServeContactAPI(c *RequestContext) {
	if !contactEnabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Cache-Control", "private, no-store")
	securityID := c.Query("security_id")
	if securityID != "" && !ValidSecurityID(securityID, time.Now()) {
		logInvalidSecurityID(c, securityID)
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": contactDefinition(c)})
}

func logInvalidSecurityID(c *RequestContext, value string) {
	digest := sha256.Sum256([]byte(value))
	userAgent := strings.NewReplacer("\r", " ", "\n", " ").Replace(c.GetHeader("User-Agent"))
	if len(userAgent) > 512 {
		userAgent = userAgent[:512]
	}
	log.Printf("security.security_id_invalid ip=%s user_agent=%q fingerprint=%s", requestClientIPString(c.Request), userAgent, hex.EncodeToString(digest[:])[:8])
}

var (
	contactEnabled              = true
	contactAbuseEmail           string
	contactSecretMu             sync.RWMutex
	contactSecret               []byte
	contactPreviousSecret       []byte
	contactPreviousUntil        time.Time
	contactCaptchaMu            sync.RWMutex
	contactCaptchaProvider      string
	contactCaptchaSiteKey       string
	contactCaptchaSecret        []byte
	contactChallengesMu         sync.Mutex
	contactChallenges           = make(map[string]contactChallenge)
	contactChallengeStore       *database.Store
	contactUsedNonces           = make(map[string]time.Time)
	contactReviewMu             sync.Mutex
	contactUsedReviews          = make(map[string]time.Time)
	contactDeliveryMu           sync.RWMutex
	contactDelivery             func(ContactSubmission) error
	securityReportMu            sync.RWMutex
	securityReportStore         *database.Store
	securityReportKey           []byte
	securityReportPreviousKey   []byte
	securityReportPreviousUntil time.Time
	securityReportNotifier      func(SecurityReportNotification) (maintainerNotified, researcherAcknowledged bool)
	securityReportCommitHash    string
)

// SecurityReportNotification carries an encrypted report and the minimum data needed for delivery.
type SecurityReportNotification struct {
	TrackingID      string
	Severity        string
	Component       string
	ResearcherEmail string
	ResearcherGPG   string
	RequestLanguage string
	StatusToken     string
	StatusURL       string
	EncryptedBody   []byte
	OverlayNetwork  string
}

// SetSecurityReportStorage installs persistent storage and the AES-256-GCM key for reports.
func SetSecurityReportStorage(store *database.Store, key []byte) {
	securityReportMu.Lock()
	securityReportStore = store
	for i := range securityReportKey {
		securityReportKey[i] = 0
	}
	securityReportKey = append([]byte(nil), key...)
	securityReportMu.Unlock()
}

// SetPreviousSecurityReportKey installs the bounded decryption fallback during key rotation.
func SetPreviousSecurityReportKey(key []byte, until time.Time) {
	securityReportMu.Lock()
	for index := range securityReportPreviousKey {
		securityReportPreviousKey[index] = 0
	}
	securityReportPreviousKey = append(securityReportPreviousKey[:0], key...)
	securityReportPreviousUntil = until.UTC()
	securityReportMu.Unlock()
}

// DecryptSecurityReportValue decrypts AES-encrypted report data using the current key, then its grace key.
func DecryptSecurityReportValue(encrypted []byte, now time.Time) ([]byte, bool, error) {
	securityReportMu.RLock()
	current := append([]byte(nil), securityReportKey...)
	previous := append([]byte(nil), securityReportPreviousKey...)
	until := securityReportPreviousUntil
	securityReportMu.RUnlock()
	plain, err := decryptSecurityReportValue(current, encrypted)
	if err == nil {
		return plain, false, nil
	}
	if len(previous) > 0 && now.Before(until) {
		plain, previousErr := decryptSecurityReportValue(previous, encrypted)
		if previousErr == nil {
			return plain, true, nil
		}
	}
	return nil, false, errors.New("could not decrypt security report data")
}

func decryptSecurityReportValue(key, encrypted []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("invalid security report key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil || len(encrypted) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("invalid encrypted security report data")
	}
	return gcm.Open(nil, encrypted[:gcm.NonceSize()], encrypted[gcm.NonceSize():], nil)
}

func securityReportStorage() (*database.Store, []byte) {
	securityReportMu.RLock()
	defer securityReportMu.RUnlock()
	return securityReportStore, append([]byte(nil), securityReportKey...)
}

// SetSecurityReportNotifier installs a notifier that must keep report contents encrypted.
func SetSecurityReportNotifier(notifier func(SecurityReportNotification) (maintainerNotified, researcherAcknowledged bool)) {
	securityReportMu.Lock()
	securityReportNotifier = notifier
	securityReportMu.Unlock()
}

// SetSecurityReportCommitHash supplies the build commit recorded with a report.
func SetSecurityReportCommitHash(commitHash string) {
	securityReportMu.Lock()
	securityReportCommitHash = strings.TrimSpace(commitHash)
	securityReportMu.Unlock()
}

type ContactSubmission struct {
	Type           string
	Email          string
	Fields         map[string]string
	OverlayNetwork string
}

type contactChallenge struct {
	answerHash [32]byte
	expiresAt  time.Time
}

// SetContactEnabled controls the optional report form.
func SetContactEnabled(enabled bool) { contactEnabled = enabled }

func SetContactCaptchaStorage(store *database.Store) { contactChallengeStore = store }

// SetContactCaptchaProvider configures a public CAPTCHA provider and its private verification secret.
func SetContactCaptchaProvider(provider, siteKey, secretKey string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider != "recaptcha" && provider != "hcaptcha" {
		provider, siteKey, secretKey = "simple", "", ""
	}
	contactCaptchaMu.Lock()
	for index := range contactCaptchaSecret {
		contactCaptchaSecret[index] = 0
	}
	contactCaptchaProvider = provider
	contactCaptchaSiteKey = strings.TrimSpace(siteKey)
	contactCaptchaSecret = []byte(secretKey)
	contactCaptchaMu.Unlock()
}

func contactCaptchaSettings() (string, string, []byte) {
	contactCaptchaMu.RLock()
	defer contactCaptchaMu.RUnlock()
	provider := contactCaptchaProvider
	if provider == "" {
		provider = "simple"
	}
	return provider, contactCaptchaSiteKey, append([]byte(nil), contactCaptchaSecret...)
}

// SetContactAbuseEmail supplies the intentionally public abuse-report address.
func SetContactAbuseEmail(value string) { contactAbuseEmail = strings.TrimSpace(value) }

// SetDPOContact configures the public DPO identity and general-contact fallback.
func SetDPOContact(name, email, generalEmail string) {
	contactDPOName = strings.TrimSpace(name)
	contactDPOEmail = strings.TrimSpace(email)
	contactGeneralEmail = strings.TrimSpace(generalEmail)
}

func resolvedDPOEmail() string {
	if contactDPOEmail != "" {
		return contactDPOEmail
	}
	return contactGeneralEmail
}

func securityReportURL(request *http.Request) string {
	if !contactEnabled {
		return ""
	}
	securityID := CurrentSecurityID(time.Now())
	if securityID == "" {
		return ""
	}
	return BuildURL(request, "/server/contact?security_id="+url.QueryEscape(securityID))
}

// SetContactSecret configures the installation secret used to sign form tokens.
func SetContactSecret(secret []byte) {
	contactSecretMu.Lock()
	contactSecret = append(contactSecret[:0], secret...)
	contactSecretMu.Unlock()
}

// SetContactDelivery installs the plain-text delivery function used after the review step.
func SetContactDelivery(deliver func(ContactSubmission) error) {
	contactDeliveryMu.Lock()
	contactDelivery = deliver
	contactDeliveryMu.Unlock()
}

func currentContactDelivery() func(ContactSubmission) error {
	contactDeliveryMu.RLock()
	defer contactDeliveryMu.RUnlock()
	return contactDelivery
}

func getContactSecret() []byte {
	contactSecretMu.RLock()
	secret := append([]byte(nil), contactSecret...)
	contactSecretMu.RUnlock()
	if len(secret) != 0 {
		return secret
	}
	generated := make([]byte, 32)
	if _, err := rand.Read(generated); err != nil {
		return nil
	}
	contactSecretMu.Lock()
	if len(contactSecret) == 0 {
		contactSecret = generated
	} else {
		for i := range generated {
			generated[i] = 0
		}
	}
	secret = append([]byte(nil), contactSecret...)
	contactSecretMu.Unlock()
	return secret
}

func contactSecretCandidates(now time.Time) [][]byte {
	contactSecretMu.RLock()
	current := append([]byte(nil), contactSecret...)
	previous := append([]byte(nil), contactPreviousSecret...)
	until := contactPreviousUntil
	contactSecretMu.RUnlock()
	secrets := make([][]byte, 0, 2)
	if len(current) != 0 {
		secrets = append(secrets, current)
	}
	if len(previous) != 0 && now.Before(until) {
		secrets = append(secrets, previous)
	}
	return secrets
}

func contactMACMatches(message string, supplied []byte, now time.Time) bool {
	for _, secret := range contactSecretCandidates(now) {
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(message))
		if subtle.ConstantTimeCompare(supplied, mac.Sum(nil)) == 1 {
			return true
		}
	}
	return false
}

func newContactFormToken(now time.Time) string {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	issued := strconv.FormatInt(now.Unix(), 10)
	nonceValue := hex.EncodeToString(nonce)
	message := "contact-form|" + issued + "|" + nonceValue
	mac := hmac.New(sha256.New, getContactSecret())
	_, _ = mac.Write([]byte(message))
	for i := range nonce {
		nonce[i] = 0
	}
	return issued + "." + nonceValue + "." + hex.EncodeToString(mac.Sum(nil))
}

func issueContactCaptcha() ContactCaptcha {
	values := make([]byte, 19)
	if _, err := rand.Read(values); err != nil {
		return ContactCaptcha{Provider: "simple"}
	}
	a := int(values[0]%20) + 1
	b := int(values[1]%20) + 1
	operator := "+"
	answer := a + b
	if values[2]%2 == 1 {
		if a < b {
			a, b = b, a
		}
		operator = "-"
		answer = a - b
	}
	idBytes := values[3:19]
	id := hex.EncodeToString(idBytes)
	digest := contactCaptchaHash(strconv.Itoa(answer))
	expiresAt := time.Now().Add(10 * time.Minute)
	if contactChallengeStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := contactChallengeStore.CreateContactCaptchaChallenge(ctx, id, hex.EncodeToString(digest[:]), expiresAt); err != nil {
			log.Printf("WARN contact.captcha_store_failed")
			id = ""
		}
		cancel()
	} else {
		contactChallengesMu.Lock()
		for key, challenge := range contactChallenges {
			if time.Now().After(challenge.expiresAt) {
				delete(contactChallenges, key)
			}
		}
		if len(contactChallenges) >= 50000 {
			for key := range contactChallenges {
				delete(contactChallenges, key)
				break
			}
		}
		contactChallenges[id] = contactChallenge{answerHash: digest, expiresAt: expiresAt}
		contactChallengesMu.Unlock()
	}
	for i := range values {
		values[i] = 0
	}
	return ContactCaptcha{Provider: "simple", ID: id, Question: strconv.Itoa(a) + " " + operator + " " + strconv.Itoa(b) + " = ?"}
}

func localizedContactCaptcha(c *RequestContext, language string) ContactCaptcha {
	provider, siteKey, secret := contactCaptchaSettings()
	zeroBytes(secret)
	if provider != "simple" && OverlayRequestKind(c.Request.Host) == "" {
		fallback := localizedSimpleContactCaptcha(language)
		return ContactCaptcha{Provider: provider, SiteKey: siteKey, Fallback: &fallback}
	}
	return localizedSimpleContactCaptcha(language)
}

func localizedSimpleContactCaptcha(language string) ContactCaptcha {
	captcha := issueContactCaptcha()
	parts := strings.Fields(captcha.Question)
	if len(parts) == 5 {
		captcha.Question = i18n.TranslateFormat(language, "contact.captcha_question", map[string]string{"a": parts[0], "operator": parts[1], "b": parts[2]})
	}
	return captcha
}

func contactFields(kind string) []ContactField {
	max := func(value int) *int { return &value }
	field := func(name, label, typ string, required bool, length int) ContactField {
		var limit *int
		if length > 0 {
			limit = max(length)
		}
		return ContactField{Name: name, Label: label, Type: typ, Required: required, MaxLength: limit, RequiredWhen: nil, MaxLen: length}
	}
	fields := []ContactField{field("name", "Name", "text", true, 100), field("email", "Email", "email", true, 254)}
	switch kind {
	case "abuse":
		fields = append(fields, field("reported_url", "Reported URL", "url", true, 2048))
		reason := field("reason", "Reason", "select", true, 0)
		reason.Options = []string{"illegal_content", "terms_violation", "harassment", "malware_phishing", "other"}
		fields = append(fields, reason)
	case "dmca":
		fields = append(fields, field("reported_url", "Reported URL", "url", true, 2048), field("copyrighted_work", "Copyrighted work", "textarea", true, 2000))
		fields = append(fields, field("good_faith", "Good-faith statement", "checkbox", true, 0), field("accuracy", "Accuracy statement", "checkbox", true, 0), field("signature", "Signature", "text", true, 100))
	case "privacy":
		request := field("request_kind", "Request kind", "select", true, 0)
		request.Options = []string{"access", "export", "deletion", "correction", "opt_out", "other"}
		fields = append(fields, request)
	case "security":
		fields = append(fields,
			field("researcher_gpg", "Researcher GPG", "url-or-textarea", false, 16384),
			field("component", "Affected component", "text", true, 255),
			field("affected_url", "Affected endpoint / URL", "text", false, 2048),
		)
		severity := field("severity", "Severity (researcher's self-assessment)", "select", true, 0)
		severity.Options = []string{"critical", "high", "medium", "low", "informational"}
		disclosureDays := field("disclosure_days", "Disclosure timeline preference", "number", false, 0)
		disclosureDays.Default = "90"
		fields = append(fields, severity, field("summary", "Vulnerability summary", "text", true, 200), field("steps", "Steps to reproduce", "textarea", true, 10000), field("impact", "Impact", "textarea", true, 5000), field("suggested_fix", "Suggested fix", "textarea", false, 5000), field("cve_requested", "CVE requested?", "checkbox", false, 0), disclosureDays)
		credit := field("credit_preference", "Credit preference", "select", true, 0)
		credit.Options = []string{"real_name", "handle", "no", "anonymous"}
		creditHandle := field("credit_handle", "Credit handle", "text", false, 100)
		creditHandle.RequiredWhen = map[string]any{"field": "credit_preference", "equals": "handle"}
		for i := range fields {
			if fields[i].Name == "researcher_gpg" {
				fields[i].MaxLengthWhen = []map[string]any{{"prefix": "https://", "max_length": 2048}}
			}
		}
		fields = append(fields, credit, creditHandle)
		fields = append(fields, field("coordinated_disclosure", "Coordinated disclosure agreement", "checkbox", true, 0))
	}
	if kind != "security" {
		fields = append(fields, field("subject", "Subject", "text", true, 200), field("message", "Message", "textarea", true, 5000))
	}
	fields = append(fields, ContactField{Name: "captcha", Label: "Captcha", Type: "captcha", Required: true})
	if currentContactAntispamConfig().Honeypot {
		fields = append(fields, ContactField{Name: "website", Label: "Leave this field empty", Type: "text", MaxLength: max(200), MaxLen: 200})
	}
	fields = append(fields, ContactField{Name: "form_token", Type: "hidden", Required: true, MaxLength: max(128), MaxLen: 128})
	return fields
}

func containsContactType(types []string, requested string) bool {
	for _, value := range types {
		if value == requested && requested != "" {
			return true
		}
	}
	return false
}

func contactDefinition(c *RequestContext) map[string]any {
	types := []string{"abuse", "dmca", "privacy"}
	securityID := c.Query("security_id")
	securityMode := securityID != "" && ValidSecurityID(securityID, time.Now())
	if securityMode {
		types = append(types, "security")
	}
	requested := strings.ToLower(strings.TrimSpace(c.Query("type")))
	fields := []ContactField{}
	if containsContactType(types, requested) {
		fields = contactFields(requested)
	} else {
		fieldType := ContactField{Name: "type", Label: "Type", Type: "select", Required: true, Options: types}
		fields = append(fields, fieldType)
		seen := map[string]bool{"type": true}
		for _, kind := range types {
			for _, field := range contactFields(kind) {
				if field.Name == "website" || field.Name == "form_token" || seen[field.Name] {
					continue
				}
				seen[field.Name] = true
				field.Required = false
				field.RequiredWhen = map[string]any{"field": "type", "equals": kind}
				switch field.Name {
				case "name", "email", "captcha":
					field.Required = true
					field.RequiredWhen = nil
				case "subject", "message":
					field.RequiredWhen = map[string]any{"field": "type", "in": []string{"abuse", "dmca", "privacy"}}
				case "reported_url":
					field.RequiredWhen = map[string]any{"field": "type", "in": []string{"abuse", "dmca"}}
				}
				fields = append(fields, field)
			}
		}
		fields = append(fields, ContactField{Name: "website", Label: "Leave this field empty", Type: "text", MaxLength: intPointer(200)}, ContactField{Name: "form_token", Type: "hidden", Required: true, MaxLength: intPointer(128)})
	}
	captcha := localizedContactCaptcha(c, i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language")))
	return map[string]any{
		"fields":       fields,
		"captcha":      captcha,
		"form_token":   newContactFormToken(time.Now()),
		"types":        types,
		"security_url": "/server/security",
		"abuse_email":  contactAbuseEmail,
	}
}

func intPointer(value int) *int { return &value }

var contactLinkPattern = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://[^\s<>]+|www\.[^\s<>]+|\b[a-z0-9-]+(?:\.[a-z0-9-]+)*\.[a-z]{2,}(?:/[^\s<>]*)?)`)

func validateContactContent(c *RequestContext, kind string, values map[string]string) bool {
	if kind == "security" {
		return validResearcherKey(values["researcher_gpg"])
	}
	settings := currentContactAntispamConfig()
	linkCount := 0
	for name, value := range values {
		if hasContactBidiOrZeroWidth(value) {
			return false
		}
		lower := strings.ToLower(value)
		if settings.RejectMarkup {
			if strings.ContainsAny(html.UnescapeString(value), "<>") {
				return false
			}
			for _, marker := range []string{"[url", "[img", "[b]", "[/"} {
				if strings.Contains(lower, marker) {
					return false
				}
			}
		}
		for _, blocked := range settings.BlockedWords {
			if blocked = strings.ToLower(strings.TrimSpace(blocked)); blocked != "" && strings.Contains(lower, blocked) {
				return false
			}
		}
		if name == "name" || name == "subject" {
			if len(contactLinkPattern.FindAllString(value, -1)) > 0 {
				return false
			}
		}
		for _, span := range contactLinkPattern.FindAllStringIndex(value, -1) {
			if span[0] > 0 && value[span[0]-1] == '@' {
				continue
			}
			linkCount++
			if settings.MaxLinks > 0 && linkCount > settings.MaxLinks {
				return false
			}
			link := strings.TrimRight(value[span[0]:span[1]], ".,;:!?)]}")
			if !contactHostAllowed(c, link) {
				return false
			}
		}
	}
	if kind == "abuse" || kind == "dmca" {
		if !reportedLocationExists(c, values["reported_url"]) {
			return false
		}
	}
	return true
}

func contactEmailBlocked(email string) bool {
	domain := normalizedContactDomain(email)
	if domain == "" {
		return false
	}
	for _, blocked := range currentContactAntispamConfig().BlockedEmailDomains {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(blocked), "@"), domain) {
			return true
		}
	}
	return false
}

func validResearcherKey(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if strings.HasPrefix(strings.ToLower(value), "https://") {
		parsed, err := url.Parse(value)
		return err == nil && strings.EqualFold(parsed.Scheme, "https") && parsed.Hostname() != "" && parsed.User == nil
	}
	return strings.HasPrefix(value, "-----BEGIN PGP PUBLIC KEY BLOCK-----") && strings.HasSuffix(value, "-----END PGP PUBLIC KEY BLOCK-----")
}

func hasContactBidiOrZeroWidth(value string) bool {
	for _, char := range value {
		if char >= 0x202a && char <= 0x202e || char >= 0x2066 && char <= 0x2069 || char >= 0x200b && char <= 0x200f || char == 0xfeff {
			return true
		}
	}
	return false
}

func contactHostAllowed(c *RequestContext, value string) bool {
	if !strings.Contains(value, "://") {
		value = "https://" + strings.TrimPrefix(value, "//")
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	origin, err := url.Parse(RequestOrigin(c))
	if err == nil && strings.EqualFold(host, origin.Hostname()) {
		return true
	}
	for _, domain := range strings.Split(os.Getenv("DOMAIN"), ",") {
		if strings.EqualFold(strings.TrimSpace(domain), host) {
			return true
		}
	}
	return false
}

func reportedLocationExists(c *RequestContext, value string) bool {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme != "http" && parsed.Scheme != "https" || !contactHostAllowed(c, value) {
		return false
	}
	pathname := strings.TrimSuffix(parsed.Path, "/")
	if pathname == "" || pathname == "/server/contact" || pathname == "/api" || strings.HasPrefix(pathname, "/api/") {
		return false
	}
	if strings.HasPrefix(pathname, "/categories/") && !models.IsCategoryValid(strings.TrimPrefix(pathname, "/categories/")) {
		return false
	}
	if strings.HasPrefix(pathname, "/jokes/") && models.GetJokeByPublicID(strings.TrimPrefix(pathname, "/jokes/")) == nil {
		return false
	}
	return registeredContactGETPath(pathname)
}

func registeredContactGETPath(pathname string) bool {
	discoveryMu.RLock()
	routes := append([]DiscoveryRoute(nil), discoveryRoutes...)
	discoveryMu.RUnlock()
	requested := strings.Split(strings.Trim(pathname, "/"), "/")
	for _, route := range routes {
		if route.Method != http.MethodGet || route.Path == "/server/contact" || strings.HasPrefix(route.Path, "/api/") {
			continue
		}
		registered := strings.Split(strings.Trim(route.Path, "/"), "/")
		matched := true
		for index, part := range registered {
			if strings.HasPrefix(part, "*") {
				break
			}
			if index >= len(requested) || strings.HasPrefix(part, ":") {
				if index >= len(requested) {
					matched = false
					break
				}
				continue
			}
			if part != requested[index] {
				matched = false
				break
			}
		}
		if matched && (len(registered) == len(requested) || strings.HasPrefix(registered[len(registered)-1], "*")) {
			return true
		}
	}
	return false
}

func SubmitContact(c *RequestContext) { submitContact(c, false) }

func SubmitContactAPI(c *RequestContext) { submitContact(c, true) }

func submitContact(c *RequestContext, api bool) {
	if !contactEnabled {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Cache-Control", "private, no-store")
	if c.Request.ContentLength > 256*1024 {
		contactValidationFailure(c, api, "message", "Your submission is too large.")
		return
	}
	if retry, banned := contactBan(c, time.Now()); banned {
		rejectContactRateLimit(c, api, "banned", max(1, int(retry.Seconds()+0.999)))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 256*1024)
	if !api {
		if !validContactOrigin(c) {
			contactValidationFailureReason(c, false, "form", "Please submit the form from this site", "origin", true)
			return
		}
	}
	if api && strings.Contains(strings.ToLower(c.GetHeader("Content-Type")), "application/json") {
		var raw map[string]json.RawMessage
		if err := c.ShouldBindJSON(&raw); err != nil {
			contactValidationFailure(c, true, "form", "Invalid form data")
			return
		}
		c.Request.PostForm = make(url.Values, len(raw))
		for key, encoded := range raw {
			var value string
			if err := json.Unmarshal(encoded, &value); err != nil {
				value = strings.Trim(string(encoded), "\"")
			}
			c.Request.PostForm.Set(key, value)
		}
	} else if err := c.Request.ParseForm(); err != nil {
		contactValidationFailure(c, api, "form", "Invalid form data")
		return
	}
	step := c.PostForm("step")
	if step == "" {
		step = "submit"
	}
	if step != "submit" && step != "confirm" && step != "edit" {
		contactValidationFailure(c, api, "step", "Invalid form step")
		return
	}
	kind := strings.TrimSpace(c.PostForm("type"))
	securityID := c.PostForm("security_id")
	if kind == "" && ValidSecurityID(securityID, time.Now()) {
		kind = "security"
	}
	if kind == "security" && !ValidSecurityID(securityID, time.Now()) {
		contactValidationFailure(c, api, "security_id", "Invalid report link")
		return
	}
	if !containsContactType([]string{"abuse", "dmca", "privacy", "security"}, kind) {
		contactValidationFailure(c, api, "type", "Choose a report type")
		return
	}
	allowed := map[string]bool{"csrf_token": true, "form_token": true, "website": true, "type": true, "captcha_id": true, "captcha_answer": true, "captcha_response": true, "g-recaptcha-response": true, "h-captcha-response": true, "security_id": true, "step": true, "review_token": true, "confirmed": true}
	for _, field := range contactFields(kind) {
		allowed[field.Name] = true
	}
	for name := range c.Request.PostForm {
		if !allowed[name] {
			contactValidationFailure(c, api, name, "Unknown field")
			return
		}
	}
	if step == "edit" {
		renderContactForm(c, kind, securityID, "", "", contactPostValues(c, kind))
		return
	}
	values := contactPostValues(c, kind)
	for _, field := range contactFields(kind) {
		if field.Type == "captcha" || field.Type == "hidden" || field.Name == "website" {
			continue
		}
		value := values[field.Name]
		required := field.Required
		if condition, ok := field.RequiredWhen["field"].(string); ok {
			if expected, ok := field.RequiredWhen["equals"].(string); ok && c.PostForm(condition) == expected {
				required = true
			}
			if expected, ok := field.RequiredWhen["in"].([]string); ok && containsContactType(expected, c.PostForm(condition)) {
				required = true
			}
		}
		if required && value == "" {
			contactValidationFailure(c, api, field.Name, "This field is required")
			return
		}
		if field.Type == "checkbox" && field.Required && value != "true" && value != "on" {
			contactValidationFailure(c, api, field.Name, "This field is required")
			return
		}
		if field.Type == "select" && value != "" && !containsContactType(field.Options, value) {
			contactValidationFailure(c, api, field.Name, "Choose a valid option")
			return
		}
		if field.Type == "number" && value != "" {
			days, parseErr := strconv.Atoi(value)
			if parseErr != nil || days < 1 {
				contactValidationFailure(c, api, field.Name, "Enter a positive whole number")
				return
			}
		}
		if !utf8.ValidString(value) || hasContactBidiOrZeroWidth(value) {
			contactValidationFailure(c, api, field.Name, "Invalid value")
			return
		}
		maxLength := field.MaxLength
		for _, rule := range field.MaxLengthWhen {
			prefix, _ := rule["prefix"].(string)
			limit, _ := rule["max_length"].(int)
			if prefix != "" && strings.HasPrefix(value, prefix) && limit > 0 {
				maxLength = &limit
				break
			}
		}
		valueLength := utf8.RuneCountInString(strings.TrimSpace(value))
		if field.Name == "researcher_gpg" && strings.HasPrefix(strings.ToLower(value), "https://") && valueLength > 2048 {
			contactValidationFailure(c, api, field.Name, "HTTPS key URLs may not exceed 2048 characters")
			return
		}
		if maxLength != nil && valueLength > *maxLength {
			contactValidationFailure(c, api, field.Name, "This value is too long")
			return
		}
	}
	for _, name := range []string{"name", "email", "subject"} {
		value := c.PostForm(name)
		if strings.IndexFunc(value, unicode.IsControl) >= 0 {
			contactValidationFailure(c, api, name, "Invalid value")
			return
		}
	}
	emailValue := strings.TrimSpace(c.PostForm("email"))
	parsedEmail, err := mail.ParseAddress(emailValue)
	if err != nil || parsedEmail.Address != emailValue || strings.ContainsAny(emailValue, ",;<>\r\n") {
		contactValidationFailure(c, api, "email", "Enter one valid email address")
		return
	}
	values["email"] = emailValue
	settings := currentContactAntispamConfig()
	if settings.Honeypot && c.PostForm("website") != "" {
		recordContactSpamBlocked("honeypot", c, true)
		returnContactReview(c, api, kind, values, securityID, "d")
		return
	}
	if kind != "security" && contactEmailBlocked(emailValue) {
		contactValidationFailureReason(c, api, "content", "Your message could not be sent", "content", true)
		return
	}
	if step != "confirm" {
		if valid, reason := verifyContactFormTokenDetailed(c.PostForm("form_token"), time.Now()); !valid {
			contactValidationFailureReason(c, api, "form_token", "Please wait a moment and submit again", reason, reason == "replay")
			return
		}
		validCaptcha, retryableCaptchaFailure := verifyContactCaptchaRequest(c)
		if retryableCaptchaFailure {
			contactCaptchaUnavailable(c, api)
			return
		}
		if !validCaptcha {
			contactValidationFailure(c, api, "captcha", "Please solve the challenge")
			return
		}
		if !validateContactContent(c, kind, values) {
			reason := "content"
			if contactMarkupDetected(values) {
				reason = "markup"
			}
			contactValidationFailureReason(c, api, "content", "Your message could not be sent", reason, true)
			return
		}
		if reason, retry := checkContactRateLimits(c, emailValue, false); reason != "" {
			rejectContactRateLimit(c, api, reason, retry)
			return
		}
		returnContactReview(c, api, kind, values, securityID, "")
		return
	}
	if c.PostForm("confirmed") != "true" && c.PostForm("confirmed") != "on" {
		contactValidationFailure(c, api, "review", "Please read the details and confirm")
		return
	}
	if !verifyContactReviewToken(c.PostForm("review_token"), values, time.Now()) {
		contactValidationFailure(c, api, "review", "Please read the details and confirm")
		return
	}
	if settings.Honeypot && c.PostForm("website") != "" {
		recordContactSpamBlocked("honeypot", c, true)
		contactSuccess(c, api)
		return
	}
	if strings.Contains(c.PostForm("review_token"), ".d.") {
		contactSuccess(c, api)
		return
	}
	if reason, retry := checkContactRateLimits(c, emailValue, true); reason != "" {
		rejectContactRateLimit(c, api, reason, retry)
		return
	}
	if kind != "security" && contactIsDuplicate(values, time.Now()) {
		recordContactSpamBlocked("duplicate", c, true)
		contactSuccess(c, api)
		return
	}
	if kind == "security" {
		if researcherKey := strings.TrimSpace(values["researcher_gpg"]); researcherKey != "" {
			publicKey, keyErr := resolveResearcherPublicKey(c.Request.Context(), researcherKey)
			if keyErr != nil {
				contactValidationFailure(c, api, "researcher_gpg", "Enter a valid public key or HTTPS key URL")
				return
			}
			values["researcher_gpg"] = string(publicKey)
		}
		trackingID, acknowledged, err := storeSecurityReport(securityID, values, c.Request.UserAgent(), c.Request, time.Now())
		if err != nil {
			log.Printf("security.report_store_failed")
			contactValidationFailure(c, api, "service", "The report could not be stored securely; please try again")
			return
		}
		if api {
			c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"tracking_id": trackingID}})
			return
		}
		ack := "0"
		if acknowledged {
			ack = "1"
		}
		c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/contact?sent=1&tracking_id="+url.QueryEscape(trackingID)+"&ack="+ack))
		return
	}
	delivery := currentContactDelivery()
	if delivery == nil {
		contactValidationFailure(c, api, "service", "Contact delivery is not configured")
		return
	}
	if err := delivery(ContactSubmission{Type: kind, Email: emailValue, Fields: values, OverlayNetwork: RequestOverlayNetwork(c.Request)}); err != nil {
		contactValidationFailure(c, api, "service", "The report could not be delivered; please try again")
		return
	}
	contactSuccess(c, api)
}

func resolveResearcherPublicKey(ctx context.Context, value string) ([]byte, error) {
	publicKey := []byte(strings.TrimSpace(value))
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "https://") {
		fetchConfig := urlutil.DefaultFetchRemoteImageConfig()
		fetchConfig.MaxSize = 64 * 1024
		fetchConfig.Timeout = 10 * time.Second
		fetchContext, cancel := context.WithTimeout(ctx, fetchConfig.Timeout)
		defer cancel()
		if err := urlutil.ValidateRemoteURL(fetchContext, value, fetchConfig); err != nil {
			return nil, errors.New("invalid researcher public-key URL")
		}
		dialer := &net.Dialer{Timeout: fetchConfig.Timeout}
		transport := &http.Transport{DialContext: func(dialContext context.Context, network, address string) (net.Conn, error) {
			return dialValidatedPublicAddress(dialContext, network, address, net.DefaultResolver.LookupIPAddr, dialer.DialContext)
		}}
		client := &http.Client{Timeout: fetchConfig.Timeout, Transport: transport, CheckRedirect: func(request *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many key redirects")
			}
			return urlutil.ValidateRemoteURL(request.Context(), request.URL.String(), fetchConfig)
		}}
		request, err := http.NewRequestWithContext(fetchContext, http.MethodGet, value, nil)
		if err != nil {
			return nil, errors.New("invalid researcher public-key URL")
		}
		commonhttputil.PropagateRequestID(request)
		request.Header.Set("Accept", "application/pgp-keys, application/octet-stream, text/plain")
		response, err := client.Do(request)
		if err != nil {
			return nil, errors.New("could not fetch researcher public key")
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != http.StatusOK {
			return nil, errors.New("researcher public-key server returned an error")
		}
		publicKey, err = io.ReadAll(io.LimitReader(response.Body, fetchConfig.MaxSize+1))
		if err != nil || int64(len(publicKey)) > fetchConfig.MaxSize {
			return nil, errors.New("researcher public key is too large")
		}
	}
	if _, err := pgp.Fingerprint(publicKey); err != nil {
		return nil, errors.New("invalid researcher public key")
	}
	return publicKey, nil
}

func dialValidatedPublicAddress(ctx context.Context, network, address string, lookup func(context.Context, string) ([]net.IPAddr, error), dial func(context.Context, string, string) (net.Conn, error)) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errors.New("invalid remote host")
	}
	addresses, err := lookup(ctx, host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("remote host could not be resolved")
	}
	for _, address := range addresses {
		ip := address.IP
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
			return nil, errors.New("remote host resolves to a non-public address")
		}
	}
	var lastErr error
	for _, address := range addresses {
		ip := address.IP
		if strings.HasSuffix(network, "4") && ip.To4() == nil || strings.HasSuffix(network, "6") && ip.To4() != nil {
			continue
		}
		connection, dialErr := dial(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return connection, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("remote host has no address for the requested network")
}

func storeSecurityReport(securityID string, values map[string]string, userAgent string, request *http.Request, now time.Time) (string, bool, error) {
	window, valid := securityIDWindow(securityID, now)
	if !valid {
		return "", false, errors.New("security identifier expired")
	}
	securityReportMu.RLock()
	store := securityReportStore
	key := append([]byte(nil), securityReportKey...)
	notifier := securityReportNotifier
	commitHash := securityReportCommitHash
	securityReportMu.RUnlock()
	if store == nil || len(key) != 32 {
		return "", false, errors.New("security report storage is not configured")
	}
	defer func() {
		for i := range key {
			key[i] = 0
		}
	}()
	body := make(map[string]string, len(values)+4)
	for name, value := range values {
		switch name {
		case "email", "name", "researcher_gpg", "credit_handle":
			continue
		}
		body[name] = value
	}
	if len(userAgent) > 512 {
		userAgent = userAgent[:512]
	}
	body["app_version"] = AssetVersion
	body["commit_hash"] = commitHash
	body["timestamp"] = now.UTC().Format(time.RFC3339)
	body["request_user_agent"] = strings.NewReplacer("\r", " ", "\n", " ").Replace(userAgent)
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return "", false, err
	}
	contactBytes, err := json.Marshal(map[string]string{"email": values["email"], "researcher_gpg": values["researcher_gpg"]})
	if err != nil {
		return "", false, err
	}
	defer zeroBytes(bodyBytes)
	defer zeroBytes(contactBytes)
	encryptedBody, bodyAlgorithm := []byte(nil), "aes-256-gcm"
	publicKey, err := activePGPReportKey(store, discoveryPublicKeyPath())
	if err != nil {
		return "", false, err
	}
	if publicKey != nil {
		encryptedBody, err = pgp.Encrypt(publicKey, bodyBytes)
		bodyAlgorithm = "pgp"
	} else {
		encryptedBody, err = encryptSecurityReport(key, bodyBytes)
	}
	if err != nil {
		return "", false, err
	}
	encryptedContact, err := encryptSecurityReport(key, contactBytes)
	if err != nil {
		return "", false, err
	}
	trackingID, err := newSecurityTrackingID()
	if err != nil {
		return "", false, err
	}
	statusTokenBytes := make([]byte, 32)
	if _, err := rand.Read(statusTokenBytes); err != nil {
		return "", false, errors.New("generate report status token")
	}
	statusToken := base64.RawURLEncoding.EncodeToString(statusTokenBytes)
	zeroBytes(statusTokenBytes)
	tokenHash := sha256.Sum256([]byte(statusToken))
	creditPreference, creditName, err := normalizedReportCredit(values)
	if err != nil {
		return "", false, err
	}
	cveRequested, err := config.ParseBool(values["cve_requested"], false)
	if err != nil {
		return "", false, fmt.Errorf("cve_requested: %w", err)
	}
	if err := store.CreateSecurityReport(context.Background(), database.SecurityReportInput{
		TrackingID:       trackingID,
		IDWindow:         window,
		Severity:         strings.ToLower(values["severity"]),
		Component:        sanitizeReportComponent(values["component"]),
		Body:             encryptedBody,
		BodyAlgorithm:    bodyAlgorithm,
		Contact:          encryptedContact,
		CreditPreference: creditPreference,
		CreditName:       creditName,
		CVERequested:     cveRequested,
		TokenHash:        hex.EncodeToString(tokenHash[:]),
	}); err != nil {
		return "", false, err
	}
	statusURL := BuildURL(request, "/server/security/report/"+trackingID+"?token="+url.QueryEscape(statusToken))
	maintainerNotified := false
	researcherAcknowledged := false
	if notifier != nil {
		maintainerNotified, researcherAcknowledged = notifier(SecurityReportNotification{
			TrackingID:      trackingID,
			Severity:        strings.ToLower(values["severity"]),
			Component:       sanitizeReportComponent(values["component"]),
			ResearcherEmail: values["email"],
			ResearcherGPG:   values["researcher_gpg"],
			RequestLanguage: requestLanguage(request),
			StatusToken:     statusToken,
			StatusURL:       statusURL,
			EncryptedBody:   encryptedBody,
			OverlayNetwork:  RequestOverlayNetwork(request),
		})
	}
	log.Printf("security.report_received tracking_id=%s notified=%t severity=%s component=%q", trackingID, maintainerNotified, strings.ToLower(values["severity"]), sanitizeReportComponent(values["component"]))
	return trackingID, researcherAcknowledged, nil
}

func activePGPReportKey(store *database.Store, publicPath string) ([]byte, error) {
	metadata, err := store.PGPMetadata(context.Background())
	if err != nil {
		return nil, fmt.Errorf("load active PGP report key metadata: %w", err)
	}
	if metadata == nil || metadata.Revoked {
		return nil, nil
	}
	publicKey := activePGPPublicKey(publicPath)
	if publicKey == nil {
		return nil, errors.New("active PGP report key is unavailable")
	}
	fingerprint, err := pgp.Fingerprint(publicKey)
	if err != nil || fingerprint != metadata.Fingerprint {
		return nil, errors.New("active PGP report key does not match stored metadata")
	}
	return publicKey, nil
}

func normalizedReportCredit(values map[string]string) (string, *string, error) {
	switch values["credit_preference"] {
	case "real_name":
		name := values["name"]
		return "name", &name, nil
	case "handle":
		name := values["credit_handle"]
		return "handle", &name, nil
	case "anonymous":
		return "anon", nil, nil
	case "no":
		return "no", nil, nil
	default:
		return "", nil, errors.New("invalid credit preference")
	}
}

func encryptSecurityReport(key, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

func newSecurityTrackingID() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", errors.New("generate report tracking ID")
	}
	return "sec_" + hex.EncodeToString(value[:]), nil
}

func securityIDWindow(value string, now time.Time) (int64, bool) {
	securitySecretMu.RLock()
	secret := append([]byte(nil), securityInstallationSecret...)
	previous := append([]byte(nil), securityInstallationPrevious...)
	previousUntil := securityInstallationPreviousUntil
	securitySecretMu.RUnlock()
	if len(secret) == 0 || len(value) != 16 {
		return 0, false
	}
	secrets := [][]byte{secret}
	if len(previous) > 0 && now.Before(previousUntil) {
		secrets = append(secrets, previous)
	}
	current := now.Unix() / 172800
	for _, candidate := range secrets {
		for offset := int64(0); offset <= 1; offset++ {
			window := current - offset
			mac := hmac.New(sha256.New, candidate)
			_, _ = mac.Write([]byte(strconv.FormatInt(window, 10)))
			want := []byte(hex.EncodeToString(mac.Sum(nil))[:16])
			if subtle.ConstantTimeCompare([]byte(value), want) == 1 {
				return window, true
			}
		}
	}
	return 0, false
}

func sanitizeReportComponent(value string) string {
	value = strings.Map(func(char rune) rune {
		if unicode.IsControl(char) {
			return ' '
		}
		return char
	}, strings.TrimSpace(value))
	runes := []rune(value)
	if len(runes) > 255 {
		value = string(runes[:255])
	}
	return strings.TrimSpace(value)
}

func zeroBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func validSecurityTrackingID(value string) bool {
	if len(value) != len("sec_")+16 || !strings.HasPrefix(value, "sec_") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sec_"))
	return err == nil
}

func validContactOrigin(c *RequestContext) bool {
	origin := c.GetHeader("Origin")
	referer := c.GetHeader("Referer")
	fetchSite := c.GetHeader("Sec-Fetch-Site")
	if fetchSite != "" && fetchSite != "same-origin" {
		return false
	}
	if origin == "" && referer == "" && fetchSite == "" {
		return false
	}
	value := origin
	if value == "" {
		value = referer
	}
	if value == "" {
		return fetchSite == "same-origin"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" || parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return strings.EqualFold(parsed.Scheme+"://"+parsed.Host, RequestOrigin(c))
}

func contactPostValues(c *RequestContext, kind string) map[string]string {
	values := make(map[string]string)
	for _, field := range contactFields(kind) {
		if field.Type == "captcha" || field.Type == "hidden" || field.Name == "website" {
			continue
		}
		values[field.Name] = strings.TrimSpace(c.PostForm(field.Name))
		if field.Name == "disclosure_days" && values[field.Name] == "" {
			values[field.Name] = field.Default
		}
	}
	return values
}

func contactValueHash(values map[string]string) string {
	data, _ := json.Marshal(values)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func newContactReviewToken(values map[string]string, flags string, now time.Time) string {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	issued := strconv.FormatInt(now.Unix(), 10)
	nonceValue := hex.EncodeToString(nonce)
	contentHash := contactValueHash(values)
	message := "contact-review|" + issued + "|" + nonceValue + "|" + flags + "|" + contentHash
	mac := hmac.New(sha256.New, getContactSecret())
	_, _ = mac.Write([]byte(message))
	for i := range nonce {
		nonce[i] = 0
	}
	return issued + "." + nonceValue + "." + flags + "." + hex.EncodeToString(mac.Sum(nil))
}

func verifyContactReviewToken(value string, values map[string]string, now time.Time) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 4 || parts[2] != "" && parts[2] != "d" {
		return false
	}
	issued, err := strconv.ParseInt(parts[0], 10, 64)
	age := now.Unix() - issued
	settings := currentContactAntispamConfig()
	if err != nil || age < int64(settings.ReviewMinSeconds) || age < 0 || settings.ReviewMaxSeconds > 0 && age > int64(settings.ReviewMaxSeconds) || len(parts[1]) != 32 {
		return false
	}
	nonce, err := hex.DecodeString(parts[1])
	if err != nil || len(nonce) != 16 {
		return false
	}
	message := "contact-review|" + parts[0] + "|" + parts[1] + "|" + parts[2] + "|" + contactValueHash(values)
	want, err := hex.DecodeString(parts[3])
	if err != nil || !contactMACMatches(message, want, now) {
		return false
	}
	contactReviewMu.Lock()
	defer contactReviewMu.Unlock()
	for key, expiry := range contactUsedReviews {
		if now.After(expiry) {
			delete(contactUsedReviews, key)
		}
	}
	if _, exists := contactUsedReviews[parts[1]]; exists {
		return false
	}
	reviewLifetime := settings.ReviewMaxSeconds
	if reviewLifetime <= 0 {
		reviewLifetime = 24 * 60 * 60
	}
	contactUsedReviews[parts[1]] = now.Add(time.Duration(reviewLifetime) * time.Second)
	return true
}

func returnContactReview(c *RequestContext, api bool, kind string, values map[string]string, securityID, flags string) {
	tokenValue := newContactReviewToken(values, flags, time.Now())
	subject := values["subject"]
	if kind == "security" {
		subject = values["summary"]
	}
	if api {
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"review": map[string]any{"type": kind, "email": values["email"], "subject": subject}, "review_token": tokenValue, "confirm_after_seconds": currentContactAntispamConfig().ReviewMinSeconds}})
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	data := commonPageData(c, "Review report", "Review your report before sending it", "contact")
	data.ContactType = kind
	data.ContactTypes = []string{kind}
	data.ContactFields = contactFields(kind)
	data.ContactValues = values
	data.ContactReviewToken = tokenValue
	data.ContactFormToken = newContactFormToken(time.Now())
	data.ContactSecurityID = securityID
	data.ContactReview = true
	c.HTML(http.StatusOK, "base.tmpl", data)
}

func renderContactForm(c *RequestContext, kind, securityID, message, errorField string, values map[string]string) {
	c.Header("X-Robots-Tag", "noindex, nofollow")
	data := commonPageData(c, "Contact", "Report security issues, terms violations, DMCA notices, or privacy requests", "contact")
	data.ContactType = kind
	data.ContactTypes = []string{kind}
	data.ContactFields = contactFields(kind)
	data.ContactSecurityID = securityID
	if values == nil {
		values = contactDefaultValues(kind)
	}
	data.ContactValues = values
	data.ContactError = i18n.T(data.Language, "contact.error.generic")
	data.ContactErrorField = errorField
	data.ContactCaptcha = localizedContactCaptcha(c, data.Language)
	data.ContactHoneypotEnabled = currentContactAntispamConfig().Honeypot
	data.ContactFormToken = newContactFormToken(time.Now())
	c.HTML(http.StatusBadRequest, "base.tmpl", data)
}

func contactDefaultValues(kind string) map[string]string {
	values := make(map[string]string)
	for _, field := range contactFields(kind) {
		if field.Default != "" {
			values[field.Name] = field.Default
		}
	}
	return values
}

func contactSuccess(c *RequestContext, api bool) {
	if api {
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"message": "Thank you for your message. We'll respond soon."}})
		return
	}
	c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/contact?sent=1"))
}

func verifyContactCaptchaRequest(c *RequestContext) (bool, bool) {
	provider, _, secret := contactCaptchaSettings()
	defer zeroBytes(secret)
	if provider == "simple" || OverlayRequestKind(c.Request.Host) != "" {
		return verifyContactCaptcha(c.PostForm("captcha_id"), c.PostForm("captcha_answer")), false
	}
	response := strings.TrimSpace(c.PostForm("captcha_response"))
	if response == "" {
		if provider == "recaptcha" {
			response = strings.TrimSpace(c.PostForm("g-recaptcha-response"))
		} else {
			response = strings.TrimSpace(c.PostForm("h-captcha-response"))
		}
	}
	if response == "" {
		return verifyContactCaptcha(c.PostForm("captcha_id"), c.PostForm("captcha_answer")), false
	}
	if len(response) > 8192 || len(secret) == 0 {
		return false, false
	}
	endpoint := "https://api.hcaptcha.com/siteverify"
	if provider == "recaptcha" {
		endpoint = "https://www.google.com/recaptcha/api/siteverify"
	}
	verified, err := verifyExternalCaptchaResultWithContext(c.Request.Context(), endpoint, string(secret), response, requestClientIPString(c.Request))
	return verified, err != nil
}

func contactCaptchaUnavailable(c *RequestContext, api bool) {
	c.Header("Retry-After", "30")
	if api {
		captcha := localizedContactCaptcha(c, i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language")))
		c.JSON(http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "SERVICE_UNAVAILABLE", "message": "The challenge service is temporarily unavailable", "details": map[string]any{}, "captcha": captcha, "form_token": newContactFormToken(time.Now())})
		return
	}
	c.Header("X-Robots-Tag", "noindex, nofollow")
	data := commonPageData(c, "Contact", "Report security issues, terms violations, DMCA notices, or privacy requests", "contact")
	kind := strings.TrimSpace(c.PostForm("type"))
	data.ContactType = kind
	data.ContactTypes = []string{kind}
	data.ContactFields = contactFields(kind)
	data.ContactValues = contactPostValues(c, kind)
	data.ContactCaptcha = localizedContactCaptcha(c, data.Language)
	data.ContactFormToken = newContactFormToken(time.Now())
	data.ContactHoneypotEnabled = currentContactAntispamConfig().Honeypot
	data.ContactError = i18n.T(data.Language, "contact.error.generic")
	data.ContactErrorField = "captcha"
	c.HTML(http.StatusServiceUnavailable, "base.tmpl", data)
}

func verifyExternalCaptchaResultWithContext(ctx context.Context, endpoint, secret, response, remoteIP string) (bool, error) {
	if strings.TrimSpace(secret) == "" || strings.TrimSpace(response) == "" || strings.TrimSpace(remoteIP) == "" {
		return false, nil
	}
	form := url.Values{"secret": {secret}, "response": {response}, "remoteip": {remoteIP}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false, err
	}
	commonhttputil.PropagateRequestID(request)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	client, err = outbound.Client(client)
	if err != nil {
		return false, err
	}
	responseBody, err := client.Do(request)
	if err != nil {
		return false, err
	}
	if responseBody.StatusCode != http.StatusOK {
		_ = responseBody.Body.Close()
		return false, fmt.Errorf("captcha provider returned HTTP %d", responseBody.StatusCode)
	}
	var result struct {
		Success bool `json:"success"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(responseBody.Body, 4096)).Decode(&result)
	closeErr := responseBody.Body.Close()
	if decodeErr != nil || closeErr != nil {
		return false, errors.Join(decodeErr, closeErr)
	}
	return result.Success, nil
}

func verifyContactCaptcha(id, answer string) bool {
	if contactChallengeStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		stored, err := contactChallengeStore.ConsumeContactCaptchaChallenge(ctx, id, time.Now())
		cancel()
		if err != nil {
			return false
		}
		want, err := hex.DecodeString(stored)
		return err == nil && contactCaptchaMatches(want, strings.TrimSpace(answer), time.Now())
	}
	contactChallengesMu.Lock()
	challenge, exists := contactChallenges[id]
	delete(contactChallenges, id)
	contactChallengesMu.Unlock()
	if !exists || time.Now().After(challenge.expiresAt) {
		return false
	}
	return contactCaptchaMatches(challenge.answerHash[:], strings.TrimSpace(answer), time.Now())
}

func contactCaptchaMatches(expected []byte, answer string, now time.Time) bool {
	message := "contact-captcha|" + answer
	for _, secret := range contactSecretCandidates(now) {
		mac := hmac.New(sha256.New, secret)
		_, _ = mac.Write([]byte(message))
		if subtle.ConstantTimeCompare(expected, mac.Sum(nil)) == 1 {
			return true
		}
	}
	return false
}

func contactCaptchaHash(answer string) [32]byte {
	mac := hmac.New(sha256.New, getContactSecret())
	_, _ = mac.Write([]byte("contact-captcha|" + answer))
	var digest [32]byte
	copy(digest[:], mac.Sum(nil))
	return digest
}

func verifyContactFormTokenDetailed(value string, now time.Time) (bool, string) {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false, "fill_time"
	}
	issued, err := strconv.ParseInt(parts[0], 10, 64)
	settings := currentContactAntispamConfig()
	age := now.Unix() - issued
	if err != nil || age < 0 || age < int64(settings.MinFillSeconds) || settings.MaxAgeSeconds > 0 && age > int64(settings.MaxAgeSeconds) {
		return false, "fill_time"
	}
	if _, err := hex.DecodeString(parts[1]); err != nil || len(parts[1]) != 32 {
		return false, "fill_time"
	}
	want, err := hex.DecodeString(parts[2])
	if err != nil || !contactMACMatches("contact-form|"+parts[0]+"|"+parts[1], want, now) {
		return false, "fill_time"
	}
	contactReviewMu.Lock()
	for nonce, expiry := range contactUsedNonces {
		if now.After(expiry) {
			delete(contactUsedNonces, nonce)
		}
	}
	if _, exists := contactUsedNonces[parts[1]]; exists {
		contactReviewMu.Unlock()
		return false, "replay"
	}
	if len(contactUsedNonces) >= 50000 {
		contactReviewMu.Unlock()
		return false, "fill_time"
	}
	maxAge := settings.MaxAgeSeconds
	if maxAge <= 0 {
		maxAge = 30 * 24 * 60 * 60
	}
	contactUsedNonces[parts[1]] = time.Unix(issued, 0).Add(time.Duration(maxAge) * time.Second)
	contactReviewMu.Unlock()
	return true, ""
}

func contactValidationFailure(c *RequestContext, api bool, field, message string) {
	reason, strike := "shape", false
	switch field {
	case "captcha":
		reason, strike = "captcha", true
	case "content":
		reason, strike = "content", true
	case "form_token":
		reason = "fill_time"
	case "review":
		reason = "review"
	case "service":
		reason = ""
	}
	contactValidationFailureReason(c, api, field, message, reason, strike)
}

func contactValidationFailureReason(c *RequestContext, api bool, field, message, reason string, strike bool) {
	recordContactSpamBlocked(reason, c, strike)
	if api {
		captcha := localizedContactCaptcha(c, i18n.ResolveLanguage(c.Query("lang"), cookieValue(c, "lang"), c.GetHeader("Accept-Language")))
		c.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": message, "field": field, "captcha": captcha, "form_token": newContactFormToken(time.Now())})
		return
	}
	kind := c.PostForm("type")
	securityID := c.PostForm("security_id")
	if kind == "" && ValidSecurityID(securityID, time.Now()) {
		kind = "security"
	}
	if !containsContactType([]string{"abuse", "dmca", "privacy", "security"}, kind) {
		c.Header("X-Robots-Tag", "noindex, nofollow")
		data := commonPageData(c, "Contact", "Report security issues, terms violations, DMCA notices, or privacy requests", "contact")
		data.ContactError = i18n.T(data.Language, "contact.error.generic")
		data.ContactTypes = []string{"abuse", "dmca", "privacy"}
		c.Header("X-Robots-Tag", "noindex, nofollow")
		c.HTML(http.StatusBadRequest, "base.tmpl", data)
		return
	}
	renderContactForm(c, kind, securityID, message, field, contactPostValues(c, kind))
}

// ServeBrowse serves a server-rendered, searchable, paginated joke list.
func ServeBrowse(c *RequestContext) {
	page := parsePage(c.Query("page"))
	limit := parseLimit(c.Query("limit"))
	query := strings.TrimSpace(c.Query("q"))
	category := strings.TrimSpace(c.Query("category"))
	jokes := FilterGeoIPRestrictedJokes(c.Request, models.GetAllJokes())
	if category != "" {
		if !models.IsCategoryValid(category) {
			ServeNotFound(c)
			return
		}
		jokes = models.FilterJokesByCategories(jokes, []string{category}, nil)
	}
	jokes = models.SearchJokes(jokes, query)
	total := len(jokes)
	pageCount := (total + limit - 1) / limit
	if pageCount > 0 && page > pageCount {
		page = pageCount
	}
	data := commonPageData(c, "Browse Jokes", "Browse and search the curated joke collection", "browse")
	data.Jokes = models.Paginate(jokes, (page-1)*limit, limit)
	for _, name := range models.GetCategories() {
		data.Categories = append(data.Categories, CategoryData{Name: name, Count: len(models.GetJokesByCategory(name))})
	}
	data.Query, data.Category = query, category
	data.PageNumber, data.Limit = page, limit
	data.HasPrevious, data.HasNext = page > 1, page < pageCount
	data.PreviousPage, data.NextPage = page-1, page+1
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeCategory renders jokes for one known category.
func ServeCategory(c *RequestContext) {
	query := c.Request.URL.Query()
	query.Set("category", c.Param("category"))
	c.Request.URL.RawQuery = query.Encode()
	ServeBrowse(c)
}

// ServeSearch serves the search page using the browse results view.
func ServeSearch(c *RequestContext) {
	ServeBrowse(c)
}

// ServeRandom serves a random joke page, optionally scoped to a category.
func ServeRandom(c *RequestContext) {
	theme := getTheme(c)
	category := strings.TrimSpace(c.Query("category"))
	candidates := FilterGeoIPRestrictedJokes(c.Request, models.GetAllJokes())
	if category != "" {
		if !models.IsCategoryValid(category) {
			ServeNotFound(c)
			return
		}
		candidates = models.FilterJokesByCategories(candidates, []string{category}, nil)
	}
	randomJokes := models.RandomJokesFrom(candidates, 1)
	data := commonPageData(c, "Random Joke", "Get a random joke", "random")
	data.Theme = theme
	data.Category = category
	for _, name := range models.GetCategories() {
		data.Categories = append(data.Categories, CategoryData{Name: name, Count: len(models.GetJokesByCategory(name))})
	}
	if len(randomJokes) != 0 {
		data.RandomJoke = &randomJokes[0]
	}
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeJokeByID renders one joke as a server-side page.
func ServeJokeByID(c *RequestContext) {
	id := c.Param("id")
	if GeoIPContentRestricted(c.Request, "joke", id) {
		ServeNotFound(c)
		return
	}
	joke := models.GetJokeByPublicID(id)
	if joke == nil {
		ServeNotFound(c)
		return
	}
	data := commonPageData(c, "Joke", "A joke from the Jokes collection", "joke")
	data.RandomJoke = joke
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeNotFound renders a themed server-side 404 page.
func ServeNotFound(c *RequestContext) {
	data := commonPageData(c, "Page not found", "The requested page could not be found", "not-found")
	c.HTML(http.StatusNotFound, "base.tmpl", data)
}

// ServeInternalError renders a safe themed 500 response.
func ServeInternalError(c *RequestContext) {
	data := commonPageData(c, "Something went wrong", "The server could not complete this request", "internal-error")
	c.HTML(http.StatusInternalServerError, "base.tmpl", data)
}

// ServeBrowserHTTPError renders a themed response for browser requests to
// server pages while preserving API and non-HTML error responses.
func ServeBrowserHTTPError(c *RequestContext, status int) {
	switch status {
	case http.StatusNotFound:
		ServeNotFound(c)
		return
	case http.StatusInternalServerError:
		ServeInternalError(c)
		return
	case http.StatusServiceUnavailable:
		ServeMaintenance(c)
		return
	}
	if status < http.StatusBadRequest || status > 599 {
		status = http.StatusInternalServerError
	}
	language := requestLanguage(c.Request)
	description := i18n.T(language, "errors.internal")
	if status == http.StatusBadRequest {
		description = i18n.T(language, "errors.bad_request")
	}
	title := fmt.Sprintf("%d %s", status, http.StatusText(status))
	data := commonPageData(c, title, description, "http-error")
	data.ErrorCode = status
	c.HTML(status, "base.tmpl", data)
}

// ServeCSRFFailure negotiates the frontend CSRF failure representation.
func ServeCSRFFailure(c *RequestContext) {
	if c == nil || c.Request == nil || c.Writer == nil {
		return
	}
	c.Writer.Header().Set("Cache-Control", "no-store")
	accept := c.GetHeader("Accept")
	if acceptsMediaType(accept, "application/json") {
		c.Abort()
		c.JSON(http.StatusForbidden, map[string]any{"ok": false, "error": "CSRF_FAILED", "message": "CSRF token validation failed", "details": map[string]any{}})
		return
	}
	if acceptsMediaType(accept, "text/plain") && !acceptsMediaType(accept, "text/html") {
		c.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		c.Writer.WriteHeader(http.StatusForbidden)
		_, _ = c.Writer.Write([]byte("CSRF token validation failed. Reload the page and submit the form again.\n"))
		return
	}
	data := commonPageData(c, "403 Forbidden", "CSRF token validation failed", "http-error")
	data.ErrorCode = http.StatusForbidden
	data.ErrorMessage = "Reload the page and submit the form again."
	data.ErrorReturnPath = c.Request.URL.Path
	c.HTML(http.StatusForbidden, "base.tmpl", data)
}

// ServeCategories serves category names and their joke counts.
func ServeCategories(c *RequestContext) {
	data := commonPageData(c, "Categories", "Browse jokes by category", "categories")
	for _, name := range models.GetCategories() {
		data.Categories = append(data.Categories, CategoryData{Name: name, Count: len(models.GetJokesByCategory(name))})
	}
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeAPIDocs serves the API documentation page.
func ServeAPIDocs(c *RequestContext) {
	c.HTML(http.StatusOK, "base.tmpl", commonPageData(c, "API Documentation", "Jokes API endpoints and examples", "api-docs"))
}

// ServeGraphQLDocs renders the server-side GraphQL query form.
func ServeGraphQLDocs(c *RequestContext) {
	c.HTML(http.StatusOK, "base.tmpl", commonPageData(c, "GraphQL", "Run read-only GraphQL queries", "graphql-docs"))
}

// ServeMaintenance renders the server's maintenance response.
func ServeMaintenance(c *RequestContext) {
	data := commonPageData(c, "Service maintenance", "The service is temporarily unavailable", "maintenance")
	data.Maintenance = HealthSnapshot().Maintenance
	if data.Maintenance != nil {
		localizeHealthDisplay(&HealthResponse{Maintenance: data.Maintenance}, c.Request, data.Language)
	}
	c.HTML(http.StatusServiceUnavailable, "base.tmpl", data)
}

// ServePreferences renders visitor preferences stored in browser cookies.
func ServePreferences(c *RequestContext) {
	data := commonPageData(c, "Preferences", "Manage appearance and privacy preferences", "preferences")
	data.HubLinks = RegisteredHubPages("/server/preferences", data.Language)
	c.HTML(http.StatusOK, "base.tmpl", data)
}

// ServeOwnerTokens renders the owner token page. Token values are decrypted
// only when the one-use reveal cookie names a record.
func ServeOwnerTokens(c *RequestContext) {
	data := commonPageData(c, "Owner tokens", "Manage API tokens for this browser and connected tools", "tokens")
	data.ParentHub = "preferences"
	if tokenManager == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	identity, ok := webOwnerIdentity(c)
	data.OwnerToken = ok && identity.Kind == "primary"
	if data.OwnerToken {
		records, err := tokenManager.List(c.Request.Context(), identity.OwnerID)
		if err != nil {
			c.AbortWithStatus(http.StatusInternalServerError)
			return
		}
		for _, record := range records {
			data.TokenRecords = append(data.TokenRecords, tokenPageView(record, c.Request, data.Language))
			if record.Kind == "linked" {
				data.LinkedTokenCount++
			}
		}
		if reveal, err := c.Cookie("jokes_token_view"); err == nil {
			value, valid := verifyTokenViewCookie(reveal, time.Now())
			if !valid {
				value = ""
			}
			if value == "primary" {
				for _, record := range records {
					if record.Kind == "primary" {
						data.RevealedTokenID = record.ID
						data.RevealedToken, _ = tokenManager.Reveal(c.Request.Context(), identity.OwnerID, record.ID)
						break
					}
				}
			} else if id, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil {
				data.RevealedTokenID = id
				for _, record := range records {
					if record.ID == id && record.Kind == "linked" {
						data.RevealedToken, _ = tokenManager.RevealLinked(c.Request.Context(), identity.OwnerID, id)
						break
					}
				}
			}
			http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_token_view", Value: "", Path: "/server/preferences/tokens", MaxAge: -1, Secure: requestIsHTTPS(c), HttpOnly: true, SameSite: http.SameSiteStrictMode})
		}
	}
	c.Header("Cache-Control", "no-store")
	c.HTML(http.StatusOK, "base.tmpl", data)
}

func tokenView(r token.Record) TokenView {
	view := TokenView{ID: r.ID, Kind: r.Kind, Name: r.Name, Scope: r.Scope, Masked: r.Masked(), Last4: r.Last4, Created: r.CreatedAt.UTC().Format("2006-01-02 15:04 UTC"), Status: "active"}
	if r.LastUsed != nil {
		view.LastUsed = r.LastUsed.UTC().Format("2006-01-02 15:04 UTC")
	}
	if r.ExpiresAt != nil {
		view.Expires = r.ExpiresAt.UTC().Format("2006-01-02")
		if r.ExpiresAt.Before(time.Now()) {
			view.Status = "expired"
		}
	}
	if r.RevokedAt != nil {
		view.Status = "revoked"
	}
	return view
}

func tokenPageView(record token.Record, request *http.Request, language string) TokenView {
	view := tokenView(record)
	view.Created = i18n.FormatTime(request, record.CreatedAt, language)
	if record.LastUsed != nil {
		view.LastUsed = i18n.FormatTime(request, *record.LastUsed, language)
	}
	if record.ExpiresAt != nil {
		view.Expires = i18n.FormatDateForRequest(request, *record.ExpiresAt, language)
	}
	return view
}

func apiTokenRecordView(record token.Record) apiTokenView {
	status := "active"
	if record.RevokedAt != nil {
		status = "revoked"
	} else if record.ExpiresAt != nil && record.ExpiresAt.Before(time.Now()) {
		status = "expired"
	}
	var lastUsedAt, expiresAt *time.Time
	if record.LastUsed != nil {
		value := record.LastUsed.UTC()
		lastUsedAt = &value
	}
	if record.ExpiresAt != nil {
		value := record.ExpiresAt.UTC()
		expiresAt = &value
	}
	return apiTokenView{
		ID: record.PublicID, Name: record.Name, Kind: record.Kind, Scope: record.Scope, TokenMasked: record.Masked(),
		CreatedAt: record.CreatedAt.UTC(), LastUsedAt: lastUsedAt, ExpiresAt: expiresAt, Status: status,
	}
}

func webOwnerIdentity(c *RequestContext) (token.Identity, bool) {
	raw, err := c.Cookie(ownerCookieName)
	if err != nil || raw == "" || tokenManager == nil {
		return token.Identity{}, false
	}
	identity, err := tokenManager.Authenticate(c.Request.Context(), raw)
	if err != nil {
		clearOwnerCookie(c)
		return token.Identity{}, false
	}
	setOwnerCookie(c, raw)
	return identity, true
}

func clearOwnerCookie(c *RequestContext) {
	http.SetCookie(c.Writer, &http.Cookie{Name: ownerCookieName, Value: "", Path: "/", MaxAge: -1, Secure: requestIsHTTPS(c), HttpOnly: true, SameSite: http.SameSiteStrictMode})
	expirePreferenceCookie(c.Writer, c, "jokes_owner_context")
}

func setOwnerCookie(c *RequestContext, raw string) {
	http.SetCookie(c.Writer, &http.Cookie{Name: ownerCookieName, Value: raw, Path: "/", MaxAge: int(ownerCookieMaxAge.Seconds()), Secure: requestIsHTTPS(c), HttpOnly: true, SameSite: http.SameSiteStrictMode})
	http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_owner_context", Value: "1", Path: "/", MaxAge: int(ownerCookieMaxAge.Seconds()), Secure: requestIsHTTPS(c), SameSite: http.SameSiteLaxMode})
}

func validateTokenCSRF(c *RequestContext) bool {
	return validateFrontendCSRF(c)
}

func tokenActionError(c *RequestContext, errorKey string) {
	data := commonPageData(c, "Owner tokens", "Manage API access for connected tools. Keep tokens private.", "tokens")
	data.ParentHub = "preferences"
	data.TokenError = i18n.T(data.Language, "tokens.error."+errorKey)
	if identity, ok := webOwnerIdentity(c); ok && identity.Kind == "primary" {
		data.OwnerToken = true
		records, _ := tokenManager.List(c.Request.Context(), identity.OwnerID)
		for _, record := range records {
			data.TokenRecords = append(data.TokenRecords, tokenPageView(record, c.Request, data.Language))
		}
	}
	c.Header("Cache-Control", "no-store")
	c.HTML(http.StatusBadRequest, "base.tmpl", data)
}

func auditTokenLifecycle(ctx context.Context, action, owner, prefix, source, scope string) {
	if err := tokenManager.Audit(ctx, action, owner, prefix, source, scope); err != nil {
		log.Printf("ERROR audit.token_lifecycle_write_failed action=%s", action)
	}
}

// OwnerTokenAction handles the CSRF-protected browser token forms.
func OwnerTokenAction(c *RequestContext) {
	if tokenManager == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !validateTokenCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	action := strings.TrimPrefix(c.Request.URL.Path, "/server/preferences/token/")
	identity, authenticated := webOwnerIdentity(c)
	if action == "create" {
		if authenticated {
			c.AbortWithStatus(http.StatusConflict)
			return
		}
		owner, raw, record, err := tokenManager.Issue(c.Request.Context())
		_ = owner
		if err != nil {
			tokenActionError(c, "create")
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.created", owner, record.Prefix, "issue", record.Scope)
		setOwnerCookie(c, raw)
		setTokenViewCookie(c, "primary")
		c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/preferences/tokens#primary"))
		return
	}
	if action == "restore" {
		raw := strings.TrimSpace(c.PostForm("token"))
		restored, err := tokenManager.Authenticate(c.Request.Context(), raw)
		if err != nil || restored.Kind != "primary" {
			tokenActionError(c, "restore")
			return
		}
		setOwnerCookie(c, raw)
		auditTokenLifecycle(c.Request.Context(), "token.restored", restored.OwnerID, restored.Record.Prefix, "web", "primary")
		c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/preferences/tokens"))
		return
	}
	if !authenticated || identity.Kind != "primary" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	switch action {
	case "forget":
		clearOwnerCookie(c)
	case "reveal":
		auditTokenLifecycle(c.Request.Context(), "token.revealed", identity.OwnerID, identity.Record.Prefix, "web", "primary")
		setTokenViewCookie(c, "primary")
	case "rotate":
		if c.PostForm("confirm") != "rotate" {
			tokenActionError(c, "confirmation")
			return
		}
		raw, err := tokenManager.Rotate(c.Request.Context(), identity.OwnerID, identity.TokenID)
		if err != nil {
			tokenActionError(c, "rotate_primary")
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.rotated", identity.OwnerID, identity.Record.Prefix, "web", "primary")
		setOwnerCookie(c, raw)
		setTokenViewCookie(c, "primary")
	case "revoke":
		if !token.ConstantTimeEqual(c.PostForm("confirm"), identity.Record.Last4) {
			tokenActionError(c, "confirmation")
			return
		}
		count, err := tokenManager.RevokeOwner(c.Request.Context(), identity.OwnerID)
		if err != nil {
			tokenActionError(c, "revoke_primary")
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.revoked", identity.OwnerID, identity.Record.Prefix, "web", "owner")
		_ = count
		clearOwnerCookie(c)
		if value := ClearSiteDataValue("token_revocation"); value != "" {
			c.Header("Clear-Site-Data", value)
		}
	default:
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	target := "/server/preferences/tokens"
	if action == "create" || action == "reveal" || action == "rotate" {
		target += "#primary"
	}
	c.Redirect(http.StatusSeeOther, PathURL(c.Request, target))
}

func setTokenViewCookie(c *RequestContext, value string) {
	signed := signTokenViewCookie(value)
	if signed == "" {
		return
	}
	http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_token_view", Value: signed, Path: "/server/preferences/tokens", MaxAge: 60, Expires: time.Now().Add(time.Minute), Secure: requestIsHTTPS(c), HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func signTokenViewCookie(value string) string {
	cookieSigningMu.RLock()
	key := append([]byte(nil), cookieSigningKey...)
	cookieSigningMu.RUnlock()
	if len(key) != 32 || value == "" {
		return ""
	}
	issued := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("token-view|" + value + "|" + issued))
	for index := range key {
		key[index] = 0
	}
	return value + "." + issued + "." + hex.EncodeToString(mac.Sum(nil))
}

func verifyTokenViewCookie(value string, now time.Time) (string, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 3 || parts[0] == "" {
		return "", false
	}
	issued, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || now.Unix() < issued || now.Unix()-issued > 60 {
		return "", false
	}
	supplied, err := hex.DecodeString(parts[2])
	if err != nil || len(supplied) != sha256.Size {
		return "", false
	}
	cookieSigningMu.RLock()
	keys := [][]byte{append([]byte(nil), cookieSigningKey...)}
	if len(cookiePreviousKey) == 32 && now.Before(cookiePreviousUntil) {
		keys = append(keys, append([]byte(nil), cookiePreviousKey...))
	}
	cookieSigningMu.RUnlock()
	for _, key := range keys {
		if len(key) != 32 {
			continue
		}
		mac := hmac.New(sha256.New, key)
		_, _ = mac.Write([]byte("token-view|" + parts[0] + "|" + parts[1]))
		matches := subtle.ConstantTimeCompare(supplied, mac.Sum(nil)) == 1
		for index := range key {
			key[index] = 0
		}
		if matches {
			return parts[0], true
		}
	}
	return "", false
}

// LinkedTokenAction handles create, reveal, rotate, update and revoke forms.
func LinkedTokenAction(c *RequestContext) {
	if tokenManager == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !validateTokenCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	identity, ok := webOwnerIdentity(c)
	if !ok || identity.Kind != "primary" {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	parts := strings.Split(strings.Trim(c.Request.URL.Path, "/"), "/")
	if len(parts) == 3 {
		expiry := c.PostForm("expires")
		if expiry == "custom" {
			expiry = c.PostForm("custom_expires")
		}
		_, record, err := tokenManager.CreateLinked(c.Request.Context(), identity.OwnerID, c.PostForm("name"), expiry, c.PostForm("scope"))
		if err != nil {
			tokenActionError(c, "create_linked")
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.created", identity.OwnerID, record.Prefix, "web", record.Scope)
		setTokenViewCookie(c, strconv.FormatInt(record.ID, 10))
		c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/preferences/tokens#token-"+strconv.FormatInt(record.ID, 10)))
		return
	}
	id, err := strconv.ParseInt(parts[len(parts)-2], 10, 64)
	if err != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	action := parts[len(parts)-1]
	var prefix string
	records, _ := tokenManager.List(c.Request.Context(), identity.OwnerID)
	for _, record := range records {
		if record.ID == id {
			prefix = record.Prefix
			break
		}
	}
	switch action {
	case "reveal":
		auditTokenLifecycle(c.Request.Context(), "token.revealed", identity.OwnerID, prefix, "web", "linked")
		setTokenViewCookie(c, strconv.FormatInt(id, 10))
	case "rotate":
		if c.PostForm("confirm") != "rotate" {
			tokenActionError(c, "confirmation")
			return
		}
		_, e := tokenManager.RotateLinked(c.Request.Context(), identity.OwnerID, id)
		if e != nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.rotated", identity.OwnerID, prefix, "web", "linked")
		setTokenViewCookie(c, strconv.FormatInt(id, 10))
	case "update":
		expiry := c.PostForm("expires")
		if expiry == "custom" {
			expiry = c.PostForm("custom_expires")
		}
		if err := tokenManager.Update(c.Request.Context(), identity.OwnerID, id, c.PostForm("name"), expiry); err != nil {
			tokenActionError(c, "update_linked")
			return
		}
	case "revoke":
		if c.PostForm("confirm") != "revoke" {
			tokenActionError(c, "confirmation")
			return
		}
		if err := tokenManager.RevokeLinked(c.Request.Context(), identity.OwnerID, id); err != nil {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		auditTokenLifecycle(c.Request.Context(), "token.revoked", identity.OwnerID, prefix, "web", "linked")
		if value := ClearSiteDataValue("token_revocation"); value != "" {
			c.Header("Clear-Site-Data", value)
		}
	default:
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/preferences/tokens#token-"+strconv.FormatInt(id, 10)))
}

func bearerToken(c *RequestContext) string {
	header := c.GetHeader("Authorization")
	if len(header) < 8 || !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func requestClientIPString(request *http.Request) string {
	if request == nil {
		return ""
	}
	network := RequestOverlayNetwork(request)
	if network == "" {
		network = OverlayRequestKind(request.Host)
	}
	if network == "tor" {
		if strings.HasPrefix(request.RemoteAddr, "tor:") && strings.TrimPrefix(request.RemoteAddr, "tor:") != "" {
			return request.RemoteAddr
		}
		return "tor"
	}
	if network == "i2p" {
		return "i2p"
	}
	if resolved := ResolveClientIP(request); resolved != nil {
		return resolved.String()
	}
	return ""
}

func apiPrimary(c *RequestContext) (token.Identity, bool) {
	if tokenManager == nil {
		return token.Identity{}, false
	}
	identity, err := tokenManager.Authenticate(c.Request.Context(), bearerToken(c))
	return identity, err == nil && identity.Kind == "primary"
}

func apiTokenError(c *RequestContext, status int, code, message string) {
	if status == http.StatusUnauthorized && strings.HasPrefix(c.GetHeader("User-Agent"), "jokes-cli/") {
		prefix := bearerToken(c)
		if len(prefix) > 12 {
			prefix = prefix[:12]
		}
		digest := sha256.Sum256([]byte(prefix))
		if err := RecordSecurityEvent(c.Request, "cli.token_rejected", map[string]any{
			"token_prefix_sha256": hex.EncodeToString(digest[:])[:8],
		}); err != nil {
			log.Printf("WARN: could not record CLI token rejection audit event: %v", err)
		}
		log.Printf("WARN security.cli.token_rejected token_prefix_sha256=%s", hex.EncodeToString(digest[:])[:8])
	}
	c.JSON(status, map[string]any{"ok": false, "error": code, "message": message})
}

// APIIssuePrimary issues a primary owner token without accepting cookie auth.
func APIIssuePrimary(c *RequestContext) {
	if tokenManager == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if bearerToken(c) != "" {
		if _, err := tokenManager.Authenticate(c.Request.Context(), bearerToken(c)); err == nil {
			apiTokenError(c, http.StatusConflict, "CONFLICT", "A valid token is already presented")
			return
		}
	}
	owner, raw, record, err := tokenManager.Issue(c.Request.Context())
	if err != nil {
		apiTokenError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Token could not be issued")
		return
	}
	auditTokenLifecycle(c.Request.Context(), "token.created", owner, record.Prefix, "issue", record.Scope)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, map[string]any{"ok": true, "data": map[string]any{"owner_token": raw, "token": apiTokenRecordView(record)}})
}

// APIListTokens returns masked owner token metadata to a primary bearer only.
func APIListTokens(c *RequestContext) {
	if tokenManager == nil {
		apiTokenError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Primary token required")
		return
	}
	identity, err := tokenManager.Authenticate(c.Request.Context(), bearerToken(c))
	if err != nil {
		apiTokenError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Primary token required")
		return
	}
	if identity.Kind != "primary" {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	records, err := tokenManager.List(c.Request.Context(), identity.OwnerID)
	if err != nil {
		apiTokenError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Tokens could not be listed")
		return
	}
	var primary *apiTokenView
	linked := make([]apiTokenView, 0, len(records))
	for _, r := range records {
		view := apiTokenRecordView(r)
		if r.Kind == "primary" {
			primary = &view
		} else {
			linked = append(linked, view)
		}
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"primary": primary, "linked": linked, "max_linked": tokenManager.MaxLinked()}})
}

func apiTokenID(c *RequestContext, ownerID string) (int64, bool) {
	publicID := c.Param("token_id")
	records, err := tokenManager.List(c.Request.Context(), ownerID)
	if err != nil {
		return 0, false
	}
	for _, record := range records {
		if record.PublicID == publicID && record.Kind == "linked" && record.RevokedAt == nil {
			return record.ID, true
		}
	}
	return 0, false
}

func APITokenAction(c *RequestContext, action string) {
	identity, ok := apiPrimary(c)
	if !ok {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	if c.Param("token_id") == "primary" {
		switch action {
		case "reveal":
			APIRevealPrimary(c)
		case "rotate":
			APIRotatePrimary(c)
		default:
			apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
		}
		return
	}
	id, valid := apiTokenID(c, identity.OwnerID)
	if !valid {
		apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
		return
	}
	if action == "reveal" {
		raw, err := tokenManager.RevealLinked(c.Request.Context(), identity.OwnerID, id)
		if err != nil {
			apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"token": raw}})
		return
	}
	if action == "rotate" {
		raw, err := tokenManager.RotateLinked(c.Request.Context(), identity.OwnerID, id)
		if err != nil {
			apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
			return
		}
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"token": raw}})
		return
	}
	if action == "update" {
		var body struct {
			Name    string `json:"name"`
			Expires string `json:"expires"`
		}
		if err := c.ShouldBindJSON(&body); err != nil {
			apiTokenError(c, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid request")
			return
		}
		if err := tokenManager.Update(c.Request.Context(), identity.OwnerID, id, body.Name, body.Expires); err != nil {
			apiTokenError(c, http.StatusBadRequest, "VALIDATION_FAILED", "Token could not be updated")
			return
		}
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"updated": true}})
		return
	}
	if action == "revoke" {
		if err := tokenManager.RevokeLinked(c.Request.Context(), identity.OwnerID, id); err != nil {
			apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
			return
		}
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"revoked": true}})
	}
}

func APICreateLinked(c *RequestContext) {
	identity, ok := apiPrimary(c)
	if !ok {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	var body struct {
		Name    string `json:"name"`
		Expires string `json:"expires"`
		Scope   string `json:"scope"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		apiTokenError(c, http.StatusBadRequest, "VALIDATION_FAILED", "Invalid request")
		return
	}
	raw, record, err := tokenManager.CreateLinked(c.Request.Context(), identity.OwnerID, body.Name, body.Expires, body.Scope)
	if err != nil {
		apiTokenError(c, http.StatusBadRequest, "VALIDATION_FAILED", "Linked token could not be created")
		return
	}
	auditTokenLifecycle(c.Request.Context(), "token.created", identity.OwnerID, record.Prefix, "api", record.Scope)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusCreated, map[string]any{"ok": true, "data": apiLinkedTokenCreated{apiTokenView: apiTokenRecordView(record), LinkedToken: raw}})
}

func APIRevealPrimary(c *RequestContext) {
	identity, ok := apiPrimary(c)
	if !ok {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	raw, err := tokenManager.Reveal(c.Request.Context(), identity.OwnerID, identity.TokenID)
	if err != nil {
		apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
		return
	}
	auditTokenLifecycle(c.Request.Context(), "token.revealed", identity.OwnerID, identity.Record.Prefix, "api", "primary")
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"token": raw}})
}

func APIRotatePrimary(c *RequestContext) {
	identity, ok := apiPrimary(c)
	if !ok {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	raw, err := tokenManager.Rotate(c.Request.Context(), identity.OwnerID, identity.TokenID)
	if err != nil {
		apiTokenError(c, http.StatusNotFound, "NOT_FOUND", "Token not found")
		return
	}
	auditTokenLifecycle(c.Request.Context(), "token.rotated", identity.OwnerID, identity.Record.Prefix, "api", "primary")
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"token": raw}})
}

func APIRevokePrimary(c *RequestContext) {
	identity, ok := apiPrimary(c)
	if !ok {
		apiTokenError(c, http.StatusForbidden, "FORBIDDEN", "Primary token required")
		return
	}
	var body struct {
		Confirm string `json:"confirm"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || !token.ConstantTimeEqual(body.Confirm, identity.Record.Last4) {
		apiTokenError(c, http.StatusBadRequest, "VALIDATION_FAILED", "Confirmation did not match")
		return
	}
	count, err := tokenManager.RevokeOwner(c.Request.Context(), identity.OwnerID)
	if err != nil {
		apiTokenError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Owner could not be revoked")
		return
	}
	auditTokenLifecycle(c.Request.Context(), "token.revoked", identity.OwnerID, identity.Record.Prefix, "api", "owner")
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"tokens": count, "resources": 0}})
}

// APIAuthCheck lets clients identify a valid owner credential without exposing it.
func APIAuthCheck(c *RequestContext) {
	if tokenManager == nil {
		apiTokenError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid token")
		return
	}
	raw := bearerToken(c)
	if ValidateOperatorToken(raw) {
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"kind": "operator"}})
		return
	}
	identity, err := tokenManager.Authenticate(c.Request.Context(), raw)
	if err != nil {
		apiTokenError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Invalid token")
		return
	}
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": map[string]any{"kind": "owner", "owner_id": identity.OwnerID}})
}

// ValidateBearer checks the same persistent token records used by REST auth.
func ValidateBearer(raw string) (string, error) {
	if tokenManager == nil {
		return "", token.ErrInvalid
	}
	identity, err := tokenManager.Authenticate(context.Background(), raw)
	return identity.Kind, err
}

// AuthenticateBearer returns token metadata using the same API credential lookup.
func AuthenticateBearer(ctx context.Context, raw string) (token.Identity, error) {
	if tokenManager == nil {
		return token.Identity{}, token.ErrInvalid
	}
	return tokenManager.Authenticate(ctx, raw)
}

// IdentifyBearer validates a token for request classification without updating
// last-used timestamps or authentication metrics.
func IdentifyBearer(ctx context.Context, raw string) (token.Identity, error) {
	if tokenManager == nil {
		return token.Identity{}, token.ErrInvalid
	}
	return tokenManager.Lookup(ctx, raw)
}

// IdentifyOwnerCookie validates the browser owner cookie without refreshing it,
// changing last-used state, or recording authentication metrics.
func IdentifyOwnerCookie(ctx context.Context, request *http.Request) (token.Identity, error) {
	if tokenManager == nil || request == nil {
		return token.Identity{}, token.ErrInvalid
	}
	cookie, err := request.Cookie(ownerCookieName)
	if err != nil || cookie.Value == "" {
		return token.Identity{}, token.ErrInvalid
	}
	return tokenManager.Lookup(ctx, cookie.Value)
}

// AuditMCPRequest records MCP use without storing the submitted credential.
func AuditMCPRequest(ctx context.Context, identity token.Identity) error {
	if tokenManager == nil {
		return token.ErrInvalid
	}
	return tokenManager.Audit(ctx, "mcp.request", identity.OwnerID, identity.Record.Prefix, "mcp", identity.Kind)
}

// ServePreferencesJSON exposes the same guest preference state to API clients.
func ServePreferencesJSON(c *RequestContext) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": effectivePreferenceState(c, nil)})
}

// SavePreferencesAPI applies a partial guest preference update without cookie auth or CSRF.
func SavePreferencesAPI(c *RequestContext) {
	values := url.Values{}
	if strings.Contains(c.GetHeader("Content-Type"), "application/json") {
		var supplied map[string]any
		if err := c.ShouldBindJSON(&supplied); err != nil {
			c.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": "Invalid preference data"})
			return
		}
		for key, value := range supplied {
			if text, ok := value.(string); ok {
				values.Set(key, text)
			} else {
				values.Set(key, "\x00")
			}
		}
	} else {
		if err := c.Request.ParseForm(); err != nil {
			c.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": "Invalid preference data"})
			return
		}
		values = c.Request.PostForm
	}
	preferences, ignored := preferenceValuesAndIgnored(values)
	if len(preferences) == 0 {
		c.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": "VALIDATION_FAILED", "message": "No valid preferences were supplied"})
		return
	}
	if !hasPreferenceConsent(c) {
		for key := range preferences {
			ignored = append(ignored, key)
		}
		sort.Strings(ignored)
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": preferenceMutationState(c, nil, []string{}, ignored, true)})
		return
	}
	applied := make([]string, 0, len(preferences))
	for key, value := range preferences {
		http.SetCookie(c.Writer, &http.Cookie{Name: key, Value: value, Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		applied = append(applied, key)
	}
	sort.Strings(applied)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, map[string]any{"ok": true, "data": preferenceMutationState(c, preferences, applied, ignored, false)})
}

// ServePreferenceSync renders a stateless export/import form for guest preferences.
func ServePreferenceSync(c *RequestContext) {
	values := make(map[string]string)
	if hasPreferenceConsent(c) {
		for _, cookieName := range []string{"theme", "lang"} {
			if cookie, err := c.Cookie(cookieName); err == nil {
				values[cookieName] = cookie
			}
		}
	}
	if values["theme"] != "dark" && values["theme"] != "light" && values["theme"] != "auto" {
		values["theme"] = defaultTheme()
	}
	if canonical := canonicalPreferenceLanguage(values["lang"]); canonical != "" {
		values["lang"] = canonical
	} else {
		values["lang"] = i18n.ResolveLanguage("", "", c.GetHeader("Accept-Language"))
	}
	canonical := url.Values{}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		canonical.Set(key, values[key])
	}
	query := canonical.Encode()
	origin := RequestOrigin(c)
	fullURL := origin + "/server/preferences/sync/import?" + query
	code := base64.RawURLEncoding.EncodeToString([]byte(query))
	format := preferenceSyncFormat(c.GetHeader("Accept"))
	if isBackendPath(c.Request.URL.Path) || format == "json" {
		c.Header("Cache-Control", "no-store")
		data := effectivePreferenceState(c, nil)
		data["url"], data["code"] = fullURL, code
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": data})
		return
	}
	if format == "plain" {
		c.Header("Cache-Control", "no-store")
		c.String(http.StatusOK, "URL: %s\nCode: %s\n", fullURL, code)
		return
	}
	data := commonPageData(c, "Sync preferences", "Export preferences or import them on another device", "preferences-sync")
	data.ParentHub = "preferences"
	data.SyncURL, data.SyncCode = fullURL, code
	c.Header("Cache-Control", "no-store")
	c.HTML(http.StatusOK, "base.tmpl", data)
}

func preferenceSyncFormat(accept string) string {
	type candidate struct {
		name     string
		media    string
		priority int
	}
	candidates := []candidate{{name: "html", media: "text/html", priority: 3}, {name: "json", media: "application/json", priority: 2}, {name: "plain", media: "text/plain", priority: 1}}
	if strings.TrimSpace(accept) == "" {
		return "html"
	}
	qualities := make(map[string]float64, len(candidates))
	specificities := make(map[string]int, len(candidates))
	for _, value := range strings.Split(accept, ",") {
		mediaType, parameters, err := mime.ParseMediaType(strings.TrimSpace(value))
		if err != nil {
			continue
		}
		quality := 1.0
		if raw, ok := parameters["q"]; ok {
			parsed, parseErr := strconv.ParseFloat(raw, 64)
			if parseErr != nil || parsed < 0 || parsed > 1 {
				continue
			}
			quality = parsed
		}
		for _, option := range candidates {
			specificity := -1
			switch {
			case mediaType == option.media:
				specificity = 2
			case mediaType == "*/*":
				specificity = 0
			case mediaType == strings.SplitN(option.media, "/", 2)[0]+"/*":
				specificity = 1
			}
			if specificity >= 0 {
				if specificity > specificities[option.name] || specificity == specificities[option.name] && quality > qualities[option.name] {
					specificities[option.name] = specificity
					qualities[option.name] = quality
				}
			}
		}
	}
	best := candidate{name: "html", priority: 3}
	bestQuality := 0.0
	for _, option := range candidates {
		quality := qualities[option.name]
		if quality > bestQuality || quality == bestQuality && quality > 0 && option.priority > best.priority {
			best, bestQuality = option, quality
		}
	}
	return best.name
}

// ImportPreferenceSync applies valid portable preference values additively.
func ImportPreferenceSync(c *RequestContext) {
	isAPI := isBackendPath(c.Request.URL.Path)
	input := url.Values{}
	for key, list := range c.Request.URL.Query() {
		for _, value := range list {
			input.Add(key, value)
		}
	}
	if c.Request.Method == http.MethodPost {
		if !isAPI && !validateFrontendCSRF(c) {
			ServeCSRFFailure(c)
			return
		}
		if isAPI && strings.Contains(c.GetHeader("Content-Type"), "application/json") {
			var supplied map[string]json.RawMessage
			if c.ShouldBindJSON(&supplied) == nil {
				for key, raw := range supplied {
					var value string
					if json.Unmarshal(raw, &value) == nil {
						input.Set(key, value)
					} else {
						input.Set(key, "\x00")
					}
				}
			}
		} else {
			if err := c.Request.ParseForm(); err == nil {
				for key, values := range c.Request.PostForm {
					if len(values) > 0 {
						input.Set(key, values[0])
					}
				}
			}
		}
	}
	code := strings.TrimSpace(input.Get("code"))
	input.Del("code")
	if len(code) <= 2048 && code != "" {
		if i := strings.IndexByte(code, '?'); i >= 0 {
			code = code[i+1:]
		}
		decoded := code
		trimmed := strings.TrimRight(code, "=")
		if !strings.Contains(trimmed, "=") {
			if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(code, "=")); err == nil {
				decoded = string(raw)
			} else if raw, err := base64.URLEncoding.DecodeString(code); err == nil {
				decoded = string(raw)
			} else {
				decoded = ""
			}
		}
		if parsed, err := url.ParseQuery(decoded); err == nil {
			for key, vals := range parsed {
				if _, exists := input[key]; !exists {
					input[key] = vals
				}
			}
		}
	}
	values, ignored := preferenceValuesAndIgnored(input)
	consentRequired := len(values) > 0 && !hasPreferenceConsent(c)
	if !consentRequired {
		for key, value := range values {
			http.SetCookie(c.Writer, &http.Cookie{Name: key, Value: value, Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		}
	}
	c.Header("Cache-Control", "no-store")
	if isAPI {
		applied := make([]string, 0, len(values))
		for key := range values {
			if consentRequired {
				ignored = append(ignored, key)
			} else {
				applied = append(applied, key)
			}
		}
		sort.Strings(applied)
		sort.Strings(ignored)
		updates := values
		if consentRequired {
			updates = nil
		}
		data := preferenceMutationState(c, updates, applied, ignored, consentRequired)
		c.JSON(http.StatusOK, map[string]any{"ok": true, "data": data})
		return
	}
	target := safeRedirectForRequest(c.Request, c.PostForm("redirect"))
	if target == "" {
		if referer, err := url.Parse(c.GetHeader("Referer")); err == nil && referer.Host == c.Request.Host && (referer.Scheme == "http" || referer.Scheme == "https") {
			target = safeRedirectForRequest(c.Request, referer.RequestURI())
		}
	}
	if target == "" {
		target = PathURL(c.Request, "/server/preferences/sync")
	}
	if consentRequired {
		separator := "?"
		if strings.Contains(target, "?") {
			separator = "&"
		}
		target += separator + "consent_required=1"
	}
	c.Redirect(http.StatusSeeOther, target)
}

func preferenceValues(input url.Values) map[string]string {
	values, _ := preferenceValuesAndIgnored(input)
	return values
}

func preferenceValuesAndIgnored(input url.Values) (map[string]string, []string) {
	values := make(map[string]string)
	ignored := make([]string, 0)
	keys := make([]string, 0, len(input))
	for key := range input {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	considered := 0
	for _, key := range keys {
		list := input[key]
		if key == "code" || key == "redirect" || key == "csrf_token" || key == "action" || key == "consent_form" || key == "consent_preferences" || key == "consent_analytics" || key == "ccpa_opt_out" {
			continue
		}
		if considered >= 32 {
			continue
		}
		considered++
		if len(list) == 0 || len(list[0]) > 64 {
			ignored = append(ignored, key)
			continue
		}
		value := list[0]
		switch key {
		case "theme":
			if value == "dark" || value == "light" || value == "auto" {
				values[key] = value
			} else {
				ignored = append(ignored, key)
			}
		case "lang":
			if canonical := canonicalPreferenceLanguage(value); canonical != "" {
				values[key] = canonical
			} else {
				ignored = append(ignored, key)
			}
		default:
			ignored = append(ignored, key)
		}
	}
	sort.Strings(ignored)
	return values, ignored
}

func canonicalPreferenceLanguage(value string) string {
	value = strings.TrimSpace(value)
	if i18n.IsSupported(value) {
		return i18n.ResolveLanguage(value, "", "")
	}
	for _, supported := range i18n.SupportedLanguages() {
		if strings.EqualFold(value, supported.Code) {
			return supported.Code
		}
	}
	if separator := strings.IndexByte(value, '-'); separator > 0 {
		base := value[:separator]
		for _, supported := range i18n.SupportedLanguages() {
			if strings.EqualFold(base, supported.Code) {
				return supported.Code
			}
		}
	}
	return ""
}

func effectivePreferenceState(c *RequestContext, updates map[string]string) map[string]any {
	state := map[string]string{"theme": defaultTheme(), "lang": i18n.ResolveLanguage("", "", c.GetHeader("Accept-Language"))}
	if hasPreferenceConsent(c) {
		for _, key := range []string{"theme", "lang"} {
			if value, err := c.Cookie(key); err == nil {
				if valid, ok := preferenceValues(url.Values{key: {value}})[key]; ok {
					state[key] = valid
				}
			}
		}
	}
	for key, value := range updates {
		if key == "theme" || key == "lang" {
			state[key] = value
		}
	}
	return map[string]any{"theme": state["theme"], "lang": state["lang"], "prefs": map[string]string{}}
}

func preferenceMutationState(c *RequestContext, updates map[string]string, applied, ignored []string, consentRequired bool) map[string]any {
	data := effectivePreferenceState(c, updates)
	data["applied"], data["ignored"] = applied, ignored
	if consentRequired {
		data["consent_required"] = true
	}
	return data
}

func safeRedirect(target string) string {
	if target == "" || strings.ContainsAny(target, "\\\r\n") {
		return ""
	}
	parsed, err := url.Parse(target)
	if err != nil || parsed.IsAbs() || parsed.Host != "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") || strings.Contains(parsed.Path, "//") {
		return ""
	}
	decodedPath, err := url.PathUnescape(parsed.Path)
	if err != nil || strings.ContainsAny(decodedPath, "\\\r\n") || strings.Contains(decodedPath, "//") {
		return ""
	}
	for _, segment := range strings.Split(decodedPath, "/") {
		if segment == "." || segment == ".." {
			return ""
		}
	}
	if strings.HasPrefix(decodedPath, "/server/preferences/sync/import") || decodedPath == "/server/preferences" || decodedPath == "/server/preferences/sync" {
		return ""
	}
	result := parsed.RequestURI()
	if parsed.Fragment != "" {
		result += "#" + parsed.EscapedFragment()
	}
	return result
}

func safeRedirectForRequest(request *http.Request, target string) string {
	target = safeRedirect(target)
	if target == "" {
		return ""
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return ""
	}
	prefix := strings.TrimSuffix(PathURL(request, "/"), "/")
	if prefix != "" && (parsed.Path == prefix || strings.HasPrefix(parsed.Path, prefix+"/")) {
		parsed.Path = strings.TrimPrefix(parsed.Path, prefix)
		if parsed.Path == "" {
			parsed.Path = "/"
		}
	}
	path := parsed.RequestURI()
	if parsed.Fragment != "" {
		path += "#" + parsed.EscapedFragment()
	}
	if safeRedirect(path) == "" {
		return ""
	}
	return PathURL(request, path)
}

func requestIsHTTPS(c *RequestContext) bool {
	return strings.HasPrefix(BuildURL(c.Request, "/"), "https://")
}

func RequestOrigin(c *RequestContext) string {
	resolved := BuildURL(c.Request, "/")
	parsed, err := url.Parse(resolved)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "http://localhost"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// RequestOriginFromRequest resolves the canonical origin for legacy HTTP handlers.
func RequestOriginFromRequest(request *http.Request) string {
	return RequestOrigin(&RequestContext{Request: request})
}

func requestFQDN(c *RequestContext) string {
	parsed, err := url.Parse(RequestOrigin(c))
	if err != nil {
		return "localhost"
	}
	return parsed.Hostname()
}

// SavePreferences validates and saves guest preferences without server storage.
func SavePreferences(c *RequestContext) {
	privacy, ccpaEnabledNow := currentPrivacySettings()
	previousConsent := readConsent(c)
	if !validateFrontendCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	if c.PostForm("action") == "reset" {
		for _, name := range []string{"theme", "lang", "cookie_consent", "ccpa_opt_out", "dismissed_announcements", "jokes_owner_context", "jokes_build"} {
			http.SetCookie(c.Writer, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		}
		http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_form_flash", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		c.Header("X-Form-Flash-Suppress", "1")
		c.Header("Clear-Site-Data", `"storage"`)
		c.Redirect(http.StatusSeeOther, PathURL(c.Request, "/server/preferences"))
		return
	}
	preferenceConsent := hasPreferenceConsent(c)
	if c.PostForm("consent_form") == "1" {
		consentState := readConsent(c)
		preferencesRequested, err := config.ParseBool(c.PostForm("consent_preferences"), false)
		if err != nil {
			preferencesRequested = consentState.Preferences
		}
		analyticsRequested, err := config.ParseBool(c.PostForm("consent_analytics"), false)
		if err != nil {
			analyticsRequested = consentState.Analytics
		}
		if PrivacySignal(c.Request) != "" {
			preferencesRequested, analyticsRequested = false, false
		}
		preferenceConsent = privacy.PreferencesEnabled && preferencesRequested
		analyticsConsent := privacy.AnalyticsEnabled && analyticsRequested
		consent, _ := json.Marshal(struct {
			Essential   bool  `json:"essential"`
			Preferences bool  `json:"preferences"`
			Analytics   bool  `json:"analytics"`
			Timestamp   int64 `json:"timestamp"`
		}{Essential: true, Preferences: preferenceConsent, Analytics: analyticsConsent, Timestamp: time.Now().Unix()})
		http.SetCookie(c.Writer, &http.Cookie{Name: "cookie_consent", Value: url.PathEscape(string(consent)), Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		recordConsentDifferences(c.Request, consentState, consentCookie{Essential: true, Preferences: preferenceConsent, Analytics: analyticsConsent})
		if (previousConsent.Preferences && !preferenceConsent) || (previousConsent.Analytics && !privacy.AnalyticsEnabled || previousConsent.Analytics && !analyticsRequested) {
			if value := ClearSiteDataValue("consent_withdrawal"); value != "" {
				c.Header("Clear-Site-Data", value)
			}
		}
	}
	if preferenceConsent {
		if theme := c.PostForm("theme"); theme == "dark" || theme == "light" || theme == "auto" {
			http.SetCookie(c.Writer, &http.Cookie{Name: "theme", Value: theme, Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		}
		if lang := c.PostForm("lang"); lang == "" {
			expirePreferenceCookie(c.Writer, c, "lang")
		} else if i18n.IsSupported(lang) {
			http.SetCookie(c.Writer, &http.Cookie{Name: "lang", Value: i18n.ResolveLanguage(lang, "", ""), Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
		}
	} else if c.PostForm("consent_form") == "1" {
		expirePreferenceCookie(c.Writer, c, "theme")
		expirePreferenceCookie(c.Writer, c, "lang")
	}
	if c.PostForm("consent_form") == "1" && ccpaEnabledNow && PrivacySignal(c.Request) == "" {
		if raw := c.PostForm("ccpa_opt_out"); raw == "" {
			expirePreferenceCookie(c.Writer, c, "ccpa_opt_out")
		} else if ccpaOptOut, parseErr := config.ParseBool(raw, false); parseErr == nil {
			if ccpaOptOut {
				http.SetCookie(c.Writer, &http.Cookie{Name: "ccpa_opt_out", Value: "true", Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
			} else {
				expirePreferenceCookie(c.Writer, c, "ccpa_opt_out")
			}
		}
	}
	target := safeRedirectForRequest(c.Request, c.PostForm("redirect"))
	if target == "" {
		target = PathURL(c.Request, "/server/preferences")
	}
	if !preferenceConsent && (c.PostForm("theme") != "" || c.PostForm("lang") != "") {
		c.Header("X-Form-Flash-Suppress", "1")
		parsed, err := url.Parse(target)
		if err == nil {
			query := parsed.Query()
			query.Set("consent_required", "1")
			parsed.RawQuery = query.Encode()
			target = parsed.String()
		}
	}
	c.Redirect(http.StatusSeeOther, target)
}

// SaveConsent records the visitor's essential-only or accept-all cookie choice.
func SaveConsent(c *RequestContext) {
	privacy, _ := currentPrivacySettings()
	previousConsent := readConsent(c)
	if !validateTokenCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	choice := c.PostForm("choice")
	if choice != "accept" && choice != "decline" && choice != "save" {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	preferencesAccepted := choice == "accept" || choice == "save" && c.PostForm("consent_preferences") == "true"
	analyticsAccepted := choice == "accept" || choice == "save" && c.PostForm("consent_analytics") == "true"
	if PrivacySignal(c.Request) != "" {
		preferencesAccepted = false
		analyticsAccepted = false
	}
	newConsent := consentCookie{
		Essential: true, Preferences: preferencesAccepted && privacy.PreferencesEnabled,
		Analytics: analyticsAccepted && privacy.AnalyticsEnabled, Timestamp: time.Now().Unix(),
	}
	consent, _ := json.Marshal(struct {
		Essential   bool  `json:"essential"`
		Preferences bool  `json:"preferences"`
		Analytics   bool  `json:"analytics"`
		Timestamp   int64 `json:"timestamp"`
	}{newConsent.Essential, newConsent.Preferences, newConsent.Analytics, newConsent.Timestamp})
	http.SetCookie(c.Writer, &http.Cookie{Name: "cookie_consent", Value: url.PathEscape(string(consent)), Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
	recordConsentDifferences(c.Request, previousConsent, newConsent)
	if (previousConsent.Preferences && !newConsent.Preferences) || (previousConsent.Analytics && !newConsent.Analytics) {
		if value := ClearSiteDataValue("consent_withdrawal"); value != "" {
			c.Header("Clear-Site-Data", value)
		}
	}
	if previousConsent.Preferences && !newConsent.Preferences {
		expirePreferenceCookie(c.Writer, c, "theme")
		expirePreferenceCookie(c.Writer, c, "lang")
	}
	target := safeRedirectForRequest(c.Request, c.PostForm("redirect"))
	if target == "" {
		target = PathURL(c.Request, "/")
	}
	c.Redirect(http.StatusSeeOther, target)
}

// SaveCCPA records or clears the browser's CCPA opt-out choice.
func SaveCCPA(c *RequestContext) {
	_, ccpaEnabledNow := currentPrivacySettings()
	if !ccpaEnabledNow {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if !validateTokenCSRF(c) {
		ServeCSRFFailure(c)
		return
	}
	if PrivacySignal(c.Request) != "" {
		c.Header("X-Form-Flash-Suppress", "1")
		target := safeRedirectForRequest(c.Request, c.PostForm("redirect"))
		if target == "" {
			target = PathURL(c.Request, "/server/privacy#ccpa-opt-out")
		}
		c.Redirect(http.StatusSeeOther, target)
		return
	}
	previousOptOut := cookieValue(c, "ccpa_opt_out") == "true"
	var newOptOut bool
	switch c.PostForm("choice") {
	case "opt-out":
		newOptOut = true
		http.SetCookie(c.Writer, &http.Cookie{Name: "ccpa_opt_out", Value: "true", Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
	case "opt-in":
		newOptOut = false
		expirePreferenceCookie(c.Writer, c, "ccpa_opt_out")
	default:
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if previousOptOut != newOptOut {
		recordConsentChange(c.Request, "ccpa_opt_out", newOptOut)
	}
	target := safeRedirectForRequest(c.Request, c.PostForm("redirect"))
	if target == "" {
		target = PathURL(c.Request, "/server/privacy#ccpa-opt-out")
	}
	c.Redirect(http.StatusSeeOther, target)
}

func recordConsentDifferences(request *http.Request, previous, next consentCookie) {
	if previous.Essential != next.Essential {
		recordConsentChange(request, "essential", next.Essential)
	}
	if previous.Preferences != next.Preferences {
		recordConsentChange(request, "preferences", next.Preferences)
	}
	if previous.Analytics != next.Analytics {
		recordConsentChange(request, "analytics", next.Analytics)
	}
}

func hasPreferenceConsent(c *RequestContext) bool {
	privacy, _ := currentPrivacySettings()
	return privacy.PreferencesEnabled && readConsent(c).Preferences
}

func cookieValue(c *RequestContext, name string) string {
	value, _ := c.Cookie(name)
	return value
}

type consentCookie struct {
	Essential   bool  `json:"essential"`
	Preferences bool  `json:"preferences"`
	Analytics   bool  `json:"analytics"`
	Timestamp   int64 `json:"timestamp"`
}

func consentForRequest(request *http.Request) consentCookie {
	if request == nil {
		return consentCookie{}
	}
	if PrivacySignal(request) != "" {
		return consentCookie{Essential: true, Timestamp: time.Now().Unix()}
	}
	value := cookieValueForRequest(request, "cookie_consent")
	var consent consentCookie
	var err error
	if value == "" {
		return consent
	}
	decoded, err := url.PathUnescape(value)
	if err != nil || json.Unmarshal([]byte(decoded), &consent) != nil || !consent.Essential || consent.Timestamp <= 0 {
		return consentCookie{}
	}
	return consent
}

func readConsent(c *RequestContext) consentCookie {
	return consentForRequest(c.Request)
}

func expirePreferenceCookie(writer http.ResponseWriter, c *RequestContext, name string) {
	http.SetCookie(writer, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
}

func commonPageData(c *RequestContext, title, description, pageName string) PageData {
	seo := pageSEO(title, description, RequestOrigin(c)+c.Request.URL.Path, pageName)
	brandName, brandTagline, brandDescription := currentBrandingIdentity()
	features := HealthSnapshot().Features
	healthStateMu.RLock()
	buildDate := healthBuildDate
	healthStateMu.RUnlock()
	if _, err := c.Cookie(ownerCookieName); err == nil && PrivacySignal(c.Request) == "" {
		http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_owner_context", Value: "1", Path: "/", MaxAge: int(ownerCookieMaxAge.Seconds()), Secure: requestIsHTTPS(c), SameSite: http.SameSiteLaxMode})
	}
	offlineCache := offlineCacheEligible(c)
	offlineVariantValue := ""
	languageCookie, _ := c.Cookie("lang")
	queryLanguage := c.Query("lang")
	language := i18n.ResolveLanguage(queryLanguage, languageCookie, c.GetHeader("Accept-Language"))
	privacySignalNotice := ""
	switch PrivacySignal(c.Request) {
	case "gpc":
		privacySignalNotice = i18n.T(language, "server_info.privacy.signal_gpc_notice")
	case "dnt":
		privacySignalNotice = i18n.T(language, "server_info.privacy.signal_dnt_notice")
	}
	if offlineCache {
		offlineVariantValue = offlineVariant(getTheme(c), language, readConsent(c), cookieValue(c, "ccpa_opt_out") == "true")
		c.Header("X-Offline-Cache", "public")
		c.Header("X-Offline-Variant", offlineVariantValue)
		addPageVary(c.Writer.Header(), "Cookie")
		addPageVary(c.Writer.Header(), "Accept-Language")
	}
	consent := hasPreferenceConsent(c)
	languagePreference := ""
	if consent && i18n.IsSupported(languageCookie) {
		languagePreference = i18n.ResolveLanguage(languageCookie, "", "")
	}
	if consent && i18n.IsSupported(queryLanguage) {
		http.SetCookie(c.Writer, &http.Cookie{Name: "lang", Value: language, Path: "/", MaxAge: 31536000, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
	}
	languageName := "English"
	for _, option := range i18n.SupportedLanguages() {
		if option.Code == language {
			languageName = option.NativeName
			break
		}
	}
	flashMessage := ""
	if flash, err := c.Cookie("jokes_form_flash"); err == nil && flash == "action_succeeded" {
		flashMessage = i18n.T(language, "common.action_succeeded")
		http.SetCookie(c.Writer, &http.Cookie{Name: "jokes_form_flash", Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: requestIsHTTPS(c), SameSite: http.SameSiteLaxMode})
	}
	ccpaValue, _ := c.Cookie("ccpa_opt_out")
	consentState := readConsent(c)
	privacySettingsNow, ccpaEnabledNow := currentPrivacySettings()
	retentionPeriod := privacySettingsNow.RetentionPeriod
	if privacySettingsNow.RetentionPeriods != nil {
		if value := privacySettingsNow.RetentionPeriods[language]; value != "" {
			retentionPeriod = value
		} else if value := privacySettingsNow.RetentionPeriods["default"]; value != "" {
			retentionPeriod = value
		}
	}
	privacy := privacySettingsNow
	privacy.EssentialDescription = i18n.T(language, "privacy.cookies.essential")
	privacy.PreferencesDescription = i18n.T(language, "privacy.cookies.preferences")
	privacy.AnalyticsDescription = i18n.T(language, "privacy.cookies.analytics")
	if privacy.Sold {
		privacy.AnalyticsSuffix = i18n.T(language, "privacy.cookies.analytics_suffix_sold")
	} else {
		privacy.AnalyticsSuffix = i18n.T(language, "privacy.cookies.analytics_suffix_not_sold")
	}
	privacy.ThirdParty = append([]PrivacyService(nil), privacy.ThirdParty...)
	privacy.Tracking = CurrentTrackingSettings()
	if provider := trackingProviderName(privacy.Tracking.Type); provider != "" {
		found := false
		for _, service := range privacy.ThirdParty {
			if strings.EqualFold(service.Name, provider) {
				found = true
				break
			}
		}
		if !found {
			privacy.ThirdParty = append(privacy.ThirdParty, PrivacyService{Name: provider, Purpose: "Analytics", DataSent: "Anonymized page views, browser type, country"})
		}
	}
	if privacy.PolicyText == "Privacy Policy" {
		privacy.PolicyText = i18n.T(language, "common.privacy_policy")
	}
	if privacy.DeclineText == "Decline" {
		privacy.DeclineText = i18n.T(language, "consent.decline")
	}
	if privacy.AcceptText == "I Agree" {
		privacy.AcceptText = i18n.T(language, "consent.accept")
	}
	if privacy.PreferencesText == "Manage Preferences" {
		privacy.PreferencesText = i18n.T(language, "consent.manage_preferences")
	}
	if privacy.Sold && privacy.ConsentMessage == "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data may be shared with or sold to third parties as described in our Privacy Policy." {
		privacy.ConsentMessage = i18n.T(language, "consent.message") + " " + i18n.T(language, "consent.ccpa_enabled")
	} else if !privacy.Sold && privacy.ConsentMessage == "In accordance with the EU GDPR law this message is being displayed. We use cookies for essential site functionality and, with your consent, for preferences and analytics. Your data is stored on our servers and is never sold." {
		privacy.ConsentMessage = i18n.T(language, "consent.message") + " " + i18n.T(language, "consent.ccpa_disabled")
	}
	privacy.RetentionPeriod = retentionPeriod
	if privacy.AnalyticsEnabled && privacy.AnalyticsSuffix != "" {
		privacy.AnalyticsDescription = strings.TrimSpace(privacy.AnalyticsDescription + " " + privacy.AnalyticsSuffix)
	}
	csrfTokenValue := csrfToken(c)
	return PageData{
		Request: c.Request,
		NoJS:    commonhttputil.IsTextBrowser(c.Request),
		Title:   title, Description: description, Theme: getTheme(c), OfflineVariant: offlineVariantValue, Page: pageName,
		Year: i18n.TimeInRequestZone(c.Request, time.Now()).Year(), Version: AssetVersion, BuildDate: buildDate, BuildDateDisplay: formatHealthDate(buildDate, c.Request, language), BrandName: brandName, BrandTagline: brandTagline, BrandDescription: brandDescription, TorEnabled: features.Tor.Enabled && features.Tor.Running && features.Tor.Hostname != "", TorAddress: features.Tor.Hostname, I2PEnabled: features.I2P.Enabled && features.I2P.Running && features.I2P.Hostname != "", I2PAddress: features.I2P.Hostname, AssetStamp: AssetStamp, RuntimeStamp: RuntimeStyleStamp(), ServerOrigin: RequestOrigin(c), TotalJokes: models.GetJokesCount(),
		TotalCategories: len(models.GetCategories()), Limit: 25, PageNumber: 1,
		CSRFToken: csrfTokenValue, NextTheme: nextTheme(getTheme(c)),
		PagePath: safePublicRequestURI(c.Request.URL.RequestURI()), CanonicalURL: seo.CanonicalURL, RequestFQDN: requestFQDN(c), SEO: seo, ResourceLabelPlural: i18n.T(language, "tokens.resource_label_plural"),
		Announcements: activeAnnouncements(c.Request, pageName, csrfTokenValue, time.Now().UTC()),
		Language:      language, LanguagePreference: languagePreference, LanguageDirection: i18n.Direction(language),
		FooterHubLinks: RegisteredFooterHubLinks(language),
		LanguageName:   languageName, LanguageOptions: i18n.SupportedLanguages(),
		ConsentPreferences: consentState.Preferences, ConsentAnalytics: consentState.Analytics,
		CCPAOptOut:            ccpaValue == "true" || PrivacySignal(c.Request) == "gpc",
		CCPAEnabled:           ccpaEnabledNow,
		FlashMessage:          flashMessage,
		ToastDuration:         currentRuntimeStyleSettings().ToastDuration,
		ToastWarningDuration:  currentRuntimeStyleSettings().WarningDuration,
		Privacy:               privacy,
		HasConsentCookie:      consentState.Essential,
		ConsentRequiredNotice: c.Query("consent_required") == "1",
		PrivacySignalNotice:   privacySignalNotice,
		DPOName:               contactDPOName, DPOEmail: resolvedDPOEmail(),
	}
}

func offlineCacheEligible(c *RequestContext) bool {
	if c.Request.Method != http.MethodGet || c.Request.URL.RawQuery != "" {
		return false
	}
	if len(GeoIPDeniedContentIDs(c.Request)) != 0 {
		return false
	}
	if PrivacySignal(c.Request) != "" {
		return false
	}
	if c.Request.URL.Path == "/server/privacy" {
		if _, ccpaEnabled := currentPrivacySettings(); ccpaEnabled {
			return false
		}
	}
	for _, announcement := range activeAnnouncements(c.Request, "", "", time.Now().UTC()) {
		if announcement.ShowDismissForm {
			return false
		}
	}
	for _, cookie := range c.Request.Cookies() {
		switch cookie.Name {
		case buildCookieName:
			if cookie.Value != AssetStamp {
				return false
			}
		case csrfCookieName:
			if cookie.Value == "" {
				return false
			}
		case "theme", "lang", "cookie_consent", "ccpa_opt_out", "dismissed_announcements":
			// These values affect shared page rendering and are part of the worker cache key.
		default:
			return false
		}
	}
	switch c.Request.URL.Path {
	case "/server/about", "/server/help", "/server/privacy", "/server/terms", "/server/security/policy", "/server/security/thanks":
		return true
	default:
		return false
	}
}

func offlineVariant(theme, language string, consent consentCookie, ccpaOptOut bool) string {
	preferences := '0'
	if consent.Preferences {
		preferences = '1'
	}
	analytics := '0'
	if consent.Analytics {
		analytics = '1'
	}
	ccpa := '0'
	if ccpaOptOut {
		ccpa = '1'
	}
	return theme + "." + language + ".e" + string(boolDigit(consent.Essential)) + "p" + string(preferences) + "a" + string(analytics) + "c" + string(ccpa)
}

func boolDigit(value bool) rune {
	if value {
		return '1'
	}
	return '0'
}

func nextTheme(theme string) string {
	switch theme {
	case "dark":
		return "light"
	case "light":
		return "auto"
	default:
		return "dark"
	}
}

func csrfToken(c *RequestContext) string {
	if token, err := c.Cookie(csrfCookieName); err == nil && validCSRFToken(token) {
		setCSRFTokenCookie(c, token)
		return token
	}
	return issueCSRFToken(c)
}

func issueCSRFToken(c *RequestContext) string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return ""
	}
	nonce := base64.RawURLEncoding.EncodeToString(raw)
	for index := range raw {
		raw[index] = 0
	}
	csrfTokenSecretMu.RLock()
	key := append([]byte(nil), csrfTokenSecret...)
	csrfTokenSecretMu.RUnlock()
	if len(key) != 32 {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	for index := range key {
		key[index] = 0
	}
	_, _ = mac.Write([]byte("csrf-v1|" + nonce))
	token := nonce + "." + hex.EncodeToString(mac.Sum(nil))
	setCSRFTokenCookie(c, token)
	return token
}

const csrfCookieName = "jokes_csrf"

func setCSRFTokenCookie(c *RequestContext, token string) {
	http.SetCookie(c.Writer, &http.Cookie{Name: csrfCookieName, Value: token, Path: "/", MaxAge: 30 * 24 * 60 * 60, SameSite: http.SameSiteLaxMode, Secure: requestIsHTTPS(c)})
}

func validCSRFToken(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 2 {
		return false
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(nonce) != 32 {
		return false
	}
	supplied, err := hex.DecodeString(parts[1])
	if err != nil || len(supplied) != sha256.Size {
		return false
	}
	csrfTokenSecretMu.RLock()
	key := append([]byte(nil), csrfTokenSecret...)
	csrfTokenSecretMu.RUnlock()
	if len(key) != 32 {
		return false
	}
	mac := hmac.New(sha256.New, key)
	for index := range key {
		key[index] = 0
	}
	_, _ = mac.Write([]byte("csrf-v1|" + parts[0]))
	return subtle.ConstantTimeCompare(supplied, mac.Sum(nil)) == 1
}

func parsePage(value string) int {
	page, err := strconv.Atoi(value)
	if err != nil || page < 1 {
		return 1
	}
	return page
}

func parseLimit(value string) int {
	limit, err := strconv.Atoi(value)
	if err != nil || limit < 1 {
		return 25
	}
	if limit > 100 {
		return 100
	}
	return limit
}

// ServeStatic serves embedded assets with version-aware cache headers.
func ServeStatic(c *RequestContext) {
	name, err := paths.SafeResourcePath(c.Param("filepath"))
	if err != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	filePath := path.Join("static", name)
	file, err := EmbeddedFiles.Open(filePath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	if c.Query("v") == AssetStamp {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		c.Header("Cache-Control", "no-cache")
		c.Header("ETag", `"`+AssetStamp+`"`)
		if ifNoneMatch(c, AssetStamp) {
			return
		}
	}
	content, err := io.ReadAll(file)
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	http.ServeContent(c.Writer, c.Request, info.Name(), info.ModTime(), bytes.NewReader(content))
}

// ServeManifest serves the PWA manifest with update-aware cache headers.
func ServeManifest(c *RequestContext) {
	contents, err := EmbeddedFiles.ReadFile("static/manifest.json")
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	contents = bytes.ReplaceAll(contents, []byte("__ASSET_STAMP__"), []byte(AssetStamp))
	prefix := PathURL(c.Request, "/")
	if prefix != "/" {
		contents = bytes.ReplaceAll(contents, []byte(`": "/`), []byte(`": "`+prefix))
	}
	c.Header("Content-Type", "application/manifest+json")
	c.Header("Cache-Control", "no-cache")
	c.Header("ETag", `"`+AssetStamp+`"`)
	if ifNoneMatch(c, AssetStamp) {
		return
	}
	c.Data(http.StatusOK, "application/manifest+json", contents)
}

// ServeServiceWorker serves the current versioned service worker.
func ServeServiceWorker(c *RequestContext) {
	contents, err := EmbeddedFiles.ReadFile("static/sw.js")
	if err != nil {
		c.AbortWithStatus(http.StatusInternalServerError)
		return
	}
	contents = bytes.ReplaceAll(contents, []byte("__ASSET_STAMP__"), []byte(AssetStamp))
	c.Header("Content-Type", "application/javascript; charset=utf-8")
	c.Header("Service-Worker-Allowed", PathURL(c.Request, "/"))
	c.Header("Cache-Control", "no-cache")
	c.Header("ETag", `"`+AssetStamp+`"`)
	if ifNoneMatch(c, AssetStamp) {
		return
	}
	c.Data(http.StatusOK, "application/javascript; charset=utf-8", contents)
}

func ifNoneMatch(c *RequestContext, stamp string) bool {
	etag := `"` + stamp + `"`
	for _, candidate := range strings.Split(c.GetHeader("If-None-Match"), ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			c.Status(http.StatusNotModified)
			return true
		}
	}
	return false
}

// getTheme resolves the visitor cookie or the configured site default.
func getTheme(c *RequestContext) string {
	privacy, _ := currentPrivacySettings()
	if !privacy.PreferencesEnabled {
		return defaultTheme()
	}
	theme, err := c.Cookie("theme")
	if err != nil || (theme != "dark" && theme != "light" && theme != "auto") {
		return defaultTheme()
	}
	return theme
}
