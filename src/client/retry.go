package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// HTTPStatusError carries the status and Retry-After value used by the retry policy.
type HTTPStatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("http status %d", e.Status)
}

func isRetryable(err error) (bool, time.Duration) {
	if err == nil {
		return false, 0
	}
	var statusError *HTTPStatusError
	if errors.As(err, &statusError) {
		switch statusError.Status {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true, statusError.RetryAfter
		default:
			return false, 0
		}
	}
	if errors.Is(err, context.Canceled) {
		return false, 0
	}
	var requestError *url.Error
	if errors.As(err, &requestError) {
		err = requestError.Err
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) {
		return true, 0
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return true, 0
	}
	var recordHeaderError tls.RecordHeaderError
	var certificateError *tls.CertificateVerificationError
	var rootError x509.SystemRootsError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	if errors.As(err, &recordHeaderError) || errors.As(err, &certificateError) || errors.As(err, &rootError) || errors.As(err, &unknownAuthority) || errors.As(err, &hostnameError) {
		return true, 0
	}
	return false, 0
}

func doWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, delay time.Duration) (*http.Response, error) {
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		var written atomic.Bool
		trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { written.Store(true) }}
		attemptRequest := request.Clone(httptrace.WithClientTrace(ctx, trace))
		if attempt > 0 && request.Body != nil {
			if request.GetBody == nil {
				return nil, lastErr
			}
			body, err := request.GetBody()
			if err != nil {
				return nil, err
			}
			attemptRequest.Body = body
		}
		response, err := client.Do(attemptRequest)
		retryable, retryAfter := isRetryable(err)
		if err == nil {
			statusError := &HTTPStatusError{Status: response.StatusCode, RetryAfter: parseRetryAfter(response.Header.Get("Retry-After"), time.Now())}
			retryable, retryAfter = isRetryable(statusError)
			if !retryable {
				return response, nil
			}
			err = statusError
		}
		lastErr = err
		if !idempotentRequest(request) && written.Load() {
			retryable = false
		}
		if response != nil {
			if attempt == retries || !retryable {
				return response, nil
			}
			_ = response.Body.Close()
		}
		if attempt == retries || !retryable {
			return nil, lastErr
		}
		wait := retryBackoff(delay, attempt)
		if statusError, ok := lastErr.(*HTTPStatusError); ok {
			if _, present := response.Header["Retry-After"]; present {
				wait = statusError.RetryAfter
			}
		} else if retryAfter > 0 {
			wait = retryAfter
		}
		if !waitForRetry(ctx, wait) {
			return nil, lastErr
		}
	}
	return nil, lastErr
}

func idempotentRequest(request *http.Request) bool {
	switch request.Method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	default:
		return strings.TrimSpace(request.Header.Get("Idempotency-Key")) != ""
	}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		maximumSeconds := int64((time.Duration(1<<63 - 1)) / time.Second)
		if seconds > maximumSeconds {
			return time.Duration(1<<63 - 1)
		}
		return time.Duration(seconds) * time.Second
	}
	date, err := http.ParseTime(value)
	if err != nil || !date.After(now) {
		return 0
	}
	return date.Sub(now)
}

func retryBackoff(base time.Duration, retryIndex int) time.Duration {
	if base <= 0 {
		return 0
	}
	const maximum = 30 * time.Second
	if base > maximum {
		base = maximum
	}
	for index := 0; index < retryIndex && base < maximum; index++ {
		if base > maximum/2 {
			base = maximum
			break
		}
		base *= 2
	}
	minimum := base / 2
	span := base - minimum
	if span <= 0 {
		return base
	}
	return minimum + time.Duration(rand.Int63n(int64(span)+1))
}

func waitForRetry(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return true
	}
	if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
