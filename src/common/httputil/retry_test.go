package httputil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type retryRoundTripper struct {
	calls atomic.Int32
}

func (r *retryRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if r.calls.Add(1) == 1 {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), Request: request}, nil
}

func TestGetWithRetryRetriesNetworkErrors(t *testing.T) {
	transport := &retryRoundTripper{}
	client := &http.Client{Transport: transport}
	request, err := http.NewRequest(http.MethodGet, "https://source.invalid/data", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := GetWithRetry(context.Background(), client, request, 3, 0, 32, 0)
	if err != nil {
		t.Fatal(err)
	}
	if transport.calls.Load() != 2 || string(result.Body) != "ok" {
		t.Fatalf("calls=%d body=%q, want two calls and ok", transport.calls.Load(), result.Body)
	}
}

type failingRoundTripper struct{ err error }

func (r failingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) { return nil, r.err }

func TestGetWithRetryDoesNotRetryContextCancellation(t *testing.T) {
	client := &http.Client{Transport: failingRoundTripper{err: context.Canceled}}
	request, err := http.NewRequest(http.MethodGet, "https://source.invalid/data", nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := GetWithRetry(context.Background(), client, request, 3, 0, 32, 0)
	if !errors.Is(err, context.Canceled) || result.StatusCode != 0 {
		t.Fatalf("result=%+v error=%v, want canceled", result, err)
	}
}

func TestGetWithRetryRetriesOnlySpecifiedStatuses(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		wantCalls  int32
		wantStatus int
	}{
		{name: "request timeout retries", status: http.StatusRequestTimeout, wantCalls: 2, wantStatus: http.StatusOK},
		{name: "too many requests retries", status: http.StatusTooManyRequests, wantCalls: 2, wantStatus: http.StatusOK},
		{name: "bad gateway retries", status: http.StatusBadGateway, wantCalls: 2, wantStatus: http.StatusOK},
		{name: "service unavailable retries", status: http.StatusServiceUnavailable, wantCalls: 2, wantStatus: http.StatusOK},
		{name: "gateway timeout retries", status: http.StatusGatewayTimeout, wantCalls: 2, wantStatus: http.StatusOK},
		{name: "internal server error is final", status: http.StatusInternalServerError, wantCalls: 1, wantStatus: http.StatusInternalServerError},
		{name: "not found is final", status: http.StatusNotFound, wantCalls: 1, wantStatus: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(test.status)
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, "ok")
			}))
			defer server.Close()
			request, err := http.NewRequest(http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			result, err := GetWithRetry(context.Background(), server.Client(), request, 3, 0, 32, 0)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != test.wantCalls || result.StatusCode != test.wantStatus {
				t.Fatalf("calls=%d status=%d, want calls=%d status=%d", calls.Load(), result.StatusCode, test.wantCalls, test.wantStatus)
			}
			if test.wantStatus == http.StatusOK && string(result.Body) != "ok" {
				t.Fatalf("body=%q, want ok", result.Body)
			}
		})
	}
}

func TestGetWithRetryStopsWhenRetryAfterExceedsDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	result, err := GetWithRetry(ctx, server.Client(), request, 3, time.Second, 32, 0)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("calls=%d status=%d, want one 503 response", calls.Load(), result.StatusCode)
	}
}

func TestGetWithRetryAppliesExplicitRetryAfterLimit(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	result, err := GetWithRetry(context.Background(), server.Client(), request, 1, 0, 32, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || result.StatusCode != http.StatusOK || time.Since(started) > 500*time.Millisecond {
		t.Fatalf("calls=%d status=%d elapsed=%s, want a retry within explicit cap", calls.Load(), result.StatusCode, time.Since(started))
	}
}

func TestParseRetryAfterSupportsSecondsDatesAndLargeValues(t *testing.T) {
	now := time.Date(2026, time.December, 26, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value string
		want  time.Duration
	}{
		{value: " 3 ", want: 3 * time.Second},
		{value: now.Add(10 * time.Second).Format(http.TimeFormat), want: 10 * time.Second},
		{value: "999999999999999999", want: time.Duration(1<<63 - 1)},
		{value: "invalid", want: 0},
	} {
		if got := parseRetryAfter(test.value, now); got != test.want {
			t.Errorf("parseRetryAfter(%q) = %s, want %s", test.value, got, test.want)
		}
	}
}
