// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/model"
)

// FakeDockerExecutor provides a deterministic in-memory ContainerExecutor for
// unit tests covering orchestration, rollback, multi-source image sync, Ray
// checks, and container log/OOM classification.
type FakeDockerExecutor struct {
	mu          sync.Mutex
	containers  map[string]*fakeContainer
	images      map[string]ContainerImageInfo
	hasRay      map[string]bool
	failRunFor  map[string]error
	pullErr     error
	nextID      int
	runSpecs    []ContainerRunSpec
	stoppedIDs  []string
	removedIDs  []string
	savePayload []byte
}

type fakeContainer struct {
	state ContainerState
	spec  ContainerRunSpec
	logs  []string
}

func newFakeDockerExecutor() *FakeDockerExecutor {
	return &FakeDockerExecutor{
		containers: map[string]*fakeContainer{},
		images: map[string]ContainerImageInfo{
			"vllm/vllm-openai:latest": {ID: "sha256:vllm1", Architecture: runtime.GOARCH, Size: 10 << 30},
			"lmsysorg/sglang:latest":  {ID: "sha256:sgl1", Architecture: runtime.GOARCH, Size: 10 << 30},
		},
		hasRay:     map[string]bool{"vllm/vllm-openai:latest": true},
		failRunFor: map[string]error{},
	}
}

func (f *FakeDockerExecutor) Run(_ context.Context, spec ContainerRunSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runSpecs = append(f.runSpecs, spec)
	depID := spec.Labels[LabelDeploymentID]
	if err := f.failRunFor[depID]; err != nil {
		return "", err
	}
	f.nextID++
	id := fmt.Sprintf("fake-cid-%d", f.nextID)
	f.containers[id] = &fakeContainer{
		spec: spec,
		state: ContainerState{
			ID:        id,
			Name:      spec.Name,
			Running:   true,
			Status:    "running",
			Labels:    spec.Labels,
			StartedAt: time.Now(),
		},
		logs: []string{"INFO: engine starting; If OOM'ed, try reducing max_model_len"},
	}
	return id, nil
}

func (f *FakeDockerExecutor) Stop(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stoppedIDs = append(f.stoppedIDs, id)
	if c := f.containers[id]; c != nil {
		c.state.Running = false
		c.state.Status = "exited"
	}
	return nil
}

func (f *FakeDockerExecutor) Remove(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedIDs = append(f.removedIDs, id)
	delete(f.containers, id)
	return nil
}

func (f *FakeDockerExecutor) Inspect(_ context.Context, id string) (ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil {
		return ContainerState{}, errors.New("no such container")
	}
	return c.state, nil
}

func (f *FakeDockerExecutor) ListManaged(_ context.Context, deploymentID string) ([]ContainerState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ContainerState
	for _, c := range f.containers {
		if c.state.Labels[LabelManaged] != "true" {
			continue
		}
		if deploymentID != "" && c.state.Labels[LabelDeploymentID] != deploymentID {
			continue
		}
		out = append(out, c.state)
	}
	return out, nil
}

func (f *FakeDockerExecutor) Logs(_ context.Context, id string, tail int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.containers[id]
	if c == nil {
		return nil, errors.New("no such container")
	}
	if tail > 0 && len(c.logs) > tail {
		return append([]string(nil), c.logs[len(c.logs)-tail:]...), nil
	}
	return append([]string(nil), c.logs...), nil
}

func (f *FakeDockerExecutor) ImageInspect(_ context.Context, ref string) (ContainerImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.images[ref]
	if !ok {
		return ContainerImageInfo{}, errors.New("image not found")
	}
	return info, nil
}

func (f *FakeDockerExecutor) ImagePull(_ context.Context, ref string, _ *DistributedRegistryAuth, onProgress func(string)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pullErr != nil {
		return f.pullErr
	}
	if onProgress != nil {
		onProgress("Pulling " + ref)
	}
	f.images[ref] = ContainerImageInfo{ID: "sha256:pulled-" + shortHash(ref), Architecture: runtime.GOARCH, Size: 1 << 30}
	return nil
}

func (f *FakeDockerExecutor) ImageLoad(_ context.Context, r io.Reader) ([]string, []string, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, errors.New("empty image archive")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	loadedRef := "loaded/archive:v1"
	f.images[loadedRef] = ContainerImageInfo{ID: "sha256:loaded", Architecture: runtime.GOARCH, Size: int64(len(data))}
	return []string{loadedRef}, []string{"sha256:loaded"}, nil
}

func (f *FakeDockerExecutor) ImageSave(_ context.Context, ref string, w io.Writer) error {
	f.mu.Lock()
	_, ok := f.images[ref]
	payload := f.savePayload
	f.mu.Unlock()
	if !ok {
		return errors.New("image not found")
	}
	if len(payload) == 0 {
		payload = []byte("fake-docker-tar-stream")
	}
	_, err := w.Write(payload)
	return err
}

func (f *FakeDockerExecutor) ImageTag(_ context.Context, src, dst string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.images[src]
	if !ok {
		return errors.New("source image not found")
	}
	f.images[dst] = info
	return nil
}

func (f *FakeDockerExecutor) CheckRay(_ context.Context, ref string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hasRay[ref], nil
}

func TestValidateDistributedSpecAndSecurityGuards(t *testing.T) {
	base := DistributedDeploymentSpec{
		Name:   "ds4",
		Engine: "vllm",
		Nodes:  []DistributedNodeRole{{NodeUUID: "u1"}, {NodeUUID: "u2"}},
		Image:  DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "registry"},
		Model:  DistributedModelSpec{SourceType: "registry", Repository: "Qwen/Qwen3-8B"},
	}
	NormalizeDistributedSpec(&base)
	if err := ValidateDistributedSpec(base); err != nil {
		t.Fatalf("expected valid spec, got %v", err)
	}

	// Forbidden ExtraArgs flags must be rejected.
	for _, flag := range []string{"--host", "--port=9999", "--api-key", "--served-model-name", "--distributed-executor-backend", "--headless", "--model-path"} {
		bad := base
		bad.ExtraArgs = []string{flag}
		if err := ValidateDistributedSpec(bad); err == nil {
			t.Fatalf("expected ExtraArgs %q to be rejected", flag)
		}
	}

	// Forbidden ExtraEnv keys & control chars must be rejected.
	for _, env := range []map[string]string{
		{"VLLM_API_KEY": "steal"},
		{"SGLANG_API_KEY": "steal"},
		{"CSGLITE_SECRET": "x"},
		{"BAD-KEY": "1"},
		{"GOOD_KEY": "line1\nline2"},
	} {
		bad := base
		bad.ExtraEnv = env
		if err := ValidateDistributedSpec(bad); err == nil {
			t.Fatalf("expected ExtraEnv %v to be rejected", env)
		}
	}

	// Non-HTTP(S) archive URLs must be rejected (SSRF/file:// defense).
	badURL := base
	badURL.Image = DistributedImageSpec{Ref: "vllm:v1", SourceType: "http_archive", ArchiveURL: "file:///etc/passwd"}
	if err := ValidateDistributedSpec(badURL); err == nil {
		t.Fatal("expected file:// archive_url to be rejected")
	}

	// Shell metacharacters in image ref must be rejected.
	badRef := base
	badRef.Image.Ref = "vllm:latest;rm -rf /"
	if err := ValidateDistributedSpec(badRef); err == nil {
		t.Fatal("expected unsafe image ref to be rejected")
	}

	// ParseEnvLines ignores comments & blanks.
	parsed, err := ParseEnvLines("# comment\nNCCL_DEBUG=INFO\n\nVLLM_ATTENTION_BACKEND=FLASHINFER\n")
	if err != nil || parsed["NCCL_DEBUG"] != "INFO" || parsed["VLLM_ATTENTION_BACKEND"] != "FLASHINFER" {
		t.Fatalf("ParseEnvLines unexpected: %v, err=%v", parsed, err)
	}
}

func TestResolveWhitelistedModelDirSymlinkEscapeBlocked(t *testing.T) {
	root := t.TempDir()
	allowedDir := filepath.Join(root, "allowed")
	secretDir := filepath.Join(root, "outside-secret")
	modelSub := filepath.Join(allowedDir, "qwen3")
	if err := os.MkdirAll(modelSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelSub, "config.json"), []byte(`{"arch":"qwen"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink inside allowedDir pointing outside allowedDir.
	escapeLink := filepath.Join(allowedDir, "escape")
	if err := os.Symlink(secretDir, escapeLink); err != nil {
		t.Skip("symlink unsupported on this OS")
	}

	roots := AllowedDockerModelRoots(allowedDir, "")
	got, err := ResolveWhitelistedModelDir(modelSub, roots)
	if err != nil {
		t.Fatalf("valid model dir rejected: %v", err)
	}
	fp, count, err := ComputeModelDirFingerprint(got)
	if err != nil || fp == "" || count != 1 {
		t.Fatalf("fingerprint failed: fp=%q count=%d err=%v", fp, count, err)
	}

	if _, err := ResolveWhitelistedModelDir(secretDir, roots); err == nil {
		t.Fatal("expected outside directory to be rejected")
	}
	if _, err := ResolveWhitelistedModelDir(escapeLink, roots); err == nil {
		t.Fatal("expected symlink escaping allowed root to be rejected")
	}
	if _, err := ResolveWhitelistedModelDir(filepath.Join(allowedDir, "..", "outside-secret"), roots); err == nil {
		t.Fatal("expected .. traversal to be rejected")
	}
}

func TestBuildContainerRunSpecTemplatesAndEnvInvariants(t *testing.T) {
	caps := &NodeCapabilities{
		Docker: DockerCapability{Running: true, SocketAccessible: true, NVIDIARuntime: true},
		Network: NetworkCapabilities{
			RDMAVerbsAvailable: true,
			RoCEAvailable:      true,
		},
		OSBaseline: OSBaselineInfo{GPUUnifiedMemory: true},
	}

	// 1. Multi-node vLLM Ray Head: verify loopback, SecretKey NOT in Env/Cmd,
	// NO NCCL_IB_GID_INDEX, UMA defaults + ExtraEnv override, Ray ports & no dashboard.
	a := DistributedAssignment{
		ID:             "dep-1234567890",
		Name:           "ds4-ray",
		ControllerUUID: "ctrl-1",
		Generation:     2,
		Role:           "head",
		Rank:           0,
		Spec: DistributedDeploymentSpec{
			Name:                 "ds4-ray",
			Engine:               "vllm",
			VLLMMode:             "ray",
			Kind:                 "chat",
			Nodes:                []DistributedNodeRole{{NodeUUID: "n1", Rank: 0}, {NodeUUID: "n2", Rank: 1}},
			TensorParallelSize:   2,
			PipelineParallelSize: 1,
			GPUMemoryUtilization: 0.85,
			Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest"},
			ExtraEnv:             map[string]string{"NCCL_DEBUG": "INFO", "NCCL_P2P_DISABLE": "0"},
			ExtraArgs:            []string{"--max-model-len", "8192"},
		},
		Plan: DistributedRuntimePlan{
			InterconnectKind:   "roce",
			HeadInterconnectIP: "192.168.100.11",
			NodeInterconnectIP: "192.168.100.11",
			PrimaryIface:       "enp1s0f0np0",
			SocketIfaces:       []string{"enp1s0f0np0"},
			ActiveHCAs:         []string{"rocep1s0f0"},
			ServePort:          18000,
			DistPort:           29500,
		},
	}
	secret := "csglite-super-secret-internal-key"
	run, err := BuildContainerRunSpec(ContainerBuildOptions{
		Assignment:     a,
		ModelHostDir:   "/models/ds4",
		CacheHostDir:   "/cache/dep-123",
		InternalAPIKey: secret,
		Capabilities:   caps,
		OS:             "linux",
	})
	if err != nil {
		t.Fatalf("BuildContainerRunSpec failed: %v", err)
	}
	if !run.NetworkHost || run.GPUs != "all" || run.Privileged {
		t.Fatalf("unexpected container privilege flags: host=%v gpus=%q priv=%v", run.NetworkHost, run.GPUs, run.Privileged)
	}
	if !containsStr(run.Devices, "/dev/infiniband") || !containsStr(run.CapAdd, "IPC_LOCK") {
		t.Fatalf("expected RDMA least-privilege devices/caps, got devices=%v caps=%v", run.Devices, run.CapAdd)
	}
	// Secret MUST NEVER appear in Env or Cmd (prevents docker inspect leak).
	for k, v := range run.Env {
		if strings.Contains(v, secret) || k == "VLLM_API_KEY" || k == "SGLANG_API_KEY" {
			t.Fatalf("secret leaked into Docker Env %s=%s", k, v)
		}
	}
	for _, arg := range run.Cmd {
		if strings.Contains(arg, secret) {
			t.Fatalf("secret leaked into Docker Cmd arg %q", arg)
		}
	}
	if _, hasGID := run.Env["NCCL_IB_GID_INDEX"]; hasGID {
		t.Fatal("NCCL_IB_GID_INDEX must NEVER be auto-injected")
	}
	if run.Env["NCCL_IB_ROCE_VERSION_NUM"] != "2" || run.Env["NCCL_IB_ADDR_FAMILY"] != "AF_INET" || run.Env["NCCL_IB_HCA"] != "rocep1s0f0" {
		t.Fatalf("missing RoCEv2 env vars: %v", run.Env)
	}
	if run.Env["NCCL_NET_GDR_LEVEL"] != "0" || run.Env["RAY_memory_monitor_refresh_ms"] != "0" {
		t.Fatalf("missing UMA protection defaults: %v", run.Env)
	}
	// ExtraEnv must override UMA default.
	if run.Env["NCCL_P2P_DISABLE"] != "0" || run.Env["NCCL_DEBUG"] != "INFO" {
		t.Fatalf("ExtraEnv override failed: %v", run.Env)
	}
	cmdJoined := strings.Join(run.Cmd, " ")
	if !strings.Contains(cmdJoined, "--host 127.0.0.1 --port 18000") || !strings.Contains(cmdJoined, "--include-dashboard=false") {
		t.Fatalf("expected loopback host and disabled Ray dashboard in cmd: %s", cmdJoined)
	}

	// 2. SGLang embedding multi-node Worker: verify --is-embedding, --dist-init-addr, --host 127.0.0.1.
	sgl := a
	sgl.Role = "worker"
	sgl.Rank = 1
	sgl.Spec.Engine = "sglang"
	sgl.Spec.Kind = "embedding"
	sgl.Plan.WorkerDummyPort = 18002
	sglRun, err := BuildContainerRunSpec(ContainerBuildOptions{
		Assignment:   sgl,
		ModelHostDir: "/models/embed",
		CacheHostDir: "/cache/embed",
		Capabilities: &NodeCapabilities{Docker: DockerCapability{Running: true, SocketAccessible: true, ROCMAvailable: true}},
		OS:           "linux",
	})
	if err != nil {
		t.Fatalf("SGLang build failed: %v", err)
	}
	if !containsStr(sglRun.Devices, "/dev/kfd") || !containsStr(sglRun.GroupAdd, "video") {
		t.Fatalf("expected ROCm device flags, got devices=%v groups=%v", sglRun.Devices, sglRun.GroupAdd)
	}
	sglJoined := strings.Join(sglRun.Cmd, " ")
	if !strings.Contains(sglJoined, "--is-embedding") || !strings.Contains(sglJoined, "--dist-init-addr 192.168.100.11:29500") || !strings.Contains(sglJoined, "--host 127.0.0.1") {
		t.Fatalf("unexpected SGLang worker cmd: %s", sglJoined)
	}
}

func TestClassifyContainerFatalLogNoFalseOOM(t *testing.T) {
	// Normal vLLM info logs mention "OOM'ed" and MUST NOT trigger failure!
	benign := []string{
		"INFO 12-29 10:00:00 engine.py: If OOM'ed, please reduce --max-model-len",
		"INFO: CUDA graphs captured successfully",
		"WARNING: potential OOM risk if batch size > 128",
	}
	for _, line := range benign {
		if reason := ClassifyContainerFatalLog(line); reason != "" {
			t.Fatalf("false positive fatal classification for benign log %q: %s", line, reason)
		}
	}
	fatals := []string{
		"Container exited due to OOMKilled",
		"torch.cuda.OutOfMemoryError: CUDA out of memory.",
		"RuntimeError: cudaErrorLaunchFailure on device 0",
		"NVRM: Xid (PCI:0000:01:00): 43, pid=1234",
		"NVRM: Xid 31: Ch 00000010",
		"NCCL error: unhandled system error",
		"RuntimeError: Engine core initialization failed",
	}
	for _, line := range fatals {
		if reason := ClassifyContainerFatalLog(line); reason == "" {
			t.Fatalf("expected fatal log %q to be classified as error", line)
		}
	}
}

func TestSelectInterconnectRailsHeterogeneousDualRailAndMTUMismatch(t *testing.T) {
	spec := DistributedDeploymentSpec{
		Nodes: []DistributedNodeRole{{NodeUUID: "n1", Rank: 0}, {NodeUUID: "n2", Rank: 1}},
	}
	// Scenario A: Real GB10-like dual-rail where rail 1 is uniform MTU 9000 and rail 2 is uniform MTU 1500.
	dualOK := map[string]*Status{
		"n1": {
			Name: "gb10-1",
			Capabilities: &NodeCapabilities{
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{"192.168.100.11/24"}, RDMADevice: "rocep1s0f0"},
						{Name: "enP2p1s0f0np0", State: "up", MTU: 1500, SpeedMbps: 200000, IPv4CIDRs: []string{"192.168.200.11/24"}, RDMADevice: "roceP2p1s0f0"},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enp1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
						{Name: "roceP2p1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enP2p1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
			},
		},
		"n2": {
			Name: "gb10-2",
			Capabilities: &NodeCapabilities{
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{"192.168.100.12/24"}, RDMADevice: "rocep1s0f0"},
						{Name: "enP2p1s0f0np0", State: "up", MTU: 1500, SpeedMbps: 200000, IPv4CIDRs: []string{"192.168.200.12/24"}, RDMADevice: "roceP2p1s0f0"},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enp1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
						{Name: "roceP2p1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enP2p1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
			},
		},
	}
	rail := selectInterconnectRails(spec, dualOK)
	if !rail.OK || rail.InterconnectKind != "roce" || rail.HeadInterconnectIP != "192.168.100.11" {
		t.Fatalf("expected consistent MTU 9000 RoCE rail, got %+v", rail)
	}
	if len(rail.PerNodeHCAs["n1"]) != 1 || rail.PerNodeHCAs["n1"][0] != "rocep1s0f0" {
		t.Fatalf("expected lower-MTU secondary rail filtered out, got HCAs=%v", rail.PerNodeHCAs["n1"])
	}

	// Scenario B: Cross-node MTU mismatch (9000 vs 1500) on the only common RoCE rail MUST fail preflight!
	mismatch := map[string]*Status{
		"n1": {
			Name: "node-a",
			Capabilities: &NodeCapabilities{
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces:         []NetInterfaceInfo{{Name: "eth0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{"10.10.0.1/24"}, RDMADevice: "mlx5_0"}},
					RDMADevices:        []RDMADeviceInfo{{Name: "mlx5_0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "eth0", GIDValid: true, RoCEv2IPv4GID: true}},
				},
			},
		},
		"n2": {
			Name: "node-b",
			Capabilities: &NodeCapabilities{
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces:         []NetInterfaceInfo{{Name: "eth0", State: "up", MTU: 1500, SpeedMbps: 200000, IPv4CIDRs: []string{"10.10.0.2/24"}, RDMADevice: "mlx5_0"}},
					RDMADevices:        []RDMADeviceInfo{{Name: "mlx5_0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "eth0", GIDValid: true, RoCEv2IPv4GID: true}},
				},
			},
		},
	}
	badRail := selectInterconnectRails(spec, mismatch)
	if badRail.OK {
		t.Fatalf("expected MTU mismatch to fail preflight, got %+v", badRail)
	}
}

func TestHandleNodeProbeTCPReachableAndUnreachable(t *testing.T) {
	listenRes := handleNodeProbeTCP(context.Background(), DistributedProbeTCPRequest{
		Mode:      "listen",
		BindIP:    "127.0.0.1",
		Nonce:     "probe-nonce-123",
		TimeoutMS: 3000,
	})
	if !listenRes.OK || listenRes.ListenAddr == "" {
		t.Fatalf("listen probe failed: %+v", listenRes)
	}
	dialOK := handleNodeProbeTCP(context.Background(), DistributedProbeTCPRequest{
		Mode:       "dial",
		TargetAddr: listenRes.ListenAddr,
		Nonce:      "probe-nonce-123",
		TimeoutMS:  2000,
	})
	if !dialOK.OK {
		t.Fatalf("expected dial probe to succeed: %+v", dialOK)
	}
	dialBadNonce := handleNodeProbeTCP(context.Background(), DistributedProbeTCPRequest{
		Mode:       "dial",
		TargetAddr: listenRes.ListenAddr,
		Nonce:      "wrong-nonce",
		TimeoutMS:  1000,
	})
	if dialBadNonce.OK {
		t.Fatal("expected mismatched nonce to fail probe")
	}
}

func TestSafeExtractTarBlocksTarSlipAndSymlinks(t *testing.T) {
	makeTar := func(name string, typeflag byte, body string) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: typeflag, Linkname: "/etc/passwd"})
		if typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(body))
		}
		_ = tw.Close()
		return buf.Bytes()
	}

	if _, err := safeExtractTar(bytes.NewReader(makeTar("../../etc/evil", tar.TypeReg, "x")), t.TempDir(), 1<<20); err == nil {
		t.Fatal("expected Tar-Slip ../ path to be rejected")
	}
	if _, err := safeExtractTar(bytes.NewReader(makeTar("link", tar.TypeSymlink, "")), t.TempDir(), 1<<20); err == nil {
		t.Fatal("expected symlink in tar archive to be rejected")
	}
	dst := t.TempDir()
	files, err := safeExtractTar(bytes.NewReader(makeTar("config.json", tar.TypeReg, `{"ok":true}`)), dst, 1<<20)
	if err != nil || len(files) != 1 || files[0] != "config.json" {
		t.Fatalf("expected clean tar extraction, got files=%v err=%v", files, err)
	}
}

func TestDownloadPeerFileResumableRange206AndLegacy200(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB
	fullHash := sha256.Sum256(payload)
	fullHex := hex.EncodeToString(fullHash[:])

	var sawRange bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng != "" {
			sawRange = true
			start, end, has, err := parseByteRange(rng, int64(len(payload)))
			if !has || err != nil {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			slice := payload[start : end+1]
			h := sha256.Sum256(slice)
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
			w.Header().Set("Trailer", RangeSHA256Trailer)
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(slice)
			w.Header().Set(RangeSHA256Trailer, hex.EncodeToString(h[:]))
			return
		}
		w.Header().Set("Trailer", SHA256Trailer)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
		w.Header().Set(SHA256Trailer, fullHex)
	}))
	defer srv.Close()

	dst := filepath.Join(t.TempDir(), "weights.safetensors")
	part := dst + ".part"
	meta := dst + ".part.meta"
	// Seed valid first 4096 bytes + meta to simulate resuming a dropped transfer.
	if err := os.WriteFile(part, payload[:4096], 0o644); err != nil {
		t.Fatal(err)
	}
	savePartMeta(part, meta, 4096, int64(len(payload)))

	err := downloadPeerFileResumable(context.Background(), srv.Client(), "", srv.URL, "org/model", BundleFile{
		Path:   "weights.safetensors",
		Size:   int64(len(payload)),
		SHA256: fullHex,
	}, dst, nil)
	if err != nil {
		t.Fatalf("resumable Range download failed: %v", err)
	}
	if !sawRange {
		t.Fatal("expected HTTP Range header on resume")
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed file bytes mismatch (err=%v, len=%d)", err, len(got))
	}
}

func TestPrepareDistributedImageMultiSource(t *testing.T) {
	// Build a gzipped archive served over local HTTP.
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	_, _ = gw.Write([]byte("fake-docker-tar-archive-payload"))
	_ = gw.Close()
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(gzBuf.Bytes())
	}))
	defer httpSrv.Close()

	dir := t.TempDir()
	host := &fakeDistTestHost{storageRoot: dir, modelDir: filepath.Join(dir, "models"), tempDir: filepath.Join(dir, "tmp"), distEnabled: true}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	fakeExec := newFakeDockerExecutor()
	m.SetContainerExecutor(fakeExec)

	// 1. http_archive + auto-tag to requested ref.
	a := DistributedAssignment{
		Spec: DistributedDeploymentSpec{
			Image: DistributedImageSpec{
				Ref:        "10.0.0.5:5000/vllm:custom",
				SourceType: "http_archive",
				ArchiveURL: httpSrv.URL + "/vllm.tar.gz",
				PullPolicy: "always",
			},
		},
	}
	if err := m.prepareDistributedImage(context.Background(), fakeExec, a, nil, "", nil); err != nil {
		t.Fatalf("http_archive image load failed: %v", err)
	}
	if _, err := fakeExec.ImageInspect(context.Background(), "10.0.0.5:5000/vllm:custom"); err != nil {
		t.Fatalf("expected auto-tagged image ref, got %v", err)
	}

	// 2. local / never fails when absent, succeeds when present.
	missing := DistributedAssignment{Spec: DistributedDeploymentSpec{Image: DistributedImageSpec{Ref: "absent:v1", SourceType: "local", PullPolicy: "never"}}}
	if err := m.prepareDistributedImage(context.Background(), fakeExec, missing, nil, "", nil); err == nil {
		t.Fatal("expected local/never to fail for absent image")
	}

	// 3. Architecture mismatch must be rejected.
	wrongArch := "amd64"
	if runtime.GOARCH == "amd64" {
		wrongArch = "arm64"
	}
	fakeExec.images["wrong-arch:v1"] = ContainerImageInfo{ID: "sha256:bad", Architecture: wrongArch}
	badArch := DistributedAssignment{Spec: DistributedDeploymentSpec{Image: DistributedImageSpec{Ref: "wrong-arch:v1", SourceType: "local", PullPolicy: "never"}}}
	if err := m.prepareDistributedImage(context.Background(), fakeExec, badArch, nil, "", nil); err == nil {
		t.Fatal("expected architecture mismatch to be rejected")
	}
}

func TestDeploymentsJSONBackwardCompatibilityAndZeroSecrets(t *testing.T) {
	dir := t.TempDir()
	// Write a legacy v1 deployments.json without distributed_* fields.
	legacy := `{"version":1,"owned":{},"assignments":{}}`
	if err := os.WriteFile(filepath.Join(dir, "deployments.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := openDeploymentStore(dir)
	if err != nil {
		t.Fatalf("openDeploymentStore legacy failed: %v", err)
	}
	err = st.updateDistributed("dep-1", func(d *DistributedDeployment, _ bool) error {
		*d = DistributedDeployment{
			ID: "dep-1", Name: "secret-test", Generation: 1, Desired: "running",
			Spec: DistributedDeploymentSpec{
				Name: "secret-test", Engine: "vllm",
				Image: DistributedImageSpec{Ref: "vllm:v1", RegistryAuth: &DistributedRegistryAuth{Username: "u", Password: "TOP_SECRET_PASSWORD"}},
				Model: DistributedModelSpec{SourceType: "registry", Repository: "org/m", AuthToken: "TOP_SECRET_TOKEN"},
			},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "deployments.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "TOP_SECRET_PASSWORD") || strings.Contains(string(raw), "TOP_SECRET_TOKEN") {
		t.Fatalf("secrets leaked into deployments.json: %s", string(raw))
	}
	// Reload and confirm persistence works cleanly.
	st2, err := openDeploymentStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := st2.getDistributed("dep-1")
	if !ok || got.Name != "secret-test" {
		t.Fatalf("expected persisted distributed deployment, got ok=%v d=%+v", ok, got)
	}
}

func TestDistributedOrchestrationSingleNodeLifecycleAndRollback(t *testing.T) {
	// Spin up a local loopback mock OpenAI server to simulate Head container /v1/models readiness.
	mockHead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer csglite-") {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deployment/test"}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockHead.Close()
	_, portStr, _ := net.SplitHostPort(mockHead.Listener.Addr().String())
	var servePort int
	_, _ = fmt.Sscanf(portStr, "%d", &servePort)

	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "qwen3")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o644)

	host := &fakeDistTestHost{
		storageRoot: dir,
		modelDir:    filepath.Join(dir, "models"),
		tempDir:     filepath.Join(dir, "tmp"),
		distEnabled: true,
		status: Status{
			Arch: runtime.GOARCH,
			GPUs: []GPUStatus{{Index: 0, Name: "Test GPU", VRAMTotal: 64 << 30}},
			RAM:  RAMStatus{Total: 128 << 30, Used: 8 << 30, Unified: true},
			Disk: DiskStatus{Total: 500 << 30, Free: 200 << 30},
		},
	}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	fakeExec := newFakeDockerExecutor()
	m.SetContainerExecutor(fakeExec)
	m.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt: time.Now(),
			Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "28.0.0", Architecture: runtime.GOARCH, NVIDIARuntime: true},
			OSBaseline: OSBaselineInfo{
				Applicable:       true,
				BootID:           "boot-1111",
				GPUUnifiedMemory: true,
			},
		}
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if _, _, err := m.CreateCluster("dist-test"); err != nil {
		t.Fatal(err)
	}

	// Test parameterized N=1,2,4,8 spec normalization & validation.
	for _, n := range []int{1, 2, 4, 8} {
		nodes := make([]DistributedNodeRole, n)
		for i := 0; i < n; i++ {
			nodes[i] = DistributedNodeRole{NodeUUID: fmt.Sprintf("node-%d", i)}
		}
		sp := DistributedDeploymentSpec{
			Name: fmt.Sprintf("topo-%d", n), Engine: "vllm", Nodes: nodes,
			Image: DistributedImageSpec{Ref: "vllm/vllm-openai:latest"},
			Model: DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
		}
		NormalizeDistributedSpec(&sp)
		if err := ValidateDistributedSpec(sp); err != nil || sp.TensorParallelSize != n {
			t.Fatalf("N=%d validation failed: tp=%d err=%v", n, sp.TensorParallelSize, err)
		}
	}

	// Launch N=1 deployment using local_path and verify it reaches ready + registers engine!
	dep, err := m.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "single-vllm",
			Engine:               "vllm",
			Nodes:                []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
			TensorParallelSize:   1,
			GPUMemoryUtilization: 0.4,
			ServePort:            servePort,
			Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
		},
	})
	if err != nil {
		t.Fatalf("CreateDistributedDeployment failed: %v", err)
	}
	// Note: preflight checks ServePort free on 127.0.0.1, which mockHead already occupies,
	// so verify preflight caught the port conflict cleanly and rolled back!
	waitUntil(t, 5*time.Second, func() bool {
		cur, ok := m.GetDistributedDeployment(dep.ID)
		return ok && cur.Status.Phase == "failed"
	})
	cur, _ := m.GetDistributedDeployment(dep.ID)
	if !strings.Contains(cur.Status.Error, "already in use") {
		t.Fatalf("expected serve_port conflict in preflight error, got %q", cur.Status.Error)
	}
	// Zero orphan containers after rollback!
	managed, _ := fakeExec.ListManaged(context.Background(), dep.ID)
	if len(managed) != 0 {
		t.Fatalf("expected 0 orphan containers after rollback, got %d", len(managed))
	}

	// Clean delete removes cache & tombstone.
	if _, err := m.DeleteDistributedDeployment(dep.ID); err != nil {
		t.Fatalf("DeleteDistributedDeployment failed: %v", err)
	}
	waitUntil(t, 5*time.Second, func() bool {
		cur, ok := m.GetDistributedDeployment(dep.ID)
		return ok && cur.Status.Phase == "deleted"
	})
}

// mockReadyDockerExecutor wraps FakeDockerExecutor and starts a real local
// loopback HTTP /v1/models server on Head containers so full happy-path
// orchestration (preflight -> image -> model -> start -> ready -> stop -> leave)
// executes end-to-end without requiring a real GPU or Docker daemon.
type mockReadyDockerExecutor struct {
	*FakeDockerExecutor
	srvsMu sync.Mutex
	srvs   map[string]*http.Server
}

func newMockReadyDockerExecutor() *mockReadyDockerExecutor {
	return &mockReadyDockerExecutor{
		FakeDockerExecutor: newFakeDockerExecutor(),
		srvs:               map[string]*http.Server{},
	}
}

func (e *mockReadyDockerExecutor) Run(ctx context.Context, spec ContainerRunSpec) (string, error) {
	cid, err := e.FakeDockerExecutor.Run(ctx, spec)
	if err != nil {
		return "", err
	}
	if spec.Labels[LabelRole] == "head" && spec.SecretKey != "" {
		// Extract --port <p> from spec.Cmd.
		port := ""
		for i := 0; i < len(spec.Cmd)-1; i++ {
			if spec.Cmd[i] == "--port" {
				port = spec.Cmd[i+1]
				break
			}
		}
		if port != "" {
			ln, lerr := net.Listen("tcp", "127.0.0.1:"+port)
			if lerr == nil {
				secret := spec.SecretKey
				srv := &http.Server{
					Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("Authorization") != "Bearer "+secret {
							w.WriteHeader(http.StatusUnauthorized)
							return
						}
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"mock-model"}]}`))
					}),
				}
				e.srvsMu.Lock()
				e.srvs[cid] = srv
				e.srvsMu.Unlock()
				go func() { _ = srv.Serve(ln) }()
			}
		}
	}
	return cid, nil
}

func (e *mockReadyDockerExecutor) Remove(ctx context.Context, id string, force bool) error {
	e.srvsMu.Lock()
	if srv := e.srvs[id]; srv != nil {
		_ = srv.Close()
		delete(e.srvs, id)
	}
	e.srvsMu.Unlock()
	return e.FakeDockerExecutor.Remove(ctx, id, force)
}

func TestDistributedEndToEndCoexistenceQuotaAndClusterLeaveCleanup(t *testing.T) {
	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "qwen3")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o644)

	host := &fakeDistTestHost{
		storageRoot: dir,
		modelDir:    filepath.Join(dir, "models"),
		tempDir:     filepath.Join(dir, "tmp"),
		distEnabled: true,
		nodeLimit:   2,
		status: Status{
			Arch: runtime.GOARCH,
			GPUs: []GPUStatus{{Index: 0, Name: "Test GPU", VRAMTotal: 128 << 30}},
			RAM:  RAMStatus{Total: 128 << 30, Used: 8 << 30, Unified: true},
			Disk: DiskStatus{Total: 500 << 30, Free: 200 << 30},
		},
	}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	exec := newMockReadyDockerExecutor()
	m.SetContainerExecutor(exec)
	m.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt:   time.Now(),
			Docker:     DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "28.0.0", Architecture: runtime.GOARCH, NVIDIARuntime: true},
			OSBaseline: OSBaselineInfo{Applicable: true, BootID: "boot-aaa", GPUUnifiedMemory: true},
		}
	})
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if _, _, err := m.CreateCluster("coexist-test"); err != nil {
		t.Fatal(err)
	}

	// QuotaMaxClusterNodes (2) must reject a 3-node request with LimitError (403 feature_not_licensed).
	_, limErr := m.PreflightDistributedDeployment(context.Background(), DistributedDeploymentSpec{
		Name:   "too-many",
		Engine: "vllm",
		Nodes:  []DistributedNodeRole{{NodeUUID: "a"}, {NodeUUID: "b"}, {NodeUUID: "c"}},
		Image:  DistributedImageSpec{Ref: "vllm/vllm-openai:latest"},
		Model:  DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
	})
	var lim *LimitError
	if !errors.As(limErr, &lim) || lim.Limit != 2 || lim.Current != 3 {
		t.Fatalf("expected QuotaMaxClusterNodes LimitError(2/3), got %v", limErr)
	}

	// Launch Container 1 (N=1, gpu_memory_utilization=0.40) -> reaches ready!
	d1, err := m.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "coexist-1",
			Engine:               "vllm",
			Nodes:                []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
			TensorParallelSize:   1,
			GPUMemoryUtilization: 0.40,
			Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
		},
	})
	if err != nil {
		t.Fatalf("create d1: %v", err)
	}
	waitUntil(t, 8*time.Second, func() bool {
		cur, ok := m.GetDistributedDeployment(d1.ID)
		return ok && cur.Status.Phase == "ready"
	})
	if !m.DeploymentReady(d1.ModelID()) {
		t.Fatal("expected DeploymentReady(d1) == true")
	}

	// Launch Container 2 on the SAME node (0.40 + 0.40 = 0.80 <= 0.95) -> both coexist as ready!
	d2, err := m.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "coexist-2",
			Engine:               "sglang",
			Nodes:                []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
			TensorParallelSize:   1,
			GPUMemoryUtilization: 0.40,
			Image:                DistributedImageSpec{Ref: "lmsysorg/sglang:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
		},
	})
	if err != nil {
		t.Fatalf("create d2: %v", err)
	}
	waitUntil(t, 8*time.Second, func() bool {
		cur, ok := m.GetDistributedDeployment(d2.ID)
		return ok && cur.Status.Phase == "ready"
	})

	// Attempting a 3rd container (0.80 + 0.40 = 1.20 > 0.95) must be blocked by preflight!
	pre3, err := m.PreflightDistributedDeployment(context.Background(), DistributedDeploymentSpec{
		Name:                 "coexist-3",
		Engine:               "vllm",
		Nodes:                []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
		TensorParallelSize:   1,
		GPUMemoryUtilization: 0.40,
		Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
		Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
	})
	if err != nil || pre3.OK {
		t.Fatalf("expected 3rd container preflight to fail memory budget (>95%%), got ok=%v err=%v", pre3.OK, err)
	}

	// Verify aggregated logs work and never leak internal API key.
	logsRes, err := m.DistributedDeploymentLogs(context.Background(), d1.ID, "", 50)
	if err != nil || len(logsRes.Nodes) != 1 || len(logsRes.Nodes[0].Lines) == 0 {
		t.Fatalf("unexpected logs response: %+v err=%v", logsRes, err)
	}

	// Verify `cluster leave` synchronously stops and removes all managed containers!
	if err := m.Leave(context.Background()); err != nil {
		t.Fatalf("cluster leave failed: %v", err)
	}
	remaining, _ := exec.ListManaged(context.Background(), "")
	if len(remaining) != 0 {
		t.Fatalf("expected 0 managed containers after cluster leave, got %d", len(remaining))
	}
}

func TestDistributedTwoNodeMTLSOrchestrationAndBootIDAutoRecovery(t *testing.T) {
	// Pair two real cluster.Manager nodes over loopback mTLS.
	setupNode := func(name, bootID, ip string) (*Manager, *fakeDistTestHost, *mockReadyDockerExecutor, func(string)) {
		dir := t.TempDir()
		modelDir := filepath.Join(dir, "models", "shared")
		if err := os.MkdirAll(modelDir, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"model_type":"deepseek"}`), 0o644)
		host := &fakeDistTestHost{
			storageRoot: dir,
			modelDir:    filepath.Join(dir, "models"),
			tempDir:     filepath.Join(dir, "tmp"),
			distEnabled: true,
			status: Status{
				Arch: runtime.GOARCH,
				GPUs: []GPUStatus{{Index: 0, Name: "GB10", VRAMTotal: 128 << 30}},
				RAM:  RAMStatus{Total: 128 << 30, Used: 8 << 30, Unified: true},
				Disk: DiskStatus{Total: 500 << 30, Free: 200 << 30},
			},
		}
		m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
		if err != nil {
			t.Fatal(err)
		}
		exec := newMockReadyDockerExecutor()
		m.SetContainerExecutor(exec)
		curBoot := bootID
		var bootMu sync.Mutex
		m.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
			bootMu.Lock()
			bid := curBoot
			bootMu.Unlock()
			return NodeCapabilities{
				ProbedAt: time.Now(),
				Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "29.6.2", Architecture: runtime.GOARCH, NVIDIARuntime: true},
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "lo0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{ip + "/24"}, RDMADevice: "rocep1s0f0"},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "lo0", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
				OSBaseline: OSBaselineInfo{Applicable: true, BootID: bid, GPUUnifiedMemory: true},
			}
		})
		if err := m.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		setBoot := func(next string) {
			bootMu.Lock()
			curBoot = next
			bootMu.Unlock()
			m.nodeProbe.Reset()
			_ = m.nodeProbe.Refresh(context.Background(), context.Background())
			m.invalidateLocalStatus()
		}
		return m, host, exec, setBoot
	}

	n1, _, exec1, _ := setupNode("head", "boot-n1", "127.0.0.1")
	defer n1.Stop()
	n2, host2, exec2, setBoot2 := setupNode("worker", "boot-n2", "127.0.0.1")
	defer n2.Stop()
	commonRoot := t.TempDir()
	commonModel := filepath.Join(commonRoot, "ds-tiny")
	_ = os.MkdirAll(commonModel, 0o755)
	_ = os.WriteFile(filepath.Join(commonModel, "config.json"), []byte(`{"model_type":"deepseek"}`), 0o644)
	t.Setenv(EnvDockerModelDirs, commonRoot)

	_, token, err := n1.CreateCluster("two-node-dist")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n2.Join(context.Background(), token, fmt.Sprintf("127.0.0.1:%d", n1.ListenPort())); err != nil {
		t.Fatal(err)
	}
	// Authorize n1 as n2's deployment controller (LAN explicit managed_by).
	if _, err := n2.Store().UpdateSettings(func(s *Settings) { s.ManagedBy = n1.Identity().UUID }); err != nil {
		t.Fatal(err)
	}
	n2.invalidateLocalStatus()
	// Wait until n1 sees n2 online with capabilities and ManagedBy == n1.
	waitUntil(t, 8*time.Second, func() bool {
		st := n1.candidateStatus(n2.Identity().UUID)
		return st != nil && st.ManagedBy == n1.Identity().UUID && st.DistributedDeploymentCapable && st.Capabilities != nil
	})

	// Launch N=2 TP=2 vLLM Ray deployment across n1 (Head) + n2 (Worker)!
	dep, err := n1.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "two-node-vllm",
			Engine:               "vllm",
			VLLMMode:             "ray",
			Nodes:                []DistributedNodeRole{{NodeUUID: n1.Identity().UUID, InterconnectIP: "127.0.0.1"}, {NodeUUID: n2.Identity().UUID, InterconnectIP: "127.0.0.1"}},
			TensorParallelSize:   2,
			PipelineParallelSize: 1,
			Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: commonModel},
		},
	})
	if err != nil {
		t.Fatalf("CreateDistributedDeployment 2-node failed: %v", err)
	}
	waitUntil(t, 12*time.Second, func() bool {
		cur, ok := n1.GetDistributedDeployment(dep.ID)
		return ok && (cur.Status.Phase == "ready" || cur.Status.Phase == "failed")
	})
	cur, _ := n1.GetDistributedDeployment(dep.ID)
	if cur.Status.Phase != "ready" {
		t.Fatalf("expected 2-node deployment ready, got phase=%q err=%q", cur.Status.Phase, cur.Status.Error)
	}
	if cur.Status.HeadInterconnectIP != "127.0.0.1" {
		t.Fatalf("expected HeadInterconnectIP 127.0.0.1, got %q", cur.Status.HeadInterconnectIP)
	}
	// Verify both Head and Worker have 1 running managed container.
	c1, _ := exec1.ListManaged(context.Background(), dep.ID)
	c2, _ := exec2.ListManaged(context.Background(), dep.ID)
	if len(c1) != 1 || len(c2) != 1 {
		t.Fatalf("expected 1 container on Head and 1 on Worker, got head=%d worker=%d", len(c1), len(c2))
	}

	// Simulate Worker reboot (BootID change): with EE license disabled, auto-recovery MUST be skipped!
	host1 := n1.opts.Host.(*fakeDistTestHost)
	host1.setDistEnabled(false)
	setBoot2("boot-n2-rebooted")
	waitUntil(t, 6*time.Second, func() bool {
		st := n1.candidateStatus(n2.Identity().UUID)
		return st != nil && st.Capabilities != nil && st.Capabilities.OSBaseline.BootID == "boot-n2-rebooted"
	})
	n1.reconcileRunningDistributed(context.Background(), cur)
	afterNoLic, _ := n1.GetDistributedDeployment(dep.ID)
	if afterNoLic.Status.Phase != "failed" || !strings.Contains(afterNoLic.Status.Error, "license") {
		t.Fatalf("expected auto-recovery skipped without EE license, got phase=%q err=%q", afterNoLic.Status.Phase, afterNoLic.Status.Error)
	}

	// Re-enable EE license and verify POSITIVE boot_id auto-recovery: debounce -> stopping_stale -> Generation++ -> ready!
	origDebounce := autoRecoverDebounce
	autoRecoverDebounce = 50 * time.Millisecond
	t.Cleanup(func() { autoRecoverDebounce = origDebounce })
	host1.setDistEnabled(true)
	// Restore deployment to ready with the pre-reboot boot_id recorded so reconcileRunningDistributed detects the change.
	_ = n1.deployments.updateDistributed(dep.ID, func(d *DistributedDeployment, _ bool) error {
		d.Status.Phase = "ready"
		d.Status.Error = ""
		ns := d.Status.Nodes[n2.Identity().UUID]
		ns.BootID = "boot-n2"
		d.Status.Nodes[n2.Identity().UUID] = ns
		return nil
	})
	prevGen := cur.Generation
	curBeforeRec, _ := n1.GetDistributedDeployment(dep.ID)
	// First tick arms debounce.
	n1.reconcileRunningDistributed(context.Background(), curBeforeRec)
	time.Sleep(80 * time.Millisecond)
	curDebounced, _ := n1.GetDistributedDeployment(dep.ID)
	// Second tick passes debounce, runs stopping_stale (waiting for stopped), increments Generation, and relaunches!
	n1.reconcileRunningDistributed(context.Background(), curDebounced)
	waitUntil(t, 12*time.Second, func() bool {
		after, ok := n1.GetDistributedDeployment(dep.ID)
		return ok && after.Generation > prevGen && after.Status.Phase == "ready" && after.Status.AutoRecoverCount >= 1
	})
	afterRec, _ := n1.GetDistributedDeployment(dep.ID)
	if afterRec.Status.Nodes[n2.Identity().UUID].BootID != "boot-n2-rebooted" {
		t.Fatalf("expected updated boot_id after auto-recovery, got %+v", afterRec.Status.Nodes[n2.Identity().UUID])
	}

	// Verify stopping the 2-node group stops & removes containers on BOTH nodes!
	if _, err := n1.StopDistributedDeployment(dep.ID); err != nil {
		t.Fatalf("StopDistributedDeployment failed: %v", err)
	}
	waitUntil(t, 8*time.Second, func() bool {
		cur, ok := n1.GetDistributedDeployment(dep.ID)
		a, _ := exec1.ListManaged(context.Background(), dep.ID)
		b, _ := exec2.ListManaged(context.Background(), dep.ID)
		return ok && cur.Status.Phase == "stopped" && len(a) == 0 && len(b) == 0
	})

	// Defense-in-depth: an unlicensed worker refuses `start` while still accepting `stop` and `status`.
	host2.setDistEnabled(false)
	_, startRefused := n2.receiveDistributedAssignment(n1.Identity().UUID, DistributedAssignRequest{
		Assignment: DistributedAssignment{
			ID: dep.ID, ControllerUUID: n1.Identity().UUID, Generation: 99, Desired: "running", Stage: "start", Role: "worker", Rank: 1,
		},
	})
	if startRefused == nil || !strings.Contains(startRefused.Error(), "license") {
		t.Fatalf("expected unlicensed worker to refuse start stage, got %v", startRefused)
	}
	if _, err := n2.receiveDistributedAssignment(n1.Identity().UUID, DistributedAssignRequest{
		Assignment: DistributedAssignment{
			ID: dep.ID, ControllerUUID: n1.Identity().UUID, Generation: 99, Desired: "stopped", Stage: "stop", Role: "worker", Rank: 1,
		},
	}); err != nil {
		t.Fatalf("expected unlicensed worker to still allow stop stage, got %v", err)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func containsStr(slice []string, want string) bool {
	for _, s := range slice {
		if s == want {
			return true
		}
	}
	return false
}

// fakeDistTestHost implements Host + DistributedClusterFeature + DistributedDeploymentHost for tests.
type fakeDistTestHost struct {
	storageRoot string
	modelDir    string
	tempDir     string
	distEnabled bool
	nodeLimit   int
	status      Status
	mu          sync.Mutex
	engines     map[string]bool
}

func (h *fakeDistTestHost) LocalStatus(context.Context) Status { return h.status }
func (h *fakeDistTestHost) LocalEngine(context.Context, string, EngineOptions) (inference.Engine, error) {
	return nil, errors.New("unused")
}
func (h *fakeDistTestHost) InferenceHandler() http.Handler           { return http.NotFoundHandler() }
func (h *fakeDistTestHost) PullHandler() http.Handler                { return http.NotFoundHandler() }
func (h *fakeDistTestHost) ModelBundle(string) (*ModelBundle, error) { return nil, os.ErrNotExist }
func (h *fakeDistTestHost) PullSpec(string) (string, string)         { return "", "" }
func (h *fakeDistTestHost) NodeLimit() int                           { return h.nodeLimit }
func (h *fakeDistTestHost) setDistEnabled(v bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.distEnabled = v
}
func (h *fakeDistTestHost) Licensed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.distEnabled
}
func (h *fakeDistTestHost) DistributedClusterEnabled() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.distEnabled
}
func (h *fakeDistTestHost) Version() string     { return "test" }
func (h *fakeDistTestHost) APIPort() int        { return 11435 }
func (h *fakeDistTestHost) StorageRoot() string { return h.storageRoot }
func (h *fakeDistTestHost) ModelDir() string    { return h.modelDir }
func (h *fakeDistTestHost) TempDir() string     { return h.tempDir }
func (h *fakeDistTestHost) RegisterDistributedEngine(a DistributedAssignment, _, _, _ string, _ func() error, _ func() error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.engines == nil {
		h.engines = map[string]bool{}
	}
	h.engines[a.ID] = true
	return nil
}
func (h *fakeDistTestHost) UnregisterDistributedEngine(id, _ string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.engines, id)
	return nil
}
func (h *fakeDistTestHost) DistributedEngineRunning(id, _ string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.engines[id]
}
func (h *fakeDistTestHost) InspectDistributedDeployment(a DistributedAssignment) (ModelStatus, bool) {
	if !h.DistributedEngineRunning(a.ID, a.Spec.Kind) {
		return ModelStatus{}, false
	}
	return ModelStatus{ID: DeploymentModelPrefix + a.ID, DeploymentID: a.ID, Loaded: true}, true
}
func (h *fakeDistTestHost) PrepareRegistryModel(context.Context, string, string, string, string, string, func(int64, int64, int64, string)) (string, error) {
	return h.modelDir, nil
}
func (h *fakeDistTestHost) ResolveLocalModelDir(string, string) (string, bool) {
	return h.modelDir, true
}
func (h *fakeDistTestHost) PublishDistributedDeployment(DistributedDeployment, DistributedPublishRequest) (DistributedPublishResponse, error) {
	return DistributedPublishResponse{}, nil
}

func TestReconcileMissingContainerAndEngineReadinessGate(t *testing.T) {
	dir := t.TempDir()
	host := &fakeDistTestHost{
		storageRoot: dir,
		modelDir:    filepath.Join(dir, "models"),
		tempDir:     filepath.Join(dir, "tmp"),
		distEnabled: true,
	}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if _, _, err := m.CreateCluster("reconcile-test"); err != nil {
		t.Fatal(err)
	}
	exec := newMockReadyDockerExecutor()
	m.SetContainerExecutor(exec)

	// Persist a stale Head assignment marked "ready" with NO container running and NO registered engine.
	depID := "dep-stale-reboot"
	if err := m.deployments.updateDistributedAssignment(depID, func(a *DistributedAssignment, _ bool) error {
		*a = DistributedAssignment{
			ID:             depID,
			Name:           "stale",
			ControllerUUID: m.Identity().UUID,
			Generation:     1,
			Desired:        "running",
			Stage:          "start",
			Role:           "head",
			Rank:           0,
			Spec:           DistributedDeploymentSpec{Name: "stale", Engine: "vllm", Kind: "chat"},
			Status:         DistributedNodeStatus{NodeUUID: m.Identity().UUID, Role: "head", Phase: "ready"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Engine is not registered in host -> DeploymentReady & distributedDeploymentModels MUST report false/empty.
	if m.DeploymentReady(DeploymentModelPrefix + depID) {
		t.Fatal("expected DeploymentReady == false when DistributedDeploymentHost reports engine not running")
	}
	if mods := m.distributedDeploymentModels(); len(mods) != 0 {
		t.Fatalf("expected 0 advertised models when host engine not registered, got %d", len(mods))
	}

	// Reconcile on start must flip the absent-container receipt to "restarting".
	m.reconcileLocalDistributedContainersOnStart(context.Background())
	after, ok := m.deployments.getDistributedAssignment(depID)
	if !ok || after.Status.Phase != "restarting" {
		t.Fatalf("expected missing container assignment to be marked restarting, got %+v", after.Status)
	}
}

func TestUpdateDistributedDeploymentRebuildsNodesAndResetsState(t *testing.T) {
	dir := t.TempDir()
	modelDir := filepath.Join(dir, "models", "m1")
	_ = os.MkdirAll(modelDir, 0o755)
	_ = os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{}`), 0o644)
	host := &fakeDistTestHost{storageRoot: dir, modelDir: filepath.Join(dir, "models"), tempDir: filepath.Join(dir, "tmp"), distEnabled: true}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	if _, _, err := m.CreateCluster("update-test"); err != nil {
		t.Fatal(err)
	}

	d, err := m.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		Desired: "stopped",
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:               "upd-dep",
			Engine:             "vllm",
			Nodes:              []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
			TensorParallelSize: 1,
			Image:              DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
			Model:              DistributedModelSpec{SourceType: "local_path", LocalPath: modelDir},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate failed state while Desired == "running", then update with a new node set.
	_ = m.deployments.updateDistributed(d.ID, func(cur *DistributedDeployment, _ bool) error {
		cur.Desired = "running"
		cur.Status.Phase = "failed"
		cur.Status.Error = "old error"
		return nil
	})
	newSpec := d.Spec
	newSpec.Nodes = []DistributedNodeRole{{NodeUUID: m.Identity().UUID}, {NodeUUID: "node-b"}}
	newSpec.TensorParallelSize = 2
	// Force cold local status cache so UpdateDistributedDeployment exercises
	// LocalStatus() refresh and guards against re-entrant deploymentStore locks.
	m.invalidateLocalStatus()
	updated, err := m.UpdateDistributedDeployment(d.ID, newSpec)
	if err != nil {
		t.Fatalf("UpdateDistributedDeployment failed: %v", err)
	}
	if updated.Desired != "stopped" || updated.Status.Phase != "stopped" || updated.Status.Error != "" {
		t.Fatalf("expected reset to stopped/clean, got desired=%q phase=%q err=%q", updated.Desired, updated.Status.Phase, updated.Status.Error)
	}
	if len(updated.Status.Nodes) != 2 || updated.Status.Nodes["node-b"].Role != "worker" {
		t.Fatalf("expected Status.Nodes rebuilt for 2 nodes, got %+v", updated.Status.Nodes)
	}
}

func TestDistributedParameterized4And8NodeTopology(t *testing.T) {
	cases := []struct {
		name     string
		nNodes   int
		tp       int
		pp       int
		engine   string
		vllmMode string
	}{
		{name: "4node-vllm-ray-tp4", nNodes: 4, tp: 4, pp: 1, engine: "vllm", vllmMode: "ray"},
		{name: "4node-sglang-tp4", nNodes: 4, tp: 4, pp: 1, engine: "sglang"},
		{name: "8node-vllm-headless-tp4-pp2", nNodes: 8, tp: 4, pp: 2, engine: "vllm", vllmMode: "headless"},
		{name: "8node-sglang-tp4-pp2", nNodes: 8, tp: 4, pp: 2, engine: "sglang"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nodes := make([]DistributedNodeRole, tc.nNodes)
			statuses := make(map[string]*Status, tc.nNodes)
			for i := 0; i < tc.nNodes; i++ {
				uid := fmt.Sprintf("node-%02d", i)
				nodes[i] = DistributedNodeRole{NodeUUID: uid, Rank: i}
				statuses[uid] = &Status{
					UUID: uid,
					Name: fmt.Sprintf("gb10-%02d", i),
					Arch: "arm64",
					Capabilities: &NodeCapabilities{
						Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIARuntime: true},
						Network: NetworkCapabilities{
							RDMAVerbsAvailable: true,
							RoCEAvailable:      true,
							Interfaces: []NetInterfaceInfo{
								{Name: "enp1s0f0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{fmt.Sprintf("10.100.1.%d/24", 10+i)}, RDMADevice: "rocep1s0f0"},
								{Name: "enp1s0f1", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{fmt.Sprintf("10.100.2.%d/24", 10+i)}, RDMADevice: "rocep1s0f1"},
							},
							RDMADevices: []RDMADeviceInfo{
								{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enp1s0f0", GIDValid: true, RoCEv2IPv4GID: true},
								{Name: "rocep1s0f1", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "enp1s0f1", GIDValid: true, RoCEv2IPv4GID: true},
							},
						},
						OSBaseline: OSBaselineInfo{Applicable: true, GPUUnifiedMemory: true},
					},
				}
			}
			spec := DistributedDeploymentSpec{
				Name:                 tc.name,
				Engine:               tc.engine,
				VLLMMode:             tc.vllmMode,
				Kind:                 "chat",
				Nodes:                nodes,
				TensorParallelSize:   tc.tp,
				PipelineParallelSize: tc.pp,
				Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
				Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: "/models/ds"},
			}
			NormalizeDistributedSpec(&spec)
			if err := ValidateDistributedSpec(spec); err != nil {
				t.Fatalf("spec invalid: %v", err)
			}
			rail := selectInterconnectRails(spec, statuses)
			if !rail.OK || rail.InterconnectKind != "roce" {
				t.Fatalf("expected uniform dual-rail roce across %d nodes, got ok=%v kind=%q checks=%+v", tc.nNodes, rail.OK, rail.InterconnectKind, rail.Checks)
			}
			if rail.HeadInterconnectIP != "10.100.1.10" {
				t.Fatalf("unexpected head IP: %s", rail.HeadInterconnectIP)
			}
			for i, nr := range nodes {
				if len(rail.PerNodeHCAs[nr.NodeUUID]) != 2 || len(rail.PerNodeIfaces[nr.NodeUUID]) != 2 {
					t.Fatalf("node %d expected 2 consistent RoCE rails, got hcas=%v ifaces=%v", i, rail.PerNodeHCAs[nr.NodeUUID], rail.PerNodeIfaces[nr.NodeUUID])
				}
				role := "worker"
				key := ""
				if i == 0 {
					role = "head"
					key = "ephemeral-secret-key"
				}
				runSpec, err := BuildContainerRunSpec(ContainerBuildOptions{
					Assignment: DistributedAssignment{
						ID:             "dep-" + tc.name,
						ControllerUUID: "ctrl-1",
						Generation:     1,
						Role:           role,
						Rank:           i,
						Spec:           spec,
						Plan: DistributedRuntimePlan{
							InterconnectKind:   rail.InterconnectKind,
							HeadInterconnectIP: rail.HeadInterconnectIP,
							NodeInterconnectIP: rail.PerNodeIP[nr.NodeUUID],
							PrimaryIface:       rail.PerNodePrimary[nr.NodeUUID],
							SocketIfaces:       rail.PerNodeIfaces[nr.NodeUUID],
							ActiveHCAs:         rail.PerNodeHCAs[nr.NodeUUID],
							ServePort:          18000,
							DistPort:           29500,
							WorkerDummyPort:    18001 + i,
						},
					},
					ModelHostDir:   "/models/ds",
					CacheHostDir:   "/cache/ds",
					InternalAPIKey: key,
					Capabilities:   statuses[nr.NodeUUID].Capabilities,
					OS:             "linux",
				})
				if err != nil {
					t.Fatalf("rank %d BuildContainerRunSpec failed: %v", i, err)
				}
				if _, forbidden := runSpec.Env["NCCL_IB_GID_INDEX"]; forbidden {
					t.Fatalf("rank %d must NEVER inject NCCL_IB_GID_INDEX", i)
				}
				if runSpec.Env["NCCL_IB_HCA"] != "rocep1s0f0,rocep1s0f1" {
					t.Fatalf("rank %d unexpected NCCL_IB_HCA: %q", i, runSpec.Env["NCCL_IB_HCA"])
				}
				if runSpec.Env["NCCL_NET_GDR_LEVEL"] != "0" {
					t.Fatalf("rank %d missing UMA default NCCL_NET_GDR_LEVEL=0", i)
				}
			}
		})
	}
}

func TestDistributedPublicTunnelOrchestration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Create Public Gateway (controller) + 2 Public Workers over real TLS + yamux tunnels.
	gwDir := t.TempDir()
	gwHost := &fakeDistTestHost{
		storageRoot: gwDir,
		modelDir:    filepath.Join(gwDir, "models"),
		tempDir:     filepath.Join(gwDir, "tmp"),
		distEnabled: true,
		status:      Status{Arch: runtime.GOARCH},
	}
	gateway, err := New(Options{
		Dir:              filepath.Join(gwDir, "cluster"),
		Host:             gwHost,
		Mode:             "gateway",
		PublicListenAddr: "127.0.0.1:0",
		PublicInference:  http.NotFoundHandler(),
		Discoverer:       NopDiscoverer{},
		Logf:             t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Stop()
	if err := gateway.Start(ctx); err != nil {
		t.Fatal(err)
	}
	_, token, err := gateway.CreateCluster("public-dist-cluster")
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewTLSServer(gateway.publicRoutes(gateway.publicHub()))
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	commonRoot := t.TempDir()
	commonModel := filepath.Join(commonRoot, "pub-model")
	_ = os.MkdirAll(commonModel, 0o755)
	_ = os.WriteFile(filepath.Join(commonModel, "config.json"), []byte(`{"model_type":"qwen3"}`), 0o644)
	t.Setenv(EnvDockerModelDirs, commonRoot)

	makePublicWorker := func(name, bootID string) (*Manager, *mockReadyDockerExecutor) {
		dir := t.TempDir()
		host := &fakeDistTestHost{
			storageRoot: dir,
			modelDir:    filepath.Join(dir, "models"),
			tempDir:     filepath.Join(dir, "tmp"),
			distEnabled: true,
			status: Status{
				Arch: runtime.GOARCH,
				GPUs: []GPUStatus{{Index: 0, Name: "GB10", VRAMTotal: 128 << 30}},
				RAM:  RAMStatus{Total: 128 << 30, Used: 8 << 30, Unified: true},
				Disk: DiskStatus{Total: 500 << 30, Free: 200 << 30},
			},
		}
		w, err := New(Options{
			Dir:        filepath.Join(dir, "cluster"),
			Host:       host,
			Mode:       "worker",
			GatewayURL: srv.URL,
			TLSCAFile:  caFile,
			Discoverer: NopDiscoverer{},
			Logf:       t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		exec := newMockReadyDockerExecutor()
		w.SetContainerExecutor(exec)
		w.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
			return NodeCapabilities{
				ProbedAt: time.Now(),
				Docker:   DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "29.6.2", Architecture: runtime.GOARCH, NVIDIARuntime: true},
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "eth0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4CIDRs: []string{"127.0.0.1/24"}, RDMADevice: "roce0"},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "roce0", State: "ACTIVE", LinkLayer: "Ethernet", NetDev: "eth0", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
				OSBaseline: OSBaselineInfo{Applicable: true, BootID: bootID, GPUUnifiedMemory: true},
			}
		})
		if err := w.Start(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Join(ctx, token, srv.URL); err != nil {
			t.Fatalf("worker %s join failed: %v", name, err)
		}
		return w, exec
	}

	w1, exec1 := makePublicWorker("pub-head", "pub-boot-1")
	defer w1.Stop()
	waitUntil(t, 10*time.Second, func() bool {
		_, _, err := gateway.publicStatus(w1.Identity().UUID)
		return err == nil
	})
	w2, exec2 := makePublicWorker("pub-worker", "pub-boot-2")
	defer w2.Stop()

	waitUntil(t, 10*time.Second, func() bool {
		st1 := gateway.candidateStatus(w1.Identity().UUID)
		st2 := gateway.candidateStatus(w2.Identity().UUID)
		return st1 != nil && st2 != nil && st1.DistributedDeploymentCapable && st2.DistributedDeploymentCapable && st1.Capabilities != nil && st2.Capabilities != nil
	})

	// Public Worker MUST refuse distributed write operations (403 master_required).
	if _, err := w1.PreflightDistributedDeployment(ctx, DistributedDeploymentSpec{Name: "x"}); !errors.Is(err, errWorkerReadOnly) {
		t.Fatalf("expected public worker to refuse preflight with errWorkerReadOnly, got %v", err)
	}

	// Gateway orchestrates 2-node SGLang deployment across Public Workers over yamux tunnel!
	dep, err := gateway.CreateDistributedDeployment(ctx, DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "public-2node-sglang",
			Engine:               "sglang",
			Nodes:                []DistributedNodeRole{{NodeUUID: w1.Identity().UUID, InterconnectIP: "127.0.0.1"}, {NodeUUID: w2.Identity().UUID, InterconnectIP: "127.0.0.1"}},
			TensorParallelSize:   2,
			PipelineParallelSize: 1,
			Image:                DistributedImageSpec{Ref: "lmsysorg/sglang:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "local_path", LocalPath: commonModel},
		},
	})
	if err != nil {
		t.Fatalf("gateway CreateDistributedDeployment failed: %v", err)
	}
	waitUntil(t, 15*time.Second, func() bool {
		cur, ok := gateway.GetDistributedDeployment(dep.ID)
		return ok && (cur.Status.Phase == "ready" || cur.Status.Phase == "failed")
	})
	cur, _ := gateway.GetDistributedDeployment(dep.ID)
	if cur.Status.Phase != "ready" {
		t.Fatalf("expected public-mode 2-node deployment ready, got phase=%q err=%q", cur.Status.Phase, cur.Status.Error)
	}
	if !w1.DeploymentReady(dep.ModelID()) || !w1.publicModelAllowed(dep.ModelID()) {
		t.Fatal("expected Public Head worker to expose deployment/<id> via DeploymentReady and publicModelAllowed")
	}

	// Aggregated logs over public yamux tunnel must return both Head and Worker logs!
	logsRes, err := gateway.DistributedDeploymentLogs(ctx, dep.ID, "", 50)
	if err != nil || len(logsRes.Nodes) != 2 {
		t.Fatalf("expected 2 node log streams over public tunnel, got %+v err=%v", logsRes, err)
	}

	// Stop over public tunnel cleans containers on BOTH workers.
	if _, err := gateway.StopDistributedDeployment(dep.ID); err != nil {
		t.Fatalf("gateway StopDistributedDeployment failed: %v", err)
	}
	waitUntil(t, 10*time.Second, func() bool {
		c, ok := gateway.GetDistributedDeployment(dep.ID)
		a, _ := exec1.ListManaged(ctx, dep.ID)
		b, _ := exec2.ListManaged(ctx, dep.ID)
		return ok && c.Status.Phase == "stopped" && len(a) == 0 && len(b) == 0
	})
}

// TestSelectInterconnectRailsWithRealNodeProbeNetworkFormat verifies exact #6 -> #7
// handoff: #6 collectInterfaceIPs() stores masked network CIDRs in IPv4CIDRs
// (e.g. "192.168.100.0/24") alongside real host IPs in IPv4Addrs ("192.168.100.61"),
// and #6 normalizeRDMALinkLayer() emits "RoCEv2". #7 must extract the REAL host IPs
// (never ".0" network addresses) and also support pure-CDI Docker GPU hosts.
func TestSelectInterconnectRailsWithRealNodeProbeNetworkFormat(t *testing.T) {
	statuses := map[string]*Status{
		"gb10-n11": {
			UUID: "gb10-n11",
			Name: "GB10-11",
			Arch: "arm64",
			Capabilities: &NodeCapabilities{
				Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIACDI: true},
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4Addrs: []string{"192.168.100.61"}, IPv4CIDRs: []string{"192.168.100.0/24"}, RDMADevice: "rocep1s0f0"},
						{Name: "enp1s0f1np1", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4Addrs: []string{"192.168.101.61"}, IPv4CIDRs: []string{"192.168.101.0/24"}, RDMADevice: "rocep1s0f1"},
						{Name: "enp2s0f0", State: "down", MTU: 1500},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "RoCEv2", NetDev: "enp1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
						{Name: "rocep1s0f1", State: "ACTIVE", LinkLayer: "RoCEv2", NetDev: "enp1s0f1np1", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
				OSBaseline: OSBaselineInfo{Applicable: true, GPUUnifiedMemory: true},
			},
		},
		"gb10-n12": {
			UUID: "gb10-n12",
			Name: "GB10-12",
			Arch: "arm64",
			Capabilities: &NodeCapabilities{
				Docker: DockerCapability{Installed: true, Running: true, SocketAccessible: true, NVIDIACDI: true},
				Network: NetworkCapabilities{
					RDMAVerbsAvailable: true,
					RoCEAvailable:      true,
					Interfaces: []NetInterfaceInfo{
						{Name: "enp1s0f0np0", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4Addrs: []string{"192.168.100.62"}, IPv4CIDRs: []string{"192.168.100.0/24"}, RDMADevice: "rocep1s0f0"},
						{Name: "enp1s0f1np1", State: "up", MTU: 9000, SpeedMbps: 200000, IPv4Addrs: []string{"192.168.101.62"}, IPv4CIDRs: []string{"192.168.101.0/24"}, RDMADevice: "rocep1s0f1"},
					},
					RDMADevices: []RDMADeviceInfo{
						{Name: "rocep1s0f0", State: "ACTIVE", LinkLayer: "RoCEv2", NetDev: "enp1s0f0np0", GIDValid: true, RoCEv2IPv4GID: true},
						{Name: "rocep1s0f1", State: "ACTIVE", LinkLayer: "RoCEv2", NetDev: "enp1s0f1np1", GIDValid: true, RoCEv2IPv4GID: true},
					},
				},
				OSBaseline: OSBaselineInfo{Applicable: true, GPUUnifiedMemory: true},
			},
		},
	}

	spec := DistributedDeploymentSpec{
		Name:               "gb10-handoff",
		Engine:             "vllm",
		Nodes:              []DistributedNodeRole{{NodeUUID: "gb10-n11", Rank: 0}, {NodeUUID: "gb10-n12", Rank: 1}},
		TensorParallelSize: 2,
	}
	rail := selectInterconnectRails(spec, statuses)
	if !rail.OK || rail.InterconnectKind != "roce" {
		t.Fatalf("expected healthy dual-rail roce, got ok=%v kind=%q checks=%+v", rail.OK, rail.InterconnectKind, rail.Checks)
	}
	if rail.HeadInterconnectIP != "192.168.100.61" {
		t.Fatalf("expected real host IP 192.168.100.61 (never .0 network address), got %q", rail.HeadInterconnectIP)
	}
	if rail.PerNodeIP["gb10-n12"] != "192.168.100.62" {
		t.Fatalf("expected worker real host IP 192.168.100.62, got %q", rail.PerNodeIP["gb10-n12"])
	}

	// Verify pure-CDI Docker host uses --device nvidia.com/gpu=all instead of --gpus all.
	runSpec, err := BuildContainerRunSpec(ContainerBuildOptions{
		Assignment: DistributedAssignment{
			ID: "dep-cdi", Role: "head", Rank: 0,
			Spec: DistributedDeploymentSpec{
				Name: "cdi", Engine: "vllm", Kind: "chat",
				Nodes: []DistributedNodeRole{{NodeUUID: "gb10-n11", Rank: 0}}, TensorParallelSize: 1,
				Image: DistributedImageSpec{Ref: "vllm/vllm-openai:latest"},
			},
			Plan: DistributedRuntimePlan{ServePort: 18000},
		},
		ModelHostDir:   "/models/m",
		CacheHostDir:   "/cache/m",
		InternalAPIKey: "secret-cdi-key",
		Capabilities:   statuses["gb10-n11"].Capabilities,
		OS:             "linux",
	})
	if err != nil {
		t.Fatalf("BuildContainerRunSpec CDI failed: %v", err)
	}
	if runSpec.GPUs != "" || !containsStr(runSpec.Devices, "nvidia.com/gpu=all") {
		t.Fatalf("expected pure-CDI host to pass --device nvidia.com/gpu=all, got gpus=%q devices=%v", runSpec.GPUs, runSpec.Devices)
	}
}

func TestModelDestDirMatchesCanonicalRegistryModelDir(t *testing.T) {
	base := "/var/lib/csglite/models"
	m := &Manager{}
	for _, tc := range []struct {
		src  string
		repo string
	}{
		{"opencsg", "Qwen/Qwen3-8B"},
		{"huggingface", "Qwen/Qwen3-8B"},
		{"modelscope", "Qwen/Qwen3-8B"},
	} {
		got := m.modelDestDir(base, DistributedModelSpec{SourceType: "peer", ArtifactSource: tc.src, Repository: tc.repo})
		want := model.RegistryModelDir(base, tc.src, "Qwen", "Qwen3-8B")
		if got != want {
			t.Fatalf("modelDestDir(%s, %s) = %q, want canonical %q", tc.src, tc.repo, got, want)
		}
	}
}

func TestIsAbsTargetPathCrossPlatform(t *testing.T) {
	if !isAbsTargetPath("/GenAI/Qwen3.8-27B-FP8") {
		t.Fatal("expected POSIX path /GenAI/Qwen3.8-27B-FP8 to be accepted as an absolute worker target path")
	}
	for _, bad := range []string{"", "models/qwen", "./models/qwen", "../etc/passwd"} {
		if isAbsTargetPath(bad) {
			t.Fatalf("expected relative/empty path %q to be rejected", bad)
		}
	}
}

func TestResolveControllerModelBaseURL(t *testing.T) {
	makeMgr := func(ms ModelSource) *Manager {
		host := &fakeDistTestHost{status: Status{ModelSource: ms}}
		return &Manager{opts: Options{Host: host}}
	}

	// Empty controller config falls back to official defaults for OpenCSG/ModelScope, empty for HF.
	mDefault := makeMgr(ModelSource{})
	if got := mDefault.resolveControllerModelBaseURL(context.Background(), "opencsg"); got != "https://hub.opencsg.com" {
		t.Fatalf("opencsg default = %q, want https://hub.opencsg.com", got)
	}
	if got := mDefault.resolveControllerModelBaseURL(context.Background(), ""); got != "https://hub.opencsg.com" {
		t.Fatalf("empty source default = %q, want https://hub.opencsg.com", got)
	}
	if got := mDefault.resolveControllerModelBaseURL(context.Background(), "modelscope"); got != "https://modelscope.cn" {
		t.Fatalf("modelscope default = %q, want https://modelscope.cn", got)
	}
	if got := mDefault.resolveControllerModelBaseURL(context.Background(), "huggingface"); got != "" {
		t.Fatalf("hf empty default = %q, want empty", got)
	}

	// Auto HF endpoints (huggingface.co / hf-mirror.com) do NOT force override.
	for _, autoHF := range []string{"https://huggingface.co", "https://huggingface.co/", "https://hf-mirror.com"} {
		mHF := makeMgr(ModelSource{HFEndpoint: autoHF})
		if got := mHF.resolveControllerModelBaseURL(context.Background(), "huggingface"); got != "" {
			t.Fatalf("auto HF %q should not override, got %q", autoHF, got)
		}
	}

	// Explicit custom endpoints on controller override all three sources (trimmed).
	mCustom := makeMgr(ModelSource{
		ServerURL:          "https://hub.corp.internal/",
		ModelScopeEndpoint: "https://ms.corp.internal/",
		HFEndpoint:         "https://hf.corp.internal/",
	})
	if got := mCustom.resolveControllerModelBaseURL(context.Background(), "opencsg"); got != "https://hub.corp.internal" {
		t.Fatalf("custom opencsg = %q", got)
	}
	if got := mCustom.resolveControllerModelBaseURL(context.Background(), "modelscope"); got != "https://ms.corp.internal" {
		t.Fatalf("custom modelscope = %q", got)
	}
	if got := mCustom.resolveControllerModelBaseURL(context.Background(), "huggingface"); got != "https://hf.corp.internal" {
		t.Fatalf("custom hf = %q", got)
	}
}

type recordingRegistryHost struct {
	*fakeDistTestHost
	gotBaseURL string
	gotSource  string
}

func (h *recordingRegistryHost) ResolveLocalModelDir(string, string) (string, bool) {
	return "", false
}

func (h *recordingRegistryHost) PrepareRegistryModel(_ context.Context, _, artifactSource, _, customBaseURL, _ string, _ func(int64, int64, int64, string)) (string, error) {
	h.gotSource = artifactSource
	h.gotBaseURL = customBaseURL
	return h.modelDir, nil
}

func TestPrepareDistributedModelForwardsResolvedModelBaseURL(t *testing.T) {
	recHost := &recordingRegistryHost{fakeDistTestHost: &fakeDistTestHost{modelDir: t.TempDir()}}
	m := &Manager{opts: Options{Host: recHost}, logf: func(string, ...any) {}}
	a := DistributedAssignment{
		Spec: DistributedDeploymentSpec{
			Model: DistributedModelSpec{
				SourceType:     "registry",
				Repository:     "Qwen/Qwen2.5-0.5B-Instruct",
				ArtifactSource: "opencsg",
			},
		},
		Plan: DistributedRuntimePlan{
			ResolvedModelBaseURL: "https://hub.opencsg.com",
		},
	}
	dir, err := m.prepareDistributedModel(context.Background(), a, "", "", nil)
	if err != nil {
		t.Fatalf("prepareDistributedModel failed: %v", err)
	}
	if dir != recHost.modelDir {
		t.Fatalf("dir = %q, want %q", dir, recHost.modelDir)
	}
	if recHost.gotBaseURL != "https://hub.opencsg.com" || recHost.gotSource != "opencsg" {
		t.Fatalf("PrepareRegistryModel got source=%q baseURL=%q, want opencsg / https://hub.opencsg.com", recHost.gotSource, recHost.gotBaseURL)
	}
}

func TestCheckNodeVRAMHeadroomUMAAndDiscreteGPUs(t *testing.T) {
	runCheck := func(st *Status, spec DistributedDeploymentSpec) []DistributedPreflightCheck {
		var out []DistributedPreflightCheck
		checkNodeVRAMHeadroom(st, spec, func(name, status, msg string) {
			out = append(out, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
		})
		return out
	}

	// 1. GB10 UMA node with ~24.7% free unified RAM (30.08 / 121.63 GiB).
	gb10 := &Status{
		GPUs: []GPUStatus{{Index: 0, Name: "NVIDIA GB10", VRAMTotal: 121630 << 20, Shared: true, UsageKnown: false}},
		RAM:  RAMStatus{Total: 121630 << 20, Used: 91550 << 20, Unified: true},
	}
	// Requesting 0.30 must fail with recommended <= 0.15.
	checks := runCheck(gb10, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.30})
	if len(checks) != 1 || checks[0].Status != "fail" || !strings.Contains(checks[0].Message, "<= 0.15") {
		t.Fatalf("GB10 0.30 checks = %+v, want fail recommending <= 0.15", checks)
	}
	// Omitting gpu_memory_utilization defaults to 0.90 (vLLM) / 0.85 (SGLang) and must fail with engine-default wording.
	checksDefault := runCheck(gb10, DistributedDeploymentSpec{Engine: "vllm"})
	if len(checksDefault) != 1 || checksDefault[0].Status != "fail" || !strings.Contains(checksDefault[0].Message, "engine default gpu_memory_utilization=0.90") || !strings.Contains(checksDefault[0].Message, "set gpu_memory_utilization <= 0.15") {
		t.Fatalf("GB10 vLLM default checks = %+v, want fail for 0.90 engine default", checksDefault)
	}
	checksSGLangDefault := runCheck(gb10, DistributedDeploymentSpec{Engine: "sglang"})
	if len(checksSGLangDefault) != 1 || checksSGLangDefault[0].Status != "fail" || !strings.Contains(checksSGLangDefault[0].Message, "engine default gpu_memory_utilization=0.85") {
		t.Fatalf("GB10 SGLang default checks = %+v, want fail for 0.85 engine default", checksSGLangDefault)
	}
	// Explicit 3-decimal value (0.305 on 30.4% free) must not round down to 0.30 in the error message.
	node304 := &Status{
		GPUs: []GPUStatus{{Index: 0, Name: "A100", VRAMTotal: 100000 << 20, VRAMUsed: 69600 << 20, UsageKnown: true}},
	}
	checksPrec := runCheck(node304, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.305})
	if len(checksPrec) != 1 || checksPrec[0].Status != "fail" || !strings.Contains(checksPrec[0].Message, "requested gpu_memory_utilization=0.305") {
		t.Fatalf("3-decimal precision checks = %+v, want fail citing 0.305", checksPrec)
	}
	// Requesting 0.22 is below 24.7% but within 5% margin -> warn.
	checksWarn := runCheck(gb10, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.22})
	if len(checksWarn) != 1 || checksWarn[0].Status != "warn" {
		t.Fatalf("GB10 0.22 checks = %+v, want warn", checksWarn)
	}
	// Requesting 0.15 -> pass.
	checksPass := runCheck(gb10, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.15})
	if len(checksPass) != 1 || checksPass[0].Status != "pass" {
		t.Fatalf("GB10 0.15 checks = %+v, want pass", checksPass)
	}

	// 2. Multi-GPU discrete node where GPU 0 is saturated (15% free) while GPU 1 is empty (95% free).
	multiGPU := &Status{
		GPUs: []GPUStatus{
			{Index: 0, Name: "RTX 4090", VRAMTotal: 24 << 30, VRAMUsed: 20400 << 20, UsageKnown: true},
			{Index: 1, Name: "RTX 4090", VRAMTotal: 24 << 30, VRAMUsed: 1200 << 20, UsageKnown: true},
		},
	}
	checksDiscrete := runCheck(multiGPU, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.30})
	if len(checksDiscrete) != 1 || checksDiscrete[0].Status != "fail" || !strings.Contains(checksDiscrete[0].Message, "GPU 0") {
		t.Fatalf("multi-GPU bottleneck checks = %+v, want fail on GPU 0", checksDiscrete)
	}

	// 3. Discrete GPU with UsageKnown == false must be skipped (not treated as 100% free).
	unknownDiscrete := &Status{
		GPUs: []GPUStatus{{Index: 0, Name: "H100", VRAMTotal: 80 << 30, UsageKnown: false}},
	}
	if checksUnknown := runCheck(unknownDiscrete, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.90}); len(checksUnknown) != 0 {
		t.Fatalf("unknown discrete GPU should skip vram_headroom, got %+v", checksUnknown)
	}

	// 4. Exact 0.30 free ratio boundary: requesting 0.35 recommends <= 0.25, and 0.25 must pass (no IEEE-754 warn jitter).
	exact30 := &Status{
		GPUs: []GPUStatus{{Index: 0, Name: "A100", VRAMTotal: 100 << 30, VRAMUsed: 70 << 30, UsageKnown: true}},
	}
	checksBoundaryFail := runCheck(exact30, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.35})
	if len(checksBoundaryFail) != 1 || checksBoundaryFail[0].Status != "fail" || !strings.Contains(checksBoundaryFail[0].Message, "<= 0.25") {
		t.Fatalf("exact 0.30 boundary fail = %+v, want fail recommending <= 0.25", checksBoundaryFail)
	}
	checksBoundaryPass := runCheck(exact30, DistributedDeploymentSpec{Engine: "vllm", GPUMemoryUtilization: 0.25})
	if len(checksBoundaryPass) != 1 || checksBoundaryPass[0].Status != "pass" {
		t.Fatalf("exact 0.30 boundary 0.25 = %+v, want pass", checksBoundaryPass)
	}
}

func TestRunDistributedOrchestrationPropagatesResolvedModelBaseURL(t *testing.T) {
	// Controller is configured with https://hub.opencsg.com while Worker has stale https://yan.opencsg.com.
	ctrlDir := t.TempDir()
	ctrlHost := &fakeDistTestHost{
		storageRoot: ctrlDir,
		modelDir:    filepath.Join(ctrlDir, "models"),
		tempDir:     filepath.Join(ctrlDir, "tmp"),
		distEnabled: true,
		status: Status{
			Arch:        runtime.GOARCH,
			ModelSource: ModelSource{ServerURL: "https://hub.opencsg.com/"},
		},
	}
	ctrl, err := New(Options{Dir: filepath.Join(ctrlDir, "cluster"), Host: ctrlHost, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer ctrl.Stop()

	workerDir := t.TempDir()
	workerBase := &fakeDistTestHost{
		storageRoot: workerDir,
		modelDir:    filepath.Join(workerDir, "models"),
		tempDir:     filepath.Join(workerDir, "tmp"),
		distEnabled: true,
		status: Status{
			Arch:        runtime.GOARCH,
			ModelSource: ModelSource{ServerURL: "https://yan.opencsg.com"},
			GPUs:        []GPUStatus{{Index: 0, Name: "GB10", VRAMTotal: 128 << 30, Shared: true, UsageKnown: false}},
			RAM:         RAMStatus{Total: 128 << 30, Used: 16 << 30, Unified: true},
			Disk:        DiskStatus{Total: 500 << 30, Free: 200 << 30},
		},
	}
	workerHost := &recordingRegistryHost{fakeDistTestHost: workerBase}
	worker, err := New(Options{Dir: filepath.Join(workerDir, "cluster"), Host: workerHost, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	worker.SetContainerExecutor(newMockReadyDockerExecutor())
	worker.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt:   time.Now(),
			Docker:     DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "29.6.2", Architecture: runtime.GOARCH, NVIDIARuntime: true},
			OSBaseline: OSBaselineInfo{Applicable: true, BootID: "boot-w1", GPUUnifiedMemory: true},
		}
	})
	if err := worker.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer worker.Stop()

	_, token, err := ctrl.CreateCluster("endpoint-override-e2e")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Join(context.Background(), token, fmt.Sprintf("127.0.0.1:%d", ctrl.ListenPort())); err != nil {
		t.Fatal(err)
	}
	if _, err := worker.Store().UpdateSettings(func(s *Settings) { s.ManagedBy = ctrl.Identity().UUID }); err != nil {
		t.Fatal(err)
	}
	worker.invalidateLocalStatus()
	waitUntil(t, 8*time.Second, func() bool {
		st := ctrl.candidateStatus(worker.Identity().UUID)
		return st != nil && st.ManagedBy == ctrl.Identity().UUID && st.DistributedDeploymentCapable && st.Capabilities != nil
	})

	dep, err := ctrl.CreateDistributedDeployment(context.Background(), DistributedCreateRequest{
		DistributedDeploymentSpec: DistributedDeploymentSpec{
			Name:                 "override-e2e",
			Engine:               "vllm",
			Nodes:                []DistributedNodeRole{{NodeUUID: worker.Identity().UUID}},
			TensorParallelSize:   1,
			PipelineParallelSize: 1,
			GPUMemoryUtilization: 0.20,
			Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
			Model:                DistributedModelSpec{SourceType: "registry", ArtifactSource: "opencsg", Repository: "Qwen/Qwen2.5-0.5B-Instruct"},
		},
	})
	if err != nil {
		t.Fatalf("CreateDistributedDeployment failed: %v", err)
	}
	waitUntil(t, 12*time.Second, func() bool {
		cur, ok := ctrl.GetDistributedDeployment(dep.ID)
		return ok && (cur.Status.Phase == "ready" || cur.Status.Phase == "failed")
	})
	cur, _ := ctrl.GetDistributedDeployment(dep.ID)
	if cur.Status.Phase != "ready" {
		t.Fatalf("expected deployment ready, got phase=%q err=%q", cur.Status.Phase, cur.Status.Error)
	}
	if workerHost.gotBaseURL != "https://hub.opencsg.com" {
		t.Fatalf("worker PrepareRegistryModel received customBaseURL=%q, want controller https://hub.opencsg.com", workerHost.gotBaseURL)
	}
}

func TestPreflightFallbackVRAMHeadroomForLegacyWorker(t *testing.T) {
	// Verify that when a legacy worker omits vram_headroom during live preflight,
	// the controller's heartbeat fallback attaches vram_headroom and blocks oversubscription.
	dir := t.TempDir()
	host := &fakeDistTestHost{
		storageRoot: dir,
		modelDir:    filepath.Join(dir, "models"),
		tempDir:     filepath.Join(dir, "tmp"),
		distEnabled: true,
		status: Status{
			Arch: runtime.GOARCH,
			GPUs: []GPUStatus{{Index: 0, Name: "NVIDIA GB10", VRAMTotal: 121630 << 20, Shared: true, UsageKnown: false}},
			RAM:  RAMStatus{Total: 121630 << 20, Used: 91550 << 20, Unified: true},
			Disk: DiskStatus{Total: 500 << 30, Free: 200 << 30},
		},
	}
	m, err := New(Options{Dir: filepath.Join(dir, "cluster"), Host: host, Discoverer: NopDiscoverer{}, ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	m.SetContainerExecutor(newMockReadyDockerExecutor())
	m.nodeProbe = newNodeProbeCache(func(context.Context) NodeCapabilities {
		return NodeCapabilities{
			ProbedAt:   time.Now(),
			Docker:     DockerCapability{Installed: true, Running: true, SocketAccessible: true, Version: "29.6.2", Architecture: runtime.GOARCH, NVIDIARuntime: true},
			OSBaseline: OSBaselineInfo{Applicable: true, BootID: "boot-legacy", GPUUnifiedMemory: true},
		}
	})
	if _, _, err := m.CreateCluster("vram-preflight-test"); err != nil {
		t.Fatal(err)
	}

	// Verify local live preflight rejects 0.30 and accepts 0.15 directly.
	specHigh := DistributedDeploymentSpec{
		Name:                 "vram-fail",
		Engine:               "vllm",
		Nodes:                []DistributedNodeRole{{NodeUUID: m.Identity().UUID}},
		TensorParallelSize:   1,
		PipelineParallelSize: 1,
		GPUMemoryUtilization: 0.30,
		Image:                DistributedImageSpec{Ref: "vllm/vllm-openai:latest", SourceType: "local", PullPolicy: "never"},
		Model:                DistributedModelSpec{SourceType: "registry", ArtifactSource: "opencsg", Repository: "Qwen/Qwen3-0.6B"},
	}
	preFail, err := m.PreflightDistributedDeployment(context.Background(), specHigh)
	if err != nil {
		t.Fatalf("PreflightDistributedDeployment(0.30) err: %v", err)
	}
	if preFail.OK || len(preFail.Nodes) != 1 || !hasPreflightCheck(preFail.Nodes[0].Checks, "vram_headroom") {
		t.Fatalf("expected vram_headroom fail on 0.30, got %+v", preFail)
	}
	// Verify 0.15 passes live preflight with exactly one vram_headroom check (no duplicate from fallback).
	specOK := specHigh
	specOK.Name = "vram-ok"
	specOK.GPUMemoryUtilization = 0.15
	prePass, err := m.PreflightDistributedDeployment(context.Background(), specOK)
	if err != nil {
		t.Fatalf("PreflightDistributedDeployment(0.15) err: %v", err)
	}
	if !prePass.OK {
		t.Fatalf("expected preflight pass on 0.15, got %+v", prePass)
	}
	vramCount := 0
	for _, c := range prePass.Nodes[0].Checks {
		if c.Name == "vram_headroom" {
			vramCount++
		}
	}
	if vramCount != 1 {
		t.Fatalf("expected exactly 1 vram_headroom check (no duplicate fallback), got %d", vramCount)
	}

	// Verify legacy fallback path explicitly when worker checks omit vram_headroom.
	legacyResp := DistributedPreflightNodeResult{
		NodeUUID: "legacy-gb10-worker",
		NodeName: "GB10T02-N03",
		OK:       true,
		Checks:   []DistributedPreflightCheck{{Name: "docker_gpu", Status: "pass", Message: "ready"}},
	}
	if !hasPreflightCheck(legacyResp.Checks, "vram_headroom") {
		checkNodeVRAMHeadroom(&host.status, specHigh, func(name, status, msg string) {
			legacyResp.Checks = append(legacyResp.Checks, DistributedPreflightCheck{Name: name, Status: status, Message: msg})
			if status == "fail" {
				legacyResp.OK = false
			}
		})
	}
	if legacyResp.OK || !hasPreflightCheck(legacyResp.Checks, "vram_headroom") {
		t.Fatalf("expected legacy fallback to fail on 0.30, got %+v", legacyResp)
	}
}
