package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/pkg/api"
)

const (
	DefaultBaseURL         = "https://opencsg.com/aigateway"
	DefaultLoginURL        = "https://iam.opencsg.com/login/oauth/authorize?client_id=d623c957e69976c8a7a8&response_type=code&redirect_uri=https://hub.opencsg.com/api/v1/callback/casdoor&scope=read&state=lite"
	DefaultAccessTokenURL  = "https://opencsg.com/settings/access-token"
	defaultCacheTTL        = 5 * time.Minute
	cloudModelListPage     = "1"
	cloudModelListPer      = "40"
	cloudModelListMaxPages = 20
)

type Service struct {
	baseURL                string
	accessToken            string
	tokenProvider          func(ctx context.Context, rejected string) (string, error)
	inferenceTokenProvider func(ctx context.Context, rejected string) (string, error)
	client                 *http.Client
	ttl                    time.Duration

	mu       sync.RWMutex
	cached   []api.ModelInfo
	limits   map[string]ModelTokenLimits
	cachedAt time.Time
}

type ModelTokenLimits struct {
	MaxInputTokens int
	MaxTokens      int
}

// ClientEvent mirrors the OpenCSG /events payload shape.
type ClientEvent struct {
	Module    string `json:"m"`
	ID        string `json:"id"`
	Value     string `json:"v"`
	ClientID  string `json:"c_id,omitempty"`
	ClientIP  string `json:"c_ip,omitempty"`
	Extension string `json:"ext,omitempty"`
}

type modelListResponse struct {
	Object     string        `json:"object"`
	Data       []remoteModel `json:"data"`
	HasMore    bool          `json:"has_more"`
	TotalCount int           `json:"total_count"`
}

type remoteModel struct {
	ID              string                 `json:"id"`
	Object          string                 `json:"object"`
	Created         int64                  `json:"created"`
	OwnedBy         string                 `json:"owned_by"`
	Task            string                 `json:"task"`
	DisplayName     string                 `json:"display_name"`
	OfficialName    string                 `json:"official_name"`
	Public          bool                   `json:"public"`
	MaxInputTokens  int                    `json:"max_input_tokens"`
	MaxTokens       int                    `json:"max_tokens"`
	MaxOutputTokens int                    `json:"max_output_tokens"`
	ContextWindow   int                    `json:"context_window"`
	ContextLength   int                    `json:"context_length"`
	Metadata        map[string]interface{} `json:"metadata"`
}

type cloudTaskSpec struct {
	PipelineTag      string
	InputModalities  []string
	OutputModalities []string
	// TypedDecisions and DecisionOnly mark models that answer the OpenAI
	// Decisions API (/v1/decisions) instead of, or in addition to, chat.
	TypedDecisions bool
	DecisionOnly   bool
}

var supportedCloudTasks = map[string]cloudTaskSpec{
	"text-generation": {
		PipelineTag:      "text-generation",
		InputModalities:  []string{"text"},
		OutputModalities: []string{"text"},
	},
	"image-text-to-text": {
		PipelineTag:      "image-text-to-text",
		InputModalities:  []string{"text", "image"},
		OutputModalities: []string{"text"},
	},
	"text-to-image": {
		PipelineTag:      "text-to-image",
		InputModalities:  []string{"text"},
		OutputModalities: []string{"image"},
	},
	"image-to-image": {
		PipelineTag:      "image-to-image",
		InputModalities:  []string{"text", "image"},
		OutputModalities: []string{"image"},
	},
	"speech-to-text": {
		PipelineTag:      "automatic-speech-recognition",
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"transcription"},
	},
	"automatic-speech-recognition": {
		PipelineTag:      "automatic-speech-recognition",
		InputModalities:  []string{"audio"},
		OutputModalities: []string{"transcription"},
	},
	"feature-extraction": {
		PipelineTag:      "feature-extraction",
		InputModalities:  []string{"text"},
		OutputModalities: []string{"embedding"},
	},
	// typed-decisions is deliberately absent from cloudTaskPriority: a model
	// that also declares a chat task stays a chat model (with the decision
	// flags set), and only a decision-only model falls through to this entry.
	"typed-decisions": {
		PipelineTag:      "text-generation",
		InputModalities:  []string{"text"},
		OutputModalities: []string{"text"},
		TypedDecisions:   true,
		DecisionOnly:     true,
	},
}

var cloudTaskPriority = []string{
	"text-generation",
	"image-text-to-text",
	"text-to-image",
	"image-to-image",
	"speech-to-text",
	"automatic-speech-recognition",
	"feature-extraction",
}

func NewService(baseURL string) *Service {
	return &Service{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  &http.Client{Timeout: 15 * time.Second},
		ttl:     defaultCacheTTL,
	}
}

func (s *Service) SetAccessToken(token string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.accessToken = strings.TrimSpace(token)
	s.cached = nil
	s.limits = nil
	s.cachedAt = time.Time{}
	s.mu.Unlock()
}

func (s *Service) SetTokenProvider(provider func(ctx context.Context, rejected string) (string, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.tokenProvider = provider
	s.cached = nil
	s.limits = nil
	s.cachedAt = time.Time{}
	s.mu.Unlock()
}

// SetInferenceTokenProvider registers an optional provider used for 401 refresh
// retries on cloud inference endpoints (such as /v1/systemone) so manually
// configured API keys are never silently overridden by an OAuth session.
func (s *Service) SetInferenceTokenProvider(provider func(ctx context.Context, rejected string) (string, error)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.inferenceTokenProvider = provider
	s.mu.Unlock()
}

func (s *Service) SetBaseURL(baseURL string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	s.cached = nil
	s.limits = nil
	s.cachedAt = time.Time{}
	s.mu.Unlock()
}

func (s *Service) BaseURL() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.baseURL
}

func (s *Service) ListChatModels(ctx context.Context) ([]api.ModelInfo, error) {
	if s == nil || s.BaseURL() == "" {
		return nil, nil
	}
	if models, ok := s.cachedModels(); ok {
		return models, nil
	}
	return s.refresh(ctx)
}

func (s *Service) RefreshChatModels(ctx context.Context) ([]api.ModelInfo, error) {
	if s == nil || s.BaseURL() == "" {
		return nil, nil
	}
	return s.refresh(ctx)
}

// KnownChatModels returns the last discovered catalog without performing I/O.
// Expired entries still reserve their public IDs until the next discovery.
func (s *Service) KnownChatModels() []api.ModelInfo {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneModels(s.cached)
}

func (s *Service) InvalidateChatModels() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cached = nil
	s.limits = nil
	s.cachedAt = time.Time{}
	s.mu.Unlock()
}

func (s *Service) ChatModelTokenLimits(modelID string) (ModelTokenLimits, bool) {
	if s == nil {
		return ModelTokenLimits{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	limits, ok := s.limits[strings.TrimSpace(modelID)]
	if !ok {
		return ModelTokenLimits{}, false
	}
	return limits, limits.MaxInputTokens > 0 || limits.MaxTokens > 0
}

func (s *Service) ReportClientEvents(ctx context.Context, events []ClientEvent) error {
	if s == nil || s.BaseURL() == "" || len(events) == 0 {
		return nil
	}
	body, err := json.Marshal(events)
	if err != nil {
		return fmt.Errorf("encoding client events: %w", err)
	}

	token := s.resolveAccessToken(ctx, "")
	send := func(bearer string) (*http.Response, error) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, s.BaseURL()+"/events", bytes.NewReader(body))
		if reqErr != nil {
			return nil, fmt.Errorf("creating client events request: %w", reqErr)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		return s.client.Do(req)
	}

	resp, err := send(token)
	if err != nil {
		return fmt.Errorf("reporting client events: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized && token != "" && ctx.Err() == nil {
		if refreshed := s.resolveAccessToken(ctx, token); refreshed != "" && refreshed != token {
			_ = resp.Body.Close()
			resp, err = send(refreshed)
			if err != nil {
				return fmt.Errorf("reporting client events: %w", err)
			}
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("client events returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

func (s *Service) cachedModels() ([]api.ModelInfo, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.cached) == 0 || time.Since(s.cachedAt) > s.ttl {
		return nil, false
	}
	return cloneModels(s.cached), true
}

func (s *Service) refresh(ctx context.Context) ([]api.ModelInfo, error) {
	baseURL := s.BaseURL()
	token := s.resolveAccessToken(ctx, "")
	models, limits, err := fetchCloudModels(ctx, s.client, baseURL, token)
	if err != nil && token != "" && isUnauthorizedStatus(err) {
		if refreshed := s.resolveAccessToken(ctx, token); refreshed != "" && refreshed != token {
			models, limits, err = fetchCloudModels(ctx, s.client, baseURL, refreshed)
		}
	}
	if err != nil && token != "" && isUnauthorizedStatus(err) {
		models, limits, err = fetchCloudModels(ctx, s.client, baseURL, "")
	}
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.cached = cloneModels(models)
	s.limits = limits
	s.cachedAt = time.Now()
	s.mu.Unlock()

	return models, nil
}

type cloudModelListStatusError struct {
	statusCode int
	body       string
}

func (e cloudModelListStatusError) Error() string {
	return fmt.Sprintf("cloud model list returned %d: %s", e.statusCode, e.body)
}

func isUnauthorizedStatus(err error) bool {
	if statusErr, ok := err.(cloudModelListStatusError); ok {
		return statusErr.statusCode == http.StatusUnauthorized || statusErr.statusCode == http.StatusForbidden
	}
	return false
}

func fetchCloudModels(ctx context.Context, client *http.Client, baseURL, token string) ([]api.ModelInfo, map[string]ModelTokenLimits, error) {
	models := make([]api.ModelInfo, 0)
	limits := make(map[string]ModelTokenLimits)
	seen := make(map[string]struct{})

	for page := 1; page <= cloudModelListMaxPages; page++ {
		payload, err := fetchCloudModelPage(ctx, client, baseURL, token, page)
		if err != nil {
			return nil, nil, err
		}
		for _, item := range payload.Data {
			modelID := strings.TrimSpace(item.ID)
			if modelID != "" {
				if _, ok := seen[modelID]; ok {
					continue
				}
				seen[modelID] = struct{}{}
			}
			info, ok := modelInfoFromRemote(item)
			if !ok {
				continue
			}
			models = append(models, info)
			limits[strings.TrimSpace(info.Model)] = modelTokenLimitsFromRemote(item)
		}
		if !payload.HasMore || len(payload.Data) == 0 {
			break
		}
	}

	return models, limits, nil
}

func fetchCloudModelPage(ctx context.Context, client *http.Client, baseURL, token string, page int) (modelListResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/v1/models?page="+strconv.Itoa(page)+"&per="+cloudModelListPer, nil)
	if err != nil {
		return modelListResponse{}, fmt.Errorf("creating cloud model request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return modelListResponse{}, fmt.Errorf("fetching cloud models: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return modelListResponse{}, cloudModelListStatusError{
			statusCode: resp.StatusCode,
			body:       strings.TrimSpace(string(body)),
		}
	}

	var payload modelListResponse
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return modelListResponse{}, fmt.Errorf("decoding cloud model list: %w", err)
	}
	return payload, nil
}

func (s *Service) resolveInferenceRetryToken(ctx context.Context, rejected string) string {
	if s == nil || strings.TrimSpace(rejected) == "" {
		return ""
	}
	s.mu.RLock()
	provider := s.inferenceTokenProvider
	if provider == nil {
		provider = s.tokenProvider
	}
	s.mu.RUnlock()
	if provider == nil {
		return ""
	}
	tok, err := provider(ctx, rejected)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(tok)
}

func (s *Service) resolveAccessToken(ctx context.Context, rejected string) string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	provider := s.tokenProvider
	staticToken := s.accessToken
	s.mu.RUnlock()
	if provider != nil {
		tok, err := provider(ctx, rejected)
		if err == nil {
			return strings.TrimSpace(tok)
		}
		return ""
	}
	if rejected != "" {
		return ""
	}
	return staticToken
}

func modelInfoFromRemote(item remoteModel) (api.ModelInfo, bool) {
	spec, ok := cloudTaskSpecForModel(item)
	if !ok {
		return api.ModelInfo{}, false
	}

	displayName := strings.TrimSpace(item.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(item.OfficialName)
	}
	if displayName == "" {
		displayName = strings.TrimSpace(item.ID)
	}

	var modifiedAt time.Time
	if item.Created > 0 {
		modifiedAt = time.Unix(item.Created, 0).UTC()
	}
	limits := modelTokenLimitsFromRemote(item)

	llmType := extractLLMType(item.Metadata)
	ownedBy := strings.TrimSpace(item.OwnedBy)
	provider := cloudModelProvider(ownedBy)
	pricing := extractPricing(item.Metadata)

	return api.ModelInfo{
		Hot:              isHotCloudModel(item.ID),
		Name:             item.ID,
		Model:            item.ID,
		Format:           "cloud",
		ModifiedAt:       modifiedAt,
		Label:            displayName,
		DisplayName:      displayName,
		Source:           "cloud",
		Provider:         provider,
		PipelineTag:      spec.PipelineTag,
		InputModalities:  cloneStringSlice(spec.InputModalities),
		OutputModalities: cloneStringSlice(spec.OutputModalities),
		HasMMProj:        hasCloudTask(item, "image-text-to-text"),
		TypedDecisions:   spec.TypedDecisions || hasCloudTask(item, "typed-decisions"),
		DecisionOnly:     spec.DecisionOnly,
		ContextWindow:    int64(limits.MaxInputTokens),
		LLMType:          llmType,
		OwnedBy:          ownedBy,
		Pricing:          pricing,
	}, true
}

func cloudModelProvider(string) string {
	return "csghub"
}

// isHotCloudModel marks the gateway's auto router as a featured model so UIs
// can list it first and highlight it.
func isHotCloudModel(modelID string) bool {
	return strings.EqualFold(strings.TrimSpace(modelID), "auto")
}

func cloneStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return append([]string{}, values...)
}

func cloudTaskSpecForModel(item remoteModel) (cloudTaskSpec, bool) {
	tasks := cloudTasks(item)
	if len(tasks) == 0 {
		return supportedCloudTasks["text-generation"], true
	}
	for _, task := range cloudTaskPriority {
		if hasTask(tasks, task) {
			return supportedCloudTasks[task], true
		}
	}
	for _, task := range tasks {
		if spec, ok := supportedCloudTasks[task]; ok {
			return spec, true
		}
	}
	return cloudTaskSpec{}, false
}

func hasCloudTask(item remoteModel, want string) bool {
	return hasTask(cloudTasks(item), want)
}

func hasTask(tasks []string, want string) bool {
	want = strings.TrimSpace(strings.ToLower(want))
	for _, task := range tasks {
		if task == want {
			return true
		}
	}
	return false
}

func cloudTasks(item remoteModel) []string {
	fields := strings.FieldsFunc(item.Task, func(r rune) bool {
		return r == ','
	})
	tasks := make([]string, 0, len(fields))
	for _, field := range fields {
		task := strings.TrimSpace(strings.ToLower(field))
		if task != "" {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

func modelTokenLimitsFromRemote(item remoteModel) ModelTokenLimits {
	input := firstPositive(
		item.MaxInputTokens,
		item.ContextWindow,
		item.ContextLength,
		extractTokenLimit(item.Metadata,
			"max_input_tokens",
			"max_input_token",
			"context_window",
			"context_length",
			"max_context_tokens",
			"max_context_length",
			"input_token_limit",
			"input_tokens_limit",
			"num_ctx",
			"n_ctx",
		),
	)
	output := firstPositive(
		item.MaxOutputTokens,
		item.MaxTokens,
		extractTokenLimit(item.Metadata,
			"max_output_tokens",
			"max_output_token",
			"max_completion_tokens",
			"max_completion_token",
			"output_token_limit",
			"completion_token_limit",
			"max_tokens",
		),
	)
	return ModelTokenLimits{
		MaxInputTokens: input,
		MaxTokens:      output,
	}
}

func extractTokenLimit(metadata map[string]interface{}, keys ...string) int {
	if len(metadata) == 0 {
		return 0
	}
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[normalizeMetadataKey(key)] = struct{}{}
	}
	return extractTokenLimitValue(metadata, wanted)
}

func extractTokenLimitValue(value interface{}, wanted map[string]struct{}) int {
	switch v := value.(type) {
	case map[string]interface{}:
		for key, child := range v {
			if _, ok := wanted[normalizeMetadataKey(key)]; ok {
				if limit := numericTokenLimit(child); limit > 0 {
					return limit
				}
			}
		}
		for _, child := range v {
			if limit := extractTokenLimitValue(child, wanted); limit > 0 {
				return limit
			}
		}
	case []interface{}:
		for _, child := range v {
			if limit := extractTokenLimitValue(child, wanted); limit > 0 {
				return limit
			}
		}
	}
	return 0
}

func numericTokenLimit(value interface{}) int {
	switch v := value.(type) {
	case float64:
		return int(v)
	case float32:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	case int32:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

func normalizeMetadataKey(key string) string {
	key = strings.TrimSpace(strings.ToLower(key))
	replacer := strings.NewReplacer("_", "", "-", "", " ", "")
	return replacer.Replace(key)
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func extractLLMType(metadata map[string]interface{}) string {
	if len(metadata) == 0 {
		return ""
	}
	if v, ok := metadata["llm_type"]; ok {
		switch val := v.(type) {
		case string:
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func extractPricing(metadata map[string]interface{}) *api.ModelPricing {
	if len(metadata) == 0 {
		return nil
	}

	pricingMap, ok := metadata["pricing"].(map[string]interface{})
	if !ok || len(pricingMap) == 0 {
		return nil
	}

	input := extractTokenPrice(pricingMap["input_token_price"])
	output := extractTokenPrice(pricingMap["output_token_price"])
	if input == nil && output == nil {
		return nil
	}

	return &api.ModelPricing{
		InputTokenPrice:  input,
		OutputTokenPrice: output,
	}
}

func extractTokenPrice(value interface{}) *api.ModelTokenPrice {
	priceMap, ok := value.(map[string]interface{})
	if !ok || len(priceMap) == 0 {
		return nil
	}

	price, ok := numericPriceValue(priceMap["price_per_million"])
	if !ok {
		return nil
	}

	return &api.ModelTokenPrice{
		Currency:        stringValue(priceMap["currency"]),
		PricePerMillion: price,
	}
}

func stringValue(value interface{}) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	default:
		return ""
	}
}

func numericPriceValue(value interface{}) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case json.Number:
		n, err := v.Float64()
		return n, err == nil
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func cloneModels(models []api.ModelInfo) []api.ModelInfo {
	if len(models) == 0 {
		return nil
	}
	out := make([]api.ModelInfo, len(models))
	copy(out, models)
	return out
}
