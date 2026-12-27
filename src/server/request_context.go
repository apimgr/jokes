package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	models "github.com/apimgr/jokes/src/server/model"
	"github.com/go-chi/chi/v5"
)

type privacySignalContextKey struct{}
type overlayNetworkContextKey struct{}
type geoIPDeniedContentIDsContextKey struct{}

var requestAuditRecorder = struct {
	sync.RWMutex
	record func(*http.Request, string, map[string]any) error
}{}

// SetRequestAuditRecorder connects request security events to the application audit log.
func SetRequestAuditRecorder(recorder func(*http.Request, string, map[string]any) error) {
	requestAuditRecorder.Lock()
	requestAuditRecorder.record = recorder
	requestAuditRecorder.Unlock()
}

// RecordSecurityEvent appends a request-scoped security event when configured.
func RecordSecurityEvent(request *http.Request, event string, details map[string]any) error {
	requestAuditRecorder.RLock()
	recorder := requestAuditRecorder.record
	requestAuditRecorder.RUnlock()
	if recorder == nil {
		return nil
	}
	return recorder(request, event, details)
}

// WithPrivacySignal marks a request with a browser privacy signal that the
// server is configured to honor.
func WithPrivacySignal(request *http.Request, signal string) *http.Request {
	if request == nil {
		return request
	}
	return request.WithContext(context.WithValue(request.Context(), privacySignalContextKey{}, signal))
}

// PrivacySignal reports the honored browser privacy signal for a request.
func PrivacySignal(request *http.Request) string {
	if request == nil {
		return ""
	}
	signal, _ := request.Context().Value(privacySignalContextKey{}).(string)
	return signal
}

// WithOverlayNetwork marks a request received through an app-owned overlay
// listener. The marker is set by the listener adapter, never from request
// headers.
func WithOverlayNetwork(request *http.Request, network string) *http.Request {
	if request == nil || (network != "tor" && network != "i2p") {
		return request
	}
	return request.WithContext(context.WithValue(request.Context(), overlayNetworkContextKey{}, network))
}

// RequestOverlayNetwork returns the trusted listener marker for a request.
func RequestOverlayNetwork(request *http.Request) string {
	if request == nil {
		return ""
	}
	network, _ := request.Context().Value(overlayNetworkContextKey{}).(string)
	if network != "tor" && network != "i2p" {
		return ""
	}
	return network
}

// WithGeoIPDeniedContentIDs attaches the matched operator content restrictions to a request.
func WithGeoIPDeniedContentIDs(request *http.Request, ids []string) *http.Request {
	if request == nil {
		return request
	}
	denied := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			denied[id] = struct{}{}
		}
	}
	return request.WithContext(context.WithValue(request.Context(), geoIPDeniedContentIDsContextKey{}, denied))
}

// GeoIPDeniedContentIDs returns a copy of the operator restrictions matched to a request.
func GeoIPDeniedContentIDs(request *http.Request) map[string]struct{} {
	if request == nil {
		return nil
	}
	denied, _ := request.Context().Value(geoIPDeniedContentIDsContextKey{}).(map[string]struct{})
	if len(denied) == 0 {
		return nil
	}
	result := make(map[string]struct{}, len(denied))
	for id := range denied {
		result[id] = struct{}{}
	}
	return result
}

// GeoIPContentRestricted reports whether an operator restriction denies one public content ID.
func GeoIPContentRestricted(request *http.Request, resourceType, canonicalID string) bool {
	if canonicalID == "" {
		return false
	}
	_, denied := GeoIPDeniedContentIDs(request)[resourceType+":"+canonicalID]
	return denied
}

// FilterGeoIPRestrictedJokes removes joke records denied by the request's operator policy.
func FilterGeoIPRestrictedJokes(request *http.Request, jokes []models.Joke) []models.Joke {
	denied := GeoIPDeniedContentIDs(request)
	if len(denied) == 0 {
		return jokes
	}
	filtered := make([]models.Joke, 0, len(jokes))
	for _, joke := range jokes {
		if _, restricted := denied["joke:"+joke.PublicID]; !restricted {
			filtered = append(filtered, joke)
		}
	}
	return filtered
}

// RequestContext supplies small request helpers to server handlers while
// keeping their transport and routing state in net/http and chi.
type RequestContext struct {
	Writer  http.ResponseWriter
	Request *http.Request
	aborted bool
}

// ContextHandler adapts a context-oriented server handler to net/http.
func ContextHandler(handler func(*RequestContext)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		apiRequest := request.URL.Path == "/api" || strings.HasPrefix(request.URL.Path, "/api/") || request.URL.Path == "/graphql"
		if request.Method == http.MethodPost && !apiRequest {
			writer = formFlashResponseWriter{ResponseWriter: writer, request: request}
		}
		handler(&RequestContext{Writer: writer, Request: request})
	}
}

type formFlashResponseWriter struct {
	http.ResponseWriter
	request *http.Request
}

func (writer formFlashResponseWriter) WriteHeader(status int) {
	if status == http.StatusSeeOther {
		header := writer.Header()
		if header.Get("X-Form-Flash-Suppress") != "1" {
			http.SetCookie(writer.ResponseWriter, &http.Cookie{
				Name: "jokes_form_flash", Value: "action_succeeded", Path: "/", MaxAge: 30,
				HttpOnly: true, Secure: requestIsHTTPS(&RequestContext{Request: writer.request}), SameSite: http.SameSiteLaxMode,
			})
		}
		header.Del("X-Form-Flash-Suppress")
	}
	writer.ResponseWriter.WriteHeader(status)
}

func (writer formFlashResponseWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (context *RequestContext) Header(name, value string) {
	context.Writer.Header().Set(name, value)
}

func (context *RequestContext) GetHeader(name string) string {
	return context.Request.Header.Get(name)
}

func (context *RequestContext) Param(name string) string {
	value := chi.URLParam(context.Request, name)
	if value == "" && name == "filepath" {
		return chi.URLParam(context.Request, "*")
	}
	return value
}

func (context *RequestContext) Query(name string) string {
	return context.Request.URL.Query().Get(name)
}

func (context *RequestContext) PostForm(name string) string {
	if context.Request.ParseForm() != nil {
		return ""
	}
	return context.Request.PostForm.Get(name)
}

func (context *RequestContext) Cookie(name string) (string, error) {
	cookie, err := context.Request.Cookie(name)
	if err != nil {
		return "", err
	}
	return cookie.Value, nil
}

func (context *RequestContext) ClientIP() string {
	return requestClientIPString(context.Request)
}

func (context *RequestContext) FullPath() string {
	if routeContext := chi.RouteContext(context.Request.Context()); routeContext != nil {
		return routeContext.RoutePattern()
	}
	return ""
}

func (context *RequestContext) ShouldBindJSON(destination any) error {
	return json.NewDecoder(context.Request.Body).Decode(destination)
}

func (context *RequestContext) JSON(status int, value any) {
	context.Writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	context.Writer.WriteHeader(status)
	_ = json.NewEncoder(context.Writer).Encode(value)
}

func (context *RequestContext) Data(status int, contentType string, body []byte) {
	context.Writer.Header().Set("Content-Type", contentType)
	context.Writer.WriteHeader(status)
	_, _ = context.Writer.Write(body)
}

func (context *RequestContext) String(status int, format string, values ...any) {
	context.Writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	context.Writer.WriteHeader(status)
	_, _ = fmt.Fprintf(context.Writer, format, values...)
}

func (context *RequestContext) HTML(status int, name string, value any) {
	started := time.Now()
	var body bytes.Buffer
	if Templates == nil {
		commonhttputil.RecordServerTiming(context.Request.Context(), "render", time.Since(started))
		renderTemplateFailure(context.Writer, context.Request)
		return
	}
	if err := Templates.ExecuteTemplate(&body, name, value); err != nil {
		log.Printf("ERROR server.template_render_failed template=%s err=%v", name, err)
		commonhttputil.RecordServerTiming(context.Request.Context(), "render", time.Since(started))
		renderTemplateFailure(context.Writer, context.Request)
		return
	}
	commonhttputil.RecordServerTiming(context.Request.Context(), "render", time.Since(started))
	context.Writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	context.Writer.WriteHeader(status)
	_, _ = context.Writer.Write(body.Bytes())
}

func renderTemplateFailure(writer http.ResponseWriter, request *http.Request) {
	status := http.StatusInternalServerError
	if request != nil && strings.Contains(request.Header.Get("Accept"), "application/json") {
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		writer.WriteHeader(status)
		_, _ = fmt.Fprintf(writer, "{\"ok\":false,\"error\":\"SERVER_ERROR\",\"message\":%q}\n", http.StatusText(status))
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(status)
	message := http.StatusText(status)
	_, _ = fmt.Fprintf(writer, "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width, initial-scale=1\"><title>%d %s</title></head><body><main><h1>%d %s</h1><p><a href=\"/\">Home</a></p></main></body></html>", status, message, status, message)
}

func (context *RequestContext) Redirect(status int, target string) {
	http.Redirect(context.Writer, context.Request, target, status)
}

func (context *RequestContext) Status(status int) {
	context.Writer.WriteHeader(status)
}

func (context *RequestContext) AbortWithStatus(status int) {
	context.aborted = true
	if context.Request != nil && strings.HasPrefix(context.Request.URL.Path, "/server/") && strings.Contains(context.Request.Header.Get("Accept"), "text/html") {
		ServeBrowserHTTPError(context, status)
		return
	}
	context.Writer.WriteHeader(status)
}

func (context *RequestContext) AbortWithStatusJSON(status int, value any) {
	context.aborted = true
	if context.Request != nil && strings.HasPrefix(context.Request.URL.Path, "/server/") && strings.Contains(context.Request.Header.Get("Accept"), "text/html") {
		ServeBrowserHTTPError(context, status)
		return
	}
	context.JSON(status, value)
}

func (context *RequestContext) Abort() {
	context.aborted = true
}

func (context *RequestContext) IsAborted() bool {
	return context.aborted
}
