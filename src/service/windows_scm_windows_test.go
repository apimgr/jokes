//go:build windows

package service

import (
	"context"
	"testing"

	"golang.org/x/sys/windows/svc"
)

func TestWindowsServiceHandlerStopsApplicationContext(t *testing.T) {
	requests := make(chan svc.ChangeRequest, 1)
	changes := make(chan svc.Status, 4)
	started := make(chan context.Context, 1)
	done := make(chan struct{})
	handler := windowsServiceHandler{run: func(ctx context.Context) {
		started <- ctx
		<-ctx.Done()
		close(done)
	}}
	result := make(chan struct {
		serviceSpecific bool
		exitCode        uint32
	}, 1)
	go func() {
		serviceSpecific, exitCode := handler.Execute(nil, requests, changes)
		result <- struct {
			serviceSpecific bool
			exitCode        uint32
		}{serviceSpecific, exitCode}
	}()
	ctx := <-started
	if ctx.Err() != nil {
		t.Fatal("service context canceled before stop control")
	}
	requests <- svc.ChangeRequest{Cmd: svc.Stop}
	<-done
	status := <-changes
	if status.State != svc.StartPending {
		t.Fatalf("initial service state = %v, want StartPending", status.State)
	}
	status = <-changes
	if status.State != svc.Running {
		t.Fatalf("started service state = %v, want Running", status.State)
	}
	status = <-changes
	if status.State != svc.StopPending {
		t.Fatalf("stopping service state = %v, want StopPending", status.State)
	}
	if got := <-result; got.serviceSpecific || got.exitCode != 0 {
		t.Fatalf("service result = %+v, want clean stop", got)
	}
}
