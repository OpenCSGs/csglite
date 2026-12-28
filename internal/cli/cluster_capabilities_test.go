package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/ee/cluster"
)

func TestClusterAPIErrorFormatsBooleanAndQuotaLicenseErrors(t *testing.T) {
	// Boolean EE feature (Limit == 0) must not print "up to 0 nodes (currently 0)".
	boolErr := &clusterAPIError{
		Status:          403,
		Message:         "This feature requires a CSGLite Enterprise license.",
		Code:            "feature_not_licensed",
		Feature:         "feature.lite.distributed_cluster",
		EditionRequired: "Enterprise",
	}
	gotBool := boolErr.Error()
	if strings.Contains(gotBool, "0 nodes") {
		t.Fatalf("boolean EE error leaked node cap wording: %q", gotBool)
	}
	if !strings.Contains(gotBool, "csghub-lite license install") {
		t.Fatalf("boolean EE error missing install hint: %q", gotBool)
	}

	// Quota node cap (Limit > 0) keeps its existing actionable message.
	quotaErr := &clusterAPIError{
		Status:  403,
		Message: "Cluster node limit reached.",
		Code:    "feature_not_licensed",
		Limit:   2,
		Current: 2,
	}
	gotQuota := quotaErr.Error()
	if !strings.Contains(gotQuota, "up to 2 nodes (currently 2)") {
		t.Fatalf("quota EE error changed unexpectedly: %q", gotQuota)
	}
}

func TestPrintClusterCapabilitiesFormatting(t *testing.T) {
	const gib = uint64(1 << 30)
	view := cluster.ClusterCapabilitiesView{
		InCluster: true,
		Summary: cluster.CapabilitiesSummary{
			TotalNodes:              2,
			OnlineNodes:             2,
			ProbedNodes:             1,
			DockerReadyNodes:        1,
			NVIDIARuntimeReadyNodes: 1,
			RDMAReadyNodes:          1,
			RecommendedInterconnect: "roce",
		},
		Nodes: []cluster.NodeCapabilitiesView{
			{
				UUID:       "n1",
				Name:       "gb10-1",
				Local:      true,
				Online:     true,
				OS:         "linux",
				Arch:       "arm64",
				GPUName:    "NVIDIA GB10",
				GPUCount:   1,
				VRAMTotal:  121 * gib,
				VRAMFree:   103 * gib,
				UnifiedMem: true,
				Probed:     true,
				Capabilities: &cluster.NodeCapabilities{
					Docker: cluster.DockerCapability{
						Installed:        true,
						Running:          true,
						SocketAccessible: true,
						Version:          "27.5.1",
						NVIDIARuntime:    true,
					},
					Network: cluster.NetworkCapabilities{
						RDMAVerbsAvailable: true,
						RoCEAvailable:      true,
						MaxLinkMbps:        200000,
						RDMADevices: []cluster.RDMADeviceInfo{
							{Name: "rocep1s0f0", Port: 1, State: "ACTIVE", GIDValid: true, RoCEv2IPv4GID: true},
							{Name: "roceP2p1s0f0", Port: 1, State: "ACTIVE", GIDValid: true, LinkDowned: 7},
							{Name: "mlx5_down", Port: 1, State: "DOWN", GIDValid: false},
						},
					},
					OSBaseline: cluster.OSBaselineInfo{
						Applicable:          true,
						MemlockUnlimited:    true,
						ShmTotalBytes:       64 * gib,
						SwapTotalBytes:      16 * gib,
						SwapUsedBytes:       2 * gib,
						GPUUnifiedMemory:    true,
						NVIDIADriverVersion: "580.65.06",
						BootID:              "8f3c1e2a-4b5d-6e7f-8a9b-0c1d2e3f4a5b",
					},
				},
			},
			{
				UUID:   "n2",
				Name:   "ce-peer",
				Online: true,
				Reason: "not_reported",
			},
		},
	}

	var buf bytes.Buffer
	printClusterCapabilities(&buf, view)
	out := buf.String()
	for _, want := range []string{
		"gb10-1 (this node)",
		"linux/arm64",
		"NVIDIA GB10 (103.0/121.0 GiB UMA)",
		"27.5.1 + nvidia",
		"200GbE RoCEv2 (2 dev, link_downed=7)",
		"memlock=unlimited, shm=64.0GiB, swap=2.0GiB, UMA, drv=580.65.06, boot=8f3c1e2a",
		"ce-peer",
		"not_reported",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestFprintClusterViewAndWideIncludesNVIDIAAndROCm(t *testing.T) {
	const gib = uint64(1 << 30)
	members := []cluster.NodeView{
		{
			UUID:   "u1",
			Name:   "nv-node",
			Local:  true,
			Health: cluster.HealthHealthy,
			Online: true,
			Addr:   "10.0.0.1:11438",
			Status: &cluster.Status{
				State:    cluster.NodeStateActive,
				Licensed: true,
				OS:       "linux",
				Arch:     "arm64",
				Version:  "1.1.0",
				GPUs:     []cluster.GPUStatus{{Name: "NVIDIA GB10", VRAMTotal: 121 * gib, Shared: true}},
				RAM:      cluster.RAMStatus{Total: 121 * gib, Used: 20 * gib, Unified: true},
				Capabilities: &cluster.NodeCapabilities{
					Docker:  cluster.DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "29.6.2", NVIDIAToolkit: true},
					Network: cluster.NetworkCapabilities{RDMAVerbsAvailable: true, RoCEAvailable: true, MaxLinkMbps: 200000, RDMADevices: []cluster.RDMADeviceInfo{{Name: "mlx5_0", State: "ACTIVE", GIDValid: true}}},
				},
			},
		},
		{
			UUID:   "u2",
			Name:   "amd-node",
			Health: cluster.HealthHealthy,
			Online: true,
			Addr:   "10.0.0.2:11438",
			Status: &cluster.Status{
				State:    cluster.NodeStateActive,
				Licensed: true,
				OS:       "linux",
				Arch:     "amd64",
				Version:  "1.1.0",
				GPUs:     []cluster.GPUStatus{{Name: "AMD Instinct MI300X", VRAMTotal: 192 * gib, VRAMUsed: 12 * gib, UsageKnown: true}},
				Capabilities: &cluster.NodeCapabilities{
					Docker:  cluster.DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "27.5.1", ROCMAvailable: true},
					Network: cluster.NetworkCapabilities{MaxLinkMbps: 100000, Interfaces: []cluster.NetInterfaceInfo{{Name: "eth0", State: "up", SpeedMbps: 100000}}},
				},
			},
		},
		{
			UUID:   "u3",
			Name:   "offline-node",
			Health: cluster.HealthDown,
			Online: false,
			Addr:   "10.0.0.3:11438",
			Status: &cluster.Status{
				State:    cluster.NodeStateActive,
				Licensed: true,
				Capabilities: &cluster.NodeCapabilities{
					Docker:  cluster.DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
					Network: cluster.NetworkCapabilities{RDMAVerbsAvailable: true, RoCEAvailable: true},
				},
			},
		},
	}

	view := cluster.ClusterView{
		Node:                      cluster.SelfView{UUID: "u1", Name: "nv-node", Version: "1.1.0", ClusterPort: 11438, APIPort: 11435},
		Cluster:                   &cluster.ClusterInfo{UUID: "c1", Name: "gpu-cluster"},
		Licensed:                  true,
		DistributedClusterEnabled: true,
		Settings:                  cluster.Settings{RoutingMode: "balanced", PreferLocal: true, State: cluster.NodeStateActive},
		Members:                   members,
		Active:                    true,
	}

	var statusBuf bytes.Buffer
	fprintClusterView(&statusBuf, view)
	statusOut := statusBuf.String()
	// Both NVIDIA toolkit and AMD ROCm online nodes count toward Docker+GPU ready; offline node is excluded.
	if !strings.Contains(statusOut, "Dist:     2/2 Docker+GPU ready, 1 RDMA ready") {
		t.Fatalf("cluster status Dist summary mismatch:\n%s", statusOut)
	}

	var wideBuf bytes.Buffer
	fprintClusterMembersWide(&wideBuf, members)
	wideOut := wideBuf.String()
	for _, want := range []string{
		"ARCH",
		"DOCKER",
		"RDMA",
		"linux/arm64",
		"29.6.2 + nvidia-toolkit",
		"200GbE RoCEv2 (1 dev)",
		"linux/amd64",
		"27.5.1 + rocm",
		"100GbE",
	} {
		if !strings.Contains(wideOut, want) {
			t.Errorf("wide output missing %q:\n%s", want, wideOut)
		}
	}
}
