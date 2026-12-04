package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/correlation"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

// POST /v1/chat/completions -- OpenAI-compatible chat completions
func (s *Server) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	req, err := decodeOpenAIChatRequest(r.Body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body")
		return
	}
	if req.Model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	source, err := effectiveRequestSource(r.Context(), req.Source)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	req.Source = source

	opts := inference.DefaultOptions()
	requestedNumCtx := 0
	requestedNumParallel := 0
	requestedNGPULayers := -1
	requestedCacheTypeK := ""
	requestedCacheTypeV := ""
	requestedDType := ""
	if req.Temperature != nil {
		opts.Temperature = *req.Temperature
	}
	if req.TopP != nil {
		opts.TopP = *req.TopP
	}
	if req.MaxTokens != nil {
		opts.MaxTokens = *req.MaxTokens
	} else if req.MaxCompletionTokens != nil {
		opts.MaxTokens = *req.MaxCompletionTokens
	}
	if req.NumCtx != nil && *req.NumCtx > 0 {
		opts.NumCtx = *req.NumCtx
		requestedNumCtx = *req.NumCtx
	}
	if req.NumParallel != nil && *req.NumParallel > 0 {
		requestedNumParallel = *req.NumParallel
	}
	if req.NGPULayers != nil {
		requestedNGPULayers = *req.NGPULayers
	}
	if req.CacheTypeK != nil {
		requestedCacheTypeK = *req.CacheTypeK
	}
	if req.CacheTypeV != nil {
		requestedCacheTypeV = *req.CacheTypeV
	}
	if req.DType != nil {
		requestedDType = *req.DType
	}
	if req.Seed != nil {
		opts.Seed = *req.Seed
	}
	if len(req.Stop) > 0 {
		opts.Stop = []string(req.Stop)
	}
	if requestDisablesThinking(r) {
		opts.DisableThinking = true
	}

	eng, err := s.getChatEngine(r.Context(), req.Model, req.Source, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
	if err != nil {
		if inference.HTTPStatusCode(err) != 0 {
			writeOpenAIInferenceError(w, err)
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "model_not_found", err.Error())
		return
	}
	defer s.touchEngine(req.Model)

	stream := openAIStreamEnabled(req.Stream, s.cfg.OpenAIStreamDefault)
	if openAIChatRequestHasToolFeatures(req) {
		if reason, refused := toolCallingRefusal(eng); refused {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", reason)
			return
		}
		s.handleOpenAIChatCompletionsWithTools(w, r, req, eng, opts, stream, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
		return
	}
	if proxy, ok := eng.(inference.ChatCompletionProxier); ok {
		s.handleOpenAIChatCompletionsProxy(w, r, req, eng, proxy, opts, stream, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
		return
	}

	// Fallback for engines that do not implement ChatCompletionProxier.
	// All real engines (llama, openai, remote, providerPool) currently
	// implement it, so this branch is only reached by non-proxier fakes.
	var reportedIn, reportedOut int64
	opts.OnUsage = func(promptTokens, completionTokens int64) {
		if promptTokens > 0 {
			reportedIn = promptTokens
		}
		if completionTokens > 0 {
			reportedOut = completionTokens
		}
	}

	var messages []inference.Message
	for _, m := range req.Messages {
		messages = append(messages, inference.Message{Role: m.Role, Content: m.Content, ReasoningContent: m.ReasoningContent})
	}
	inputTokens := countMessageTokens(req.Messages)

	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	created := time.Now().Unix()

	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		var full strings.Builder
		onToken := func(token string) {
			full.WriteString(token)
			chunk := api.OpenAIChatResponse{
				ID:      id,
				Object:  "chat.completion.chunk",
				Created: created,
				Model:   req.Model,
				Choices: []api.OpenAIChoice{{
					Index: 0,
					Delta: &api.Message{Role: "assistant", Content: token},
				}},
			}
			writeSSE(w, chunk)
		}

		_, err := eng.Chat(r.Context(), messages, opts, onToken)
		if err != nil {
			writeSSE(w, apiErrorResponse{Error: err.Error(), ErrorCode: openAIInferenceStatus(err)})
			return
		}
		s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(full.String()))

		stop := "stop"
		writeSSE(w, api.OpenAIChatResponse{
			ID:      id,
			Object:  "chat.completion.chunk",
			Created: created,
			Model:   req.Model,
			Choices: []api.OpenAIChoice{{
				Index:        0,
				Delta:        &api.Message{Role: "assistant", Content: ""},
				FinishReason: &stop,
			}},
		})
		fmt.Fprintf(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	} else {
		response, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
			func(engine inference.Engine) (string, error) {
				return engine.Chat(r.Context(), messages, opts, nil)
			},
			func() (inference.Engine, error) {
				return s.getChatEngine(r.Context(), req.Model, req.Source, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
			},
		)
		if err != nil {
			writeOpenAIInferenceError(w, err)
			return
		}
		s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(response))

		stop := "stop"
		writeJSON(w, http.StatusOK, api.OpenAIChatResponse{
			ID:      id,
			Object:  "chat.completion",
			Created: created,
			Model:   req.Model,
			Choices: []api.OpenAIChoice{{
				Index:        0,
				Message:      &api.Message{Role: "assistant", Content: response},
				FinishReason: &stop,
			}},
		})
	}
}

func (s *Server) handleOpenAIChatCompletionsProxy(
	w http.ResponseWriter,
	r *http.Request,
	req api.OpenAIChatRequest,
	eng inference.Engine,
	proxy inference.ChatCompletionProxier,
	opts inference.Options,
	stream bool,
	requestedNumCtx, requestedNumParallel, requestedNGPULayers int,
	requestedCacheTypeK, requestedCacheTypeV, requestedDType string,
) {
	reqBody, err := openAIChatRequestToProxyBody(req, opts, stream)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	resp, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (*http.Response, error) {
			proxyEngine, ok := engine.(inference.ChatCompletionProxier)
			if !ok {
				return nil, fmt.Errorf("selected model backend does not support chat completions proxying")
			}
			return proxyEngine.ChatCompletion(r.Context(), reqBody)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
		},
	)
	if err != nil {
		writeOpenAIInferenceError(w, err)
		return
	}
	defer resp.Body.Close()
	usageSource := requestPoolUsageSource(req.Source, resp)
	usagePool := requestPoolUsageMetadata(req.Model, req.Source, resp)
	if capturedSource, capturedPool := providerPoolUsageCaptureFromContext(r.Context()).get(); capturedPool != nil {
		usageSource = capturedSource
		usagePool = capturedPool
	}

	if stream {
		copyOpenAIProxyHeaders(w.Header(), resp, true)
		w.WriteHeader(http.StatusOK)

		capture := &streamUsageCapture{}
		reader := io.TeeReader(resp.Body, capture)
		var copyErr error
		if isPublishedGatewayRequest(r) {
			copyErr = copyGatewayModelStream(openAIStreamWriter{ResponseWriter: w}, reader, req.Model)
		} else {
			_, copyErr = io.Copy(openAIStreamWriter{ResponseWriter: w}, reader)
		}
		if copyErr != nil && r.Context().Err() == nil {
			logOpenAIChatDiagnostic(r, req.Model, usageSource, true, "upstream stream failed: %v", copyErr)
			writeSSE(w, openAIErrorPayload(http.StatusBadGateway, "server_error", "upstream stream interrupted: "+copyErr.Error()))
			fmt.Fprintf(w, "data: [DONE]\n\n")
		}
		inputTokens, outputTokens := countMessageTokens(req.Messages), 0
		if capturedInput, capturedOutput, ok := capture.usage(); ok {
			if capturedInput > 0 {
				inputTokens = capturedInput
			}
			if capturedOutput > 0 {
				outputTokens = capturedOutput
			} else {
				outputTokens = estimateAnthropicTokens(extractOpenAIStreamContent(capture.tail))
			}
			if capturedInput <= 0 || capturedOutput <= 0 {
				r = markUsageEstimated(r)
			}
		} else {
			outputTokens = estimateAnthropicTokens(extractOpenAIStreamContent(capture.tail))
			r = markUsageEstimated(r)
		}
		s.recordAPIUsageWithPool(r, req.Model, usageSource, inputTokens, outputTokens, usagePool)
	} else {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			logOpenAIChatDiagnostic(r, req.Model, usageSource, false, "reading upstream response body failed: %v", err)
			writeOpenAIError(w, http.StatusBadGateway, "server_error", "reading upstream response failed")
			return
		}
		openAIResp, statusErr, errMsg := validateOpenAINonStreamResponse(body)
		if statusErr != 0 {
			logOpenAIChatDiagnostic(r, req.Model, usageSource, false, "invalid upstream non-stream response (%d): %s preview=%q", statusErr, errMsg, truncateForLog(body, 256))
			writeOpenAIError(w, statusErr, openAIErrorTypeForStatus(statusErr), errMsg)
			return
		}
		inputTokens, outputTokens := openAIUsageTokens(openAIResp)
		if inputTokens == 0 {
			inputTokens = countMessageTokens(req.Messages)
			r = markUsageEstimated(r)
		}
		if outputTokens == 0 && openAIResp.Usage.CompletionTokens == 0 {
			outputTokens = estimateOpenAIOutputTokens(openAIResp)
			r = markUsageEstimated(r)
		}
		s.recordAPIUsageWithPool(r, req.Model, usageSource, inputTokens, outputTokens, usagePool)
		if isPublishedGatewayRequest(r) {
			body = rewriteResponseModel(body, req.Model)
		}
		copyOpenAIProxyHeaders(w.Header(), resp, false)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func openAIStreamEnabled(requested *bool, defaultEnabled bool) bool {
	if requested != nil {
		return *requested
	}
	return defaultEnabled
}

type openAIStreamWriter struct {
	http.ResponseWriter
}

func (w openAIStreamWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	return n, err
}

func openAIChatRequestHasToolFeatures(req api.OpenAIChatRequest) bool {
	return len(req.Functions) > 0 || req.FunctionCall != nil || hasChatToolFeatures(req.Messages, req.Tools)
}

// openAINormalizedTools returns the request's tool declarations in the modern
// tools shape, mapping the legacy functions/function_call fields when the
// modern ones are absent. Legacy clients are common in agent tooling, and a
// backend that only understands tools would otherwise see no tool definitions.
func openAINormalizedTools(req api.OpenAIChatRequest) ([]api.Tool, interface{}) {
	if len(req.Tools) > 0 {
		choice := req.ToolChoice
		if choice == nil {
			choice = legacyFunctionCallChoice(req.FunctionCall)
		}
		return req.Tools, choice
	}
	if len(req.Functions) == 0 {
		return nil, nil
	}
	tools := make([]api.Tool, 0, len(req.Functions))
	for _, function := range req.Functions {
		tools = append(tools, api.Tool{
			Type: "function",
			Function: api.ToolFunction{
				Name:        function.Name,
				Description: function.Description,
				Parameters:  function.Parameters,
			},
		})
	}
	choice := req.ToolChoice
	if choice == nil {
		choice = legacyFunctionCallChoice(req.FunctionCall)
	}
	return tools, choice
}

func openAIRequestTools(req api.OpenAIChatRequest) []api.Tool {
	tools, _ := openAINormalizedTools(req)
	return tools
}

func legacyFunctionCallChoice(value interface{}) interface{} {
	switch v := value.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "auto", "none":
			return strings.ToLower(strings.TrimSpace(v))
		}
	case map[string]interface{}:
		if name, _ := v["name"].(string); strings.TrimSpace(name) != "" {
			return map[string]interface{}{
				"type":     "function",
				"function": map[string]interface{}{"name": strings.TrimSpace(name)},
			}
		}
	}
	return nil
}

func (s *Server) handleOpenAIChatCompletionsWithTools(
	w http.ResponseWriter,
	r *http.Request,
	req api.OpenAIChatRequest,
	eng inference.Engine,
	opts inference.Options,
	stream bool,
	requestedNumCtx, requestedNumParallel, requestedNGPULayers int,
	requestedCacheTypeK, requestedCacheTypeV, requestedDType string,
) {
	proxy, ok := eng.(inference.ChatCompletionProxier)
	if !ok {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "selected model backend does not support tool calling")
		return
	}

	// Cloud and third-party OpenAI-compatible backends emit standard
	// streaming tool-call deltas, so proxy the SSE stream directly instead
	// of aggregating the full completion first (which would break streaming
	// for tool-using clients such as coding agents). Local llama backends
	// keep the aggregate-and-normalize path because they may return tool
	// calls as plain text that needs synthesis.
	if stream && inference.SupportsNativeToolStreaming(eng) {
		s.handleOpenAIChatCompletionsProxy(w, r, req, eng, proxy, opts, stream, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
		return
	}

	reqBody, err := openAIChatRequestToProxyBody(req, opts, false)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	resp, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (*http.Response, error) {
			proxyEngine, ok := engine.(inference.ChatCompletionProxier)
			if !ok {
				return nil, fmt.Errorf("selected model backend does not support tool calling")
			}
			return proxyEngine.ChatCompletion(r.Context(), reqBody)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, requestedNumCtx, requestedNumParallel, requestedNGPULayers, requestedCacheTypeK, requestedCacheTypeV, requestedDType)
		},
	)
	if err != nil {
		logOpenAIChatDiagnostic(r, req.Model, req.Source, stream, "tool chat completion failed: %v", err)
		writeOpenAIInferenceError(w, err)
		return
	}
	defer resp.Body.Close()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		logOpenAIChatDiagnostic(r, req.Model, req.Source, stream, "reading upstream tool response failed: %v", err)
		writeOpenAIError(w, http.StatusBadGateway, "server_error", "reading upstream tool response failed")
		return
	}
	openAIResp, statusErr, errMsg := validateOpenAINonStreamResponse(rawBody)
	if statusErr != 0 {
		logOpenAIChatDiagnostic(r, req.Model, req.Source, stream, "invalid upstream tool response (%d): %s preview=%q", statusErr, errMsg, truncateForLog(rawBody, 256))
		writeOpenAIError(w, statusErr, openAIErrorTypeForStatus(statusErr), errMsg)
		return
	}

	openAIResp = normalizeOpenAIToolResponse(openAIResp, openAIRequestTools(req))
	if openAIResp.ID == "" {
		openAIResp.ID = fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	}
	if openAIResp.Object == "" {
		openAIResp.Object = "chat.completion"
	}
	if openAIResp.Created == 0 {
		openAIResp.Created = time.Now().Unix()
	}
	if openAIResp.Model == "" {
		openAIResp.Model = req.Model
	}
	inputTokens, outputTokens := openAIUsageTokens(openAIResp)
	if inputTokens == 0 {
		inputTokens = countMessageTokens(req.Messages)
		r = markUsageEstimated(r)
	}
	if outputTokens == 0 && openAIResp.Usage.CompletionTokens == 0 {
		outputTokens = estimateOpenAIOutputTokens(openAIResp)
		r = markUsageEstimated(r)
	}
	s.recordAPIUsage(r, req.Model, req.Source, inputTokens, outputTokens)

	if !stream {
		writeJSON(w, http.StatusOK, openAIResp)
		return
	}

	if len(openAIResp.Choices) == 0 {
		logOpenAIChatDiagnostic(r, req.Model, req.Source, true, "upstream tool response had no choices")
		writeOpenAIError(w, http.StatusBadGateway, "server_error", "no choices in tool response")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	choice := openAIResp.Choices[0]
	if choice.Message != nil && shouldEmitToolChunk(choice.Message) {
		delta := *choice.Message
		if len(delta.ToolCalls) > 0 {
			indexed := make([]api.ToolCall, len(delta.ToolCalls))
			for i, call := range delta.ToolCalls {
				if call.Index == nil {
					call.Index = intPtrValue(i)
				}
				indexed[i] = call
			}
			delta.ToolCalls = indexed
		}
		writeSSE(w, api.OpenAIChatResponse{
			ID:      openAIResp.ID,
			Object:  "chat.completion.chunk",
			Created: openAIResp.Created,
			Model:   openAIResp.Model,
			Choices: []api.OpenAIChoice{{
				Index: choice.Index,
				Delta: &delta,
			}},
		})
	}

	finishReason := openAIChoiceFinishReason(choice)
	writeSSE(w, api.OpenAIChatResponse{
		ID:      openAIResp.ID,
		Object:  "chat.completion.chunk",
		Created: openAIResp.Created,
		Model:   openAIResp.Model,
		Choices: []api.OpenAIChoice{{
			Index:        choice.Index,
			Delta:        &api.Message{Role: "assistant", Content: ""},
			FinishReason: &finishReason,
		}},
	})
	if openAIStreamIncludesUsage(req.StreamOptions) &&
		(openAIResp.Usage.PromptTokens > 0 || openAIResp.Usage.CompletionTokens > 0 || openAIResp.Usage.TotalTokens > 0) {
		writeSSE(w, api.OpenAIChatResponse{
			ID:      openAIResp.ID,
			Object:  "chat.completion.chunk",
			Created: openAIResp.Created,
			Model:   openAIResp.Model,
			Choices: []api.OpenAIChoice{},
			Usage:   openAIResp.Usage,
		})
	}
	fmt.Fprintf(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// maxOpenAITopLogprobs matches the OpenAI Chat Completions limit.
const maxOpenAITopLogprobs = 20

var openAIChatKnownFields = map[string]struct{}{
	"model":                 {},
	"source":                {},
	"messages":              {},
	"tools":                 {},
	"tool_choice":           {},
	"parallel_tool_calls":   {},
	"functions":             {},
	"function_call":         {},
	"chat_template_kwargs":  {},
	"stream_options":        {},
	"stream":                {},
	"temperature":           {},
	"top_p":                 {},
	"max_tokens":            {},
	"max_completion_tokens": {},
	"reasoning_effort":      {},
	"thinking":              {},
	"enable_thinking":       {},
	"presence_penalty":      {},
	"frequency_penalty":     {},
	"n":                     {},
	"user":                  {},
	"store":                 {},
	"metadata":              {},
	"service_tier":          {},
	"modalities":            {},
	"audio":                 {},
	"prediction":            {},
	"web_search_options":    {},
	"num_ctx":               {},
	"num_parallel":          {},
	"n_gpu_layers":          {},
	"cache_type_k":          {},
	"cache_type_v":          {},
	"dtype":                 {},
	"seed":                  {},
	"stop":                  {},
	"logprobs":              {},
	"top_logprobs":          {},
	"logit_bias":            {},
	"response_format":       {},
}

// openAIChatBlockedExtraFields are internal runtime, routing, slot-pinning, or
// credential keys that must never be forwarded from untrusted callers into
// downstream inference requests.
var openAIChatBlockedExtraFields = map[string]struct{}{
	"source":        {},
	"num_ctx":       {},
	"num_parallel":  {},
	"n_gpu_layers":  {},
	"cache_type_k":  {},
	"cache_type_v":  {},
	"dtype":         {},
	"id_slot":       {},
	"slot_id":       {},
	"lora":          {},
	"loras":         {},
	"model_path":    {},
	"api_key":       {},
	"authorization": {},
	"base_url":      {},
	"endpoint":      {},
	"url":           {},
}

func decodeOpenAIChatRequest(body io.Reader) (api.OpenAIChatRequest, error) {
	var req api.OpenAIChatRequest
	raw, err := io.ReadAll(body)
	if err != nil {
		return req, err
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return req, fmt.Errorf("request body must be a JSON object")
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, err
	}
	for key, rawVal := range rawMap {
		if _, known := openAIChatKnownFields[key]; known {
			continue
		}
		if _, blocked := openAIChatBlockedExtraFields[strings.ToLower(strings.TrimSpace(key))]; blocked {
			continue
		}
		var val interface{}
		if err := json.Unmarshal(rawVal, &val); err != nil {
			continue
		}
		if req.Extra == nil {
			req.Extra = make(map[string]interface{})
		}
		req.Extra[key] = val
	}
	return req, nil
}

func openAIChatRequestToProxyBody(req api.OpenAIChatRequest, opts inference.Options, stream bool) (map[string]interface{}, error) {
	messages, err := ollamaMessagesToOpenAI(req.Messages, req.Tools)
	if err != nil {
		return nil, err
	}

	body := make(map[string]interface{}, len(req.Extra)+12)
	for key, value := range req.Extra {
		if _, blocked := openAIChatBlockedExtraFields[strings.ToLower(strings.TrimSpace(key))]; blocked {
			continue
		}
		body[key] = value
	}
	body["model"] = req.Model
	body["messages"] = messages
	body["stream"] = stream

	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if stream {
		streamOptions := map[string]interface{}{"include_usage": true}
		for key, value := range req.StreamOptions {
			streamOptions[key] = value
		}
		body["stream_options"] = streamOptions
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		body["max_tokens"] = *req.MaxTokens
	} else if req.MaxCompletionTokens == nil && opts.MaxTokens > 0 {
		body["max_tokens"] = opts.MaxTokens
	}
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		body["max_completion_tokens"] = *req.MaxCompletionTokens
	}
	if req.ReasoningEffort != nil && strings.TrimSpace(*req.ReasoningEffort) != "" {
		body["reasoning_effort"] = strings.TrimSpace(*req.ReasoningEffort)
	}
	if req.Thinking != nil {
		body["thinking"] = req.Thinking
	}
	if req.EnableThinking != nil {
		body["enable_thinking"] = *req.EnableThinking
	}
	if req.PresencePenalty != nil {
		body["presence_penalty"] = *req.PresencePenalty
	}
	if req.FrequencyPenalty != nil {
		body["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.N != nil {
		body["n"] = *req.N
	}
	if req.User != nil && *req.User != "" {
		body["user"] = *req.User
	}
	if req.Store != nil {
		body["store"] = *req.Store
	}
	if len(req.Metadata) > 0 {
		body["metadata"] = req.Metadata
	}
	if req.ServiceTier != nil && strings.TrimSpace(*req.ServiceTier) != "" {
		body["service_tier"] = strings.TrimSpace(*req.ServiceTier)
	}
	if len(req.Modalities) > 0 {
		body["modalities"] = req.Modalities
	}
	if len(req.Audio) > 0 {
		body["audio"] = req.Audio
	}
	if len(req.Prediction) > 0 {
		body["prediction"] = req.Prediction
	}
	if len(req.WebSearchOptions) > 0 {
		body["web_search_options"] = req.WebSearchOptions
	}
	if opts.Seed >= 0 {
		body["seed"] = opts.Seed
	}
	if len(opts.Stop) > 0 {
		body["stop"] = opts.Stop
	}
	tools, toolChoice := openAINormalizedTools(req)
	if len(tools) > 0 {
		body["tools"] = tools
	}
	if toolChoice != nil {
		body["tool_choice"] = toolChoice
	}
	if req.ParallelToolCalls != nil {
		body["parallel_tool_calls"] = *req.ParallelToolCalls
	}
	if len(req.ChatTemplateKwargs) > 0 {
		kwargs := make(map[string]interface{}, len(req.ChatTemplateKwargs))
		for k, v := range req.ChatTemplateKwargs {
			kwargs[k] = v
		}
		body["chat_template_kwargs"] = kwargs
	}
	if req.TopLogprobs != nil {
		if *req.TopLogprobs < 0 || *req.TopLogprobs > maxOpenAITopLogprobs {
			return nil, fmt.Errorf("top_logprobs must be between 0 and %d", maxOpenAITopLogprobs)
		}
		if req.Logprobs == nil || !*req.Logprobs {
			return nil, fmt.Errorf("logprobs must be true when top_logprobs is set")
		}
		body["top_logprobs"] = *req.TopLogprobs
	}
	if req.Logprobs != nil {
		body["logprobs"] = *req.Logprobs
	}
	if len(req.LogitBias) > 0 {
		body["logit_bias"] = req.LogitBias
	}
	if len(req.ResponseFormat) > 0 {
		body["response_format"] = req.ResponseFormat
	}
	if opts.DisableThinking {
		kwargs, _ := body["chat_template_kwargs"].(map[string]interface{})
		if kwargs == nil {
			kwargs = map[string]interface{}{}
			body["chat_template_kwargs"] = kwargs
		}
		kwargs["enable_thinking"] = false
		if req.Thinking == nil && inference.OpenAIModelUsesThinkingTypeDisabled(req.Model) {
			body["thinking"] = map[string]interface{}{"type": "disabled"}
		}
	}
	return body, nil
}

func copyOpenAIProxyHeaders(dst http.Header, resp *http.Response, stream bool) {
	if contentType := strings.TrimSpace(resp.Header.Get("Content-Type")); contentType != "" {
		dst.Set("Content-Type", contentType)
	} else if stream {
		dst.Set("Content-Type", "text/event-stream")
	} else {
		dst.Set("Content-Type", "application/json")
	}
	for _, header := range append([]string{
		providerPoolMemberSourceHeader,
		providerPoolMemberModelHeader,
		providerPoolFallbackCountHeader,
		providerPoolLimitedCountHeader,
	}, clusterNodeHeaders...) {
		if value := strings.TrimSpace(resp.Header.Get(header)); value != "" {
			dst.Set(header, value)
		}
	}
	if stream {
		dst.Set("Cache-Control", "no-cache")
		dst.Set("Connection", "keep-alive")
	}
}

func validateOpenAINonStreamResponse(body []byte) (api.OpenAIChatResponse, int, string) {
	var resp api.OpenAIChatResponse
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return resp, http.StatusBadGateway, "upstream returned empty response body"
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &envelope); err != nil || envelope == nil {
		return resp, http.StatusBadGateway, "upstream returned invalid JSON response"
	}
	if rawErr, hasErr := envelope["error"]; hasErr && len(bytes.TrimSpace(rawErr)) > 0 && !bytes.Equal(bytes.TrimSpace(rawErr), []byte("null")) {
		if _, hasChoices := envelope["choices"]; !hasChoices {
			status := http.StatusBadGateway
			if rawCode, ok := envelope["errorCode"]; ok {
				var code int
				if json.Unmarshal(rawCode, &code) == nil && code >= 400 && code <= 599 {
					status = code
				}
			}
			return resp, status, extractUpstreamOpenAIErrorMessage(rawErr)
		}
	}
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return resp, http.StatusBadGateway, "upstream returned invalid chat completion payload"
	}
	return resp, 0, ""
}

func extractUpstreamOpenAIErrorMessage(rawErr json.RawMessage) string {
	var str string
	if json.Unmarshal(rawErr, &str) == nil && strings.TrimSpace(str) != "" {
		return strings.TrimSpace(str)
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(rawErr, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
		return strings.TrimSpace(obj.Message)
	}
	return "upstream returned an error response"
}

func openAIStreamIncludesUsage(streamOptions map[string]interface{}) bool {
	if streamOptions == nil {
		return true
	}
	if raw, ok := streamOptions["include_usage"]; ok {
		if enabled, ok := raw.(bool); ok {
			return enabled
		}
	}
	return true
}

func openAIErrorTypeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "model_not_found"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "server_error"
	}
}

func logOpenAIChatDiagnostic(r *http.Request, model, source string, stream bool, format string, args ...interface{}) {
	var parts []string
	if vals, ok := correlation.FromContext(r.Context()); ok {
		if vals.RequestID != "" {
			parts = append(parts, "request_id="+vals.RequestID)
		}
		if vals.TraceID != "" {
			parts = append(parts, "trace_id="+vals.TraceID)
		}
	}
	if edgeID, ok := edgeRequestID(r.Context()); ok && edgeID != "" {
		parts = append(parts, "edge_request_id="+edgeID)
	}
	parts = append(parts,
		fmt.Sprintf("model=%q", model),
		fmt.Sprintf("source=%q", source),
		fmt.Sprintf("stream=%t", stream),
	)
	log.Printf("OPENAI_CHAT %s: %s", strings.Join(parts, " "), fmt.Sprintf(format, args...))
}

func truncateForLog(data []byte, limit int) string {
	text := strings.TrimSpace(string(data))
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "...(truncated)"
}

func openAIChoiceFinishReason(choice api.OpenAIChoice) string {
	if choice.FinishReason != nil && *choice.FinishReason != "" {
		return *choice.FinishReason
	}
	if choice.Message != nil && len(choice.Message.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

// GET /v1/models -- OpenAI-compatible model listing
func (s *Server) handleOpenAIModels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")

	models, err := s.listAvailableModelsWithRefresh(r.Context(), requestWantsModelRefresh(r))
	if err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	models = filterModelsByProviderRoute(models, providerRouteSourceFromContext(r.Context()))

	seen := make(map[string]struct{}, len(models))
	data := make([]api.OpenAIModel, 0, len(models)+4)
	for _, item := range models {
		data = appendOpenAIModel(data, seen, item.Model, item.ModifiedAt)
	}

	writeJSON(w, http.StatusOK, api.OpenAIModelList{
		Object: "list",
		Data:   data,
	})
}

func writeOpenAIInferenceError(w http.ResponseWriter, err error) {
	status := openAIInferenceStatus(err)
	errType := openAIErrorTypeForStatus(status)

	payload := openAIErrorPayload(status, errType, inference.HTTPErrorMessage(err))
	addClusterInferenceErrorDetails(payload, err)
	writeJSON(w, status, payload)
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, msg string) {
	writeJSON(w, status, openAIErrorPayload(status, errType, msg))
}

func openAIErrorPayload(status int, errType, msg string) map[string]any {
	return map[string]any{
		"errorCode": status,
		"error": map[string]interface{}{
			"message": msg,
			"type":    errType,
		},
	}
}

func openAIInferenceStatus(err error) int {
	status := inference.HTTPStatusCode(err)
	if status == 0 {
		return http.StatusInternalServerError
	}
	return status
}

func appendOpenAIModel(data []api.OpenAIModel, seen map[string]struct{}, modelID string, createdAt time.Time) []api.OpenAIModel {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return data
	}
	if _, ok := seen[modelID]; ok {
		return data
	}
	seen[modelID] = struct{}{}

	created := int64(0)
	if !createdAt.IsZero() {
		created = createdAt.Unix()
	}

	return append(data, api.OpenAIModel{
		ID:      modelID,
		Object:  "model",
		Created: created,
		OwnedBy: "csghub",
	})
}
