package server

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	commonhttputil "github.com/apimgr/jokes/src/common/httputil"
	"github.com/apimgr/jokes/src/config"
)

type requestTimeoutPolicy struct {
	read  time.Duration
	write time.Duration
	stall time.Duration
}

type requestTimeoutState struct {
	policy requestTimeoutPolicy
}

var activeRequestTimeoutPolicy atomic.Pointer[requestTimeoutState]

// SetRequestTimeoutPolicy updates deadlines for newly started requests.
func SetRequestTimeoutPolicy(limits config.RequestLimitsConfig) {
	activeRequestTimeoutPolicy.Store(&requestTimeoutState{policy: requestTimeoutPolicy{
		read: limits.ReadTimeoutDuration(), write: limits.WriteTimeoutDuration(), stall: commonhttputil.TransferStallTimeout,
	}})
}

// RequestTimeoutMiddleware applies the configured deadline for one request class.
func RequestTimeoutMiddleware(class string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			state := activeRequestTimeoutPolicy.Load()
			if state == nil {
				SetRequestTimeoutPolicy(config.RequestLimitsConfig{})
				state = activeRequestTimeoutPolicy.Load()
			}
			policy := state.policy
			controller := http.NewResponseController(writer)
			started := time.Now()
			switch class {
			case "upload":
				_ = controller.SetReadDeadline(time.Time{})
				_ = controller.SetWriteDeadline(started.Add(policy.stall))
				if request.Body != nil {
					request.Body = &stallRequestBody{body: request.Body, controller: controller, timeout: policy.stall}
				}
				writer = &stallResponseWriter{ResponseWriter: writer, controller: controller, timeout: policy.stall}
			case "download", "stream":
				_ = controller.SetReadDeadline(time.Time{})
				_ = controller.SetWriteDeadline(started.Add(policy.stall))
				writer = &stallResponseWriter{ResponseWriter: writer, controller: controller, timeout: policy.stall}
			default:
				_ = controller.SetReadDeadline(started.Add(policy.read))
				_ = controller.SetWriteDeadline(started.Add(policy.write))
			}
			defer func() {
				_ = controller.SetReadDeadline(time.Time{})
				_ = controller.SetWriteDeadline(time.Time{})
			}()
			next.ServeHTTP(writer, request)
		})
	}
}

type stallRequestBody struct {
	body       io.ReadCloser
	controller *http.ResponseController
	timeout    time.Duration
}

func (body *stallRequestBody) Read(buffer []byte) (int, error) {
	_ = body.controller.SetReadDeadline(time.Now().Add(body.timeout))
	n, err := body.body.Read(buffer)
	if err == io.EOF {
		_ = body.controller.SetReadDeadline(time.Time{})
	}
	return n, err
}

func (body *stallRequestBody) Close() error { return body.body.Close() }

type stallResponseWriter struct {
	http.ResponseWriter
	controller *http.ResponseController
	timeout    time.Duration
}

func (writer *stallResponseWriter) Unwrap() http.ResponseWriter { return writer.ResponseWriter }

func (writer *stallResponseWriter) WriteHeader(status int) {
	writer.setDeadline()
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *stallResponseWriter) Write(buffer []byte) (int, error) {
	writer.setDeadline()
	return writer.ResponseWriter.Write(buffer)
}

func (writer *stallResponseWriter) Flush() {
	writer.setDeadline()
	_ = writer.controller.Flush()
}

func (writer *stallResponseWriter) FlushError() error {
	writer.setDeadline()
	return writer.controller.Flush()
}

func (writer *stallResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return writer.controller.Hijack()
}

func (writer *stallResponseWriter) Push(target string, options *http.PushOptions) error {
	pusher, ok := writer.ResponseWriter.(http.Pusher)
	if !ok {
		return http.ErrNotSupported
	}
	return pusher.Push(target, options)
}

func (writer *stallResponseWriter) setDeadline() {
	_ = writer.controller.SetWriteDeadline(time.Now().Add(writer.timeout))
}
