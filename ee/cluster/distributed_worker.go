// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// distributedWorkerRun tracks one active per-deployment goroutine/container on
// this node (Head or Worker). Multiple N=1 deployments may run concurrently.
type distributedWorkerRun struct {
	generation     uint64
	stage          string
	cancel         context.CancelFunc
	containerID    string
	modelHostDir   string
	internalAPIKey string
	runtimeMu      sync.Mutex
	runtimeErr     error
}

func (r *distributedWorkerRun) setRuntimeErr(err error) {
	r.runtimeMu.Lock()
	defer r.runtimeMu.Unlock()
	if r.runtimeErr == nil && err != nil {
		r.runtimeErr = err
	}
}

func (r *distributedWorkerRun) getRuntimeErr() error {
	r.runtimeMu.Lock()
	defer r.runtimeMu.Unlock()
	return r.runtimeErr
}

func (m *Manager) dockerExecutor() ContainerExecutor {
	m.distMu.Lock()
	defer m.distMu.Unlock()
	if m.distExec != nil {
		return m.distExec
	}
	m.distExec = newCLIDockerExecutor(m.distributedTempDir())
	return m.distExec
}

// SetContainerExecutor injects a custom ContainerExecutor (e.g., FakeDockerExecutor in tests).
func (m *Manager) SetContainerExecutor(exec ContainerExecutor) {
	m.distMu.Lock()
	defer m.distMu.Unlock()
	m.distExec = exec
}

func (m *Manager) distributedTempDir() string {
	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok && strings.TrimSpace(dh.TempDir()) != "" {
		return dh.TempDir()
	}
	return filepath.Join(filepath.Dir(m.opts.Dir), "tmp")
}

func (m *Manager) distributedStorageRoot() string {
	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok && strings.TrimSpace(dh.StorageRoot()) != "" {
		return dh.StorageRoot()
	}
	return filepath.Dir(m.opts.Dir)
}

// receiveDistributedAssignment processes POST /cluster/v1/distributed/assign on
// a cluster node. Transient credentials live only in req and are NEVER persisted.
func (m *Manager) receiveDistributedAssignment(controller string, req DistributedAssignRequest) (DistributedAssignResponse, error) {
	incoming := req.Assignment
	if incoming.ID == "" || incoming.ControllerUUID == "" {
		return DistributedAssignResponse{}, errors.New("invalid distributed assignment")
	}
	if incoming.ControllerUUID != controller {
		return DistributedAssignResponse{}, errors.New("controller UUID does not match peer")
	}
	if !m.deploymentAuthorized(controller) {
		m.logf("cluster: rejected distributed assignment %s stage=%s from unauthorized controller=%s", shortUUID(incoming.ID), incoming.Stage, shortUUID(controller))
		return DistributedAssignResponse{}, errors.New("this node has not authorized the controller")
	}
	// Defense-in-depth: refuse starting/preparing workloads on unlicensed nodes
	// while always permitting status/stop/delete even after license expiration.
	if (incoming.Stage == "prepare_image" || incoming.Stage == "prepare_model" || incoming.Stage == "start") && !m.distributedClusterEnabled() {
		m.logf("cluster: rejected distributed assignment %s stage=%s: Enterprise distributed cluster license not active", shortUUID(incoming.ID), incoming.Stage)
		return DistributedAssignResponse{}, errors.New("distributed cluster Enterprise license is not active on this node")
	}
	// Clear any secrets before persisting the assignment receipt.
	incoming.Spec.Image.RegistryAuth = nil
	incoming.Spec.Model.AuthToken = ""

	if incoming.Stage == "status" {
		if existing, ok := m.deployments.getDistributedAssignment(incoming.ID); ok && existing.ControllerUUID == controller {
			return DistributedAssignResponse{Status: existing.Status}, nil
		}
		return DistributedAssignResponse{
			Status: DistributedNodeStatus{
				NodeUUID:  m.identity.UUID,
				NodeName:  m.identity.DisplayName(),
				Role:      incoming.Role,
				Rank:      incoming.Rank,
				Phase:     "stopped",
				UpdatedAt: time.Now().UTC(),
			},
		}, nil
	}

	// Optional ephemeral peer server launch for public-mode worker-to-worker transfer.
	if req.StartEphemeralServe != "" {
		return m.startNodeEphemeralTransfer(incoming, req.StartEphemeralServe)
	}

	// Read localBootID BEFORE acquiring m.deployments.mu to avoid re-entrant lock via LocalStatus().
	bootID := m.localBootID()

	// Store assignment receipt fenced by generation.
	var stored DistributedAssignment
	err := m.deployments.updateDistributedAssignment(incoming.ID, func(cur *DistributedAssignment, exists bool) error {
		if exists && cur.ControllerUUID != controller && cur.Desired != "deleted" {
			return errors.New("deployment belongs to another controller")
		}
		if exists && incoming.Generation < cur.Generation {
			return errors.New("stale distributed deployment generation")
		}
		sameStage := exists && cur.Generation == incoming.Generation && cur.Stage == incoming.Stage && cur.Desired == incoming.Desired
		if sameStage {
			stored = *cur
			return nil
		}
		next := incoming
		next.Status = DistributedNodeStatus{
			NodeUUID:       m.identity.UUID,
			NodeName:       m.identity.DisplayName(),
			Role:           incoming.Role,
			Rank:           incoming.Rank,
			InterconnectIP: incoming.Plan.NodeInterconnectIP,
			BootID:         bootID,
			UpdatedAt:      time.Now().UTC(),
		}
		switch incoming.Stage {
		case "prepare_image":
			next.Status.Phase = "pulling_image"
		case "prepare_model":
			next.Status.Phase = "syncing_model"
		case "start":
			next.Status.Phase = "starting"
		case "stop":
			next.Status.Phase = "stopping"
		case "delete":
			next.Status.Phase = "deleting"
		default:
			next.Status.Phase = "pending"
		}
		*cur = next
		stored = next
		return nil
	})
	if err != nil {
		return DistributedAssignResponse{}, err
	}

	// Dispatch async worker execution for this stage if not already running it.
	m.logf("cluster: worker accepted distributed stage id=%s gen=%d stage=%s role=%s rank=%d controller=%s",
		shortUUID(stored.ID), stored.Generation, stored.Stage, stored.Role, stored.Rank, shortUUID(controller))
	m.dispatchDistributedWorkerStage(stored, req.RegistryAuth.Clone(), req.ModelAuthToken, req.EphemeralPeerToken)
	if latest, ok := m.deployments.getDistributedAssignment(incoming.ID); ok {
		return DistributedAssignResponse{Status: latest.Status}, nil
	}
	return DistributedAssignResponse{Status: stored.Status}, nil
}

func (m *Manager) startNodeEphemeralTransfer(a DistributedAssignment, kind string) (DistributedAssignResponse, error) {
	bindIP := strings.TrimSpace(a.Plan.NodeInterconnectIP)
	if bindIP == "" {
		return DistributedAssignResponse{}, errors.New("interconnect IP required for ephemeral peer transfer")
	}
	var handler http.Handler
	switch kind {
	case "image":
		exec := m.dockerExecutor()
		ref := a.Spec.Image.Ref
		if _, err := exec.ImageInspect(context.Background(), ref); err != nil {
			return DistributedAssignResponse{}, fmt.Errorf("image %q not present on source node", ref)
		}
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("ref") != ref {
				http.Error(w, "ref mismatch", http.StatusBadRequest)
				return
			}
			m.streamDockerImageGzip(r.Context(), w, exec, ref)
		})
	case "model":
		modelID := modelClusterLookupID(a.Spec.Model.Repository, a.Spec.Model.ArtifactSource)
		bundle, err := m.opts.Host.ModelBundle(modelID)
		if err != nil {
			return DistributedAssignResponse{}, err
		}
		mux := http.NewServeMux()
		mux.HandleFunc("GET /bundle", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, bundle)
		})
		mux.HandleFunc("GET /file", func(w http.ResponseWriter, r *http.Request) {
			m.serveBundleFileWithRange(w, r, bundle)
		})
		handler = mux
	default:
		return DistributedAssignResponse{}, fmt.Errorf("unsupported ephemeral serve kind %q", kind)
	}

	ep, err := startEphemeralTransferServer(bindIP, handler, 30*time.Minute)
	if err != nil {
		return DistributedAssignResponse{}, err
	}
	m.distMu.Lock()
	if prev := m.distEphemeral[a.ID]; prev != nil {
		prev.Close()
	}
	m.distEphemeral[a.ID] = ep
	m.distMu.Unlock()

	cur, _ := m.deployments.getDistributedAssignment(a.ID)
	return DistributedAssignResponse{
		Status:                   cur.Status,
		EphemeralPeerURL:         ep.URL,
		EphemeralPeerFingerprint: ep.Fingerprint,
		EphemeralPeerToken:       ep.Token,
	}, nil
}

func (m *Manager) closeEphemeralTransfer(deploymentID string) {
	m.distMu.Lock()
	ep := m.distEphemeral[deploymentID]
	delete(m.distEphemeral, deploymentID)
	m.distMu.Unlock()
	if ep != nil {
		ep.Close()
	}
}

func (m *Manager) dispatchDistributedWorkerStage(a DistributedAssignment, regAuth *DistributedRegistryAuth, modelToken, ephemeralToken string) {
	m.distMu.Lock()
	existing := m.distRuns[a.ID]
	if existing != nil && existing.generation == a.Generation && existing.stage == a.Stage {
		m.distMu.Unlock()
		return
	}
	if existing != nil && existing.cancel != nil {
		// Cancel prior stage/generation unless we are transitioning cleanly from
		// prepare_image -> prepare_model -> start within the same generation.
		existing.cancel()
	}
	var prevModelDir string
	if existing != nil && existing.generation == a.Generation {
		prevModelDir = existing.modelHostDir
	}
	runCtx, cancel := context.WithCancel(m.context())
	run := &distributedWorkerRun{
		generation:   a.Generation,
		stage:        a.Stage,
		cancel:       cancel,
		modelHostDir: prevModelDir,
	}
	m.distRuns[a.ID] = run
	m.deploymentWG.Add(1)
	m.distMu.Unlock()

	go func() {
		defer m.deploymentWG.Done()
		defer func() {
			// Scrub transient credentials from memory immediately when done.
			if regAuth != nil {
				regAuth.Password = ""
				regAuth.Token = ""
			}
			modelToken = ""
			ephemeralToken = ""
		}()
		m.executeDistributedWorkerStage(runCtx, run, a, regAuth, modelToken, ephemeralToken)
	}()
}

func (m *Manager) updateNodeAssignmentStatus(id string, gen uint64, edit func(*DistributedNodeStatus)) {
	_ = m.deployments.updateDistributedAssignment(id, func(cur *DistributedAssignment, exists bool) error {
		if !exists || cur.Generation != gen {
			return errors.New("superseded")
		}
		edit(&cur.Status)
		cur.Status.UpdatedAt = time.Now().UTC()
		return nil
	})
	m.invalidateLocalStatus()
}

func (m *Manager) executeDistributedWorkerStage(
	ctx context.Context,
	run *distributedWorkerRun,
	a DistributedAssignment,
	regAuth *DistributedRegistryAuth,
	modelToken string,
	ephemeralToken string,
) {
	exec := m.dockerExecutor()

	switch a.Stage {
	case "stop":
		m.closeEphemeralTransfer(a.ID)
		m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, false)
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "stopped"
			st.ContainerID = ""
			st.Error = ""
			st.Detail = "stopped"
		})
		return

	case "delete":
		m.closeEphemeralTransfer(a.ID)
		m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
		// Clean per-deployment compile cache and log file; NEVER touch user local_path.
		_ = os.RemoveAll(DistributedCacheDir(m.distributedStorageRoot(), a.ID))
		_ = os.Remove(DistributedLogFile(m.distributedStorageRoot(), a.ID))
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "deleted"
			st.ContainerID = ""
			st.Error = ""
			st.Detail = "deleted"
		})
		return

	case "prepare_image":
		sem := m.nodeTransferSem
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
		}
		err := m.prepareDistributedImage(ctx, exec, a, regAuth, ephemeralToken, func(detail string, done, total, speed int64) {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "pulling_image"
				st.ImageProgress = detail
				st.Detail = detail
				st.CompletedBytes = done
				st.TotalBytes = total
				st.SpeedBytesPerSec = speed
			})
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "failed"
				st.Error = err.Error()
			})
			return
		}
		// Post-pull Ray check for vLLM multi-node Ray mode (catches newly pulled images without Ray).
		if a.Spec.Engine == "vllm" && len(a.Spec.Nodes) > 1 && a.Spec.EffectiveVLLMMode() == "ray" {
			hasRay, rayErr := exec.CheckRay(ctx, a.Spec.Image.Ref)
			if rayErr == nil && !hasRay {
				m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
					st.Phase = "failed"
					st.Error = fmt.Sprintf("image %s does not include `ray` required for vLLM Ray mode; switch vllm_mode to `headless` or use an image with Ray", a.Spec.Image.Ref)
				})
				return
			}
		}
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "image_ready"
			st.Detail = "image ready"
			st.SpeedBytesPerSec = 0
		})
		return

	case "prepare_model":
		sem := m.nodeTransferSem
		if sem != nil {
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
		}
		modelDir, err := m.prepareDistributedModel(ctx, a, modelToken, ephemeralToken, func(detail string, done, total, speed int64) {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "syncing_model"
				st.Detail = detail
				st.CompletedBytes = done
				st.TotalBytes = total
				st.SpeedBytesPerSec = speed
			})
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "failed"
				st.Error = err.Error()
			})
			return
		}
		m.distMu.Lock()
		if cur := m.distRuns[a.ID]; cur == run {
			cur.modelHostDir = modelDir
		}
		m.distMu.Unlock()
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "model_ready"
			st.Detail = "model ready"
			st.SpeedBytesPerSec = 0
		})
		return

	case "start":
		m.closeEphemeralTransfer(a.ID)
		m.startDistributedContainer(ctx, run, a)
		return
	}
}

func (m *Manager) startDistributedContainer(ctx context.Context, run *distributedWorkerRun, a DistributedAssignment) {
	exec := m.dockerExecutor()
	// Clean any stale containers for this deployment before launching.
	m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)

	// Resolve model host directory.
	modelDir := run.modelHostDir
	if modelDir == "" {
		dir, err := m.prepareDistributedModel(ctx, a, "", "", nil)
		if err != nil {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "failed"
				st.Error = "resolve model directory: " + err.Error()
			})
			return
		}
		modelDir = dir
	}

	cacheDir := DistributedCacheDir(m.distributedStorageRoot(), a.ID)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "failed"
			st.Error = "create container cache dir: " + err.Error()
		})
		return
	}

	var internalAPIKey string
	if a.Role == "head" {
		var keyBytes [32]byte
		if _, err := rand.Read(keyBytes[:]); err != nil {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "failed"
				st.Error = "generate internal API key: " + err.Error()
			})
			return
		}
		internalAPIKey = "csglite-" + hex.EncodeToString(keyBytes[:])
		m.distMu.Lock()
		if m.distRuns[a.ID] == run {
			run.internalAPIKey = internalAPIKey
		}
		m.distMu.Unlock()
	}

	var caps *NodeCapabilities
	if st := m.cachedLocalStatus(ctx); st != nil {
		caps = st.Capabilities
	}
	runSpec, err := BuildContainerRunSpec(ContainerBuildOptions{
		Assignment:     a,
		ModelHostDir:   modelDir,
		CacheHostDir:   cacheDir,
		InternalAPIKey: internalAPIKey,
		Capabilities:   caps,
	})
	if err != nil {
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "failed"
			st.Error = err.Error()
		})
		return
	}

	m.logf("cluster: launching container id=%s name=%s image=%s role=%s rank=%d network_host=%v gpus=%q devices=%v cap_add=%v interconnect=%s ip=%s serve_port=%d dist_port=%d nccl_hca=%q nccl_if=%q gloo_if=%q uma_gdr=%q",
		shortUUID(a.ID), runSpec.Name, runSpec.Image, a.Role, a.Rank, runSpec.NetworkHost, runSpec.GPUs, runSpec.Devices, runSpec.CapAdd,
		a.Plan.InterconnectKind, a.Plan.NodeInterconnectIP, a.Plan.ServePort, a.Plan.DistPort,
		runSpec.Env["NCCL_IB_HCA"], runSpec.Env["NCCL_SOCKET_IFNAME"], runSpec.Env["GLOO_SOCKET_IFNAME"], runSpec.Env["NCCL_NET_GDR_LEVEL"])

	cid, err := exec.Run(ctx, runSpec)
	if err != nil {
		redacted := RedactSecrets(err.Error(), internalAPIKey)
		m.logf("cluster: container launch FAILED id=%s name=%s: %s", shortUUID(a.ID), runSpec.Name, redacted)
		m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
			st.Phase = "failed"
			st.Error = redacted
		})
		return
	}
	m.logf("cluster: container started id=%s name=%s cid=%s role=%s rank=%d", shortUUID(a.ID), runSpec.Name, shortUUID(cid), a.Role, a.Rank)
	m.distMu.Lock()
	if m.distRuns[a.ID] == run {
		run.containerID = cid
	}
	m.distMu.Unlock()
	m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
		st.Phase = "starting"
		st.ContainerID = cid
		st.Detail = "container started; waiting for readiness"
	})

	if a.Role == "head" {
		if err := m.waitHeadContainerReady(ctx, exec, cid, a, internalAPIKey); err != nil {
			// Preserve redacted startup crash logs on disk before removing the failed container.
			snapCtx, snapCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.snapshotDistributedLogs(snapCtx, exec, cid, a.ID, internalAPIKey)
			snapCancel()
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			if ctx.Err() != nil {
				return
			}
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "failed"
				st.ContainerID = ""
				st.Error = RedactSecrets(err.Error(), internalAPIKey)
			})
			return
		}
		// Register Head container as local loopback inference.Engine under deployment/<id>.
		if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
			baseURL := fmt.Sprintf("http://127.0.0.1:%d", a.Plan.ServePort)
			servedName := strings.TrimSpace(a.Spec.ServedModelName)
			if servedName == "" {
				servedName = DeploymentModelPrefix + a.ID
			}
			err := dh.RegisterDistributedEngine(a, baseURL, servedName, internalAPIKey, run.getRuntimeErr, func() error {
				m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, false)
				return nil
			})
			if err != nil {
				m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
				m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
					st.Phase = "failed"
					st.Error = "register loopback engine: " + err.Error()
				})
				return
			}
		}
	} else {
		// Worker container: briefly confirm it did not crash immediately on boot.
		select {
		case <-ctx.Done():
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			return
		case <-time.After(1500 * time.Millisecond):
		}
		if st, err := exec.Inspect(ctx, cid); err == nil && !st.Running {
			reason := containerCrashReason(ctx, exec, cid, st, "")
			snapCtx, snapCancel := context.WithTimeout(context.Background(), 5*time.Second)
			m.snapshotDistributedLogs(snapCtx, exec, cid, a.ID, internalAPIKey)
			snapCancel()
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(s *DistributedNodeStatus) {
				s.Phase = "failed"
				s.ContainerID = ""
				s.Error = reason
			})
			return
		}
	}

	bootID := m.localBootID()
	m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
		st.Phase = "ready"
		st.Detail = "running"
		st.BootID = bootID
	})
	if m.mode() == "worker" {
		m.pushPublicStatus()
	}

	// Monitor container liveness & fatal logs until stopped or cancelled.
	m.watchDistributedContainer(ctx, run, exec, cid, a, internalAPIKey)
}

func (m *Manager) waitHeadContainerReady(ctx context.Context, exec ContainerExecutor, cid string, a DistributedAssignment, apiKey string) error {
	timeout := a.Spec.EffectiveReadyTimeout()
	startedAt := time.Now()
	lastLogAt := startedAt
	deadline := startedAt.Add(timeout)
	// Explicit Proxy: nil prevents host HTTP_PROXY from hijacking 127.0.0.1.
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy: nil,
		},
	}
	probeURL := fmt.Sprintf("http://127.0.0.1:%d/v1/models", a.Plan.ServePort)
	tick := time.NewTicker(1500 * time.Millisecond)
	defer tick.Stop()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("container readiness timed out after %s", timeout)
		}
		if st, err := exec.Inspect(ctx, cid); err == nil {
			if st.OOMKilled {
				return errors.New("container killed by OOM (OOMKilled)")
			}
			if !st.Running {
				return errors.New(containerCrashReason(ctx, exec, cid, st, apiKey))
			}
		}
		if fatal := scanRecentFatalLogs(ctx, exec, cid, apiKey); fatal != "" {
			return errors.New(fatal)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err == nil {
			if apiKey != "" {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
			resp, err := client.Do(req)
			if err == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK && modelsResponseReady(body) {
					m.logf("cluster: head container ready id=%s cid=%s url=%s elapsed=%s", shortUUID(a.ID), shortUUID(cid), probeURL, time.Since(startedAt).Round(time.Millisecond))
					return nil
				}
			}
		}
		if time.Since(lastLogAt) >= 30*time.Second {
			lastLogAt = time.Now()
			m.logf("cluster: waiting for head container readiness id=%s cid=%s elapsed=%s timeout=%s",
				shortUUID(a.ID), shortUUID(cid), time.Since(startedAt).Round(time.Second), timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func modelsResponseReady(body []byte) bool {
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	return len(parsed.Data) > 0
}

func (m *Manager) watchDistributedContainer(ctx context.Context, run *distributedWorkerRun, exec ContainerExecutor, cid string, a DistributedAssignment, apiKey string) {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		// Immediately tear down if controller authorization was revoked.
		if !m.deploymentAuthorized(a.ControllerUUID) {
			m.logf("cluster: stopping distributed container id=%s cid=%s: controller authorization revoked", shortUUID(a.ID), shortUUID(cid))
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "stopped"
				st.ContainerID = ""
				st.Error = "controller authorization revoked"
			})
			return
		}
		st, err := exec.Inspect(ctx, cid)
		if err != nil || !st.Running || st.OOMKilled {
			reason := "container stopped unexpectedly"
			if err == nil {
				reason = containerCrashReason(ctx, exec, cid, st, apiKey)
			}
			run.setRuntimeErr(errors.New(reason))
			m.logf("cluster: distributed container exited unexpectedly id=%s cid=%s role=%s rank=%d reason=%q", shortUUID(a.ID), shortUUID(cid), a.Role, a.Rank, reason)
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(s *DistributedNodeStatus) {
				s.Phase = "failed"
				s.ContainerID = ""
				s.Error = reason
			})
			if m.mode() == "worker" {
				m.pushPublicStatus()
			}
			return
		}
		if fatal := scanRecentFatalLogs(ctx, exec, cid, apiKey); fatal != "" {
			run.setRuntimeErr(errors.New(fatal))
			m.logf("cluster: distributed container fatal log detected id=%s cid=%s role=%s rank=%d reason=%q", shortUUID(a.ID), shortUUID(cid), a.Role, a.Rank, fatal)
			m.stopLocalDistributedDeployment(a.ID, a.Spec.Kind, true)
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(s *DistributedNodeStatus) {
				s.Phase = "failed"
				s.ContainerID = ""
				s.Error = fatal
			})
			if m.mode() == "worker" {
				m.pushPublicStatus()
			}
			return
		}
		// Persist a bounded redacted snapshot of recent logs to <storage-root>/logs/.
		m.snapshotDistributedLogs(ctx, exec, cid, a.ID, apiKey)
	}
}

func scanRecentFatalLogs(ctx context.Context, exec ContainerExecutor, cid, apiKey string) string {
	lines, err := exec.Logs(ctx, cid, 80)
	if err != nil {
		return ""
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if reason := ClassifyContainerFatalLog(RedactSecrets(lines[i], apiKey)); reason != "" {
			return reason
		}
	}
	return ""
}

func containerCrashReason(ctx context.Context, exec ContainerExecutor, cid string, st ContainerState, apiKey string) string {
	if st.OOMKilled {
		return "container killed by OOM (OOMKilled)"
	}
	if fatal := scanRecentFatalLogs(ctx, exec, cid, apiKey); fatal != "" {
		return fatal
	}
	return fmt.Sprintf("container exited with code %d (status: %s)", st.ExitCode, st.Status)
}

func (m *Manager) snapshotDistributedLogs(ctx context.Context, exec ContainerExecutor, cid, deploymentID, apiKey string) {
	lines, err := exec.Logs(ctx, cid, 200)
	if err != nil || len(lines) == 0 {
		return
	}
	logPath := DistributedLogFile(m.distributedStorageRoot(), deploymentID)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return
	}
	for i := range lines {
		lines[i] = stripANSIEscapes(RedactSecrets(lines[i], apiKey))
	}
	_ = writeFileAtomic(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

func stripANSIEscapes(s string) string {
	return ansiEscapePattern.ReplaceAllString(s, "")
}

func (m *Manager) stopLocalDistributedDeployment(deploymentID, kind string, force bool) {
	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
		_ = dh.UnregisterDistributedEngine(deploymentID, kind)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exec := m.dockerExecutor()
	containers, err := exec.ListManaged(ctx, deploymentID)
	if err == nil {
		for _, c := range containers {
			if !force && c.Running {
				_ = exec.Stop(ctx, c.ID, 15*time.Second)
			}
			_ = exec.Remove(ctx, c.ID, true)
		}
	}
}

// cleanupAllDistributedContainers synchronously stops and removes all
// csglite.managed=true containers on this node (called on cluster leave and
// worker shutdown). Bounded to 15s so cluster leave never hangs indefinitely.
func (m *Manager) cleanupAllDistributedContainers(ctx context.Context) error {
	m.distMu.Lock()
	hadActive := len(m.distRuns) > 0 || len(m.distEphemeral) > 0
	for id, run := range m.distRuns {
		if run.cancel != nil {
			run.cancel()
		}
		delete(m.distRuns, id)
	}
	for id, ep := range m.distEphemeral {
		ep.Close()
		delete(m.distEphemeral, id)
	}
	m.distMu.Unlock()

	var assignments []DistributedAssignment
	if m.deployments != nil {
		assignments = m.deployments.listDistributedAssignments()
	}
	if !hadActive && len(assignments) == 0 && !m.distributedClusterEnabled() {
		return nil
	}

	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
		for _, a := range assignments {
			_ = dh.UnregisterDistributedEngine(a.ID, a.Spec.Kind)
		}
	}

	cleanCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	exec := m.dockerExecutor()
	containers, err := exec.ListManaged(cleanCtx, "")
	if err != nil {
		// If Docker is not installed on a controller-only node (e.g. macOS), ignore cleanly.
		return nil
	}
	var firstErr error
	for _, c := range containers {
		if c.Running {
			_ = exec.Stop(cleanCtx, c.ID, 5*time.Second)
		}
		if rmErr := exec.Remove(cleanCtx, c.ID, true); rmErr != nil && firstErr == nil {
			firstErr = rmErr
		}
	}
	if m.deployments != nil {
		for _, a := range m.deployments.listDistributedAssignments() {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "stopped"
				st.ContainerID = ""
			})
		}
	}
	return firstErr
}

// reconcileLocalDistributedContainersOnStart cleans orphaned managed containers
// belonging to stopped/deleted assignments on startup; for previously running
// assignments whose container disappeared (e.g. host reboot) or whose Head
// ephemeral API key was lost on daemon restart, stops any leftover container
// and marks status restarting so the controller rebuilds the gang cleanly.
func (m *Manager) reconcileLocalDistributedContainersOnStart(ctx context.Context) {
	if m.deployments == nil {
		return
	}
	assignments := m.deployments.listDistributedAssignments()
	if len(assignments) == 0 && !m.distributedClusterEnabled() {
		return
	}
	exec := m.dockerExecutor()
	reconcileCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	containers, err := exec.ListManaged(reconcileCtx, "")
	byDep := map[string][]ContainerState{}
	if err == nil {
		for _, c := range containers {
			depID := c.Labels[LabelDeploymentID]
			byDep[depID] = append(byDep[depID], c)
			a, exists := m.deployments.getDistributedAssignment(depID)
			if !exists || a.Desired == "stopped" || a.Desired == "deleted" || a.Role == "head" {
				_ = exec.Remove(reconcileCtx, c.ID, true)
			}
		}
	}
	for _, a := range m.deployments.listDistributedAssignments() {
		if a.Desired != "running" {
			continue
		}
		if a.Role == "head" {
			// Ephemeral Head API key is memory-only and lost across daemon restarts.
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "restarting"
				st.ContainerID = ""
				st.Detail = "agent restarted; awaiting controller reconciliation"
			})
			continue
		}
		// Worker role: check if a matching container is still running.
		var runningCID string
		wantGen := fmt.Sprintf("%d", a.Generation)
		for _, c := range byDep[a.ID] {
			if c.Running && c.Labels[LabelGeneration] == wantGen {
				runningCID = c.ID
			} else {
				_ = exec.Remove(reconcileCtx, c.ID, true)
			}
		}
		if runningCID == "" {
			m.updateNodeAssignmentStatus(a.ID, a.Generation, func(st *DistributedNodeStatus) {
				st.Phase = "restarting"
				st.ContainerID = ""
				st.Detail = "container absent after restart; awaiting controller reconciliation"
			})
			continue
		}
		// Re-attach watcher to the surviving worker container so crashes are detected.
		m.distMu.Lock()
		if _, exists := m.distRuns[a.ID]; !exists {
			wCtx, wCancel := context.WithCancel(m.context())
			run := &distributedWorkerRun{
				generation:  a.Generation,
				stage:       "start",
				cancel:      wCancel,
				containerID: runningCID,
			}
			m.distRuns[a.ID] = run
			m.deploymentWG.Add(1)
			m.distMu.Unlock()
			go func(assign DistributedAssignment, cid string, r *distributedWorkerRun) {
				defer m.deploymentWG.Done()
				m.watchDistributedContainer(wCtx, r, exec, cid, assign, "")
			}(a, runningCID, run)
		} else {
			m.distMu.Unlock()
		}
	}
}

// handleNodeDistributedLogs serves POST /cluster/v1/distributed/logs, returning
// bounded, secret-redacted container logs from this node.
func (m *Manager) handleNodeDistributedLogs(ctx context.Context, req DistributedLogsRequest) DistributedNodeLog {
	tail := req.Tail
	if tail <= 0 {
		tail = defaultDistributedLogTail
	}
	if tail > maxDistributedLogTail {
		tail = maxDistributedLogTail
	}
	out := DistributedNodeLog{
		NodeUUID: m.identity.UUID,
		NodeName: m.identity.DisplayName(),
		Lines:    []string{},
	}
	var apiKey string
	m.distMu.Lock()
	if run := m.distRuns[req.DeploymentID]; run != nil {
		apiKey = run.internalAPIKey
	}
	m.distMu.Unlock()

	if a, ok := m.deployments.getDistributedAssignment(req.DeploymentID); ok {
		out.Role = a.Role
		out.Rank = a.Rank
	}

	exec := m.dockerExecutor()
	logCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var lines []string
	containers, err := exec.ListManaged(logCtx, req.DeploymentID)
	if err == nil && len(containers) > 0 {
		lines, err = exec.Logs(logCtx, containers[0].ID, tail)
	}
	if len(lines) == 0 {
		// Fall back to redacted persisted log snapshot if container already exited/removed.
		if raw, readErr := os.ReadFile(DistributedLogFile(m.distributedStorageRoot(), req.DeploymentID)); readErr == nil {
			all := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
			if len(all) > tail {
				all = all[len(all)-tail:]
			}
			lines = all
			err = nil
		}
	}
	if err != nil && len(lines) == 0 {
		out.Error = err.Error()
		return out
	}

	// Enforce 512 KiB per-node cap and redact secrets.
	var totalBytes int
	redacted := make([]string, 0, len(lines))
	for _, line := range lines {
		clean := stripANSIEscapes(RedactSecrets(line, apiKey))
		if totalBytes+len(clean)+1 > maxDistributedNodeLogBytes {
			out.Truncated = true
			break
		}
		totalBytes += len(clean) + 1
		redacted = append(redacted, clean)
	}
	out.Lines = redacted
	return out
}

func (m *Manager) localBootID() string {
	st := m.cachedLocalStatus(context.Background())
	if st != nil && st.Capabilities != nil {
		return st.Capabilities.OSBaseline.BootID
	}
	return ""
}

// distributedDeploymentModels returns ModelStatus entries for ready Head
// distributed deployments so Status.Models and AI Gateway routing see them
// seamlessly as `deployment/<id>`.
func (m *Manager) distributedDeploymentModels() []ModelStatus {
	if m.deployments == nil {
		return nil
	}
	var out []ModelStatus
	for _, a := range m.deployments.listDistributedAssignments() {
		if a.Role != "head" || a.Desired != "running" || a.Status.Phase != "ready" || !m.deploymentAuthorized(a.ControllerUUID) {
			continue
		}
		if m.distributedRuntimeError(a.ID) != nil {
			continue
		}
		if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
			if ms, ok := dh.InspectDistributedDeployment(a); ok {
				out = append(out, ms)
			}
			continue
		}
		tag := "text-generation"
		if a.Spec.Kind == "embedding" {
			tag = "sentence-similarity"
		}
		out = append(out, ModelStatus{
			ID:                  DeploymentModelPrefix + a.ID,
			DeploymentID:        a.ID,
			Repo:                a.Spec.Model.Repository,
			Source:              a.Spec.Model.ArtifactSource,
			Loaded:              true,
			PipelineTag:         tag,
			Category:            a.Spec.Kind,
			NativeToolStreaming: true,
			EngineBackend:       a.Spec.Engine,
		})
	}
	return out
}

func (m *Manager) distributedDeploymentReady(deploymentID string) bool {
	if m.deployments == nil {
		return false
	}
	a, ok := m.deployments.getDistributedAssignment(deploymentID)
	if !ok || a.Role != "head" || a.Desired != "running" || a.Status.Phase != "ready" || !m.deploymentAuthorized(a.ControllerUUID) {
		return false
	}
	if m.distributedRuntimeError(deploymentID) != nil {
		return false
	}
	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
		return dh.DistributedEngineRunning(deploymentID, a.Spec.Kind)
	}
	return true
}

func (m *Manager) distributedRuntimeError(deploymentID string) error {
	m.distMu.Lock()
	run := m.distRuns[deploymentID]
	m.distMu.Unlock()
	if run == nil {
		return nil
	}
	return run.getRuntimeErr()
}

// serveBundleFileWithRange serves a model file for peer transfer (used by both
// LAN mTLS handlePeerModelFile and public ephemeral peer transfer), with
// backward-compatible Range: bytes=<start>- (206 Partial Content).
func (m *Manager) serveBundleFileWithRange(w http.ResponseWriter, r *http.Request, bundle *ModelBundle) {
	rel := strings.TrimSpace(r.URL.Query().Get("path"))
	if rel == "" || !safeRelPath(rel) {
		writeCodedError(w, http.StatusNotFound, "no such file in the model", "not_found")
		return
	}
	var size int64 = -1
	for _, f := range append(bundle.Files, bundle.Extras...) {
		if f.Path == rel {
			size = f.Size
			break
		}
	}
	if size < 0 {
		writeCodedError(w, http.StatusNotFound, "no such file in the model", "not_found")
		return
	}
	file, err := os.Open(filepath.Join(bundle.Dir, filepath.FromSlash(rel)))
	if err != nil {
		writeCodedError(w, http.StatusNotFound, "file is not readable", "not_found")
		return
	}
	defer func() { _ = file.Close() }()

	rangeHeader := r.Header.Get("Range")
	start, end, hasRange, rangeErr := parseByteRange(rangeHeader, size)
	if hasRange {
		if rangeErr != nil {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			writeCodedError(w, http.StatusRequestedRangeNotSatisfiable, rangeErr.Error(), "invalid_range")
			return
		}
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			writeCodedError(w, http.StatusInternalServerError, "seek failed", "io_error")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		w.Header().Set("X-CSGLite-Size", fmt.Sprintf("%d", size))
		w.Header().Set("Trailer", RangeSHA256Trailer)
		w.WriteHeader(http.StatusPartialContent)
		hasher := newSHA256Hash()
		if _, err := io.Copy(io.MultiWriter(w, hasher), io.LimitReader(file, end-start+1)); err != nil {
			return
		}
		w.Header().Set(RangeSHA256Trailer, hex.EncodeToString(hasher.Sum(nil)))
		return
	}

	// Standard full-file stream (100% backward compatible with older peers).
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-CSGLite-Size", fmt.Sprintf("%d", size))
	w.Header().Set("Trailer", SHA256Trailer)
	w.WriteHeader(http.StatusOK)
	hasher := newSHA256Hash()
	if _, err := io.Copy(io.MultiWriter(w, hasher), io.LimitReader(file, size)); err != nil {
		return
	}
	w.Header().Set(SHA256Trailer, hex.EncodeToString(hasher.Sum(nil)))
}

// LocalDistributedDeployments returns all worker-side distributed assignment
// receipts on this node (used for shared-model deletion reference checks).
func (m *Manager) LocalDistributedDeployments() []DistributedAssignment {
	if m == nil || m.deployments == nil {
		return nil
	}
	return m.deployments.listDistributedAssignments()
}

// helper avoiding redundant crypto/sha256 import clash in peer_handlers.go.
func newSHA256Hash() interface {
	io.Writer
	Sum([]byte) []byte
} {
	return sha256New()
}

// Keep url imported cleanly if needed by future helpers.
var _ = url.QueryEscape
