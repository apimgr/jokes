//go:build linux

package app

import (
	"net"
	"os"
	"strconv"
	"strings"
)

func defaultGatewayIPv4() string {
	data, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return ""
	}
	return parseLinuxDefaultGateway(data)
}

func parseLinuxDefaultGateway(data []byte) string {
	lines := strings.Split(string(data), "\n")
	for _, line := range lines[1:] {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[1] != "00000000" {
			continue
		}
		flags, flagsErr := strconv.ParseUint(fields[3], 16, 32)
		gateway, gatewayErr := strconv.ParseUint(fields[2], 16, 32)
		if flagsErr == nil && gatewayErr == nil && flags&2 != 0 && gateway != 0 {
			return net.IPv4(byte(gateway), byte(gateway>>8), byte(gateway>>16), byte(gateway>>24)).String()
		}
	}
	return ""
}
