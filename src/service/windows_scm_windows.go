//go:build windows

package service

import (
	"context"
	"errors"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

func createWindowsService(name, binaryPath, displayName, description string) error {
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	service, err := manager.CreateService(name, binaryPath, mgr.Config{
		DisplayName:      displayName,
		Description:      description,
		StartType:        mgr.StartAutomatic,
		ServiceStartName: "NT SERVICE\\" + name,
	})
	if err != nil {
		return err
	}
	return service.Close()
}

// RunWindowsService runs the callback under the Windows Service Control Manager
// when the current process was started as a service.
func RunWindowsService(run func(context.Context)) (bool, error) {
	isService, err := windowsServiceProcess()
	if err != nil {
		return false, err
	}
	if !isService {
		return false, nil
	}
	if run == nil {
		return true, errors.New("Windows service callback is required")
	}
	if err := svc.Run(appName, windowsServiceHandler{run: run}); err != nil {
		return true, err
	}
	return true, nil
}

func windowsServiceProcess() (bool, error) { return svc.IsWindowsService() }

// IsWindowsServiceProcess reports whether this process was launched by SCM.
func IsWindowsServiceProcess() bool {
	isService, err := windowsServiceProcess()
	return err == nil && isService
}

type windowsServiceHandler struct {
	run func(context.Context)
}

func (handler windowsServiceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	changes <- svc.Status{State: svc.StartPending, WaitHint: 30_000}
	serviceContext, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.run(serviceContext)
	}()
	status := svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	changes <- status
	for {
		select {
		case <-done:
			cancel()
			return false, 0
		case request, open := <-requests:
			if !open {
				cancel()
				<-done
				return false, 0
			}
			switch request.Cmd {
			case svc.Interrogate:
				changes <- status
			case svc.Stop, svc.Shutdown:
				status = svc.Status{State: svc.StopPending, WaitHint: 30_000}
				changes <- status
				cancel()
				<-done
				return false, 0
			}
		}
	}
}
