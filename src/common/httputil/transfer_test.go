package httputil

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDoTransferUsesStallTimeoutWithoutClientTotalTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		time.Sleep(20 * time.Millisecond)
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, "started")
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	defer server.Close()

	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := doTransfer(context.Background(), &http.Client{Timeout: time.Millisecond}, request, time.Second)
	if err != nil {
		t.Fatalf("DoTransfer() error = %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err == nil {
		t.Fatal("DoTransfer() body read did not stop after the stall timeout")
	}
	if !strings.HasPrefix(string(body), "started") {
		t.Fatalf("partial transfer body = %q", body)
	}
}
