package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

// POST /v1/chat/completions -- OpenAI-compatible chat completions
func (s *Server) handleOpenAIChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req api.OpenAIChatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
	if req.MaxCompletionTokens != nil {
		opts.MaxTokens = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil {
		opts.MaxTokens = *req.MaxTokens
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
		opts.Stop = req.Stop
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

	if contentType := strings.TrimSpace(resp.Header.Get("Content-Type")); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	} else if stream {
		w.Header().Set("Content-Type", "text/event-stream")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	for _, header := range append([]string{
		providerPoolMemberSourceHeader,
		providerPoolMemberModelHeader,
		providerPoolFallbackCountHeader,
		providerPoolLimitedCountHeader,
	}, clusterNodeHeaders...) {
		if value := strings.TrimSpace(resp.Header.Get(header)); value != "" {
			w.Header().Set(header, value)
		}
	}
	if stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
	}
	w.WriteHeader(http.StatusOK)
	if stream {
		capture := &streamUsageCapture{}
		reader := io.TeeReader(resp.Body, capture)
		if isPublishedGatewayRequest(r) {
			_ = copyGatewayModelStream(openAIStreamWriter{ResponseWriter: w}, reader, req.Model)
		} else {
			_, _ = io.Copy(openAIStreamWriter{ResponseWriter: w}, reader)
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
			return
		}
		var openAIResp api.OpenAIChatResponse
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&openAIResp); err == nil {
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
		} else {
			r = markUsageEstimated(r)
			s.recordAPIUsageWithPool(r, req.Model, usageSource, countMessageTokens(req.Messages), 0, usagePool)
		}
		if isPublishedGatewayRequest(r) {
			body = rewriteResponseModel(body, req.Model)
		}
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
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeSSE(w, apiErrorResponse{Error: err.Error(), ErrorCode: openAIInferenceStatus(err)})
			return
		}
		writeOpenAIInferenceError(w, err)
		return
	}
	defer resp.Body.Close()

	var openAIResp api.OpenAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&openAIResp); err != nil {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeSSE(w, apiErrorResponse{Error: "decoding tool response: " + err.Error(), ErrorCode: http.StatusInternalServerError})
			return
		}
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "decoding tool response: "+err.Error())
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

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	if len(openAIResp.Choices) == 0 {
		writeSSE(w, apiErrorResponse{Error: "no choices in tool response", ErrorCode: http.StatusInternalServerError})
		return
	}

	choice := openAIResp.Choices[0]
	if choice.Message != nil && shouldEmitToolChunk(choice.Message) {
		writeSSE(w, api.OpenAIChatResponse{
			ID:      openAIResp.ID,
			Object:  "chat.completion.chunk",
			Created: openAIResp.Created,
			Model:   openAIResp.Model,
			Choices: []api.OpenAIChoice{{
				Index: choice.Index,
				Delta: choice.Message,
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
	fmt.Fprintf(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// maxOpenAITopLogprobs matches the OpenAI Chat Completions limit.
const maxOpenAITopLogprobs = 20

func openAIChatRequestToProxyBody(req api.OpenAIChatRequest, opts inference.Options, stream bool) (map[string]interface{}, error) {
	messages, err := ollamaMessagesToOpenAI(req.Messages, req.Tools)
	if err != nil {
		return nil, err
	}

	body := map[string]interface{}{
		"model":       req.Model,
		"messages":    messages,
		"temperature": opts.Temperature,
		"top_p":       opts.TopP,
		"stream":      stream,
	}
	if stream {
		streamOptions := map[string]interface{}{"include_usage": true}
		for key, value := range req.StreamOptions {
			streamOptions[key] = value
		}
		body["stream_options"] = streamOptions
	}
	if opts.MaxTokens > 0 {
		body["max_tokens"] = opts.MaxTokens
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
		body["chat_template_kwargs"] = req.ChatTemplateKwargs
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
	}
	return body, nil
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

	errType := "server_error"
	switch status {
	case http.StatusBadRequest:
		errType = "invalid_request_error"
	case http.StatusUnauthorized:
		errType = "authentication_error"
	case http.StatusForbidden:
		errType = "permission_error"
	case http.StatusNotFound:
		errType = "model_not_found"
	case http.StatusTooManyRequests:
		errType = "rate_limit_error"
	}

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
