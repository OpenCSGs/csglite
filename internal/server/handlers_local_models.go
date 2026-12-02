package server

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/opencsgs/csglite/internal/decision"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/localinference"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/internal/modelregistry"
	"github.com/opencsgs/csglite/pkg/api"
)

const (
	defaultLocalModelSearchLimit = 20
	maxLocalModelSearchLimit     = 100
)

// GET /api/models/search -- search local downloaded models
func (s *Server) handleLocalModelSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")

	query := strings.TrimSpace(r.URL.Query().Get("q"))
	formatFilter := strings.TrimSpace(r.URL.Query().Get("format"))
	pipelineTagFilter := strings.TrimSpace(r.URL.Query().Get("pipeline_tag"))

	limit, err := parseLocalModelSearchLimit(r.URL.Query().Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := parseLocalModelSearchOffset(r.URL.Query().Get("offset"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	models, err := s.listLocalModelInfos()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	filtered := make([]api.ModelInfo, 0, len(models))
	for _, item := range models {
		if !matchesLocalModelSearch(item, query, formatFilter, pipelineTagFilter) {
			continue
		}
		filtered = append(filtered, item)
	}

	total := len(filtered)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}

	writeJSON(w, http.StatusOK, api.LocalModelSearchResponse{
		Query:       query,
		Format:      formatFilter,
		PipelineTag: pipelineTagFilter,
		Limit:       limit,
		Offset:      offset,
		Total:       total,
		HasMore:     end < total,
		Models:      filtered[offset:end],
	})
}

func (s *Server) listLocalModelInfos() ([]api.ModelInfo, error) {
	localModels, err := s.manager.List()
	if err != nil {
		return nil, err
	}

	sort.SliceStable(localModels, func(i, j int) bool {
		left := strings.TrimSpace(localModels[i].FullName())
		right := strings.TrimSpace(localModels[j].FullName())
		if localModels[i].DownloadedAt.Equal(localModels[j].DownloadedAt) {
			return left < right
		}
		return localModels[i].DownloadedAt.After(localModels[j].DownloadedAt)
	})

	// List each model under the same public ID that ResolveLocalModel accepts.
	// Two models sharing a short name otherwise both list under that name, and
	// deleting or running either row acts on whichever model owns the name.
	publicIDs := model.PublicModelIDs(localModels)
	infos := make([]api.ModelInfo, 0, len(localModels))
	for _, item := range localModels {
		if item == nil {
			continue
		}
		infos = append(infos, s.localModelInfoWithID(item, publicIDs[item.FullName()]))
	}
	return infos, nil
}

func (s *Server) localModelInfo(item *model.LocalModel) api.ModelInfo {
	return s.localModelInfoWithID(item, s.localInferenceModelID(item.FullName()))
}

func (s *Server) localModelInfoWithID(item *model.LocalModel, inferenceID string) api.ModelInfo {
	storageID := strings.TrimSpace(item.FullName())
	if strings.TrimSpace(inferenceID) == "" {
		inferenceID = model.InferenceModelID(item)
	}
	pipelineTag := strings.TrimSpace(item.PipelineTag)
	hasMMProj := false
	typedDecisions := false
	decisionOnly := false
	var contextWindow int64
	var maxModelLen int64
	var localInference *api.LocalInferenceSupport

	if dir, err := s.manager.ModelPath(storageID); err == nil {
		metadata := s.localModelMetadata(storageID, dir, pipelineTag, item.Format)
		pipelineTag = metadata.PipelineTag
		hasMMProj = metadata.HasMMProj
		// The tag is cached; whether the System 1 block can be found is checked
		// live, so a tagged model without one (another runtime's checkpoint,
		// or a GGUF whose base repo is not downloaded yet) is not offered.
		if metadata.DecisionType != "" {
			typedDecisions = true
			decisionOnly = inference.DecisionOnlyType(metadata.DecisionType)
		} else if metadata.TypedDecisions {
			_, err := decision.FindProfile(dir, s.locateLocalRepo)
			typedDecisions = err == nil
		}
		contextWindow = s.localModelContextWindowFromMax(storageID, metadata.ModelMaxContext)
		maxModelLen = metadata.MaxModelLen
		// Derived live, not cached: it depends on runtime tables (supported
		// architectures, platform) that change without the model files changing.
		support := localinference.FromLocalModel(item, dir)
		localInference = &support
	}
	if pipelineTag == "" {
		pipelineTag = "text-generation"
	}
	artifactSource := ""
	if item.Origin == model.LocalModelOriginMarketplace {
		if source, err := modelregistry.NormalizeSource(item.ArtifactSource); err == nil {
			artifactSource = string(source)
		}
	}

	return api.ModelInfo{
		Name:              inferenceID,
		Model:             inferenceID,
		ID:                storageID,
		Size:              item.Size,
		Format:            string(item.Format),
		ModifiedAt:        item.DownloadedAt,
		Label:             inferenceID,
		DisplayName:       inferenceID,
		Source:            "local",
		Origin:            string(item.Origin),
		Provider:          "local",
		ArtifactSource:    artifactSource,
		Repository:        strings.TrimSpace(item.Repository),
		RequestedRevision: strings.TrimSpace(item.RequestedRevision),
		ResolvedRevision:  strings.TrimSpace(item.ResolvedRevision),
		Category:          categoryForPipelineTag(pipelineTag),
		PipelineTag:       pipelineTag,
		HasMMProj:         hasMMProj,
		TypedDecisions:    typedDecisions,
		DecisionOnly:      decisionOnly,
		ContextWindow:     contextWindow,
		MaxModelLen:       maxModelLen,
		Description:       strings.TrimSpace(item.Description),
		License:           strings.TrimSpace(item.License),
		LocalInference:    localInference,
	}
}

func (s *Server) modelUsesEmbeddingEngine(modelID string) bool {
	lm, err := s.manager.ResolveLocalModel(modelID)
	if err != nil || lm == nil {
		return false
	}
	pipelineTag := s.resolvedLocalPipelineTag(lm.FullName(), strings.TrimSpace(lm.PipelineTag))
	return isEmbeddingPipelineTag(pipelineTag)
}

func (s *Server) modelUsesImageGenerationEngine(modelID string) bool {
	lm, err := s.manager.ResolveLocalModel(modelID)
	if err != nil || lm == nil {
		return false
	}
	pipelineTag := s.resolvedLocalPipelineTag(lm.FullName(), strings.TrimSpace(lm.PipelineTag))
	return isImageGenerationPipelineTag(pipelineTag)
}

// imageGenerationTextRuntimeError refuses a local image-generation model on the
// chat and text-generation paths. A Diffusers checkpoint has no root
// config.json, so the llama.cpp SafeTensors converter would fail with a
// FileNotFoundError instead of an error the caller can act on.
func imageGenerationTextRuntimeError(modelID string) error {
	return inference.NewHTTPStatusError(http.StatusBadRequest, fmt.Sprintf(
		"model %q is an image generation model; use POST /v1/images/generations or POST /v1/images/edits, or 'csghub-lite image %s'",
		modelID, modelID))
}

func (s *Server) modelUsesASREngine(modelID string) bool {
	lm, err := s.manager.ResolveLocalModel(modelID)
	if err != nil || lm == nil {
		return false
	}
	pipelineTag := s.resolvedLocalPipelineTag(lm.FullName(), strings.TrimSpace(lm.PipelineTag))
	return isASRPipelineTag(pipelineTag)
}

// modelUsesTTSEngine reports whether a local model is a text-to-speech model.
// There is no local TTS engine yet, so the only caller uses this to refuse the
// text-generation runtime instead of silently converting the model to GGUF.
// See docs/guides/realtime-audio-api.md.
func (s *Server) modelUsesTTSEngine(modelID string) bool {
	lm, err := s.manager.ResolveLocalModel(modelID)
	if err != nil || lm == nil {
		return false
	}
	pipelineTag := s.resolvedLocalPipelineTag(lm.FullName(), strings.TrimSpace(lm.PipelineTag))
	return isTTSPipelineTag(pipelineTag)
}

func (s *Server) resolvedLocalPipelineTag(modelID, manifestPipelineTag string) string {
	detected := ""
	if dir, err := s.manager.ModelPath(modelID); err == nil {
		detected = strings.TrimSpace(model.DetectPipelineTag(dir))
	}
	if isImageGenerationPipelineTag(detected) ||
		isEmbeddingPipelineTag(detected) ||
		isASRPipelineTag(detected) ||
		isTTSPipelineTag(detected) ||
		strings.EqualFold(detected, "image-text-to-text") {
		return detected
	}
	if manifestPipelineTag != "" {
		return manifestPipelineTag
	}
	return detected
}

func isEmbeddingPipelineTag(pipelineTag string) bool {
	switch strings.ToLower(strings.TrimSpace(pipelineTag)) {
	case "feature-extraction", "sentence-similarity", "text-embedding", "embedding":
		return true
	default:
		return false
	}
}

func isImageGenerationPipelineTag(pipelineTag string) bool {
	switch strings.ToLower(strings.TrimSpace(pipelineTag)) {
	case "text-to-image", "image-to-image":
		return true
	default:
		return false
	}
}

func isASRPipelineTag(pipelineTag string) bool {
	switch strings.ToLower(strings.TrimSpace(pipelineTag)) {
	case "automatic-speech-recognition":
		return true
	default:
		return false
	}
}

func isTTSPipelineTag(pipelineTag string) bool {
	switch strings.ToLower(strings.TrimSpace(pipelineTag)) {
	case "text-to-speech":
		return true
	default:
		return false
	}
}

func (s *Server) localModelContextWindowWithFallback(modelID string, fallback int64) int64 {
	s.mu.RLock()
	if me, ok := s.engines[modelID]; ok && me.numCtx > 0 {
		numCtx := me.numCtx
		s.mu.RUnlock()
		return int64(numCtx)
	}
	s.mu.RUnlock()
	return fallback
}

func (s *Server) localModelContextWindow(modelID, modelDir string) int64 {
	resolved := inference.ResolveNumCtxWithModelSetting(modelDir, 0, s.modelNumCtxSetting(modelID), s.cfg.Inference.LlamaUseModelMaxCtx)
	return s.localModelContextWindowWithFallback(modelID, int64(resolved))
}

// localModelContextWindowFromMax resolves the context window from a cached
// model maximum. Model listings run it for every local model on every poll,
// and reading the maximum from GGUF headers each time made the listing take
// seconds per request with a dozen models installed.
func (s *Server) localModelContextWindowFromMax(modelID string, modelMaxContext int64) int64 {
	resolved := inference.ResolveNumCtxFromModelMax(int(modelMaxContext), 0, s.modelNumCtxSetting(modelID), s.cfg.Inference.LlamaUseModelMaxCtx)
	return s.localModelContextWindowWithFallback(modelID, int64(resolved))
}

func matchesLocalModelSearch(item api.ModelInfo, query, formatFilter, pipelineTagFilter string) bool {
	if formatFilter != "" && !strings.EqualFold(strings.TrimSpace(item.Format), strings.TrimSpace(formatFilter)) {
		return false
	}
	if pipelineTagFilter != "" && !strings.EqualFold(strings.TrimSpace(item.PipelineTag), strings.TrimSpace(pipelineTagFilter)) {
		return false
	}

	query = strings.TrimSpace(query)
	if query == "" {
		return true
	}

	query = strings.ToLower(query)
	fields := []string{
		item.Name,
		item.Model,
		item.DisplayName,
		item.Description,
		item.License,
		item.Format,
		item.PipelineTag,
		item.Origin,
	}
	for _, field := range fields {
		if strings.Contains(strings.ToLower(field), query) {
			return true
		}
	}
	return false
}

func parseLocalModelSearchLimit(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return defaultLocalModelSearchLimit, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid limit %q", raw)
	}
	if value <= 0 {
		return 0, fmt.Errorf("limit must be greater than 0")
	}
	if value > maxLocalModelSearchLimit {
		return maxLocalModelSearchLimit, nil
	}
	return value, nil
}

func parseLocalModelSearchOffset(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid offset %q", raw)
	}
	if value < 0 {
		return 0, fmt.Errorf("offset must be greater than or equal to 0")
	}
	return value, nil
}
