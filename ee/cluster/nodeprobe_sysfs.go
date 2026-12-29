// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type linuxProbeRoots struct {
	sysRoot  string
	procRoot string
	devRoot  string
}

func probeLinuxNetwork(roots linuxProbeRoots, ifaceIPs map[string]interfaceIPs) NetworkCapabilities {
	caps := NetworkCapabilities{
		Interfaces:  []NetInterfaceInfo{},
		RDMADevices: []RDMADeviceInfo{},
	}

	// Check /dev/infiniband/uverbs* for user-space RDMA verbs access.
	if matches, err := filepath.Glob(filepath.Join(roots.devRoot, "infiniband", "uverbs*")); err == nil && len(matches) > 0 {
		caps.RDMAVerbsAvailable = true
	}

	// Enumerate RDMA / InfiniBand / RoCE devices under /sys/class/infiniband.
	netDevToRDMA := map[string]string{}
	ibRoot := filepath.Join(roots.sysRoot, "class", "infiniband")
	if entries, err := os.ReadDir(ibRoot); err == nil {
		for _, entry := range entries {
			devName := entry.Name()
			devDir := filepath.Join(ibRoot, devName)
			netDevs := readRDMANetDevs(devDir)
			for _, nd := range netDevs {
				netDevToRDMA[nd] = devName
			}

			portsDir := filepath.Join(devDir, "ports")
			portEntries, err := os.ReadDir(portsDir)
			if err != nil {
				continue
			}
			for _, pe := range portEntries {
				portNum, err := strconv.Atoi(pe.Name())
				if err != nil {
					continue
				}
				portDir := filepath.Join(portsDir, pe.Name())
				portNetDev := resolveRDMAPortNetDev(portDir, portNum, netDevs)
				if portNetDev != "" {
					netDevToRDMA[portNetDev] = devName
				}
				state := parseIBPortState(readTrimmed(filepath.Join(portDir, "state")))
				rawLayer := readTrimmed(filepath.Join(portDir, "link_layer"))
				linkLayer := normalizeRDMALinkLayer(rawLayer)
				rateRaw := readTrimmed(filepath.Join(portDir, "rate"))
				rateMbps := parseRDMARateMbps(rateRaw)
				gidValid, rocev2IPv4 := readRDMAPortGIDs(portDir)
				linkDowned := parseUint64(readTrimmed(filepath.Join(portDir, "counters", "link_downed")))
				caps.RDMADevices = append(caps.RDMADevices, RDMADeviceInfo{
					Name:          devName,
					Port:          portNum,
					State:         state,
					LinkLayer:     linkLayer,
					Rate:          rateRaw,
					RateMbps:      rateMbps,
					NetDev:        portNetDev,
					GIDValid:      gidValid,
					RoCEv2IPv4GID: rocev2IPv4,
					LinkDowned:    linkDowned,
				})
			}
		}
	}

	// Enumerate non-virtual network interfaces under /sys/class/net.
	netRoot := filepath.Join(roots.sysRoot, "class", "net")
	if entries, err := os.ReadDir(netRoot); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if isVirtualContainerInterface(name) {
				continue
			}
			dir := filepath.Join(netRoot, name)
			state := strings.ToLower(readTrimmed(filepath.Join(dir, "operstate")))
			mtu := parsePositiveInt(readTrimmed(filepath.Join(dir, "mtu")))
			speed := parsePositiveInt(readTrimmed(filepath.Join(dir, "speed")))
			ifaceType := parsePositiveInt(readTrimmed(filepath.Join(dir, "type")))
			linkLayer := "ethernet"
			if ifaceType == 32 {
				linkLayer = "infiniband"
			}
			rdmaDev := netDevToRDMA[name]
			ips := ifaceIPs[name]
			// Keep physical/bonded/RDMA interfaces and up interfaces with IP addresses.
			if rdmaDev == "" && state != "up" && speed <= 0 && len(ips.v4) == 0 && len(ips.v6) == 0 {
				continue
			}
			caps.Interfaces = append(caps.Interfaces, NetInterfaceInfo{
				Name:       name,
				State:      state,
				MTU:        mtu,
				SpeedMbps:  speed,
				IPv4Addrs:  append([]string(nil), ips.v4...),
				IPv4CIDRs:  append([]string(nil), ips.v4CIDR...),
				IPv6Addrs:  append([]string(nil), ips.v6...),
				LinkLayer:  linkLayer,
				RDMADevice: rdmaDev,
			})
		}
	}

	finalizeNetworkCapabilities(&caps)
	return caps
}

func probeLinuxOSBaseline(roots linuxProbeRoots) OSBaselineInfo {
	info := OSBaselineInfo{Applicable: true}
	if _, err := os.Stat(filepath.Join(roots.sysRoot, "fs", "cgroup", "cgroup.controllers")); err == nil {
		info.CgroupV2 = true
	}
	if raw := readTrimmed(filepath.Join(roots.sysRoot, "devices", "system", "node", "online")); raw != "" {
		info.NUMANodes = countLinuxRangeList(raw)
	}
	if data, err := os.ReadFile(filepath.Join(roots.procRoot, "meminfo")); err == nil {
		parseMeminfo(string(data), &info)
	}
	if bootID := readTrimmed(filepath.Join(roots.procRoot, "sys", "kernel", "random", "boot_id")); bootID != "" {
		info.BootID = bootID
	}
	if raw := readTrimmed(filepath.Join(roots.procRoot, "sys", "vm", "max_map_count")); raw != "" {
		info.VMMaxMapCount = parsePositiveInt(raw)
	}
	if v, ok := parseNonNegIntPtr(readTrimmed(filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "arp_ignore"))); ok {
		info.ARPIgnore = v
	}
	if v, ok := parseNonNegIntPtr(readTrimmed(filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "arp_announce"))); ok {
		info.ARPAnnounce = v
	}
	if v, ok := parseNonNegIntPtr(readTrimmed(filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "rp_filter"))); ok {
		info.RPFilter = v
	}
	if raw := readTrimmed(filepath.Join(roots.procRoot, "driver", "nvidia", "version")); raw != "" {
		info.NVIDIADriverVersion = parseNVIDIADriverVersion(raw)
	}
	return info
}

func readRDMANetDevs(devDir string) []string {
	entries, err := os.ReadDir(filepath.Join(devDir, "device", "net"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if name := strings.TrimSpace(e.Name()); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// resolveRDMAPortNetDev prefers the kernel's exact per-port GID netdev attribute
// (`ports/<p>/gid_attrs/ndevs/0`), falling back to device/net indexing for HCAs
// without gid_attrs.
func resolveRDMAPortNetDev(portDir string, portNum int, devNetDevs []string) string {
	ndevDir := filepath.Join(portDir, "gid_attrs", "ndevs")
	if entries, err := os.ReadDir(ndevDir); err == nil {
		for _, e := range entries {
			if nd := readTrimmed(filepath.Join(ndevDir, e.Name())); nd != "" {
				return nd
			}
		}
	}
	if portNum >= 1 && portNum <= len(devNetDevs) {
		return devNetDevs[portNum-1]
	}
	if len(devNetDevs) > 0 {
		return devNetDevs[0]
	}
	return ""
}

// readRDMAPortGIDs inspects `ports/<p>/gids/*` (and optional `gid_attrs/types/*`)
// to report whether at least one non-zero GID exists and whether an IPv4-mapped
// RoCEv2 GID is present for AF_INET collective communication. If the gids
// directory is absent on a minimal sysfs layout, valid defaults to true while
// rocev2IPv4 remains false.
func readRDMAPortGIDs(portDir string) (valid bool, rocev2IPv4 bool) {
	gidsDir := filepath.Join(portDir, "gids")
	entries, err := os.ReadDir(gidsDir)
	if err != nil {
		return true, false
	}
	if len(entries) == 0 {
		return false, false
	}
	for _, e := range entries {
		gid := readTrimmed(filepath.Join(gidsDir, e.Name()))
		if !isNonZeroGID(gid) {
			continue
		}
		valid = true
		if isIPv4MappedGID(gid) {
			gidType := strings.ToLower(readTrimmed(filepath.Join(portDir, "gid_attrs", "types", e.Name())))
			if gidType == "" || strings.Contains(gidType, "roce v2") {
				rocev2IPv4 = true
			}
		}
	}
	return valid, rocev2IPv4
}

func isIPv4MappedGID(raw string) bool {
	ip := net.ParseIP(strings.TrimSpace(raw))
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	return ip4 != nil && !ip4.IsUnspecified()
}

func isNonZeroGID(raw string) bool {
	cleaned := strings.ReplaceAll(strings.TrimSpace(raw), ":", "")
	if cleaned == "" {
		return false
	}
	for _, r := range cleaned {
		if r != '0' {
			return true
		}
	}
	return false
}

// parseNVIDIADriverVersion extracts the version number from `/proc/driver/nvidia/version`,
// e.g. "NVRM version: NVIDIA UNIX Open Kernel Module for aarch64  580.65.06  Release Build ...".
func parseNVIDIADriverVersion(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		if !strings.Contains(line, "NVRM version:") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if looksLikeDriverVersion(field) {
				return field
			}
		}
	}
	return ""
}

func looksLikeDriverVersion(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}

func readTrimmed(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func parsePositiveInt(s string) int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

func parseUint64(s string) uint64 {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func parseNonNegIntPtr(s string) (*int, bool) {
	if s == "" {
		return nil, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v < 0 {
		return nil, false
	}
	return &v, true
}

// parseIBPortState converts sysfs values like "4: ACTIVE" into "ACTIVE".
func parseIBPortState(raw string) string {
	raw = strings.TrimSpace(raw)
	if idx := strings.IndexByte(raw, ':'); idx >= 0 {
		raw = strings.TrimSpace(raw[idx+1:])
	}
	return strings.ToUpper(raw)
}

func normalizeRDMALinkLayer(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "ethernet":
		return "RoCEv2"
	case "infiniband":
		return "InfiniBand"
	default:
		return strings.TrimSpace(raw)
	}
}

// parseRDMARateMbps parses sysfs rate strings such as "200 Gb/sec (2X HDR)".
func parseRDMARateMbps(raw string) int {
	fields := strings.Fields(raw)
	if len(fields) < 2 {
		return 0
	}
	val, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || val <= 0 {
		return 0
	}
	unit := strings.ToLower(fields[1])
	switch {
	case strings.HasPrefix(unit, "gb"):
		return int(val*1000 + 0.5)
	case strings.HasPrefix(unit, "mb"):
		return int(val + 0.5)
	default:
		return 0
	}
}

// countLinuxRangeList parses Linux sysfs CPU/NUMA range syntax like "0", "0-1", "0-1,4-5".
func countLinuxRangeList(raw string) int {
	total := 0
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, ok := strings.Cut(part, "-"); ok {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 == nil && err2 == nil && hi >= lo {
				total += hi - lo + 1
			}
			continue
		}
		if _, err := strconv.Atoi(part); err == nil {
			total++
		}
	}
	return total
}

func parseMeminfo(content string, info *OSBaselineInfo) {
	var swapTotal, swapFree uint64
	for _, line := range strings.Split(content, "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		switch strings.TrimSpace(key) {
		case "HugePages_Total":
			if v, err := strconv.Atoi(fields[0]); err == nil && v >= 0 {
				info.HugePagesTotal = v
			}
		case "HugePages_Free":
			if v, err := strconv.Atoi(fields[0]); err == nil && v >= 0 {
				info.HugePagesFree = v
			}
		case "Hugepagesize":
			if bytes, ok := parseMeminfoBytes(fields); ok {
				info.HugePageSizeBytes = bytes
			}
		case "SwapTotal":
			if bytes, ok := parseMeminfoBytes(fields); ok {
				swapTotal = bytes
			}
		case "SwapFree":
			if bytes, ok := parseMeminfoBytes(fields); ok {
				swapFree = bytes
			}
		}
	}
	if swapTotal > 0 {
		info.SwapTotalBytes = swapTotal
		if swapTotal > swapFree {
			info.SwapUsedBytes = swapTotal - swapFree
		}
	}
}

func parseMeminfoBytes(fields []string) (uint64, bool) {
	v, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0, false
	}
	unit := ""
	if len(fields) > 1 {
		unit = strings.ToLower(fields[1])
	}
	switch unit {
	case "kb":
		return v * 1024, true
	case "mb":
		return v * 1024 * 1024, true
	default:
		return v, true
	}
}
