// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultProbeTTL        = 45 * time.Second
	defaultRefreshCooldown = 2 * time.Second
	defaultProbeTimeout    = 4 * time.Second
	defaultProbeCmdTimeout = 3 * time.Second
	maxReportedInterfaces  = 32
	maxReportedRDMADevices = 16
)

// NodeCapabilities describes a node's container runtime, high-speed interconnect,
// RDMA/RoCE devices, and OS baseline limits. Probed only when the Enterprise
// distributed cluster feature is enabled.
type NodeCapabilities struct {
	ProbedAt   time.Time           `json:"probed_at"`
	Docker     DockerCapability    `json:"docker"`
	Network    NetworkCapabilities `json:"network"`
	OSBaseline OSBaselineInfo      `json:"os_baseline"`
}

// DockerCapability summarizes the local Docker daemon and GPU container
// runtime readiness without exposing raw daemon configuration.
type DockerCapability struct {
	Installed        bool   `json:"installed"`
	Running          bool   `json:"running"`
	SocketAccessible bool   `json:"socket_accessible"`
	Version          string `json:"version,omitempty"`
	Architecture     string `json:"architecture,omitempty"`
	StorageDriver    string `json:"storage_driver,omitempty"`
	DefaultRuntime   string `json:"default_runtime,omitempty"`
	NVIDIARuntime    bool   `json:"nvidia_runtime"`
	NVIDIACDI        bool   `json:"nvidia_cdi"`
	NVIDIAToolkit    bool   `json:"nvidia_toolkit"`
	ROCMAvailable    bool   `json:"rocm_available,omitempty"`
	Rootless         bool   `json:"rootless,omitempty"`
	Error            string `json:"error,omitempty"`
}

// Ready reports whether Docker is reachable and ready to launch containers.
func (d DockerCapability) Ready() bool {
	return d.Running && d.SocketAccessible
}

// NVIDIAReady reports whether Docker can attach NVIDIA GPUs via the nvidia
// runtime, CDI, or the native --gpus NVIDIA Container Toolkit hook.
func (d DockerCapability) NVIDIAReady() bool {
	return d.Ready() && (d.NVIDIARuntime || d.NVIDIACDI || d.NVIDIAToolkit)
}

// GPUReady reports whether Docker can attach either NVIDIA or AMD ROCm GPUs.
func (d DockerCapability) GPUReady() bool {
	return d.NVIDIAReady() || (d.Ready() && d.ROCMAvailable)
}

// NetworkCapabilities captures physical/high-speed network interfaces and
// RDMA/RoCE devices relevant for distributed tensor/pipeline parallel traffic.
type NetworkCapabilities struct {
	Interfaces          []NetInterfaceInfo `json:"interfaces"`
	RDMADevices         []RDMADeviceInfo   `json:"rdma_devices"`
	RDMAVerbsAvailable  bool               `json:"rdma_verbs_available"`
	RoCEAvailable       bool               `json:"roce_available"`
	InfiniBandAvailable bool               `json:"infiniband_available"`
	MaxLinkMbps         int                `json:"max_link_mbps,omitempty"`
	RecommendedIfaces   []string           `json:"recommended_ifaces,omitempty"`
}

// RDMAReady reports whether user-space RDMA verbs and at least one active
// RoCE or InfiniBand device are available.
func (n NetworkCapabilities) RDMAReady() bool {
	return n.RDMAVerbsAvailable && (n.RoCEAvailable || n.InfiniBandAvailable)
}

// NetInterfaceInfo describes one non-ephemeral network interface.
type NetInterfaceInfo struct {
	Name       string   `json:"name"`
	State      string   `json:"state,omitempty"`
	MTU        int      `json:"mtu,omitempty"`
	SpeedMbps  int      `json:"speed_mbps,omitempty"`
	IPv4Addrs  []string `json:"ipv4_addrs,omitempty"`
	IPv4CIDRs  []string `json:"ipv4_cidrs,omitempty"`
	IPv6Addrs  []string `json:"ipv6_addrs,omitempty"`
	LinkLayer  string   `json:"link_layer,omitempty"`
	RDMADevice string   `json:"rdma_device,omitempty"`
}

// RDMADeviceInfo describes one active or detected InfiniBand/RoCE device port.
type RDMADeviceInfo struct {
	Name          string `json:"name"`
	Port          int    `json:"port,omitempty"`
	State         string `json:"state,omitempty"`
	LinkLayer     string `json:"link_layer,omitempty"`
	Rate          string `json:"rate,omitempty"`
	RateMbps      int    `json:"rate_mbps,omitempty"`
	NetDev        string `json:"net_dev,omitempty"`
	GIDValid      bool   `json:"gid_valid"`
	RoCEv2IPv4GID bool   `json:"rocev2_ipv4_gid,omitempty"`
	LinkDowned    uint64 `json:"link_downed,omitempty"`
}

// OSBaselineInfo reports host kernel, driver, reboot identity, and resource
// limits that affect multi-node GPU container inference.
type OSBaselineInfo struct {
	Applicable          bool   `json:"applicable"`
	KernelVersion       string `json:"kernel_version,omitempty"`
	BootID              string `json:"boot_id,omitempty"`
	NVIDIADriverVersion string `json:"nvidia_driver_version,omitempty"`
	CgroupV2            bool   `json:"cgroup_v2,omitempty"`
	MemlockLimitBytes   uint64 `json:"memlock_limit_bytes,omitempty"`
	MemlockUnlimited    bool   `json:"memlock_unlimited,omitempty"`
	NofileLimit         uint64 `json:"nofile_limit,omitempty"`
	VMMaxMapCount       int    `json:"vm_max_map_count,omitempty"`
	ARPIgnore           *int   `json:"arp_ignore,omitempty"`
	ARPAnnounce         *int   `json:"arp_announce,omitempty"`
	RPFilter            *int   `json:"rp_filter,omitempty"`
	ShmTotalBytes       uint64 `json:"shm_total_bytes,omitempty"`
	ShmFreeBytes        uint64 `json:"shm_free_bytes,omitempty"`
	SwapTotalBytes      uint64 `json:"swap_total_bytes,omitempty"`
	SwapUsedBytes       uint64 `json:"swap_used_bytes,omitempty"`
	HugePagesTotal      int    `json:"hugepages_total,omitempty"`
	HugePagesFree       int    `json:"hugepages_free,omitempty"`
	HugePageSizeBytes   uint64 `json:"hugepage_size_bytes,omitempty"`
	NUMANodes           int    `json:"numa_nodes,omitempty"`
	GPUUnifiedMemory    bool   `json:"gpu_unified_memory,omitempty"`
}

func cloneCapabilities(in *NodeCapabilities) *NodeCapabilities {
	if in == nil {
		return nil
	}
	cp := *in
	if in.Network.Interfaces != nil {
		cp.Network.Interfaces = make([]NetInterfaceInfo, len(in.Network.Interfaces))
		for i, iface := range in.Network.Interfaces {
			cp.Network.Interfaces[i] = iface
			if iface.IPv4Addrs != nil {
				cp.Network.Interfaces[i].IPv4Addrs = append([]string(nil), iface.IPv4Addrs...)
			}
			if iface.IPv4CIDRs != nil {
				cp.Network.Interfaces[i].IPv4CIDRs = append([]string(nil), iface.IPv4CIDRs...)
			}
			if iface.IPv6Addrs != nil {
				cp.Network.Interfaces[i].IPv6Addrs = append([]string(nil), iface.IPv6Addrs...)
			}
		}
	}
	if in.Network.RDMADevices != nil {
		cp.Network.RDMADevices = append([]RDMADeviceInfo(nil), in.Network.RDMADevices...)
	}
	if in.Network.RecommendedIfaces != nil {
		cp.Network.RecommendedIfaces = append([]string(nil), in.Network.RecommendedIfaces...)
	}
	if in.OSBaseline.ARPIgnore != nil {
		v := *in.OSBaseline.ARPIgnore
		cp.OSBaseline.ARPIgnore = &v
	}
	if in.OSBaseline.ARPAnnounce != nil {
		v := *in.OSBaseline.ARPAnnounce
		cp.OSBaseline.ARPAnnounce = &v
	}
	if in.OSBaseline.RPFilter != nil {
		v := *in.OSBaseline.RPFilter
		cp.OSBaseline.RPFilter = &v
	}
	return &cp
}

// nodeProbeCache caches NodeCapabilities with TTL expiration, singleflight
// deduplication, and refresh cooldown so neither status heartbeats nor rapid
// API refreshes can fork-bomb subprocess probes.
type nodeProbeCache struct {
	probeFn   func(context.Context) NodeCapabilities
	onUpdated func()
	ttl       time.Duration
	cooldown  time.Duration
	now       func() time.Time

	mu         sync.Mutex
	cached     *NodeCapabilities
	probedAt   time.Time
	generation uint64
	inFlight   chan struct{}
}

func newNodeProbeCache(probeFn func(context.Context) NodeCapabilities) *nodeProbeCache {
	return &nodeProbeCache{
		probeFn:  probeFn,
		ttl:      defaultProbeTTL,
		cooldown: defaultRefreshCooldown,
		now:      time.Now,
	}
}

// Cached returns a copy of the currently cached snapshot without starting any
// background probe.
func (c *nodeProbeCache) Cached() *NodeCapabilities {
	c.mu.Lock()
	snap := cloneCapabilities(c.cached)
	c.mu.Unlock()
	return snap
}

// SnapshotOrWarm returns the cached probe result without blocking. If the cache
// is cold or expired and asyncCtx is active, it starts a single background refresh.
func (c *nodeProbeCache) SnapshotOrWarm(asyncCtx context.Context) *NodeCapabilities {
	c.mu.Lock()
	snap := cloneCapabilities(c.cached)
	fresh := c.cached != nil && c.now().Sub(c.probedAt) < c.ttl
	if !fresh && c.inFlight == nil && asyncCtx.Err() == nil {
		c.startLocked(asyncCtx)
	}
	c.mu.Unlock()
	return snap
}

// Get returns a fresh capability snapshot, running or joining an in-flight
// probe when the cache is cold or expired.
func (c *nodeProbeCache) Get(ctx context.Context, baseCtx context.Context) *NodeCapabilities {
	return c.fetch(ctx, baseCtx, false)
}

// Refresh forces a new probe unless one completed within the cooldown window.
func (c *nodeProbeCache) Refresh(ctx context.Context, baseCtx context.Context) *NodeCapabilities {
	return c.fetch(ctx, baseCtx, true)
}

// Reset discards the cached snapshot and invalidates any in-flight probe so
// an older Enterprise probe cannot repopulate the cache after license removal.
func (c *nodeProbeCache) Reset() {
	c.mu.Lock()
	c.generation++
	c.cached = nil
	c.probedAt = time.Time{}
	c.mu.Unlock()
}

func (c *nodeProbeCache) fetch(ctx context.Context, baseCtx context.Context, force bool) *NodeCapabilities {
	c.mu.Lock()
	age := c.now().Sub(c.probedAt)
	if c.cached != nil {
		if !force && age < c.ttl {
			snap := cloneCapabilities(c.cached)
			c.mu.Unlock()
			return snap
		}
		if force && age < c.cooldown {
			snap := cloneCapabilities(c.cached)
			c.mu.Unlock()
			return snap
		}
	}
	done := c.inFlight
	if done == nil {
		runBase := baseCtx
		if runBase == nil {
			runBase = context.Background()
		}
		done = c.startLocked(runBase)
	}
	c.mu.Unlock()

	select {
	case <-done:
	case <-ctx.Done():
	}

	c.mu.Lock()
	snap := cloneCapabilities(c.cached)
	c.mu.Unlock()
	return snap
}

func (c *nodeProbeCache) startLocked(baseCtx context.Context) chan struct{} {
	done := make(chan struct{})
	gen := c.generation
	c.inFlight = done
	go func() {
		probeCtx, cancel := context.WithTimeout(baseCtx, defaultProbeTimeout)
		defer cancel()
		res := c.probeFn(probeCtx)
		if res.ProbedAt.IsZero() {
			res.ProbedAt = c.now().UTC()
		}
		c.mu.Lock()
		updated := false
		// Only cache if the base context is still active and Reset() was not called mid-probe.
		if baseCtx.Err() == nil && c.generation == gen {
			cp := res
			c.cached = &cp
			c.probedAt = c.now()
			updated = true
		}
		if c.inFlight == done {
			c.inFlight = nil
		}
		cb := c.onUpdated
		close(done)
		c.mu.Unlock()
		if updated && cb != nil {
			cb()
		}
	}()
	return done
}

// probeLocalCapabilities runs the platform-specific Docker, network/RDMA, and
// OS baseline probes and normalizes slices so JSON payloads stay deterministic.
func probeLocalCapabilities(ctx context.Context) NodeCapabilities {
	caps := NodeCapabilities{
		ProbedAt:   time.Now().UTC(),
		Docker:     probeDocker(ctx),
		Network:    probeNetwork(ctx),
		OSBaseline: probeOSBaseline(ctx),
	}
	if caps.Network.Interfaces == nil {
		caps.Network.Interfaces = []NetInterfaceInfo{}
	}
	if caps.Network.RDMADevices == nil {
		caps.Network.RDMADevices = []RDMADeviceInfo{}
	}
	return caps
}

// isVirtualContainerInterface filters out ephemeral container/bridge/loopback
// interfaces so busy Docker hosts do not bloat cluster gossip payloads.
func isVirtualContainerInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" || lower == "lo" || lower == "lo0" {
		return true
	}
	for _, prefix := range []string{
		"veth", "docker", "br-", "cni", "flannel", "cali", "virbr", "podman", "kube", "utun", "awdl", "llw", "anpi", "bridge",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

type interfaceIPs struct {
	v4     []string
	v4CIDR []string
	v6     []string
}

// collectInterfaceIPs maps interface name -> sorted non-loopback, non-link-local
// IPv4 addresses, IPv4 CIDRs, and IPv6 addresses.
func collectInterfaceIPs() map[string]interfaceIPs {
	out := map[string]interfaceIPs{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var entry interfaceIPs
		for _, a := range addrs {
			var ip net.IP
			var ipNet *net.IPNet
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
				ipNet = v
			case *net.IPAddr:
				ip = v.IP
			}
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
				continue
			}
			if ip4 := ip.To4(); ip4 != nil {
				entry.v4 = append(entry.v4, ip4.String())
				if ipNet != nil {
					ones, bits := ipNet.Mask.Size()
					if bits == 32 || (bits == 128 && ones >= 96) {
						prefix := ones
						if bits == 128 {
							prefix = ones - 96
						}
						entry.v4CIDR = append(entry.v4CIDR, (&net.IPNet{IP: ip4, Mask: net.CIDRMask(prefix, 32)}).String())
					}
				}
			} else {
				entry.v6 = append(entry.v6, ip.String())
			}
		}
		if len(entry.v4) > 0 || len(entry.v6) > 0 {
			sort.Strings(entry.v4)
			sort.Strings(entry.v4CIDR)
			sort.Strings(entry.v6)
			out[iface.Name] = entry
		}
	}
	return out
}

// finalizeNetworkCapabilities sorts, caps, and summarizes network/RDMA results.
func finalizeNetworkCapabilities(netCaps *NetworkCapabilities) {
	if netCaps.Interfaces == nil {
		netCaps.Interfaces = []NetInterfaceInfo{}
	}
	if netCaps.RDMADevices == nil {
		netCaps.RDMADevices = []RDMADeviceInfo{}
	}

	sort.Slice(netCaps.Interfaces, func(i, j int) bool {
		a, b := netCaps.Interfaces[i], netCaps.Interfaces[j]
		aUp := strings.EqualFold(a.State, "up")
		bUp := strings.EqualFold(b.State, "up")
		if aUp != bUp {
			return aUp
		}
		if (a.RDMADevice != "") != (b.RDMADevice != "") {
			return a.RDMADevice != ""
		}
		if a.SpeedMbps != b.SpeedMbps {
			return a.SpeedMbps > b.SpeedMbps
		}
		if a.MTU != b.MTU {
			return a.MTU > b.MTU
		}
		return a.Name < b.Name
	})
	if len(netCaps.Interfaces) > maxReportedInterfaces {
		netCaps.Interfaces = netCaps.Interfaces[:maxReportedInterfaces]
	}

	sort.Slice(netCaps.RDMADevices, func(i, j int) bool {
		a, b := netCaps.RDMADevices[i], netCaps.RDMADevices[j]
		aAct := strings.EqualFold(a.State, "ACTIVE")
		bAct := strings.EqualFold(b.State, "ACTIVE")
		if aAct != bAct {
			return aAct
		}
		if a.RateMbps != b.RateMbps {
			return a.RateMbps > b.RateMbps
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Port < b.Port
	})
	if len(netCaps.RDMADevices) > maxReportedRDMADevices {
		netCaps.RDMADevices = netCaps.RDMADevices[:maxReportedRDMADevices]
	}

	netCaps.MaxLinkMbps = 0
	netCaps.RoCEAvailable = false
	netCaps.InfiniBandAvailable = false
	for _, dev := range netCaps.RDMADevices {
		if !strings.EqualFold(dev.State, "ACTIVE") {
			continue
		}
		if dev.RateMbps > netCaps.MaxLinkMbps {
			netCaps.MaxLinkMbps = dev.RateMbps
		}
		if !dev.GIDValid {
			continue
		}
		switch strings.ToLower(dev.LinkLayer) {
		case "infiniband":
			netCaps.InfiniBandAvailable = true
		case "rocev2", "ethernet":
			netCaps.RoCEAvailable = true
		}
	}

	var rdmaRecommended []string
	var fallbackRecommended []string
	seenRDMA := map[string]bool{}
	seenFallback := map[string]bool{}
	for _, iface := range netCaps.Interfaces {
		up := strings.EqualFold(iface.State, "up")
		if up && iface.SpeedMbps > netCaps.MaxLinkMbps {
			netCaps.MaxLinkMbps = iface.SpeedMbps
		}
		hasAddr := len(iface.IPv4Addrs) > 0 || len(iface.IPv6Addrs) > 0
		if !up || !hasAddr {
			continue
		}
		if iface.RDMADevice != "" {
			if !seenRDMA[iface.Name] && len(rdmaRecommended) < 4 {
				rdmaRecommended = append(rdmaRecommended, iface.Name)
				seenRDMA[iface.Name] = true
			}
			continue
		}
		if !seenFallback[iface.Name] && len(fallbackRecommended) < 4 && (iface.SpeedMbps >= 10000 || len(fallbackRecommended) == 0) {
			fallbackRecommended = append(fallbackRecommended, iface.Name)
			seenFallback[iface.Name] = true
		}
	}
	// When RDMA-backed high-speed rails exist (e.g. dual 200GbE ConnectX-7),
	// keep RecommendedIfaces strictly on those rails so NCCL_SOCKET_IFNAME does
	// not mix in slower management NICs.
	if len(rdmaRecommended) > 0 {
		netCaps.RecommendedIfaces = rdmaRecommended
	} else {
		netCaps.RecommendedIfaces = fallbackRecommended
	}
}
