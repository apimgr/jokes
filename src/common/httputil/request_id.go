package httputil

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"
)

type requestIDKey struct{}

// WithRequestID adds a validated request identifier to a context.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, requestID)
}

// RequestID returns the request identifier attached to a context.
func RequestID(ctx context.Context) string {
	requestID, _ := ctx.Value(requestIDKey{}).(string)
	return requestID
}

type timingContextKey struct{}

type timingRecorder struct {
	mu     sync.Mutex
	values map[string]time.Duration
}

// WithServerTiming enables request-local timing collection for debug responses.
func WithServerTiming(ctx context.Context) context.Context {
	return context.WithValue(ctx, timingContextKey{}, &timingRecorder{values: make(map[string]time.Duration)})
}

// RecordServerTiming adds a measurable, non-sensitive request phase duration.
func RecordServerTiming(ctx context.Context, name string, duration time.Duration) {
	if ctx == nil {
		return
	}
	recorder, _ := ctx.Value(timingContextKey{}).(*timingRecorder)
	if recorder == nil || name != "db" && name != "render" || duration < 0 {
		return
	}
	recorder.mu.Lock()
	recorder.values[name] += duration
	recorder.mu.Unlock()
}

// ServerTiming returns request phase metrics in a stable order.
func ServerTiming(ctx context.Context) []string {
	recorder, _ := ctx.Value(timingContextKey{}).(*timingRecorder)
	if recorder == nil {
		return nil
	}
	recorder.mu.Lock()
	values := make(map[string]time.Duration, len(recorder.values))
	for name, duration := range recorder.values {
		values[name] = duration
	}
	recorder.mu.Unlock()
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		order := map[string]int{"db": 0, "render": 1}
		left, leftOK := order[names[i]]
		right, rightOK := order[names[j]]
		if leftOK && rightOK {
			return left < right
		}
		if leftOK {
			return true
		}
		if rightOK {
			return false
		}
		return names[i] < names[j]
	})
	result := make([]string, 0, len(names))
	for _, name := range names {
		result = append(result, name+";dur="+fmt.Sprintf("%.1f", float64(values[name].Microseconds())/1000))
	}
	return result
}

// PropagateRequestID copies a context request identifier to an outgoing request.
func PropagateRequestID(request *http.Request) {
	if request == nil {
		return
	}
	if requestID := RequestID(request.Context()); requestID != "" {
		request.Header.Set("X-Request-ID", requestID)
	}
}
