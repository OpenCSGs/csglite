package inference

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencsgs/csglite/internal/convert"
	"github.com/opencsgs/csglite/internal/model"
)

var ErrUnsupportedFormat = errors.New("unsupported model format for inference")

// Engine is the interface for model inference backends.
type Engine interface {
	// Generate produces text from a prompt, calling onToken for each generated token.
	Generate(ctx context.Context, prompt string, opts Options, onToken TokenCallback) (string, error)

	// Chat produces a response from a conversation history.
	Chat(ctx context.Context, messages []Message, opts Options, onToken TokenCallback) (string, error)

	// Close releases the model resources.
	Close() error

	// ModelName returns the loaded model identifier.
	ModelName() string
}

// RuntimeError returns a terminal backend failure, when the engine can report
// one. Request validation errors and cancellations do not make a runtime fail.
func RuntimeError(engine Engine) error {
	if health, ok := engine.(interface{ RuntimeError() error }); ok {
		return health.RuntimeError()
	}
	return nil
}

// ChatCompletionProxier exposes direct access to the underlying
// OpenAI-compatible /v1/chat/completions API for advanced use cases
// such as native Ollama tool-calling compatibility.
type ChatCompletionProxier interface {
	ChatCompletion(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error)
}

// AnthropicMessagesProxier exposes direct access to an Anthropic-compatible
// /v1/messages API. Request headers are supplied separately so protocol
// version and beta feature headers can be preserved without forwarding local
// authentication credentials.
type AnthropicMessagesProxier interface {
	AnthropicMessages(ctx context.Context, reqBody map[string]interface{}, headers http.Header) (*http.Response, error)
}

type nativeAnthropicMessagesPreferer interface {
	PrefersNativeAnthropicMessages() bool
}

// PrefersNativeAnthropicMessages reports whether an engine represents a
// third-party compatible API where an incoming Messages request should be
// preserved before falling back to Chat Completions.
func PrefersNativeAnthropicMessages(eng Engine) bool {
	preferer, ok := eng.(nativeAnthropicMessagesPreferer)
	return ok && preferer.PrefersNativeAnthropicMessages()
}

type extendedSamplingParamsSupporter interface {
	SupportsExtendedSamplingParams() bool
}

// SupportsExtendedSamplingParams reports whether an engine's OpenAI-compatible
// Chat Completions backend accepts non-standard sampling parameters such as
// top_k. Engines that do not declare this capability default to true, while
// strict third-party OpenAI-compatible engines return false.
func SupportsExtendedSamplingParams(eng Engine) bool {
	if supporter, ok := eng.(extendedSamplingParamsSupporter); ok {
		return supporter.SupportsExtendedSamplingParams()
	}
	return true
}

// EmbeddingsProxier exposes direct access to the underlying
// OpenAI-compatible /v1/embeddings API.
type EmbeddingsProxier interface {
	Embeddings(ctx context.Context, reqBody map[string]interface{}) (*http.Response, error)
}

// NativeToolStreamer marks engines whose backend natively emits
// OpenAI-compatible streaming tool-call deltas, so tool requests can be
// proxied with stream enabled instead of being aggregated and normalized
// locally after the full completion.
type NativeToolStreamer interface {
	SupportsNativeToolStreaming() bool
}

// SupportsNativeToolStreaming reports whether eng can stream tool-call
// responses directly from its backend.
func SupportsNativeToolStreaming(eng Engine) bool {
	streamer, ok := eng.(NativeToolStreamer)
	return ok && streamer.SupportsNativeToolStreaming()
}

// ToolCallingCapability marks an engine whose function-calling support is
// model-dependent and known. Engines that do not implement it (cloud and
// llama.cpp today) keep their existing behavior.
type ToolCallingCapability interface {
	ToolCallingSupported() (bool, string)
}

// ToolCallingSupport reports whether eng can serve tool requests. known is
// false for engines that do not declare a capability.
func ToolCallingSupport(eng Engine) (supported bool, reason string, known bool) {
	if capability, ok := eng.(ToolCallingCapability); ok {
		supported, reason = capability.ToolCallingSupported()
		return supported, reason, true
	}
	return true, "", false
}

// ConvertProgressFunc receives conversion progress updates.
// If nil, conversion progress is not reported.
type ConvertProgressFunc func(step string, current, total int)

// LoadEngine loads a model and returns an Engine for inference.
// If the model is SafeTensors, it auto-converts to GGUF first.
// By default, llama-server output is not mirrored to stderr, but it is still
// captured for diagnostics and appended to the llama-server log file.
func LoadEngine(modelDir string, lm *model.LocalModel) (Engine, error) {
	return LoadEngineWithProgress(modelDir, lm, nil, false, 0, 0, -1, "", "", "")
}

// LoadEngineWithProgress is like LoadEngine but accepts a progress callback
// for SafeTensors → GGUF conversion. When verbose is true, llama-server
// output is printed to stderr.
func LoadEngineWithProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string) (Engine, error) {
	return LoadEngineWithSpeculativeProgress(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, SpeculativeConfig{})
}

func LoadEngineWithSpeculativeProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string, speculative SpeculativeConfig) (Engine, error) {
	// The pre-backend API is the llama.cpp path. It must stay forced to llama
	// even when SGLang is installed, or an explicit llama selection would be
	// silently upgraded to SGLang.
	return loadEngineWithProgressMode(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, false, speculative, EngineBackendOptions{Backend: LlamaBackend})
}

// EngineBackendOptions carries the per-load backend selection and the storage
// root that owns this engine's logs, temp files and caches. The root is passed
// explicitly so parallel servers in one process do not share a global root.
type EngineBackendOptions struct {
	SGLangArgs  string
	Backend     string
	StorageRoot string
	// Context cancels a native SGLang startup (for example when the user stops
	// a model while it is still loading). Legacy llama.cpp loaders keep their
	// existing synchronous behavior.
	Context context.Context
	// ModelIdentity is the original model repository/name used to select
	// model-family defaults (tool parser, reasoning parser). A deployment's
	// served name is an isolated alias, so it must not be used for this.
	ModelIdentity string
}

// LoadEngineWithBackendProgress is like LoadEngineWithProgress but honours an
// explicit backend ("llama" or "sglang"). An empty backend follows the format
// default, so existing callers keep their behavior.
func LoadEngineWithBackendProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string, options EngineBackendOptions) (Engine, error) {
	return LoadEngineWithBackendSpeculativeProgress(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, options, SpeculativeConfig{})
}

func LoadEngineWithBackendSpeculativeProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string, options EngineBackendOptions, speculative SpeculativeConfig) (Engine, error) {
	return loadEngineWithProgressMode(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, false, speculative, options)
}

// LoadEmbeddingEngineWithProgress is like LoadEngineWithProgress but starts
// llama-server in embedding mode for OpenAI-compatible /v1/embeddings.
func LoadEmbeddingEngineWithProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string) (Engine, error) {
	// Embeddings are llama.cpp-only. This wrapper must never auto-select SGLang,
	// including when the manifest has no pipeline tag to gate on.
	return loadEngineWithProgressMode(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, true, SpeculativeConfig{}, EngineBackendOptions{Backend: LlamaBackend})
}

// LoadEmbeddingEngineWithBackendProgress accepts the same backend selection as
// chat loading so a deployment carries one setting. SGLang currently serves
// text generation only; an explicit SGLang request for embeddings is refused
// instead of silently serving llama.cpp.
func LoadEmbeddingEngineWithBackendProgress(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string, options EngineBackendOptions) (Engine, error) {
	return loadEngineWithProgressMode(modelDir, lm, progress, verbose, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, dtype, true, SpeculativeConfig{}, options)
}

func loadEngineWithProgressMode(modelDir string, lm *model.LocalModel, progress ConvertProgressFunc, verbose bool, numCtx, numParallel, nGPULayers int, cacheTypeK, cacheTypeV, dtype string, embedding bool, speculative SpeculativeConfig, options EngineBackendOptions) (Engine, error) {
	modelName := ""
	if lm != nil {
		modelName = lm.FullName()
	}
	log.Printf("INFERENCE %s: resolving model engine in %s dtype=%q backend=%q", modelName, modelDir, dtype, options.Backend)

	if embedding && (options.Backend == "" || options.Backend == "auto") {
		options.Backend = LlamaBackend
	}
	resolvedBackend, err := ResolveEngineBackend(modelDir, lm, options.Backend, dtype, options.StorageRoot)
	if err != nil {
		return nil, err
	}
	if resolvedBackend == MayaBackend {
		if embedding {
			return nil, fmt.Errorf("Maya serves text generation only")
		}
		if optionErr := ValidateMayaOptions(numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, speculative); optionErr != nil {
			if options.Backend == MayaBackend {
				return nil, optionErr
			}
		} else {
			return newMayaEngine(options.Context, mayaRoot([]string{options.StorageRoot}), modelDir, modelName, dtype, numCtx, numParallel, progress)
		}
	}
	if resolvedBackend == SGLangBackend {
		if embedding {
			return nil, fmt.Errorf("SGLang backend serves text generation and chat only; use the llama backend for embedding models")
		}
		return newSGLangEngine(options.Context, modelDir, modelName, options.ModelIdentity, options.StorageRoot, numCtx, numParallel, dtype, verbose, progress, options.SGLangArgs)
	}

	normalizedDType, err := convert.NormalizeRuntimeDType(dtype)
	if err != nil {
		return nil, err
	}

	resolveMMProj := func() (string, error) {
		if path, ok, err := convert.FindMMProjForDType(modelDir, normalizedDType); err != nil {
			return "", err
		} else if ok {
			return path, nil
		}
		if path, ok, err := convert.FindMMProjForDType(modelDir, ""); err != nil {
			return "", err
		} else if ok {
			return path, nil
		}
		return "", nil
	}

	// startConverted serves a GGUF this load just converted. A GGUF that
	// llama-server rejects is removed so the next load converts again; once
	// one loads, the SafeTensors source is no longer needed.
	startConverted := func(ggufPath string) (Engine, error) {
		mmproj, err := resolveMMProj()
		if err != nil {
			return nil, err
		}
		var eng Engine
		if embedding {
			eng, err = newLlamaEmbeddingEngine(ggufPath, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, mmproj)
		} else {
			eng, err = newLlamaSpeculativeEngine(ggufPath, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, speculative, mmproj)
		}
		if err != nil {
			removeConvertedGGUFIfInvalid(ggufPath, err)
			return nil, err
		}
		go removeConvertedSourceWeights(modelDir)
		return eng, nil
	}

	if normalizedDType != "" {
		if ggufPath, ok, err := convert.FindGGUFForDType(modelDir, normalizedDType); err != nil {
			return nil, err
		} else if ok {
			log.Printf("INFERENCE %s: using GGUF %s for dtype=%q", modelName, ggufPath, normalizedDType)
			mmproj, err := resolveMMProj()
			if err != nil {
				return nil, err
			}
			if embedding {
				return newLlamaEmbeddingEngine(ggufPath, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, mmproj)
			}
			return newLlamaSpeculativeEngine(ggufPath, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, speculative, mmproj)
		}
		if convert.HasConvertibleHFWeights(modelDir) {
			if err := ensureConvertibleHFArchitecture(modelDir); err != nil {
				return nil, err
			}
			log.Printf("INFERENCE %s: HuggingFace weights detected; converting to GGUF dtype=%q", modelName, normalizedDType)
			ggufPath, err := convertSafeTensors(modelDir, progress, normalizedDType)
			if err != nil {
				return nil, fmt.Errorf("auto-converting SafeTensors to GGUF: %w", err)
			}
			return startConverted(ggufPath)
		}
		// Falling through would serve whichever GGUF is left and ignore the
		// requested dtype, which the removed SafeTensors could have produced.
		if convert.SourceWeightsRemoved(modelDir) {
			return nil, fmt.Errorf("model %s has no %s GGUF: %w", modelName, normalizedDType, convert.ErrSourceWeightsRemoved)
		}
	}

	modelFile, format, err := model.FindModelFile(modelDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("finding model file: %w", err)
		}
		if !convert.NeedsConversion(modelDir) {
			return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
		}
		format = model.FormatSafeTensors
	}

	switch format {
	case model.FormatGGUF:
		log.Printf("INFERENCE %s: using GGUF %s", modelName, modelFile)
		mmproj, err := resolveMMProj()
		if err != nil {
			return nil, err
		}
		if embedding {
			return newLlamaEmbeddingEngine(modelFile, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, mmproj)
		}
		return newLlamaSpeculativeEngine(modelFile, lm.FullName(), verbose, progress, numCtx, numParallel, nGPULayers, cacheTypeK, cacheTypeV, speculative, mmproj)

	case model.FormatSafeTensors, model.FormatPyTorch:
		if err := ensureConvertibleHFArchitecture(modelDir); err != nil {
			return nil, err
		}
		log.Printf("INFERENCE %s: HuggingFace weights detected; converting to GGUF dtype=%q", modelName, normalizedDType)
		ggufPath, err := convertSafeTensors(modelDir, progress, normalizedDType)
		if err != nil {
			return nil, fmt.Errorf("auto-converting SafeTensors to GGUF: %w", err)
		}
		return startConverted(ggufPath)

	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedFormat, format)
	}
}

func ensureConvertibleHFArchitecture(modelDir string) error {
	arch, ok, err := readHFArchitecture(modelDir)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	// readHFArchitecture reports a decision checkpoint with the complete
	// layout as DecisionCheckpointArchitecture, so its root architecture
	// here means the encoder or head config is missing.
	if _, supported := convert.SupportedHFArchitecture(arch); supported && !convert.IsDecisionCheckpointRootArchitecture(arch) {
		return nil
	}
	log.Printf("CONVERT: unsupported HuggingFace architecture %q in %s", arch, modelDir)
	return fmt.Errorf("%w: HuggingFace architecture %q is not supported by bundled llama.cpp GGUF converter", ErrUnsupportedFormat, arch)
}

func readHFArchitecture(modelDir string) (string, bool, error) {
	if convert.IsDecisionCheckpoint(modelDir) {
		return convert.DecisionCheckpointArchitecture, true, nil
	}
	data, err := os.ReadFile(filepath.Join(modelDir, "config.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading HuggingFace config: %w", err)
	}
	var cfg struct {
		Architectures []string `json:"architectures"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", false, fmt.Errorf("parsing HuggingFace config: %w", err)
	}
	for _, arch := range cfg.Architectures {
		if arch = strings.TrimSpace(arch); arch != "" {
			return arch, true, nil
		}
	}
	return "", false, nil
}

func convertSafeTensors(modelDir string, progress ConvertProgressFunc, dtype string) (string, error) {
	if ggufPath, ok, err := convert.FindGGUFForDType(modelDir, dtype); err != nil {
		return "", err
	} else if ok {
		log.Printf("CONVERT: reusing existing GGUF %s", ggufPath)
		return ggufPath, nil
	}

	var progressFn convert.ProgressFunc
	if progress != nil {
		progressFn = convert.ProgressFunc(progress)
	}

	log.Printf("CONVERT: starting SafeTensors to GGUF model_dir=%s dtype=%q", modelDir, dtype)
	path, err := convert.Convert(modelDir, progressFn, dtype)
	if err != nil {
		log.Printf("CONVERT: failed model_dir=%s dtype=%q: %v", modelDir, dtype, err)
		return "", err
	}
	log.Printf("CONVERT: complete output=%s", path)
	return path, nil
}

// removeConvertedSourceWeights deletes the SafeTensors a loaded GGUF was
// converted from and rewrites the manifest to list the GGUF instead. It runs
// in the background because refreshing the manifest hashes the new GGUF.
func removeConvertedSourceWeights(modelDir string) {
	removed, freed, err := convert.RemoveConvertedSourceWeights(modelDir)
	if err != nil {
		log.Printf("warning: could not remove converted SafeTensors in %s: %v", modelDir, err)
	}
	if len(removed) == 0 {
		return
	}
	log.Printf("CONVERT: removed %d converted SafeTensors file(s) from %s, freed %d bytes", len(removed), modelDir, freed)
	if err := model.RefreshManifestFiles(modelDir); err != nil {
		log.Printf("warning: could not refresh manifest in %s: %v", modelDir, err)
	}
}

func removeConvertedGGUFIfInvalid(ggufPath string, err error) {
	if !shouldRemoveConvertedGGUF(err) {
		log.Printf("keeping converted GGUF after llama-server load failure: %s", ggufPath)
		return
	}
	log.Printf("removing invalid converted GGUF: %s", ggufPath)
	if removeErr := os.Remove(ggufPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		log.Printf("warning: could not remove invalid converted GGUF %s: %v", ggufPath, removeErr)
	}
}

func shouldRemoveConvertedGGUF(err error) bool {
	if err == nil {
		return false
	}

	lower := strings.ToLower(err.Error())

	// Runtime/resource failures should keep the converted file so retries do not
	// pay the conversion cost again.
	keepMarkers := []string{
		"out of memory",
		"cudaMalloc failed",
		"hipmalloc failed",
		"failed to fit params to free device memory",
		"unable to allocate",
		"no such device",
		"device busy",
		"insufficient memory",
		"timeout waiting for llama-server",
		"address already in use",
	}
	for _, marker := range keepMarkers {
		if strings.Contains(lower, strings.ToLower(marker)) {
			return false
		}
	}

	// Only clean up when the failure looks like the GGUF itself is invalid or
	// incomplete, so the next attempt can reconvert a fresh copy.
	removeMarkers := []string{
		"invalid magic characters",
		"invalid gguf",
		"failed to read magic",
		"failed to load model",
		"unknown model architecture",
		"unknown model arch",
		"unknown tensor type",
		"tensor data is not within file bounds",
		"failed to open gguf",
		"gguf file is",
		"not a gguf file",
		"corrupt",
		"truncated",
	}
	for _, marker := range removeMarkers {
		if strings.Contains(lower, strings.ToLower(marker)) {
			return true
		}
	}

	return false
}
