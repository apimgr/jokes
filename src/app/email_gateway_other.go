//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package app

func defaultGatewayIPv4() string { return "" }
