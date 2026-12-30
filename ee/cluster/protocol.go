// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/opencsgs/csglite/internal/httpjson"
)

// ProtocolVersion is carried in discovery records and every handshake. Nodes
// with a different major version see each other but refuse to pair or route.
const ProtocolVersion = 1

// Wire paths on the node-to-node listener.
const (
	peerPathJoin      = "/cluster/v1/join"
	peerPathInvite    = "/cluster/v1/invite"
	peerPathStatus    = "/cluster/v1/status"
	peerPathGossip    = "/cluster/v1/gossip"
	peerPathLeave     = "/cluster/v1/leave"
	peerPathPull      = "/cluster/v1/pull"
	peerPathInference = "/cluster/v1/inference/"
	// peerPathModelBundle and peerPathModelFile let a member copy a model
	// from a peer that already holds it, instead of downloading it again from
	// the model source over the internet.
	peerPathModelBundle = "/cluster/v1/model-bundle"
	peerPathModelFile   = "/cluster/v1/model-file"
	// SHA256Trailer carries the digest of a streamed model file.
	SHA256Trailer = "X-CSGLite-SHA256"
)

// Headers added to routed requests and cluster responses.
const (
	// RoutedHeader marks a request an entry node forwarded; the value is the
	// entry node's UUID. The executing node serves it locally and never
	// routes it again.
	RoutedHeader = "X-CSGLite-Routed"
	// NodeHeader names the node that executed a request.
	NodeHeader = "X-CSGLite-Node"
	// NodeNameHeader is the display name of that node.
	NodeNameHeader = "X-CSGLite-Node-Name"
)

// GPUStatus is one accelerator as the node reports it.
type GPUStatus struct {
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	VRAMTotal   uint64  `json:"vram_total"`
	VRAMUsed    uint64  `json:"vram_used"`
	Util        *int    `json:"util,omitempty"`
	Temperature *int    `json:"temperature,omitempty"`
	PowerDraw   *int    `json:"power_draw,omitempty"`
	PowerLimit  *int    `json:"power_limit,omitempty"`
	Throttled   bool    `json:"throttled"`
	Shared      bool    `json:"shared_memory,omitempty"`
	UsageKnown  bool    `json:"usage_known"`
	Score       float64 `json:"-"`
}

// CPUStatus is the host CPU.
type CPUStatus struct {
	Cores int      `json:"cores"`
	Load1 *float64 `json:"load1,omitempty"`
	Util  *float64 `json:"util,omitempty"`
	Model string   `json:"model,omitempty"`
}

// RAMStatus is host memory.
type RAMStatus struct {
	Total   uint64 `json:"total"`
	Used    uint64 `json:"used"`
	Unified bool   `json:"unified"`
}

// DiskStatus describes the model directory's volume.
type DiskStatus struct {
	Path          string `json:"path"`
	Total         uint64 `json:"total"`
	Free          uint64 `json:"free"`
	ReadMBpsClass string `json:"read_mbps_class,omitempty"`
	ReadMBps      int    `json:"read_mbps,omitempty"`
	IOBusy        bool   `json:"io_busy"`
}

// NetStatus describes the primary interface.
type NetStatus struct {
	LinkMbps int      `json:"link_mbps,omitempty"`
	Addrs    []string `json:"addrs,omitempty"`
}

// PullStatus is one model download in progress on a node.
type PullStatus struct {
	Model            string `json:"model"`
	Source           string `json:"source,omitempty"`
	Status           string `json:"status"`
	CompletedBytes   int64  `json:"completed_bytes,omitempty"`
	TotalBytes       int64  `json:"total_bytes,omitempty"`
	SpeedBytesPerSec int64  `json:"speed_bytes_per_sec,omitempty"`
	Detail           string `json:"detail,omitempty"`
}

// JobsStatus lists background work that competes for disk and GPU.
type JobsStatus struct {
	Pulling    []string     `json:"pulling"`
	Pulls      []PullStatus `json:"pulls,omitempty"`
	Converting []string     `json:"converting"`
}

// ModelPerf is the node's measured performance for one model.
type ModelPerf struct {
	DecodeTPS   float64 `json:"decode_tps,omitempty"`
	PromptTPS   float64 `json:"prompt_tps,omitempty"`
	LoadSeconds float64 `json:"load_seconds,omitempty"`
	Samples     int     `json:"samples,omitempty"`
}

// EnginePlanStatus is the read-only runtime plan a worker actually started.
// Values not yet known before download/load remain absent rather than guessed.
type EnginePlanStatus struct {
	SpeculativeAlgorithm string            `json:"speculative_algorithm,omitempty"`
	Resolved             bool              `json:"resolved"`
	Source               string            `json:"source,omitempty"`
	ContextLength        int               `json:"context_length,omitempty"`
	MaxRunningRequests   int               `json:"max_running_requests,omitempty"`
	MaxTotalTokens       int               `json:"max_total_tokens,omitempty"`
	TensorParallel       int               `json:"tensor_parallel,omitempty"`
	MemFractionStatic    float64           `json:"mem_fraction_static,omitempty"`
	DType                string            `json:"dtype,omitempty"`
	ToolCallParser       string            `json:"tool_call_parser,omitempty"`
	ReasoningParser      string            `json:"reasoning_parser,omitempty"`
	MaxJobs              int               `json:"max_jobs,omitempty"`
	Sources              map[string]string `json:"sources,omitempty"`
}

// ModelStatus is one model present on a node.
type ModelStatus struct {
	HasMMProj      bool   `json:"has_mmproj,omitempty"`
	TypedDecisions bool   `json:"typed_decisions,omitempty"`
	DecisionOnly   bool   `json:"decision_only,omitempty"`
	DeploymentID   string `json:"deployment_id,omitempty"`
	ID             string `json:"id"`
	// Repo and Source are what a pull job needs to fetch this model:
	// "namespace/name" and the artifact source. The public ID alone is not
	// enough, because an OpenCSG model is advertised under its short name.
	Repo                string            `json:"repo,omitempty"`
	Source              string            `json:"source,omitempty"`
	Size                int64             `json:"size"`
	Format              string            `json:"format,omitempty"`
	PipelineTag         string            `json:"pipeline_tag,omitempty"`
	Category            string            `json:"category,omitempty"`
	Loaded              bool              `json:"loaded"`
	Loading             bool              `json:"loading"`
	Slots               int               `json:"slots,omitempty"`
	Active              int               `json:"active"`
	ExpiresAt           *time.Time        `json:"expires_at,omitempty"`
	NGPULayers          int               `json:"n_gpu_layers,omitempty"`
	NativeToolStreaming bool              `json:"native_tool_streaming"`
	EngineBackend       string            `json:"engine_backend,omitempty"`
	EnginePlan          *EnginePlanStatus `json:"engine_plan,omitempty"`
	Perf                *ModelPerf        `json:"perf,omitempty"`
}

// ModelSource is where a node downloads models from; members whose sources
// differ may hold different bytes under the same model ID.
type ModelSource struct {
	ServerURL          string `json:"server_url"`
	HFEndpoint         string `json:"hf_endpoint,omitempty"`
	ModelScopeEndpoint string `json:"modelscope_endpoint,omitempty"`
}

// EngineDevice is one accelerator a runtime can actually use. For SGLang this
// is PyTorch's visible device list, which already honours CUDA_VISIBLE_DEVICES.
type EngineDevice struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	MemoryTotal uint64 `json:"memory_total"`
}

// EngineStatus is one inference engine on this node. Known distinguishes an
// older node that did not report engine information from a runtime that was
// probed and found absent. Installed, Available and Running are separate
// states: the Python package can be installed on a CPU-only container, and an
// installed runtime can have no model loaded.
type EngineStatus struct {
	DeploymentArgs bool           `json:"deployment_args,omitempty"`
	Name           string         `json:"name"`
	Known          bool           `json:"known"`
	Installed      bool           `json:"installed"`
	Available      bool           `json:"available"`
	Running        int            `json:"running"`
	Version        string         `json:"version,omitempty"`
	Reason         string         `json:"reason,omitempty"`
	CUDA           bool           `json:"cuda,omitempty"`
	ROCM           bool           `json:"rocm,omitempty"`
	Devices        []EngineDevice `json:"devices,omitempty"`
	Formats        []string       `json:"formats,omitempty"`
	Tasks          []string       `json:"tasks,omitempty"`
	ToolCalling    string         `json:"tool_calling,omitempty"`
	MaxJobs        int            `json:"max_jobs,omitempty"`
}

// ResourceLimits is the CPU/memory budget the node process actually has,
// including a container cgroup limit.
type ResourceLimits struct {
	CPUCores    int    `json:"cpu_cores,omitempty"`
	MemoryBytes uint64 `json:"memory_bytes,omitempty"`
	Source      string `json:"source,omitempty"`
}

// Status is everything a node tells its peers about itself.
type Status struct {
	NodeStateManagement          bool              `json:"node_state_management,omitempty"`
	ModelManagement              bool              `json:"model_management,omitempty"`
	ManagedBy                    string            `json:"managed_by,omitempty"`
	DeploymentCapable            bool              `json:"deployment_capable,omitempty"`
	DeploymentConfigurable       bool              `json:"deployment_configurable,omitempty"`
	DeploymentKeepAlive          bool              `json:"deployment_keep_alive,omitempty"`
	DistributedDeploymentCapable bool              `json:"distributed_deployment_capable,omitempty"`
	Engines                      []EngineStatus    `json:"engines,omitempty"`
	ResourceLimits               ResourceLimits    `json:"resource_limits,omitempty"`
	Capabilities                 *NodeCapabilities `json:"capabilities,omitempty"`
	UUID                         string            `json:"uuid"`
	Name                         string            `json:"name"`
	Version                      string            `json:"version"`
	Protocol                     int               `json:"protocol"`
	ClusterUUID                  string            `json:"cluster_uuid,omitempty"`
	// Licensed reports whether cluster size fits this node's quota, in either edition.
	// ClusterView.Licensed separately reports the Enterprise license.
	Licensed    bool          `json:"licensed"`
	NodeLimit   int           `json:"node_limit"`
	AcceptWork  bool          `json:"accept_work"`
	State       NodeState     `json:"state"`
	Weight      int           `json:"weight"`
	APIPort     int           `json:"api_port"`
	ClusterPort int           `json:"cluster_port"`
	Hostname    string        `json:"hostname,omitempty"`
	OS          string        `json:"os,omitempty"`
	Arch        string        `json:"arch,omitempty"`
	GPUs        []GPUStatus   `json:"gpus"`
	CPU         CPUStatus     `json:"cpu"`
	RAM         RAMStatus     `json:"ram"`
	Disk        DiskStatus    `json:"disk"`
	Net         NetStatus     `json:"net"`
	Jobs        JobsStatus    `json:"jobs"`
	ModelSource ModelSource   `json:"model_source"`
	Models      []ModelStatus `json:"models"`
	Inflight    int           `json:"inflight"`
	UptimeSec   int64         `json:"uptime_sec"`
	Time        time.Time     `json:"time"`
}

// Model finds a model on the node by its public inference id.
func (s *Status) Model(id string) (ModelStatus, bool) {
	if s == nil {
		return ModelStatus{}, false
	}
	for _, m := range s.Models {
		if m.ID == id {
			return m, true
		}
	}
	return ModelStatus{}, false
}

// HoldsModel reports whether this node has the model, including a copy from
// another registry of the same repository.
func (s *Status) HoldsModel(id string) bool {
	if s == nil {
		return false
	}
	for _, m := range s.Models {
		if modelStatusMatches(m, id) {
			return true
		}
	}
	return false
}

// VRAMFree sums free memory across GPUs while guaranteeing 0 <= VRAMFree <= VRAMTotal.
// Shared-memory GPUs whose driver cannot report VRAM usage directly (such as
// NVIDIA GB10 unified memory) derive free memory from host RAM, counted once
// across any shared GPU entries and capped by the GPU's reported total.
func (s *Status) VRAMFree() uint64 {
	if s == nil {
		return 0
	}
	var free uint64
	sharedCounted := false
	for _, g := range s.GPUs {
		if !g.Shared {
			if g.VRAMTotal > g.VRAMUsed {
				free += g.VRAMTotal - g.VRAMUsed
			}
			continue
		}
		if sharedCounted {
			continue
		}
		sharedCounted = true
		gt := g.VRAMTotal
		if gt == 0 && s.RAM.Total > 0 {
			gt = s.RAM.Total
		}
		if !g.UsageKnown && s.RAM.Total > 0 {
			var ramFree uint64
			if s.RAM.Total > s.RAM.Used {
				ramFree = s.RAM.Total - s.RAM.Used
			}
			if gt > 0 && ramFree > gt {
				free += gt
			} else {
				free += ramFree
			}
			continue
		}
		if gt > g.VRAMUsed {
			free += gt - g.VRAMUsed
		}
	}
	return free
}

// VRAMTotal sums memory across GPUs. Shared-memory GPUs count the shared pool
// at most once and fall back to host RAM when the driver leaves vram_total 0.
func (s *Status) VRAMTotal() uint64 {
	if s == nil {
		return 0
	}
	var total uint64
	sharedCounted := false
	for _, g := range s.GPUs {
		if !g.Shared {
			total += g.VRAMTotal
			continue
		}
		if sharedCounted {
			continue
		}
		sharedCounted = true
		gt := g.VRAMTotal
		if gt == 0 && s.RAM.Total > 0 {
			gt = s.RAM.Total
		}
		total += gt
	}
	return total
}

// ---- handshake and gossip messages ----

// nodeCard is how a node introduces itself in handshakes and gossip.
type nodeCard struct {
	NodeLimit   int      `json:"node_limit,omitempty"`
	UUID        string   `json:"uuid"`
	Name        string   `json:"name"`
	CertPEM     string   `json:"cert_pem,omitempty"`
	Fingerprint string   `json:"cert_fingerprint"`
	APIPort     int      `json:"api_port"`
	ClusterPort int      `json:"cluster_port"`
	Addresses   []string `json:"addresses,omitempty"`
	Version     string   `json:"version"`
	Protocol    int      `json:"protocol"`
}

// joinRequest is sent by a node that wants to join, to any member.
type joinRequest struct {
	Node  nodeCard `json:"node"`
	Nonce string   `json:"nonce"`
	TS    int64    `json:"ts"`
	MAC   string   `json:"mac"`
}

// clusterView is the membership a peer hands over.
type clusterView struct {
	Cluster       ClusterInfo `json:"cluster"`
	JoinTokenHash string      `json:"join_token_hash,omitempty"`
	Members       []nodeCard  `json:"members"`
	Tombstones    []Tombstone `json:"tombstones,omitempty"`
}

// joinResponse is the member's answer: the cluster and everyone in it.
type joinResponse struct {
	clusterView
	Responder nodeCard `json:"responder"`
}

// inviteRequest is sent by a member to an unpaired node, authenticated by
// that node's admission code.
type inviteRequest struct {
	clusterView
	Inviter nodeCard `json:"inviter"`
	Nonce   string   `json:"nonce"`
	TS      int64    `json:"ts"`
	MAC     string   `json:"mac"`
}

// inviteResponse is the joining node's card.
type inviteResponse struct {
	Node nodeCard `json:"node"`
}

// gossipMessage is exchanged periodically between members.
type gossipMessage struct {
	ClusterUUID string      `json:"cluster_uuid"`
	Sender      nodeCard    `json:"sender"`
	Members     []nodeCard  `json:"members"`
	Tombstones  []Tombstone `json:"tombstones,omitempty"`
	// Observed is the address the sender reached the receiver on, so the
	// receiver learns which of its addresses peers actually use.
	Observed string `json:"observed,omitempty"`
}

// leaveMessage announces a departure.
type leaveMessage struct {
	UUID string `json:"uuid"`
}

// errorResponse is the JSON error body on the peer listener.
// errorResponse is this package's name for the shared envelope every CSGLite
// HTTP surface answers with.
type errorResponse = httpjson.Error

// BundleFile is one file of a complete local model.
type BundleFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"`
}

// ModelBundle describes a complete local model so a peer can copy it: the
// manifest as stored on disk, the files the manifest lists (what a fresh
// download produces) and any extra artifacts the node derived from them,
// such as a GGUF converted from safetensors. Extras are optional for the
// receiver: it can regenerate them, so on a slow link it skips them.
type ModelBundle struct {
	Dir      string          `json:"-"`
	Manifest json.RawMessage `json:"manifest"`
	Files    []BundleFile    `json:"files"`
	Extras   []BundleFile    `json:"extras,omitempty"`
}

// checkBundlePaths rejects a peer's bundle unless every file it lists is named
// by a plain relative path. The names are used to create files locally, so one
// containing "..", an absolute prefix or a backslash would let the sending node
// write outside the directory the copy belongs in.
func checkBundlePaths(b ModelBundle) error {
	for _, group := range [][]BundleFile{b.Files, b.Extras} {
		for _, f := range group {
			if !safeRelPath(f.Path) {
				return fmt.Errorf("unsafe file path %q", f.Path)
			}
			if f.Size < 0 {
				return fmt.Errorf("negative size for %q", f.Path)
			}
		}
	}
	return nil
}
