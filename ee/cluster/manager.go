// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	publictunnel "github.com/opencsgs/csglite/ee/cluster/public"
	"github.com/opencsgs/csglite/internal/inference"
)

// DefaultListenAddr is the node-to-node listener; every node may use a
// different port, the discovery record carries the real one.
const DefaultListenAddr = ":11438"

// Host is what the manager needs from the CSGLite server it runs inside.
type Host interface {
	// LocalStatus reports this node's models, hardware and load. The
	// manager fills in identity and cluster fields.
	LocalStatus(ctx context.Context) Status
	// LocalEngine returns the local inference engine for a model so the
	// scheduler can pick this node like any other. opts.Kind says which
	// engine the request needs: a node answers chat and embedding requests
	// from different processes started with different flags, so a locally
	// placed embedding request served by a chat engine would reach a
	// llama-server that was never given --embeddings.
	LocalEngine(ctx context.Context, modelID string, opts EngineOptions) (inference.Engine, error)
	// InferenceHandler serves a forwarded request on this node only.
	InferenceHandler() http.Handler
	// PullHandler creates a pull job on this node (POST /api/pull/jobs body).
	PullHandler() http.Handler
	// ModelBundle describes a complete local model for a peer to copy, or
	// returns an error when the model is absent or still downloading.
	ModelBundle(modelID string) (*ModelBundle, error)
	// PullSpec turns a cluster model id into the repository and artifact
	// source a pull job needs: registry-prefixed ids such as
	// "modelscope/Qwen/Qwen3.5-2B" split into ("Qwen/Qwen3.5-2B", "modelscope").
	PullSpec(modelID string) (repo, artifactSource string)
	// NodeLimit is the licensed member cap including this node; 0 = unlimited.
	NodeLimit() int
	// Licensed reports whether an enterprise license is in effect.
	Licensed() bool
	Version() string
	APIPort() int
}

// DistributedClusterFeature is an optional Host interface reporting whether
// the Enterprise distributed cluster feature is licensed and active. Hosts
// that do not implement it default to disabled (fail closed).
type DistributedClusterFeature interface {
	DistributedClusterEnabled() bool
}

// EngineKind names the kind of inference engine a routed request needs. It
// travels with the request because the node that ends up serving it has to
// load the matching engine, and only the caller knows which one was asked for.
type EngineKind string

const (
	// EngineChat is the default: chat, completion and messages requests.
	EngineChat EngineKind = ""
	// EngineEmbedding is an embeddings request, served by a process started
	// in embedding mode.
	EngineEmbedding EngineKind = "embedding"
)

// EngineOptions are the runtime overrides a request may carry.
type EngineOptions struct {
	// Kind selects the engine a request needs. The zero value is EngineChat
	// so callers that only ever wanted chat keep working unchanged.
	Kind        EngineKind
	NumCtx      int
	NumParallel int
	NGPULayers  int
	CacheTypeK  string
	CacheTypeV  string
	DType       string
}

// Options configure a Manager.
type Options struct {
	// Public roles share membership and scheduling with LAN, but use outbound
	// tunnels instead of peer listeners. Empty means the existing LAN mode.
	Mode             string
	PublicListenAddr string
	AllowHTTP        bool
	GatewayURL       string
	TLSCertFile      string
	TLSKeyFile       string
	TLSCAFile        string
	PublicInference  http.Handler
	// ResetWorkerRole persists standalone mode after a worker leaves.
	ResetWorkerRole func() error
	// ConfigureWorkerRole saves the selected transport and returns a rollback for failed joins.
	ConfigureWorkerRole func(gateway string, allowHTTP bool, caFile string) (func() error, error)
	Dir                 string
	Host                Host
	Discoverer          Discoverer
	ListenAddr          string
	// Seeds are static cluster endpoints (host:port) to probe when
	// multicast is unavailable.
	Seeds []string
	// JoinToken, when set and the node is unpaired, joins automatically at
	// startup (CSGHUB_LITE_CLUSTER_JOIN_TOKEN).
	JoinToken string
	// AutoFormSecret, when set, forms the cluster automatically: every node
	// provisioned with the same secret founds or joins the same derived
	// cluster with no create or join step (see autoform.go). AutoFormName is
	// the display name the founding node gives it.
	AutoFormSecret string
	AutoFormName   string
	// AdvertiseHost, when set, is the host name or IP published to peers
	// instead of the address the peer observed (for NAT-free but multi-homed
	// boxes that should be reached on one interface).
	AdvertiseHost string
	Logf          func(format string, args ...any)
}

// Manager runs the cluster on one node.
type Manager struct {
	deploymentWG        sync.WaitGroup
	deploymentMu        sync.Mutex
	deploymentRuns      map[string]deploymentRun
	deployments         *deploymentStore
	deploymentWake      chan struct{}
	publicConnectionMu  sync.Mutex
	publicConnection    *publicGatewayConnection
	publicGateway       *publictunnel.Gateway
	publicHTTP          *http.Server
	workerConnection    atomic.Pointer[publicWorkerConnection]
	publicWake          chan struct{}
	publicStatusUpdates chan chan error
	publicProofMu       sync.Mutex
	publicJoinMu        sync.Mutex
	activationMu        sync.Mutex
	detachedWorker      atomic.Bool
	publicProofs        map[string]time.Time
	opts                Options
	logf                func(string, ...any)
	identity            *Identity
	store               *Store
	dir                 *Directory
	affinity            *Affinity
	perf                *perfStore
	peers               *peerClientCache

	mu          sync.RWMutex
	ctx         context.Context
	cancel      context.CancelFunc
	runCtx      context.Context
	runCancel   context.CancelFunc
	active      bool
	listenPort  int
	peerServer  *http.Server
	startedAt   time.Time
	started     bool
	lastGossip  time.Time
	gossipWake  chan struct{}
	discoverer  Discoverer
	observedMu  sync.Mutex
	observedIPs map[string]time.Time
	statusMu    sync.Mutex
	statusCache *Status
	statusAt    time.Time
	nodeProbe   *nodeProbeCache
	rejectMu    sync.Mutex
	rejectedBy  map[string]time.Time

	distMu           sync.Mutex
	distExec         ContainerExecutor
	distRuns         map[string]*distributedWorkerRun
	distOrchRuns     map[string]*controllerOrchestrationRun
	distRecover      map[string]*autoRecoverState
	distEphemeral    map[string]*ephemeralTransferServer
	peerImageSaveSem chan struct{}
	nodeTransferSem  chan struct{}
}

// New prepares a manager; Start opens the listener and begins discovery.
func New(opts Options) (*Manager, error) {
	if opts.Host == nil {
		return nil, errors.New("cluster: Host is required")
	}
	if opts.Dir == "" {
		return nil, errors.New("cluster: Dir is required")
	}
	if opts.ListenAddr == "" {
		opts.ListenAddr = DefaultListenAddr
	}
	if opts.Discoverer == nil {
		opts.Discoverer = NewMDNSDiscoverer()
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	id, err := LoadOrCreateIdentity(opts.Dir, defaultNodeName())
	if err != nil {
		return nil, err
	}
	if name := id.DisplayName(); isGeneratedNodeName(name, id.UUID) && name != defaultNodeName() {
		if err := id.SaveName(defaultNodeName()); err != nil {
			return nil, fmt.Errorf("cluster: update generated node name: %w", err)
		}
	}

	store, err := OpenStore(opts.Dir)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		publicStatusUpdates: make(chan chan error, 1),
		publicWake:          make(chan struct{}, 1),
		publicProofs:        make(map[string]time.Time),
		opts:                opts,
		logf:                logf,
		identity:            id,
		store:               store,
		dir:                 NewDirectory(),
		affinity:            NewAffinity(),
		perf:                newPerfStore(filepath.Join(opts.Dir, "perf.json")),
		peers:               newPeerClientCache(id),
		gossipWake:          make(chan struct{}, 1),
		discoverer:          opts.Discoverer,
		observedIPs:         map[string]time.Time{},
		nodeProbe:           newNodeProbeCache(probeLocalCapabilities),
		distRuns:            map[string]*distributedWorkerRun{},
		distOrchRuns:        map[string]*controllerOrchestrationRun{},
		distRecover:         map[string]*autoRecoverState{},
		distEphemeral:       map[string]*ephemeralTransferServer{},
		peerImageSaveSem:    make(chan struct{}, maxConcurrentPeerImageSaves),
		nodeTransferSem:     make(chan struct{}, maxConcurrentNodeTransfers),
	}
	m.deployments, err = openDeploymentStore(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("open deployments: %w", err)
	}
	m.nodeProbe.onUpdated = m.onNodeProbeUpdated
	m.deploymentWake = make(chan struct{}, 1)
	m.deploymentRuns = make(map[string]deploymentRun)
	if err := m.preparePublic(); err != nil {
		return nil, err
	}
	for _, mem := range store.Members() {
		m.dir.Track(mem.UUID, m.seedAddressesFor(mem))
	}
	return m, nil
}

// Identity returns this node's identity.
func (m *Manager) Identity() *Identity { return m.identity }

// Store exposes the membership store (read-mostly; mutations go through the
// manager so peers are told).
func (m *Manager) Store() *Store { return m.store }

// Directory exposes the live member view.
func (m *Manager) Directory() *Directory { return m.dir }

// forgetNode drops everything this node holds about a former member: its live
// health and addresses, and the pooled connections to it. Forgetting one
// without the other would leave a client trusting a certificate for a node
// that is no longer a member.
func (m *Manager) forgetNode(nodeUUID string) {
	if m.mode() == "gateway" {
		if g := m.publicHub(); g != nil {
			g.Disconnect(nodeUUID)
		}
	}
	m.dir.Forget(nodeUUID)
	m.peers.forget(nodeUUID)
}

// ListenPort is the bound cluster port.
func (m *Manager) ListenPort() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.listenPort
}

// Start prepares the manager. Networking stays off ("dormant") on a plain
// single machine: no listener, no multicast, no polling goroutines. It is
// switched on (Activate) when the node was provisioned with a shared secret
// or a join token, already belongs to a cluster, was enabled before, or when
// an operator performs a cluster action.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.ctx, m.cancel = context.WithCancel(ctx)
	m.startedAt = time.Now()
	m.started = true
	m.startDeploymentLoopsLocked()
	m.mu.Unlock()
	if m.shouldActivateAtStart() {
		return m.Activate()
	}
	m.logf("cluster: node %s (%s) is dormant; no cluster secret, token or membership configured", shortUUID(m.identity.UUID), m.identity.DisplayName())
	return nil
}

// opts stays immutable after construction. An explicitly detached public
// worker uses the normal LAN paths for the remainder of this process.
func (m *Manager) mode() string {
	if m.workerConnection.Load() != nil {
		return "worker"
	}
	if m.opts.Mode == "gateway" {
		return "gateway"
	}
	return ""
}

func (m *Manager) gatewayURL() string {
	if worker := m.workerConnection.Load(); worker != nil {
		return worker.gateway
	}
	return ""
}

func (m *Manager) startupJoinToken() string {
	if m.detachedWorker.Load() || (m.mode() == "" && m.store.Settings().AutoFormPaused) {
		return ""
	}
	return strings.TrimSpace(m.opts.JoinToken)
}

func (m *Manager) shouldActivateAtStart() bool {
	return m.mode() != "" || m.AutoFormEnabled() || m.startupJoinToken() != "" || m.store.InCluster() || m.store.Settings().Enabled
}

// Active reports whether the listener and discovery are running.
func (m *Manager) Active() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.active
}

// Activate opens the peer listener, starts discovery and the background
// loops, and remembers the choice so the node comes up active next time.
// It is idempotent.
func (m *Manager) Activate() error {
	m.activationMu.Lock()
	defer m.activationMu.Unlock()
	if m.mode() != "" {
		return m.activatePublic()
	}
	m.mu.Lock()
	if m.active {
		m.mu.Unlock()
		return nil
	}
	if m.ctx == nil {
		m.ctx, m.cancel = context.WithCancel(context.Background())
		m.started = true
		m.startDeploymentLoopsLocked()
	}
	runCtx, runCancel := context.WithCancel(m.ctx)
	ln, srv, err := listenPeer(m.opts.ListenAddr, m.identity, m.Peers().peerMux())
	if err != nil {
		runCancel()
		m.mu.Unlock()
		return fmt.Errorf("cluster listener on %s: %w", m.opts.ListenAddr, err)
	}
	m.runCtx, m.runCancel = runCtx, runCancel
	m.listenPort = ln.Addr().(*net.TCPAddr).Port
	m.peerServer = srv
	m.active = true
	m.mu.Unlock()

	if !m.store.Settings().Enabled {
		_, _ = m.store.UpdateSettings(func(s *Settings) { s.Enabled = true })
	}
	go func() {
		if err := serveTLS(runCtx, srv, ln); err != nil {
			m.logf("cluster: peer listener stopped: %v", err)
		}
	}()
	if err := m.discoverer.Start(runCtx, m.announcement(), m.onObservation); err != nil {
		m.logf("cluster: discovery unavailable (%v); relying on static addresses and gossip", err)
	}
	for _, seed := range m.opts.Seeds {
		m.probeSeed(seed)
	}
	go m.pollLoop()
	go m.gossipLoop()
	go m.discoveredRefreshLoop()
	m.warmupNodeProbe(runCtx)
	if token := m.startupJoinToken(); token != "" && !m.store.InCluster() {
		go m.autoJoin(token)
	}
	if m.AutoFormEnabled() {
		go m.autoFormLoop()
	}
	m.logf("cluster: node %s (%s) listening on :%d", shortUUID(m.identity.UUID), m.identity.DisplayName(), m.listenPort)
	return nil
}

// Deactivate closes the listener and discovery and stops every loop, putting
// the node back to dormant. It refuses while the node is a cluster member.
func (m *Manager) Deactivate() error {
	if m.store.InCluster() {
		return errors.New("leave the cluster before disabling the cluster feature")
	}
	m.deactivate()
	_, _ = m.store.UpdateSettings(func(s *Settings) { s.Enabled = false })
	m.logf("cluster: node %s is dormant", shortUUID(m.identity.UUID))
	return nil
}

func (m *Manager) deactivate() {
	m.mu.Lock()
	if !m.active {
		m.mu.Unlock()
		return
	}
	cancel := m.runCancel
	publicHTTP, publicGateway := m.publicHTTP, m.publicGateway
	m.active = false
	m.listenPort = 0
	m.peerServer = nil
	m.runCancel = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if publicGateway != nil {
		_ = publicGateway.Close()
	}
	if publicHTTP != nil {
		_ = publicHTTP.Close()
	}
	_ = m.discoverer.Close()
	m.dir.Reset()
	m.peers.closeAll()
	m.invalidateLocalStatus()
}

// Stop shuts the manager down for process exit.
func (m *Manager) Stop() {
	m.deactivate()
	m.mu.Lock()
	cancel := m.cancel
	m.started = false
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	// Clean local worker containers on process shutdown (never sending stop to
	// remote nodes so external controller restarts resume monitoring seamlessly).
	_ = m.cleanupAllDistributedContainers(context.Background())
	m.deploymentWG.Wait()
	m.perf.flush()
}

// context is the lifetime of the current activation (or the manager when
// dormant), which every background loop watches.
func (m *Manager) context() context.Context {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.runCtx != nil && m.active {
		return m.runCtx
	}
	if m.ctx == nil {
		return context.Background()
	}
	return m.ctx
}

// distributedClusterEnabled reports whether Enterprise distributed cluster
// capabilities are licensed on this node. Defaults to false when Host does not
// implement DistributedClusterFeature.
func (m *Manager) distributedClusterEnabled() bool {
	feat, ok := m.opts.Host.(DistributedClusterFeature)
	return ok && feat.DistributedClusterEnabled()
}

// warmupNodeProbe kicks off a non-blocking capability probe only when the
// Enterprise distributed cluster feature is enabled.
func (m *Manager) warmupNodeProbe(ctx context.Context) {
	if !m.distributedClusterEnabled() || m.nodeProbe == nil {
		return
	}
	m.nodeProbe.SnapshotOrWarm(ctx)
}

// onNodeProbeUpdated invalidates the cached local status and notifies the
// public gateway (for public workers) whenever an async probe produces a fresh
// capability snapshot.
func (m *Manager) onNodeProbeUpdated() {
	m.invalidateLocalStatus()
	if m.mode() == "worker" {
		m.pushPublicStatus()
	}
}

// OnLicenseChange refreshes cached local cluster telemetry after a live
// license install or removal without requiring a process restart.
func (m *Manager) OnLicenseChange() {
	m.invalidateLocalStatus()
	if m.nodeProbe != nil {
		if !m.distributedClusterEnabled() {
			m.nodeProbe.Reset()
		} else if m.Active() {
			m.warmupNodeProbe(m.context())
		}
	}
	if m.mode() == "worker" {
		m.pushPublicStatus()
	}
}

// ---- local status ----

// ---- peer HTTP client ----

// ---- background loops ----

const (
	discoveredRefreshInterval = 20 * time.Second
	// discoveredMaxAge is how long an unpaired node stays listed after its
	// last successful observation or probe.
	discoveredMaxAge = 3 * time.Minute
)

// ---- membership operations ----

// LimitError reports a refused pairing because of the node cap.
type LimitError struct {
	Limit   int
	Current int
}

func (e *LimitError) Error() string {
	return fmt.Sprintf("cluster is limited to %d nodes by the license (currently %d)", e.Limit, e.Current)
}
