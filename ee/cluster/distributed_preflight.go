// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultServePortBase = 18000
	defaultDistPortBase  = 29500
)

// railSelection holds the controller-selected high-speed interconnect topology
// derived from #6 NodeCapabilities across all N nodes.
type railSelection struct {
	InterconnectKind   string
	SelectedRailSubnet string
	HeadInterconnectIP string
	PerNodeIP          map[string]string
	PerNodePrimary     map[string]string
	PerNodeIfaces      map[string][]string
	PerNodeHCAs        map[string][]string
	Checks             []DistributedPreflightCheck
	OK                 bool
}

// PreflightDistributedDeployment runs concurrent live preflight checks across
// all selected nodes, computes per-rail interconnect selection and MTU parity,
// probes direct TCP reachability from Workers to Head, and returns a detailed
// structured report.
func (m *Manager) PreflightDistributedDeployment(ctx context.Context, spec DistributedDeploymentSpec) (DistributedPreflightResponse, error) {
	return m.preflightDistributedDeployment(ctx, spec, "")
}

func (m *Manager) preflightDistributedDeployment(ctx context.Context, spec DistributedDeploymentSpec, excludeDeploymentID string) (DistributedPreflightResponse, error) {
	NormalizeDistributedSpec(&spec)
	if m.mode() == "worker" {
		return DistributedPreflightResponse{}, errWorkerReadOnly
	}
	if !m.store.InCluster() {
		return DistributedPreflightResponse{}, ErrNotClustered
	}
	if err := ValidateDistributedSpec(spec); err != nil {
		return DistributedPreflightResponse{}, err
	}
	if limit := m.NodeLimit(); limit > 0 {
		if len(spec.Nodes) > limit {
			return DistributedPreflightResponse{}, &LimitError{Limit: limit, Current: len(spec.Nodes)}
		}
		if !m.withinNodeLimit(len(m.store.Members()) + 1) {
			return DistributedPreflightResponse{}, &LimitError{Limit: limit, Current: len(m.store.Members()) + 1}
		}
	}

	preStart := time.Now()
	preCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp := DistributedPreflightResponse{
		OK:    true,
		Nodes: make([]DistributedPreflightNodeResult, len(spec.Nodes)),
	}
	addGroupCheck := func(name, status, msg string) {
		resp.Checks = append(resp.Checks, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
		if status == "fail" {
			resp.OK = false
		}
	}

	// Collect candidate statuses & verify membership/authorization/license.
	nodeStatuses := make(map[string]*Status, len(spec.Nodes))
	allOnline := true
	for i, nr := range spec.Nodes {
		role := "worker"
		if i == 0 {
			role = "head"
		}
		res := DistributedPreflightNodeResult{
			NodeUUID: nr.NodeUUID,
			Rank:     i,
			Role:     role,
			OK:       true,
		}
		addNodeCheck := func(name, status, msg string) {
			res.Checks = append(res.Checks, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
			if status == "fail" {
				res.OK = false
				resp.OK = false
			}
		}

		isLocal := nr.NodeUUID == m.identity.UUID
		if !isLocal {
			if _, ok := m.store.Member(nr.NodeUUID); !ok {
				addNodeCheck("membership", "fail", "node is not a cluster member")
				resp.Nodes[i] = res
				allOnline = false
				continue
			}
		}
		st := m.candidateStatus(nr.NodeUUID)
		if st == nil {
			addNodeCheck("online", "fail", "node is offline or has not reported status")
			resp.Nodes[i] = res
			allOnline = false
			continue
		}
		res.NodeName = st.Name
		res.Arch = st.Arch
		res.FreeDisk = st.Disk.Free
		nodeStatuses[nr.NodeUUID] = st

		if st.State != NodeStateActive || !st.AcceptWork {
			addNodeCheck("node_state", "fail", fmt.Sprintf("node state is %q (must be active and accepting work)", st.State))
		} else {
			addNodeCheck("node_state", "pass", "node is online and active")
		}
		if !isLocal && st.ManagedBy != m.identity.UUID {
			// Cached status heartbeat may lag briefly right after PUT /api/cluster/settings;
			// still let the live node preflight RPC authoritatively verify controller authorization.
			addNodeCheck("authorization", "warn", "cached status has not yet reflected controller authorization; verifying live")
		} else {
			addNodeCheck("authorization", "pass", "controller authorization verified")
		}
		if !st.DistributedDeploymentCapable {
			addNodeCheck("capability", "fail", "node does not report Enterprise distributed cluster capability (upgrade node or activate Enterprise license)")
		} else {
			addNodeCheck("capability", "pass", "distributed container capability active")
		}
		resp.Nodes[i] = res
	}

	// Negotiate ports before invoking per-node preflight checks.
	servePort := spec.ServePort
	if servePort == 0 {
		servePort = m.chooseUnusedPort(defaultServePortBase, 1, excludeDeploymentID)
	}
	distPort := 0
	if len(spec.Nodes) > 1 {
		distPort = spec.DistPort
		if distPort == 0 {
			span := 1
			if spec.Engine == "vllm" && spec.EffectiveVLLMMode() == "ray" {
				span = 100
			}
			distPort = m.chooseUnusedPort(defaultDistPortBase, span, excludeDeploymentID)
		}
	}
	resp.ServePort = servePort
	resp.DistPort = distPort

	// Run concurrent node-level preflight RPCs. Snapshot eligible targets
	// before spawning goroutines so the loop never races with writes to
	// resp.Nodes or nodeStatuses.
	type preflightTarget struct {
		idx  int
		role DistributedNodeRole
	}
	targets := make([]preflightTarget, 0, len(spec.Nodes))
	for i, nr := range spec.Nodes {
		if nodeStatuses[nr.NodeUUID] == nil || !resp.Nodes[i].OK {
			continue
		}
		targets = append(targets, preflightTarget{idx: i, role: nr})
	}
	checkRay := spec.Engine == "vllm" && len(spec.Nodes) > 1 && spec.EffectiveVLLMMode() == "ray"
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, tgt := range targets {
		wg.Add(1)
		go func(idx int, role DistributedNodeRole) {
			defer wg.Done()
			nodeRole := "worker"
			if idx == 0 {
				nodeRole = "head"
			}
			req := DistributedNodePreflightRequest{
				Rank:      idx,
				Role:      nodeRole,
				Spec:      spec,
				ServePort: servePort,
				DistPort:  distPort,
				CheckRay:  checkRay,
			}
			nodeRes, err := m.callNodePreflight(preCtx, role.NodeUUID, req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				resp.Nodes[idx].Checks = append(resp.Nodes[idx].Checks, DistributedPreflightCheck{
					Name:    "node_preflight",
					Status:  "fail",
					Message: err.Error(),
				})
				resp.Nodes[idx].OK = false
				resp.OK = false
				return
			}
			// Merge node checks into resp.Nodes[idx].
			resp.Nodes[idx].Arch = nodeRes.Arch
			resp.Nodes[idx].GPUCount = nodeRes.GPUCount
			resp.Nodes[idx].FreeMemory = nodeRes.FreeMemory
			resp.Nodes[idx].FreeDisk = nodeRes.FreeDisk
			resp.Nodes[idx].ImagePresent = nodeRes.ImagePresent
			resp.Nodes[idx].ImageArch = nodeRes.ImageArch
			resp.Nodes[idx].HasRay = nodeRes.HasRay
			resp.Nodes[idx].DirFingerprint = nodeRes.DirFingerprint
			resp.Nodes[idx].DirFileCount = nodeRes.DirFileCount
			resp.Nodes[idx].ResolvedPath = nodeRes.ResolvedPath
			resp.Nodes[idx].Capabilities = nodeRes.Capabilities
			resp.Nodes[idx].Checks = append(resp.Nodes[idx].Checks, nodeRes.Checks...)
			if !nodeRes.OK {
				resp.Nodes[idx].OK = false
				resp.OK = false
			}
		}(tgt.idx, tgt.role)
	}
	wg.Wait()
	for i, nr := range spec.Nodes {
		if resp.Nodes[i].Capabilities != nil && nodeStatuses[nr.NodeUUID] != nil {
			stCopy := *nodeStatuses[nr.NodeUUID]
			stCopy.Capabilities = cloneCapabilities(resp.Nodes[i].Capabilities)
			nodeStatuses[nr.NodeUUID] = &stCopy
		}
		// Fallback VRAM headroom check for older workers that did not emit
		// vram_headroom directly during RunLocalDistributedPreflight.
		if !hasPreflightCheck(resp.Nodes[i].Checks, "vram_headroom") && nodeStatuses[nr.NodeUUID] != nil {
			checkNodeVRAMHeadroom(nodeStatuses[nr.NodeUUID], spec, func(name, status, msg string) {
				resp.Nodes[i].Checks = append(resp.Nodes[i].Checks, DistributedPreflightCheck{
					Name:    name,
					Status:  status,
					Message: msg,
				})
				if status == "fail" {
					resp.Nodes[i].OK = false
					resp.OK = false
				}
			})
		}
	}

	// Cross-node architecture consistency & TP*PP GPU math.
	var refArch string
	totalGPUs := 0
	gpuCounts := make([]int, 0, len(spec.Nodes))
	for _, nr := range resp.Nodes {
		if nr.Arch != "" {
			if refArch == "" {
				refArch = nr.Arch
			} else if nr.Arch != refArch {
				addGroupCheck("arch_parity", "fail", fmt.Sprintf("CPU architecture mismatch across nodes (%s vs %s on %s)", refArch, nr.Arch, nr.NodeName))
			}
		}
		totalGPUs += nr.GPUCount
		gpuCounts = append(gpuCounts, nr.GPUCount)
	}
	if refArch != "" && resp.OK {
		addGroupCheck("arch_parity", "pass", fmt.Sprintf("all %d node(s) match architecture %s", len(spec.Nodes), refArch))
	}

	worldSize := spec.TensorParallelSize * spec.PipelineParallelSize
	if totalGPUs > 0 {
		if worldSize > totalGPUs {
			addGroupCheck("parallelism", "fail", fmt.Sprintf("TP(%d) x PP(%d) = %d exceeds total available GPUs (%d) across selected nodes", spec.TensorParallelSize, spec.PipelineParallelSize, worldSize, totalGPUs))
		} else if len(spec.Nodes) > 1 && worldSize != totalGPUs {
			addGroupCheck("parallelism", "warn", fmt.Sprintf("TP(%d) x PP(%d) = %d does not equal total GPUs (%d); ensure engine topology matches per-node GPU layout", spec.TensorParallelSize, spec.PipelineParallelSize, worldSize, totalGPUs))
		} else {
			addGroupCheck("parallelism", "pass", fmt.Sprintf("TP=%d x PP=%d matches %d GPU(s) across %d node(s)", spec.TensorParallelSize, spec.PipelineParallelSize, totalGPUs, len(spec.Nodes)))
		}
		if len(spec.Nodes) > 1 && len(gpuCounts) > 1 {
			first := gpuCounts[0]
			for idx := 1; idx < len(gpuCounts); idx++ {
				if gpuCounts[idx] != first {
					addGroupCheck("gpu_symmetry", "warn", fmt.Sprintf("asymmetric GPU counts across nodes (%v); multi-node TP works best with identical GPU counts per node", gpuCounts))
					break
				}
			}
		}
	}

	// Single-node vs multi-node memory/task anti-oversubscription check.
	m.checkMemoryAndCoexistence(spec, excludeDeploymentID, resp.Nodes, addGroupCheck)

	// local_path directory fingerprint parity across all nodes.
	if spec.Model.SourceType == "local_path" && len(spec.Nodes) > 1 {
		var refFP string
		var refNode string
		allFP := true
		for _, nr := range resp.Nodes {
			if nr.DirFingerprint == "" {
				allFP = false
				continue
			}
			if refFP == "" {
				refFP = nr.DirFingerprint
				refNode = nr.NodeName
			} else if nr.DirFingerprint != refFP {
				addGroupCheck("local_path_parity", "fail", fmt.Sprintf("local model directory contents differ between %s (%s) and %s (%s, %d files)", refNode, refFP, nr.NodeName, nr.DirFingerprint, nr.DirFileCount))
				allFP = false
			}
		}
		if allFP && refFP != "" {
			addGroupCheck("local_path_parity", "pass", fmt.Sprintf("local model directory fingerprint (%s) matches across all %d nodes", refFP, len(spec.Nodes)))
		}
	}

	// Peer image source validation: ensure at least one node holds the image if source_type == "peer".
	if spec.Image.SourceType == "peer" {
		if spec.Image.SourceNodeUUID != "" {
			if m.candidateStatus(spec.Image.SourceNodeUUID) == nil {
				addGroupCheck("image_peer_source", "fail", fmt.Sprintf("specified image source node %s is offline", shortUUID(spec.Image.SourceNodeUUID)))
			} else {
				addGroupCheck("image_peer_source", "pass", fmt.Sprintf("image peer source node %s is online", shortUUID(spec.Image.SourceNodeUUID)))
			}
		} else {
			holders := 0
			for _, nr := range resp.Nodes {
				if nr.ImagePresent {
					holders++
				}
			}
			if holders == 0 {
				addGroupCheck("image_peer_source", "fail", "image.source_type is peer, but no selected node holds the image and no source_node_uuid was specified")
			} else {
				addGroupCheck("image_peer_source", "pass", fmt.Sprintf("%d node(s) already hold image %s for peer distribution", holders, spec.Image.Ref))
			}
		}
	}

	// Peer model source validation: verify SourceNodeUUID is online or at least one cluster node holds the model.
	if spec.Model.SourceType == "peer" {
		if spec.Model.SourceNodeUUID != "" {
			if m.candidateStatus(spec.Model.SourceNodeUUID) == nil {
				addGroupCheck("model_peer_source", "fail", fmt.Sprintf("specified model source node %s is offline", shortUUID(spec.Model.SourceNodeUUID)))
			} else {
				addGroupCheck("model_peer_source", "pass", fmt.Sprintf("model peer source node %s is online", shortUUID(spec.Model.SourceNodeUUID)))
			}
		} else {
			holders := m.findModelPeerHolders(spec.Model)
			if len(holders) == 0 {
				addGroupCheck("model_peer_source", "fail", fmt.Sprintf("model.source_type is peer, but no online cluster node reports holding model %s and no source_node_uuid was specified", spec.Model.Repository))
			} else {
				addGroupCheck("model_peer_source", "pass", fmt.Sprintf("%d cluster node(s) hold model %s for peer distribution", len(holders), spec.Model.Repository))
			}
		}
	}

	// Multi-node interconnect rail selection, per-rail MTU parity, and direct TCP probe.
	if len(spec.Nodes) > 1 && allOnline {
		rail := selectInterconnectRails(spec, nodeStatuses)
		resp.InterconnectKind = rail.InterconnectKind
		resp.SelectedRailSubnet = rail.SelectedRailSubnet
		resp.HeadInterconnectIP = rail.HeadInterconnectIP
		for _, c := range rail.Checks {
			addGroupCheck(c.Name, c.Status, c.Message)
		}
		if rail.OK && rail.HeadInterconnectIP != "" {
			m.runInterconnectTCPProbe(preCtx, spec, rail.HeadInterconnectIP, &resp, addGroupCheck)
		}
	}

	if resp.OK {
		m.logf("cluster: distributed preflight PASS name=%q engine=%s nodes=%d interconnect=%s subnet=%s head_ip=%s serve_port=%d dist_port=%d elapsed=%s",
			spec.Name, spec.Engine, len(spec.Nodes), firstNonEmptyStr(resp.InterconnectKind, "single"), firstNonEmptyStr(resp.SelectedRailSubnet, "-"), firstNonEmptyStr(resp.HeadInterconnectIP, "-"), resp.ServePort, resp.DistPort, time.Since(preStart).Round(time.Millisecond))
	} else {
		m.logf("cluster: distributed preflight FAIL name=%q engine=%s nodes=%d interconnect=%s elapsed=%s reasons=%q",
			spec.Name, spec.Engine, len(spec.Nodes), firstNonEmptyStr(resp.InterconnectKind, "-"), time.Since(preStart).Round(time.Millisecond), summarizePreflightFailures(resp))
	}
	return resp, nil
}

func firstNonEmptyStr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func hasPreflightCheck(checks []DistributedPreflightCheck, name string) bool {
	for _, c := range checks {
		if c.Name == name {
			return true
		}
	}
	return false
}

func effectiveGPUMemoryUtilization(spec DistributedDeploymentSpec) float64 {
	if spec.GPUMemoryUtilization > 0 {
		return spec.GPUMemoryUtilization
	}
	if strings.EqualFold(strings.TrimSpace(spec.Engine), "sglang") {
		return 0.85
	}
	return 0.90
}

// nodeVRAMHeadroom returns the bottleneck GPU/UMA free memory ratio on st.
// Shared/UMA GPUs (such as NVIDIA GB10) evaluate the unified memory pool once;
// discrete GPUs are evaluated individually only when UsageKnown is true so
// multi-GPU nodes catch a single saturated card and unknown drivers are never
// misclassified as 100% free.
func nodeVRAMHeadroom(st *Status) (freeBytes, totalBytes uint64, minFreeRatio float64, label string, ok bool) {
	if st == nil || len(st.GPUs) == 0 {
		return 0, 0, 0, "", false
	}
	sharedChecked := false
	for _, g := range st.GPUs {
		if g.Shared {
			if sharedChecked {
				continue
			}
			sharedChecked = true
			gt := g.VRAMTotal
			if gt == 0 && st.RAM.Total > 0 {
				gt = st.RAM.Total
			}
			if gt == 0 {
				continue
			}
			var free uint64
			if !g.UsageKnown {
				if st.RAM.Total == 0 {
					continue
				}
				if st.RAM.Total > st.RAM.Used {
					free = st.RAM.Total - st.RAM.Used
				}
				if free > gt {
					free = gt
				}
			} else if gt > g.VRAMUsed {
				free = gt - g.VRAMUsed
			}
			ratio := float64(free) / float64(gt)
			if !ok || ratio < minFreeRatio {
				freeBytes, totalBytes, minFreeRatio, label, ok = free, gt, ratio, "unified GPU memory", true
			}
			continue
		}
		if !g.UsageKnown || g.VRAMTotal == 0 {
			continue
		}
		var free uint64
		if g.VRAMTotal > g.VRAMUsed {
			free = g.VRAMTotal - g.VRAMUsed
		}
		ratio := float64(free) / float64(g.VRAMTotal)
		if !ok || ratio < minFreeRatio {
			freeBytes, totalBytes, minFreeRatio, label, ok = free, g.VRAMTotal, ratio, fmt.Sprintf("GPU %d", g.Index), true
		}
	}
	return freeBytes, totalBytes, minFreeRatio, label, ok
}

func formatGPUUtil(u float64) string {
	if math.Abs(u*100-math.Round(u*100)) > 1e-9 {
		return strconv.FormatFloat(u, 'f', -1, 64)
	}
	return fmt.Sprintf("%.2f", u)
}

func checkNodeVRAMHeadroom(st *Status, spec DistributedDeploymentSpec, add func(name, status, msg string)) {
	freeBytes, totalBytes, freeRatio, label, ok := nodeVRAMHeadroom(st)
	if !ok || totalBytes == 0 {
		return
	}
	reqUtil := effectiveGPUMemoryUtilization(spec)
	reqStr := formatGPUUtil(reqUtil)
	reqDesc := fmt.Sprintf("requested gpu_memory_utilization=%s", reqStr)
	actionVerb := "lower it to"
	if spec.GPUMemoryUtilization <= 0 {
		reqDesc = fmt.Sprintf("engine default gpu_memory_utilization=%s", reqStr)
		actionVerb = "set gpu_memory_utilization"
	}
	freeGiB := float64(freeBytes) / (1 << 30)
	totalGiB := float64(totalBytes) / (1 << 30)
	if reqUtil > freeRatio {
		suggested := math.Floor((freeRatio-0.05+1e-9)*20) / 20
		if suggested >= 0.05 {
			add("vram_headroom", "fail", fmt.Sprintf("%s free memory %.1f/%.1f GiB (%.1f%%) is below %s; %s <= %.2f or free GPU memory", label, freeGiB, totalGiB, freeRatio*100, reqDesc, actionVerb, suggested))
		} else {
			add("vram_headroom", "fail", fmt.Sprintf("%s free memory %.1f/%.1f GiB (%.1f%%) is below %s; free GPU memory before launching", label, freeGiB, totalGiB, freeRatio*100, reqDesc))
		}
		return
	}
	if reqUtil > freeRatio-0.05+1e-9 {
		add("vram_headroom", "warn", fmt.Sprintf("%s free memory %.1f/%.1f GiB (%.1f%%) leaves tight headroom above %s", label, freeGiB, totalGiB, freeRatio*100, reqDesc))
		return
	}
	add("vram_headroom", "pass", fmt.Sprintf("%s free memory %.1f/%.1f GiB (%.1f%%) satisfies %s", label, freeGiB, totalGiB, freeRatio*100, reqDesc))
}

func (m *Manager) checkMemoryAndCoexistence(spec DistributedDeploymentSpec, excludeDeploymentID string, nodes []DistributedPreflightNodeResult, addCheck func(name, status, msg string)) {
	if m.deployments == nil {
		return
	}
	owned := m.deployments.listDistributed(true)
	if len(spec.Nodes) == 1 {
		targetUUID := spec.Nodes[0].NodeUUID
		reqUtil := effectiveGPUMemoryUtilization(spec)
		usedUtil := 0.0
		activeCount := 0
		for _, existing := range owned {
			if existing.ID == excludeDeploymentID || existing.Desired != "running" || existing.Status.Phase == "stopped" || existing.Status.Phase == "deleted" || existing.Status.Phase == "failed" {
				continue
			}
			for _, en := range existing.Spec.Nodes {
				if en.NodeUUID == targetUUID {
					activeCount++
					usedUtil += effectiveGPUMemoryUtilization(existing.Spec)
				}
			}
		}
		if activeCount > 0 && usedUtil+reqUtil > 0.95 {
			addCheck("memory_budget", "fail", fmt.Sprintf("node already has %d active container deployment(s) reserving %.0f%% GPU memory; adding %.0f%% would exceed 95%% (lower gpu_memory_utilization or stop an existing deployment)", activeCount, usedUtil*100, reqUtil*100))
		} else if activeCount > 0 {
			addCheck("memory_budget", "pass", fmt.Sprintf("single-node coexistence OK: total reserved GPU memory %.0f%% <= 95%% across %d containers", (usedUtil+reqUtil)*100, activeCount+1))
		}
		return
	}

	// Multi-node N > 1: disallow conflicting active multi-node exclusive jobs on overlapping nodes.
	selected := make(map[string]bool, len(spec.Nodes))
	for _, n := range spec.Nodes {
		selected[n.NodeUUID] = true
	}
	for _, existing := range owned {
		if existing.ID == excludeDeploymentID || existing.Desired != "running" || existing.Status.Phase == "stopped" || existing.Status.Phase == "deleted" || existing.Status.Phase == "failed" {
			continue
		}
		if len(existing.Spec.Nodes) <= 1 {
			continue
		}
		for _, en := range existing.Spec.Nodes {
			if selected[en.NodeUUID] {
				addCheck("node_exclusivity", "fail", fmt.Sprintf("node %s is already participating in active multi-node deployment %q", shortUUID(en.NodeUUID), existing.Name))
				return
			}
		}
	}
	addCheck("node_exclusivity", "pass", "no conflicting multi-node deployments on selected nodes")
}

// selectInterconnectRails intersects active IPv4 subnets across all N nodes
// (honoring per-node explicit InterconnectIP overrides), ranks tiers
// (infiniband > roce > ethernet), verifies per-rail MTU parity, excludes
// mismatched secondary rails with a warning, and fails if all common high-speed
// rails have mismatched MTUs.
func selectInterconnectRails(spec DistributedDeploymentSpec, statuses map[string]*Status) railSelection {
	res := railSelection{
		PerNodeIP:      map[string]string{},
		PerNodePrimary: map[string]string{},
		PerNodeIfaces:  map[string][]string{},
		PerNodeHCAs:    map[string][]string{},
		OK:             true,
	}
	addCheck := func(name, status, msg string) {
		res.Checks = append(res.Checks, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
		if status == "fail" {
			res.OK = false
		}
	}

	type nodeRailCandidate struct {
		nodeUUID      string
		nodeName      string
		ifaceName     string
		ip            string
		subnet        string
		mtu           int
		speedMbps     int
		tier          string // "infiniband" | "roce" | "ethernet"
		rdmaDevice    string
		roceIPv4Ready bool
	}

	// Check if every node supplied an explicit InterconnectIP override.
	allExplicit := true
	for _, nr := range spec.Nodes {
		if strings.TrimSpace(nr.InterconnectIP) == "" {
			allExplicit = false
			break
		}
	}

	bySubnet := map[string]map[string]nodeRailCandidate{} // subnet -> nodeUUID -> candidate
	for _, nr := range spec.Nodes {
		st := statuses[nr.NodeUUID]
		if st == nil || st.Capabilities == nil {
			addCheck("interconnect", "fail", fmt.Sprintf("node %s has no network capability snapshot", shortUUID(nr.NodeUUID)))
			return res
		}
		activeRDMA := map[string]RDMADeviceInfo{}
		for _, dev := range st.Capabilities.Network.RDMADevices {
			if strings.EqualFold(dev.State, "ACTIVE") && dev.GIDValid {
				if dev.NetDev != "" {
					activeRDMA[dev.NetDev] = dev
				}
				if dev.Name != "" {
					activeRDMA[dev.Name] = dev
				}
			}
		}

		for _, iface := range st.Capabilities.Network.Interfaces {
			if !strings.EqualFold(iface.State, "up") {
				continue
			}
			for _, hs := range interfaceHostSubnets(iface) {
				if nr.InterconnectIP != "" && hs.ip != nr.InterconnectIP {
					continue
				}
				tier := "ethernet"
				rdmaName := ""
				roceIPv4 := true
				if st.Capabilities.Network.RDMAVerbsAvailable {
					dev, ok := activeRDMA[iface.Name]
					if !ok && iface.RDMADevice != "" {
						dev, ok = activeRDMA[iface.RDMADevice]
					}
					if ok {
						rdmaName = dev.Name
						if strings.EqualFold(dev.LinkLayer, "InfiniBand") || strings.EqualFold(iface.LinkLayer, "infiniband") {
							tier = "infiniband"
						} else {
							tier = "roce"
							roceIPv4 = dev.RoCEv2IPv4GID
						}
					}
				}
				cand := nodeRailCandidate{
					nodeUUID:      nr.NodeUUID,
					nodeName:      st.Name,
					ifaceName:     iface.Name,
					ip:            hs.ip,
					subnet:        hs.subnet,
					mtu:           iface.MTU,
					speedMbps:     iface.SpeedMbps,
					tier:          tier,
					rdmaDevice:    rdmaName,
					roceIPv4Ready: roceIPv4,
				}
				if bySubnet[hs.subnet] == nil {
					bySubnet[hs.subnet] = map[string]nodeRailCandidate{}
				}
				// Prefer higher tier / higher speed / higher MTU if multiple ifaces share one subnet.
				prev, exists := bySubnet[hs.subnet][nr.NodeUUID]
				if !exists || tierRank(cand.tier) > tierRank(prev.tier) || (tierRank(cand.tier) == tierRank(prev.tier) && cand.mtu > prev.mtu) {
					bySubnet[hs.subnet][nr.NodeUUID] = cand
				}
			}
		}
	}

	type commonRail struct {
		subnet     string
		tier       string
		minSpeed   int
		mtuUniform bool
		mtu        int
		mtuDetail  string
		roceIPv4OK bool
		members    map[string]nodeRailCandidate
	}

	var common []commonRail
	for subnet, members := range bySubnet {
		if len(members) != len(spec.Nodes) {
			continue
		}
		tier := "infiniband"
		minSpeed := 0
		firstMTU := -1
		mtuUniform := true
		roceIPv4OK := true
		var mtuParts []string
		for _, nr := range spec.Nodes {
			c := members[nr.NodeUUID]
			if tierRank(c.tier) < tierRank(tier) {
				tier = c.tier
			}
			if minSpeed == 0 || (c.speedMbps > 0 && c.speedMbps < minSpeed) {
				minSpeed = c.speedMbps
			}
			if firstMTU < 0 {
				firstMTU = c.mtu
			} else if c.mtu != firstMTU {
				mtuUniform = false
			}
			if c.tier == "roce" && !c.roceIPv4Ready {
				roceIPv4OK = false
			}
			mtuParts = append(mtuParts, fmt.Sprintf("%s(%s:MTU=%d)", c.nodeName, c.ifaceName, c.mtu))
		}
		common = append(common, commonRail{
			subnet:     subnet,
			tier:       tier,
			minSpeed:   minSpeed,
			mtuUniform: mtuUniform,
			mtu:        firstMTU,
			mtuDetail:  strings.Join(mtuParts, ", "),
			roceIPv4OK: roceIPv4OK,
			members:    members,
		})
	}

	if len(common) == 0 {
		if allExplicit {
			// User explicitly specified routable IPs across L3 subnets.
			res.InterconnectKind = "ethernet"
			for i, nr := range spec.Nodes {
				res.PerNodeIP[nr.NodeUUID] = nr.InterconnectIP
				if i == 0 {
					res.HeadInterconnectIP = nr.InterconnectIP
				}
				if len(nr.InterconnectIfaces) > 0 {
					res.PerNodePrimary[nr.NodeUUID] = nr.InterconnectIfaces[0]
					res.PerNodeIfaces[nr.NodeUUID] = append([]string(nil), nr.InterconnectIfaces...)
				}
			}
			addCheck("interconnect", "warn", "no common L2 subnet detected; using explicitly provided interconnect IPs")
			return res
		}
		addCheck("interconnect", "fail", "no common active IPv4 subnet shared across all selected nodes (check cluster wiring or specify per-node interconnect_ip)")
		return res
	}

	// Sort rails: highest tier, uniform MTU first, highest MTU, highest speed, deterministic subnet.
	sort.Slice(common, func(i, j int) bool {
		if tierRank(common[i].tier) != tierRank(common[j].tier) {
			return tierRank(common[i].tier) > tierRank(common[j].tier)
		}
		if common[i].mtuUniform != common[j].mtuUniform {
			return common[i].mtuUniform
		}
		if common[i].mtu != common[j].mtu {
			return common[i].mtu > common[j].mtu
		}
		if common[i].minSpeed != common[j].minSpeed {
			return common[i].minSpeed > common[j].minSpeed
		}
		return common[i].subnet < common[j].subnet
	})

	bestTier := common[0].tier
	var consistent []commonRail
	var mismatched []commonRail
	for _, r := range common {
		if r.tier != bestTier {
			continue
		}
		if r.mtuUniform {
			consistent = append(consistent, r)
		} else {
			mismatched = append(mismatched, r)
		}
	}

	if len(consistent) == 0 {
		// All common rails at the best tier have cross-node MTU mismatches.
		addCheck("mtu_mismatch", "fail", fmt.Sprintf("MTU mismatch across nodes on %s rail %s: %s", bestTier, mismatched[0].subnet, mismatched[0].mtuDetail))
		return res
	}

	for _, bad := range mismatched {
		addCheck("mtu_secondary_rail", "warn", fmt.Sprintf("excluded secondary rail %s due to cross-node MTU mismatch: %s", bad.subnet, bad.mtuDetail))
	}

	// When multiple consistent rails exist (e.g., dual-rail 200GbE), include all
	// rails matching the top MTU so we never mix MTU 9000 and MTU 1500 rails.
	topMTU := consistent[0].mtu
	var selected []commonRail
	for _, r := range consistent {
		if r.mtu == topMTU {
			selected = append(selected, r)
		} else {
			addCheck("mtu_rail_filter", "warn", fmt.Sprintf("excluded lower-MTU rail %s (MTU %d < primary MTU %d)", r.subnet, r.mtu, topMTU))
		}
	}

	primary := selected[0]
	res.InterconnectKind = primary.tier
	res.SelectedRailSubnet = primary.subnet
	res.HeadInterconnectIP = primary.members[spec.Nodes[0].NodeUUID].ip

	for _, nr := range spec.Nodes {
		first := primary.members[nr.NodeUUID]
		res.PerNodeIP[nr.NodeUUID] = first.ip
		res.PerNodePrimary[nr.NodeUUID] = first.ifaceName
		seenIf := map[string]bool{}
		seenHCA := map[string]bool{}
		for _, r := range selected {
			c := r.members[nr.NodeUUID]
			if c.ifaceName != "" && !seenIf[c.ifaceName] {
				seenIf[c.ifaceName] = true
				res.PerNodeIfaces[nr.NodeUUID] = append(res.PerNodeIfaces[nr.NodeUUID], c.ifaceName)
			}
			if c.rdmaDevice != "" && !seenHCA[c.rdmaDevice] {
				seenHCA[c.rdmaDevice] = true
				res.PerNodeHCAs[nr.NodeUUID] = append(res.PerNodeHCAs[nr.NodeUUID], c.rdmaDevice)
			}
		}
		if len(nr.InterconnectIfaces) > 0 {
			res.PerNodeIfaces[nr.NodeUUID] = append([]string(nil), nr.InterconnectIfaces...)
			res.PerNodePrimary[nr.NodeUUID] = nr.InterconnectIfaces[0]
		}
	}

	addCheck("interconnect", "pass", fmt.Sprintf("selected %s interconnect (%d consistent rail(s), subnet %s, MTU %d)", primary.tier, len(selected), primary.subnet, primary.mtu))
	if primary.tier == "roce" && primary.mtu > 0 && primary.mtu < 4096 {
		addCheck("roce_mtu", "warn", fmt.Sprintf("RoCEv2 rail %s has uniform MTU %d (< 4096); consider enabling jumbo frames (MTU 9000) for peak RDMA throughput", primary.subnet, primary.mtu))
	}
	if primary.tier == "roce" && !primary.roceIPv4OK {
		addCheck("roce_gid", "warn", fmt.Sprintf("one or more nodes on RoCEv2 rail %s did not report a valid IPv4 RoCEv2 GID; verify RDMA GID table if NCCL hangs", primary.subnet))
	}
	return res
}

func tierRank(tier string) int {
	switch tier {
	case "infiniband":
		return 3
	case "roce":
		return 2
	case "ethernet":
		return 1
	default:
		return 0
	}
}

func (m *Manager) runInterconnectTCPProbe(
	ctx context.Context,
	spec DistributedDeploymentSpec,
	headIP string,
	resp *DistributedPreflightResponse,
	addGroupCheck func(name, status, msg string),
) {
	var nonceBytes [12]byte
	_, _ = rand.Read(nonceBytes[:])
	nonce := hex.EncodeToString(nonceBytes[:])

	headUUID := spec.Nodes[0].NodeUUID
	listenRes, err := m.callNodeProbeTCP(ctx, headUUID, DistributedProbeTCPRequest{
		Mode:      "listen",
		BindIP:    headIP,
		Nonce:     nonce,
		TimeoutMS: 5000,
	})
	if err != nil || !listenRes.OK || listenRes.ListenAddr == "" {
		msg := "failed to open temporary interconnect TCP probe on Head"
		if err != nil {
			msg = fmt.Sprintf("%s: %v", msg, err)
		} else if listenRes.Error != "" {
			msg = fmt.Sprintf("%s: %s", msg, listenRes.Error)
		}
		addGroupCheck("interconnect_probe", "fail", msg)
		m.logf("cluster: distributed tcp probe listen FAILED head=%s (%s): %s", shortUUID(headUUID), headIP, msg)
		return
	}
	m.logf("cluster: distributed tcp probe listening head=%s addr=%s workers=%d", shortUUID(headUUID), listenRes.ListenAddr, len(spec.Nodes)-1)

	var wg sync.WaitGroup
	var mu sync.Mutex
	failedWorkers := []string{}
	for i := 1; i < len(spec.Nodes); i++ {
		workerUUID := spec.Nodes[i].NodeUUID
		wg.Add(1)
		go func(idx int, wUUID string) {
			defer wg.Done()
			dialRes, dialErr := m.callNodeProbeTCP(ctx, wUUID, DistributedProbeTCPRequest{
				Mode:       "dial",
				TargetAddr: listenRes.ListenAddr,
				Nonce:      nonce,
				TimeoutMS:  4000,
			})
			mu.Lock()
			defer mu.Unlock()
			if dialErr != nil || !dialRes.OK {
				errMsg := "unreachable"
				if dialErr != nil {
					errMsg = dialErr.Error()
				} else if dialRes.Error != "" {
					errMsg = dialRes.Error
				}
				resp.Nodes[idx].Checks = append(resp.Nodes[idx].Checks, DistributedPreflightCheck{
					Name:    "interconnect_probe",
					Status:  "fail",
					Message: fmt.Sprintf("cannot reach Head interconnect %s: %s", listenRes.ListenAddr, errMsg),
				})
				resp.Nodes[idx].OK = false
				failedWorkers = append(failedWorkers, fmt.Sprintf("%s (%s)", resp.Nodes[idx].NodeName, errMsg))
			} else {
				resp.Nodes[idx].Checks = append(resp.Nodes[idx].Checks, DistributedPreflightCheck{
					Name:    "interconnect_probe",
					Status:  "pass",
					Message: fmt.Sprintf("direct TCP reachability to Head %s verified (%dms)", headIP, dialRes.LatencyMS),
				})
			}
		}(i, workerUUID)
	}
	wg.Wait()

	if len(failedWorkers) > 0 {
		addGroupCheck("interconnect_probe", "fail", fmt.Sprintf("workers cannot directly reach Head interconnect %s: %s (nodes may be on different LANs)", headIP, strings.Join(failedWorkers, "; ")))
		m.logf("cluster: distributed tcp probe FAILED head=%s failed_workers=[%s]", listenRes.ListenAddr, strings.Join(failedWorkers, "; "))
	} else {
		addGroupCheck("interconnect_probe", "pass", fmt.Sprintf("all %d worker(s) verified direct TCP reachability to Head %s", len(spec.Nodes)-1, headIP))
		m.logf("cluster: distributed tcp probe PASS head=%s workers=%d", listenRes.ListenAddr, len(spec.Nodes)-1)
	}
}

// handleNodePreflight executes the node-local portion of distributed preflight:
// Docker/GPU readiness, local image arch & Ray check, host port availability,
// disk space, and local_path whitelist + fingerprint.
func (m *Manager) handleNodePreflight(ctx context.Context, req DistributedNodePreflightRequest) DistributedPreflightNodeResult {
	res := DistributedPreflightNodeResult{
		NodeUUID: m.identity.UUID,
		NodeName: m.identity.DisplayName(),
		Rank:     req.Rank,
		Role:     req.Role,
		OK:       true,
		Arch:     runtime.GOARCH,
	}
	add := func(name, status, msg string) {
		res.Checks = append(res.Checks, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
		if status == "fail" {
			res.OK = false
		}
	}

	// Refresh node capabilities live (cooldown-protected in #6 nodeProbeCache)
	// so preflight immediately reflects recent Docker/MTU/RDMA changes rather
	// than waiting for the 45s heartbeat TTL.
	var liveCaps *NodeCapabilities
	if m.distributedClusterEnabled() && m.nodeProbe != nil {
		liveCaps = m.nodeProbe.Refresh(ctx, m.context())
		if liveCaps != nil {
			m.invalidateLocalStatus()
		}
	}
	st := m.cachedLocalStatus(ctx)
	if liveCaps != nil {
		liveCaps.OSBaseline.GPUUnifiedMemory = statusHasUnifiedMemory(st)
		res.Capabilities = cloneCapabilities(liveCaps)
	} else if st != nil && st.Capabilities != nil {
		liveCaps = st.Capabilities
		res.Capabilities = cloneCapabilities(liveCaps)
	}

	if st != nil {
		res.Arch = st.Arch
		res.GPUCount = len(st.GPUs)
		res.FreeDisk = st.Disk.Free
		if st.RAM.Total > st.RAM.Used {
			res.FreeMemory = st.RAM.Total - st.RAM.Used
		}
		if liveCaps == nil {
			add("docker", "fail", "node capability telemetry is unavailable (verify Enterprise license)")
		} else {
			dc := liveCaps.Docker
			if !dc.Ready() {
				msg := dc.Error
				if msg == "" {
					msg = "Docker daemon is not running or socket is inaccessible"
				}
				add("docker", "fail", msg)
			} else if !dc.GPUReady() {
				add("docker_gpu", "fail", "Docker is running but neither NVIDIA Container Toolkit/CDI nor AMD ROCm GPU passthrough is ready")
			} else {
				add("docker_gpu", "pass", fmt.Sprintf("Docker %s with GPU passthrough ready", dc.Version))
			}
		}
		checkNodeVRAMHeadroom(st, req.Spec, add)
	}

	// Disk reserve check.
	reserve := uint64(m.store.Settings().DiskReserveGB) * (1 << 30)
	if res.FreeDisk == 0 {
		add("disk", "warn", "free disk telemetry unavailable")
	} else if res.FreeDisk <= reserve {
		add("disk", "fail", fmt.Sprintf("free disk (%.1f GiB) is at or below cluster disk reserve (%d GiB)", float64(res.FreeDisk)/(1<<30), m.store.Settings().DiskReserveGB))
	} else if req.EstimatedBytes > 0 && uint64(req.EstimatedBytes)+reserve > res.FreeDisk {
		add("disk", "fail", fmt.Sprintf("insufficient free disk: need %.1f GiB + %d GiB reserve, have %.1f GiB", float64(req.EstimatedBytes)/(1<<30), m.store.Settings().DiskReserveGB, float64(res.FreeDisk)/(1<<30)))
	} else {
		add("disk", "pass", fmt.Sprintf("%.1f GiB free disk available", float64(res.FreeDisk)/(1<<30)))
	}

	// Host port checks.
	if req.Role == "head" && req.ServePort > 0 {
		if err := checkTCPPortFree("127.0.0.1", req.ServePort); err != nil {
			add("serve_port", "fail", fmt.Sprintf("Head serve port 127.0.0.1:%d is already in use", req.ServePort))
		} else {
			add("serve_port", "pass", fmt.Sprintf("Head serve port 127.0.0.1:%d is free", req.ServePort))
		}
	}
	if req.Role == "worker" && req.Spec.Engine == "sglang" && req.ServePort > 0 {
		dummyPort := req.ServePort + 1 + req.Rank
		if err := checkTCPPortFree("127.0.0.1", dummyPort); err != nil {
			add("worker_port", "fail", fmt.Sprintf("SGLang worker loopback port 127.0.0.1:%d is already in use", dummyPort))
		} else {
			add("worker_port", "pass", fmt.Sprintf("SGLang worker loopback port 127.0.0.1:%d is free", dummyPort))
		}
	}
	if len(req.Spec.Nodes) > 1 && req.DistPort > 0 {
		if req.Role == "head" {
			if err := checkTCPPortFree("", req.DistPort); err != nil {
				add("dist_port", "fail", fmt.Sprintf("distributed coordination port %d is already in use", req.DistPort))
			} else if !req.CheckRay {
				add("dist_port", "pass", fmt.Sprintf("distributed coordination port %d is free", req.DistPort))
			}
		}
		if req.CheckRay {
			conflict := 0
			for _, p := range []int{req.DistPort + 1, req.DistPort + 2, req.DistPort + 10} {
				if checkTCPPortFree("", p) != nil {
					conflict = p
					break
				}
			}
			if conflict != 0 {
				add("dist_port", "fail", fmt.Sprintf("Ray auxiliary port %d is already in use", conflict))
			} else {
				add("dist_port", "pass", fmt.Sprintf("Ray coordination ports (%d, %d, %d, %d..) are free", req.DistPort, req.DistPort+1, req.DistPort+2, req.DistPort+10))
			}
		}
	}

	// Image local inspection + arch check + Ray check.
	exec := m.dockerExecutor()
	if info, err := exec.ImageInspect(ctx, req.Spec.Image.Ref); err == nil {
		res.ImagePresent = true
		res.ImageArch = info.Architecture
		if archErr := verifyImageArch(info, req.Spec.Image.Ref); archErr != nil {
			add("image_arch", "fail", archErr.Error())
		} else {
			add("image_arch", "pass", fmt.Sprintf("local image %s matches architecture %s", req.Spec.Image.Ref, info.Architecture))
		}
		if req.CheckRay {
			hasRay, rayErr := exec.CheckRay(ctx, req.Spec.Image.Ref)
			res.HasRay = &hasRay
			if rayErr != nil {
				add("vllm_ray", "warn", fmt.Sprintf("could not verify ray inside image: %v", rayErr))
			} else if !hasRay {
				add("vllm_ray", "fail", fmt.Sprintf("image %s does not include `ray` required for vLLM Ray mode; switch vllm_mode to `headless` or use an image with Ray installed", req.Spec.Image.Ref))
			} else {
				add("vllm_ray", "pass", "Ray runtime detected inside image")
			}
		}
	} else {
		if req.Spec.Image.PullPolicy == "never" || req.Spec.Image.SourceType == "local" {
			add("image_local", "fail", fmt.Sprintf("image %s is not present locally and pull_policy is never", req.Spec.Image.Ref))
		} else {
			add("image_local", "pass", fmt.Sprintf("image %s will be fetched via %s", req.Spec.Image.Ref, req.Spec.Image.SourceType))
		}
	}

	// local_path whitelist & fingerprint validation.
	if req.Spec.Model.SourceType == "local_path" {
		modelDir := ""
		if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
			modelDir = dh.ModelDir()
		}
		allowed := AllowedDockerModelRoots(modelDir, os.Getenv(EnvDockerModelDirs))
		realPath, err := ResolveWhitelistedModelDir(req.Spec.Model.LocalPath, allowed)
		if err != nil {
			add("local_path", "fail", err.Error())
		} else {
			res.ResolvedPath = realPath
			fp, count, fpErr := ComputeModelDirFingerprint(realPath)
			if fpErr != nil {
				add("local_path", "fail", fmt.Sprintf("failed to inspect model directory: %v", fpErr))
			} else {
				res.DirFingerprint = fp
				res.DirFileCount = count
				add("local_path", "pass", fmt.Sprintf("whitelisted model directory verified (%d files, fingerprint %s)", count, fp))
			}
		}
	}

	if !res.OK {
		var fails []string
		for _, c := range res.Checks {
			if c.Status == "fail" {
				fails = append(fails, c.Name+": "+c.Message)
			}
		}
		m.logf("cluster: node preflight FAIL role=%s rank=%d engine=%s reasons=%q", req.Role, req.Rank, req.Spec.Engine, strings.Join(fails, "; "))
	}
	return res
}

// handleNodeProbeTCP handles ephemeral interconnect TCP reachability probing:
// "listen" opens a temporary listener on bind_ip:0 for timeout_ms (max 10s)
// that echoes the nonce and closes; "dial" dials target_addr and checks nonce.
func handleNodeProbeTCP(ctx context.Context, req DistributedProbeTCPRequest) DistributedProbeTCPResponse {
	if strings.TrimSpace(req.Nonce) == "" || len(req.Nonce) > 128 {
		return DistributedProbeTCPResponse{OK: false, Error: "probe nonce is required"}
	}
	timeout := time.Duration(req.TimeoutMS) * time.Millisecond
	if timeout <= 0 || timeout > 10*time.Second {
		timeout = 5 * time.Second
	}

	switch req.Mode {
	case "listen":
		ip := net.ParseIP(strings.TrimSpace(req.BindIP))
		if ip == nil {
			return DistributedProbeTCPResponse{OK: false, Error: "valid bind_ip is required"}
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			return DistributedProbeTCPResponse{OK: false, Error: err.Error()}
		}
		go func() {
			defer func() { _ = ln.Close() }()
			deadline := time.Now().Add(timeout)
			if tcpLn, ok := ln.(*net.TCPListener); ok {
				_ = tcpLn.SetDeadline(deadline)
			}
			for time.Now().Before(deadline) {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer func() { _ = c.Close() }()
					_ = c.SetDeadline(time.Now().Add(2 * time.Second))
					line, err := bufio.NewReader(c).ReadString('\n')
					if err != nil {
						return
					}
					if strings.TrimSpace(line) == req.Nonce {
						_, _ = c.Write([]byte("OK:" + req.Nonce + "\n"))
					}
				}(conn)
			}
		}()
		return DistributedProbeTCPResponse{OK: true, ListenAddr: ln.Addr().String()}

	case "dial":
		host, portStr, err := net.SplitHostPort(strings.TrimSpace(req.TargetAddr))
		if err != nil || net.ParseIP(host) == nil {
			return DistributedProbeTCPResponse{OK: false, Error: "target_addr must be ip:port"}
		}
		if _, err := strconv.Atoi(portStr); err != nil {
			return DistributedProbeTCPResponse{OK: false, Error: "invalid target port"}
		}
		start := time.Now()
		dialer := net.Dialer{Timeout: timeout}
		conn, err := dialer.DialContext(ctx, "tcp", req.TargetAddr)
		if err != nil {
			return DistributedProbeTCPResponse{OK: false, Error: err.Error()}
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(timeout))
		if _, err := conn.Write([]byte(req.Nonce + "\n")); err != nil {
			return DistributedProbeTCPResponse{OK: false, Error: err.Error()}
		}
		reply, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			return DistributedProbeTCPResponse{OK: false, Error: err.Error()}
		}
		if strings.TrimSpace(reply) != "OK:"+req.Nonce {
			return DistributedProbeTCPResponse{OK: false, Error: "unexpected probe handshake reply"}
		}
		return DistributedProbeTCPResponse{OK: true, LatencyMS: time.Since(start).Milliseconds()}

	default:
		return DistributedProbeTCPResponse{OK: false, Error: "probe mode must be listen or dial"}
	}
}

func checkTCPPortFree(host string, port int) error {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		// Brief retry avoids microsecond races when multiple preflight probes
		// or a just-stopped container release a port concurrently.
		time.Sleep(20 * time.Millisecond)
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			return err
		}
	}
	_ = ln.Close()
	return nil
}

// chooseUnusedPort picks a port block not reserved by any active distributed
// deployment record and not bound locally when host is empty or loopback.
func (m *Manager) chooseUnusedPort(base, span int, excludeDeploymentID string) int {
	reserved := map[int]bool{}
	if m.deployments != nil {
		for _, d := range m.deployments.listDistributed(true) {
			if d.ID == excludeDeploymentID || d.Status.Phase == "deleted" || d.Status.Phase == "stopped" {
				continue
			}
			if d.Status.HeadServePort > 0 {
				reserved[d.Status.HeadServePort] = true
			}
			if d.Spec.ServePort > 0 {
				reserved[d.Spec.ServePort] = true
			}
			if d.Status.DistPort > 0 {
				for p := d.Status.DistPort; p < d.Status.DistPort+100; p++ {
					reserved[p] = true
				}
			}
			if d.Spec.DistPort > 0 {
				for p := d.Spec.DistPort; p < d.Spec.DistPort+100; p++ {
					reserved[p] = true
				}
			}
		}
	}
	step := span
	if step < 1 {
		step = 1
	}
	for port := base; port+span < 65000; port += step {
		busy := false
		for p := port; p < port+span; p++ {
			if reserved[p] {
				busy = true
				break
			}
		}
		if !busy && checkTCPPortFree("127.0.0.1", port) == nil {
			return port
		}
	}
	return base
}
