package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
)

type buildHeaderWriter struct {
	http.ResponseWriter
	request  *http.Request
	prepared bool
}

// HTMLBuildHeadersMiddleware advertises the running build on every response
// and adds HTML cache and transition headers to rendered pages.
func HTMLBuildHeadersMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Build", AssetStamp)
			next.ServeHTTP(&buildHeaderWriter{ResponseWriter: w, request: r}, r)
		})
	}
}

func (w *buildHeaderWriter) WriteHeader(code int) {
	w.prepare(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *buildHeaderWriter) WriteHeaderNow() {
	w.prepare(http.StatusOK)
	w.ResponseWriter.WriteHeader(http.StatusOK)
}

func (w *buildHeaderWriter) Write(data []byte) (int, error) {
	w.prepare(http.StatusOK)
	return w.ResponseWriter.Write(data)
}

func (w *buildHeaderWriter) WriteString(value string) (int, error) {
	w.prepare(http.StatusOK)
	return io.WriteString(w.ResponseWriter, value)
}

func (w *buildHeaderWriter) Flush() {
	w.prepare(http.StatusOK)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *buildHeaderWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	return hijacker.Hijack()
}

func (w *buildHeaderWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *buildHeaderWriter) prepare(code int) {
	contentType := strings.ToLower(w.Header().Get("Content-Type"))
	if w.prepared || !strings.HasPrefix(contentType, "text/html") {
		return
	}
	w.prepared = true
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `"`+AssetStamp+`"`)
	previous, err := w.request.Cookie(buildCookieName)
	if code < http.StatusOK || code >= http.StatusMultipleChoices || !topLevelDocumentRequest(w.request) {
		return
	}
	if err == nil && previous.Value != AssetStamp && w.Header().Get("Clear-Site-Data") == "" {
		w.Header().Set("Clear-Site-Data", `"cache", "storage"`)
	}
	http.SetCookie(w, &http.Cookie{Name: buildCookieName, Value: AssetStamp, Path: "/", MaxAge: 31536000, Secure: OverlayRequestKind(w.request.Host) != "i2p", SameSite: http.SameSiteLaxMode})
}

func topLevelDocumentRequest(request *http.Request) bool {
	if request.Method != http.MethodGet {
		return false
	}
	destination, mode := request.Header.Get("Sec-Fetch-Dest"), request.Header.Get("Sec-Fetch-Mode")
	return destination == "" && mode == "" || destination == "document" && mode == "navigate"
}
