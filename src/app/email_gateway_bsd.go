//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package app

import (
	"net"
	"syscall"

	"golang.org/x/net/route"
)

func defaultGatewayIPv4() string {
	raw, err := route.FetchRIB(syscall.AF_INET, route.RIBTypeRoute, 0)
	if err != nil {
		return ""
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, raw)
	if err != nil {
		return ""
	}
	for _, message := range messages {
		candidate, ok := message.(*route.RouteMessage)
		if !ok || candidate.Flags&syscall.RTF_UP == 0 || candidate.Flags&syscall.RTF_GATEWAY == 0 || len(candidate.Addrs) <= syscall.RTAX_GATEWAY || len(candidate.Addrs) <= syscall.RTAX_DST {
			continue
		}
		destination, ok := candidate.Addrs[syscall.RTAX_DST].(*route.Inet4Addr)
		if !ok || destination.IP != [4]byte{} {
			continue
		}
		gateway, ok := candidate.Addrs[syscall.RTAX_GATEWAY].(*route.Inet4Addr)
		if !ok || gateway.IP == [4]byte{} {
			continue
		}
		return net.IP(gateway.IP[:]).String()
	}
	return ""
}
