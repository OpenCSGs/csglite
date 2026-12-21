package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

const thirdPartyProviderSourcePrefix = "provider:"
const providerModelHeader = "X-Model"

const (
	bigModelProviderType        = "bigmodel"
	bigModelOfficialBaseURL     = "https://open.bigmodel.cn/api/paas/v4"
	bigModelLegacyCodingBaseURL = "https://open.bigmodel.cn/api/coding/paas/v4"
)

func providerSource(id string) string {
	return thirdPartyProviderSourcePrefix + strings.TrimSpace(id)
}

func providerIDFromSource(source string) string {
	source = strings.TrimSpace(source)
	if !strings.HasPrefix(source, thirdPartyProviderSourcePrefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(source, thirdPartyProviderSourcePrefix))
}

func getThirdPartyProvider(id string) (config.ThirdPartyProvider, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return config.ThirdPartyProvider{}, false
	}
	for _, provider := range config.GetProviders() {
		if provider.ID == id {
			return provider, true
		}
	}
	return config.ThirdPartyProvider{}, false
}

func getThirdPartyProviderByAlias(alias string) (config.ThirdPartyProvider, bool) {
	alias = normalizeModelProvider(alias)
	if alias == "" {
		return config.ThirdPartyProvider{}, false
	}
	for _, provider := range config.GetProviders() {
		if normalizeModelProvider(provider.ID) == alias || normalizeModelProvider(provider.Name) == alias {
			return provider, true
		}
	}
	return config.ThirdPartyProvider{}, false
}

func (s *Server) listSelectedThirdPartyProviderModels(ctx context.Context) []api.ModelInfo {
	providers := config.GetProviders()
	if len(providers) == 0 {
		return nil
	}

	out := make([]api.ModelInfo, 0)
	for _, provider := range providers {
		if !provider.Enabled {
			continue
		}
		selections := config.GetProviderModelSelections(provider.ID)
		if len(selections) == 0 {
			continue
		}
		for _, selection := range selections {
			if providerModelOriginalID(selection) == "" {
				continue
			}
			out = append(out, providerModelInfoFromSelection(provider, selection))
		}
	}
	return out
}

func providerModelInfoFromSelection(provider config.ThirdPartyProvider, selection config.ProviderModelSelection) api.ModelInfo {
	originalModel := providerModelOriginalID(selection)
	labelName := originalModel
	if catalogDisplayName := strings.TrimSpace(selection.CatalogDisplayName); catalogDisplayName != "" {
		labelName = catalogDisplayName
	}
	if displayName := strings.TrimSpace(selection.DisplayName); displayName != "" {
		labelName = displayName
	}
	label := fmt.Sprintf("%s [%s]", labelName, provider.Name)
	modelProvider := strings.TrimSpace(provider.Name)
	if modelProvider == "" {
		modelProvider = normalizeModelProvider(provider.ID)
	}
	pipelineTag := strings.TrimSpace(selection.PipelineTag)
	inputModalities := append([]string{}, selection.InputModalities...)
	outputModalities := append([]string{}, selection.OutputModalities...)
	if pipelineTag == "" || len(inputModalities) == 0 || len(outputModalities) == 0 {
		inferredTag, inferredInputs, inferredOutputs := inferThirdPartyModelMetadata(provider, thirdPartyProviderModel{ID: originalModel})
		if pipelineTag == "" {
			pipelineTag = inferredTag
		}
		if len(inputModalities) == 0 {
			inputModalities = inferredInputs
		}
		if len(outputModalities) == 0 {
			outputModalities = inferredOutputs
		}
	}
	typedDecisions, decisionOnly := thirdPartyDecisionFlags(pipelineTag, outputModalities)
	model := api.ModelInfo{
		Name:             originalModel,
		Model:            originalModel,
		Label:            label,
		DisplayName:      label,
		Format:           "api",
		Source:           providerSource(provider.ID),
		Provider:         modelProvider,
		Category:         thirdPartyModelCategory(pipelineTag),
		PipelineTag:      pipelineTag,
		InputModalities:  inputModalities,
		OutputModalities: outputModalities,
		TypedDecisions:   typedDecisions,
		DecisionOnly:     decisionOnly,
	}
	return applyProviderModelMetadata(model, selection)
}

func providerModelCatalogDisplayName(provider modelManageProvider, model api.ModelInfo) string {
	modelID := strings.TrimSpace(model.Model)
	for _, value := range []string{model.DisplayName, model.Label, model.Name} {
		value = strings.TrimSpace(value)
		if value == "" || value == modelID {
			continue
		}
		suffix := fmt.Sprintf(" [%s]", provider.Name)
		if strings.HasSuffix(value, suffix) {
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix))
		}
		if value != "" && value != modelID {
			return value
		}
	}
	return ""
}

func providerManagedSource(provider modelManageProvider) string {
	if provider.IsCloud() {
		return "cloud"
	}
	return providerSource(provider.ID)
}

func providerManagedModelProviderID(provider modelManageProvider) string {
	if provider.IsCloud() {
		return provider.Name
	}
	if name := strings.TrimSpace(provider.Name); name != "" {
		return name
	}
	return normalizeModelProvider(provider.ID)
}

func isOpenRouterProvider(provider config.ThirdPartyProvider) bool {
	return strings.EqualFold(strings.TrimSpace(provider.Provider), "openrouter") ||
		providerIDFromBaseURL(provider.BaseURL) == "openrouter"
}

func thirdPartyProviderSupportsModelSearch(provider config.ThirdPartyProvider) bool {
	if providerConfiguredModelID(provider) != "" {
		return false
	}
	return isOpenRouterProvider(provider)
}

func providerModelsHTTPTimeout(provider config.ThirdPartyProvider) time.Duration {
	if isOpenRouterProvider(provider) {
		return 15 * time.Second
	}
	return 5 * time.Second
}

func providerModelsEndpointURL(provider config.ThirdPartyProvider, query string) (string, error) {
	baseURL := normalizeThirdPartyProviderBaseURL(provider)
	if baseURL == "" {
		return "", nil
	}
	endpoint := baseURL + "/models"
	if !isOpenRouterProvider(provider) {
		return endpoint, nil
	}
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	params := parsed.Query()
	if params.Get("output_modalities") == "" {
		// OpenRouter's /models endpoint defaults to text-output models only,
		// hiding decision/image/audio/embedding models unless all are requested.
		params.Set("output_modalities", "all")
	}
	if trimmed := strings.TrimSpace(query); trimmed != "" {
		params.Set("q", trimmed)
	}
	parsed.RawQuery = params.Encode()
	return parsed.String(), nil
}

func listOpenAICompatibleProviderModels(ctx context.Context, provider config.ThirdPartyProvider) ([]api.ModelInfo, error) {
	models, _, err := listOpenAICompatibleProviderModelsWithQuery(ctx, provider, "")
	return models, err
}

func listOpenAICompatibleProviderModelsWithQuery(ctx context.Context, provider config.ThirdPartyProvider, query string) ([]api.ModelInfo, bool, error) {
	baseURL := normalizeThirdPartyProviderBaseURL(provider)
	if baseURL == "" {
		return nil, false, nil
	}
	if modelID := providerConfiguredModelID(provider); modelID != "" {
		return []api.ModelInfo{thirdPartyProviderModelInfo(provider, thirdPartyProviderModel{ID: modelID})}, false, nil
	}
	remoteSearch := thirdPartyProviderSupportsModelSearch(provider)
	endpoint, err := providerModelsEndpointURL(provider, query)
	if err != nil {
		return nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	if apiKey := strings.TrimSpace(provider.APIKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	inference.ApplyOpenAIForwardHeaders(req, providerForwardHeaders(provider))

	client := &http.Client{Timeout: providerModelsHTTPTimeout(provider)}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, false, fmt.Errorf("listing provider models failed %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var result struct {
		Data []thirdPartyProviderModel `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, false, err
	}

	models := make([]api.ModelInfo, 0, len(result.Data))
	for _, item := range result.Data {
		modelID := strings.TrimSpace(item.ID)
		if modelID == "" {
			modelID = strings.TrimSpace(item.Name)
		}
		if modelID == "" {
			continue
		}
		item.ID = modelID
		models = append(models, thirdPartyProviderModelInfo(provider, item))
	}
	return models, remoteSearch, nil
}

func thirdPartySourceSupportsDecisions(source string) bool {
	providerID := providerIDFromSource(source)
	if providerID == "" {
		return false
	}
	provider, ok := getThirdPartyProvider(providerID)
	return ok && isOpenRouterProvider(provider)
}

func thirdPartyDecisionFlags(pipelineTag string, outputs []string) (typed bool, only bool) {
	if pipelineTag == "typed-decisions" || pipelineTag == "decision" || containsModality(outputs, "decisions") {
		return true, !containsModality(outputs, "text")
	}
	return false, false
}

func thirdPartyModelCategory(pipelineTag string) string {
	if pipelineTag == "typed-decisions" || pipelineTag == "decision" {
		return "decision"
	}
	return categoryForPipelineTag(pipelineTag)
}

func callOpenRouterDecisions(ctx context.Context, provider config.ThirdPartyProvider, modelID string, systemOneBody []byte) ([]byte, error) {
	baseURL := normalizeThirdPartyProviderBaseURL(provider)
	if baseURL == "" {
		return nil, inference.NewHTTPStatusError(http.StatusBadRequest, "third-party provider is missing base URL")
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(systemOneBody, &payload); err != nil {
		return nil, fmt.Errorf("decoding decision payload: %w", err)
	}
	if payload == nil {
		payload = map[string]json.RawMessage{}
	}
	modelRaw, err := json.Marshal(strings.TrimSpace(modelID))
	if err != nil {
		return nil, err
	}
	payload["model"] = modelRaw
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/decisions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if apiKey := strings.TrimSpace(provider.APIKey); apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	inference.ApplyOpenAIForwardHeaders(req, providerForwardHeaders(provider))

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		message := strings.TrimSpace(string(respBody))
		var errPayload struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(respBody, &errPayload) == nil && strings.TrimSpace(errPayload.Error.Message) != "" {
			message = strings.TrimSpace(errPayload.Error.Message)
		}
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return nil, inference.NewHTTPStatusError(resp.StatusCode, message)
	}
	return respBody, nil
}

func thirdPartyProviderModelInfo(provider config.ThirdPartyProvider, item thirdPartyProviderModel) api.ModelInfo {
	modelID := strings.TrimSpace(item.ID)
	labelName := modelID
	if displayName := strings.TrimSpace(item.DisplayName); displayName != "" {
		labelName = displayName
	}
	label := fmt.Sprintf("%s [%s]", labelName, provider.Name)
	modelProvider := strings.TrimSpace(provider.Name)
	if modelProvider == "" {
		modelProvider = normalizeModelProvider(provider.ID)
	}
	pipelineTag, inputModalities, outputModalities := inferThirdPartyModelMetadata(provider, item)
	typedDecisions, decisionOnly := thirdPartyDecisionFlags(pipelineTag, outputModalities)
	return api.ModelInfo{
		Name:             modelID,
		Model:            modelID,
		Label:            label,
		DisplayName:      label,
		Format:           "api",
		Source:           providerSource(provider.ID),
		Provider:         modelProvider,
		Category:         thirdPartyModelCategory(pipelineTag),
		PipelineTag:      pipelineTag,
		InputModalities:  inputModalities,
		OutputModalities: outputModalities,
		TypedDecisions:   typedDecisions,
		DecisionOnly:     decisionOnly,
	}
}

func normalizeThirdPartyProviderBaseURL(provider config.ThirdPartyProvider) string {
	baseURL := strings.TrimRight(strings.TrimSpace(provider.BaseURL), "/")
	providerType := strings.TrimSpace(strings.ToLower(provider.Provider))
	if providerType == bigModelProviderType && strings.EqualFold(baseURL, bigModelLegacyCodingBaseURL) {
		return bigModelOfficialBaseURL
	}
	return baseURL
}

func validateThirdPartyProvider(ctx context.Context, provider config.ThirdPartyProvider) (int, error) {
	if strings.TrimSpace(provider.BaseURL) == "" {
		return 0, fmt.Errorf("base_url is required")
	}
	models, err := listOpenAICompatibleProviderModels(ctx, provider)
	if err != nil {
		return 0, fmt.Errorf("failed to fetch model list: %w", err)
	}
	if len(models) == 0 {
		return 0, fmt.Errorf("no models returned from provider")
	}
	return len(models), nil
}

func probeThirdPartyProvider(ctx context.Context, provider config.ThirdPartyProvider) error {
	modelID := providerConfiguredModelID(provider)
	if modelID == "" {
		return nil
	}
	engine := inference.NewOpenAICompatibleEngineWithHeaders(
		normalizeThirdPartyProviderBaseURL(provider),
		modelID,
		strings.TrimSpace(provider.APIKey),
		providerForwardHeaders(provider),
	)
	options := inference.DefaultOptions()
	options.MaxTokens = 1
	_, err := engine.Chat(ctx, []inference.Message{{Role: "user", Content: "hi"}}, options, nil)
	if err != nil {
		return fmt.Errorf("chat completion: %w", err)
	}
	return nil
}

func newThirdPartyProviderEngine(source, modelID string) (inference.Engine, error) {
	providerID := providerIDFromSource(source)
	provider, ok := getThirdPartyProvider(providerID)
	if !ok {
		return nil, inference.NewHTTPStatusError(http.StatusNotFound, "third-party provider not found")
	}
	if !provider.Enabled {
		return nil, inference.NewHTTPStatusError(http.StatusForbidden, "third-party provider is disabled")
	}
	baseURL := normalizeThirdPartyProviderBaseURL(provider)
	apiKey := strings.TrimSpace(provider.APIKey)
	if baseURL == "" {
		return nil, inference.NewHTTPStatusError(http.StatusBadRequest, "third-party provider is missing base URL")
	}
	return inference.NewOpenAICompatibleEngineWithHeaders(
		baseURL,
		providerOriginalModelID(provider.ID, modelID),
		apiKey,
		providerForwardHeaders(provider),
	), nil
}

func providerForwardHeaders(provider config.ThirdPartyProvider) []inference.ForwardHeader {
	headers := make([]inference.ForwardHeader, 0, len(provider.Headers))
	for _, header := range provider.Headers {
		if strings.EqualFold(strings.TrimSpace(header.Name), providerModelHeader) {
			continue
		}
		headers = append(headers, inference.ForwardHeader{Name: header.Name, Value: header.Value})
	}
	return headers
}

func providerConfiguredModelID(provider config.ThirdPartyProvider) string {
	for _, header := range provider.Headers {
		if strings.EqualFold(strings.TrimSpace(header.Name), providerModelHeader) {
			return strings.TrimSpace(header.Value)
		}
	}
	return ""
}

func providerOriginalModelID(providerID, modelID string) string {
	modelID = strings.TrimSpace(modelID)
	for _, selection := range config.GetProviderModelSelections(providerID) {
		if strings.TrimSpace(selection.Model) == modelID {
			if original := providerModelOriginalID(selection); original != "" {
				return original
			}
		}
	}
	return modelID
}
