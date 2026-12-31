//go:build windows

package app

import (
	"encoding/binary"
	"net"
	"unsafe"

	"golang.org/x/sys/windows"
)

type ipv4ForwardRow struct {
	destination    uint32
	mask           uint32
	policy         uint32
	nextHop        uint32
	interfaceIndex uint32
	routeType      uint32
	protocol       uint32
	age            uint32
	nextHopAS      uint32
	metric1        uint32
	metric2        uint32
	metric3        uint32
	metric4        uint32
	metric5        uint32
}

func defaultGatewayIPv4() string {
	iphlpapi := windows.NewLazySystemDLL("iphlpapi.dll")
	getBestRoute := iphlpapi.NewProc("GetBestRoute")
	if getBestRoute.Find() != nil {
		return ""
	}
	var row ipv4ForwardRow
	result, _, _ := getBestRoute.Call(0, 0, uintptr(unsafe.Pointer(&row)))
	if result != 0 || row.nextHop == 0 {
		return ""
	}
	var address [4]byte
	binary.LittleEndian.PutUint32(address[:], row.nextHop)
	return net.IP(address[:]).String()
}
