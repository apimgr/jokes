package httputil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// HTTPResult contains the bounded response from an idempotent GET request.
type HTTPResult struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// GetWithRetry repeats idempotent GET requests for the PART 9 retry set.
func GetWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, baseDelay time.Duration, bodyLimit int64, retryAfterLimit time.Duration) (HTTPResult, error) {
	return getWithRetry(ctx, client, request, retries, baseDelay, bodyLimit, retryAfterLimit, false)
}

func GetTransferWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, baseDelay time.Duration, bodyLimit int64, retryAfterLimit time.Duration) (HTTPResult, error) {
	return getWithRetry(ctx, client, request, retries, baseDelay, bodyLimit, retryAfterLimit, true)
}

func getWithRetry(ctx context.Context, client *http.Client, request *http.Request, retries int, baseDelay time.Duration, bodyLimit int64, retryAfterLimit time.Duration, transfer bool) (HTTPResult, error) {
	if ctx == nil || request == nil || request.Method != http.MethodGet || bodyLimit <= 0 {
		return HTTPResult{}, errors.New("retrying GET requires a context, GET request, and positive response limit")
	}
	if client == nil {
		client = http.DefaultClient
	}
	if retries < 0 {
		retries = 0
	}
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		attemptRequest := request.Clone(ctx)
		var response *http.Response
		var err error
		if transfer {
			response, err = DoTransfer(ctx, client, attemptRequest)
		} else {
			response, err = client.Do(attemptRequest)
		}
		if err != nil {
			lastErr = err
			if attempt == retries || !retryableNetworkError(err) || !waitBeforeRetry(ctx, retryDelay(baseDelay, attempt)) {
				return HTTPResult{}, err
			}
			continue
		}
		if retryableStatus(response.StatusCode) && attempt < retries {
			wait := retryDelay(baseDelay, attempt)
			if retryAfter := parseRetryAfter(response.Header.Get("Retry-After"), time.Now()); retryAfter > 0 {
				wait = retryAfter
				if retryAfterLimit > 0 {
					wait = min(wait, retryAfterLimit)
				}
			}
			_ = response.Body.Close()
			if !waitBeforeRetry(ctx, wait) {
				return HTTPResult{StatusCode: response.StatusCode, Header: response.Header.Clone()}, nil
			}
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, bodyLimit+1))
		closeErr := response.Body.Close()
		if int64(len(body)) > bodyLimit {
			return HTTPResult{}, errors.New("HTTP response exceeds size limit")
		}
		if readErr != nil {
			lastErr = readErr
			if attempt == retries || !retryableNetworkError(readErr) || !waitBeforeRetry(ctx, retryDelay(baseDelay, attempt)) {
				return HTTPResult{}, readErr
			}
			continue
		}
		if closeErr != nil {
			return HTTPResult{}, closeErr
		}
		return HTTPResult{StatusCode: response.StatusCode, Header: response.Header.Clone(), Body: body}, nil
	}
	return HTTPResult{}, lastErr
}

func retryableStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func retryableNetworkError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		return true
	}
	var recordHeaderError tls.RecordHeaderError
	var certificateError *tls.CertificateVerificationError
	var rootError x509.SystemRootsError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameError x509.HostnameError
	return errors.As(err, &recordHeaderError) || errors.As(err, &certificateError) || errors.As(err, &rootError) || errors.As(err, &unknownAuthority) || errors.As(err, &hostnameError)
}

func retryDelay(base time.Duration, retryIndex int) time.Duration {
	if base <= 0 {
		return 0
	}
	const maximum = 30 * time.Second
	base = min(base, maximum)
	for index := 0; index < retryIndex && base < maximum; index++ {
		base = min(base*2, maximum)
	}
	return base/2 + time.Duration(rand.Int63n(int64(base-base/2)+1))
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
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

func waitBeforeRetry(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return ctx.Err() == nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Now().Add(wait).After(deadline) {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}
