// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

//go:build !linux

package cluster

import (
	"context"
	"net"
)

func probeNetwork(_ context.Context) NetworkCapabilities {
	caps := NetworkCapabilities{
		Interfaces:  []NetInterfaceInfo{},
		RDMADevices: []RDMADeviceInfo{},
	}
	ifaceIPs := collectInterfaceIPs()
	ifaces, err := net.Interfaces()
	if err != nil {
		return caps
	}
	for _, iface := range ifaces {
		if isVirtualContainerInterface(iface.Name) || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		state := "down"
		if iface.Flags&net.FlagUp != 0 {
			state = "up"
		}
		ips := ifaceIPs[iface.Name]
		if state != "up" && len(ips.v4) == 0 && len(ips.v6) == 0 {
			continue
		}
		caps.Interfaces = append(caps.Interfaces, NetInterfaceInfo{
			Name:      iface.Name,
			State:     state,
			MTU:       iface.MTU,
			IPv4Addrs: append([]string(nil), ips.v4...),
			IPv4CIDRs: append([]string(nil), ips.v4CIDR...),
			IPv6Addrs: append([]string(nil), ips.v6...),
			LinkLayer: "ethernet",
		})
	}
	finalizeNetworkCapabilities(&caps)
	return caps
}

func probeOSBaseline(_ context.Context) OSBaselineInfo {
	return OSBaselineInfo{Applicable: false}
}
