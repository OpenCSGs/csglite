package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/httpjson"
	"github.com/opencsgs/csglite/internal/imagegen"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/modelregistry"
	"github.com/opencsgs/csglite/pkg/api"
)

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	httpjson.Write(w, status, v)
}

// apiErrorResponse is the server's name for the shared envelope.
type apiErrorResponse = httpjson.Error

func writeError(w http.ResponseWriter, status int, msg string) {
	httpjson.WriteError(w, status, msg)
}

func writeInferenceError(w http.ResponseWriter, err error) {
	status := inference.HTTPStatusCode(err)
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeError(w, status, inference.HTTPErrorMessage(err))
}

func writeSSE(w http.ResponseWriter, v interface{}) {
	data, _ := json.Marshal(v)
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeNDJSON(w http.ResponseWriter, v interface{}) {
	data, _ := json.Marshal(v)
	fmt.Fprintf(w, "%s\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func requestWantsSSE(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("X-CSGHUB-Stream"), "sse") {
		return true
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

func requestDisablesThinking(r *http.Request) bool {
	value := strings.TrimSpace(strings.ToLower(r.Header.Get("X-CSGHUB-Disable-Thinking")))
	return value == "1" || value == "true"
}

func shouldSelfHealLocalInference(source string, err error) bool {
	if err == nil {
		return false
	}
	source = strings.ToLower(strings.TrimSpace(source))
	if source != "" && source != "local" {
		return false
	}
	lower := strings.ToLower(err.Error())
	markers := []string{
		"connection refused",
		"connection reset",
		"broken pipe",
		"unexpected eof",
		"unexpected end of json input",
		"client connection closed",
	}
	for _, m := range markers {
		if strings.Contains(lower, m) {
			return true
		}
	}
	return false
}

func runWithLocalInferenceSelfHeal[T any](
	s *Server,
	source, modelID, mode string,
	current inference.Engine,
	run func(inference.Engine) (T, error),
	reload func() (inference.Engine, error),
) (T, error) {
	return runWithLocalInferenceSelfHealWhen(s, source, modelID, mode, current, run, func() bool { return true }, reload)
}

func runWithLocalInferenceSelfHealWhen[T any](
	s *Server,
	source, modelID, mode string,
	current inference.Engine,
	run func(inference.Engine) (T, error),
	canRetry func() bool,
	reload func() (inference.Engine, error),
) (T, error) {
	runProtected := func(engine inference.Engine) (T, error) {
		release := s.beginEngineUse(modelID, mode, engine)
		defer release()
		return run(engine)
	}

	result, err := runProtected(current)
	if err == nil {
		s.resetSelfHealBreaker(engineCacheKey(s.resolveLocalModelStorageID(modelID), mode))
		return result, nil
	}
	healable := shouldSelfHealLocalInference(source, err)
	if !healable {
		return result, err
	}

	lastErr := err
	cacheKey := engineCacheKey(s.resolveLocalModelStorageID(modelID), mode)
	if !canRetry() {
		log.Printf("MODEL %s: %s failed after response started; evicting engine without retry: %v", modelID, mode, err)
		s.closeEngineKey(cacheKey)
		return result, err
	}
	if count, throttled := s.recordSelfHealFailure(cacheKey, time.Now()); throttled {
		log.Printf("MODEL %s: %s self-heal breaker open after %d failures in %s; evicting engine without restart: %v", modelID, mode, count, selfHealBreakerWindow, err)
		s.closeEngineKey(cacheKey)
		var zero T
		return zero, fmt.Errorf("local inference backend is repeatedly crashing; automatic restart stopped after %d failures in %s. Avoid loading multiple local models on ROCm or set %s=0 to disable ROCm single-engine mode: %w", count, selfHealBreakerWindow, inference.ROCMSingleEngineEnv, err)
	}
	log.Printf("MODEL %s: %s failed; evicting engine and retrying once: %v", modelID, mode, err)
	s.closeEngineKey(cacheKey)

	if eng, reloadErr := reload(); reloadErr == nil {
		result, err = runProtected(eng)
		if err == nil {
			s.resetSelfHealBreaker(cacheKey)
			return result, nil
		}
		if !shouldSelfHealLocalInference(source, err) {
			return result, err
		}
		lastErr = err
		if !canRetry() {
			log.Printf("MODEL %s: %s retry failed after response started; evicting engine without fallback: %v", modelID, mode, err)
			s.closeEngineKey(cacheKey)
			return result, err
		}
		if count, throttled := s.recordSelfHealFailure(cacheKey, time.Now()); throttled {
			log.Printf("MODEL %s: %s self-heal breaker open after retry failure %d in %s; evicting engine without fallback: %v", modelID, mode, count, selfHealBreakerWindow, err)
			s.closeEngineKey(cacheKey)
			var zero T
			return zero, fmt.Errorf("local inference backend is repeatedly crashing; automatic restart stopped after %d failures in %s. Avoid loading multiple local models on ROCm or set %s=0 to disable ROCm single-engine mode: %w", count, selfHealBreakerWindow, inference.ROCMSingleEngineEnv, err)
		}
		log.Printf("MODEL %s: %s retry failed; fallback close-all + reload: %v", modelID, mode, err)
		s.closeAllInferenceEngines()
		if eng, reloadErr = reload(); reloadErr == nil {
			result, err = runProtected(eng)
			if err == nil {
				s.resetSelfHealBreaker(cacheKey)
			}
			return result, err
		}
	}

	var zero T
	return zero, lastErr
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	capabilities := []string{"rest", "sse", "websocket", "embedded-web-ui"}
	if s.cfg.DesktopMode {
		capabilities = append(capabilities, "desktop-managed-update")
	} else {
		capabilities = append(capabilities, "self-update")
	}
	writeJSON(w, http.StatusOK, api.HealthResponse{
		Status:       "ok",
		Version:      s.version,
		APIProtocol:  DesktopAPIProtocol,
		PID:          os.Getpid(),
		InstanceID:   s.cfg.DesktopInstanceID,
		DesktopMode:  s.cfg.DesktopMode,
		StorageDir:   s.cfg.StorageDir(),
		Capabilities: capabilities,
	})
}

// GET /api/tags -- list available local, OpenCSG, and third-party provider models
func (s *Server) handleTags(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")

	provider := normalizeModelProvider(r.URL.Query().Get("provider"))
	infos, err := s.listAvailableModelsForProvider(r.Context(), provider, requestWantsModelRefresh(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	if provider != "" {
		filtered := make([]api.ModelInfo, 0, len(infos))
		for _, info := range infos {
			if !modelMatchesProvider(info, provider) {
				continue
			}
			filtered = append(filtered, info)
		}
		infos = filtered
	}

	var ok bool
	infos, ok = filterModelsByPipelineCategory(infos, r.URL.Query().Get("category"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid category")
		return
	}

	for i := range infos {
		if infos[i].Provider == "" {
			infos[i].Provider = modelProviderID(infos[i])
		}
		if infos[i].Category == "" {
			infos[i].Category = categoryForPipelineTag(infos[i].PipelineTag)
		}
	}

	writeJSON(w, http.StatusOK, api.TagsResponse{Models: infos})
}

// GET /api/pipeline-tags -- list supported Hugging Face pipeline tags by csghub-lite category
func (s *Server) handlePipelineTags(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, api.PipelineTagsResponse{PipelineTags: supportedPipelineTagGroups})
}

// GET /api/ps -- list running models
func (s *Server) handlePs(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	models := make([]api.RunningModel, 0, len(s.engines)+len(s.loading)+len(s.imageEngines)+len(s.imageLoading)+len(s.asrEngines)+len(s.asrLoading)+len(s.ttsEngines)+len(s.ttsLoading))
	for id, me := range s.engines {
		modelID := engineModelIDFromKey(id)
		if lm := me.deploymentModel; lm != nil && strings.HasPrefix(modelID, cluster.DeploymentModelPrefix) {
			models = append(models, api.RunningModel{
				Name: modelID, Model: modelID, DisplayName: me.deploymentName, Repository: lm.Repository,
				Size: lm.Size, Format: string(lm.Format), Status: "running", ExpiresAt: me.expiresAt(),
			})
			continue
		}
		lm, err := s.manager.Get(modelID)
		if err != nil {
			continue
		}
		models = append(models, api.RunningModel{
			Name:      s.localInferenceModelID(lm.FullName()),
			Model:     s.localInferenceModelID(lm.FullName()),
			Size:      lm.Size,
			Format:    string(lm.Format),
			Status:    "running",
			ExpiresAt: me.expiresAt(),
		})
	}
	for id := range s.loading {
		if _, ok := s.engines[id]; ok {
			continue
		}
		modelID := engineModelIDFromKey(id)
		lm, err := s.manager.Get(modelID)
		if err != nil {
			continue
		}
		rm := api.RunningModel{
			Name:   s.localInferenceModelID(lm.FullName()),
			Model:  s.localInferenceModelID(lm.FullName()),
			Size:   lm.Size,
			Format: string(lm.Format),
			Status: "loading",
		}
		if step, ok := s.loadStepFor(modelID); ok {
			rm.Step = step.step
			rm.StepCurrent = step.current
			rm.StepTotal = step.total
		}
		models = append(models, rm)
	}
	for id, me := range s.imageEngines {
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		expiresAt := time.Time{}
		if me.keepAlive >= 0 {
			expiresAt = me.lastUsed.Add(me.keepAlive)
		}
		models = append(models, api.RunningModel{
			Name:      s.localInferenceModelID(lm.FullName()),
			Model:     s.localInferenceModelID(lm.FullName()),
			Size:      lm.Size,
			Format:    string(lm.Format),
			Status:    "running",
			ExpiresAt: expiresAt,
		})
	}
	for id := range s.imageLoading {
		if _, ok := s.imageEngines[id]; ok {
			continue
		}
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		rm := api.RunningModel{
			Name:   s.localInferenceModelID(lm.FullName()),
			Model:  s.localInferenceModelID(lm.FullName()),
			Size:   lm.Size,
			Format: string(lm.Format),
			Status: "loading",
		}
		if step, ok := s.loadStepFor(id); ok {
			rm.Step = step.step
			rm.StepCurrent = step.current
			rm.StepTotal = step.total
		}
		models = append(models, rm)
	}
	for id, me := range s.asrEngines {
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		expiresAt := time.Time{}
		if me.keepAlive >= 0 {
			expiresAt = me.lastUsed.Add(me.keepAlive)
		}
		models = append(models, api.RunningModel{
			Name:      s.localInferenceModelID(lm.FullName()),
			Model:     s.localInferenceModelID(lm.FullName()),
			Size:      lm.Size,
			Format:    string(lm.Format),
			Status:    "running",
			ExpiresAt: expiresAt,
		})
	}
	for id, me := range s.ttsEngines {
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		expiresAt := time.Time{}
		if me.keepAlive >= 0 {
			expiresAt = me.lastUsed.Add(me.keepAlive)
		}
		models = append(models, api.RunningModel{
			Name:      s.localInferenceModelID(lm.FullName()),
			Model:     s.localInferenceModelID(lm.FullName()),
			Size:      lm.Size,
			Format:    string(lm.Format),
			Status:    "running",
			ExpiresAt: expiresAt,
		})
	}
	for id := range s.ttsLoading {
		if _, ok := s.ttsEngines[id]; ok {
			continue
		}
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		models = append(models, api.RunningModel{
			Name:   s.localInferenceModelID(lm.FullName()),
			Model:  s.localInferenceModelID(lm.FullName()),
			Size:   lm.Size,
			Format: string(lm.Format),
			Status: "loading",
		})
	}
	for id := range s.asrLoading {
		if _, ok := s.asrEngines[id]; ok {
			continue
		}
		lm, err := s.manager.Get(id)
		if err != nil {
			continue
		}
		rm := api.RunningModel{
			Name:   s.localInferenceModelID(lm.FullName()),
			Model:  s.localInferenceModelID(lm.FullName()),
			Size:   lm.Size,
			Format: string(lm.Format),
			Status: "loading",
		}
		if step, ok := s.loadStepFor(id); ok {
			rm.Step = step.step
			rm.StepCurrent = step.current
			rm.StepTotal = step.total
		}
		models = append(models, rm)
	}

	writeJSON(w, http.StatusOK, api.PsResponse{Models: models})
}

// POST /api/stop -- unload a model
func (s *Server) handleStop(w http.ResponseWriter, r *http.Request) {
	var req api.StopRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.HasPrefix(strings.TrimSpace(req.Model), cluster.DeploymentModelPrefix) {
		writeError(w, http.StatusForbidden, "managed deployments must be started and stopped through their controller")
		return
	}

	s.mu.Lock()
	stopped := false
	modelID := s.resolveLocalModelStorageID(req.Model)
	for _, key := range []string{engineCacheKey(modelID, engineModeChat), engineCacheKey(modelID, engineModeEmbed)} {
		if cancel, ok := s.loadCancels[key]; ok {
			cancel()
			stopped = true
		}
		if me, ok := s.engines[key]; ok {
			me.engine.Close()
			delete(s.engines, key)
			stopped = true
		}
	}
	if me, ok := s.imageEngines[modelID]; ok {
		me.engine.Close()
		delete(s.imageEngines, modelID)
		stopped = true
	}
	if me, ok := s.asrEngines[modelID]; ok {
		me.engine.Close()
		delete(s.asrEngines, modelID)
		stopped = true
	}
	if me, ok := s.ttsEngines[modelID]; ok {
		me.engine.Close()
		delete(s.ttsEngines, modelID)
		stopped = true
	}
	s.mu.Unlock()

	if !stopped {
		writeError(w, http.StatusNotFound, fmt.Sprintf("model %q is not running", req.Model))
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

// POST /api/show -- model details
func (s *Server) handleShow(w http.ResponseWriter, r *http.Request) {
	var req api.ShowRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	lm, err := s.manager.ResolveLocalModel(req.Model)
	if err != nil {
		writeError(w, http.StatusNotFound, fmt.Sprintf("model %q not found", req.Model))
		return
	}

	writeJSON(w, http.StatusOK, api.ShowResponse{
		Details: s.localModelInfo(lm),
	})
}

// pullProgressResponse renders a download callback as the SSE payload the
// client polls for progress, including the current transfer speed.
func pullProgressResponse(p csghub.SnapshotProgress, bytesPerSec float64) api.PullResponse {
	return api.PullResponse{
		Status:           fmt.Sprintf("downloading %s", p.FileName),
		Digest:           p.FileName,
		Total:            p.BytesTotal,
		Completed:        p.BytesCompleted,
		TotalBytes:       p.BytesTotalAll,
		CompletedBytes:   p.BytesCompletedAll,
		SpeedBytesPerSec: int64(bytesPerSec),
	}
}

// POST /api/pull -- download a model
func (s *Server) handlePull(w http.ResponseWriter, r *http.Request) {
	var req api.PullRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	var mu sync.Mutex
	safeSSE := func(v interface{}) {
		mu.Lock()
		writeSSE(w, v)
		mu.Unlock()
	}

	safeSSE(api.PullResponse{Status: "pulling " + req.Model})
	log.Printf("MODEL %s: pull started", req.Model)

	lastProgressLog := atomic.Int64{}
	speed := csghub.NewSpeedMeter(3 * time.Second)
	progress := func(p csghub.SnapshotProgress) {
		now := time.Now()
		safeSSE(pullProgressResponse(p, speed.Update(p.BytesCompletedAll, now)))
		if now.Sub(time.Unix(0, lastProgressLog.Load())) >= 5*time.Second || (p.BytesTotal > 0 && p.BytesCompleted >= p.BytesTotal) {
			log.Printf("MODEL %s: pulling file=%s completed=%d total=%d", req.Model, p.FileName, p.BytesCompleted, p.BytesTotal)
			lastProgressLog.Store(now.UnixNano())
		}
	}

	quants := normalizePullQuants(req.Quant, req.Quants)
	source, sourceErr := modelregistry.NormalizeSource(req.ArtifactSource)
	if sourceErr != nil {
		safeSSE(api.PullResponse{Status: "error: " + sourceErr.Error()})
		return
	}
	_, err := s.manager.EnsureFrom(r.Context(), req.Model, string(source), strings.TrimSpace(req.Revision), quants, progress)
	if err != nil {
		log.Printf("pull %s failed: %v", req.Model, err)
		s.reportModelDownloadFailure(&pullJob{
			kind:     "model",
			name:     req.Model,
			source:   string(source),
			revision: strings.TrimSpace(req.Revision),
			quant:    firstPullQuant(quants),
			quants:   quants,
		}, err)
		safeSSE(api.PullResponse{Status: "error: " + err.Error()})
		return
	}

	log.Printf("MODEL %s: pull complete", req.Model)
	safeSSE(api.PullResponse{Status: "success"})
}

// DELETE /api/delete -- remove a model
func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	var req api.DeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var modelID string
	if id := strings.TrimSpace(req.ID); id != "" {
		// A storage ID names exactly one directory; resolving it as a public
		// ID could pick another model that shares the short name.
		modelID = id
	} else {
		modelID = s.resolveLocalModelStorageID(req.Model)
	}
	if modelID == "" {
		writeError(w, http.StatusBadRequest, "model or id is required")
		return
	}

	if strings.HasPrefix(modelID, cluster.DeploymentModelPrefix) {
		writeError(w, http.StatusForbidden, "delete managed deployments through their controller")
		return
	}
	if ref := s.modelDeploymentReference(modelID, ""); ref != "" {
		writeError(w, http.StatusConflict, "model is used by managed deployment "+ref+"; delete it on the Master first")
		return
	}
	if err := s.checkSharedModelIdleForDeployment(modelID); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	// Close engine if running
	s.mu.Lock()
	for _, key := range []string{engineCacheKey(modelID, engineModeChat), engineCacheKey(modelID, engineModeEmbed)} {
		if me, ok := s.engines[key]; ok {
			me.engine.Close()
			delete(s.engines, key)
		}
	}
	s.mu.Unlock()

	if err := s.manager.RemoveWhen(r.Context(), modelID, func() error {
		if ref := s.modelDeploymentReference(modelID, ""); ref != "" {
			return fmt.Errorf("model is used by managed deployment %s", ref)
		}
		return s.checkSharedModelIdle(modelID)
	}); err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// POST /api/load -- eagerly load (and convert if necessary) a model
func (s *Server) handleLoad(w http.ResponseWriter, r *http.Request) {
	var req api.LoadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.HasPrefix(strings.TrimSpace(req.Model), cluster.DeploymentModelPrefix) {
		writeError(w, http.StatusForbidden, "managed deployments must be started and stopped through their controller")
		return
	}

	requestedNumCtx := 0
	requestedNumParallel := 0
	requestedNGPULayers := -1
	requestedCacheTypeK := ""
	requestedCacheTypeV := ""
	requestedDType := ""
	requestedKeepAlive, keepAliveSet, err := api.ParseKeepAlive(req.KeepAlive)
	if err != nil {
		writeError(w, http.StatusBadRequest, "keep_alive "+err.Error())
		return
	}
	if req.NumCtx > 0 {
		requestedNumCtx = req.NumCtx
	}
	if req.NumParallel > 0 {
		requestedNumParallel = req.NumParallel
	}
	if req.NGPULayers != nil {
		requestedNGPULayers = *req.NGPULayers
	}
	if req.CacheTypeK != "" {
		requestedCacheTypeK = req.CacheTypeK
	}
	if req.CacheTypeV != "" {
		requestedCacheTypeV = req.CacheTypeV
	}
	if req.DType != "" {
		requestedDType = req.DType
	}
	embeddingModel := s.modelUsesEmbeddingEngine(req.Model)
	imageGenerationModel := s.modelUsesImageGenerationEngine(req.Model)
	asrModel := s.modelUsesASREngine(req.Model)
	ttsModel := s.modelUsesTTSEngine(req.Model)
	speculative, err := s.resolveSpeculativeConfig(req.Model, req.Speculative)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if speculative.Enabled() && (embeddingModel || imageGenerationModel || asrModel || ttsModel) {
		writeError(w, http.StatusBadRequest, "speculative decoding is only supported for local text-generation models")
		return
	}

	stream := req.Stream != nil && *req.Stream

	if !stream {
		log.Printf("MODEL %s: load requested stream=false num_ctx=%d num_parallel=%d n_gpu_layers=%d cache_type_k=%q cache_type_v=%q dtype=%q keep_alive=%q", req.Model, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, req.KeepAlive)
		var err error
		if imageGenerationModel {
			_, err = s.getOrLoadImageEngine(context.Background(), req.Model)
		} else if asrModel {
			_, err = s.getOrLoadASREngine(context.Background(), req.Model)
		} else if ttsModel {
			_, err = s.getOrLoadTTSEngine(context.Background(), req.Model)
		} else if embeddingModel {
			_, err = s.getOrLoadEmbeddingEngineWithOpts(r.Context(), req.Model, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedDType)
		} else {
			_, err = s.getOrLoadEngineFullSpeculative(req.Model, nil, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, speculative)
		}
		if err != nil {
			log.Printf("MODEL %s: load failed: %v", req.Model, err)
			if status, ok := imagegen.RuntimeStatusFromError(err); ok {
				writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
					"error":     err.Error(),
					"errorCode": http.StatusServiceUnavailable,
					"runtime":   status,
				})
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if imageGenerationModel {
			s.touchImageEngine(req.Model)
		} else if asrModel {
			s.touchASREngine(req.Model)
		} else if ttsModel {
			s.touchTTSEngine(req.Model)
		} else if embeddingModel {
			s.touchEngineKey(engineCacheKey(req.Model, engineModeEmbed))
		} else {
			s.touchEngine(req.Model)
		}
		if keepAliveSet {
			if imageGenerationModel {
				s.setImageEngineKeepAlive(req.Model, requestedKeepAlive)
			} else if asrModel {
				s.setASREngineKeepAlive(req.Model, requestedKeepAlive)
			} else if ttsModel {
				s.setTTSEngineKeepAlive(req.Model, requestedKeepAlive)
			} else {
				s.setEngineKeepAlive(req.Model, requestedKeepAlive)
			}
		}
		log.Printf("MODEL %s: load ready", req.Model)
		writeJSON(w, http.StatusOK, api.LoadResponse{Status: "ready"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	var mu sync.Mutex
	safeSSE := func(v interface{}) {
		mu.Lock()
		writeSSE(w, v)
		mu.Unlock()
	}

	safeSSE(api.LoadResponse{Status: "loading " + req.Model})
	log.Printf("MODEL %s: load requested stream=true num_ctx=%d num_parallel=%d n_gpu_layers=%d cache_type_k=%q cache_type_v=%q dtype=%q keep_alive=%q", req.Model, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, req.KeepAlive)

	stepModelID := s.resolveLocalModelStorageID(req.Model)
	defer s.clearLoadStep(stepModelID)

	lastLoadProgressLog := time.Time{}
	progress := func(step string, current, total int) {
		s.setLoadStep(stepModelID, step, current, total)
		safeSSE(api.LoadResponse{
			Status:  "converting",
			Step:    step,
			Current: current,
			Total:   total,
		})
		if time.Since(lastLoadProgressLog) >= 2*time.Second || current == total {
			log.Printf("MODEL %s: load progress step=%q current=%d total=%d", req.Model, step, current, total)
			lastLoadProgressLog = time.Now()
		}
	}

	if imageGenerationModel {
		imageProgress := func(step string, current, total int) {
			s.setLoadStep(stepModelID, step, current, total)
			safeSSE(api.LoadResponse{
				Status:  "installing image runtime",
				Step:    step,
				Current: current,
				Total:   total,
			})
			if time.Since(lastLoadProgressLog) >= 2*time.Second || current == total {
				log.Printf("MODEL %s: image runtime progress step=%q current=%d total=%d", req.Model, step, current, total)
				lastLoadProgressLog = time.Now()
			}
		}
		_, err = s.getOrLoadImageEngineWithProgress(context.Background(), req.Model, imageProgress, false)
	} else if asrModel {
		asrProgress := func(step string, current, total int) {
			s.setLoadStep(stepModelID, step, current, total)
			safeSSE(api.LoadResponse{
				Status:  "installing asr runtime",
				Step:    step,
				Current: current,
				Total:   total,
			})
			if time.Since(lastLoadProgressLog) >= 2*time.Second || current == total {
				log.Printf("MODEL %s: ASR runtime progress step=%q current=%d total=%d", req.Model, step, current, total)
				lastLoadProgressLog = time.Now()
			}
		}
		runtimeManager, runtimeErr := imagegen.NewASRRuntimeManager()
		if runtimeErr != nil {
			err = runtimeErr
		} else if err = ensureASRRuntimeReady(context.Background(), runtimeManager, asrProgress, false); err == nil {
			_, err = s.getOrLoadASREngine(context.Background(), req.Model)
		}
	} else if ttsModel {
		ttsProgress := func(step string, current, total int) {
			s.setLoadStep(stepModelID, step, current, total)
			safeSSE(api.LoadResponse{
				Status:  "installing tts runtime",
				Step:    step,
				Current: current,
				Total:   total,
			})
			if time.Since(lastLoadProgressLog) >= 2*time.Second || current == total {
				log.Printf("MODEL %s: TTS runtime progress step=%q current=%d total=%d", req.Model, step, current, total)
				lastLoadProgressLog = time.Now()
			}
		}
		runtimeManager, runtimeErr := imagegen.NewTTSRuntimeManager()
		if runtimeErr != nil {
			err = runtimeErr
		} else if err = ensureTTSRuntimeReady(context.Background(), runtimeManager, ttsProgress, false); err == nil {
			_, err = s.getOrLoadTTSEngine(context.Background(), req.Model)
		}
	} else if embeddingModel {
		_, err = s.getOrLoadEmbeddingEngineWithProgress(context.Background(), req.Model, progress, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedDType)
	} else {
		_, err = s.getOrLoadEngineWithProgressAndSpeculativeOpts(req.Model, progress, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, speculative)
	}
	if err != nil {
		log.Printf("load %s failed: %v", req.Model, err)
		if _, ok := imagegen.RuntimeStatusFromError(err); ok {
			safeSSE(api.LoadResponse{Status: "error: " + err.Error()})
			return
		}
		safeSSE(api.LoadResponse{Status: "error: " + err.Error()})
		return
	}
	if imageGenerationModel {
		s.touchImageEngine(req.Model)
	} else if asrModel {
		s.touchASREngine(req.Model)
	} else if ttsModel {
		s.touchTTSEngine(req.Model)
	} else if embeddingModel {
		s.touchEngineKey(engineCacheKey(req.Model, engineModeEmbed))
	} else {
		s.touchEngine(req.Model)
	}
	if keepAliveSet {
		if imageGenerationModel {
			s.setImageEngineKeepAlive(req.Model, requestedKeepAlive)
		} else if asrModel {
			s.setASREngineKeepAlive(req.Model, requestedKeepAlive)
		} else if ttsModel {
			s.setTTSEngineKeepAlive(req.Model, requestedKeepAlive)
		} else {
			s.setEngineKeepAlive(req.Model, requestedKeepAlive)
		}
	}

	log.Printf("MODEL %s: load ready", req.Model)
	safeSSE(api.LoadResponse{Status: "ready"})
}

// POST /api/generate -- text generation
func (s *Server) handleGenerate(w http.ResponseWriter, r *http.Request) {
	var req api.GenerateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	opts := inference.DefaultOptions()
	requestedNumCtx := 0
	requestedNumParallel := 0
	requestedNGPULayers := -1
	requestedCacheTypeK := ""
	requestedCacheTypeV := ""
	requestedDType := ""
	var speculativeOptions *api.SpeculativeOptions
	if req.Options != nil {
		if req.Options.Temperature != nil {
			opts.Temperature = *req.Options.Temperature
		}
		if req.Options.TopP != nil {
			opts.TopP = *req.Options.TopP
		}
		if req.Options.TopK > 0 {
			opts.TopK = req.Options.TopK
		}
		if req.Options.MaxTokens > 0 {
			opts.MaxTokens = req.Options.MaxTokens
		} else if req.Options.NumPredict > 0 {
			opts.MaxTokens = req.Options.NumPredict
		}
		if req.Options.Seed != nil {
			opts.Seed = *req.Options.Seed
		}
		if len(req.Options.Stop) > 0 {
			opts.Stop = []string(req.Options.Stop)
		}
		if req.Options.NumCtx > 0 {
			opts.NumCtx = req.Options.NumCtx
			requestedNumCtx = req.Options.NumCtx
		}
		if req.Options.NumParallel > 0 {
			requestedNumParallel = req.Options.NumParallel
		}
		if req.Options.NGPULayers != nil {
			requestedNGPULayers = *req.Options.NGPULayers
		}
		if req.Options.CacheTypeK != "" {
			requestedCacheTypeK = req.Options.CacheTypeK
		}
		if req.Options.CacheTypeV != "" {
			requestedCacheTypeV = req.Options.CacheTypeV
		}
		if req.Options.DType != "" {
			requestedDType = req.Options.DType
		}
		speculativeOptions = req.Options.Speculative
	}

	speculative, err := s.resolveSpeculativeConfig(req.Model, speculativeOptions)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	loadGenerateEngine := func() (inference.Engine, error) {
		if speculativeOptions != nil {
			return s.getOrLoadEngineFullSpeculative(req.Model, nil, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, speculative)
		}
		return s.getOrLoadEngineWithOpts(req.Model, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
	}
	eng, err := loadGenerateEngine()
	if err != nil {
		writeError(w, http.StatusBadRequest, inference.HTTPErrorMessage(err))
		return
	}
	defer s.touchEngine(req.Model)

	stream := req.Stream == nil || *req.Stream
	inputTokens := estimateAnthropicTokens(req.Prompt)
	var messages []inference.Message
	if req.System != "" {
		inputTokens += estimateAnthropicTokens(req.System)
		messages = []inference.Message{
			{Role: "system", Content: req.System},
			{Role: "user", Content: req.Prompt},
		}
	}
	if inputTokens == 0 {
		inputTokens = 1
	}

	var reportedIn, reportedOut int64
	opts.OnUsage = func(promptTokens, completionTokens int64) {
		if promptTokens > 0 {
			reportedIn = promptTokens
		}
		if completionTokens > 0 {
			reportedOut = completionTokens
		}
	}

	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		var full strings.Builder
		onToken := func(token string) {
			full.WriteString(token)
			writeSSE(w, api.GenerateResponse{
				Model:     req.Model,
				Response:  token,
				Done:      false,
				CreatedAt: time.Now(),
			})
		}

		var err error
		if len(messages) > 0 {
			_, err = eng.Chat(r.Context(), messages, opts, onToken)
		} else {
			_, err = eng.Generate(r.Context(), req.Prompt, opts, onToken)
		}
		if err != nil {
			writeSSE(w, api.GenerateResponse{
				Model:     req.Model,
				Response:  "Error: " + err.Error(),
				Done:      true,
				CreatedAt: time.Now(),
			})
			return
		}
		promptEvalCount, evalCount := s.recordResolvedUsage(r, req.Model, "", reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(full.String()))
		writeSSE(w, api.GenerateResponse{
			Model:           req.Model,
			Done:            true,
			CreatedAt:       time.Now(),
			PromptEvalCount: promptEvalCount,
			EvalCount:       evalCount,
		})
	} else {
		response, err := runWithLocalInferenceSelfHeal(s, "", req.Model, engineModeChat, eng,
			func(engine inference.Engine) (string, error) {
				if len(messages) > 0 {
					return engine.Chat(r.Context(), messages, opts, nil)
				}
				return engine.Generate(r.Context(), req.Prompt, opts, nil)
			},
			func() (inference.Engine, error) {
				return loadGenerateEngine()
			},
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		promptEvalCount, evalCount := s.recordResolvedUsage(r, req.Model, "", reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(response))
		writeJSON(w, http.StatusOK, api.GenerateResponse{
			Model:           req.Model,
			Response:        response,
			Done:            true,
			CreatedAt:       time.Now(),
			PromptEvalCount: promptEvalCount,
			EvalCount:       evalCount,
		})
	}
}

// POST /api/chat -- chat completions
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var req api.ChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if s.modelUsesEmbeddingEngine(req.Model) {
		s.handleEmbeddingChat(w, r, req)
		return
	}

	opts := inference.DefaultOptions()
	requestedNumCtx := 0
	requestedNumParallel := 0
	requestedNGPULayers := -1
	requestedCacheTypeK := ""
	requestedCacheTypeV := ""
	requestedDType := ""
	var speculativeOptions *api.SpeculativeOptions
	if req.Options != nil {
		if req.Options.Temperature != nil {
			opts.Temperature = *req.Options.Temperature
		}
		if req.Options.TopP != nil {
			opts.TopP = *req.Options.TopP
		}
		if req.Options.TopK > 0 {
			opts.TopK = req.Options.TopK
		}
		if req.Options.MaxTokens > 0 {
			opts.MaxTokens = req.Options.MaxTokens
		} else if req.Options.NumPredict > 0 {
			opts.MaxTokens = req.Options.NumPredict
		}
		if req.Options.Seed != nil {
			opts.Seed = *req.Options.Seed
		}
		if len(req.Options.Stop) > 0 {
			opts.Stop = []string(req.Options.Stop)
		}
		if req.Options.NumCtx > 0 {
			opts.NumCtx = req.Options.NumCtx
			requestedNumCtx = req.Options.NumCtx
		}
		if req.Options.NumParallel > 0 {
			requestedNumParallel = req.Options.NumParallel
		}
		if req.Options.NGPULayers != nil {
			requestedNGPULayers = *req.Options.NGPULayers
		}
		if req.Options.CacheTypeK != "" {
			requestedCacheTypeK = req.Options.CacheTypeK
		}
		if req.Options.CacheTypeV != "" {
			requestedCacheTypeV = req.Options.CacheTypeV
		}
		if req.Options.DType != "" {
			requestedDType = req.Options.DType
		}
		speculativeOptions = req.Options.Speculative
	}
	if requestDisablesThinking(r) {
		opts.DisableThinking = true
	}

	speculative, err := s.resolveSpeculativeConfig(req.Model, speculativeOptions)
	if err != nil {
		writeInferenceError(w, err)
		return
	}
	if speculativeOptions != nil {
		if source := strings.ToLower(strings.TrimSpace(req.Source)); source != "" && source != "local" {
			writeInferenceError(w, fmt.Errorf("speculative decoding is only supported for local models"))
			return
		}
	}
	loadChatEngine := func() (inference.Engine, error) {
		if speculativeOptions != nil {
			return s.getOrLoadEngineFullSpeculative(req.Model, nil, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType, speculative)
		}
		return s.getChatEngine(r.Context(), req.Model, req.Source, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
	}
	eng, err := loadChatEngine()
	if err != nil {
		writeInferenceError(w, err)
		return
	}
	defer s.touchEngine(req.Model)

	var messages []inference.Message
	for _, m := range req.Messages {
		messages = append(messages, inference.Message{Role: m.Role, Content: m.Content, ReasoningContent: m.ReasoningContent})
	}
	currentDateContext := currentDateContextForQuery(latestUserText(req.Messages), time.Now())
	messages = insertSystemMessage(messages, inference.Message{
		Role:    "system",
		Content: currentDateContext,
	})
	inputTokens := countMessageTokens(req.Messages)
	inputTokens += estimateAnthropicTokens(currentDateContext)

	stream := req.Stream == nil || *req.Stream
	if hasToolChatFeatures(req) {
		s.handleChatWithTools(w, r, req, eng, opts, stream)
		return
	}

	var reportedIn, reportedOut int64
	opts.OnUsage = func(promptTokens, completionTokens int64) {
		if promptTokens > 0 {
			reportedIn = promptTokens
		}
		if completionTokens > 0 {
			reportedOut = completionTokens
		}
	}

	if stream {
		if requestWantsSSE(r) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")

			wroteChunk := false
			messages, searchContext := s.augmentChatMessagesWithWebSearch(r.Context(), req, messages, eng, func(v interface{}) {
				wroteChunk = true
				writeSSE(w, v)
			})
			inputTokens += estimateAnthropicTokens(searchContext)
			var full strings.Builder
			onToken := func(token string) {
				wroteChunk = true
				full.WriteString(token)
				writeSSE(w, api.ChatResponse{
					Model: req.Model,
					Message: &api.Message{
						Role:    "assistant",
						Content: token,
					},
					Done:      false,
					CreatedAt: time.Now(),
				})
			}

			fullResp, err := runWithLocalInferenceSelfHealWhen(s, req.Source, req.Model, engineModeChat, eng,
				func(engine inference.Engine) (string, error) {
					return engine.Chat(r.Context(), messages, opts, onToken)
				},
				func() bool {
					return !wroteChunk
				},
				func() (inference.Engine, error) {
					return loadChatEngine()
				},
			)
			if err != nil {
				if !wroteChunk {
					writeInferenceError(w, err)
					return
				}
				writeSSE(w, api.ChatResponse{
					Model: req.Model,
					Message: &api.Message{
						Role:    "assistant",
						Content: "Error: " + err.Error(),
					},
					Done:      true,
					CreatedAt: time.Now(),
				})
				return
			}
			_ = fullResp
			promptEvalCount, evalCount := s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(full.String()))
			writeSSE(w, api.ChatResponse{
				Model:           req.Model,
				Done:            true,
				CreatedAt:       time.Now(),
				PromptEvalCount: promptEvalCount,
				EvalCount:       evalCount,
			})
			return
		}

		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		wroteChunk := false
		messages, searchContext := s.augmentChatMessagesWithWebSearch(r.Context(), req, messages, eng, func(v interface{}) {
			wroteChunk = true
			writeNDJSON(w, v)
		})
		inputTokens += estimateAnthropicTokens(searchContext)
		var full strings.Builder
		onToken := func(token string) {
			wroteChunk = true
			full.WriteString(token)
			writeNDJSON(w, api.ChatResponse{
				Model: req.Model,
				Message: &api.Message{
					Role:    "assistant",
					Content: token,
				},
				Done:      false,
				CreatedAt: time.Now(),
			})
		}

		_, err := runWithLocalInferenceSelfHealWhen(s, req.Source, req.Model, engineModeChat, eng,
			func(engine inference.Engine) (string, error) {
				return engine.Chat(r.Context(), messages, opts, onToken)
			},
			func() bool {
				return !wroteChunk
			},
			func() (inference.Engine, error) {
				return loadChatEngine()
			},
		)
		if err != nil {
			if !wroteChunk {
				writeInferenceError(w, err)
				return
			}
			writeNDJSON(w, api.ChatResponse{
				Model: req.Model,
				Message: &api.Message{
					Role:    "assistant",
					Content: "Error: " + err.Error(),
				},
				Done:      true,
				CreatedAt: time.Now(),
			})
			return
		}
		promptEvalCount, evalCount := s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(full.String()))
		writeNDJSON(w, api.ChatResponse{
			Model: req.Model,
			Message: &api.Message{
				Role:    "assistant",
				Content: "",
			},
			Done:            true,
			CreatedAt:       time.Now(),
			PromptEvalCount: promptEvalCount,
			EvalCount:       evalCount,
		})
	} else {
		messages, searchContext := s.augmentChatMessagesWithWebSearch(r.Context(), req, messages, eng, nil)
		inputTokens += estimateAnthropicTokens(searchContext)
		response, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
			func(engine inference.Engine) (string, error) {
				return engine.Chat(r.Context(), messages, opts, nil)
			},
			func() (inference.Engine, error) {
				return loadChatEngine()
			},
		)
		if err != nil {
			writeInferenceError(w, err)
			return
		}
		promptEvalCount, evalCount := s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(response))
		writeJSON(w, http.StatusOK, api.ChatResponse{
			Model: req.Model,
			Message: &api.Message{
				Role:    "assistant",
				Content: response,
			},
			Done:            true,
			CreatedAt:       time.Now(),
			PromptEvalCount: promptEvalCount,
			EvalCount:       evalCount,
		})
	}
}
