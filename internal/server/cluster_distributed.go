package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/internal/modelregistry"
	"github.com/opencsgs/csglite/pkg/api"
)

// distributedContainerEngine wraps a loopback OpenAI-compatible container
// (vLLM or SGLang on 127.0.0.1:<port>) as an isolated inference.Engine under
// deployment/<id>, propagating container health, OpenAI/Anthropic/Embeddings
// proxier interfaces, and graceful close hooks.
type distributedContainerEngine struct {
	inference.Engine
	runtimeErr func() error
	onClose    func() error
	closeOnce  sync.Once
}

var (
	_ inference.ChatCompletionProxier    = (*distributedContainerEngine)(nil)
	_ inference.EmbeddingsProxier        = (*distributedContainerEngine)(nil)
	_ inference.AnthropicMessagesProxier = (*distributedContainerEngine)(nil)
	_ inference.NativeToolStreamer       = (*distributedContainerEngine)(nil)
)

func (e *distributedContainerEngine) RuntimeError() error {
	if e.runtimeErr == nil {
		return nil
	}
	return e.runtimeErr()
}

func (e *distributedContainerEngine) SupportsNativeToolStreaming() bool {
	return true
}

func (e *distributedContainerEngine) SupportsExtendedSamplingParams() bool {
	return inference.SupportsExtendedSamplingParams(e.Engine)
}

func (e *distributedContainerEngine) ChatCompletion(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	proxy, ok := e.Engine.(inference.ChatCompletionProxier)
	if !ok {
		return nil, fmt.Errorf("distributed container engine does not support chat completions")
	}
	return proxy.ChatCompletion(ctx, reqBody)
}

func (e *distributedContainerEngine) Embeddings(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	proxy, ok := e.Engine.(inference.EmbeddingsProxier)
	if !ok {
		return nil, fmt.Errorf("distributed container engine does not support embeddings")
	}
	return proxy.Embeddings(ctx, reqBody)
}

func (e *distributedContainerEngine) AnthropicMessages(ctx context.Context, reqBody map[string]interface{}, headers http.Header) (*http.Response, error) {
	proxy, ok := e.Engine.(inference.AnthropicMessagesProxier)
	if !ok {
		return nil, fmt.Errorf("distributed container engine does not support anthropic messages")
	}
	return proxy.AnthropicMessages(ctx, reqBody, headers)
}

func (e *distributedContainerEngine) Close() error {
	var err error
	e.closeOnce.Do(func() {
		if e.Engine != nil {
			_ = e.Engine.Close()
		}
		if e.onClose != nil {
			err = e.onClose()
		}
	})
	return err
}

func distributedEngineMode(kind string) string {
	if strings.EqualFold(strings.TrimSpace(kind), "embedding") {
		return engineModeEmbed
	}
	return engineModeChat
}

func (h *clusterHost) StorageRoot() string {
	if strings.TrimSpace(h.s.storageRoot) != "" {
		return h.s.storageRoot
	}
	return h.s.cfg.StorageDir()
}

func (h *clusterHost) ModelDir() string {
	return h.s.cfg.ModelDir
}

func (h *clusterHost) TempDir() string {
	return h.s.cfg.TempDir()
}

func (h *clusterHost) RegisterDistributedEngine(
	a cluster.DistributedAssignment,
	baseURL, servedModelName, apiKey string,
	runtimeErr func() error,
	onClose func() error,
) error {
	base := inference.NewLocalOpenAIEngine(baseURL, servedModelName, apiKey)
	eng := &distributedContainerEngine{
		Engine:     base,
		runtimeErr: runtimeErr,
		onClose:    onClose,
	}
	modelID := cluster.DeploymentModelPrefix + a.ID
	key := engineCacheKey(modelID, distributedEngineMode(a.Spec.Kind))
	repoLabel := strings.TrimSpace(a.Spec.Model.Repository)
	if repoLabel == "" {
		repoLabel = strings.TrimSpace(a.Spec.Model.LocalPath)
	}
	if repoLabel == "" {
		repoLabel = strings.TrimSpace(a.Spec.Model.ArchiveURL)
	}
	if repoLabel == "" {
		repoLabel = modelID
	}
	lm := &model.LocalModel{
		Namespace:      "deployment",
		Name:           a.ID,
		Repository:     repoLabel,
		ArtifactSource: a.Spec.Model.ArtifactSource,
		PipelineTag:    distributedPipelineTag(a.Spec.Kind),
	}

	h.s.mu.Lock()
	prev := h.s.engines[key]
	h.s.engines[key] = &managedEngine{
		engine:           eng,
		deploymentModel:  lm,
		deploymentName:   a.Name,
		backend:          a.Spec.Engine,
		effectiveBackend: a.Spec.Engine,
		lastUsed:         time.Now(),
		keepAlive:        api.KeepAliveForever,
	}
	h.s.mu.Unlock()
	log.Printf("DISTRIBUTED ENGINE: registered %s (%s, kind=%s) -> %s", modelID, a.Spec.Engine, a.Spec.Kind, baseURL)
	if prev != nil {
		// Close only the superseded HTTP client outside h.s.mu; never invoke
		// onClose which would recurse into UnregisterDistributedEngine or stop
		// the newly started container.
		if dce, ok := prev.engine.(*distributedContainerEngine); ok && dce.Engine != nil {
			_ = dce.Engine.Close()
		} else {
			_ = prev.engine.Close()
		}
	}
	return nil
}

func (h *clusterHost) UnregisterDistributedEngine(deploymentID, kind string) error {
	modelID := cluster.DeploymentModelPrefix + deploymentID
	key := engineCacheKey(modelID, distributedEngineMode(kind))
	h.s.mu.Lock()
	me := h.s.engines[key]
	if me != nil {
		delete(h.s.engines, key)
	}
	h.s.mu.Unlock()
	if me != nil {
		log.Printf("DISTRIBUTED ENGINE: unregistered %s (kind=%s)", modelID, kind)
		// Close base engine HTTP client without recursing into docker stop if caller already stopped it.
		if dce, ok := me.engine.(*distributedContainerEngine); ok && dce.Engine != nil {
			return dce.Engine.Close()
		}
		return me.engine.Close()
	}
	return nil
}

func (h *clusterHost) DistributedEngineRunning(deploymentID, kind string) bool {
	modelID := cluster.DeploymentModelPrefix + deploymentID
	key := engineCacheKey(modelID, distributedEngineMode(kind))
	h.s.mu.RLock()
	defer h.s.mu.RUnlock()
	return h.s.engines[key] != nil
}

func (h *clusterHost) InspectDistributedDeployment(a cluster.DistributedAssignment) (cluster.ModelStatus, bool) {
	modelID := cluster.DeploymentModelPrefix + a.ID
	key := engineCacheKey(modelID, distributedEngineMode(a.Spec.Kind))
	h.s.mu.RLock()
	me := h.s.engines[key]
	active := 0
	if me != nil {
		active = me.activeRequests
	}
	h.s.mu.RUnlock()
	if me == nil {
		return cluster.ModelStatus{}, false
	}
	return cluster.ModelStatus{
		ID:                  modelID,
		DeploymentID:        a.ID,
		Repo:                a.Spec.Model.Repository,
		Source:              a.Spec.Model.ArtifactSource,
		PipelineTag:         distributedPipelineTag(a.Spec.Kind),
		Category:            a.Spec.Kind,
		Loaded:              true,
		Active:              active,
		NativeToolStreaming: true,
		EngineBackend:       a.Spec.Engine,
	}, true
}

func distributedPipelineTag(kind string) string {
	if strings.EqualFold(strings.TrimSpace(kind), "embedding") {
		return "sentence-similarity"
	}
	return "text-generation"
}

func (h *clusterHost) ResolveLocalModelDir(repo, artifactSource string) (string, bool) {
	src, err := modelregistry.NormalizeSource(artifactSource)
	if err != nil {
		return "", false
	}
	id := strings.Trim(strings.TrimSpace(repo), "/")
	if src != modelregistry.SourceOpenCSG {
		id = string(src) + "/" + id
	}
	if _, err := h.s.manager.Get(id); err != nil {
		return "", false
	}
	dir, err := h.s.manager.ModelPath(id)
	if err != nil {
		return "", false
	}
	return dir, true
}

func (h *clusterHost) PrepareRegistryModel(
	ctx context.Context,
	repo, artifactSource, revision, customBaseURL, authToken string,
	report func(completed, total, speed int64, detail string),
) (string, error) {
	if err := os.MkdirAll(h.s.cfg.ModelDir, 0o700); err != nil {
		return "", err
	}
	src, err := modelregistry.NormalizeSource(artifactSource)
	if err != nil {
		return "", err
	}
	mgr := h.s.manager
	overrideURL := strings.TrimRight(strings.TrimSpace(customBaseURL), "/")
	trimmedTok := strings.TrimSpace(authToken)
	if overrideURL != "" || trimmedTok != "" {
		// Build an in-memory config override without persisting secrets or custom URLs.
		cfgCopy := *h.s.cfg
		if overrideURL != "" {
			switch src {
			case modelregistry.SourceHuggingFace:
				workerURL := strings.TrimRight(strings.TrimSpace(config.ResolveHuggingFaceEndpoint(h.s.cfg.HuggingFaceEndpoint)), "/")
				cfgCopy.HuggingFaceEndpoint = overrideURL
				if trimmedTok == "" && !strings.EqualFold(overrideURL, workerURL) {
					cfgCopy.HuggingFaceToken = ""
				}
			case modelregistry.SourceModelScope:
				workerURL := strings.TrimRight(strings.TrimSpace(h.s.cfg.ModelScopeEndpoint), "/")
				if workerURL == "" {
					workerURL = config.DefaultModelScopeEndpoint
				}
				cfgCopy.ModelScopeEndpoint = overrideURL
				if trimmedTok == "" && !strings.EqualFold(overrideURL, workerURL) {
					cfgCopy.ModelScopeToken = ""
				}
			default:
				workerURL := strings.TrimRight(strings.TrimSpace(h.s.cfg.ServerURL), "/")
				if workerURL == "" {
					workerURL = config.DefaultServerURL
				}
				cfgCopy.ServerURL = overrideURL
				if trimmedTok == "" && !strings.EqualFold(overrideURL, workerURL) {
					cfgCopy.Token = ""
				}
			}
		}
		if trimmedTok != "" {
			switch src {
			case modelregistry.SourceHuggingFace:
				cfgCopy.HuggingFaceToken = trimmedTok
			case modelregistry.SourceModelScope:
				cfgCopy.ModelScopeToken = trimmedTok
			default:
				cfgCopy.Token = trimmedTok
			}
		}
		mgr = model.NewManager(&cfgCopy)
	}

	reserve := uint64(0)
	if h.s.cluster != nil {
		reserve = uint64(h.s.cluster.Store().Settings().DiskReserveGB) * (1 << 30)
	}
	pullCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var diskErr error
	var mu sync.Mutex
	lastCheck := time.Time{}
	lastReport := time.Time{}
	speed := csghub.NewSpeedMeter(5 * time.Second)
	lm, err := mgr.EnsureFrom(pullCtx, repo, string(src), revision, nil, func(p csghub.SnapshotProgress) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(lastCheck) > time.Second {
			lastCheck = time.Now()
			_, avail, e := diskUsage(h.s.cfg.ModelDir)
			remaining := p.BytesTotalAll - p.BytesCompletedAll
			if e == nil && remaining > 0 && (avail <= reserve || uint64(remaining) > avail-reserve) {
				diskErr = errors.New("model download would exceed cluster disk reserve")
				cancel()
			}
		}
		if report != nil && time.Since(lastReport) >= 500*time.Millisecond {
			lastReport = time.Now()
			report(p.BytesCompletedAll, p.BytesTotalAll, int64(speed.Update(p.BytesCompletedAll, lastReport)), p.FileName)
		}
	})
	if diskErr != nil {
		return "", diskErr
	}
	if err != nil {
		return "", err
	}
	return mgr.ModelPath(lm.FullName())
}

// PublishDistributedDeployment publishes a distributed deployment's Head
// (node:<head_uuid> + deployment/<id>) into AI Gateway ProviderPools. If a
// pool with the same service_model already exists, the new group is appended
// for automatic multi-group load balancing (upgrading "fixed" to "priority_weight").
func (h *clusterHost) PublishDistributedDeployment(d cluster.DistributedDeployment, req cluster.DistributedPublishRequest) (cluster.DistributedPublishResponse, error) {
	serviceModel := strings.TrimSpace(req.ServiceModel)
	if serviceModel == "" {
		serviceModel = strings.TrimSpace(d.Name)
	}
	if serviceModel == "" {
		return cluster.DistributedPublishResponse{}, errors.New("service_model is required")
	}
	headUUID := d.HeadNodeUUID()
	if headUUID == "" {
		return cluster.DistributedPublishResponse{}, errors.New("deployment has no head node")
	}
	memberSource := cluster.SourceNodePrefix + headUUID
	memberModel := d.ModelID()
	weight := req.Weight
	if weight <= 0 {
		weight = 100
	}
	priority := req.Priority
	if priority <= 0 {
		priority = 1
	}

	pools := config.GetProviderPools()
	for i := range pools {
		if !strings.EqualFold(strings.TrimSpace(pools[i].Model), serviceModel) {
			continue
		}
		// Existing service pool found: validate category compatibility & merge.
		if pools[i].Category != "" && d.Spec.Kind != "" && !strings.EqualFold(pools[i].Category, d.Spec.Kind) {
			return cluster.DistributedPublishResponse{}, fmt.Errorf("provider pool %q has category %q, incompatible with deployment kind %q", pools[i].Name, pools[i].Category, d.Spec.Kind)
		}
		for _, m := range pools[i].Members {
			if strings.TrimSpace(m.Source) == memberSource && strings.TrimSpace(m.Model) == memberModel {
				return cluster.DistributedPublishResponse{
					PoolID:       pools[i].ID,
					PoolName:     pools[i].Name,
					ServiceModel: pools[i].Model,
					Policy:       pools[i].Policy,
					MemberCount:  len(pools[i].Members),
					Merged:       true,
					AlreadyAdded: true,
				}, nil
			}
		}
		candidate := pools[i]
		if candidate.Policy == config.ProviderPoolPolicyFixed {
			candidate.Policy = config.DefaultProviderPoolPolicy
		}
		candidate.Members = append(append([]config.ProviderPoolMember(nil), candidate.Members...), config.ProviderPoolMember{
			ID:       config.GenerateProviderID(),
			Source:   memberSource,
			Model:    memberModel,
			Priority: priority,
			Weight:   weight,
		})
		if err := h.s.validateProviderPool(nil, candidate, pools, candidate.ID); err != nil {
			return cluster.DistributedPublishResponse{}, err
		}
		pools[i] = candidate
		if err := config.SaveProviderPools(pools); err != nil {
			return cluster.DistributedPublishResponse{}, fmt.Errorf("save provider pool: %w", err)
		}
		log.Printf("DISTRIBUTED PUBLISH: merged %s (%s) into pool=%q service_model=%q policy=%s members=%d",
			memberModel, memberSource, candidate.Name, candidate.Model, candidate.Policy, len(candidate.Members))
		return cluster.DistributedPublishResponse{
			PoolID:       candidate.ID,
			PoolName:     candidate.Name,
			ServiceModel: candidate.Model,
			Policy:       candidate.Policy,
			MemberCount:  len(candidate.Members),
			Merged:       true,
		}, nil
	}

	poolName := strings.TrimSpace(req.PoolName)
	if poolName == "" {
		poolName = serviceModel
	}
	pool := config.ProviderPool{
		ID:       config.GenerateProviderID(),
		Name:     poolName,
		Model:    serviceModel,
		Enabled:  true,
		Policy:   config.DefaultProviderPoolPolicy,
		Category: d.Spec.Kind,
		Members: []config.ProviderPoolMember{
			{
				ID:       config.GenerateProviderID(),
				Source:   memberSource,
				Model:    memberModel,
				Priority: priority,
				Weight:   weight,
			},
		},
	}
	if err := h.s.validateProviderPool(nil, pool, pools, ""); err != nil {
		return cluster.DistributedPublishResponse{}, err
	}
	pools = append(pools, pool)
	if err := config.SaveProviderPools(pools); err != nil {
		return cluster.DistributedPublishResponse{}, fmt.Errorf("save provider pool: %w", err)
	}
	log.Printf("DISTRIBUTED PUBLISH: created pool=%q service_model=%q member=%s (%s) policy=%s",
		pool.Name, pool.Model, memberModel, memberSource, pool.Policy)
	return cluster.DistributedPublishResponse{
		PoolID:       pool.ID,
		PoolName:     pool.Name,
		ServiceModel: pool.Model,
		Policy:       pool.Policy,
		MemberCount:  len(pool.Members),
		Merged:       false,
	}, nil
}
