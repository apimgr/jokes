package httputil

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	RequestHeaderTimeout = 10 * time.Second
	TransferStallTimeout = 60 * time.Second
)

type transferBody struct {
	io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
	stall  time.Duration
}

func (body *transferBody) Read(buffer []byte) (int, error) {
	body.timer.Reset(body.stall)
	n, err := body.ReadCloser.Read(buffer)
	if n > 0 || err != nil {
		body.timer.Stop()
	}
	return n, err
}

func (body *transferBody) Close() error {
	body.timer.Stop()
	body.cancel()
	return body.ReadCloser.Close()
}

func DoTransfer(ctx context.Context, client *http.Client, request *http.Request) (*http.Response, error) {
	return doTransfer(ctx, client, request, TransferStallTimeout)
}

func doTransfer(ctx context.Context, client *http.Client, request *http.Request, stall time.Duration) (*http.Response, error) {
	if request == nil {
		return nil, errors.New("HTTP transfer request is nil")
	}
	if stall <= 0 {
		stall = TransferStallTimeout
	}
	if ctx == nil {
		ctx = request.Context()
	}
	transferContext, cancel := context.WithCancel(ctx)
	request = request.Clone(transferContext)
	if client == nil {
		client = http.DefaultClient
	}
	transferClient := *client
	transferClient.Timeout = 0
	timer := time.AfterFunc(stall, cancel)
	response, err := transferClient.Do(request)
	if err != nil {
		timer.Stop()
		cancel()
		return nil, err
	}
	response.Body = &transferBody{ReadCloser: response.Body, timer: timer, cancel: cancel, stall: stall}
	return response, nil
}
