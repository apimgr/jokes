package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apimgr/jokes/src/config"
)

func TestRequestLimitRejectsOverflowAndReloads(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	})
	limits := config.RequestLimitsConfig{MaxActiveRequests: 1}
	srv := NewHTTPServer(":0", handler, nil, limits)
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	<-started
	second := httptest.NewRecorder()
	srv.Handler.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/", nil))
	if second.Code != http.StatusServiceUnavailable || second.Header().Get("Retry-After") != "1" {
		t.Fatalf("overflow response = %d, Retry-After %q", second.Code, second.Header().Get("Retry-After"))
	}
	WithRequestLimits(srv, config.RequestLimitsConfig{MaxActiveRequests: 2})
	thirdDone := make(chan struct{})
	go func() {
		defer close(thirdDone)
		srv.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}()
	<-started
	once.Do(func() { close(release) })
	<-firstDone
	<-thirdDone
}

type timeoutTrackingWriter struct {
	*httptest.ResponseRecorder
	readDeadlines  []time.Time
	writeDeadlines []time.Time
}

func (writer *timeoutTrackingWriter) SetReadDeadline(deadline time.Time) error {
	writer.readDeadlines = append(writer.readDeadlines, deadline)
	return nil
}

func (writer *timeoutTrackingWriter) SetWriteDeadline(deadline time.Time) error {
	writer.writeDeadlines = append(writer.writeDeadlines, deadline)
	return nil
}

func TestRequestTimeoutMiddlewareUsesClassDeadlines(t *testing.T) {
	SetRequestTimeoutPolicy(config.RequestLimitsConfig{ReadTimeout: "2s", WriteTimeout: "3s"})
	t.Cleanup(func() { SetRequestTimeoutPolicy(config.RequestLimitsConfig{}) })
	standardWriter := &timeoutTrackingWriter{ResponseRecorder: httptest.NewRecorder()}
	RequestTimeoutMiddleware("standard")(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte("standard"))
	})).ServeHTTP(standardWriter, httptest.NewRequest(http.MethodGet, "/", nil))
	if len(standardWriter.readDeadlines) < 2 || time.Until(standardWriter.readDeadlines[0]) < time.Second || time.Until(standardWriter.readDeadlines[0]) > 2*time.Second {
		t.Fatalf("standard read deadlines = %v", standardWriter.readDeadlines)
	}
	if len(standardWriter.writeDeadlines) < 2 || time.Until(standardWriter.writeDeadlines[0]) < 2*time.Second || time.Until(standardWriter.writeDeadlines[0]) > 3*time.Second {
		t.Fatalf("standard write deadlines = %v", standardWriter.writeDeadlines)
	}

	downloadWriter := &timeoutTrackingWriter{ResponseRecorder: httptest.NewRecorder()}
	RequestTimeoutMiddleware("download")(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte("download"))
	})).ServeHTTP(downloadWriter, httptest.NewRequest(http.MethodGet, "/download", nil))
	if len(downloadWriter.writeDeadlines) < 2 || time.Until(downloadWriter.writeDeadlines[0]) < 58*time.Second || time.Until(downloadWriter.writeDeadlines[0]) > 60*time.Second {
		t.Fatalf("download write deadlines = %v", downloadWriter.writeDeadlines)
	}

	uploadWriter := &timeoutTrackingWriter{ResponseRecorder: httptest.NewRecorder()}
	uploadRequest := httptest.NewRequest(http.MethodPost, "/upload", nil)
	uploadRequest.Body = io.NopCloser(strings.NewReader("payload"))
	RequestTimeoutMiddleware("upload")(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if _, err := io.ReadAll(request.Body); err != nil {
			t.Errorf("read upload body: %v", err)
		}
	})).ServeHTTP(uploadWriter, uploadRequest)
	if len(uploadWriter.readDeadlines) < 3 || time.Until(uploadWriter.readDeadlines[1]) < 58*time.Second || time.Until(uploadWriter.readDeadlines[1]) > 60*time.Second {
		t.Fatalf("upload read deadlines = %v", uploadWriter.readDeadlines)
	}
}
