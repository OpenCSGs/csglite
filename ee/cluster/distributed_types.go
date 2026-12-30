// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	maxDistributedDeployments      = 32
	defaultDistributedReadyTimeout = 1800 // 30 minutes for large 200B-671B cold loads
	minDistributedReadyTimeout     = 60
	maxDistributedReadyTimeout     = 7200
	defaultDistributedLogTail      = 200
	maxDistributedLogTail          = 2000
	maxDistributedNodeLogBytes     = 512 << 10
	maxConcurrentPeerImageSaves    = 2
	maxConcurrentNodeTransfers     = 2

	// EnvDockerModelDirs configures host-local additional directories allowed
	// for read-only container model mounts (local_path). Never mutable over API.
	EnvDockerModelDirs = "CSGHUB_LITE_DOCKER_MODEL_DIRS"

	// Container labels stamped on every managed distributed inference container.
	LabelManaged      = "csglite.managed"
	LabelDeploymentID = "csglite.deployment_id"
	LabelGeneration   = "csglite.generation"
	LabelRole         = "csglite.role"
	LabelRank         = "csglite.rank"
	LabelController   = "csglite.controller"

	// Peer / Public tunnel fixed paths for distributed container orchestration.
	peerPathDistributedAssign    = "/cluster/v1/distributed/assign"
	peerPathDistributedPreflight = "/cluster/v1/distributed/preflight"
	peerPathDistributedProbeTCP  = "/cluster/v1/distributed/probe-tcp"
	peerPathDistributedLogs      = "/cluster/v1/distributed/logs"
	peerPathDockerImage          = "/cluster/v1/docker-image"

	// RangeSHA256Trailer carries the SHA-256 of the streamed byte range on 206 responses.
	RangeSHA256Trailer = "X-CSGLite-Range-SHA256"
)

// DistributedNodeRole binds one cluster member to a rank in a distributed group.
type DistributedNodeRole struct {
	NodeUUID           string   `json:"node_uuid"`
	Rank               int      `json:"rank"`
	InterconnectIP     string   `json:"interconnect_ip,omitempty"`
	InterconnectIfaces []string `json:"interconnect_ifaces,omitempty"`
}

// DistributedRegistryAuth carries ephemeral per-request credentials for private
// Docker registries or HTTP archives. It is never persisted to disk or logs.
type DistributedRegistryAuth struct {
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Token    string `json:"token,omitempty"`
}

// IsEmpty reports whether no credential field is populated.
func (a *DistributedRegistryAuth) IsEmpty() bool {
	if a == nil {
		return true
	}
	return strings.TrimSpace(a.Username) == "" && strings.TrimSpace(a.Password) == "" && strings.TrimSpace(a.Token) == ""
}

// Clone returns a shallow copy of non-nil credentials.
func (a *DistributedRegistryAuth) Clone() *DistributedRegistryAuth {
	if a == nil {
		return nil
	}
	cp := *a
	return &cp
}

// DistributedImageSpec describes how every participating node acquires the
// container image.
type DistributedImageSpec struct {
	Ref            string `json:"ref"`
	SourceType     string `json:"source_type,omitempty"` // "registry" | "http_archive" | "peer" | "local"
	ArchiveURL     string `json:"archive_url,omitempty"`
	SourceNodeUUID string `json:"source_node_uuid,omitempty"`
	PullPolicy     string `json:"pull_policy,omitempty"` // "if_not_present" | "always" | "never"
	// RegistryAuth is strictly in-memory for the active request and never persisted.
	RegistryAuth *DistributedRegistryAuth `json:"-"`
}

// DistributedModelSpec describes how every participating node acquires or mounts
// the model weights.
type DistributedModelSpec struct {
	SourceType     string `json:"source_type"` // "registry" | "custom_url" | "peer" | "local_path"
	Repository     string `json:"repository,omitempty"`
	ArtifactSource string `json:"artifact_source,omitempty"`
	Revision       string `json:"revision,omitempty"`
	CustomBaseURL  string `json:"custom_base_url,omitempty"`
	ArchiveURL     string `json:"archive_url,omitempty"`
	SourceNodeUUID string `json:"source_node_uuid,omitempty"`
	LocalPath      string `json:"local_path,omitempty"`
	// AuthToken is strictly in-memory for the active request and never persisted.
	AuthToken string `json:"-"`
}

// DistributedDeploymentSpec pins the full configuration of a 1..N node
// containerized distributed deployment.
type DistributedDeploymentSpec struct {
	Name                 string                `json:"name"`
	Engine               string                `json:"engine"`              // "vllm" | "sglang"
	VLLMMode             string                `json:"vllm_mode,omitempty"` // "auto" | "ray" | "headless"
	Kind                 string                `json:"kind,omitempty"`      // "chat" | "embedding"
	Nodes                []DistributedNodeRole `json:"nodes"`
	TensorParallelSize   int                   `json:"tensor_parallel_size,omitempty"`
	PipelineParallelSize int                   `json:"pipeline_parallel_size,omitempty"`
	GPUMemoryUtilization float64               `json:"gpu_memory_utilization,omitempty"`
	ServePort            int                   `json:"serve_port,omitempty"`
	DistPort             int                   `json:"dist_port,omitempty"`
	ReadyTimeoutSeconds  int                   `json:"ready_timeout_seconds,omitempty"`
	AutoRecover          *bool                 `json:"auto_recover,omitempty"`
	Privileged           bool                  `json:"privileged,omitempty"`
	ExtraEnv             map[string]string     `json:"extra_env,omitempty"`
	ExtraArgs            []string              `json:"extra_args,omitempty"`
	ServedModelName      string                `json:"served_model_name,omitempty"`
	Image                DistributedImageSpec  `json:"image"`
	Model                DistributedModelSpec  `json:"model"`
}

// AutoRecoverEnabled reports whether boot_id auto-recovery is enabled (default true).
func (s DistributedDeploymentSpec) AutoRecoverEnabled() bool {
	if s.AutoRecover == nil {
		return true
	}
	return *s.AutoRecover
}

// EffectiveVLLMMode resolves "auto" into the concrete vLLM launch mode.
func (s DistributedDeploymentSpec) EffectiveVLLMMode() string {
	if len(s.Nodes) <= 1 {
		return "single"
	}
	mode := strings.ToLower(strings.TrimSpace(s.VLLMMode))
	switch mode {
	case "ray", "headless":
		return mode
	default:
		// Multi-node pure TP or default auto prefers Ray for cross-node TP.
		return "ray"
	}
}

// EffectiveReadyTimeout returns the bounded startup readiness timeout.
func (s DistributedDeploymentSpec) EffectiveReadyTimeout() time.Duration {
	sec := s.ReadyTimeoutSeconds
	if sec <= 0 {
		sec = defaultDistributedReadyTimeout
	}
	if sec < minDistributedReadyTimeout {
		sec = minDistributedReadyTimeout
	}
	if sec > maxDistributedReadyTimeout {
		sec = maxDistributedReadyTimeout
	}
	return time.Duration(sec) * time.Second
}

// DistributedNodeStatus reports per-node execution progress and runtime identity.
type DistributedNodeStatus struct {
	NodeUUID         string    `json:"node_uuid"`
	NodeName         string    `json:"node_name,omitempty"`
	Role             string    `json:"role"` // "head" | "worker"
	Rank             int       `json:"rank"`
	Phase            string    `json:"phase"`
	Detail           string    `json:"detail,omitempty"`
	Error            string    `json:"error,omitempty"`
	ImageProgress    string    `json:"image_progress,omitempty"`
	CompletedBytes   int64     `json:"completed_bytes,omitempty"`
	TotalBytes       int64     `json:"total_bytes,omitempty"`
	SpeedBytesPerSec int64     `json:"speed_bytes_per_sec,omitempty"`
	ContainerID      string    `json:"container_id,omitempty"`
	InterconnectIP   string    `json:"interconnect_ip,omitempty"`
	BootID           string    `json:"boot_id,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// DistributedDeploymentStatus is the controller-aggregated status of a group.
type DistributedDeploymentStatus struct {
	Phase              string                           `json:"phase"`
	Error              string                           `json:"error,omitempty"`
	Detail             string                           `json:"detail,omitempty"`
	InterconnectKind   string                           `json:"interconnect_kind,omitempty"` // "infiniband" | "roce" | "ethernet"
	SelectedRailSubnet string                           `json:"selected_rail_subnet,omitempty"`
	HeadInterconnectIP string                           `json:"head_interconnect_ip,omitempty"`
	HeadServePort      int                              `json:"head_serve_port,omitempty"`
	DistPort           int                              `json:"dist_port,omitempty"`
	Nodes              map[string]DistributedNodeStatus `json:"nodes,omitempty"`
	AutoRecoveredAt    *time.Time                       `json:"auto_recovered_at,omitempty"`
	AutoRecoverCount   int                              `json:"auto_recover_count,omitempty"`
	UpdatedAt          time.Time                        `json:"updated_at"`
}

// DistributedDeployment is the controller's durable record of one 1..N node
// distributed container deployment.
type DistributedDeployment struct {
	ID             string                      `json:"id"`
	Name           string                      `json:"name"`
	ControllerUUID string                      `json:"controller_uuid"`
	Generation     uint64                      `json:"generation"`
	Desired        string                      `json:"desired"` // "running" | "stopped" | "deleted"
	Spec           DistributedDeploymentSpec   `json:"spec"`
	CreatedAt      time.Time                   `json:"created_at"`
	UpdatedAt      time.Time                   `json:"updated_at"`
	Status         DistributedDeploymentStatus `json:"status"`
}

// ModelID returns the unified cluster model identifier registered on the Head node.
func (d DistributedDeployment) ModelID() string {
	return DeploymentModelPrefix + d.ID
}

// HeadNodeUUID returns the Rank 0 Head node UUID, or empty if unconfigured.
func (d DistributedDeployment) HeadNodeUUID() string {
	for _, n := range d.Spec.Nodes {
		if n.Rank == 0 {
			return n.NodeUUID
		}
	}
	if len(d.Spec.Nodes) > 0 {
		return d.Spec.Nodes[0].NodeUUID
	}
	return ""
}

// DistributedRuntimePlan captures the controller-resolved per-node launch plan
// (ports, selected interconnect rails, peer transfer hints) sent with each
// generation. It carries no secrets.
type DistributedRuntimePlan struct {
	InterconnectKind   string   `json:"interconnect_kind,omitempty"`
	SelectedRailSubnet string   `json:"selected_rail_subnet,omitempty"`
	HeadInterconnectIP string   `json:"head_interconnect_ip,omitempty"`
	NodeInterconnectIP string   `json:"node_interconnect_ip,omitempty"`
	PrimaryIface       string   `json:"primary_iface,omitempty"`
	SocketIfaces       []string `json:"socket_ifaces,omitempty"`
	ActiveHCAs         []string `json:"active_hcas,omitempty"`
	ServePort          int      `json:"serve_port,omitempty"`
	DistPort           int      `json:"dist_port,omitempty"`
	WorkerDummyPort    int      `json:"worker_dummy_port,omitempty"`
	// CascadePeerNodeUUIDs lists peers that already hold the image or model.
	ImagePeerNodeUUIDs []string `json:"image_peer_node_uuids,omitempty"`
	ModelPeerNodeUUIDs []string `json:"model_peer_node_uuids,omitempty"`
	// EphemeralPeerTransfer carries optional one-time public-mode LAN transfer details.
	EphemeralPeerURL         string `json:"ephemeral_peer_url,omitempty"`
	EphemeralPeerFingerprint string `json:"ephemeral_peer_fingerprint,omitempty"`
	// ResolvedModelBaseURL carries the controller-authoritative registry base
	// URL for source_type == "registry" so workers honor the controller's
	// configured endpoint in memory without mutating their local config.json.
	ResolvedModelBaseURL string `json:"resolved_model_base_url,omitempty"`
}

// DistributedAssignment is the worker's durable execution receipt for one
// distributed deployment, persisted in deployments.json without any secrets.
type DistributedAssignment struct {
	ID             string                    `json:"id"`
	Name           string                    `json:"name"`
	ControllerUUID string                    `json:"controller_uuid"`
	Generation     uint64                    `json:"generation"`
	Desired        string                    `json:"desired"` // "running" | "stopped" | "deleted"
	Stage          string                    `json:"stage"`   // "prepare_image" | "prepare_model" | "start" | "stop" | "delete" | "status"
	Role           string                    `json:"role"`    // "head" | "worker"
	Rank           int                       `json:"rank"`
	Spec           DistributedDeploymentSpec `json:"spec"`
	Plan           DistributedRuntimePlan    `json:"plan"`
	Status         DistributedNodeStatus     `json:"status"`
}

// DistributedAssignRequest is the transient RPC envelope sent over mTLS or the
// authenticated public tunnel. Transient credentials are NEVER persisted to
// DistributedAssignment or deployments.json.
type DistributedAssignRequest struct {
	Assignment          DistributedAssignment    `json:"assignment"`
	RegistryAuth        *DistributedRegistryAuth `json:"registry_auth,omitempty"`
	ModelAuthToken      string                   `json:"model_auth_token,omitempty"`
	EphemeralPeerToken  string                   `json:"ephemeral_peer_token,omitempty"`
	StartEphemeralServe string                   `json:"start_ephemeral_serve,omitempty"` // "" | "image" | "model"
}

// DistributedAssignResponse is returned by POST /cluster/v1/distributed/assign.
type DistributedAssignResponse struct {
	Status                   DistributedNodeStatus `json:"status"`
	EphemeralPeerURL         string                `json:"ephemeral_peer_url,omitempty"`
	EphemeralPeerFingerprint string                `json:"ephemeral_peer_fingerprint,omitempty"`
	EphemeralPeerToken       string                `json:"ephemeral_peer_token,omitempty"`
}

// DistributedPreflightCheck is one atomic preflight diagnostic item.
type DistributedPreflightCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"` // "pass" | "warn" | "fail"
	Message string `json:"message"`
}

// DistributedPreflightNodeResult holds all preflight checks for one node.
type DistributedPreflightNodeResult struct {
	NodeUUID       string                      `json:"node_uuid"`
	NodeName       string                      `json:"node_name,omitempty"`
	Rank           int                         `json:"rank"`
	Role           string                      `json:"role"`
	OK             bool                        `json:"ok"`
	Arch           string                      `json:"arch,omitempty"`
	GPUCount       int                         `json:"gpu_count,omitempty"`
	FreeMemory     uint64                      `json:"free_memory,omitempty"`
	FreeDisk       uint64                      `json:"free_disk,omitempty"`
	ImagePresent   bool                        `json:"image_present,omitempty"`
	ImageArch      string                      `json:"image_arch,omitempty"`
	HasRay         *bool                       `json:"has_ray,omitempty"`
	DirFingerprint string                      `json:"dir_fingerprint,omitempty"`
	DirFileCount   int                         `json:"dir_file_count,omitempty"`
	ResolvedPath   string                      `json:"resolved_path,omitempty"`
	Capabilities   *NodeCapabilities           `json:"capabilities,omitempty"`
	Checks         []DistributedPreflightCheck `json:"checks"`
}

// DistributedPreflightResponse is returned by POST /api/cluster/distributed-deployments/preflight.
type DistributedPreflightResponse struct {
	OK                 bool                             `json:"ok"`
	InterconnectKind   string                           `json:"interconnect_kind,omitempty"`
	SelectedRailSubnet string                           `json:"selected_rail_subnet,omitempty"`
	HeadInterconnectIP string                           `json:"head_interconnect_ip,omitempty"`
	ServePort          int                              `json:"serve_port,omitempty"`
	DistPort           int                              `json:"dist_port,omitempty"`
	Checks             []DistributedPreflightCheck      `json:"checks,omitempty"`
	Nodes              []DistributedPreflightNodeResult `json:"nodes"`
}

// DistributedNodePreflightRequest is sent to each node on POST /cluster/v1/distributed/preflight.
type DistributedNodePreflightRequest struct {
	DeploymentID   string                    `json:"deployment_id,omitempty"`
	Rank           int                       `json:"rank"`
	Role           string                    `json:"role"`
	Spec           DistributedDeploymentSpec `json:"spec"`
	ServePort      int                       `json:"serve_port,omitempty"`
	DistPort       int                       `json:"dist_port,omitempty"`
	CheckRay       bool                      `json:"check_ray,omitempty"`
	EstimatedBytes int64                     `json:"estimated_bytes,omitempty"`
}

// DistributedProbeTCPRequest controls the short-lived interconnect reachability probe.
type DistributedProbeTCPRequest struct {
	Mode       string `json:"mode"` // "listen" | "dial"
	BindIP     string `json:"bind_ip,omitempty"`
	TargetAddr string `json:"target_addr,omitempty"`
	Nonce      string `json:"nonce"`
	TimeoutMS  int    `json:"timeout_ms,omitempty"`
}

// DistributedProbeTCPResponse reports listen address or dial outcome.
type DistributedProbeTCPResponse struct {
	OK         bool   `json:"ok"`
	ListenAddr string `json:"listen_addr,omitempty"`
	LatencyMS  int64  `json:"latency_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

// DistributedLogsRequest queries container logs from one node over POST /cluster/v1/distributed/logs.
type DistributedLogsRequest struct {
	DeploymentID string `json:"deployment_id"`
	Tail         int    `json:"tail,omitempty"`
}

// DistributedNodeLog holds redacted logs collected from one node.
type DistributedNodeLog struct {
	NodeUUID  string   `json:"node_uuid"`
	NodeName  string   `json:"node_name,omitempty"`
	Role      string   `json:"role"`
	Rank      int      `json:"rank"`
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated,omitempty"`
	Error     string   `json:"error,omitempty"`
}

// DistributedLogsResponse is returned by GET /api/cluster/distributed-deployments/{id}/logs.
type DistributedLogsResponse struct {
	DeploymentID string               `json:"deployment_id"`
	Nodes        []DistributedNodeLog `json:"nodes"`
}

// DistributedCreateRequest wraps POST /api/cluster/distributed-deployments with
// optional transient credentials that are never persisted.
type DistributedCreateRequest struct {
	DistributedDeploymentSpec
	Desired        string                   `json:"desired,omitempty"` // "running" (default) | "stopped"
	RegistryAuth   *DistributedRegistryAuth `json:"registry_auth,omitempty"`
	ModelAuthToken string                   `json:"model_auth_token,omitempty"`
}

// DistributedStartRequest carries optional transient credentials for retrying a
// private-source deployment via POST /api/cluster/distributed-deployments/{id}/start.
type DistributedStartRequest struct {
	RegistryAuth   *DistributedRegistryAuth `json:"registry_auth,omitempty"`
	ModelAuthToken string                   `json:"model_auth_token,omitempty"`
}

// DistributedPublishRequest publishes or appends a ready distributed deployment
// into an AI Gateway ProviderPool.
type DistributedPublishRequest struct {
	ServiceModel string `json:"service_model"`
	PoolName     string `json:"pool_name,omitempty"`
	Weight       int    `json:"weight,omitempty"`
	Priority     int    `json:"priority,omitempty"`
}

// DistributedPublishResponse describes the created or merged ProviderPool.
type DistributedPublishResponse struct {
	PoolID       string `json:"pool_id"`
	PoolName     string `json:"pool_name"`
	ServiceModel string `json:"service_model"`
	Policy       string `json:"policy"`
	MemberCount  int    `json:"member_count"`
	Merged       bool   `json:"merged"`
	AlreadyAdded bool   `json:"already_added,omitempty"`
}

// DistributedDeploymentHost is an optional Host interface implemented by
// internal/server to register/unregister a Head container's loopback OpenAI
// engine under deployment/<id>, inspect model paths, and bridge AI Gateway
// publishing.
type DistributedDeploymentHost interface {
	StorageRoot() string
	ModelDir() string
	TempDir() string
	RegisterDistributedEngine(d DistributedAssignment, baseURL, servedModelName, apiKey string, runtimeErr func() error, onClose func() error) error
	UnregisterDistributedEngine(deploymentID, kind string) error
	DistributedEngineRunning(deploymentID, kind string) bool
	InspectDistributedDeployment(d DistributedAssignment) (ModelStatus, bool)
	PrepareRegistryModel(ctx context.Context, repo, artifactSource, revision, customBaseURL, authToken string, report func(completed, total, speed int64, detail string)) (string, error)
	ResolveLocalModelDir(repo, artifactSource string) (string, bool)
	PublishDistributedDeployment(d DistributedDeployment, req DistributedPublishRequest) (DistributedPublishResponse, error)
}

var (
	envKeyPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	dockerRefUnsafe = regexp.MustCompile(`[\s\r\n\x00;|&$` + "`" + `"'<>\\]`)
)

// forbiddenExtraArgs blocks user-supplied flags that would bypass Head loopback
// isolation, API key enforcement, or multi-node rank topology.
var forbiddenExtraArgs = map[string]bool{
	"--host":                         true,
	"-h":                             true,
	"--port":                         true,
	"-p":                             true,
	"--api-key":                      true,
	"--served-model-name":            true,
	"--distributed-executor-backend": true,
	"--nnodes":                       true,
	"--node-rank":                    true,
	"--master-addr":                  true,
	"--master-port":                  true,
	"--dist-init-addr":               true,
	"--headless":                     true,
	"--model-path":                   true,
	"--model":                        true,
	"--tensor-parallel-size":         true,
	"-tp":                            true,
	"--tp":                           true,
	"--tp-size":                      true,
	"--pipeline-parallel-size":       true,
	"-pp":                            true,
	"--pp":                           true,
	"--pp-size":                      true,
	"--gpu-memory-utilization":       true,
	"--mem-fraction-static":          true,
}

// forbiddenExtraEnvKeys prevents overriding internal auth keys or control vars.
var forbiddenExtraEnvKeys = map[string]bool{
	"VLLM_API_KEY":   true,
	"SGLANG_API_KEY": true,
	"CSGLITE_KEY":    true,
}

// NormalizeDistributedSpec applies defaults and normalizes fields in place.
func NormalizeDistributedSpec(spec *DistributedDeploymentSpec) {
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Engine = strings.ToLower(strings.TrimSpace(spec.Engine))
	spec.VLLMMode = strings.ToLower(strings.TrimSpace(spec.VLLMMode))
	if spec.VLLMMode == "" {
		spec.VLLMMode = "auto"
	}
	spec.Kind = strings.ToLower(strings.TrimSpace(spec.Kind))
	if spec.Kind == "" {
		spec.Kind = "chat"
	}
	if spec.TensorParallelSize <= 0 {
		spec.TensorParallelSize = max(1, len(spec.Nodes))
	}
	if spec.PipelineParallelSize <= 0 {
		spec.PipelineParallelSize = 1
	}
	if spec.ReadyTimeoutSeconds <= 0 {
		spec.ReadyTimeoutSeconds = defaultDistributedReadyTimeout
	}
	spec.ServedModelName = strings.TrimSpace(spec.ServedModelName)

	spec.Image.Ref = strings.TrimSpace(spec.Image.Ref)
	spec.Image.SourceType = strings.ToLower(strings.TrimSpace(spec.Image.SourceType))
	if spec.Image.SourceType == "" {
		spec.Image.SourceType = "registry"
	}
	spec.Image.ArchiveURL = strings.TrimSpace(spec.Image.ArchiveURL)
	spec.Image.SourceNodeUUID = strings.TrimSpace(spec.Image.SourceNodeUUID)
	spec.Image.PullPolicy = strings.ToLower(strings.TrimSpace(spec.Image.PullPolicy))
	if spec.Image.PullPolicy == "" {
		if spec.Image.SourceType == "local" {
			spec.Image.PullPolicy = "never"
		} else {
			spec.Image.PullPolicy = "if_not_present"
		}
	}

	spec.Model.SourceType = strings.ToLower(strings.TrimSpace(spec.Model.SourceType))
	if spec.Model.SourceType == "" {
		spec.Model.SourceType = "registry"
	}
	spec.Model.Repository = strings.Trim(strings.TrimSpace(spec.Model.Repository), "/")
	spec.Model.ArtifactSource = strings.ToLower(strings.TrimSpace(spec.Model.ArtifactSource))
	if spec.Model.ArtifactSource == "" && (spec.Model.SourceType == "registry" || spec.Model.SourceType == "peer") {
		spec.Model.ArtifactSource = "opencsg"
	}
	spec.Model.Revision = strings.TrimSpace(spec.Model.Revision)
	spec.Model.CustomBaseURL = strings.TrimRight(strings.TrimSpace(spec.Model.CustomBaseURL), "/")
	spec.Model.ArchiveURL = strings.TrimSpace(spec.Model.ArchiveURL)
	spec.Model.SourceNodeUUID = strings.TrimSpace(spec.Model.SourceNodeUUID)
	spec.Model.LocalPath = strings.TrimSpace(spec.Model.LocalPath)

	for i := range spec.Nodes {
		spec.Nodes[i].NodeUUID = strings.TrimSpace(spec.Nodes[i].NodeUUID)
		spec.Nodes[i].Rank = i
		spec.Nodes[i].InterconnectIP = strings.TrimSpace(spec.Nodes[i].InterconnectIP)
	}
}

// ValidateDistributedSpec validates all user-controllable fields before
// preflight or persistence.
func ValidateDistributedSpec(spec DistributedDeploymentSpec) error {
	if spec.Name == "" {
		return errors.New("deployment name is required")
	}
	if len(spec.Name) > 128 || strings.ContainsAny(spec.Name, "\r\n\x00") {
		return errors.New("deployment name is invalid")
	}
	switch spec.Engine {
	case "vllm", "sglang":
	default:
		return errors.New("engine must be vllm or sglang")
	}
	switch spec.VLLMMode {
	case "", "auto", "ray", "headless":
	default:
		return errors.New("vllm_mode must be auto, ray, or headless")
	}
	switch spec.Kind {
	case "chat", "embedding":
	default:
		return errors.New("kind must be chat or embedding")
	}
	if len(spec.Nodes) == 0 {
		return errors.New("at least one node is required")
	}
	seenNodes := make(map[string]bool, len(spec.Nodes))
	for i, n := range spec.Nodes {
		if n.NodeUUID == "" {
			return fmt.Errorf("nodes[%d].node_uuid is required", i)
		}
		if seenNodes[n.NodeUUID] {
			return fmt.Errorf("duplicate node_uuid %s in deployment", shortUUID(n.NodeUUID))
		}
		seenNodes[n.NodeUUID] = true
		if n.InterconnectIP != "" && net.ParseIP(n.InterconnectIP) == nil {
			return fmt.Errorf("nodes[%d].interconnect_ip %q is not a valid IP address", i, n.InterconnectIP)
		}
	}
	if spec.TensorParallelSize < 1 {
		return errors.New("tensor_parallel_size must be >= 1")
	}
	if spec.PipelineParallelSize < 1 {
		return errors.New("pipeline_parallel_size must be >= 1")
	}
	if spec.GPUMemoryUtilization != 0 && (spec.GPUMemoryUtilization < 0.05 || spec.GPUMemoryUtilization > 0.98) {
		return errors.New("gpu_memory_utilization must be between 0.05 and 0.98")
	}
	if spec.ServePort < 0 || spec.ServePort > 65535 {
		return errors.New("serve_port must be 0 or 1..65535")
	}
	if spec.DistPort < 0 || spec.DistPort > 65535 {
		return errors.New("dist_port must be 0 or 1..65535")
	}
	if spec.ReadyTimeoutSeconds < minDistributedReadyTimeout || spec.ReadyTimeoutSeconds > maxDistributedReadyTimeout {
		return fmt.Errorf("ready_timeout_seconds must be between %d and %d", minDistributedReadyTimeout, maxDistributedReadyTimeout)
	}
	if spec.ServedModelName != "" && strings.ContainsAny(spec.ServedModelName, " \t\r\n\x00") {
		return errors.New("served_model_name cannot contain whitespace or control characters")
	}

	// Validate image spec
	if spec.Image.Ref == "" || dockerRefUnsafe.MatchString(spec.Image.Ref) || strings.HasPrefix(spec.Image.Ref, "-") {
		return errors.New("image.ref is required and must be a valid Docker image reference")
	}
	switch spec.Image.SourceType {
	case "registry", "local":
	case "http_archive":
		if err := ValidateHTTPURL(spec.Image.ArchiveURL); err != nil {
			return fmt.Errorf("image.archive_url: %w", err)
		}
	case "peer":
		// SourceNodeUUID is optional; if empty, orchestrator picks an online holder.
	default:
		return errors.New("image.source_type must be registry, http_archive, peer, or local")
	}
	switch spec.Image.PullPolicy {
	case "if_not_present", "always", "never":
	default:
		return errors.New("image.pull_policy must be if_not_present, always, or never")
	}

	// Validate model spec
	switch spec.Model.SourceType {
	case "registry":
		if !isValidRepoID(spec.Model.Repository) {
			return errors.New("model.repository must be namespace/name")
		}
	case "custom_url":
		hasBase := spec.Model.CustomBaseURL != ""
		hasArchive := spec.Model.ArchiveURL != ""
		if !hasBase && !hasArchive {
			return errors.New("model.custom_base_url or model.archive_url is required for custom_url source")
		}
		if hasBase {
			if err := ValidateHTTPURL(spec.Model.CustomBaseURL); err != nil {
				return fmt.Errorf("model.custom_base_url: %w", err)
			}
			if !isValidRepoID(spec.Model.Repository) {
				return errors.New("model.repository (namespace/name) is required with model.custom_base_url")
			}
		}
		if hasArchive {
			if err := ValidateHTTPURL(spec.Model.ArchiveURL); err != nil {
				return fmt.Errorf("model.archive_url: %w", err)
			}
		}
	case "peer":
		if !isValidRepoID(spec.Model.Repository) {
			return errors.New("model.repository (namespace/name) is required for peer model source")
		}
	case "local_path":
		if !isAbsTargetPath(spec.Model.LocalPath) {
			return errors.New("model.local_path must be an absolute path")
		}
		if strings.ContainsAny(spec.Model.LocalPath, "\r\n\x00") {
			return errors.New("model.local_path contains invalid characters")
		}
	default:
		return errors.New("model.source_type must be registry, custom_url, peer, or local_path")
	}

	if err := ValidateExtraEnv(spec.ExtraEnv); err != nil {
		return err
	}
	if err := ValidateExtraArgs(spec.ExtraArgs); err != nil {
		return err
	}
	return nil
}

func isValidRepoID(repo string) bool {
	parts := strings.Split(strings.Trim(repo, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, p := range parts {
		if p == "." || p == ".." || strings.ContainsAny(p, " \t\r\n\x00\\") {
			return false
		}
	}
	return true
}

// ValidateHTTPURL enforces http:// or https:// scheme with a non-empty host.
func ValidateHTTPURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("must be a valid HTTP(S) URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported URL scheme %q (only http and https are allowed)", u.Scheme)
	}
	return nil
}

// ValidateExtraEnv checks environment variable names and values for safety.
func ValidateExtraEnv(env map[string]string) error {
	for k, v := range env {
		if !envKeyPattern.MatchString(k) {
			return fmt.Errorf("invalid extra_env key %q", k)
		}
		if forbiddenExtraEnvKeys[strings.ToUpper(k)] || strings.HasPrefix(strings.ToUpper(k), "CSGLITE_") {
			return fmt.Errorf("extra_env key %q is reserved", k)
		}
		if strings.ContainsAny(v, "\r\n\x00") {
			return fmt.Errorf("extra_env %q contains invalid control characters", k)
		}
	}
	return nil
}

// ValidateExtraArgs rejects empty/control-char args and flags that would
// override security-critical or topology-critical engine arguments.
func ValidateExtraArgs(args []string) error {
	for _, raw := range args {
		if strings.ContainsAny(raw, "\r\n\x00") {
			return errors.New("extra_args cannot contain newline or NUL characters")
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return errors.New("extra_args cannot contain empty entries")
		}
		flagName := trimmed
		if eq := strings.IndexByte(flagName, '='); eq > 0 {
			flagName = flagName[:eq]
		}
		if forbiddenExtraArgs[strings.ToLower(flagName)] {
			return fmt.Errorf("extra_args flag %q is managed by CSGLite and cannot be overridden", flagName)
		}
	}
	return nil
}

// ParseEnvLines parses KEY=VALUE lines (ignoring empty lines and # comments),
// suitable for CLI and UI environment editors.
func ParseEnvLines(text string) (map[string]string, error) {
	out := map[string]string{}
	for idx, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", idx+1)
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.TrimSpace(line[eq+1:])
		out[k] = v
	}
	if err := ValidateExtraEnv(out); err != nil {
		return nil, err
	}
	return out, nil
}

// isAbsTargetPath reports whether p is an absolute path on either the local OS
// or a POSIX worker host (leading '/'). Controllers running on Windows
// routinely deploy local_path specs targeting Linux workers (e.g. "/models/qwen");
// the target worker still enforces host-native filepath.IsAbs and symlink-aware
// whitelist containment in ResolveWhitelistedModelDir.
func isAbsTargetPath(p string) bool {
	if p == "" {
		return false
	}
	return filepath.IsAbs(p) || strings.HasPrefix(p, "/")
}

// AllowedDockerModelRoots returns the host-local directory whitelist permitted
// for local_path container mounts: configured modelDir plus any absolute
// directories listed in CSGHUB_LITE_DOCKER_MODEL_DIRS.
func AllowedDockerModelRoots(modelDir string, envValue string) []string {
	var roots []string
	seen := map[string]bool{}
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		clean := filepath.Clean(dir)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			clean = resolved
		}
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	add(modelDir)
	for _, entry := range filepath.SplitList(envValue) {
		add(entry)
	}
	return roots
}

// ResolveWhitelistedModelDir validates that targetPath exists, is a readable
// directory, and its fully symlink-resolved real path lies within one of the
// host-local whitelisted roots (preventing .. and symlink escape attacks).
func ResolveWhitelistedModelDir(targetPath string, allowedRoots []string) (string, error) {
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" || !filepath.IsAbs(targetPath) {
		return "", errors.New("local_path must be an absolute directory path")
	}
	if len(allowedRoots) == 0 {
		return "", errors.New("no allowed local model directories are configured on this node")
	}
	clean := filepath.Clean(targetPath)
	realTarget, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("local_path is not accessible: %w", err)
	}
	info, err := os.Stat(realTarget)
	if err != nil {
		return "", fmt.Errorf("local_path cannot be inspected: %w", err)
	}
	if !info.IsDir() {
		return "", errors.New("local_path must be a directory")
	}
	for _, root := range allowedRoots {
		realRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			realRoot = filepath.Clean(root)
		}
		rel, err := filepath.Rel(realRoot, realTarget)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return realTarget, nil
		}
	}
	return "", fmt.Errorf("local_path %q is outside allowed node model directories (set %s on the node to authorize additional directories)", targetPath, EnvDockerModelDirs)
}

// ComputeModelDirFingerprint produces a fast, deterministic fingerprint of a
// model directory without reading multi-hundred-GB weight tensors: it hashes
// config.json, model.safetensors.index.json (if present), and the sorted list
// of (relative path, size) pairs for all model weight and metadata files.
func ComputeModelDirFingerprint(dir string) (fingerprint string, fileCount int, err error) {
	h := sha256.New()
	type fileMeta struct {
		rel  string
		size int64
	}
	var entries []fileMeta
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || strings.HasSuffix(d.Name(), ".part") || strings.HasSuffix(d.Name(), ".tmp") {
			return nil
		}
		info, statErr := d.Info()
		if statErr != nil {
			return statErr
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return relErr
		}
		entries = append(entries, fileMeta{rel: filepath.ToSlash(rel), size: info.Size()})
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if len(entries) == 0 {
		return "", 0, errors.New("model directory contains no files")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].rel < entries[j].rel })
	for _, e := range entries {
		_, _ = fmt.Fprintf(h, "%s:%d\n", e.rel, e.size)
	}
	// Hash key small JSON metadata files in full to catch config mismatches.
	for _, keyFile := range []string{"config.json", "model.safetensors.index.json", "tokenizer_config.json"} {
		full := filepath.Join(dir, keyFile)
		if f, openErr := os.Open(full); openErr == nil {
			_, _ = fmt.Fprintf(h, "meta:%s:", keyFile)
			_, _ = io.Copy(h, io.LimitReader(f, 16<<20))
			_ = f.Close()
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:24], len(entries), nil
}

// ClassifyContainerFatalLog detects explicit fatal container/GPU/NCCL errors
// while deliberately NOT matching bare "OOM" (which appears in normal vLLM
// informational tips like "If OOM'ed, try reducing max_model_len").
func ClassifyContainerFatalLog(line string) string {
	if strings.TrimSpace(line) == "" {
		return ""
	}
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "oomkilled"):
		return "container killed by OOM (OOMKilled)"
	case strings.Contains(lower, "cuda out of memory"):
		return "CUDA out of memory"
	case strings.Contains(lower, "cudaerrorlaunchfailure"):
		return "GPU kernel launch failure (cudaErrorLaunchFailure)"
	case strings.Contains(lower, "xid 43") || strings.Contains(lower, "xid (") && strings.Contains(lower, ": 43"):
		return "GPU fatal error (NVRM Xid 43)"
	case strings.Contains(lower, "xid 31") || strings.Contains(lower, "xid (") && strings.Contains(lower, ": 31"):
		return "GPU memory page fault (NVRM Xid 31)"
	case strings.Contains(lower, "nccl error") || strings.Contains(lower, "nccl unhandled") || strings.Contains(lower, "nccl internal error"):
		return "NCCL distributed communication error"
	case strings.Contains(lower, "runtimeerror: engine core initialization failed"):
		return "inference engine core initialization failed"
	default:
		return ""
	}
}

// RedactSecrets replaces any occurrence of non-empty secret strings with
// "[REDACTED]" so internal API keys or transient tokens never appear in logs.
func RedactSecrets(text string, secrets ...string) string {
	out := text
	for _, s := range secrets {
		if s == "" {
			continue
		}
		out = strings.ReplaceAll(out, s, "[REDACTED]")
	}
	return out
}
