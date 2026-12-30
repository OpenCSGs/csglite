// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	autoRecoverDebounce    = 15 * time.Second
	autoRecoverMaxAttempts = 3
)

const (
	defaultOpenCSGServerURL    = "https://hub.opencsg.com"
	defaultModelScopeEndpoint  = "https://modelscope.cn"
	defaultHuggingFaceEndpoint = "https://huggingface.co"
	chinaHuggingFaceEndpoint   = "https://hf-mirror.com"
)

// resolveControllerModelBaseURL returns the controller-authoritative registry
// endpoint to push to workers for source_type == "registry". OpenCSG and
// ModelScope always follow the controller's configured endpoint (falling back
// to official defaults), while HuggingFace only overrides when the controller
// explicitly configures a non-default custom mirror.
func (m *Manager) resolveControllerModelBaseURL(ctx context.Context, artifactSource string) string {
	var ms ModelSource
	if m.opts.Host != nil {
		ms = m.opts.Host.LocalStatus(ctx).ModelSource
	}
	switch strings.ToLower(strings.TrimSpace(artifactSource)) {
	case "", "opencsg":
		if u := strings.TrimRight(strings.TrimSpace(ms.ServerURL), "/"); u != "" {
			return u
		}
		return defaultOpenCSGServerURL
	case "modelscope":
		if u := strings.TrimRight(strings.TrimSpace(ms.ModelScopeEndpoint), "/"); u != "" {
			return u
		}
		return defaultModelScopeEndpoint
	case "huggingface":
		u := strings.TrimRight(strings.TrimSpace(ms.HFEndpoint), "/")
		if u != "" &&
			!strings.EqualFold(u, defaultHuggingFaceEndpoint) &&
			!strings.EqualFold(u, chinaHuggingFaceEndpoint) {
			return u
		}
		return ""
	default:
		return ""
	}
}

func sha256New() hash.Hash { return sha256.New() }

// controllerOrchestrationRun tracks an active async gang orchestration task
// (preflight -> pulling_image -> syncing_model -> starting -> ready).
type controllerOrchestrationRun struct {
	generation uint64
	cancel     context.CancelFunc
}

type autoRecoverState struct {
	detectedAt  time.Time
	attempts    int
	nextAttempt time.Time
}

// CreateDistributedDeployment validates, enforces QuotaMaxClusterNodes, persists
// a new distributed deployment record, and asynchronously launches the gang
// pipeline unless desired == "stopped".
func (m *Manager) CreateDistributedDeployment(ctx context.Context, req DistributedCreateRequest) (DistributedDeployment, error) {
	if m.mode() == "worker" {
		return DistributedDeployment{}, errWorkerReadOnly
	}
	if !m.store.InCluster() {
		return DistributedDeployment{}, ErrNotClustered
	}
	spec := req.DistributedDeploymentSpec
	NormalizeDistributedSpec(&spec)
	// Never persist transient credentials inside spec.
	spec.Image.RegistryAuth = nil
	spec.Model.AuthToken = ""

	if err := ValidateDistributedSpec(spec); err != nil {
		return DistributedDeployment{}, err
	}
	if limit := m.NodeLimit(); limit > 0 {
		if len(spec.Nodes) > limit {
			return DistributedDeployment{}, &LimitError{Limit: limit, Current: len(spec.Nodes)}
		}
		if !m.withinNodeLimit(len(m.store.Members()) + 1) {
			return DistributedDeployment{}, &LimitError{Limit: limit, Current: len(m.store.Members()) + 1}
		}
	}
	desired := strings.ToLower(strings.TrimSpace(req.Desired))
	if desired == "" {
		desired = "running"
	}
	if desired != "running" && desired != "stopped" {
		return DistributedDeployment{}, errors.New("desired must be running or stopped")
	}

	for _, existing := range m.deployments.listDistributed(true) {
		if existing.Desired != "deleted" && strings.EqualFold(existing.Name, spec.Name) {
			return DistributedDeployment{}, errors.New("distributed deployment name already exists")
		}
	}

	now := time.Now().UTC()
	nodes := make(map[string]DistributedNodeStatus, len(spec.Nodes))
	for i, n := range spec.Nodes {
		role := "worker"
		if i == 0 {
			role = "head"
		}
		nodeName := ""
		if st := m.candidateStatus(n.NodeUUID); st != nil {
			nodeName = st.Name
		}
		phase := "pending"
		if desired == "stopped" {
			phase = "stopped"
		}
		nodes[n.NodeUUID] = DistributedNodeStatus{
			NodeUUID:  n.NodeUUID,
			NodeName:  nodeName,
			Role:      role,
			Rank:      i,
			Phase:     phase,
			UpdatedAt: now,
		}
	}

	initialPhase := "pending"
	if desired == "stopped" {
		initialPhase = "stopped"
	}
	d := DistributedDeployment{
		ID:             uuid.NewString(),
		Name:           spec.Name,
		ControllerUUID: m.identity.UUID,
		Generation:     1,
		Desired:        desired,
		Spec:           spec,
		CreatedAt:      now,
		UpdatedAt:      now,
		Status: DistributedDeploymentStatus{
			Phase:     initialPhase,
			Nodes:     nodes,
			UpdatedAt: now,
		},
	}
	if err := m.deployments.updateDistributed(d.ID, func(rec *DistributedDeployment, _ bool) error {
		*rec = d
		return nil
	}); err != nil {
		return DistributedDeployment{}, err
	}

	if desired == "running" {
		m.launchDistributedOrchestration(d.ID, d.Generation, req.RegistryAuth.Clone(), req.ModelAuthToken)
	}
	return d, nil
}

// UpdateDistributedDeployment updates a stopped or failed deployment's spec.
// Returns errConflict if the deployment is currently running/starting.
func (m *Manager) UpdateDistributedDeployment(id string, spec DistributedDeploymentSpec) (DistributedDeployment, error) {
	if m.mode() == "worker" {
		return DistributedDeployment{}, errWorkerReadOnly
	}
	NormalizeDistributedSpec(&spec)
	spec.Image.RegistryAuth = nil
	spec.Model.AuthToken = ""
	if err := ValidateDistributedSpec(spec); err != nil {
		return DistributedDeployment{}, err
	}
	if limit := m.NodeLimit(); limit > 0 {
		if len(spec.Nodes) > limit {
			return DistributedDeployment{}, &LimitError{Limit: limit, Current: len(spec.Nodes)}
		}
		if !m.withinNodeLimit(len(m.store.Members()) + 1) {
			return DistributedDeployment{}, &LimitError{Limit: limit, Current: len(m.store.Members()) + 1}
		}
	}
	for _, existing := range m.deployments.listDistributed(true) {
		if existing.ID != id && existing.Desired != "deleted" && strings.EqualFold(existing.Name, spec.Name) {
			return DistributedDeployment{}, errors.New("distributed deployment name already exists")
		}
	}
	// Resolve node names BEFORE acquiring m.deployments.mu to avoid a
	// re-entrant deadlock when candidateStatus refreshes LocalStatus() ->
	// deploymentModels() -> m.deployments.list().
	nodeNames := make(map[string]string, len(spec.Nodes))
	for _, n := range spec.Nodes {
		if st := m.candidateStatus(n.NodeUUID); st != nil {
			nodeNames[n.NodeUUID] = st.Name
		}
	}
	var updated DistributedDeployment
	err := m.deployments.updateDistributed(id, func(d *DistributedDeployment, exists bool) error {
		if !exists {
			return errNotFound
		}
		if d.Desired == "deleted" || d.Status.Phase == "deleted" {
			return errors.New("deleted deployments cannot be updated")
		}
		if d.Desired == "running" && d.Status.Phase != "failed" && d.Status.Phase != "stopped" {
			return errConflictRunning
		}
		now := time.Now().UTC()
		nodes := make(map[string]DistributedNodeStatus, len(spec.Nodes))
		for i, n := range spec.Nodes {
			role := "worker"
			if i == 0 {
				role = "head"
			}
			nodes[n.NodeUUID] = DistributedNodeStatus{
				NodeUUID:  n.NodeUUID,
				NodeName:  nodeNames[n.NodeUUID],
				Role:      role,
				Rank:      i,
				Phase:     "stopped",
				UpdatedAt: now,
			}
		}
		d.Name = spec.Name
		d.Spec = spec
		d.Desired = "stopped"
		d.Generation++
		d.UpdatedAt = now
		d.Status.Phase = "stopped"
		d.Status.Error = ""
		d.Status.Detail = "configuration updated"
		d.Status.Nodes = nodes
		d.Status.UpdatedAt = now
		updated = *d
		return nil
	})
	return updated, err
}

var (
	errNotFound        = errors.New("distributed deployment not found")
	errConflictRunning = errors.New("stop the distributed deployment before updating its configuration")
	errWorkerReadOnly  = errors.New("distributed deployments must be managed on the cluster controller")
)

// StartDistributedDeployment starts a stopped or failed distributed deployment,
// optionally accepting transient private-source credentials.
func (m *Manager) StartDistributedDeployment(id string, req DistributedStartRequest) (DistributedDeployment, error) {
	if m.mode() == "worker" {
		return DistributedDeployment{}, errWorkerReadOnly
	}
	var d DistributedDeployment
	err := m.deployments.updateDistributed(id, func(cur *DistributedDeployment, exists bool) error {
		if !exists {
			return errNotFound
		}
		if cur.Desired == "deleted" {
			return errors.New("deleted deployments cannot be started")
		}
		if limit := m.NodeLimit(); limit > 0 {
			if len(cur.Spec.Nodes) > limit {
				return &LimitError{Limit: limit, Current: len(cur.Spec.Nodes)}
			}
			if !m.withinNodeLimit(len(m.store.Members()) + 1) {
				return &LimitError{Limit: limit, Current: len(m.store.Members()) + 1}
			}
		}
		cur.Generation++
		cur.Desired = "running"
		cur.UpdatedAt = time.Now().UTC()
		cur.Status.Phase = "pending"
		cur.Status.Error = ""
		cur.Status.Detail = "starting"
		cur.Status.UpdatedAt = cur.UpdatedAt
		d = *cur
		return nil
	})
	if err != nil {
		return DistributedDeployment{}, err
	}
	m.resetAutoRecover(id)
	m.launchDistributedOrchestration(d.ID, d.Generation, req.RegistryAuth.Clone(), req.ModelAuthToken)
	return d, nil
}

// StopDistributedDeployment stops all containers in the group (ungated so
// expired-license admins can always stop running containers).
func (m *Manager) StopDistributedDeployment(id string) (DistributedDeployment, error) {
	if m.mode() == "worker" {
		return DistributedDeployment{}, errWorkerReadOnly
	}
	m.cancelDistributedOrchestration(id)
	m.resetAutoRecover(id)
	var d DistributedDeployment
	err := m.deployments.updateDistributed(id, func(cur *DistributedDeployment, exists bool) error {
		if !exists {
			return errNotFound
		}
		if cur.Desired == "deleted" {
			d = *cur
			return nil
		}
		cur.Generation++
		cur.Desired = "stopped"
		cur.UpdatedAt = time.Now().UTC()
		cur.Status.Phase = "stopping"
		cur.Status.Error = ""
		cur.Status.Detail = "stopping group containers"
		cur.Status.UpdatedAt = cur.UpdatedAt
		d = *cur
		return nil
	})
	if err != nil {
		return DistributedDeployment{}, err
	}
	m.logf("cluster: dist %q (%s) stop requested (gen=%d, nodes=%d)", d.Name, shortUUID(d.ID), d.Generation, len(d.Spec.Nodes))
	m.deploymentWG.Add(1)
	go func() {
		defer m.deploymentWG.Done()
		stopCtx, cancel := context.WithTimeout(m.context(), 25*time.Second)
		defer cancel()
		m.broadcastDistributedStage(stopCtx, d, "stop", "stopped")
	}()
	return d, nil
}

// DeleteDistributedDeployment stops and deletes all containers and caches
// across all N nodes (ungated; keeps tombstone until every node confirms).
func (m *Manager) DeleteDistributedDeployment(id string) (DistributedDeployment, error) {
	if m.mode() == "worker" {
		return DistributedDeployment{}, errWorkerReadOnly
	}
	m.cancelDistributedOrchestration(id)
	m.resetAutoRecover(id)
	var d DistributedDeployment
	err := m.deployments.updateDistributed(id, func(cur *DistributedDeployment, exists bool) error {
		if !exists {
			return errNotFound
		}
		cur.Generation++
		cur.Desired = "deleted"
		cur.UpdatedAt = time.Now().UTC()
		cur.Status.Phase = "deleting"
		cur.Status.Error = ""
		cur.Status.Detail = "cleaning group containers and caches"
		cur.Status.UpdatedAt = cur.UpdatedAt
		d = *cur
		return nil
	})
	if err != nil {
		return DistributedDeployment{}, err
	}
	m.logf("cluster: dist %q (%s) delete requested (gen=%d, nodes=%d)", d.Name, shortUUID(d.ID), d.Generation, len(d.Spec.Nodes))
	m.deploymentWG.Add(1)
	go func() {
		defer m.deploymentWG.Done()
		delCtx, cancel := context.WithTimeout(m.context(), 25*time.Second)
		defer cancel()
		m.broadcastDistributedStage(delCtx, d, "delete", "deleted")
	}()
	return d, nil
}

func (m *Manager) ListDistributedDeployments(includeDeleted bool) []DistributedDeployment {
	all := m.deployments.listDistributed(true)
	if includeDeleted {
		return all
	}
	out := make([]DistributedDeployment, 0, len(all))
	for _, d := range all {
		if d.Desired == "deleted" && d.Status.Phase == "deleted" {
			continue
		}
		out = append(out, d)
	}
	return out
}

func (m *Manager) GetDistributedDeployment(id string) (DistributedDeployment, bool) {
	return m.deployments.getDistributed(id)
}

// DistributedDeploymentLogs aggregates redacted logs concurrently from all
// (or one selected) participating nodes with a 5s per-node timeout so an
// offline node never blocks viewing logs from healthy nodes.
func (m *Manager) DistributedDeploymentLogs(ctx context.Context, id, nodeFilter string, tail int) (DistributedLogsResponse, error) {
	d, ok := m.deployments.getDistributed(id)
	if !ok {
		return DistributedLogsResponse{}, errNotFound
	}
	if tail <= 0 {
		tail = defaultDistributedLogTail
	}
	if tail > maxDistributedLogTail {
		tail = maxDistributedLogTail
	}

	var targets []DistributedNodeRole
	for _, n := range d.Spec.Nodes {
		if nodeFilter == "" || n.NodeUUID == nodeFilter {
			targets = append(targets, n)
		}
	}
	if nodeFilter != "" && len(targets) == 0 {
		return DistributedLogsResponse{}, fmt.Errorf("node %s is not part of deployment %s", shortUUID(nodeFilter), id)
	}

	resp := DistributedLogsResponse{
		DeploymentID: id,
		Nodes:        make([]DistributedNodeLog, len(targets)),
	}
	var wg sync.WaitGroup
	for i, n := range targets {
		wg.Add(1)
		go func(idx int, nr DistributedNodeRole) {
			defer wg.Done()
			role := "worker"
			if nr.Rank == 0 {
				role = "head"
			}
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			logRes, err := m.callNodeDistributedLogs(callCtx, nr.NodeUUID, DistributedLogsRequest{
				DeploymentID: id,
				Tail:         tail,
			})
			if err != nil {
				name := ""
				if st := m.candidateStatus(nr.NodeUUID); st != nil {
					name = st.Name
				}
				resp.Nodes[idx] = DistributedNodeLog{
					NodeUUID: nr.NodeUUID,
					NodeName: name,
					Role:     role,
					Rank:     nr.Rank,
					Lines:    []string{},
					Error:    err.Error(),
				}
				return
			}
			if logRes.Role == "" {
				logRes.Role = role
				logRes.Rank = nr.Rank
			}
			resp.Nodes[idx] = logRes
		}(i, n)
	}
	wg.Wait()
	return resp, nil
}

func (m *Manager) cancelDistributedOrchestration(id string) {
	m.distMu.Lock()
	if run := m.distOrchRuns[id]; run != nil && run.cancel != nil {
		run.cancel()
	}
	delete(m.distOrchRuns, id)
	m.distMu.Unlock()
}

func (m *Manager) launchDistributedOrchestration(id string, gen uint64, regAuth *DistributedRegistryAuth, modelToken string) {
	m.distMu.Lock()
	if prev := m.distOrchRuns[id]; prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	runCtx, cancel := context.WithCancel(m.context())
	m.distOrchRuns[id] = &controllerOrchestrationRun{generation: gen, cancel: cancel}
	m.deploymentWG.Add(1)
	m.distMu.Unlock()

	go func() {
		defer m.deploymentWG.Done()
		defer func() {
			if regAuth != nil {
				regAuth.Password = ""
				regAuth.Token = ""
			}
			modelToken = ""
			m.distMu.Lock()
			if cur := m.distOrchRuns[id]; cur != nil && cur.generation == gen {
				delete(m.distOrchRuns, id)
			}
			m.distMu.Unlock()
		}()
		m.runDistributedOrchestration(runCtx, id, gen, regAuth, modelToken)
	}()
}

func (m *Manager) updateDistributedStatus(id string, gen uint64, edit func(*DistributedDeploymentStatus)) {
	_ = m.deployments.updateDistributed(id, func(cur *DistributedDeployment, exists bool) error {
		if !exists || cur.Generation != gen {
			return errors.New("superseded")
		}
		edit(&cur.Status)
		cur.Status.UpdatedAt = time.Now().UTC()
		cur.UpdatedAt = cur.Status.UpdatedAt
		return nil
	})
}

func (m *Manager) runDistributedOrchestration(ctx context.Context, id string, gen uint64, regAuth *DistributedRegistryAuth, modelToken string) {
	d, ok := m.deployments.getDistributed(id)
	if !ok || d.Generation != gen || d.Desired != "running" {
		return
	}
	orchStart := time.Now()
	m.logf("cluster: dist %q (%s) orchestration start (gen=%d, engine=%s, nodes=%d, image=%s/%s, model=%s/%s)",
		d.Name, shortUUID(id), gen, d.Spec.Engine, len(d.Spec.Nodes),
		d.Spec.Image.SourceType, d.Spec.Image.Ref,
		d.Spec.Model.SourceType, d.Spec.Model.Repository)

	failAndRollback := func(reason string) {
		m.logf("cluster: dist %q (%s) FAILED after %s: %s; rolling back all %d node(s)",
			d.Name, shortUUID(id), time.Since(orchStart).Round(time.Millisecond), reason, len(d.Spec.Nodes))
		m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
			st.Phase = "failed"
			st.Error = reason
			st.Detail = "rolled back group containers"
		})
		// Broadcast immediate stop rollback to every node so zero orphan containers remain.
		rbCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		m.broadcastDistributedStage(rbCtx, d, "stop", "")
	}

	// Stage 1: Preflight (excluding this deployment's own ID from coexistence/port checks).
	stageStart := time.Now()
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.Phase = "preflight"
		st.Detail = "running cluster preflight and interconnect verification"
	})
	pre, err := m.preflightDistributedDeployment(ctx, d.Spec, d.ID)
	if ctx.Err() != nil {
		m.logf("cluster: dist %q (%s) cancelled during preflight", d.Name, shortUUID(id))
		m.broadcastDistributedStage(context.Background(), d, "stop", "")
		return
	}
	if err != nil {
		failAndRollback("preflight error: " + err.Error())
		return
	}
	if !pre.OK {
		failAndRollback("preflight failed: " + summarizePreflightFailures(pre))
		return
	}
	m.logf("cluster: dist %q (%s) stage=preflight done in %s (serve_port=%d, dist_port=%d, interconnect=%s, subnet=%s, head_ip=%s)",
		d.Name, shortUUID(id), time.Since(stageStart).Round(time.Millisecond),
		pre.ServePort, pre.DistPort, pre.InterconnectKind, pre.SelectedRailSubnet, pre.HeadInterconnectIP)

	// Build per-node runtime plans from preflight & rail selection (preferring
	// the freshly refreshed Capabilities returned by live node preflight).
	nodeStatuses := map[string]*Status{}
	for i, nr := range d.Spec.Nodes {
		st := m.candidateStatus(nr.NodeUUID)
		if st != nil {
			cp := *st
			if i < len(pre.Nodes) && pre.Nodes[i].Capabilities != nil {
				cp.Capabilities = cloneCapabilities(pre.Nodes[i].Capabilities)
			}
			nodeStatuses[nr.NodeUUID] = &cp
		} else if i < len(pre.Nodes) && pre.Nodes[i].Capabilities != nil {
			nodeStatuses[nr.NodeUUID] = &Status{
				UUID:         nr.NodeUUID,
				Name:         pre.Nodes[i].NodeName,
				Arch:         pre.Nodes[i].Arch,
				Capabilities: cloneCapabilities(pre.Nodes[i].Capabilities),
			}
		}
	}
	var rail railSelection
	if len(d.Spec.Nodes) > 1 {
		rail = selectInterconnectRails(d.Spec, nodeStatuses)
	}
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.InterconnectKind = rail.InterconnectKind
		st.SelectedRailSubnet = rail.SelectedRailSubnet
		st.HeadInterconnectIP = rail.HeadInterconnectIP
		st.HeadServePort = pre.ServePort
		st.DistPort = pre.DistPort
	})

	var resolvedModelBaseURL string
	if d.Spec.Model.SourceType == "registry" {
		resolvedModelBaseURL = m.resolveControllerModelBaseURL(ctx, d.Spec.Model.ArtifactSource)
	}

	plans := make(map[string]DistributedRuntimePlan, len(d.Spec.Nodes))
	imageHolders := []string{}
	for i, nr := range d.Spec.Nodes {
		if pre.Nodes[i].ImagePresent {
			imageHolders = append(imageHolders, nr.NodeUUID)
		}
		plans[nr.NodeUUID] = DistributedRuntimePlan{
			InterconnectKind:     rail.InterconnectKind,
			SelectedRailSubnet:   rail.SelectedRailSubnet,
			HeadInterconnectIP:   rail.HeadInterconnectIP,
			NodeInterconnectIP:   rail.PerNodeIP[nr.NodeUUID],
			PrimaryIface:         rail.PerNodePrimary[nr.NodeUUID],
			SocketIfaces:         rail.PerNodeIfaces[nr.NodeUUID],
			ActiveHCAs:           rail.PerNodeHCAs[nr.NodeUUID],
			ServePort:            pre.ServePort,
			DistPort:             pre.DistPort,
			WorkerDummyPort:      pre.ServePort + 1 + i,
			ResolvedModelBaseURL: resolvedModelBaseURL,
		}
	}

	// Stage 2: Pulling / distributing Docker image across all N nodes.
	stageStart = time.Now()
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.Phase = "pulling_image"
		st.Detail = "preparing container image across nodes"
	})
	if err := m.orchestrateImageStage(ctx, d, gen, plans, imageHolders, regAuth); err != nil {
		if ctx.Err() != nil {
			m.logf("cluster: dist %q (%s) cancelled during pulling_image", d.Name, shortUUID(id))
			m.broadcastDistributedStage(context.Background(), d, "stop", "")
			return
		}
		failAndRollback("image preparation failed: " + err.Error())
		return
	}
	m.logf("cluster: dist %q (%s) stage=pulling_image done in %s", d.Name, shortUUID(id), time.Since(stageStart).Round(time.Millisecond))

	// Stage 3: Model supply & high-speed peer distribution (skipped fast for local_path).
	stageStart = time.Now()
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.Phase = "syncing_model"
		st.Detail = "preparing model across nodes"
	})
	if err := m.orchestrateModelStage(ctx, d, gen, plans, modelToken); err != nil {
		if ctx.Err() != nil {
			m.logf("cluster: dist %q (%s) cancelled during syncing_model", d.Name, shortUUID(id))
			m.broadcastDistributedStage(context.Background(), d, "stop", "")
			return
		}
		failAndRollback("model preparation failed: " + err.Error())
		return
	}
	m.logf("cluster: dist %q (%s) stage=syncing_model done in %s", d.Name, shortUUID(id), time.Since(stageStart).Round(time.Millisecond))

	// Stage 4: Ordered gang start — Head first, then Workers, wait for Head ready.
	stageStart = time.Now()
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.Phase = "starting"
		st.Detail = "starting Head container"
	})
	headUUID := d.Spec.Nodes[0].NodeUUID
	m.logf("cluster: dist %q (%s) stage=starting head=%s (serve_port=%d, dist_port=%d, workers=%d)",
		d.Name, shortUUID(id), shortUUID(headUUID), pre.ServePort, pre.DistPort, len(d.Spec.Nodes)-1)
	if _, err := m.sendDistributedStage(ctx, d, gen, 0, "head", headUUID, "start", plans[headUUID], nil, "", "", ""); err != nil {
		if ctx.Err() != nil {
			m.broadcastDistributedStage(context.Background(), d, "stop", "")
			return
		}
		failAndRollback("failed to start Head container: " + err.Error())
		return
	}

	if len(d.Spec.Nodes) > 1 {
		// Brief delay for Head coordination socket / Ray GCS to initialize before workers dial.
		select {
		case <-ctx.Done():
			m.broadcastDistributedStage(context.Background(), d, "stop", "")
			return
		case <-time.After(1500 * time.Millisecond):
		}
		m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
			st.Detail = fmt.Sprintf("starting %d worker container(s)", len(d.Spec.Nodes)-1)
		})
		var wg sync.WaitGroup
		var errMu sync.Mutex
		var workerErr error
		for i := 1; i < len(d.Spec.Nodes); i++ {
			wg.Add(1)
			go func(rank int, nr DistributedNodeRole) {
				defer wg.Done()
				if _, err := m.sendDistributedStage(ctx, d, gen, rank, "worker", nr.NodeUUID, "start", plans[nr.NodeUUID], nil, "", "", ""); err != nil {
					errMu.Lock()
					if workerErr == nil {
						workerErr = fmt.Errorf("worker %s: %w", shortUUID(nr.NodeUUID), err)
					}
					errMu.Unlock()
				}
			}(i, d.Spec.Nodes[i])
		}
		wg.Wait()
		if workerErr != nil {
			failAndRollback(workerErr.Error())
			return
		}
	}

	// Wait until ALL N nodes report "ready" (bounded by ReadyTimeoutSeconds).
	if err := m.waitForAllNodesPhase(ctx, d, gen, "ready", d.Spec.EffectiveReadyTimeout()+30*time.Second); err != nil {
		if ctx.Err() != nil {
			m.broadcastDistributedStage(context.Background(), d, "stop", "")
			return
		}
		failAndRollback(err.Error())
		return
	}

	// Synchronously refresh a remote Head node's status into m.dir before
	// reporting "ready" so external controllers (Windows/macOS) can immediately
	// route AI Gateway / /v1 requests without waiting for the next heartbeat tick.
	if headUUID != m.identity.UUID {
		if headMem, ok := m.store.Member(headUUID); ok {
			refreshCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			m.pollMember(refreshCtx, headMem)
			cancel()
		}
	}

	m.resetAutoRecover(id)
	m.updateDistributedStatus(id, gen, func(st *DistributedDeploymentStatus) {
		st.Phase = "ready"
		st.Error = ""
		st.Detail = "distributed cluster ready"
	})
	m.logf("cluster: dist %q (%s) READY in %s (startup=%s, nodes=%d, engine=%s, interconnect=%s)",
		d.Name, shortUUID(id), time.Since(orchStart).Round(time.Millisecond),
		time.Since(stageStart).Round(time.Millisecond), len(d.Spec.Nodes), d.Spec.Engine, rail.InterconnectKind)
}

func (m *Manager) orchestrateImageStage(
	ctx context.Context,
	d DistributedDeployment,
	gen uint64,
	plans map[string]DistributedRuntimePlan,
	initialHolders []string,
	regAuth *DistributedRegistryAuth,
) error {
	var ephURL, ephFP, ephToken, ephSourceUUID string
	// For peer image distribution in public mode, start an ephemeral TLS server on the source node.
	if d.Spec.Image.SourceType == "peer" && m.mode() == "gateway" {
		sourceUUID := d.Spec.Image.SourceNodeUUID
		if sourceUUID == "" && len(initialHolders) > 0 {
			sourceUUID = initialHolders[0]
		}
		if sourceUUID != "" {
			ephSourceUUID = sourceUUID
			srcRank, srcRole := nodeRankRole(d.Spec.Nodes, sourceUUID)
			srcPlan := m.planWithFallbackInterconnectIP(sourceUUID, plans[sourceUUID])
			if resp, err := m.sendDistributedStage(ctx, d, gen, srcRank, srcRole, sourceUUID, "prepare_image", srcPlan, nil, "", "", "image"); err == nil && resp.EphemeralPeerURL != "" {
				ephURL, ephFP, ephToken = resp.EphemeralPeerURL, resp.EphemeralPeerFingerprint, resp.EphemeralPeerToken
			}
		}
	}

	// In LAN peer mode across >2 nodes, use O(log N) binary-tree cascading waves
	// so every node that finishes loading immediately becomes a peer source for
	// remaining nodes (1 -> 2 -> 4 -> 8), preventing single-source bottlenecks.
	if d.Spec.Image.SourceType == "peer" && m.mode() == "" && len(d.Spec.Nodes) > 2 {
		holders := append([]string(nil), initialHolders...)
		if d.Spec.Image.SourceNodeUUID != "" && !containsStrSlice(holders, d.Spec.Image.SourceNodeUUID) {
			holders = append([]string{d.Spec.Image.SourceNodeUUID}, holders...)
		}
		holderSet := map[string]bool{}
		for _, h := range holders {
			holderSet[h] = true
		}
		var pending []DistributedNodeRole
		for _, nr := range d.Spec.Nodes {
			if !holderSet[nr.NodeUUID] {
				pending = append(pending, nr)
			}
		}
		// Ensure existing holders verify local image & mark image_ready.
		for _, nr := range d.Spec.Nodes {
			if holderSet[nr.NodeUUID] {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				if _, err := m.sendDistributedStage(ctx, d, gen, nr.Rank, role, nr.NodeUUID, "prepare_image", plans[nr.NodeUUID], regAuth, "", "", ""); err != nil {
					return fmt.Errorf("node %s: %w", shortUUID(nr.NodeUUID), err)
				}
			}
		}
		for len(pending) > 0 {
			waveSize := max(1, len(holders))
			if waveSize > len(pending) {
				waveSize = len(pending)
			}
			wave := pending[:waveSize]
			pending = pending[waveSize:]
			var wg sync.WaitGroup
			var errMu sync.Mutex
			var waveErr error
			for idx, nr := range wave {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				p := plans[nr.NodeUUID]
				// Rotate holders so each node in the wave pulls from a different peer source.
				if len(holders) > 0 {
					primary := holders[idx%len(holders)]
					ordered := append([]string{primary}, holders...)
					p.ImagePeerNodeUUIDs = ordered
				}
				wg.Add(1)
				go func(rank int, roleStr, nodeUUID string, plan DistributedRuntimePlan) {
					defer wg.Done()
					if _, err := m.sendDistributedStage(ctx, d, gen, rank, roleStr, nodeUUID, "prepare_image", plan, regAuth, "", "", ""); err != nil {
						errMu.Lock()
						if waveErr == nil {
							waveErr = fmt.Errorf("node %s: %w", shortUUID(nodeUUID), err)
						}
						errMu.Unlock()
					}
				}(nr.Rank, role, nr.NodeUUID, p)
			}
			wg.Wait()
			if waveErr != nil {
				return waveErr
			}
			for _, nr := range wave {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				if err := m.waitForSingleNodePhase(ctx, d, gen, nr.Rank, role, nr.NodeUUID, "image_ready", 30*time.Minute); err != nil {
					return err
				}
				holders = append(holders, nr.NodeUUID)
			}
		}
		return m.waitForAllNodesPhase(ctx, d, gen, "image_ready", 30*time.Minute)
	}

	// Dispatch image preparation to all N nodes.
	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	for i, nr := range d.Spec.Nodes {
		role := "worker"
		if i == 0 {
			role = "head"
		}
		plan := plans[nr.NodeUUID]
		plan.ImagePeerNodeUUIDs = append([]string(nil), initialHolders...)
		if ephURL != "" && nr.NodeUUID != ephSourceUUID {
			plan.EphemeralPeerURL = ephURL
			plan.EphemeralPeerFingerprint = ephFP
		}
		wg.Add(1)
		go func(rank int, roleStr, nodeUUID string, p DistributedRuntimePlan) {
			defer wg.Done()
			if _, err := m.sendDistributedStage(ctx, d, gen, rank, roleStr, nodeUUID, "prepare_image", p, regAuth, "", ephToken, ""); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("node %s: %w", shortUUID(nodeUUID), err)
				}
				errMu.Unlock()
			}
		}(i, role, nr.NodeUUID, plan)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return m.waitForAllNodesPhase(ctx, d, gen, "image_ready", 30*time.Minute)
}

func (m *Manager) orchestrateModelStage(
	ctx context.Context,
	d DistributedDeployment,
	gen uint64,
	plans map[string]DistributedRuntimePlan,
	modelToken string,
) error {
	ms := d.Spec.Model
	// For registry/custom_url mirror on multi-node LAN, pull on Head first so
	// remaining N-1 workers copy over high-speed LAN peer link instead of N internet pulls.
	headFirstPeer := len(d.Spec.Nodes) > 1 && (ms.SourceType == "registry" || (ms.SourceType == "custom_url" && ms.CustomBaseURL != "")) && m.mode() == ""

	if headFirstPeer {
		// Check if any cluster node (Head, Worker, or another member) already
		// holds this model in its CSGLite model library. If so, seed Head with
		// those peer holders so Head copies over high-speed LAN instead of
		// re-downloading from the internet.
		existingHolders := m.findModelPeerHolders(ms)
		headUUID := d.Spec.Nodes[0].NodeUUID
		headPlan := plans[headUUID]
		if len(existingHolders) > 0 {
			headPlan.ModelPeerNodeUUIDs = existingHolders
		}
		if _, err := m.sendDistributedStage(ctx, d, gen, 0, "head", headUUID, "prepare_model", headPlan, nil, modelToken, "", ""); err != nil {
			return fmt.Errorf("head %s: %w", shortUUID(headUUID), err)
		}
		if err := m.waitForSingleNodePhase(ctx, d, gen, 0, "head", headUUID, "model_ready", 2*time.Hour); err != nil {
			return err
		}
		// Binary-tree peer cascade (1 -> 2 -> 4 -> 8) starting from all nodes
		// that already hold the model (existingHolders + Head).
		holders := append([]string{headUUID}, existingHolders...)
		dedupHolders := make([]string, 0, len(holders))
		seenHolder := map[string]bool{}
		for _, h := range holders {
			if h != "" && !seenHolder[h] {
				seenHolder[h] = true
				dedupHolders = append(dedupHolders, h)
			}
		}
		holders = dedupHolders
		pending := append([]DistributedNodeRole(nil), d.Spec.Nodes[1:]...)
		for len(pending) > 0 {
			waveSize := len(holders)
			if waveSize > len(pending) {
				waveSize = len(pending)
			}
			wave := pending[:waveSize]
			pending = pending[waveSize:]
			var wg sync.WaitGroup
			var errMu sync.Mutex
			var waveErr error
			for idx, nr := range wave {
				p := plans[nr.NodeUUID]
				primary := holders[idx%len(holders)]
				p.ModelPeerNodeUUIDs = append([]string{primary}, holders...)
				wg.Add(1)
				go func(rank int, nodeUUID string, plan DistributedRuntimePlan) {
					defer wg.Done()
					if _, err := m.sendDistributedStage(ctx, d, gen, rank, "worker", nodeUUID, "prepare_model", plan, nil, modelToken, "", ""); err != nil {
						errMu.Lock()
						if waveErr == nil {
							waveErr = fmt.Errorf("worker %s: %w", shortUUID(nodeUUID), err)
						}
						errMu.Unlock()
					}
				}(nr.Rank, nr.NodeUUID, p)
			}
			wg.Wait()
			if waveErr != nil {
				return waveErr
			}
			for _, nr := range wave {
				if err := m.waitForSingleNodePhase(ctx, d, gen, nr.Rank, "worker", nr.NodeUUID, "model_ready", 2*time.Hour); err != nil {
					return err
				}
				holders = append(holders, nr.NodeUUID)
			}
		}
		return m.waitForAllNodesPhase(ctx, d, gen, "model_ready", 2*time.Hour)
	}

	// Resolve initial peer holders when model.source_type == "peer".
	var peerModelHolders []string
	if ms.SourceType == "peer" {
		if ms.SourceNodeUUID != "" {
			peerModelHolders = []string{ms.SourceNodeUUID}
		} else {
			peerModelHolders = m.findModelPeerHolders(ms)
		}
	}

	// Binary-tree peer cascade for explicit `model.source_type == "peer"` in LAN
	// mode (N >= 2): e.g. when an external macOS controller holds the model and
	// deploys to 2+ Linux nodes, the controller uploads only once to the first
	// wave and subsequent nodes copy over 200GbE between Linux workers.
	if ms.SourceType == "peer" && m.mode() == "" && len(d.Spec.Nodes) >= 2 && len(peerModelHolders) > 0 {
		holders := append([]string(nil), peerModelHolders...)
		holderSet := map[string]bool{}
		for _, h := range holders {
			holderSet[h] = true
		}
		var pending []DistributedNodeRole
		for _, nr := range d.Spec.Nodes {
			if holderSet[nr.NodeUUID] {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				if _, err := m.sendDistributedStage(ctx, d, gen, nr.Rank, role, nr.NodeUUID, "prepare_model", plans[nr.NodeUUID], nil, modelToken, "", ""); err != nil {
					return fmt.Errorf("node %s: %w", shortUUID(nr.NodeUUID), err)
				}
			} else {
				pending = append(pending, nr)
			}
		}
		for len(pending) > 0 {
			waveSize := len(holders)
			if waveSize > len(pending) {
				waveSize = len(pending)
			}
			wave := pending[:waveSize]
			pending = pending[waveSize:]
			var wg sync.WaitGroup
			var errMu sync.Mutex
			var waveErr error
			for idx, nr := range wave {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				p := plans[nr.NodeUUID]
				primary := holders[idx%len(holders)]
				p.ModelPeerNodeUUIDs = append([]string{primary}, holders...)
				wg.Add(1)
				go func(rank int, roleStr, nodeUUID string, plan DistributedRuntimePlan) {
					defer wg.Done()
					if _, err := m.sendDistributedStage(ctx, d, gen, rank, roleStr, nodeUUID, "prepare_model", plan, nil, modelToken, "", ""); err != nil {
						errMu.Lock()
						if waveErr == nil {
							waveErr = fmt.Errorf("node %s: %w", shortUUID(nodeUUID), err)
						}
						errMu.Unlock()
					}
				}(nr.Rank, role, nr.NodeUUID, p)
			}
			wg.Wait()
			if waveErr != nil {
				return waveErr
			}
			for _, nr := range wave {
				role := "worker"
				if nr.Rank == 0 {
					role = "head"
				}
				if err := m.waitForSingleNodePhase(ctx, d, gen, nr.Rank, role, nr.NodeUUID, "model_ready", 2*time.Hour); err != nil {
					return err
				}
				holders = append(holders, nr.NodeUUID)
			}
		}
		return m.waitForAllNodesPhase(ctx, d, gen, "model_ready", 2*time.Hour)
	}

	var ephURL, ephFP, ephToken string
	var ephSourceUUID string
	if ms.SourceType == "peer" && m.mode() == "gateway" && len(peerModelHolders) > 0 {
		ephSourceUUID = peerModelHolders[0]
		srcRank, srcRole := nodeRankRole(d.Spec.Nodes, ephSourceUUID)
		srcPlan := m.planWithFallbackInterconnectIP(ephSourceUUID, plans[ephSourceUUID])
		if resp, err := m.sendDistributedStage(ctx, d, gen, srcRank, srcRole, ephSourceUUID, "prepare_model", srcPlan, nil, "", "", "model"); err == nil && resp.EphemeralPeerURL != "" {
			ephURL, ephFP, ephToken = resp.EphemeralPeerURL, resp.EphemeralPeerFingerprint, resp.EphemeralPeerToken
		}
	}

	// For N=1 LAN registry/custom_url mirror deployments (e.g., macOS controller
	// deploying to 1 Linux GPU node), seed ModelPeerNodeUUIDs with any cluster
	// member (including the controller itself) that already holds the model.
	if len(peerModelHolders) == 0 && m.mode() == "" && (ms.SourceType == "registry" || (ms.SourceType == "custom_url" && ms.CustomBaseURL != "")) {
		peerModelHolders = m.findModelPeerHolders(ms)
	}

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	for i, nr := range d.Spec.Nodes {
		role := "worker"
		if i == 0 {
			role = "head"
		}
		p := plans[nr.NodeUUID]
		if len(peerModelHolders) > 0 {
			p.ModelPeerNodeUUIDs = append([]string(nil), peerModelHolders...)
		}
		if ephURL != "" && nr.NodeUUID != ephSourceUUID {
			p.EphemeralPeerURL = ephURL
			p.EphemeralPeerFingerprint = ephFP
		}
		wg.Add(1)
		go func(rank int, roleStr, nodeUUID string, plan DistributedRuntimePlan) {
			defer wg.Done()
			if _, err := m.sendDistributedStage(ctx, d, gen, rank, roleStr, nodeUUID, "prepare_model", plan, nil, modelToken, ephToken, ""); err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("node %s: %w", shortUUID(nodeUUID), err)
				}
				errMu.Unlock()
			}
		}(i, role, nr.NodeUUID, p)
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return m.waitForAllNodesPhase(ctx, d, gen, "model_ready", 2*time.Hour)
}

func (m *Manager) waitForSingleNodePhase(ctx context.Context, d DistributedDeployment, gen uint64, rank int, role, nodeUUID, wantPhase string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("node %s timed out waiting for %s", shortUUID(nodeUUID), wantPhase)
		}
		pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, err := m.sendDistributedStage(pollCtx, d, gen, rank, role, nodeUUID, "status", DistributedRuntimePlan{}, nil, "", "", "")
		cancel()
		if err == nil {
			m.updateDistributedStatus(d.ID, gen, func(st *DistributedDeploymentStatus) {
				if st.Nodes == nil {
					st.Nodes = map[string]DistributedNodeStatus{}
				}
				st.Nodes[nodeUUID] = resp.Status
			})
			if resp.Status.Phase == wantPhase {
				return nil
			}
			if resp.Status.Phase == "failed" {
				return fmt.Errorf("node %s failed: %s", shortUUID(nodeUUID), resp.Status.Error)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (m *Manager) waitForAllNodesPhase(ctx context.Context, d DistributedDeployment, gen uint64, wantPhase string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for all nodes to reach %s", wantPhase)
		}
		allDone := true
		for i, nr := range d.Spec.Nodes {
			role := "worker"
			if i == 0 {
				role = "head"
			}
			pollCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			resp, err := m.sendDistributedStage(pollCtx, d, gen, i, role, nr.NodeUUID, "status", DistributedRuntimePlan{}, nil, "", "", "")
			cancel()
			if err != nil {
				allDone = false
				continue
			}
			m.updateDistributedStatus(d.ID, gen, func(st *DistributedDeploymentStatus) {
				if st.Nodes == nil {
					st.Nodes = map[string]DistributedNodeStatus{}
				}
				st.Nodes[nr.NodeUUID] = resp.Status
			})
			if resp.Status.Phase == "failed" {
				return fmt.Errorf("node %s (%s) failed: %s", resp.Status.NodeName, shortUUID(nr.NodeUUID), resp.Status.Error)
			}
			if resp.Status.Phase != wantPhase {
				allDone = false
			}
		}
		if allDone {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (m *Manager) sendDistributedStage(
	ctx context.Context,
	d DistributedDeployment,
	gen uint64,
	rank int,
	role string,
	nodeUUID string,
	stage string,
	plan DistributedRuntimePlan,
	regAuth *DistributedRegistryAuth,
	modelToken string,
	ephemeralToken string,
	startEphemeralServe string,
) (DistributedAssignResponse, error) {
	req := DistributedAssignRequest{
		Assignment: DistributedAssignment{
			ID:             d.ID,
			Name:           d.Name,
			ControllerUUID: m.identity.UUID,
			Generation:     gen,
			Desired:        d.Desired,
			Stage:          stage,
			Role:           role,
			Rank:           rank,
			Spec:           d.Spec,
			Plan:           plan,
		},
		RegistryAuth:        regAuth,
		ModelAuthToken:      modelToken,
		EphemeralPeerToken:  ephemeralToken,
		StartEphemeralServe: startEphemeralServe,
	}
	if nodeUUID == m.identity.UUID {
		return m.receiveDistributedAssignment(m.identity.UUID, req)
	}
	return m.callNodeDistributedAssign(ctx, nodeUUID, req)
}

func (m *Manager) broadcastDistributedStage(ctx context.Context, d DistributedDeployment, stage, finalPhase string) {
	m.broadcastDistributedStageAndWait(ctx, d, stage, finalPhase, finalPhase != "")
}

func (m *Manager) broadcastDistributedStageAndWait(ctx context.Context, d DistributedDeployment, stage, waitNodePhase string, updateControllerPhase bool) {
	allAck := true
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, nr := range d.Spec.Nodes {
		role := "worker"
		if i == 0 {
			role = "head"
		}
		wg.Add(1)
		go func(rank int, roleStr, nodeUUID string) {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			resp, err := m.sendDistributedStage(callCtx, d, d.Generation, rank, roleStr, nodeUUID, stage, DistributedRuntimePlan{}, nil, "", "", "")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				allAck = false
				return
			}
			m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
				if st.Nodes == nil {
					st.Nodes = map[string]DistributedNodeStatus{}
				}
				st.Nodes[nodeUUID] = resp.Status
			})
		}(i, role, nr.NodeUUID)
	}
	wg.Wait()
	if waitNodePhase == "" || !allAck {
		return
	}
	// Confirm every node has actually completed container stop/delete before
	// advancing (e.g. setting controller finalPhase or launching recovery preflight).
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		allFinal := true
		for i, nr := range d.Spec.Nodes {
			role := "worker"
			if i == 0 {
				role = "head"
			}
			pollCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			resp, err := m.sendDistributedStage(pollCtx, d, d.Generation, i, role, nr.NodeUUID, "status", DistributedRuntimePlan{}, nil, "", "", "")
			cancel()
			if err != nil {
				allFinal = false
				continue
			}
			m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
				if st.Nodes == nil {
					st.Nodes = map[string]DistributedNodeStatus{}
				}
				st.Nodes[nr.NodeUUID] = resp.Status
			})
			if resp.Status.Phase != waitNodePhase {
				allFinal = false
			}
		}
		if allFinal {
			if updateControllerPhase {
				m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
					st.Phase = waitNodePhase
					st.Detail = waitNodePhase
				})
			}
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// distributedControllerLoop runs continuously on controllers to:
//  1. Retry tombstone stop/delete against nodes that were offline.
//  2. Seamlessly monitor / re-attach healthy deployments across controller restarts.
//  3. Detect host reboots via #6 BootID changes and run debounced auto-recovery
//     (strictly gated by m.distributedClusterEnabled() at entry).
func (m *Manager) distributedControllerLoop(ctx context.Context) {
	tick := time.NewTicker(4 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !m.Active() || m.mode() == "worker" || !m.store.InCluster() || m.deployments == nil {
			continue
		}
		for _, d := range m.deployments.listDistributed(true) {
			if ctx.Err() != nil {
				return
			}
			// Retry incomplete stop/delete tombstones for previously offline nodes.
			if d.Desired == "deleted" && d.Status.Phase != "deleted" {
				m.broadcastDistributedStage(ctx, d, "delete", "deleted")
				continue
			}
			if d.Desired == "stopped" && d.Status.Phase == "stopping" {
				m.broadcastDistributedStage(ctx, d, "stop", "stopped")
				continue
			}
			if d.Desired != "running" {
				continue
			}

			// Skip deployments already being orchestrated.
			m.distMu.Lock()
			_, busy := m.distOrchRuns[d.ID]
			m.distMu.Unlock()
			if busy {
				continue
			}

			switch d.Status.Phase {
			case "ready", "recovering":
				m.reconcileRunningDistributed(ctx, d)
			case "pending", "preflight", "pulling_image", "syncing_model", "starting":
				// Controller restarted mid-startup: cleanly transition to failed and stop any partial containers.
				m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
					st.Phase = "failed"
					st.Error = "controller restarted while deployment was starting; restart to resume"
					st.Detail = "stopped partial containers"
				})
				stopCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				m.broadcastDistributedStage(stopCtx, d, "stop", "")
				cancel()
			}
		}
	}
}

func (m *Manager) reconcileRunningDistributed(ctx context.Context, d DistributedDeployment) {
	rebootDetected := false
	nodeFailed := false
	allOnline := true

	for i, nr := range d.Spec.Nodes {
		st := m.candidateStatus(nr.NodeUUID)
		if st == nil {
			allOnline = false
			continue
		}
		prev := d.Status.Nodes[nr.NodeUUID]
		if st.Capabilities != nil && st.Capabilities.OSBaseline.BootID != "" && prev.BootID != "" && st.Capabilities.OSBaseline.BootID != prev.BootID {
			m.logf("cluster: dist %q (%s) detected host reboot on node=%s (%s): boot_id changed %s -> %s",
				d.Name, shortUUID(d.ID), shortUUID(nr.NodeUUID), st.Name, shortUUID(prev.BootID), shortUUID(st.Capabilities.OSBaseline.BootID))
			rebootDetected = true
		}
		// Poll worker receipt health.
		role := "worker"
		if i == 0 {
			role = "head"
		}
		pollCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		resp, err := m.sendDistributedStage(pollCtx, d, d.Generation, i, role, nr.NodeUUID, "status", DistributedRuntimePlan{}, nil, "", "", "")
		cancel()
		if err != nil {
			m.logf("cluster: dist %q (%s) health poll failed for node=%s (%s): %v",
				d.Name, shortUUID(d.ID), shortUUID(nr.NodeUUID), st.Name, err)
			allOnline = false
			continue
		}
		m.updateDistributedStatus(d.ID, d.Generation, func(ds *DistributedDeploymentStatus) {
			if ds.Nodes == nil {
				ds.Nodes = map[string]DistributedNodeStatus{}
			}
			// Preserve recorded boot_id when node hasn't rebooted.
			updated := resp.Status
			if updated.BootID == "" {
				updated.BootID = prev.BootID
			}
			ds.Nodes[nr.NodeUUID] = updated
		})
		if resp.Status.Phase == "failed" || resp.Status.Phase == "restarting" || resp.Status.Phase == "stopped" {
			m.logf("cluster: dist %q (%s) unhealthy node=%s (%s) role=%s phase=%s err=%q",
				d.Name, shortUUID(d.ID), shortUUID(nr.NodeUUID), st.Name, role, resp.Status.Phase, resp.Status.Error)
			nodeFailed = true
		}
	}

	if !rebootDetected && !nodeFailed {
		return
	}

	if !d.Spec.AutoRecoverEnabled() {
		if nodeFailed {
			m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
				st.Phase = "failed"
				st.Error = "one or more nodes failed (auto_recover is disabled)"
			})
			// Tear down sibling containers so Head does not keep serving a degraded group.
			stopCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			m.broadcastDistributedStage(stopCtx, d, "stop", "")
		}
		return
	}

	// EE background entry-point license check (per docs/agent-guidelines/ee-features.md).
	if !m.distributedClusterEnabled() {
		m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
			st.Phase = "failed"
			st.Error = "auto-recovery skipped: Enterprise distributed cluster license is not active"
		})
		return
	}

	if !allOnline {
		m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
			st.Phase = "recovering"
			st.Detail = "waiting for all nodes to come online after reboot/failure"
		})
		return
	}

	// Debounce (15s) and cap consecutive auto-recovery attempts (3) to prevent boot storms.
	now := time.Now()
	m.distMu.Lock()
	rec := m.distRecover[d.ID]
	if rec == nil {
		rec = &autoRecoverState{detectedAt: now, nextAttempt: now.Add(autoRecoverDebounce)}
		m.distRecover[d.ID] = rec
	}
	if rec.attempts >= autoRecoverMaxAttempts {
		m.distMu.Unlock()
		m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
			st.Phase = "failed"
			st.Error = fmt.Sprintf("auto-recovery exhausted after %d attempts; inspect logs and restart manually", autoRecoverMaxAttempts)
		})
		return
	}
	if now.Before(rec.nextAttempt) {
		m.distMu.Unlock()
		m.updateDistributedStatus(d.ID, d.Generation, func(st *DistributedDeploymentStatus) {
			st.Phase = "recovering"
			st.Detail = "node reboot/failure detected; debouncing before full-group recovery"
		})
		return
	}
	rec.attempts++
	backoff := autoRecoverDebounce * time.Duration(1<<(rec.attempts-1))
	rec.nextAttempt = now.Add(backoff)
	m.distMu.Unlock()

	var nextGen uint64
	recoveredAt := time.Now().UTC()
	_ = m.deployments.updateDistributed(d.ID, func(cur *DistributedDeployment, exists bool) error {
		if !exists || cur.Desired != "running" {
			return errors.New("not running")
		}
		cur.Generation++
		nextGen = cur.Generation
		cur.Status.Phase = "recovering"
		cur.Status.Error = ""
		cur.Status.Detail = "rebuilding group after node reboot/failure"
		cur.Status.AutoRecoveredAt = &recoveredAt
		cur.Status.AutoRecoverCount++
		cur.UpdatedAt = recoveredAt
		cur.Status.UpdatedAt = recoveredAt
		return nil
	})
	if nextGen > 0 {
		// stopping_stale: cleanly stop all sibling containers AND wait for them
		// to confirm "stopped" so ServePort/DistPort are released before preflight.
		stale := d
		stale.Generation = nextGen
		stopCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		m.broadcastDistributedStageAndWait(stopCtx, stale, "stop", "stopped", false)
		cancel()
		m.logf("cluster: auto-recovering distributed deployment %q (%s) generation %d", d.Name, shortUUID(d.ID), nextGen)
		m.launchDistributedOrchestration(d.ID, nextGen, nil, "")
	}
}

func containsStrSlice(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}

func nodeRankRole(nodes []DistributedNodeRole, nodeUUID string) (int, string) {
	for i, nr := range nodes {
		if nr.NodeUUID == nodeUUID {
			if i == 0 {
				return 0, "head"
			}
			return i, "worker"
		}
	}
	return 0, "worker"
}

func (m *Manager) planWithFallbackInterconnectIP(nodeUUID string, plan DistributedRuntimePlan) DistributedRuntimePlan {
	if strings.TrimSpace(plan.NodeInterconnectIP) != "" {
		return plan
	}
	st := m.candidateStatus(nodeUUID)
	if st != nil && st.Capabilities != nil {
		for _, iface := range st.Capabilities.Network.Interfaces {
			if !strings.EqualFold(iface.State, "up") {
				continue
			}
			for _, ipStr := range iface.IPv4Addrs {
				if ipStr != "" && ipStr != "127.0.0.1" {
					plan.NodeInterconnectIP = ipStr
					return plan
				}
			}
		}
	}
	return plan
}

// findModelPeerHolders returns UUIDs of online cluster nodes (including self)
// that advertise or locally hold the requested model repository.
func (m *Manager) findModelPeerHolders(ms DistributedModelSpec) []string {
	wantID := modelClusterLookupID(ms.Repository, ms.ArtifactSource)
	wantRepo := strings.Trim(strings.TrimSpace(ms.Repository), "/")
	wantSrc := strings.ToLower(strings.TrimSpace(ms.ArtifactSource))
	if wantSrc == "" {
		wantSrc = "opencsg"
	}
	var holders []string
	seen := map[string]bool{}
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			holders = append(holders, id)
		}
	}

	if dh, ok := m.opts.Host.(DistributedDeploymentHost); ok {
		if _, hasLocal := m.localModelIfMatches(dh, ms.Repository, ms.ArtifactSource, ms.Revision); hasLocal {
			add(m.identity.UUID)
		}
	}
	checkStatus := func(nodeUUID string, st *Status) {
		if st == nil {
			return
		}
		for _, mod := range st.Models {
			if strings.HasPrefix(mod.ID, DeploymentModelPrefix) {
				continue
			}
			if strings.EqualFold(mod.ID, wantID) ||
				(strings.EqualFold(strings.Trim(mod.Repo, "/"), wantRepo) && (mod.Source == "" || strings.EqualFold(mod.Source, wantSrc))) {
				add(nodeUUID)
				return
			}
		}
	}
	checkStatus(m.identity.UUID, m.cachedLocalStatus(context.Background()))
	for _, mem := range m.store.Members() {
		checkStatus(mem.UUID, m.candidateStatus(mem.UUID))
	}
	return holders
}

func (m *Manager) resetAutoRecover(id string) {
	m.distMu.Lock()
	delete(m.distRecover, id)
	m.distMu.Unlock()
}

func summarizePreflightFailures(pre DistributedPreflightResponse) string {
	var msgs []string
	for _, c := range pre.Checks {
		if c.Status == "fail" {
			msgs = append(msgs, c.Message)
		}
	}
	for _, n := range pre.Nodes {
		for _, c := range n.Checks {
			if c.Status == "fail" {
				label := n.NodeName
				if label == "" {
					label = shortUUID(n.NodeUUID)
				}
				msgs = append(msgs, fmt.Sprintf("%s: %s", label, c.Message))
			}
		}
	}
	if len(msgs) == 0 {
		return "preflight checks did not pass"
	}
	return strings.Join(msgs, "; ")
}
