// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestProbeLinuxNetworkGB10AndVirtualFiltering(t *testing.T) {
	root := t.TempDir()
	roots := linuxProbeRoots{
		sysRoot:  filepath.Join(root, "sys"),
		procRoot: filepath.Join(root, "proc"),
		devRoot:  filepath.Join(root, "dev"),
	}

	// Simulate GB10 dual ConnectX-7 200GbE RoCEv2 + management 10GbE + 50 docker veths.
	writeTestFile(t, filepath.Join(roots.devRoot, "infiniband", "uverbs0"), "")
	writeTestFile(t, filepath.Join(roots.devRoot, "infiniband", "uverbs1"), "")

	for _, rdma := range []struct {
		dev, netdev, rate, ipv4GID, gidType, linkDowned string
	}{
		{"rocep1s0f0", "enp1s0f0np0", "200 Gb/sec (2X HDR)", "0000:0000:0000:0000:0000:ffff:5858:5833", "RoCE v2", "0"},
		{"roceP2p1s0f0", "enP2p1s0f0np0", "200 Gb/sec (2X HDR)", "", "", "12"},
	} {
		devDir := filepath.Join(roots.sysRoot, "class", "infiniband", rdma.dev)
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "state"), "4: ACTIVE\n")
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "link_layer"), "Ethernet\n")
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "rate"), rdma.rate+"\n")
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "gids", "0"), "fe80:0000:0000:0000:0211:22ff:fe33:4455\n")
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "gid_attrs", "ndevs", "0"), rdma.netdev+"\n")
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "gid_attrs", "types", "0"), "RoCE v2\n")
		if rdma.ipv4GID != "" {
			writeTestFile(t, filepath.Join(devDir, "ports", "1", "gids", "1"), rdma.ipv4GID+"\n")
			writeTestFile(t, filepath.Join(devDir, "ports", "1", "gid_attrs", "types", "1"), rdma.gidType+"\n")
		}
		writeTestFile(t, filepath.Join(devDir, "ports", "1", "counters", "link_downed"), rdma.linkDowned+"\n")
		if err := os.MkdirAll(filepath.Join(devDir, "device", "net", rdma.netdev), 0o755); err != nil {
			t.Fatal(err)
		}

		netDir := filepath.Join(roots.sysRoot, "class", "net", rdma.netdev)
		writeTestFile(t, filepath.Join(netDir, "operstate"), "up\n")
		writeTestFile(t, filepath.Join(netDir, "mtu"), "9000\n")
		writeTestFile(t, filepath.Join(netDir, "speed"), "200000\n")
		writeTestFile(t, filepath.Join(netDir, "type"), "1\n")
	}

	// Add an unplugged 400G DOWN port + a port with all-zero GID to verify
	// neither inflates MaxLinkMbps nor marks InfiniBandAvailable.
	downDev := filepath.Join(roots.sysRoot, "class", "infiniband", "mlx5_down")
	writeTestFile(t, filepath.Join(downDev, "ports", "1", "state"), "1: DOWN\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "1", "link_layer"), "InfiniBand\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "1", "rate"), "400 Gb/sec (4X NDR)\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "1", "gids", "0"), "0000:0000:0000:0000:0000:0000:0000:0000\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "2", "state"), "4: ACTIVE\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "2", "link_layer"), "InfiniBand\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "2", "rate"), "100 Gb/sec (4X EDR)\n")
	writeTestFile(t, filepath.Join(downDev, "ports", "2", "gids", "0"), "0000:0000:0000:0000:0000:0000:0000:0000\n")

	// Management NIC.
	mgmtDir := filepath.Join(roots.sysRoot, "class", "net", "enP7s7")
	writeTestFile(t, filepath.Join(mgmtDir, "operstate"), "up\n")
	writeTestFile(t, filepath.Join(mgmtDir, "mtu"), "1500\n")
	writeTestFile(t, filepath.Join(mgmtDir, "speed"), "10000\n")
	writeTestFile(t, filepath.Join(mgmtDir, "type"), "1\n")

	// Ephemeral container/bridge interfaces that must be filtered out.
	writeTestFile(t, filepath.Join(roots.sysRoot, "class", "net", "lo", "operstate"), "unknown\n")
	writeTestFile(t, filepath.Join(roots.sysRoot, "class", "net", "docker0", "operstate"), "up\n")
	writeTestFile(t, filepath.Join(roots.sysRoot, "class", "net", "br-123456", "operstate"), "up\n")
	for i := 0; i < 50; i++ {
		dir := filepath.Join(roots.sysRoot, "class", "net", fmt.Sprintf("veth%04d", i))
		writeTestFile(t, filepath.Join(dir, "operstate"), "up\n")
		writeTestFile(t, filepath.Join(dir, "mtu"), "1500\n")
		writeTestFile(t, filepath.Join(dir, "speed"), "10000\n")
	}

	ips := map[string]interfaceIPs{
		"enp1s0f0np0":   {v4: []string{"88.88.88.51"}, v4CIDR: []string{"88.88.88.51/24"}, v6: []string{"fd00:100::11"}},
		"enP2p1s0f0np0": {v4: []string{"10.20.0.51"}, v4CIDR: []string{"10.20.0.51/24"}},
		"enP7s7":        {v4: []string{"10.21.0.51"}, v4CIDR: []string{"10.21.0.51/24"}},
		"docker0":       {v4: []string{"172.17.0.1"}, v4CIDR: []string{"172.17.0.1/16"}},
	}

	netCaps := probeLinuxNetwork(roots, ips)
	if !netCaps.RDMAVerbsAvailable || !netCaps.RoCEAvailable || netCaps.InfiniBandAvailable {
		t.Fatalf("unexpected RDMA flags (DOWN / all-zero GID IB port must not enable IB): %+v", netCaps)
	}
	if !netCaps.RDMAReady() {
		t.Fatal("expected RDMAReady() == true")
	}
	if netCaps.MaxLinkMbps != 200000 {
		t.Fatalf("MaxLinkMbps = %d, want 200000 (DOWN 400G port must be ignored)", netCaps.MaxLinkMbps)
	}
	if len(netCaps.RDMADevices) != 4 {
		t.Fatalf("RDMADevices = %d, want 4: %+v", len(netCaps.RDMADevices), netCaps.RDMADevices)
	}
	if !netCaps.RDMADevices[0].GIDValid || !netCaps.RDMADevices[1].GIDValid {
		t.Fatalf("expected active GB10 RoCE ports to have GIDValid=true: %+v", netCaps.RDMADevices)
	}
	byName := map[string]RDMADeviceInfo{}
	for _, dev := range netCaps.RDMADevices {
		byName[dev.Name] = dev
	}
	if !byName["rocep1s0f0"].RoCEv2IPv4GID || byName["rocep1s0f0"].LinkDowned != 0 {
		t.Fatalf("rocep1s0f0 unexpected GID/link_downed: %+v", byName["rocep1s0f0"])
	}
	if byName["roceP2p1s0f0"].RoCEv2IPv4GID || byName["roceP2p1s0f0"].LinkDowned != 12 {
		t.Fatalf("roceP2p1s0f0 (link-local only + 12 flaps) unexpected: %+v", byName["roceP2p1s0f0"])
	}
	if len(netCaps.Interfaces) != 3 {
		t.Fatalf("Interfaces = %d (virtual interfaces leaked?), want 3: %+v", len(netCaps.Interfaces), netCaps.Interfaces)
	}
	// RDMA-backed 200GbE interfaces should sort ahead of the 10GbE management NIC.
	if netCaps.Interfaces[0].RDMADevice == "" || netCaps.Interfaces[0].MTU != 9000 || netCaps.Interfaces[0].SpeedMbps != 200000 {
		t.Fatalf("expected 200GbE RDMA NIC first, got %+v", netCaps.Interfaces[0])
	}
	foundV6 := false
	foundCIDR := false
	for _, iface := range netCaps.Interfaces {
		if iface.Name == "enp1s0f0np0" {
			if len(iface.IPv6Addrs) == 1 && iface.IPv6Addrs[0] == "fd00:100::11" {
				foundV6 = true
			}
			if len(iface.IPv4CIDRs) == 1 && iface.IPv4CIDRs[0] == "88.88.88.51/24" {
				foundCIDR = true
			}
		}
	}
	if !foundV6 || !foundCIDR {
		t.Fatalf("expected IPv6 and IPv4 CIDR on enp1s0f0np0: %+v", netCaps.Interfaces)
	}
	// RecommendedIfaces must keep strictly the 2 RDMA rails and exclude the 10GbE management NIC enP7s7.
	if len(netCaps.RecommendedIfaces) != 2 || netCaps.RecommendedIfaces[0] != "enP2p1s0f0np0" || netCaps.RecommendedIfaces[1] != "enp1s0f0np0" {
		t.Fatalf("unexpected recommended ifaces (must exclude non-RDMA mgmt NIC): %v", netCaps.RecommendedIfaces)
	}
}

func TestProbeLinuxOSBaselineParsing(t *testing.T) {
	root := t.TempDir()
	roots := linuxProbeRoots{
		sysRoot:  filepath.Join(root, "sys"),
		procRoot: filepath.Join(root, "proc"),
		devRoot:  filepath.Join(root, "dev"),
	}
	writeTestFile(t, filepath.Join(roots.sysRoot, "fs", "cgroup", "cgroup.controllers"), "cpu memory io\n")
	writeTestFile(t, filepath.Join(roots.sysRoot, "devices", "system", "node", "online"), "0-1\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "meminfo"), "MemTotal: 126877696 kB\nSwapTotal: 16777216 kB\nSwapFree: 14680064 kB\nHugePages_Total: 512\nHugePages_Free: 256\nHugepagesize: 2048 kB\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "sys", "kernel", "random", "boot_id"), "8f3c1e2a-4b5d-6e7f-8a9b-0c1d2e3f4a5b\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "sys", "vm", "max_map_count"), "1048576\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "arp_ignore"), "1\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "arp_announce"), "2\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "sys", "net", "ipv4", "conf", "all", "rp_filter"), "2\n")
	writeTestFile(t, filepath.Join(roots.procRoot, "driver", "nvidia", "version"), "NVRM version: NVIDIA UNIX Open Kernel Module for aarch64  580.65.06  Release Build  (dvs-builder@U22-I3-B07-02-5)\nGCC version: gcc version 13.3.0\n")

	base := probeLinuxOSBaseline(roots)
	if !base.Applicable || !base.CgroupV2 || base.NUMANodes != 2 {
		t.Fatalf("unexpected baseline: %+v", base)
	}
	if base.HugePagesTotal != 512 || base.HugePagesFree != 256 || base.HugePageSizeBytes != 2<<20 {
		t.Fatalf("unexpected hugepages: %+v", base)
	}
	if base.SwapTotalBytes != 16<<30 || base.SwapUsedBytes != 2<<30 {
		t.Fatalf("unexpected swap bytes: total=%d used=%d", base.SwapTotalBytes, base.SwapUsedBytes)
	}
	// Edge cases: RoCE v1 IPv4 GID and unspecified 0.0.0.0 must not claim RoCEv2 IPv4 readiness;
	// SwapFree > SwapTotal must not underflow SwapUsedBytes.
	v1Port := filepath.Join(root, "rocev1_port")
	writeTestFile(t, filepath.Join(v1Port, "gids", "0"), "0000:0000:0000:0000:0000:ffff:0a14:0033\n")
	writeTestFile(t, filepath.Join(v1Port, "gid_attrs", "types", "0"), "IB/RoCE v1\n")
	writeTestFile(t, filepath.Join(v1Port, "gids", "1"), "0000:0000:0000:0000:0000:ffff:0000:0000\n")
	writeTestFile(t, filepath.Join(v1Port, "gid_attrs", "types", "1"), "RoCE v2\n")
	if valid, v2ipv4 := readRDMAPortGIDs(v1Port); !valid || v2ipv4 {
		t.Fatalf("RoCE v1 / unspecified GID: valid=%v rocev2IPv4=%v, want true/false", valid, v2ipv4)
	}
	var clamped OSBaselineInfo
	parseMeminfo("SwapTotal: 1024 kB\nSwapFree: 2048 kB\n", &clamped)
	if clamped.SwapTotalBytes != 1<<20 || clamped.SwapUsedBytes != 0 {
		t.Fatalf("clamped swap = (%d, %d), want (1MiB, 0)", clamped.SwapTotalBytes, clamped.SwapUsedBytes)
	}
	if base.BootID != "8f3c1e2a-4b5d-6e7f-8a9b-0c1d2e3f4a5b" {
		t.Fatalf("BootID = %q", base.BootID)
	}
	if base.VMMaxMapCount != 1048576 {
		t.Fatalf("VMMaxMapCount = %d, want 1048576", base.VMMaxMapCount)
	}
	if base.ARPIgnore == nil || *base.ARPIgnore != 1 || base.ARPAnnounce == nil || *base.ARPAnnounce != 2 || base.RPFilter == nil || *base.RPFilter != 2 {
		t.Fatalf("network sysctls = (%v, %v, %v), want (1, 2, 2)", base.ARPIgnore, base.ARPAnnounce, base.RPFilter)
	}
	if base.NVIDIADriverVersion != "580.65.06" {
		t.Fatalf("NVIDIADriverVersion = %q, want 580.65.06", base.NVIDIADriverVersion)
	}
}

func TestParseDockerProbeResult(t *testing.T) {
	tmp := t.TempDir()
	cdiFile := filepath.Join(tmp, "nvidia.yaml")
	kfdFile := filepath.Join(tmp, "kfd")
	driDir := filepath.Join(tmp, "dri")
	writeTestFile(t, cdiFile, "cdiVersion: 0.5.0\n")
	writeTestFile(t, kfdFile, "")
	if err := os.MkdirAll(driDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Valid docker info with nvidia runtime + aarch64 normalization + storage driver + stderr warnings + secret ignored.
	raw := []byte(`{"ServerVersion":"29.6.2","Architecture":"aarch64","Driver":"overlayfs","DefaultRuntime":"runc","Runtimes":{"nvidia":{"path":"nvidia-container-runtime"},"runc":{"path":"runc"}},"HTTPProxy":"http://user:secret@proxy:8080","SecurityOptions":["name=seccomp","name=rootless"]}`)
	stderrWarn := []byte("WARNING: No swap limit support\nWARNING: bridge-nf-call-iptables is disabled\n")
	got := parseDockerProbeResult(raw, stderrWarn, nil, []string{cdiFile}, []string{kfdFile, driDir}, false)
	if !got.Ready() || !got.NVIDIAReady() || !got.NVIDIARuntime || !got.NVIDIACDI || !got.ROCMAvailable || !got.Rootless || got.Version != "29.6.2" || got.Architecture != "arm64" || got.StorageDriver != "overlayfs" {
		t.Fatalf("unexpected docker capability: %+v", got)
	}

	// Real Ubuntu 24.04 GB10 default: Docker 29 + NVIDIA Container Toolkit (--gpus all) without daemon.json nvidia runtime or CDI.
	gb10Default := []byte(`{"ServerVersion":"29.6.2","Architecture":"aarch64","Driver":"overlayfs","DefaultRuntime":"runc","Runtimes":{"runc":{"path":"runc"}}}`)
	toolkitOnly := parseDockerProbeResult(gb10Default, nil, nil, nil, nil, true)
	if !toolkitOnly.Ready() || !toolkitOnly.NVIDIAReady() || !toolkitOnly.GPUReady() || toolkitOnly.NVIDIARuntime || toolkitOnly.NVIDIACDI || !toolkitOnly.NVIDIAToolkit {
		t.Fatalf("native --gpus toolkit on Ubuntu 24.04 GB10 must report NVIDIAReady=true: %+v", toolkitOnly)
	}

	// AMD ROCm-only node: NVIDIAReady is false, GPUReady is true.
	rocmOnly := parseDockerProbeResult(gb10Default, nil, nil, nil, []string{kfdFile, driDir}, false)
	if !rocmOnly.Ready() || rocmOnly.NVIDIAReady() || !rocmOnly.GPUReady() || !rocmOnly.ROCMAvailable {
		t.Fatalf("ROCm-only node must report GPUReady=true and NVIDIAReady=false: %+v", rocmOnly)
	}

	// Docker CLI exits 0 but JSON reports ServerErrors (e.g. non-root missing docker group).
	serverErrJSON := []byte(`{"ServerVersion":"","ServerErrors":["permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock"]}`)
	srvErr := parseDockerProbeResult(serverErrJSON, nil, nil, nil, nil, false)
	if srvErr.Ready() || srvErr.Running || srvErr.SocketAccessible || srvErr.Error != "docker socket permission denied (add user to the docker group)" {
		t.Fatalf("ServerErrors with exit 0 must mark docker unavailable with docker-group hint: %+v", srvErr)
	}

	// Permission denied on stderr is sanitized without echoing raw command stderr.
	perm := parseDockerProbeResult(nil, []byte("permission denied while trying to connect to /var/run/docker.sock with token=supersecret"), errors.New("exit status 1"), nil, nil, false)
	if perm.Ready() || perm.Error != "docker socket permission denied (add user to the docker group)" {
		t.Fatalf("unexpected sanitized error: %+v", perm)
	}

	// Timeout.
	timedOut := parseDockerProbeResult(nil, nil, context.DeadlineExceeded, nil, nil, false)
	if timedOut.Error != "docker info timed out" {
		t.Fatalf("unexpected timeout error: %+v", timedOut)
	}
}

func TestNodeProbeCacheSingleflightAndCooldown(t *testing.T) {
	var calls atomic.Int32
	nowMu := sync.Mutex{}
	curTime := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

	started := make(chan struct{})
	release := make(chan struct{})
	cache := newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
		}
		return NodeCapabilities{
			Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: fmt.Sprintf("27.%d", n)},
		}
	})
	cache.now = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curTime
	}

	// 5 concurrent Get() calls must share one probe invocation.
	var wg sync.WaitGroup
	results := make([]*NodeCapabilities, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx] = cache.Get(context.Background(), context.Background())
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}
	for i, r := range results {
		if r == nil || r.Docker.Version != "27.1" {
			t.Fatalf("result[%d] = %+v", i, r)
		}
	}

	// Immediate Refresh within 2s cooldown must reuse cache.
	r := cache.Refresh(context.Background(), context.Background())
	if calls.Load() != 1 || r.Docker.Version != "27.1" {
		t.Fatalf("cooldown bypassed: calls=%d ver=%v", calls.Load(), r)
	}

	// Advance past cooldown -> Refresh re-probes.
	nowMu.Lock()
	curTime = curTime.Add(3 * time.Second)
	nowMu.Unlock()
	r = cache.Refresh(context.Background(), context.Background())
	if calls.Load() != 2 || r.Docker.Version != "27.2" {
		t.Fatalf("refresh after cooldown failed: calls=%d ver=%+v", calls.Load(), r)
	}

	// Reset clears cache and prevents an in-flight probe from repopulating it.
	cache.Reset()
	if snap := cache.Cached(); snap != nil {
		t.Fatalf("expected nil snapshot after Reset, got %+v", snap)
	}

	inFlightStarted := make(chan struct{})
	inFlightRelease := make(chan struct{})
	var updatedCalls atomic.Int32
	raceCache := newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		close(inFlightStarted)
		<-inFlightRelease
		return NodeCapabilities{Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "stale"}}
	})
	raceCache.onUpdated = func() { updatedCalls.Add(1) }
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = raceCache.Get(context.Background(), context.Background())
	}()
	<-inFlightStarted
	raceCache.Reset()
	close(inFlightRelease)
	<-done
	if snap := raceCache.Cached(); snap != nil {
		t.Fatalf("in-flight probe repopulated cache after Reset(): %+v", snap)
	}
	if updatedCalls.Load() != 0 {
		t.Fatalf("onUpdated fired %d times after Reset(), want 0", updatedCalls.Load())
	}

	// Normal async Snapshot completion fires onUpdated so public workers push fresh capabilities.
	var notifyCount atomic.Int32
	notified := make(chan struct{}, 1)
	asyncCache := newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		return NodeCapabilities{Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "27.5.1"}}
	})
	asyncCache.onUpdated = func() {
		notifyCount.Add(1)
		select {
		case notified <- struct{}{}:
		default:
		}
	}
	_ = asyncCache.SnapshotOrWarm(context.Background())
	select {
	case <-notified:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async probe onUpdated callback")
	}
	if notifyCount.Load() != 1 {
		t.Fatalf("notifyCount = %d, want 1", notifyCount.Load())
	}
}

func TestStatusVRAMUnifiedMemoryInvariants(t *testing.T) {
	const gib = uint64(1 << 30)

	cases := []struct {
		name      string
		status    Status
		wantTotal uint64
		wantFree  uint64
	}{
		{
			name: "GB10 unified memory unknown usage derives free from RAM",
			status: Status{
				RAM:  RAMStatus{Total: 121 * gib, Used: 18 * gib, Unified: true},
				GPUs: []GPUStatus{{Name: "NVIDIA GB10", Shared: true, UsageKnown: false, VRAMTotal: 121 * gib, VRAMUsed: 0}},
			},
			wantTotal: 121 * gib,
			wantFree:  103 * gib,
		},
		{
			name: "GB10 older payload with zero VRAMTotal falls back to RAM total",
			status: Status{
				RAM:  RAMStatus{Total: 121 * gib, Used: 21 * gib, Unified: true},
				GPUs: []GPUStatus{{Name: "NVIDIA GB10", Shared: true, UsageKnown: false, VRAMTotal: 0, VRAMUsed: 0}},
			},
			wantTotal: 121 * gib,
			wantFree:  100 * gib,
		},
		{
			name: "Apple Silicon with Metal cap and known usage preserves Metal cap",
			status: Status{
				RAM:  RAMStatus{Total: 16 * gib, Used: 6 * gib, Unified: true},
				GPUs: []GPUStatus{{Name: "Apple M3", Shared: true, UsageKnown: true, VRAMTotal: 12 * gib, VRAMUsed: 3 * gib}},
			},
			wantTotal: 12 * gib,
			wantFree:  9 * gib,
		},
		{
			name: "Apple Silicon with Metal cap and unknown usage never underflows VRAMTotal - VRAMFree",
			status: Status{
				RAM:  RAMStatus{Total: 16 * gib, Used: 2 * gib, Unified: true},
				GPUs: []GPUStatus{{Name: "Apple M3", Shared: true, UsageKnown: false, VRAMTotal: 12 * gib, VRAMUsed: 0}},
			},
			wantTotal: 12 * gib,
			wantFree:  12 * gib,
		},
		{
			name: "Discrete multi-GPU sums normally",
			status: Status{
				RAM: RAMStatus{Total: 64 * gib, Used: 10 * gib},
				GPUs: []GPUStatus{
					{Name: "RTX 4090", VRAMTotal: 24 * gib, VRAMUsed: 4 * gib, UsageKnown: true},
					{Name: "RTX 4090", VRAMTotal: 24 * gib, VRAMUsed: 8 * gib, UsageKnown: true},
				},
			},
			wantTotal: 48 * gib,
			wantFree:  36 * gib,
		},
		{
			name: "Minimal synthetic test without RAM preserves existing behavior",
			status: Status{
				GPUs: []GPUStatus{{Name: "Shared", Shared: true, UsageKnown: false, VRAMTotal: 16 * gib, VRAMUsed: 4 * gib}},
			},
			wantTotal: 16 * gib,
			wantFree:  12 * gib,
		},
		{
			name: "Multiple shared GPU entries count unified pool once",
			status: Status{
				RAM: RAMStatus{Total: 64 * gib, Used: 14 * gib, Unified: true},
				GPUs: []GPUStatus{
					{Name: "iGPU 0", Shared: true, UsageKnown: false, VRAMTotal: 64 * gib},
					{Name: "iGPU 1", Shared: true, UsageKnown: false, VRAMTotal: 64 * gib},
				},
			},
			wantTotal: 64 * gib,
			wantFree:  50 * gib,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTotal := tc.status.VRAMTotal()
			gotFree := tc.status.VRAMFree()
			if gotTotal != tc.wantTotal {
				t.Errorf("VRAMTotal() = %d, want %d", gotTotal, tc.wantTotal)
			}
			if gotFree != tc.wantFree {
				t.Errorf("VRAMFree() = %d, want %d", gotFree, tc.wantFree)
			}
			if gotFree > gotTotal {
				t.Fatalf("invariant violated: VRAMFree(%d) > VRAMTotal(%d)", gotFree, gotTotal)
			}
		})
	}
}

type distributedFeatureHost struct {
	*fakeHost
	enabled atomic.Bool
}

func (h *distributedFeatureHost) DistributedClusterEnabled() bool {
	return h.enabled.Load()
}

func TestManagerNodeProbeDormantZeroCostAndLicenseToggle(t *testing.T) {
	host := &distributedFeatureHost{fakeHost: &fakeHost{name: "gb10-1", limit: 0}}
	m, err := New(Options{Dir: t.TempDir(), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()

	var probeCalls atomic.Int32
	m.nodeProbe = newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		probeCalls.Add(1)
		return NodeCapabilities{
			ProbedAt: time.Now().UTC(),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "27.5.1", NVIDIARuntime: true},
			Network: NetworkCapabilities{
				RDMAVerbsAvailable: true,
				RoCEAvailable:      true,
				MaxLinkMbps:        200000,
				Interfaces:         []NetInterfaceInfo{{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000, RDMADevice: "rocep1s0f0"}},
				RDMADevices:        []RDMADeviceInfo{{Name: "rocep1s0f0", Port: 1, State: "ACTIVE", LinkLayer: "RoCEv2", RateMbps: 200000, NetDev: "enp1s0f0np0"}},
			},
			OSBaseline: OSBaselineInfo{Applicable: true, MemlockUnlimited: true},
		}
	})

	// 1. Dormant + Community: LocalStatus and View must spawn 0 probes and leave Capabilities nil.
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if m.Active() {
		t.Fatal("expected manager to stay dormant")
	}
	st := m.LocalStatus(context.Background())
	if st.Capabilities != nil || probeCalls.Load() != 0 {
		t.Fatalf("dormant Community node must not probe: caps=%+v calls=%d", st.Capabilities, probeCalls.Load())
	}
	view := m.View(context.Background())
	if view.DistributedClusterEnabled || probeCalls.Load() != 0 {
		t.Fatalf("dormant Community View unexpected: enabled=%v calls=%d", view.DistributedClusterEnabled, probeCalls.Load())
	}

	// 2. Dormant + Enterprise: View/LocalStatus STILL must not start background probes while dormant,
	//    but explicit Capabilities(ctx, false) works as an on-demand preflight check.
	host.enabled.Store(true)
	m.OnLicenseChange()
	st = m.LocalStatus(context.Background())
	if st.Capabilities != nil || probeCalls.Load() != 0 {
		t.Fatalf("dormant Enterprise LocalStatus must not probe: caps=%+v calls=%d", st.Capabilities, probeCalls.Load())
	}
	capsView := m.Capabilities(context.Background(), false)
	if probeCalls.Load() != 1 || capsView.InCluster || len(capsView.Nodes) != 1 || !capsView.Nodes[0].Probed {
		t.Fatalf("standalone Enterprise preflight failed: calls=%d view=%+v", probeCalls.Load(), capsView)
	}
	if capsView.Summary.DockerReadyNodes != 1 || capsView.Summary.NVIDIARuntimeReadyNodes != 1 || capsView.Summary.RDMAReadyNodes != 1 || capsView.Summary.RecommendedInterconnect != "roce" {
		t.Fatalf("unexpected capabilities summary: %+v", capsView.Summary)
	}
	if m.Active() {
		t.Fatal("explicit capabilities preflight must not activate cluster networking")
	}

	// 3. Removing Enterprise license clears cached probe and omits Capabilities immediately.
	host.enabled.Store(false)
	m.OnLicenseChange()
	st = m.LocalStatus(context.Background())
	if st.Capabilities != nil {
		t.Fatalf("expected nil capabilities after Enterprise license removal, got %+v", st.Capabilities)
	}
}

func TestCapabilitiesPublicWorkerBoundaryAndMixedPeers(t *testing.T) {
	host := &distributedFeatureHost{fakeHost: &fakeHost{name: "worker-gb10", limit: 0}}
	host.enabled.Store(true)
	m, err := New(Options{Dir: t.TempDir(), Host: host, Mode: "worker", GatewayURL: "https://gateway.example.test"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	m.nodeProbe = newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt: time.Now().UTC(),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
			Network:  NetworkCapabilities{Interfaces: []NetInterfaceInfo{{Name: "eth0", State: "up"}}, RDMADevices: []RDMADeviceInfo{}},
		}
	})

	gatewayUUID := "00000000-0000-0000-0000-000000000001"
	otherWorkerUUID := "00000000-0000-0000-0000-000000000002"
	if _, _, err := m.store.create("pub", "public", gatewayUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Upsert(Member{UUID: gatewayUUID, Name: "Gateway", CertFingerprint: "gw"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Upsert(Member{UUID: otherWorkerUUID, Name: "OtherWorker", CertFingerprint: "ow"}, true); err != nil {
		t.Fatal(err)
	}

	caps := m.Capabilities(context.Background(), false)
	if len(caps.Nodes) != 2 {
		t.Fatalf("public worker must only see self + connectivity_only gateway, got %d nodes: %+v", len(caps.Nodes), caps.Nodes)
	}
	if !caps.Nodes[0].Local || !caps.Nodes[0].Probed {
		t.Fatalf("expected local worker node probed, got %+v", caps.Nodes[0])
	}
	gw := caps.Nodes[1]
	if gw.UUID != gatewayUUID || gw.StatusScope != "connectivity_only" || gw.Reason != "connectivity_only" || gw.Capabilities != nil {
		t.Fatalf("gateway must stay connectivity_only without capabilities, got %+v", gw)
	}
	if caps.Summary.TotalNodes != 1 || caps.Summary.OnlineNodes != 1 || caps.Summary.DockerReadyNodes != 1 {
		t.Fatalf("connectivity_only gateway must not inflate summary denominator: %+v", caps.Summary)
	}
}

func TestCapabilitiesSummaryExcludesOfflineAndRequiresUniformInterconnect(t *testing.T) {
	host := &distributedFeatureHost{fakeHost: &fakeHost{name: "gb10-local", limit: 0}}
	host.enabled.Store(true)
	m, err := New(Options{Dir: t.TempDir(), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	m.nodeProbe = newNodeProbeCache(func(ctx context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt: time.Now().UTC(),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
			Network: NetworkCapabilities{
				RDMAVerbsAvailable: true,
				RoCEAvailable:      true,
				MaxLinkMbps:        200000,
				Interfaces:         []NetInterfaceInfo{{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000}},
				RDMADevices:        []RDMADeviceInfo{{Name: "rocep1s0f0", Port: 1, State: "ACTIVE", LinkLayer: "RoCEv2", RateMbps: 200000, GIDValid: true}},
			},
		}
	})

	if _, _, err := m.store.create("lab", "lan", ""); err != nil {
		t.Fatal(err)
	}
	ethPeer := "00000000-0000-0000-0000-000000000010"
	offlinePeer := "00000000-0000-0000-0000-000000000011"
	for _, mem := range []Member{
		{UUID: ethPeer, Name: "eth-node", CertFingerprint: "fp1"},
		{UUID: offlinePeer, Name: "offline-gb10", CertFingerprint: "fp2"},
	} {
		if _, err := m.store.Upsert(mem, true); err != nil {
			t.Fatal(err)
		}
	}

	// Online Ethernet-only peer (no RDMA).
	m.dir.MarkSuccess(ethPeer, "10.0.0.2:11438", &Status{
		UUID: ethPeer, Name: "eth-node", OS: "linux", Arch: "amd64",
		Capabilities: &NodeCapabilities{
			ProbedAt: time.Now().UTC(),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
			Network:  NetworkCapabilities{Interfaces: []NetInterfaceInfo{{Name: "eth0", State: "up", SpeedMbps: 10000}}},
		},
	})
	// Offline peer with stale RoCE/Docker capabilities.
	m.dir.MarkSuccess(offlinePeer, "10.0.0.3:11438", &Status{
		UUID: offlinePeer, Name: "offline-gb10", OS: "linux", Arch: "arm64",
		Capabilities: &NodeCapabilities{
			ProbedAt: time.Now().UTC().Add(-10 * time.Minute),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
			Network:  NetworkCapabilities{RDMAVerbsAvailable: true, RoCEAvailable: true, Interfaces: []NetInterfaceInfo{{Name: "enp1s0f0np0", State: "up"}}},
		},
	})
	for i := 0; i < downAfterFailures*2; i++ {
		m.dir.MarkFailure(offlinePeer, errors.New("connection refused"))
	}

	caps := m.Capabilities(context.Background(), false)
	if caps.Summary.TotalNodes != 3 || caps.Summary.OnlineNodes != 2 || caps.Summary.ProbedNodes != 2 {
		t.Fatalf("unexpected counts (offline peer must not inflate online/probed counts): %+v", caps.Summary)
	}
	if caps.Summary.DockerReadyNodes != 2 || caps.Summary.NVIDIARuntimeReadyNodes != 2 || caps.Summary.RDMAReadyNodes != 1 {
		t.Fatalf("ready counters must exclude offline peer: %+v", caps.Summary)
	}
	if caps.Summary.RecommendedInterconnect != "ethernet" {
		t.Fatalf("RecommendedInterconnect = %q, want ethernet for mixed RoCE + Ethernet cluster", caps.Summary.RecommendedInterconnect)
	}
	for _, n := range caps.Nodes {
		if n.UUID == offlinePeer && (n.Online || n.Reason != "offline") {
			t.Fatalf("offline peer must retain reason=offline: %+v", n)
		}
	}

	// Replace ethPeer with an online unprobed peer (e.g. Community or older node):
	// RecommendedInterconnect must NOT claim cluster-wide "roce" when not all online nodes are probed.
	m.dir.MarkSuccess(ethPeer, "10.0.0.2:11438", &Status{
		UUID: ethPeer, Name: "ce-node", OS: "linux", Arch: "amd64",
	})
	mixedUnprobed := m.Capabilities(context.Background(), false)
	if mixedUnprobed.Summary.OnlineNodes != 2 || mixedUnprobed.Summary.ProbedNodes != 1 {
		t.Fatalf("unexpected mixed unprobed counts: %+v", mixedUnprobed.Summary)
	}
	if mixedUnprobed.Summary.RecommendedInterconnect != "ethernet" {
		t.Fatalf("RecommendedInterconnect = %q, want ethernet when an online peer is unprobed", mixedUnprobed.Summary.RecommendedInterconnect)
	}
}

func TestRunDockerInfoTimeoutReportsTimedOut(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("shell timeout helper uses POSIX /bin/sh")
	}
	// Spawn a slow fake docker binary so exec.CommandContext kills it on timeout
	// and returns *exec.ExitError ("signal: killed") rather than context.DeadlineExceeded.
	fakeDocker := filepath.Join(t.TempDir(), "fake-docker")
	if err := os.WriteFile(fakeDocker, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
		t.Fatalf("write fake docker: %v", err)
	}
	got := runDockerInfo(context.Background(), fakeDocker, 50*time.Millisecond, nil, nil, false)
	if got.Ready() || got.Error != "docker info timed out" {
		t.Fatalf("runDockerInfo timeout = %+v, want error %q", got, "docker info timed out")
	}
}
