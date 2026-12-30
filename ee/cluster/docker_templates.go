// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Fixed constant POSIX shell bootstrap scripts. All dynamic arguments are passed
// exclusively as positional parameters ("$@") — never string-interpolated — to
// eliminate shell injection and keep InternalAPIKey out of `docker inspect`.
const (
	// headSecretBootstrap reads and immediately unlinks the one-time API key
	// file, exports VLLM_API_KEY and SGLANG_API_KEY, then execs "$@".
	headSecretBootstrap = `set -eu
CSGLITE_KEY="$(cat /run/csglite-secret/key)"
rm -f /run/csglite-secret/key
export VLLM_API_KEY="$CSGLITE_KEY"
export SGLANG_API_KEY="$CSGLITE_KEY"
exec "$@"`

	// sglangHeadSecretBootstrap additionally passes --api-key "$CSGLITE_KEY"
	// for SGLang images that read CLI flags rather than SGLANG_API_KEY.
	sglangHeadSecretBootstrap = `set -eu
CSGLITE_KEY="$(cat /run/csglite-secret/key)"
rm -f /run/csglite-secret/key
export SGLANG_API_KEY="$CSGLITE_KEY"
exec "$@" --api-key "$CSGLITE_KEY"`

	// vllmRayHeadBootstrap starts Ray head with explicit non-colliding ports
	// (dashboard disabled), waits for the expected node count, then execs vllm.
	// Positional args: $1=nodeIP $2=distPort $3=nodeMgrPort $4=objMgrPort
	// $5=minWorkerPort $6=maxWorkerPort $7=expectedNodes $8..=vllm command...
	vllmRayHeadBootstrap = `set -eu
CSGLITE_KEY="$(cat /run/csglite-secret/key)"
rm -f /run/csglite-secret/key
export VLLM_API_KEY="$CSGLITE_KEY"
NODE_IP="$1"
DIST_PORT="$2"
NODE_MGR_PORT="$3"
OBJ_MGR_PORT="$4"
MIN_W_PORT="$5"
MAX_W_PORT="$6"
EXPECT_NODES="$7"
shift 7
ray start --head --node-ip-address="$NODE_IP" --port="$DIST_PORT" \
  --node-manager-port="$NODE_MGR_PORT" --object-manager-port="$OBJ_MGR_PORT" \
  --min-worker-port="$MIN_W_PORT" --max-worker-port="$MAX_W_PORT" \
  --include-dashboard=false --disable-usage-stats
export RAY_ADDRESS="$NODE_IP:$DIST_PORT"
i=0
ACTIVE=0
while [ "$i" -lt 120 ]; do
  ACTIVE="$(ray status --address="$RAY_ADDRESS" 2>/dev/null | awk '/(Active|Healthy):/{flag=1;next}/^(Pending|Recent|Resources|Demands):/{flag=0}flag && /node_/{c++}END{print c+0}')"
  if [ "${ACTIVE:-0}" -ge "$EXPECT_NODES" ]; then
    break
  fi
  i=$((i+1))
  sleep 2
done
if [ "${ACTIVE:-0}" -lt "$EXPECT_NODES" ]; then
  echo "ERROR: timed out waiting for $EXPECT_NODES Ray nodes on $RAY_ADDRESS (active=${ACTIVE:-0})" >&2
  exit 1
fi
exec "$@"`

	// vllmRayWorkerBootstrap joins the Ray head in blocking foreground mode.
	// Positional args: $1=headAddr $2=nodeIP $3=nodeMgrPort $4=objMgrPort $5=minWorkerPort $6=maxWorkerPort
	vllmRayWorkerBootstrap = `set -eu
exec ray start --address="$1" --node-ip-address="$2" \
  --node-manager-port="$3" --object-manager-port="$4" \
  --min-worker-port="$5" --max-worker-port="$6" \
  --disable-usage-stats --block`
)

// ContainerBuildOptions collects all host-local inputs needed to build a
// ContainerRunSpec for one node (Head or Worker).
type ContainerBuildOptions struct {
	Assignment     DistributedAssignment
	ModelHostDir   string
	CacheHostDir   string
	InternalAPIKey string
	Capabilities   *NodeCapabilities
	OS             string // defaults to runtime.GOOS
}

// BuildContainerRunSpec constructs a least-privilege, injection-safe
// ContainerRunSpec for vLLM (single / Ray / headless) or SGLang (single / multi-node).
func BuildContainerRunSpec(opts ContainerBuildOptions) (ContainerRunSpec, error) {
	a := opts.Assignment
	spec := a.Spec
	plan := a.Plan
	goos := opts.OS
	if goos == "" {
		goos = runtime.GOOS
	}
	if strings.TrimSpace(opts.ModelHostDir) == "" {
		return ContainerRunSpec{}, fmt.Errorf("model host directory is required")
	}
	if strings.TrimSpace(opts.CacheHostDir) == "" {
		return ContainerRunSpec{}, fmt.Errorf("cache host directory is required")
	}
	isHead := a.Role == "head"
	if isHead && strings.TrimSpace(opts.InternalAPIKey) == "" {
		return ContainerRunSpec{}, fmt.Errorf("head container requires an ephemeral internal API key")
	}

	servedName := strings.TrimSpace(spec.ServedModelName)
	if servedName == "" {
		servedName = DeploymentModelPrefix + a.ID
	}

	env := buildContainerEnv(a, opts.Capabilities)
	mounts := []ContainerMount{
		{Source: opts.ModelHostDir, Target: "/models", ReadOnly: true},
		{Source: opts.CacheHostDir, Target: "/csglite-cache", ReadOnly: false},
	}

	run := ContainerRunSpec{
		Name:   distributedContainerName(a.ID, a.Rank),
		Image:  spec.Image.Ref,
		Labels: distributedContainerLabels(a),
		Env:    env,
		Mounts: mounts,
		IPCMode: func() string {
			if goos == "linux" {
				return "host"
			}
			return ""
		}(),
		NetworkHost: goos == "linux",
		Privileged:  spec.Privileged,
	}
	if !run.NetworkHost && isHead && plan.ServePort > 0 {
		// Non-Linux Docker Desktop fallback (local mock integration tests).
		p := strconv.Itoa(plan.ServePort)
		run.PortMap = []string{fmt.Sprintf("127.0.0.1:%s:%s", p, p)}
	}

	applyDeviceFlags(&run, opts.Capabilities, plan, goos)

	if isHead {
		run.SecretKey = opts.InternalAPIKey
	}

	nNodes := len(spec.Nodes)
	switch spec.Engine {
	case "sglang":
		buildSGLangCommand(&run, a, servedName, nNodes, isHead)
	case "vllm":
		buildVLLMCommand(&run, a, servedName, nNodes, isHead)
	default:
		return ContainerRunSpec{}, fmt.Errorf("unsupported engine %q", spec.Engine)
	}

	return run, nil
}

func distributedContainerName(deploymentID string, rank int) string {
	short := deploymentID
	if len(short) > 12 {
		short = short[:12]
	}
	return fmt.Sprintf("csglite-dist-%s-r%d", short, rank)
}

func distributedContainerLabels(a DistributedAssignment) map[string]string {
	return map[string]string{
		LabelManaged:      "true",
		LabelDeploymentID: a.ID,
		LabelGeneration:   strconv.FormatUint(a.Generation, 10),
		LabelRole:         a.Role,
		LabelRank:         strconv.Itoa(a.Rank),
		LabelController:   a.ControllerUUID,
	}
}

func applyDeviceFlags(run *ContainerRunSpec, caps *NodeCapabilities, plan DistributedRuntimePlan, goos string) {
	if goos != "linux" || caps == nil {
		return
	}
	if caps.Docker.NVIDIAReady() {
		if caps.Docker.NVIDIARuntime || caps.Docker.NVIDIAToolkit {
			run.GPUs = "all"
		} else if caps.Docker.NVIDIACDI {
			run.Devices = append(run.Devices, "nvidia.com/gpu=all")
		}
	} else if caps.Docker.ROCMAvailable {
		run.Devices = append(run.Devices, "/dev/kfd", "/dev/dri")
		run.GroupAdd = append(run.GroupAdd, "video")
	}
	if plan.InterconnectKind == "roce" || plan.InterconnectKind == "infiniband" {
		if caps.Network.RDMAReady() {
			run.Devices = append(run.Devices, "/dev/infiniband")
			run.CapAdd = append(run.CapAdd, "IPC_LOCK")
			run.Ulimits = append(run.Ulimits, "memlock=-1")
		}
	}
}

// buildContainerEnv computes generic cache, interconnect, and UMA defaults,
// never hardcoding NCCL_IB_GID_INDEX, and applies Spec.ExtraEnv overrides last.
func buildContainerEnv(a DistributedAssignment, caps *NodeCapabilities) map[string]string {
	env := map[string]string{
		"XDG_CACHE_HOME":          "/csglite-cache/xdg",
		"VLLM_CACHE_ROOT":         "/csglite-cache/vllm",
		"TRITON_CACHE_DIR":        "/csglite-cache/triton",
		"TORCHINDUCTOR_CACHE_DIR": "/csglite-cache/inductor",
		"CUDA_CACHE_PATH":         "/csglite-cache/cuda",
	}

	plan := a.Plan
	if len(a.Spec.Nodes) > 1 {
		if plan.NodeInterconnectIP != "" {
			env["VLLM_HOST_IP"] = plan.NodeInterconnectIP
			env["RAY_NODE_IP_ADDRESS"] = plan.NodeInterconnectIP
		}
		ifaces := strings.Join(plan.SocketIfaces, ",")
		if ifaces == "" {
			ifaces = plan.PrimaryIface
		}
		if ifaces != "" {
			env["NCCL_SOCKET_IFNAME"] = ifaces
		}
		if plan.PrimaryIface != "" {
			env["GLOO_SOCKET_IFNAME"] = plan.PrimaryIface
			env["TP_SOCKET_IFNAME"] = plan.PrimaryIface
		}
		switch plan.InterconnectKind {
		case "roce", "infiniband":
			env["NCCL_IB_DISABLE"] = "0"
			if len(plan.ActiveHCAs) > 0 {
				env["NCCL_IB_HCA"] = strings.Join(plan.ActiveHCAs, ",")
			}
			if plan.InterconnectKind == "roce" {
				// Never inject NCCL_IB_GID_INDEX: GID indices are asymmetric across HCAs/nodes.
				env["NCCL_IB_ROCE_VERSION_NUM"] = "2"
				env["NCCL_IB_ADDR_FAMILY"] = "AF_INET"
			}
		default:
			env["NCCL_IB_DISABLE"] = "1"
		}
	}

	// Generic UMA protection defaults (GB10, Jetson, Orin, Thor, etc.),
	// fully overridable by Spec.ExtraEnv.
	if caps != nil && caps.OSBaseline.GPUUnifiedMemory {
		env["NCCL_NET_GDR_LEVEL"] = "0"
		env["NCCL_DMABUF_ENABLE"] = "0"
		env["NCCL_P2P_DISABLE"] = "1"
		env["NCCL_SHM_DISABLE"] = "1"
		env["RAY_memory_monitor_refresh_ms"] = "0"
	}

	for k, v := range a.Spec.ExtraEnv {
		env[k] = v
	}
	return env
}

func buildSGLangCommand(run *ContainerRunSpec, a DistributedAssignment, servedName string, nNodes int, isHead bool) {
	spec := a.Spec
	plan := a.Plan
	port := plan.ServePort
	if !isHead {
		port = plan.WorkerDummyPort
		if port <= 0 {
			port = plan.ServePort + 1 + a.Rank
		}
	}
	base := []string{
		"python3", "-m", "sglang.launch_server",
		"--model-path", "/models",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--tp-size", strconv.Itoa(spec.TensorParallelSize),
	}
	if isHead {
		base = append(base, "--served-model-name", servedName)
	}
	if spec.PipelineParallelSize > 1 {
		base = append(base, "--pp-size", strconv.Itoa(spec.PipelineParallelSize))
	}
	if spec.GPUMemoryUtilization > 0 {
		base = append(base, "--mem-fraction-static", strconv.FormatFloat(spec.GPUMemoryUtilization, 'f', 3, 64))
	}
	if spec.Kind == "embedding" {
		base = append(base, "--is-embedding")
	}
	if nNodes > 1 {
		base = append(base,
			"--nnodes", strconv.Itoa(nNodes),
			"--node-rank", strconv.Itoa(a.Rank),
			"--dist-init-addr", fmt.Sprintf("%s:%d", plan.HeadInterconnectIP, plan.DistPort),
		)
	}
	base = append(base, spec.ExtraArgs...)

	if isHead {
		run.Entrypoint = "/bin/sh"
		run.Cmd = append([]string{"-c", sglangHeadSecretBootstrap, "_"}, base...)
	} else {
		run.Entrypoint = base[0]
		run.Cmd = base[1:]
	}
}

func buildVLLMCommand(run *ContainerRunSpec, a DistributedAssignment, servedName string, nNodes int, isHead bool) {
	spec := a.Spec
	plan := a.Plan
	mode := spec.EffectiveVLLMMode()

	if nNodes <= 1 {
		base := []string{
			"vllm", "serve", "/models",
			"--served-model-name", servedName,
			"--host", "127.0.0.1",
			"--port", strconv.Itoa(plan.ServePort),
			"--tensor-parallel-size", strconv.Itoa(spec.TensorParallelSize),
		}
		if spec.PipelineParallelSize > 1 {
			base = append(base, "--pipeline-parallel-size", strconv.Itoa(spec.PipelineParallelSize))
		}
		if spec.GPUMemoryUtilization > 0 {
			base = append(base, "--gpu-memory-utilization", strconv.FormatFloat(spec.GPUMemoryUtilization, 'f', 3, 64))
		}
		base = append(base, spec.ExtraArgs...)
		run.Entrypoint = "/bin/sh"
		run.Cmd = append([]string{"-c", headSecretBootstrap, "_"}, base...)
		return
	}

	if mode == "ray" {
		distPort := plan.DistPort
		nodeMgrPort := distPort + 1
		objMgrPort := distPort + 2
		minWPort := distPort + 10
		maxWPort := distPort + 99
		run.Entrypoint = "/bin/sh"
		if isHead {
			vllmCmd := []string{
				"vllm", "serve", "/models",
				"--distributed-executor-backend", "ray",
				"--served-model-name", servedName,
				"--host", "127.0.0.1",
				"--port", strconv.Itoa(plan.ServePort),
				"--tensor-parallel-size", strconv.Itoa(spec.TensorParallelSize),
			}
			if spec.PipelineParallelSize > 1 {
				vllmCmd = append(vllmCmd, "--pipeline-parallel-size", strconv.Itoa(spec.PipelineParallelSize))
			}
			if spec.GPUMemoryUtilization > 0 {
				vllmCmd = append(vllmCmd, "--gpu-memory-utilization", strconv.FormatFloat(spec.GPUMemoryUtilization, 'f', 3, 64))
			}
			vllmCmd = append(vllmCmd, spec.ExtraArgs...)
			cmd := []string{
				"-c", vllmRayHeadBootstrap, "_",
				plan.NodeInterconnectIP,
				strconv.Itoa(distPort),
				strconv.Itoa(nodeMgrPort),
				strconv.Itoa(objMgrPort),
				strconv.Itoa(minWPort),
				strconv.Itoa(maxWPort),
				strconv.Itoa(nNodes),
			}
			run.Cmd = append(cmd, vllmCmd...)
		} else {
			run.Cmd = []string{
				"-c", vllmRayWorkerBootstrap, "_",
				fmt.Sprintf("%s:%d", plan.HeadInterconnectIP, distPort),
				plan.NodeInterconnectIP,
				strconv.Itoa(nodeMgrPort),
				strconv.Itoa(objMgrPort),
				strconv.Itoa(minWPort),
				strconv.Itoa(maxWPort),
			}
		}
		return
	}

	// Multi-node vLLM headless (no Ray) mode.
	base := []string{
		"vllm", "serve", "/models",
		"--nnodes", strconv.Itoa(nNodes),
		"--node-rank", strconv.Itoa(a.Rank),
		"--master-addr", plan.HeadInterconnectIP,
		"--master-port", strconv.Itoa(plan.DistPort),
		"--tensor-parallel-size", strconv.Itoa(spec.TensorParallelSize),
	}
	if spec.PipelineParallelSize > 1 {
		base = append(base, "--pipeline-parallel-size", strconv.Itoa(spec.PipelineParallelSize))
	}
	if spec.GPUMemoryUtilization > 0 {
		base = append(base, "--gpu-memory-utilization", strconv.FormatFloat(spec.GPUMemoryUtilization, 'f', 3, 64))
	}
	if isHead {
		base = append(base,
			"--served-model-name", servedName,
			"--host", "127.0.0.1",
			"--port", strconv.Itoa(plan.ServePort),
		)
		base = append(base, spec.ExtraArgs...)
		run.Entrypoint = "/bin/sh"
		run.Cmd = append([]string{"-c", headSecretBootstrap, "_"}, base...)
	} else {
		base = append(base, "--headless")
		base = append(base, spec.ExtraArgs...)
		run.Entrypoint = base[0]
		run.Cmd = base[1:]
	}
}

// DistributedCacheDir returns the canonical per-deployment container cache
// directory under <storage-root>/runtimes/docker-cache/<deployment-id>.
func DistributedCacheDir(storageRoot, deploymentID string) string {
	return filepath.Join(storageRoot, "runtimes", "docker-cache", deploymentID)
}

// DistributedLogFile returns the canonical per-deployment log file under
// <storage-root>/logs/distributed-<deployment-id>.log.
func DistributedLogFile(storageRoot, deploymentID string) string {
	return filepath.Join(storageRoot, "logs", "distributed-"+deploymentID+".log")
}
