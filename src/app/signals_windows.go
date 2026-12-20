//go:build windows

package app

import "os"

func shutdownSignals() []os.Signal       { return []os.Signal{os.Interrupt} }
func ignoreReloadSignal()                {}
func classifyServerSignal(os.Signal) int { return signalActionShutdown }
