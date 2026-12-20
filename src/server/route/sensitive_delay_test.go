package route

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSensitiveWriteDelayBuffersFrontendSuccessFailureAndRedirect(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
	}{
		{name: "success", status: http.StatusSeeOther},
		{name: "failure", status: http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			var waited time.Duration
			handler := sensitiveWriteResponseDelayMiddleware(100*time.Millisecond, func(_ context.Context, delay time.Duration) { waited = delay })(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.Header().Set("Content-Type", "text/html; charset=utf-8")
				writer.Header().Add("Set-Cookie", "owner_token=value; Path=/; HttpOnly")
				writer.Header().Set("Location", "/server/preferences")
				writer.WriteHeader(test.status)
				_, _ = writer.Write([]byte("redirect body"))
			}))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/server/preferences", nil))
			if waited <= 0 || waited > 100*time.Millisecond {
				t.Fatalf("response floor wait = %s, want positive remainder up to 100ms", waited)
			}
			if response.Code != test.status || response.Header().Get("Location") != "/server/preferences" || response.Body.String() != "redirect body" {
				t.Fatalf("buffered response = %d headers=%v body=%q", response.Code, response.Header(), response.Body.String())
			}
			if got := response.Result().Cookies(); len(got) != 1 || got[0].Name != "owner_token" {
				t.Fatalf("buffered cookies = %#v", got)
			}
		})
	}
}

func TestSensitiveWriteDelayDoesNotDoubleDelayAPIOrSafeMethods(t *testing.T) {
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/api/v1/server/contact", nil),
		httptest.NewRequest(http.MethodGet, "/server/preferences", nil),
		httptest.NewRequest(http.MethodPost, "/server/events", nil),
	} {
		if request.URL.Path == "/server/events" {
			request.Header.Set("Accept", "text/event-stream")
		}
		waited := false
		handler := sensitiveWriteResponseDelayMiddleware(100*time.Millisecond, func(context.Context, time.Duration) { waited = true })(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte("ok"))
		}))
		handler.ServeHTTP(httptest.NewRecorder(), request)
		if waited {
			t.Errorf("request %s %s unexpectedly incurred frontend response delay", request.Method, request.URL.Path)
		}
	}
}

func TestSensitiveWriteDelayFlushPreservesStreaming(t *testing.T) {
	waited := false
	handler := sensitiveWriteResponseDelayMiddleware(time.Hour, func(context.Context, time.Duration) { waited = true })(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("event: update\n\n"))
		writer.(http.Flusher).Flush()
	}))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/server/events", nil))
	if waited || response.Body.String() != "event: update\n\n" || !response.Flushed {
		t.Fatalf("stream response waited=%t flushed=%t body=%q", waited, response.Flushed, response.Body.String())
	}
}
