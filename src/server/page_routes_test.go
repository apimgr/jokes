package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHeadOnlyHandlerPreservesMetadataWithoutCookiesOrBody(t *testing.T) {
	handler := HeadOnlyHandler(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodHead {
			t.Errorf("wrapped handler method = %q, want HEAD", request.Method)
		}
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.SetCookie(writer, &http.Cookie{Name: "session", Value: "secret"})
		writer.WriteHeader(http.StatusCreated)
		_, _ = writer.Write([]byte("ready"))
	}))
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodHead, "/", nil)
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("HEAD status = %d, want %d", response.Code, http.StatusCreated)
	}
	if response.Body.Len() != 0 {
		t.Fatalf("HEAD wrote %d response bytes", response.Body.Len())
	}
	if response.Header().Get("Set-Cookie") != "" {
		t.Fatal("HEAD response retained Set-Cookie")
	}
	if got := response.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("HEAD Content-Type = %q", got)
	}
	if got := response.Header().Get("Content-Length"); got != "5" {
		t.Errorf("HEAD Content-Length = %q, want 5", got)
	}
}

func TestIsCacheSafePageRequest(t *testing.T) {
	tests := []struct {
		method string
		path   string
		want   bool
	}{
		{method: "GET", path: "/", want: false},
		{method: "HEAD", path: "/jokes/11111111-1111-4111-8111-111111111111", want: false},
		{method: "GET", path: "/server/security/thanks", want: false},
		{method: "GET", path: "/server/security", want: false},
		{method: "GET", path: "/server/contact", want: false},
		{method: "GET", path: "/server/healthz", want: false},
		{method: "GET", path: "/server/security/report/sec_0123456789abcdef", want: false},
		{method: "POST", path: "/server/security/thanks", want: false},
		{method: "GET", path: "/server/unknown", want: false},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			if got := IsCacheSafePageRequest(test.method, test.path); got != test.want {
				t.Fatalf("IsCacheSafePageRequest() = %t, want %t", got, test.want)
			}
		})
	}
}
