package api

import (
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// -- Request types --

type GenerateRequest struct {
	Model   string        `json:"model"`
	Prompt  string        `json:"prompt"`
	System  string        `json:"system,omitempty"`
	Stream  *bool         `json:"stream,omitempty"`
	Options *ModelOptions `json:"options,omitempty"`
}

type ChatRequest struct {
	Model     string            `json:"model"`
	Source    string            `json:"source,omitempty"`
	Messages  []Message         `json:"messages"`
	Tools     []Tool            `json:"tools,omitempty"`
	Stream    *bool             `json:"stream,omitempty"`
	Options   *ModelOptions     `json:"options,omitempty"`
	WebSearch *WebSearchOptions `json:"web_search,omitempty"`
}

type PullRequest struct {
	Model string `json:"model"`
	// ArtifactSource selects the model registry. Empty keeps the historical OpenCSG behavior.
	ArtifactSource string `json:"artifact_source,omitempty"`
	// Revision selects a branch, tag, or commit when supported by the registry.
	Revision string `json:"revision,omitempty"`
	// Quant selects a GGUF weight variant when multiple quantizations exist (e.g. Q4_K_M). Ignored for non-GGUF models.
	Quant string `json:"quant,omitempty"`
	// Quants selects one or more GGUF weight variants. When set, it takes precedence over Quant.
	Quants []string `json:"quants,omitempty"`
}

type DeleteRequest struct {
	Model string `json:"model"`
	// ID is the local model's storage ID (ModelInfo.ID). When set it is used
	// as-is, so the delete cannot land on another model sharing a short name.
	ID string `json:"id,omitempty"`
}

type ShowRequest struct {
	Model string `json:"model"`
}

type StopRequest struct {
	Model string `json:"model"`
}

type LoadRequest struct {
	Model       string              `json:"model"`
	Stream      *bool               `json:"stream,omitempty"`
	KeepAlive   string              `json:"keep_alive,omitempty"`
	NumCtx      int                 `json:"num_ctx,omitempty"`
	NumParallel int                 `json:"num_parallel,omitempty"`
	NGPULayers  *int                `json:"n_gpu_layers,omitempty"`
	CacheTypeK  string              `json:"cache_type_k,omitempty"`
	CacheTypeV  string              `json:"cache_type_v,omitempty"`
	DType       string              `json:"dtype,omitempty"`
	Speculative *SpeculativeOptions `json:"speculative,omitempty"`
}

type ImageRuntimeInstallRequest struct {
	UpgradePackages bool `json:"upgrade_packages,omitempty"`
}

type ASRRuntimeInstallRequest struct {
	UpgradePackages bool `json:"upgrade_packages,omitempty"`
}

type ModelUploadStartRequest struct {
	Model     string `json:"model,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Overwrite bool   `json:"overwrite,omitempty"`
}

type ModelUploadStartResponse struct {
	UploadID string `json:"upload_id"`
}

type LoadResponse struct {
	Status  string `json:"status"`
	Step    string `json:"step,omitempty"`
	Current int    `json:"current,omitempty"`
	Total   int    `json:"total,omitempty"`
}

// -- Response types --

type HealthResponse struct {
	Status       string   `json:"status"`
	Version      string   `json:"version,omitempty"`
	APIProtocol  string   `json:"api_protocol"`
	PID          int      `json:"pid"`
	InstanceID   string   `json:"instance_id,omitempty"`
	DesktopMode  bool     `json:"desktop_mode"`
	StorageDir   string   `json:"storage_dir,omitempty"`
	Capabilities []string `json:"capabilities"`
}

type GenerateResponse struct {
	Model           string    `json:"model"`
	Response        string    `json:"response"`
	Done            bool      `json:"done"`
	CreatedAt       time.Time `json:"created_at"`
	PromptEvalCount int       `json:"prompt_eval_count,omitempty"`
	EvalCount       int       `json:"eval_count,omitempty"`
}

type ChatResponse struct {
	Model           string    `json:"model"`
	Message         *Message  `json:"message,omitempty"`
	Done            bool      `json:"done"`
	CreatedAt       time.Time `json:"created_at"`
	PromptEvalCount int       `json:"prompt_eval_count,omitempty"`
	EvalCount       int       `json:"eval_count,omitempty"`
}

type WebSearchOptions struct {
	Enabled bool   `json:"enabled,omitempty"`
	Query   string `json:"query,omitempty"`
}

type WebSearchSettings struct {
	Enabled        bool     `json:"enabled"`
	MaxResults     int      `json:"max_results"`
	Language       string   `json:"language,omitempty"`
	Providers      []string `json:"providers,omitempty"`
	SafeSearch     int      `json:"safe_search"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

type WebSearchResult struct {
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet,omitempty"`
	Engine      string  `json:"engine,omitempty"`
	Category    string  `json:"category,omitempty"`
	Score       float64 `json:"score,omitempty"`
	PublishedAt string  `json:"published_at,omitempty"`
}

type TagsResponse struct {
	Models       []ModelInfo `json:"models"`
	RemoteSearch bool        `json:"remote_search,omitempty"`
}

type PipelineTagsResponse struct {
	PipelineTags []PipelineTagGroup `json:"pipeline_tags"`
}

type PipelineTagGroup struct {
	Category string   `json:"category"`
	Label    string   `json:"label"`
	Tags     []string `json:"tags"`
}

type LocalModelSearchResponse struct {
	Query       string      `json:"query,omitempty"`
	Format      string      `json:"format,omitempty"`
	PipelineTag string      `json:"pipeline_tag,omitempty"`
	Limit       int         `json:"limit"`
	Offset      int         `json:"offset"`
	Total       int         `json:"total"`
	HasMore     bool        `json:"has_more"`
	Models      []ModelInfo `json:"models"`
}

type ShowResponse struct {
	ModelFile string    `json:"modelfile"`
	Details   ModelInfo `json:"details"`
}

type ModelFileEntry struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	LFS         bool   `json:"lfs,omitempty"`
	DownloadURL string `json:"download_url"`
}

type LocalInferenceSupport struct {
	Supported           bool   `json:"supported"`
	Runtime             string `json:"runtime,omitempty"`
	Mode                string `json:"mode"`
	Architecture        string `json:"architecture,omitempty"`
	RuntimeArchitecture string `json:"runtime_architecture,omitempty"`
}

type ModelManifestResponse struct {
	Details        ModelInfo             `json:"details"`
	Files          []ModelFileEntry      `json:"files"`
	LocalInference LocalInferenceSupport `json:"local_inference"`
	// Tags are the model card's tags (README front matter); empty when the
	// model has no card or the card declares none.
	Tags []string `json:"tags"`
}

// ModelConfigResponse reports the per-model runtime settings alongside the
// values they are resolved against, so a client can show what a load would
// actually use and why.
type ModelConfigResponse struct {
	Model string `json:"model"`
	// NumCtx is the per-model context window, or 0 when the model has none and
	// follows the global setting.
	NumCtx int `json:"num_ctx"`
	// ModelMaxNumCtx is the context length the model itself declares, or 0 when
	// it cannot be determined.
	ModelMaxNumCtx int `json:"model_max_num_ctx"`
	// GlobalNumCtx is what this model would use with no per-model setting.
	GlobalNumCtx int `json:"global_num_ctx"`
	// EffectiveNumCtx is what a load without a request-level context length
	// would use right now.
	EffectiveNumCtx int `json:"effective_num_ctx"`
	// NumParallel is the per-model llama-server slot count, or 0 when the model
	// has none and follows the global setting.
	NumParallel int `json:"num_parallel"`
	// GlobalNumParallel is what this model would use with no per-model setting.
	GlobalNumParallel int `json:"global_num_parallel"`
	// EffectiveNumParallel is what a load without a request-level slot count
	// would use right now.
	EffectiveNumParallel int `json:"effective_num_parallel"`
	// DType is the per-model GGUF quantization, or "" when the model has none
	// and follows the repository default.
	DType string `json:"dtype"`
	// KeepAlive is the per-model idle window before the engine is unloaded, in
	// the spelling ParseKeepAlive accepts, or "" when the model has none and
	// follows the runtime default.
	KeepAlive string `json:"keep_alive"`
	// GlobalKeepAlive is what this model would use with no per-model setting.
	// It differs by runtime: recognition and speech models idle out later than
	// text models.
	GlobalKeepAlive string `json:"global_keep_alive"`
	// EffectiveKeepAlive is what a load without a request-level keep-alive
	// would use right now.
	EffectiveKeepAlive string `json:"effective_keep_alive"`
	// Runtime names the runtime that serves this model: "llama", "maya", "sglang",
	// "python-asr", "python-tts" or "diffusers". Clients
	// use it to decide which load options mean anything -- the llama.cpp
	// options do not reach a model served by a Python runtime.
	Runtime string `json:"runtime"`
	// Backend is the backend pinned for this model, or "" when the format
	// default applies.
	Backend string `json:"backend"`
	// EffectiveBackend is the backend a load would use right now. It can differ
	// from Backend when the setting is automatic.
	EffectiveBackend string `json:"effective_backend"`
	BackendReason    string `json:"backend_reason,omitempty"`
	// Backends reports which inference runtimes this machine can use, so a
	// client never offers a backend that cannot start. It is additive: older
	// clients ignore it.
	Backends []InferenceRuntimeCapability `json:"backends,omitempty"`
	// SGLang reports the limits and function-calling capability of the SGLang
	// plan for this model. It is present only when SGLang is the effective
	// backend, so clients cannot mistake an unknown parser for working tools.
	SGLang *SGLangRuntimeSettings `json:"sglang,omitempty"`
}

// SGLangRuntimeSettings is the process configuration a model would receive.
type SGLangRuntimeSettings struct {
	ContextLength        int     `json:"context_length"`
	MaxRunningRequests   int     `json:"max_running_requests"`
	MaxTotalTokens       int     `json:"max_total_tokens"`
	TensorParallel       int     `json:"tensor_parallel"`
	MemFractionStatic    float64 `json:"mem_fraction_static,omitempty"`
	DType                string  `json:"dtype,omitempty"`
	ToolCallParser       string  `json:"tool_call_parser,omitempty"`
	ReasoningParser      string  `json:"reasoning_parser,omitempty"`
	ToolCallingSupported bool    `json:"tool_calling_supported"`
	ToolCallingReason    string  `json:"tool_calling_reason,omitempty"`
	MaxJobs              int     `json:"max_jobs,omitempty"`
	// Sources explains why each automatic value was chosen, so the UI can show
	// whether a value came from the request, model metadata, env or overrides.
	Sources map[string]string `json:"sources,omitempty"`
	// Reason explains why a plan could not be built, such as an invalid
	// SGLANG_EXTRA_ARGS value. It is empty for a usable plan.
	Reason string `json:"reason,omitempty"`
}

// InferenceGPU is one visible accelerator, reported so a client can explain
// SGLang placement and memory limits truthfully.
type InferenceGPU struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	MemoryTotal uint64 `json:"memory_total"`
	MemoryUsed  uint64 `json:"memory_used"`
}

// InferenceEngineDevice is one accelerator a runtime can actually use.
type InferenceEngineDevice struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	MemoryTotal uint64 `json:"memory_total"`
}

// InferenceRuntimeCapability describes one inference engine on this machine.
// Known distinguishes an older node that did not report engine information
// from a runtime that was probed and found absent. Installed, Available and
// Running are separate states.
type InferenceRuntimeCapability struct {
	Backend     string                  `json:"backend"`
	Known       bool                    `json:"known"`
	Installed   bool                    `json:"installed"`
	Available   bool                    `json:"available"`
	Running     int                     `json:"running"`
	Version     string                  `json:"version,omitempty"`
	Reason      string                  `json:"reason,omitempty"`
	CUDA        bool                    `json:"cuda,omitempty"`
	ROCM        bool                    `json:"rocm,omitempty"`
	Devices     []InferenceEngineDevice `json:"devices,omitempty"`
	MaxJobs     int                     `json:"max_jobs,omitempty"`
	Formats     []string                `json:"formats,omitempty"`
	Tasks       []string                `json:"tasks,omitempty"`
	ToolCalling string                  `json:"tool_calling,omitempty"`
}

// InferenceResourceLimits is the CPU/memory budget the node process actually
// has, including a container cgroup limit.
type InferenceResourceLimits struct {
	CPUCores    int    `json:"cpu_cores,omitempty"`
	MemoryBytes uint64 `json:"memory_bytes,omitempty"`
	Source      string `json:"source,omitempty"`
}

type InferenceRuntimesResponse struct {
	Runtimes []InferenceRuntimeCapability `json:"runtimes"`
	GPUs     []InferenceGPU               `json:"gpus,omitempty"`
	Limits   InferenceResourceLimits      `json:"limits,omitempty"`
}

// Runtimes a local model can be served by, as reported in
// ModelConfigResponse.Runtime.
const (
	ModelRuntimeMaya      = "maya"
	ModelRuntimeLlama     = "llama"
	ModelRuntimeSGLang    = "sglang"
	ModelRuntimePythonASR = "python-asr"
	ModelRuntimePythonTTS = "python-tts"
	ModelRuntimeDiffusers = "diffusers"
)

// Inference backends accepted by ModelConfigUpdateRequest.Backend and by a
// cluster deployment's Backend field. "" is automatic.
const (
	InferenceBackendAuto   = ""
	InferenceBackendMaya   = "maya"
	InferenceBackendLlama  = "llama"
	InferenceBackendSGLang = "sglang"
)

// ModelConfigUpdateRequest sets the per-model runtime settings. Every field is
// optional: omitting one leaves that saved setting alone, so a client that
// knows about only some of them cannot clear the rest. A zero number and an
// empty string clear the corresponding setting and return the model to the
// global default.
//
// NumCtx stays a required field for clients written against the first version
// of this endpoint, which always sent it; it is accepted as absent now because
// a model served by a Python runtime has no context window to set but does
// have a keep-alive.
type ModelConfigUpdateRequest struct {
	NumCtx      *int    `json:"num_ctx,omitempty"`
	NumParallel *int    `json:"num_parallel,omitempty"`
	DType       *string `json:"dtype,omitempty"`
	// KeepAlive is a duration such as "30s" or "1h", "-1" to keep the model
	// loaded until it is stopped, or "" to clear the setting.
	KeepAlive *string `json:"keep_alive,omitempty"`
	// Backend is "llama", "sglang" or "" to follow the format default. An
	// explicit "sglang" is honoured only for native Safetensors weights and
	// only when the runtime is installed; the request fails with the reason
	// instead of converting the model to GGUF.
	Backend *string `json:"backend,omitempty"`
}

type ModelUploadResponse struct {
	Status  string           `json:"status"`
	Model   string           `json:"model"`
	Details ModelInfo        `json:"details"`
	Files   []ModelFileEntry `json:"files"`
}

type PullResponse struct {
	Status           string `json:"status"`
	Digest           string `json:"digest,omitempty"`
	Total            int64  `json:"total,omitempty"`
	Completed        int64  `json:"completed,omitempty"`
	TotalBytes       int64  `json:"total_bytes,omitempty"`
	CompletedBytes   int64  `json:"completed_bytes,omitempty"`
	SpeedBytesPerSec int64  `json:"speed_bytes_per_sec,omitempty"`
}

type PullJobResponse struct {
	ID             string       `json:"id"`
	Status         string       `json:"status"`
	Kind           string       `json:"kind"`
	Name           string       `json:"name"`
	ArtifactSource string       `json:"artifact_source,omitempty"`
	Revision       string       `json:"revision,omitempty"`
	Quant          string       `json:"quant,omitempty"`
	Quants         []string     `json:"quants,omitempty"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	CompletedAt    *time.Time   `json:"completed_at,omitempty"`
	Progress       PullResponse `json:"progress"`
	Error          string       `json:"error,omitempty"`
}

type PsResponse struct {
	Models []RunningModel `json:"models"`
}

type RunningModel struct {
	DisplayName string    `json:"display_name,omitempty"`
	Repository  string    `json:"repository,omitempty"`
	Name        string    `json:"name"`
	Model       string    `json:"model"`
	Size        int64     `json:"size"`
	Format      string    `json:"format"`
	Status      string    `json:"status,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	// Step describes the current load/conversion step for models whose
	// status is "loading" (e.g. "Installing CPU PyTorch for model conversion").
	Step        string `json:"step,omitempty"`
	StepCurrent int    `json:"step_current,omitempty"`
	StepTotal   int    `json:"step_total,omitempty"`
}

// -- Shared types --

type Message struct {
	Role             string      `json:"role"`
	Content          interface{} `json:"content"`
	Refusal          string      `json:"refusal,omitempty"`
	Thinking         string      `json:"thinking,omitempty"`
	ReasoningContent string      `json:"reasoning_content,omitempty"`
	Reasoning        string      `json:"reasoning,omitempty"`
	ToolCalls        []ToolCall  `json:"tool_calls,omitempty"`
	// FunctionCall is the legacy assistant function-call field. It is
	// normalized into ToolCalls before a backend request and on responses.
	FunctionCall *OpenAIFunctionCall `json:"function_call,omitempty"`
	// Name is the legacy OpenAI function name on a role:"function" message.
	// ToolName is the equivalent field used by Ollama-style payloads.
	Name       string       `json:"name,omitempty"`
	ToolName   string       `json:"tool_name,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
	Meta       *MessageMeta `json:"meta,omitempty"`
}

// OpenAIFunctionCall is the legacy function-call object used by the deprecated
// functions/function_call API.
type OpenAIFunctionCall struct {
	Name      string      `json:"name"`
	Arguments interface{} `json:"arguments,omitempty"`
}

type MessageMeta struct {
	Tokens     int               `json:"tokens,omitempty"`
	Speed      float64           `json:"speed,omitempty"`
	DurationMS int64             `json:"duration_ms,omitempty"`
	Estimated  bool              `json:"estimated,omitempty"`
	Sources    []WebSearchResult `json:"sources,omitempty"`
}

type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

type ToolFunction struct {
	Index       *int        `json:"index,omitempty"`
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Parameters  interface{} `json:"parameters,omitempty"`
	Arguments   interface{} `json:"arguments,omitempty"`
	Strict      *bool       `json:"strict,omitempty"`
}

// OpenAIFunction is the legacy Chat Completions function declaration. The
// legacy functions/function_call fields are still sent by some agent clients;
// they are normalized to tools/tool_choice before reaching a backend.
type OpenAIFunction struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Parameters  interface{} `json:"parameters,omitempty"`
}

type ModelInfo struct {
	Name  string `json:"name"`
	Model string `json:"model"`
	// ID is the unique on-disk storage ID ([source/]namespace/name) of a local
	// model. Unlike Name it never changes when another model shares the name.
	ID                string    `json:"id,omitempty"`
	Size              int64     `json:"size"`
	Format            string    `json:"format"`
	ModifiedAt        time.Time `json:"modified_at"`
	Label             string    `json:"label,omitempty"`
	DisplayName       string    `json:"display_name,omitempty"`
	Source            string    `json:"source,omitempty"`
	Origin            string    `json:"origin,omitempty"`
	Provider          string    `json:"provider,omitempty"`
	ArtifactSource    string    `json:"artifact_source,omitempty"`
	Repository        string    `json:"repository,omitempty"`
	RequestedRevision string    `json:"requested_revision,omitempty"`
	ResolvedRevision  string    `json:"resolved_revision,omitempty"`
	Category          string    `json:"category,omitempty"`
	PipelineTag       string    `json:"pipeline_tag,omitempty"`
	InputModalities   []string  `json:"input_modalities,omitempty"`
	OutputModalities  []string  `json:"output_modalities,omitempty"`
	HasMMProj         bool      `json:"has_mmproj,omitempty"`
	// TypedDecisions marks a model that answers typed decisions through
	// POST /v1/decisions: a local JEV model with its System 1 block, a
	// native decision model such as Laya, or a cloud model the gateway
	// lists with the typed-decisions task.
	TypedDecisions bool `json:"typed_decisions,omitempty"`
	// DecisionOnly marks a decision model that cannot generate text (a
	// native head such as Laya, or a cloud model whose only task is
	// typed-decisions); it serves POST /v1/decisions only.
	DecisionOnly  bool          `json:"decision_only,omitempty"`
	ContextWindow int64         `json:"context_window,omitempty"`
	MaxModelLen   int64         `json:"max_model_len,omitempty"`
	Description   string        `json:"description,omitempty"`
	License       string        `json:"license,omitempty"`
	LLMType       string        `json:"llm_type,omitempty"`
	OwnedBy       string        `json:"owned_by,omitempty"`
	Pricing       *ModelPricing `json:"pricing,omitempty"`
	// Hot marks a featured cloud model, such as the gateway's auto router.
	// UIs list hot models first and highlight them.
	Hot bool `json:"hot,omitempty"`
	// LocalInference says whether and how a local model runs on this machine.
	// Only present for downloaded local models.
	LocalInference *LocalInferenceSupport `json:"local_inference,omitempty"`
	// Nodes lists the cluster members holding this model. Only present while
	// the node belongs to a LAN cluster.
	Nodes []ModelNodePresence `json:"nodes,omitempty"`
}

// ModelNodePresence says which cluster node holds a model and whether it is
// loaded there right now.
type ModelNodePresence struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	Loaded bool   `json:"loaded"`
	Online bool   `json:"online"`
	Local  bool   `json:"local,omitempty"`
}

type ModelPricing struct {
	InputTokenPrice  *ModelTokenPrice `json:"input_token_price,omitempty"`
	OutputTokenPrice *ModelTokenPrice `json:"output_token_price,omitempty"`
}

type ModelTokenPrice struct {
	Currency        string  `json:"currency,omitempty"`
	PricePerMillion float64 `json:"price_per_million"`
}

type ModelOptions struct {
	Temperature *float64            `json:"temperature,omitempty"`
	TopP        *float64            `json:"top_p,omitempty"`
	TopK        int                 `json:"top_k,omitempty"`
	MaxTokens   int                 `json:"max_tokens,omitempty"`
	NumPredict  int                 `json:"num_predict,omitempty"`
	Seed        *int                `json:"seed,omitempty"`
	NumCtx      int                 `json:"num_ctx,omitempty"`
	NumParallel int                 `json:"num_parallel,omitempty"`
	NGPULayers  *int                `json:"n_gpu_layers,omitempty"`
	CacheTypeK  string              `json:"cache_type_k,omitempty"`
	CacheTypeV  string              `json:"cache_type_v,omitempty"`
	DType       string              `json:"dtype,omitempty"`
	Stop        OllamaStop          `json:"stop,omitempty"`
	Speculative *SpeculativeOptions `json:"speculative,omitempty"`
}

type SpeculativeOptions struct {
	Types      []string `json:"types,omitempty"`
	DraftModel string   `json:"draft_model,omitempty"`
	DraftNMax  int      `json:"draft_n_max,omitempty"`
	DraftNMin  int      `json:"draft_n_min,omitempty"`
	DraftPMin  *float64 `json:"draft_p_min,omitempty"`
}

// -- Dataset request types --

type DatasetPullRequest struct {
	Dataset string `json:"dataset"`
	// ArtifactSource selects the dataset registry. Empty keeps the historical OpenCSG behavior.
	ArtifactSource string `json:"artifact_source,omitempty"`
	// Revision selects a branch, tag, or commit when supported by the registry.
	Revision string `json:"revision,omitempty"`
}

type DatasetDeleteRequest struct {
	Dataset        string `json:"dataset"`
	ArtifactSource string `json:"artifact_source,omitempty"`
}

type DatasetShowRequest struct {
	Dataset        string `json:"dataset"`
	ArtifactSource string `json:"artifact_source,omitempty"`
}

// -- Dataset response types --

type DatasetInfo struct {
	Name              string    `json:"name"`
	Dataset           string    `json:"dataset"`
	Size              int64     `json:"size"`
	Files             int       `json:"files"`
	ModifiedAt        time.Time `json:"modified_at"`
	Origin            string    `json:"origin,omitempty"`
	Description       string    `json:"description,omitempty"`
	License           string    `json:"license,omitempty"`
	ArtifactSource    string    `json:"artifact_source,omitempty"`
	Repository        string    `json:"repository,omitempty"`
	RequestedRevision string    `json:"requested_revision,omitempty"`
	ResolvedRevision  string    `json:"resolved_revision,omitempty"`
}

type DatasetTagsResponse struct {
	Datasets []DatasetInfo `json:"datasets"`
}

type DatasetSearchResponse struct {
	Query    string        `json:"query"`
	Limit    int           `json:"limit"`
	Offset   int           `json:"offset"`
	Total    int           `json:"total"`
	HasMore  bool          `json:"has_more"`
	Datasets []DatasetInfo `json:"datasets"`
}

type DatasetShowResponse struct {
	Details DatasetInfo `json:"details"`
	Files   []string    `json:"files,omitempty"`
}

type DatasetFilesRequest struct {
	Dataset        string `json:"dataset"`
	Path           string `json:"path"`
	ArtifactSource string `json:"artifact_source,omitempty"`
}

type DatasetFileEntry struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	IsDir      bool      `json:"is_dir"`
	ModifiedAt time.Time `json:"modified_at"`
}

type DatasetFilesResponse struct {
	Dataset string             `json:"dataset"`
	Path    string             `json:"path"`
	Entries []DatasetFileEntry `json:"entries"`
}

type DatasetDownloadFile struct {
	Path        string `json:"path"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	LFS         bool   `json:"lfs,omitempty"`
	DownloadURL string `json:"download_url"`
}

type DatasetManifestResponse struct {
	Details DatasetInfo           `json:"details"`
	Files   []DatasetDownloadFile `json:"files"`
}

type DatasetPullResponse struct {
	Status    string `json:"status"`
	Digest    string `json:"digest,omitempty"`
	Total     int64  `json:"total,omitempty"`
	Completed int64  `json:"completed,omitempty"`
}

type SettingsResponse struct {
	Version                  string                `json:"version"`
	LlamaServerVersion       string                `json:"llama_server_version,omitempty"`
	StorageDir               string                `json:"storage_dir"`
	ModelDir                 string                `json:"model_dir"`
	DatasetDir               string                `json:"dataset_dir"`
	ServerURL                string                `json:"server_url"`
	AIGatewayURL             string                `json:"ai_gateway_url"`
	CloudProviderEnabled     bool                  `json:"cloud_provider_enabled"`
	CloudProviderName        string                `json:"cloud_provider_name"`
	DefaultCloudProviderName string                `json:"default_cloud_provider_name"`
	DefaultServerURL         string                `json:"default_server_url"`
	DefaultAIGatewayURL      string                `json:"default_ai_gateway_url"`
	HuggingFaceEndpoint      string                `json:"huggingface_endpoint"`
	HuggingFaceTokenSet      bool                  `json:"huggingface_token_configured"`
	ModelScopeEndpoint       string                `json:"modelscope_endpoint"`
	ModelScopeTokenSet       bool                  `json:"modelscope_token_configured"`
	MarketplaceModelSource   string                `json:"marketplace_model_source"`
	MarketplaceDatasetSource string                `json:"marketplace_dataset_source"`
	Autostart                bool                  `json:"autostart"`
	DesktopMode              bool                  `json:"desktop_mode"`
	LocalAPIURL              string                `json:"local_api_url,omitempty"`
	WebSearch                WebSearchSettings     `json:"web_search"`
	Observability            ObservabilitySettings `json:"observability"`
	LlamaUseModelMaxCtx      bool                  `json:"llama_use_model_max_ctx"`
	LlamaNumParallel         int                   `json:"llama_num_parallel"`
	// ContextCompression is "off", "safe" or "aggressive".
	ContextCompression string   `json:"context_compression"`
	HiddenNavItems     []string `json:"hidden_nav_items"`
	// Edition is "Enterprise" while a license is in effect, otherwise "Community".
	Edition string `json:"edition"`
	// LicenseStatus is the license.Status string; "none" when no license is installed.
	LicenseStatus string `json:"license_status"`
	// License summarises the installed license, or is null.
	License *LicenseSummary `json:"license"`
	// Features lists the boolean feature keys currently in effect, sorted.
	Features []string `json:"features"`
	// Limits maps integer quota keys to their effective value; 0 means unlimited.
	Limits map[string]int `json:"limits"`
	// FeatureCatalog lists every license-gated feature so the UI can mark
	// locked navigation items.
	FeatureCatalog []LicenseFeatureDefinition `json:"feature_catalog"`
}

// LicenseSummary mirrors the signed CSGHub license body without the raw text.
// Field names follow starhub-server's LicenseStatusResp JSON tags.
type LicenseSummary struct {
	Key        string    `json:"key"`
	Company    string    `json:"company"`
	Email      string    `json:"email"`
	Product    string    `json:"product"`
	Edition    string    `json:"edition"`
	MaxUser    int       `json:"max_user"`
	StartTime  time.Time `json:"start_time"`
	ExpireTime time.Time `json:"expire_time"`
	Version    string    `json:"version,omitempty"`
}

// LicenseState is the evaluated license status returned by GET /api/license.
type LicenseState struct {
	Status     string          `json:"status"`
	Edition    string          `json:"edition"`
	License    *LicenseSummary `json:"license"`
	Features   []string        `json:"features"`
	Limits     map[string]int  `json:"limits"`
	GraceUntil *time.Time      `json:"grace_until,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Warnings   []string        `json:"warnings,omitempty"`
	Source     string          `json:"source,omitempty"`
	FilePath   string          `json:"file_path,omitempty"`
	CheckedAt  time.Time       `json:"checked_at"`
	// OfflineImport marks a response to a license import that was written
	// without the server confirming the device write-off; the device is
	// reported on a later start. Only import responses set it.
	OfflineImport bool `json:"offline_import,omitempty"`
}

// LicenseCloudStatus is GET /api/license/cloud: what the local instance knows
// about the customer's cloud license. It always answers 200 and expresses
// failures in the fields, so the UI never has to handle an error for a status
// check.
type LicenseCloudStatus struct {
	LoggedIn   bool   `json:"logged_in"`
	Online     bool   `json:"online"`
	Supported  bool   `json:"supported"`
	State      string `json:"state"`
	HasLicense bool   `json:"has_license"`
	NotStarted bool   `json:"not_started"`
	LicenseKey string `json:"license_key"`
	// ExpireTime is the cloud license expiry; nil when there is none.
	ExpireTime         *time.Time `json:"expire_time,omitempty"`
	GraceUntil         string     `json:"grace_until"`
	SubscriptionStatus string     `json:"subscription_status"`
	Used               int        `json:"used"`
	Limit              int        `json:"limit"`
	// EnvManaged means the installed license comes from CSGHUB_LITE_LICENSE,
	// so it cannot be replaced through the UI.
	EnvManaged bool `json:"env_managed"`
	// Reason explains an unavailable state: login_required, token_invalid,
	// unreachable, unsupported or server_error.
	Reason string `json:"reason,omitempty"`
}

// LicenseDeviceUsage is the installed license's activation ledger, queried
// using its signed PEM without a CSGHub account session. Missing usage is unknown.
type LicenseDeviceUsage struct {
	LicenseKey string    `json:"license_key,omitempty"`
	Available  bool      `json:"available"`
	Used       *int      `json:"used,omitempty"`
	Limit      int       `json:"limit"`
	Remaining  *int      `json:"remaining,omitempty"`
	Reason     string    `json:"reason,omitempty"`
	CheckedAt  time.Time `json:"checked_at"`
}

// LicenseImportRequest carries the LICENSE KEY PEM text, as CSGHub's ImportLicenseReq does.
type LicenseImportRequest struct {
	Data string `json:"data"`
}

// LicenseVerifyResponse is the result of checking a license without saving it.
type LicenseVerifyResponse struct {
	Valid    bool            `json:"valid"`
	Status   string          `json:"status"`
	License  *LicenseSummary `json:"license"`
	Features []string        `json:"features"`
	Limits   map[string]int  `json:"limits"`
	Reason   string          `json:"reason,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
}

// LicenseFeatureDefinition describes one license-gated feature.
type LicenseFeatureDefinition struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	// Gated is true for enterprise-only features that consult the license;
	// ungated features are always enabled.
	Gated        bool   `json:"gated"`
	DefaultValue any    `json:"default_value"`
	NavItem      string `json:"nav_item,omitempty"`
	Since        string `json:"since,omitempty"`
	Enabled      bool   `json:"enabled"`
}

type SettingsUpdateRequest struct {
	StorageDir               string                 `json:"storage_dir,omitempty"`
	ModelDir                 string                 `json:"model_dir,omitempty"`
	DatasetDir               string                 `json:"dataset_dir,omitempty"`
	ServerURL                *string                `json:"server_url,omitempty"`
	AIGatewayURL             *string                `json:"ai_gateway_url,omitempty"`
	CloudProviderEnabled     *bool                  `json:"cloud_provider_enabled,omitempty"`
	CloudProviderName        *string                `json:"cloud_provider_name,omitempty"`
	HuggingFaceEndpoint      *string                `json:"huggingface_endpoint,omitempty"`
	HuggingFaceToken         *string                `json:"huggingface_token,omitempty"`
	ModelScopeEndpoint       *string                `json:"modelscope_endpoint,omitempty"`
	ModelScopeToken          *string                `json:"modelscope_token,omitempty"`
	MarketplaceModelSource   *string                `json:"marketplace_model_source,omitempty"`
	MarketplaceDatasetSource *string                `json:"marketplace_dataset_source,omitempty"`
	Autostart                *bool                  `json:"autostart,omitempty"`
	WebSearch                *WebSearchSettings     `json:"web_search,omitempty"`
	Observability            *ObservabilitySettings `json:"observability,omitempty"`
	LlamaUseModelMaxCtx      *bool                  `json:"llama_use_model_max_ctx,omitempty"`
	LlamaNumParallel         *int                   `json:"llama_num_parallel,omitempty"`
	ContextCompression       *string                `json:"context_compression,omitempty"`
}

type ObservabilitySettings struct {
	// RetentionDays is 0 when records should be retained indefinitely.
	RetentionDays int `json:"retention_days"`
}

type ObservabilityRequest struct {
	ID                    string    `json:"id"`
	RequestID             string    `json:"request_id,omitempty"`
	TraceID               string    `json:"trace_id"`
	B3TraceID             string    `json:"b3_trace_id,omitempty"`
	ThreadID              string    `json:"thread_id,omitempty"`
	StartedAt             time.Time `json:"started_at"`
	CompletedAt           time.Time `json:"completed_at"`
	Method                string    `json:"method"`
	Path                  string    `json:"path"`
	Protocol              string    `json:"protocol"`
	Status                string    `json:"status"`
	StatusCode            int       `json:"status_code"`
	Stream                bool      `json:"stream"`
	Model                 string    `json:"model"`
	Source                string    `json:"source,omitempty"`
	SourceType            string    `json:"source_type,omitempty"`
	SourceName            string    `json:"source_name,omitempty"`
	APIKeyID              string    `json:"api_key_id,omitempty"`
	APIKeyName            string    `json:"api_key_name,omitempty"`
	PoolID                string    `json:"pool_id,omitempty"`
	PoolName              string    `json:"pool_name,omitempty"`
	PoolModel             string    `json:"pool_model,omitempty"`
	ActualMemberID        string    `json:"actual_member_id,omitempty"`
	MemberModel           string    `json:"member_model,omitempty"`
	PoolPolicy            string    `json:"pool_policy,omitempty"`
	PriceInputPerMillion  float64   `json:"price_input_per_million"`
	PriceOutputPerMillion float64   `json:"price_output_per_million"`
	EstimatedCost         float64   `json:"estimated_cost"`
	CostCurrency          string    `json:"cost_currency,omitempty"`
	CostKnown             bool      `json:"cost_known"`
	FallbackCount         int64     `json:"fallback_count"`
	LimitedCount          int64     `json:"limited_count"`
	InputTokens           int64     `json:"input_tokens"`
	OutputTokens          int64     `json:"output_tokens"`
	TotalTokens           int64     `json:"total_tokens"`
	CacheReadInputTokens  int64     `json:"cache_read_input_tokens"`
	CacheCreationTokens   int64     `json:"cache_creation_input_tokens"`
	CacheEligibleTokens   int64     `json:"cache_eligible_input_tokens"`
	CacheHitRate          float64   `json:"cache_hit_rate"`
	DurationMS            int64     `json:"duration_ms"`
	FirstTokenLatencyMS   int64     `json:"first_token_latency_ms"`
	ErrorMessage          string    `json:"error_message,omitempty"`
	RequestBody           string    `json:"request_body,omitempty"`
	ResponseBody          string    `json:"response_body,omitempty"`
	RequestBodyTruncated  bool      `json:"request_body_truncated"`
	ResponseBodyTruncated bool      `json:"response_body_truncated"`
	// ContextCompression is set when context compression was on for the
	// request and it carried tool results.
	ContextCompression *ObservabilityContextCompression `json:"context_compression,omitempty"`
}

// ObservabilityContextCompression is what context compression did to one
// request's tool results. TokensSaved is an estimate.
type ObservabilityContextCompression struct {
	Mode        string `json:"mode"`
	Blocks      int64  `json:"blocks"`
	Compressed  int64  `json:"compressed"`
	BytesBefore int64  `json:"bytes_before"`
	BytesAfter  int64  `json:"bytes_after"`
	TokensSaved int64  `json:"tokens_saved"`
}

type ObservabilityRequestSummary struct {
	Requests       int64   `json:"requests"`
	Succeeded      int64   `json:"succeeded"`
	Failed         int64   `json:"failed"`
	TotalTokens    int64   `json:"total_tokens"`
	AverageLatency float64 `json:"average_latency_ms"`
	// ContextTokensSaved estimates the input tokens context compression
	// removed across the matching requests.
	ContextTokensSaved int64 `json:"context_tokens_saved"`
}

type ObservabilityRequestListResponse struct {
	Items   []ObservabilityRequest      `json:"items"`
	Total   int64                       `json:"total"`
	Limit   int                         `json:"limit"`
	Offset  int                         `json:"offset"`
	Summary ObservabilityRequestSummary `json:"summary"`
}

type ObservabilityTrace struct {
	TraceID      string    `json:"trace_id"`
	ThreadID     string    `json:"thread_id,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	CompletedAt  time.Time `json:"completed_at"`
	Status       string    `json:"status"`
	RequestCount int64     `json:"request_count"`
	Models       []string  `json:"models"`
	TotalTokens  int64     `json:"total_tokens"`
	DurationMS   int64     `json:"duration_ms"`
}

type ObservabilityTraceListResponse struct {
	Items  []ObservabilityTrace `json:"items"`
	Total  int64                `json:"total"`
	Limit  int                  `json:"limit"`
	Offset int                  `json:"offset"`
}

type ObservabilityTraceDetailResponse struct {
	Trace    ObservabilityTrace     `json:"trace"`
	Requests []ObservabilityRequest `json:"requests"`
}

type ObservabilityFacetValue struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
	Count int64  `json:"count"`
}

type ObservabilityFacetsResponse struct {
	Models []ObservabilityFacetValue `json:"models"`
	Routes []ObservabilityFacetValue `json:"routes"`
}

type DatasetExportRequest struct {
	TraceIDs        []string                  `json:"trace_ids,omitempty"`
	Filter          *DatasetExportTraceFilter `json:"filter,omitempty"`
	Format          string                    `json:"format"`
	RedactionPolicy string                    `json:"redaction_policy,omitempty"`
	Confirmed       bool                      `json:"confirmed,omitempty"`
	DatasetName     string                    `json:"dataset_name,omitempty"`
}

type DatasetExportTraceFilter struct {
	From   *time.Time `json:"from,omitempty"`
	To     *time.Time `json:"to,omitempty"`
	Status string     `json:"status,omitempty"`
	Model  string     `json:"model,omitempty"`
	Source string     `json:"source,omitempty"`
	Query  string     `json:"q,omitempty"`
}

type DatasetExportRisk struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type DatasetExportPreviewResponse struct {
	Selected int                 `json:"selected"`
	Exported int                 `json:"exported"`
	Excluded int                 `json:"excluded"`
	Degraded int                 `json:"degraded"`
	Risks    []DatasetExportRisk `json:"risks"`
	Sample   json.RawMessage     `json:"sample,omitempty"`
}

type DatasetExportFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type DatasetExportResponse struct {
	ID          string              `json:"id"`
	DatasetID   string              `json:"dataset_id"`
	Format      string              `json:"format"`
	CreatedAt   time.Time           `json:"created_at"`
	Selected    int                 `json:"selected"`
	Exported    int                 `json:"exported"`
	Excluded    int                 `json:"excluded"`
	Degraded    int                 `json:"degraded"`
	Risks       []DatasetExportRisk `json:"risks"`
	Files       []DatasetExportFile `json:"files"`
	DownloadURL string              `json:"download_url"`
}

type DatasetExportJobResponse struct {
	ID        string                 `json:"id"`
	Status    string                 `json:"status"`
	CreatedAt time.Time              `json:"created_at"`
	UpdatedAt time.Time              `json:"updated_at"`
	Error     string                 `json:"error,omitempty"`
	Export    *DatasetExportResponse `json:"export,omitempty"`
}

type DatasetPublishRequest struct {
	Create        bool   `json:"create"`
	Name          string `json:"name"`
	Nickname      string `json:"nickname,omitempty"`
	Description   string `json:"description,omitempty"`
	Private       bool   `json:"private"`
	ConfirmPublic bool   `json:"confirm_public,omitempty"`
	License       string `json:"license,omitempty"`
}

type DatasetPublishResponse struct {
	DatasetID     string              `json:"dataset_id"`
	Revision      string              `json:"revision"`
	URL           string              `json:"url"`
	AgenticHubURL string              `json:"agentichub_url"`
	Files         []DatasetExportFile `json:"files"`
}

type APIKeyInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

type APIKeysResponse struct {
	AuthEnabled bool         `json:"auth_enabled"`
	Keys        []APIKeyInfo `json:"keys"`
}

type APIKeyCreateRequest struct {
	Name string `json:"name,omitempty"`
}

type APIKeyCreateResponse struct {
	Key    APIKeyInfo `json:"key"`
	APIKey string     `json:"api_key"`
}

type APIKeySettingsUpdateRequest struct {
	AuthEnabled bool `json:"auth_enabled"`
}

type APIUsageTotals struct {
	Requests      int64 `json:"requests"`
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	TotalTokens   int64 `json:"total_tokens"`
	LocalTokens   int64 `json:"local_tokens"`
	CloudTokens   int64 `json:"cloud_tokens"`
	PoolRequests  int64 `json:"pool_requests"`
	FallbackCount int64 `json:"fallback_count"`
	LimitedCount  int64 `json:"limited_count"`
}

type APIUsageRow struct {
	APIKeyID          string    `json:"api_key_id"`
	APIKeyName        string    `json:"api_key_name"`
	Model             string    `json:"model"`
	Source            string    `json:"source"`
	SourceType        string    `json:"source_type"`
	SourceName        string    `json:"source_name,omitempty"`
	PoolID            string    `json:"pool_id,omitempty"`
	PoolName          string    `json:"pool_name,omitempty"`
	PoolModel         string    `json:"pool_model,omitempty"`
	ActualMemberID    string    `json:"actual_member_id,omitempty"`
	MemberModel       string    `json:"member_model,omitempty"`
	EstimatedCost     float64   `json:"estimated_cost,omitempty"`
	CostCurrency      string    `json:"cost_currency,omitempty"`
	CostKnown         bool      `json:"cost_known"`
	FallbackCount     int64     `json:"fallback_count,omitempty"`
	LimitedCount      int64     `json:"limited_count,omitempty"`
	Requests          int64     `json:"requests"`
	EstimatedRequests int64     `json:"estimated_requests,omitempty"`
	InputTokens       int64     `json:"input_tokens"`
	OutputTokens      int64     `json:"output_tokens"`
	TotalTokens       int64     `json:"total_tokens"`
	LastUsedAt        time.Time `json:"last_used_at"`
}

type APIUsageSourceTotal struct {
	Source       string `json:"source"`
	SourceType   string `json:"source_type"`
	SourceName   string `json:"source_name,omitempty"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	TotalTokens  int64  `json:"total_tokens"`
}

type APIUsagePoolMemberTotal struct {
	Source        string `json:"source"`
	SourceType    string `json:"source_type"`
	SourceName    string `json:"source_name,omitempty"`
	Model         string `json:"model"`
	Requests      int64  `json:"requests"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	TotalTokens   int64  `json:"total_tokens"`
	FallbackCount int64  `json:"fallback_count"`
	LimitedCount  int64  `json:"limited_count"`
}

type APIUsagePoolTotal struct {
	PoolID        string                    `json:"pool_id"`
	PoolName      string                    `json:"pool_name"`
	PoolModel     string                    `json:"pool_model"`
	Requests      int64                     `json:"requests"`
	InputTokens   int64                     `json:"input_tokens"`
	OutputTokens  int64                     `json:"output_tokens"`
	TotalTokens   int64                     `json:"total_tokens"`
	FallbackCount int64                     `json:"fallback_count"`
	LimitedCount  int64                     `json:"limited_count"`
	Members       []APIUsagePoolMemberTotal `json:"members"`
}

type APIUsageKeyTotal struct {
	APIKeyID     string    `json:"api_key_id"`
	APIKeyName   string    `json:"api_key_name"`
	Requests     int64     `json:"requests"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	TotalTokens  int64     `json:"total_tokens"`
	Models       int64     `json:"models"`
	LastUsedAt   time.Time `json:"last_used_at"`
}

type APIUsageSummarySeries struct {
	Name string  `json:"name"`
	Type string  `json:"type"`
	Data []int64 `json:"data"`
}

type APIUsageTotalSummary struct {
	XAxis  []string                `json:"xAxis"`
	Series []APIUsageSummarySeries `json:"series"`
}

type APIUsageResponse struct {
	Period       string                `json:"period"`
	From         *time.Time            `json:"from,omitempty"`
	Totals       APIUsageTotals        `json:"totals"`
	TotalHistory int64                 `json:"total_history"`
	TotalSummary APIUsageTotalSummary  `json:"total_summary"`
	SourceTotals []APIUsageSourceTotal `json:"source_totals"`
	KeyTotals    []APIUsageKeyTotal    `json:"key_totals"`
	PoolTotals   []APIUsagePoolTotal   `json:"pool_totals"`
	Rows         []APIUsageRow         `json:"rows"`
}

type DirectoryBrowseRequest struct {
	Path string `json:"path,omitempty"`
}

type DirectoryEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type DirectoryBrowseResponse struct {
	CurrentPath string           `json:"current_path"`
	ParentPath  string           `json:"parent_path,omitempty"`
	HomePath    string           `json:"home_path,omitempty"`
	Roots       []string         `json:"roots"`
	Entries     []DirectoryEntry `json:"entries"`
}

// -- AI Apps request/response types --

type AIAppActionRequest struct {
	AppID         string              `json:"app_id"`
	ModelID       string              `json:"model_id,omitempty"`
	Source        string              `json:"source,omitempty"`
	ProviderMode  string              `json:"provider_mode,omitempty"`
	Force         bool                `json:"force,omitempty"`
	ModelBindings []AIAppModelBinding `json:"model_bindings,omitempty"`
	WorkDir       string              `json:"work_dir,omitempty"`
}

type AIAppInstallRequest = AIAppActionRequest

type AIAppUninstallRequest = AIAppActionRequest

type AIAppOpenRequest = AIAppActionRequest

type AIAppProviderRequest = AIAppActionRequest

// AIAppPathRequest sets a manual install location for an AI app whose
// automatic detection missed the user's custom install path.
type AIAppPathRequest struct {
	AppID string `json:"app_id"`
	Path  string `json:"path"`
}

type AIAppInfo struct {
	ID                      string              `json:"id"`
	Installed               bool                `json:"installed"`
	Managed                 bool                `json:"managed"`
	Supported               bool                `json:"supported"`
	Disabled                bool                `json:"disabled"`
	Status                  string              `json:"status"`
	Phase                   string              `json:"phase,omitempty"`
	ProgressMode            string              `json:"progress_mode"`
	Progress                int                 `json:"progress,omitempty"`
	InstallPath             string              `json:"install_path,omitempty"`
	Version                 string              `json:"version,omitempty"`
	LatestVersion           string              `json:"latest_version,omitempty"`
	UpdateAvailable         bool                `json:"update_available,omitempty"`
	ModelID                 string              `json:"model_id,omitempty"`
	ModelSource             string              `json:"model_source,omitempty"`
	ProviderMode            string              `json:"provider_mode,omitempty"`
	ProviderGroup           string              `json:"provider_group,omitempty"`
	ProviderSwitchSupported bool                `json:"provider_switch_supported,omitempty"`
	ProviderDrifted         bool                `json:"provider_drifted,omitempty"`
	ModelBindings           []AIAppModelBinding `json:"model_bindings,omitempty"`
	ModelSlots              []AIAppModelSlot    `json:"model_slots,omitempty"`
	RuntimeSupported        bool                `json:"runtime_supported"`
	RuntimeRunning          bool                `json:"runtime_running"`
	RuntimeStatus           string              `json:"runtime_status,omitempty"`
	LogPath                 string              `json:"log_path,omitempty"`
	LastError               string              `json:"last_error,omitempty"`
	DisabledReason          string              `json:"disabled_reason,omitempty"`
	UpdatedAt               time.Time           `json:"updated_at"`
}

// AIAppModelBinding selects one model, including its source when model IDs are
// shared by multiple sources, for a task exposed by an AI app.
type AIAppModelBinding struct {
	Task    string `json:"task"`
	ModelID string `json:"model_id"`
	Source  string `json:"source"`
}

// AIAppModelSlot describes a model task supported by an AI app and its current
// saved or recommended binding.
type AIAppModelSlot struct {
	Task     string             `json:"task"`
	Required bool               `json:"required"`
	Binding  *AIAppModelBinding `json:"binding,omitempty"`
}

type AIAppsResponse struct {
	Apps []AIAppInfo `json:"apps"`
}

type AIAppOpenResponse struct {
	URL  string `json:"url,omitempty"`
	Mode string `json:"mode,omitempty"`
}

// -- OpenAI-compatible types --

// OpenAIStop accepts either a single JSON string or a JSON array of strings,
// matching the OpenAI Chat Completions "stop" parameter contract.
type OpenAIStop []string

func (s *OpenAIStop) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var single string
		if err := json.Unmarshal(data, &single); err != nil {
			return err
		}
		*s = OpenAIStop{single}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	*s = OpenAIStop(list)
	return nil
}

// OllamaStop is options.stop on the Ollama-compatible endpoints. It accepts the
// same forms as OpenAIStop, but ignores any other value instead of rejecting the
// request, because these endpoints used to accept it.
type OllamaStop []string

func (s *OllamaStop) UnmarshalJSON(data []byte) error {
	var stop OpenAIStop
	if err := stop.UnmarshalJSON(data); err != nil {
		stop = nil
	}
	// encoding/json decodes a null array element as "", so reject it here.
	var elements []*string
	if json.Unmarshal(data, &elements) == nil && slices.Contains(elements, nil) {
		stop = nil
	}
	*s = OllamaStop(stop)
	return nil
}

type OpenAIChatRequest struct {
	Model             string      `json:"model"`
	Source            string      `json:"source,omitempty"`
	Messages          []Message   `json:"messages"`
	Tools             []Tool      `json:"tools,omitempty"`
	ToolChoice        interface{} `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool       `json:"parallel_tool_calls,omitempty"`
	// Functions and FunctionCall are the pre-tools Chat Completions fields.
	// They are accepted for compatibility and normalized into Tools and
	// ToolChoice when the modern fields are absent.
	Functions           []OpenAIFunction       `json:"functions,omitempty"`
	FunctionCall        interface{}            `json:"function_call,omitempty"`
	ChatTemplateKwargs  map[string]interface{} `json:"chat_template_kwargs,omitempty"`
	StreamOptions       map[string]interface{} `json:"stream_options,omitempty"`
	Stream              *bool                  `json:"stream,omitempty"`
	Temperature         *float64               `json:"temperature,omitempty"`
	TopP                *float64               `json:"top_p,omitempty"`
	MaxTokens           *int                   `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int                   `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     *string                `json:"reasoning_effort,omitempty"`
	Thinking            interface{}            `json:"thinking,omitempty"`
	EnableThinking      *bool                  `json:"enable_thinking,omitempty"`
	PresencePenalty     *float64               `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64               `json:"frequency_penalty,omitempty"`
	N                   *int                   `json:"n,omitempty"`
	User                *string                `json:"user,omitempty"`
	Store               *bool                  `json:"store,omitempty"`
	Metadata            map[string]interface{} `json:"metadata,omitempty"`
	ServiceTier         *string                `json:"service_tier,omitempty"`
	Modalities          []string               `json:"modalities,omitempty"`
	Audio               map[string]interface{} `json:"audio,omitempty"`
	Prediction          map[string]interface{} `json:"prediction,omitempty"`
	WebSearchOptions    map[string]interface{} `json:"web_search_options,omitempty"`
	NumCtx              *int                   `json:"num_ctx,omitempty"`
	NumParallel         *int                   `json:"num_parallel,omitempty"`
	NGPULayers          *int                   `json:"n_gpu_layers,omitempty"`
	CacheTypeK          *string                `json:"cache_type_k,omitempty"`
	CacheTypeV          *string                `json:"cache_type_v,omitempty"`
	DType               *string                `json:"dtype,omitempty"`
	Seed                *int                   `json:"seed,omitempty"`
	Stop                OpenAIStop             `json:"stop,omitempty"`
	Logprobs            *bool                  `json:"logprobs,omitempty"`
	TopLogprobs         *int                   `json:"top_logprobs,omitempty"`
	LogitBias           map[string]float64     `json:"logit_bias,omitempty"`
	ResponseFormat      map[string]interface{} `json:"response_format,omitempty"`
	// Extra carries safe model/provider extension fields from the incoming
	// JSON body that are not modeled explicitly on this struct.
	Extra map[string]interface{} `json:"-"`
}

type OpenAIEmbeddingsRequest struct {
	Model      string      `json:"model"`
	Source     string      `json:"source,omitempty"`
	Input      interface{} `json:"input"`
	NumCtx     *int        `json:"num_ctx,omitempty"`
	NGPULayers *int        `json:"n_gpu_layers,omitempty"`
	DType      *string     `json:"dtype,omitempty"`
}

type OpenAIImagesGenerationRequest struct {
	Model          string   `json:"model"`
	Prompt         string   `json:"prompt"`
	N              *int     `json:"n,omitempty"`
	Size           string   `json:"size,omitempty"`
	ResponseFormat string   `json:"response_format,omitempty"`
	Seed           *int     `json:"seed,omitempty"`
	NegativePrompt string   `json:"negative_prompt,omitempty"`
	Steps          *int     `json:"steps,omitempty"`
	CFGScale       *float64 `json:"cfg_scale,omitempty"`
	Source         string   `json:"source,omitempty"`
	Image          string   `json:"image,omitempty"`
	Images         []string `json:"images,omitempty"`
}

type OpenAIAudioTranscriptionRequest struct {
	Model          string   `json:"model"`
	FilePath       string   `json:"file_path"`
	Source         string   `json:"source,omitempty"`
	Language       string   `json:"language,omitempty"`
	Prompt         string   `json:"prompt,omitempty"`
	ResponseFormat string   `json:"response_format,omitempty"`
	Stream         bool     `json:"stream,omitempty"`
	Temperature    *float64 `json:"temperature,omitempty"`
	Hotwords       []string `json:"hotwords,omitempty"`
	ITN            *bool    `json:"itn,omitempty"`
}

// OpenAIAudioSpeechRequest is the OpenAI-compatible speech synthesis request,
// served by the local Python text-to-speech runtime.
type OpenAIAudioSpeechRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`
	// Voice selects a speaker. Empty uses the model's default voice.
	Voice string `json:"voice,omitempty"`
	// ResponseFormat is one of mp3, wav, pcm, opus, flac or aac. Empty means mp3,
	// matching OpenAI.
	ResponseFormat string `json:"response_format,omitempty"`
	// Speed is a playback rate between 0.25 and 4.0. Nil means 1.0.
	Speed *float64 `json:"speed,omitempty"`
	// Instructions carries style or emotion guidance; models that cannot use it
	// ignore it.
	Instructions string `json:"instructions,omitempty"`
	// Stream sends the audio as it is synthesised instead of buffering it whole.
	Stream bool `json:"stream,omitempty"`
	// SampleRate overrides the model's native rate for pcm and wav output.
	SampleRate int    `json:"sample_rate,omitempty"`
	Source     string `json:"source,omitempty"`
}

// SpeechVoice describes one voice a local text-to-speech model can render.
type SpeechVoice struct {
	ID       string `json:"id"`
	Label    string `json:"label,omitempty"`
	Language string `json:"language,omitempty"`
	Gender   string `json:"gender,omitempty"`
}

// SpeechVoicesResponse lists the voices and native output rate of a local
// text-to-speech model. OpenAI has a fixed voice enum; local models do not, so
// clients need a way to discover what a given model can render.
type SpeechVoicesResponse struct {
	Model      string        `json:"model"`
	SampleRate int           `json:"sample_rate,omitempty"`
	Streaming  bool          `json:"streaming"`
	Backend    string        `json:"backend,omitempty"`
	Voices     []SpeechVoice `json:"voices"`
}

type OpenAIChatResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []OpenAIChoice `json:"choices"`
	Usage   OpenAIUsage    `json:"usage"`
}

type OpenAIEmbeddingsResponse struct {
	Object string                  `json:"object"`
	Data   []OpenAIEmbeddingObject `json:"data"`
	Model  string                  `json:"model"`
	Usage  OpenAIUsage             `json:"usage"`
}

type OpenAIImagesGenerationResponse struct {
	Created int64         `json:"created"`
	Data    []OpenAIImage `json:"data"`
}

type OpenAIAudioTranscriptionResponse struct {
	Text     string                 `json:"text"`
	Task     string                 `json:"task,omitempty"`
	Language string                 `json:"language,omitempty"`
	Duration *float64               `json:"duration,omitempty"`
	Segments []OpenAIAudioSegment   `json:"segments,omitempty"`
	Backend  string                 `json:"backend,omitempty"`
	Metadata map[string]interface{} `json:"metadata,omitempty"`
}

type OpenAIAudioSegment struct {
	ID    int     `json:"id,omitempty"`
	Start float64 `json:"start,omitempty"`
	End   float64 `json:"end,omitempty"`
	Text  string  `json:"text"`
}

type ImageGenerationJobResponse struct {
	ID          string                          `json:"id"`
	Status      string                          `json:"status"`
	CreatedAt   time.Time                       `json:"created_at"`
	UpdatedAt   time.Time                       `json:"updated_at"`
	CompletedAt *time.Time                      `json:"completed_at,omitempty"`
	Request     OpenAIImagesGenerationRequest   `json:"request"`
	Result      *OpenAIImagesGenerationResponse `json:"result,omitempty"`
	Error       string                          `json:"error,omitempty"`
}

type ImageGenerationJobListResponse struct {
	Jobs []ImageGenerationJobResponse `json:"jobs"`
}

type OpenAIImage struct {
	B64JSON       string `json:"b64_json,omitempty"`
	URL           string `json:"url,omitempty"`
	RevisedPrompt string `json:"revised_prompt,omitempty"`
}

type OpenAIEmbeddingObject struct {
	Object    string      `json:"object"`
	Embedding interface{} `json:"embedding"`
	Index     int         `json:"index"`
}

type OpenAIChoice struct {
	Index   int      `json:"index"`
	Message *Message `json:"message,omitempty"`
	Delta   *Message `json:"delta,omitempty"`
	// Logprobs is relayed verbatim from the backend so OpenAI-style
	// token log probabilities survive response normalization.
	Logprobs     json.RawMessage `json:"logprobs,omitempty"`
	FinishReason *string         `json:"finish_reason"`
}

type OpenAIUsage struct {
	PromptTokens        int                        `json:"prompt_tokens"`
	CompletionTokens    int                        `json:"completion_tokens"`
	TotalTokens         int                        `json:"total_tokens"`
	PromptTokensDetails *OpenAIPromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	CachedTokens        int                        `json:"cached_tokens,omitempty"`
}

type OpenAIPromptTokensDetails struct {
	CachedTokens      int `json:"cached_tokens"`
	WriteCachedTokens int `json:"write_cached_tokens,omitempty"`
}

type OpenAIModelList struct {
	Object string        `json:"object"`
	Data   []OpenAIModel `json:"data"`
}

type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// -- Upgrade types --

type UpgradeCheckResponse struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseNotes    string `json:"release_notes,omitempty"`
	ReleaseURL      string `json:"release_url,omitempty"`
}

type UpgradeProgressResponse struct {
	Status   string `json:"status"`   // "checking", "downloading", "extracting", "installing", "completed", "error"
	Progress int    `json:"progress"` // 0-100
	Message  string `json:"message"`
	Version  string `json:"version,omitempty"`
}

// -- Third-party Provider types --

type ThirdPartyProvider struct {
	ID       string           `json:"id"`
	Name     string           `json:"name"`
	BaseURL  string           `json:"base_url"`
	APIKey   string           `json:"api_key,omitempty"`
	Provider string           `json:"provider,omitempty"` // e.g., "openai", "anthropic", "deepseek"
	Enabled  bool             `json:"enabled"`
	Headers  []ProviderHeader `json:"headers,omitempty"`
}

type ProviderHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type ThirdPartyProvidersResponse struct {
	Providers []ThirdPartyProvider `json:"providers"`
}

type ModelProvidersResponse struct {
	Providers []ProviderInfo `json:"providers"`
}

type ProviderInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Source     string `json:"source,omitempty"`
	ModelCount int    `json:"model_count"`
}

type ThirdPartyProviderCreateRequest struct {
	Name     string           `json:"name"`
	BaseURL  string           `json:"base_url"`
	APIKey   string           `json:"api_key"`
	Provider string           `json:"provider,omitempty"`
	Enabled  *bool            `json:"enabled,omitempty"`
	Headers  []ProviderHeader `json:"headers,omitempty"`
}

type ThirdPartyProviderValidateRequest struct {
	ID       string           `json:"id,omitempty"`
	Name     string           `json:"name,omitempty"`
	BaseURL  string           `json:"base_url"`
	APIKey   string           `json:"api_key,omitempty"`
	Provider string           `json:"provider,omitempty"`
	Enabled  *bool            `json:"enabled,omitempty"`
	Headers  []ProviderHeader `json:"headers,omitempty"`
	Probe    bool             `json:"probe,omitempty"`
}

type ThirdPartyProviderValidateResponse struct {
	Valid      bool `json:"valid"`
	ModelCount int  `json:"model_count"`
}

type ThirdPartyProviderUpdateRequest struct {
	Name     string           `json:"name,omitempty"`
	BaseURL  string           `json:"base_url,omitempty"`
	APIKey   string           `json:"api_key,omitempty"`
	Provider string           `json:"provider,omitempty"`
	Enabled  *bool            `json:"enabled,omitempty"`
	Headers  []ProviderHeader `json:"headers,omitempty"`
}

// ProviderPool exposes one public model ID and selects one of its members.
type ProviderPool struct {
	InferenceProtocols []string             `json:"inference_protocols"`
	TypedDecisions     bool                 `json:"typed_decisions,omitempty"`
	DecisionOnly       bool                 `json:"decision_only,omitempty"`
	Vision             bool                 `json:"vision,omitempty"`
	ID                 string               `json:"id"`
	Name               string               `json:"name"`
	Model              string               `json:"model"`
	Enabled            bool                 `json:"enabled"`
	Policy             string               `json:"policy"`
	Category           string               `json:"category,omitempty"`
	SourceStates       map[string]string    `json:"source_states,omitempty"`
	Members            []ProviderPoolMember `json:"members"`
}

type ProviderPoolMember struct {
	ID            string `json:"id"`
	Disabled      bool   `json:"disabled,omitempty"`
	Source        string `json:"source"`
	Model         string `json:"model"`
	Category      string `json:"category,omitempty"`
	Priority      int    `json:"priority,omitempty"`
	Weight        int    `json:"weight,omitempty"`
	RequestsPM    int    `json:"requests_per_minute,omitempty"`
	TokensPM      int    `json:"tokens_per_minute,omitempty"`
	MaxConcurrent int    `json:"max_concurrent,omitempty"`
}

type ProviderPoolsResponse struct {
	Pools []ProviderPool `json:"pools"`
}

type ProviderPoolCreateRequest struct {
	Name     string               `json:"name"`
	Model    string               `json:"model"`
	Enabled  *bool                `json:"enabled,omitempty"`
	Policy   string               `json:"policy,omitempty"`
	Category string               `json:"category,omitempty"`
	Members  []ProviderPoolMember `json:"members"`
}

type ProviderPoolUpdateRequest struct {
	Name     *string               `json:"name,omitempty"`
	Model    *string               `json:"model,omitempty"`
	Enabled  *bool                 `json:"enabled,omitempty"`
	Policy   *string               `json:"policy,omitempty"`
	Category *string               `json:"category,omitempty"`
	Members  *[]ProviderPoolMember `json:"members,omitempty"`
}

type ProviderTagModelRequest struct {
	Model       string `json:"model"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ProviderTagModelSelection struct {
	Model       string `json:"model"`
	DisplayName string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
}

type ProviderTagModelsReplaceRequest struct {
	Models []ProviderTagModelSelection `json:"models"`
}

type ProviderTagModelUpdateRequest struct {
	Model       *string `json:"model,omitempty"`
	DisplayName *string `json:"display_name,omitempty"`
	Description *string `json:"description,omitempty"`
}

func (s *ProviderTagModelSelection) UnmarshalJSON(data []byte) error {
	var model string
	if err := json.Unmarshal(data, &model); err == nil {
		s.Model = strings.TrimSpace(model)
		s.DisplayName = ""
		s.Description = ""
		return nil
	}
	type alias ProviderTagModelSelection
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	s.Model = strings.TrimSpace(decoded.Model)
	s.DisplayName = strings.TrimSpace(decoded.DisplayName)
	s.Description = strings.TrimSpace(decoded.Description)
	return nil
}

// -- Conversation history types --

type Conversation struct {
	ID        string                `json:"id"`
	Title     string                `json:"title"`
	Model     string                `json:"model,omitempty"`
	CreatedAt time.Time             `json:"created_at"`
	UpdatedAt time.Time             `json:"updated_at"`
	Messages  []Message             `json:"messages"`
	Settings  *ConversationSettings `json:"settings,omitempty"`
}

type ConversationMeta struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Model     string    `json:"model,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	MsgCount  int       `json:"msg_count"`
}

type ConversationSettings struct {
	NumCtx      int `json:"num_ctx,omitempty"`
	NumParallel int `json:"num_parallel,omitempty"`
}

type ConversationsListResponse struct {
	Conversations []ConversationMeta `json:"conversations"`
}
