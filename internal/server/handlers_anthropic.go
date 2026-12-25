package server

import (
	"bufio"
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

// POST /v1/messages -- Anthropic-compatible messages API
func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var req api.AnthropicMessageRequest
	if err := unmarshalJSONPreserveNumbers(body, &req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var rawReq map[string]interface{}
	if err := unmarshalJSONPreserveNumbers(body, &rawReq); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Model == "" {
		writeAnthropicError(w, http.StatusBadRequest, "model is required")
		return
	}
	source, err := effectiveRequestSource(r.Context(), req.Source)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Source = source

	opts := inference.DefaultOptions()
	if req.Temperature != nil {
		opts.Temperature = *req.Temperature
	}
	if req.TopP != nil {
		opts.TopP = *req.TopP
	}
	if req.TopK > 0 {
		opts.TopK = int(req.TopK)
	}
	if req.MaxTokens > 0 {
		opts.MaxTokens = req.MaxTokens
	}
	if len(req.StopSequences) > 0 {
		opts.Stop = req.StopSequences
	}

	eng, err := s.getChatEngine(r.Context(), req.Model, req.Source, s.anthropicPreferredNumCtx(req.Model), 0, -1, "", "", "")
	if err != nil {
		writeAnthropicInferenceError(w, err)
		return
	}
	defer s.touchEngine(req.Model)

	inputTokens := countAnthropicRequestTokens(req)
	if inference.PrefersNativeAnthropicMessages(eng) {
		if proxy, ok := eng.(inference.AnthropicMessagesProxier); ok {
			handled, err := s.tryNativeAnthropicMessages(w, r, req, rawReq, proxy, inputTokens)
			if err != nil {
				if !handled {
					writeAnthropicInferenceError(w, err)
				}
				return
			}
			if handled {
				return
			}
		}
	}

	id := fmt.Sprintf("msg_%d", time.Now().UnixNano())
	if anthropicRequestHasToolFeatures(req) {
		s.handleAnthropicMessagesWithTools(w, r, req, eng, opts, inputTokens, id)
		return
	}
	if proxy, ok := eng.(inference.ChatCompletionProxier); ok {
		s.handleAnthropicMessagesProxy(w, r, req, eng, proxy, opts, inputTokens, id)
		return
	}

	// Fallback for engines that do not implement ChatCompletionProxier.
	// All real Engines currently implement it, so this branch is only
	// reached by non-proxier fakes.
	var reportedIn, reportedOut int64
	opts.OnUsage = func(promptTokens, completionTokens int64) {
		if promptTokens > 0 {
			reportedIn = promptTokens
		}
		if completionTokens > 0 {
			reportedOut = completionTokens
		}
	}

	messages := anthropicMessagesToInference(req)

	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		writeAnthropicMessageStart(w, id, req.Model, inputTokens)
		writeAnthropicSSE(w, "content_block_start", map[string]interface{}{
			"type":  "content_block_start",
			"index": 0,
			"content_block": map[string]interface{}{
				"type": "text",
				"text": "",
			},
		})

		var full strings.Builder
		onToken := func(token string) {
			full.WriteString(token)
			writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
				"type":  "content_block_delta",
				"index": 0,
				"delta": map[string]interface{}{
					"type": "text_delta",
					"text": token,
				},
			})
		}

		if _, err := eng.Chat(r.Context(), messages, opts, onToken); err != nil {
			writeAnthropicSSE(w, "error", anthropicErrorPayload(inference.HTTPErrorMessage(err)))
			return
		}

		outputTokens := estimateAnthropicTokens(full.String())
		writeAnthropicSSE(w, "content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": 0,
		})
		writeAnthropicSSE(w, "message_delta", map[string]interface{}{
			"type": "message_delta",
			"delta": map[string]interface{}{
				"stop_reason":   "end_turn",
				"stop_sequence": nil,
			},
			"usage": map[string]interface{}{
				"output_tokens": outputTokens,
			},
		})
		writeAnthropicSSE(w, "message_stop", map[string]interface{}{
			"type": "message_stop",
		})
		s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, outputTokens)
		return
	}

	response, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (string, error) {
			return engine.Chat(r.Context(), messages, opts, nil)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, s.anthropicPreferredNumCtx(req.Model), 0, -1, "", "", "")
		},
	)
	if err != nil {
		writeAnthropicInferenceError(w, err)
		return
	}

	anthropicResp := buildAnthropicMessageResponse(id, req.Model, response, inputTokens)
	s.recordResolvedUsage(r, req.Model, req.Source, reportedIn, reportedOut, inputTokens, estimateAnthropicTokens(response))
	writeJSON(w, http.StatusOK, anthropicResp)
}

func (s *Server) tryNativeAnthropicMessages(
	w http.ResponseWriter,
	r *http.Request,
	req api.AnthropicMessageRequest,
	rawReq map[string]interface{},
	proxy inference.AnthropicMessagesProxier,
	inputTokens int,
) (bool, error) {
	resp, err := proxy.AnthropicMessages(r.Context(), rawReq, r.Header)
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, fmt.Errorf("Anthropic messages upstream returned no response")
	}
	if anthropicNativeFallbackStatus(resp.StatusCode) {
		_ = resp.Body.Close()
		return false, nil
	}
	defer resp.Body.Close()

	copyAnthropicUpstreamHeaders(w.Header(), resp.Header)
	if req.Stream && resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		w.WriteHeader(resp.StatusCode)
		capture := &streamUsageCapture{}
		_, err = io.Copy(openAIStreamWriter{ResponseWriter: w}, io.TeeReader(resp.Body, capture))
		recordInput, recordOutput := inputTokens, 0
		if capturedInput, capturedOutput, ok := capture.anthropicUsage(); ok {
			if capturedInput > 0 {
				recordInput = capturedInput
			}
			if capturedOutput > 0 {
				recordOutput = capturedOutput
			} else {
				recordOutput = estimateAnthropicTokens(extractAnthropicStreamContent(capture.tail))
			}
			if capturedInput <= 0 || capturedOutput <= 0 {
				r = markUsageEstimated(r)
			}
		} else {
			recordOutput = estimateAnthropicTokens(extractAnthropicStreamContent(capture.tail))
			r = markUsageEstimated(r)
		}
		s.recordAPIUsage(r, req.Model, req.Source, recordInput, recordOutput)
		return true, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, fmt.Errorf("reading Anthropic messages response: %w", err)
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, bytes.NewReader(body)); err != nil {
		return true, fmt.Errorf("writing Anthropic messages response: %w", err)
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		var envelope struct {
			Usage   api.AnthropicUsage `json:"usage"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(body, &envelope) == nil {
			recordInput := max(0, envelope.Usage.InputTokens) +
				max(0, envelope.Usage.CacheCreationInputTokens) +
				max(0, envelope.Usage.CacheReadInputTokens)
			if recordInput <= 0 {
				recordInput = inputTokens
				r = markUsageEstimated(r)
			}
			recordOutput := envelope.Usage.OutputTokens
			if recordOutput == 0 {
				var sb strings.Builder
				for _, block := range envelope.Content {
					if block.Type == "text" {
						sb.WriteString(block.Text)
					}
				}
				recordOutput = estimateAnthropicTokens(sb.String())
				r = markUsageEstimated(r)
			}
			s.recordAPIUsage(r, req.Model, req.Source, recordInput, recordOutput)
		}
	}
	return true, nil
}

func anthropicNativeFallbackStatus(status int) bool {
	return status == http.StatusNotFound ||
		status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

func copyAnthropicUpstreamHeaders(dst, src http.Header) {
	for name, values := range src {
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower != "content-type" && lower != "cache-control" &&
			lower != "request-id" && lower != "x-request-id" &&
			lower != "retry-after" &&
			!strings.HasPrefix(lower, "anthropic-") &&
			!strings.HasPrefix(lower, "x-ratelimit-") {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

func (s *Server) handleAnthropicMessagesProxy(
	w http.ResponseWriter,
	r *http.Request,
	req api.AnthropicMessageRequest,
	eng inference.Engine,
	proxy inference.ChatCompletionProxier,
	opts inference.Options,
	inputTokens int,
	id string,
) {
	if req.Stream {
		s.handleAnthropicMessagesProxyStream(w, r, req, eng, opts, inputTokens, id)
		return
	}

	reqBody, err := anthropicRequestToProxyBodyForEngine(req, opts, false, eng)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (*http.Response, error) {
			proxyEngine, ok := engine.(inference.ChatCompletionProxier)
			if !ok {
				return nil, fmt.Errorf("selected model backend does not support Anthropic proxying")
			}
			return proxyEngine.ChatCompletion(r.Context(), reqBody)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, s.anthropicPreferredNumCtx(req.Model), 0, -1, "", "", "")
		},
	)
	if err != nil {
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadFromInferenceError(err))
			return
		}
		writeAnthropicInferenceError(w, err)
		return
	}
	defer resp.Body.Close()
	copyClusterNodeHeaders(w, resp.Header)

	var openAIResp api.OpenAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&openAIResp); err != nil {
		message := "decoding response: " + err.Error()
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadWithStatus(http.StatusInternalServerError, "api_error", message))
			return
		}
		writeAnthropicErrorWithType(w, http.StatusInternalServerError, "api_error", message)
		return
	}
	if openAIResp.Model == "" {
		openAIResp.Model = req.Model
	}

	anthropicResp, err := anthropicMessageResponseFromOpenAI(id, req.Model, openAIResp, inputTokens)
	if err != nil {
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadWithStatus(http.StatusInternalServerError, "api_error", err.Error()))
			return
		}
		writeAnthropicErrorWithType(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}

	if !req.Stream {
		if openAIResp.Usage.PromptTokens == 0 || openAIResp.Usage.CompletionTokens == 0 {
			r = markUsageEstimated(r)
		}
		s.recordAPIUsage(r, req.Model, req.Source, anthropicResp.Usage.InputTokens, anthropicResp.Usage.OutputTokens)
		writeJSON(w, http.StatusOK, anthropicResp)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if openAIResp.Usage.PromptTokens == 0 || openAIResp.Usage.CompletionTokens == 0 {
		r = markUsageEstimated(r)
	}
	s.recordAPIUsage(r, req.Model, req.Source, anthropicResp.Usage.InputTokens, anthropicResp.Usage.OutputTokens)
	writeAnthropicStreamedMessage(w, anthropicResp)
}

func (s *Server) handleAnthropicMessagesProxyStream(
	w http.ResponseWriter,
	r *http.Request,
	req api.AnthropicMessageRequest,
	eng inference.Engine,
	opts inference.Options,
	inputTokens int,
	id string,
) {
	reqBody, err := anthropicRequestToProxyBodyForEngine(req, opts, true, eng)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}

	resp, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (*http.Response, error) {
			proxyEngine, ok := engine.(inference.ChatCompletionProxier)
			if !ok {
				return nil, fmt.Errorf("selected model backend does not support Anthropic proxy streaming")
			}
			return proxyEngine.ChatCompletion(r.Context(), reqBody)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, s.anthropicPreferredNumCtx(req.Model), 0, -1, "", "", "")
		},
	)
	if err != nil {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		writeAnthropicSSE(w, "error", anthropicErrorPayloadFromInferenceError(err))
		return
	}
	defer resp.Body.Close()
	copyClusterNodeHeaders(w, resp.Header)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	writeAnthropicMessageStart(w, id, req.Model, inputTokens)

	reportedIn, reportedOut, estimatedOutput, err := streamOpenAIChatAsAnthropic(w, resp.Body)
	s.recordResolvedUsage(r, req.Model, req.Source, int64(reportedIn), int64(reportedOut), inputTokens, estimatedOutput)
	if err != nil {
		writeAnthropicSSE(w, "error", anthropicErrorPayloadWithStatus(
			http.StatusBadGateway,
			"api_error",
			"reading upstream stream: "+err.Error(),
		))
		return
	}
}

type anthropicStreamToolCall struct {
	id        string
	name      string
	arguments strings.Builder
}

func streamOpenAIChatAsAnthropic(w http.ResponseWriter, body io.Reader) (promptTokens, completionTokens, estimatedOutput int, err error) {
	blockIndex := 0
	openBlock := ""
	finishReason := ""
	sawRefusal := false
	outputTokens := 0
	var outputText strings.Builder
	tools := make(map[int]*anthropicStreamToolCall)
	toolOrder := make([]int, 0)
	toolIndexByID := make(map[string]int)
	nextToolIndex := 0
	lastToolIndex := -1

	nextUnusedToolIndex := func() int {
		for {
			if _, exists := tools[nextToolIndex]; !exists {
				idx := nextToolIndex
				nextToolIndex++
				return idx
			}
			nextToolIndex++
		}
	}

	closeBlock := func() {
		if openBlock == "" {
			return
		}
		writeAnthropicSSE(w, "content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": blockIndex,
		})
		blockIndex++
		openBlock = ""
	}
	openTextBlock := func(kind string) {
		if openBlock == kind {
			return
		}
		closeBlock()
		block := map[string]interface{}{"type": kind}
		switch kind {
		case "thinking":
			block["thinking"] = ""
			block["signature"] = ""
		default:
			block["text"] = ""
		}
		writeAnthropicSSE(w, "content_block_start", map[string]interface{}{
			"type":          "content_block_start",
			"index":         blockIndex,
			"content_block": block,
		})
		openBlock = kind
	}
	writeTextDelta := func(kind, value string) {
		if value == "" {
			return
		}
		openTextBlock(kind)
		delta := map[string]interface{}{"type": "text_delta", "text": value}
		if kind == "thinking" {
			delta = map[string]interface{}{"type": "thinking_delta", "thinking": value}
		}
		writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
			"type":  "content_block_delta",
			"index": blockIndex,
			"delta": delta,
		})
		outputText.WriteString(value)
	}

	err = scanOpenAIChatStream(body, func(chunk api.OpenAIChatResponse) error {
		if chunk.Usage.PromptTokens > 0 {
			promptTokens = chunk.Usage.PromptTokens
		}
		if chunk.Usage.CompletionTokens > 0 {
			completionTokens = chunk.Usage.CompletionTokens
			outputTokens = chunk.Usage.CompletionTokens
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			finishReason = *choice.FinishReason
		}
		if choice.Delta == nil {
			return nil
		}
		delta := choice.Delta
		// Chunks are not trimmed: whitespace can be split across them.
		reasoning := delta.ReasoningContent
		if reasoning == "" {
			reasoning = delta.Thinking
		}
		if reasoning == "" {
			reasoning = delta.Reasoning
		}
		writeTextDelta("thinking", reasoning)
		writeTextDelta("text", anthropicContentText(delta.Content))
		if delta.Refusal != "" {
			if strings.TrimSpace(delta.Refusal) != "" {
				sawRefusal = true
			}
			writeTextDelta("text", delta.Refusal)
		}

		for position, call := range delta.ToolCalls {
			var index int
			switch {
			case call.Index != nil:
				index = *call.Index
			case call.ID != "":
				if existing, ok := toolIndexByID[call.ID]; ok {
					index = existing
				} else {
					index = nextUnusedToolIndex()
				}
			case len(delta.ToolCalls) == 1 && lastToolIndex >= 0:
				if call.Function.Name != "" && tools[lastToolIndex].name != "" {
					index = nextUnusedToolIndex()
				} else {
					index = lastToolIndex
				}
			default:
				if existing, ok := tools[position]; ok && call.Function.Name != "" && existing.name != "" {
					index = nextUnusedToolIndex()
				} else {
					index = position
				}
			}
			state, ok := tools[index]
			if !ok {
				state = &anthropicStreamToolCall{}
				tools[index] = state
				toolOrder = append(toolOrder, index)
			}
			lastToolIndex = index
			if call.ID != "" {
				state.id = call.ID
				toolIndexByID[call.ID] = index
			}
			if call.Function.Name != "" {
				state.name = call.Function.Name
			}
			state.arguments.WriteString(openAIToolArgumentsDelta(call.Function.Arguments))
		}
		return nil
	})
	if err != nil {
		estimatedOutput = estimateAnthropicTokens(outputText.String())
		return promptTokens, completionTokens, estimatedOutput, err
	}

	closeBlock()
	for _, toolIndex := range toolOrder {
		call := tools[toolIndex]
		writeAnthropicSSE(w, "content_block_start", map[string]interface{}{
			"type":  "content_block_start",
			"index": blockIndex,
			"content_block": map[string]interface{}{
				"type":  "tool_use",
				"id":    anthropicToolUseID(call.id, 0, toolIndex),
				"name":  call.name,
				"input": map[string]interface{}{},
			},
		})
		if arguments := call.arguments.String(); arguments != "" {
			writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
				"type":  "content_block_delta",
				"index": blockIndex,
				"delta": map[string]interface{}{
					"type":         "input_json_delta",
					"partial_json": arguments,
				},
			})
			outputText.WriteString(arguments)
		}
		writeAnthropicSSE(w, "content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": blockIndex,
		})
		blockIndex++
	}

	stopReason := "end_turn"
	switch finishReason {
	case "length":
		stopReason = "max_tokens"
	case "tool_calls":
		stopReason = "tool_use"
	case "content_filter":
		// content_filter can carry a partial tool call, so it is matched before
		// tool_use: clients would execute the truncated arguments.
		stopReason = "refusal"
	default:
		if sawRefusal {
			stopReason = "refusal"
		} else if len(toolOrder) > 0 {
			stopReason = "tool_use"
		}
	}
	if outputTokens == 0 {
		estimatedOutput = estimateAnthropicTokens(outputText.String())
		outputTokens = estimatedOutput
	}
	writeAnthropicSSE(w, "message_delta", map[string]interface{}{
		"type": "message_delta",
		"delta": map[string]interface{}{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": map[string]interface{}{
			"output_tokens": outputTokens,
		},
	})
	writeAnthropicSSE(w, "message_stop", map[string]interface{}{
		"type": "message_stop",
	})
	return promptTokens, completionTokens, estimatedOutput, nil
}

func scanOpenAIChatStream(body io.Reader, onChunk func(api.OpenAIChatResponse) error) error {
	_, err := scanOpenAIChatStreamWithDone(body, onChunk)
	return err
}

func scanOpenAIChatStreamWithDone(body io.Reader, onChunk func(api.OpenAIChatResponse) error) (bool, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	dataLines := make([]string, 0, 1)

	dispatch := func() (bool, error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		data := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if data == "" {
			return false, nil
		}
		if data == "[DONE]" {
			return true, nil
		}
		var envelope struct {
			api.OpenAIChatResponse
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			return false, fmt.Errorf("decoding OpenAI stream chunk: %w", err)
		}
		if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
			return false, fmt.Errorf("upstream error: %s", strings.TrimSpace(string(envelope.Error)))
		}
		return false, onChunk(envelope.OpenAIChatResponse)
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			done, err := dispatch()
			if err != nil || done {
				return done, err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return false, err
	}
	return dispatch()
}

func openAIToolArgumentsDelta(value interface{}) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return ""
		}
		return string(data)
	}
}

func (s *Server) handleAnthropicMessagesWithTools(
	w http.ResponseWriter,
	r *http.Request,
	req api.AnthropicMessageRequest,
	eng inference.Engine,
	opts inference.Options,
	inputTokens int,
	id string,
) {
	if reason, refused := toolCallingRefusal(eng); refused {
		writeAnthropicErrorWithType(w, http.StatusBadRequest, "invalid_request_error", reason)
		return
	}
	_, ok := eng.(inference.ChatCompletionProxier)
	if !ok {
		writeAnthropicErrorWithType(w, http.StatusBadRequest, "invalid_request_error", "selected model backend does not support tool calling")
		return
	}
	if req.Stream {
		s.handleAnthropicMessagesProxyStream(w, r, req, eng, opts, inputTokens, id)
		return
	}

	reqBody, err := anthropicRequestToProxyBodyForEngine(req, opts, false, eng)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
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
			return s.getChatEngine(r.Context(), req.Model, req.Source, s.anthropicPreferredNumCtx(req.Model), 0, -1, "", "", "")
		},
	)
	if err != nil {
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadFromInferenceError(err))
			return
		}
		writeAnthropicInferenceError(w, err)
		return
	}
	defer resp.Body.Close()

	var openAIResp api.OpenAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&openAIResp); err != nil {
		message := "decoding tool response: " + err.Error()
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadWithStatus(http.StatusInternalServerError, "api_error", message))
			return
		}
		writeAnthropicErrorWithType(w, http.StatusInternalServerError, "api_error", message)
		return
	}

	openAIResp = normalizeOpenAIToolResponse(openAIResp, anthropicToolsToOpenAI(req.Tools))
	if openAIResp.Model == "" {
		openAIResp.Model = req.Model
	}

	anthropicResp, err := anthropicMessageResponseFromOpenAI(id, req.Model, openAIResp, inputTokens)
	if err != nil {
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("Connection", "keep-alive")
			writeAnthropicSSE(w, "error", anthropicErrorPayloadWithStatus(http.StatusInternalServerError, "api_error", err.Error()))
			return
		}
		writeAnthropicErrorWithType(w, http.StatusInternalServerError, "api_error", err.Error())
		return
	}

	if !req.Stream {
		if openAIResp.Usage.PromptTokens == 0 || openAIResp.Usage.CompletionTokens == 0 {
			r = markUsageEstimated(r)
		}
		s.recordAPIUsage(r, req.Model, req.Source, anthropicResp.Usage.InputTokens, anthropicResp.Usage.OutputTokens)
		writeJSON(w, http.StatusOK, anthropicResp)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	if openAIResp.Usage.PromptTokens == 0 || openAIResp.Usage.CompletionTokens == 0 {
		r = markUsageEstimated(r)
	}
	s.recordAPIUsage(r, req.Model, req.Source, anthropicResp.Usage.InputTokens, anthropicResp.Usage.OutputTokens)
	writeAnthropicStreamedMessage(w, anthropicResp)
}

// POST /v1/messages/count_tokens -- Anthropic-compatible token counting
func (s *Server) handleAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	var req api.AnthropicMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, err := effectiveRequestSource(r.Context(), req.Source); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, api.AnthropicCountTokensResponse{
		InputTokens: countAnthropicRequestTokens(req),
	})
}

func buildAnthropicMessageResponse(id, modelID, text string, inputTokens int) api.AnthropicMessageResponse {
	return api.AnthropicMessageResponse{
		ID:   id,
		Type: "message",
		Role: "assistant",
		Content: []api.AnthropicContentBlock{{
			Type: "text",
			Text: text,
		}},
		Model:        modelID,
		StopReason:   "end_turn",
		StopSequence: nil,
		Usage: api.AnthropicUsage{
			InputTokens:  inputTokens,
			OutputTokens: estimateAnthropicTokens(text),
		},
	}
}

func anthropicMessageResponseFromOpenAI(id, modelID string, openAIResp api.OpenAIChatResponse, fallbackInputTokens int) (api.AnthropicMessageResponse, error) {
	if len(openAIResp.Choices) == 0 || openAIResp.Choices[0].Message == nil {
		return api.AnthropicMessageResponse{}, fmt.Errorf("no choices in tool response")
	}

	choice := openAIResp.Choices[0]
	blocks := anthropicContentBlocksFromOpenAIMessage(choice.Message)
	inputTokens := fallbackInputTokens
	if openAIResp.Usage.PromptTokens > 0 {
		inputTokens = openAIResp.Usage.PromptTokens
	}
	outputTokens := openAIResp.Usage.CompletionTokens
	if outputTokens == 0 {
		outputTokens = estimateAnthropicTokens(anthropicContentBlocksText(blocks))
	}

	return api.AnthropicMessageResponse{
		ID:           id,
		Type:         "message",
		Role:         "assistant",
		Content:      blocks,
		Model:        modelID,
		StopReason:   anthropicStopReason(choice),
		StopSequence: nil,
		Usage: api.AnthropicUsage{
			InputTokens:  inputTokens,
			OutputTokens: outputTokens,
		},
	}, nil
}

func anthropicRequestHasToolFeatures(req api.AnthropicMessageRequest) bool {
	if len(req.Tools) > 0 || req.ToolChoice != nil {
		return true
	}
	for _, item := range req.Messages {
		if anthropicMessageHasToolBlocks(item.Content) {
			return true
		}
	}
	return false
}

func anthropicMessageHasToolBlocks(content interface{}) bool {
	switch value := content.(type) {
	case []interface{}:
		for _, item := range value {
			if anthropicMessageHasToolBlocks(item) {
				return true
			}
		}
	case map[string]interface{}:
		switch stringValue(value["type"]) {
		case "tool_use", "tool_result":
			return true
		}
	}
	return false
}

func anthropicMessagesToInference(req api.AnthropicMessageRequest) []inference.Message {
	messages := make([]inference.Message, 0, len(req.Messages)+1)
	if system := anthropicContentText(req.System); system != "" {
		messages = append(messages, inference.Message{Role: "system", Content: system})
	}
	for _, item := range req.Messages {
		text, reasoning := anthropicMessageTextAndReasoning(item.Role, item.Content)
		messages = append(messages, inference.Message{
			Role:             item.Role,
			Content:          text,
			ReasoningContent: reasoning,
		})
	}
	return messages
}

func anthropicRequestToProxyBodyForEngine(req api.AnthropicMessageRequest, opts inference.Options, stream bool, eng inference.Engine) (map[string]interface{}, error) {
	body, err := anthropicRequestToProxyBody(req, opts, stream)
	if err != nil {
		return nil, err
	}
	if !inference.SupportsExtendedSamplingParams(eng) {
		delete(body, "top_k")
	}
	return body, nil
}

func anthropicRequestToProxyBody(req api.AnthropicMessageRequest, opts inference.Options, stream bool) (map[string]interface{}, error) {
	messages, err := anthropicMessagesToOpenAI(req)
	if err != nil {
		return nil, err
	}

	body := map[string]interface{}{
		"model":    req.Model,
		"messages": messages,
		"stream":   stream,
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if req.TopK > 0 {
		body["top_k"] = int(req.TopK)
	}
	if stream {
		body["stream_options"] = map[string]interface{}{"include_usage": true}
	}
	if opts.MaxTokens > 0 {
		body["max_tokens"] = opts.MaxTokens
	}
	if len(opts.Stop) > 0 {
		body["stop"] = opts.Stop
	}
	if tools := anthropicToolsToOpenAI(req.Tools); len(tools) > 0 {
		body["tools"] = tools
		if anthropicDisableParallelToolUse(req.ToolChoice) {
			body["parallel_tool_calls"] = false
		}
	}
	if toolChoice := anthropicToolChoiceToOpenAI(req.ToolChoice); toolChoice != nil {
		body["tool_choice"] = toolChoice
	}
	if format := anthropicOutputFormatToOpenAI(req.OutputConfig); format != nil {
		body["response_format"] = format
	}
	return body, nil
}

// anthropicOutputFormatToOpenAI maps output_config.format to the Chat
// Completions response_format, which requires a schema name that the Anthropic
// request does not carry. A format whose schema is not a JSON object is ignored.
func anthropicOutputFormatToOpenAI(config *api.AnthropicOutputConfig) map[string]interface{} {
	if config == nil || config.Format == nil || config.Format.Type != "json_schema" {
		return nil
	}
	schema, ok := config.Format.Schema.(map[string]interface{})
	if !ok {
		return nil
	}
	return map[string]interface{}{
		"type": "json_schema",
		"json_schema": map[string]interface{}{
			"name":   "response",
			"schema": schema,
		},
	}
}

func anthropicMessagesToOpenAI(req api.AnthropicMessageRequest) ([]map[string]interface{}, error) {
	out := make([]map[string]interface{}, 0, len(req.Messages)+1)
	if system := anthropicContentText(req.System); system != "" {
		out = append(out, map[string]interface{}{
			"role":    "system",
			"content": system,
		})
	}

	pendingToolNames := make(map[string]string)
	for i, item := range req.Messages {
		entries, err := anthropicMessageToOpenAIEntries(item, i, pendingToolNames)
		if err != nil {
			return nil, err
		}
		out = append(out, entries...)
	}
	return out, nil
}

func anthropicMessageToOpenAIEntries(message api.AnthropicMessage, messageIndex int, pendingToolNames map[string]string) ([]map[string]interface{}, error) {
	switch value := message.Content.(type) {
	case nil, string:
		text := anthropicContentText(value)
		if text == "" {
			return nil, nil
		}
		return []map[string]interface{}{{
			"role":    message.Role,
			"content": text,
		}}, nil
	case []interface{}:
		return anthropicContentBlockEntriesToOpenAI(message.Role, value, messageIndex, pendingToolNames)
	case map[string]interface{}:
		return anthropicContentBlockEntriesToOpenAI(message.Role, []interface{}{value}, messageIndex, pendingToolNames)
	default:
		text := anthropicContentText(value)
		if text == "" {
			return nil, nil
		}
		return []map[string]interface{}{{
			"role":    message.Role,
			"content": text,
		}}, nil
	}
}

func anthropicContentBlockEntriesToOpenAI(role string, blocks []interface{}, messageIndex int, pendingToolNames map[string]string) ([]map[string]interface{}, error) {
	entries := make([]map[string]interface{}, 0, len(blocks))
	textParts := make([]string, 0, len(blocks))
	reasoningParts := make([]string, 0)
	assistantToolCalls := make([]map[string]interface{}, 0)
	assistantToolIndex := 0
	// imageParts holds the content parts of a message that carries images;
	// it stays nil for text-only messages, which keep string content.
	var imageParts []interface{}
	var toolImages []interface{}
	textsInParts := 0

	addPendingText := func() {
		for _, text := range textParts[textsInParts:] {
			imageParts = append(imageParts, map[string]interface{}{"type": "text", "text": text})
		}
		textsInParts = len(textParts)
	}
	flushText := func() {
		var content interface{}
		switch {
		case imageParts != nil:
			addPendingText()
			content = imageParts
		case len(textParts) > 0:
			content = strings.Join(textParts, "\n")
		default:
			return
		}
		entries = append(entries, map[string]interface{}{
			"role":    role,
			"content": content,
		})
		textParts, imageParts, textsInParts = nil, nil, 0
	}

	for _, raw := range blocks {
		switch block := raw.(type) {
		case string:
			if strings.TrimSpace(block) != "" {
				textParts = append(textParts, block)
			}
		case map[string]interface{}:
			switch stringValue(block["type"]) {
			case "", "text":
				if text, _ := block["text"].(string); strings.TrimSpace(text) != "" {
					textParts = append(textParts, text)
				}
			case "thinking":
				if thinking, _ := block["thinking"].(string); strings.TrimSpace(thinking) != "" {
					if role == "assistant" {
						reasoningParts = append(reasoningParts, thinking)
					} else {
						textParts = append(textParts, thinking)
					}
				}
			case "image":
				if part := anthropicImagePart(block); part != nil && role != "assistant" {
					addPendingText()
					imageParts = append(imageParts, part)
				}
			case "tool_use":
				if role != "assistant" {
					return nil, fmt.Errorf("tool_use blocks must be sent in assistant messages")
				}
				name := stringValue(block["name"])
				if name == "" {
					return nil, fmt.Errorf("tool_use block is missing name")
				}
				callID := anthropicToolUseID(stringValue(block["id"]), messageIndex, assistantToolIndex)
				assistantToolIndex++
				pendingToolNames[callID] = name
				input := parseToolArguments(block["input"])
				if input == nil {
					input = map[string]interface{}{}
				}
				assistantToolCalls = append(assistantToolCalls, map[string]interface{}{
					"id":   callID,
					"type": "function",
					"function": map[string]interface{}{
						"name":      name,
						"arguments": toolArgumentsJSONString(input),
					},
				})
			case "tool_result":
				flushText()
				toolMsg := map[string]interface{}{
					"role":    "tool",
					"content": anthropicContentText(block["content"]),
				}
				if toolCallID := stringValue(block["tool_use_id"]); toolCallID != "" {
					toolMsg["tool_call_id"] = toolCallID
					if name := pendingToolNames[toolCallID]; name != "" {
						toolMsg["name"] = name
					}
				}
				if name := stringValue(block["name"]); name != "" {
					toolMsg["name"] = name
				}
				entries = append(entries, toolMsg)
				// Tool messages are text-only in the OpenAI format, so images
				// returned by a tool follow in a user message.
				if nested, ok := block["content"].([]interface{}); ok {
					for _, item := range nested {
						if image, ok := item.(map[string]interface{}); ok && stringValue(image["type"]) == "image" {
							if part := anthropicImagePart(image); part != nil {
								toolImages = append(toolImages, part)
							}
						}
					}
				}
			default:
				if text := anthropicContentText(block); text != "" {
					textParts = append(textParts, text)
				}
			}
		default:
			if text := anthropicContentText(block); text != "" {
				textParts = append(textParts, text)
			}
		}
	}

	if role == "assistant" {
		if len(textParts) == 0 && len(reasoningParts) == 0 && len(assistantToolCalls) == 0 {
			return entries, nil
		}
		assistant := map[string]interface{}{"role": "assistant"}
		if len(textParts) > 0 {
			assistant["content"] = strings.Join(textParts, "\n")
		} else {
			assistant["content"] = nil
		}
		if len(assistantToolCalls) > 0 {
			assistant["tool_calls"] = assistantToolCalls
		}
		if len(reasoningParts) > 0 {
			assistant["reasoning_content"] = strings.Join(reasoningParts, "\n")
		}
		entries = append(entries, assistant)
		return entries, nil
	}

	// Added after the loop so that consecutive tool messages stay adjacent.
	if len(toolImages) > 0 {
		imageParts = append(toolImages, imageParts...)
	}
	flushText()
	return entries, nil
}

// anthropicImagePart converts an Anthropic image block with a base64 or url
// source to an OpenAI image_url content part. It returns nil for other sources.
func anthropicImagePart(block map[string]interface{}) map[string]interface{} {
	source, _ := block["source"].(map[string]interface{})
	var url string
	switch stringValue(source["type"]) {
	case "base64":
		mediaType, data := stringValue(source["media_type"]), stringValue(source["data"])
		if mediaType != "" && data != "" {
			url = "data:" + mediaType + ";base64," + data
		}
	case "url":
		url = stringValue(source["url"])
	}
	if url == "" {
		return nil
	}
	return map[string]interface{}{
		"type":      "image_url",
		"image_url": map[string]interface{}{"url": url},
	}
}

func anthropicToolsToOpenAI(tools []api.AnthropicTool) []api.Tool {
	out := make([]api.Tool, 0, len(tools))
	for _, tool := range tools {
		out = append(out, api.Tool{
			Type: "function",
			Function: api.ToolFunction{
				Name:        tool.Name,
				Description: tool.Description,
				Parameters:  tool.InputSchema,
			},
		})
	}
	return out
}

func anthropicToolChoiceToOpenAI(choice interface{}) interface{} {
	switch value := choice.(type) {
	case nil:
		return nil
	case string:
		return anthropicToolChoiceTypeToOpenAI(strings.TrimSpace(value), "")
	case map[string]interface{}:
		return anthropicToolChoiceTypeToOpenAI(stringValue(value["type"]), stringValue(value["name"]))
	default:
		return choice
	}
}

// anthropicDisableParallelToolUse reports whether an Anthropic tool_choice
// object sets disable_parallel_tool_use, which maps to OpenAI's
// parallel_tool_calls=false.
func anthropicDisableParallelToolUse(choice interface{}) bool {
	value, ok := choice.(map[string]interface{})
	if !ok {
		return false
	}
	disabled, _ := value["disable_parallel_tool_use"].(bool)
	return disabled
}

func anthropicToolChoiceTypeToOpenAI(kind, name string) interface{} {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "auto":
		return "auto"
	case "none":
		return "none"
	case "any":
		return "required"
	case "tool":
		if name == "" {
			return "required"
		}
		return map[string]interface{}{
			"type": "function",
			"function": map[string]interface{}{
				"name": name,
			},
		}
	default:
		return nil
	}
}

func countAnthropicRequestTokens(req api.AnthropicMessageRequest) int {
	total := estimateAnthropicTokens(anthropicContentText(req.System))
	for _, item := range req.Messages {
		total += estimateAnthropicTokens(anthropicContentText(item.Content))
	}
	if total == 0 {
		return 1
	}
	return total
}

func estimateAnthropicTokens(text string) int {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0
	}
	cjk, other := 0, 0
	for _, r := range text {
		if isCJKRune(r) {
			cjk++
		} else {
			other++
		}
	}
	// CJK-adjacent scripts (Han, Kana, Hangul, CJK punctuation) tokenize near
	// 0.6 tokens/char on modern BPE tokenizers (Qwen/GLM/DeepSeek); Latin and
	// other scripts stay near 4 chars/token. This is a rough fallback, not a
	// tokenizer model — precision is intentionally limited.
	count := cjk*3/5 + other/4
	if count < 1 {
		count = 1
	}
	return count
}

func isCJKRune(r rune) bool {
	return (r >= 0x3000 && r <= 0x303f) || // CJK Symbols and Punctuation
		(r >= 0x3040 && r <= 0x30ff) || // Hiragana and Katakana
		(r >= 0x3400 && r <= 0x4dbf) || // CJK Extension A
		(r >= 0x4e00 && r <= 0x9fff) || // CJK Unified Ideographs
		(r >= 0xac00 && r <= 0xd7af) || // Hangul Syllables
		(r >= 0xf900 && r <= 0xfaff) || // CJK Compatibility Ideographs
		(r >= 0xfe30 && r <= 0xfe4f) // CJK Compatibility Forms
}

func anthropicContentText(content interface{}) string {
	switch value := content.(type) {
	case nil:
		return ""
	case string:
		return value
	case []interface{}:
		var parts []string
		for _, raw := range value {
			if part := anthropicContentText(raw); part != "" {
				parts = append(parts, part)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]interface{}:
		kind, _ := value["type"].(string)
		switch kind {
		case "text":
			text, _ := value["text"].(string)
			return text
		case "thinking":
			thinking, _ := value["thinking"].(string)
			return thinking
		case "tool_use":
			name, _ := value["name"].(string)
			input := toolArgumentsJSONString(parseToolArguments(value["input"]))
			if strings.TrimSpace(name) == "" {
				return input
			}
			if strings.TrimSpace(input) == "" || input == "{}" {
				return name
			}
			return name + " " + input
		case "tool_result":
			return anthropicContentText(value["content"])
		default:
			if text, ok := value["text"].(string); ok {
				return text
			}
			return anthropicContentText(value["content"])
		}
	default:
		data, err := json.Marshal(value)
		if err != nil {
			return ""
		}
		return string(data)
	}
}

// openAIMessageReasoning returns the reasoning text of a complete
// OpenAI-compatible message. Backends report it either as reasoning_content or
// as reasoning; a blank reasoning_content counts as absent.
func openAIMessageReasoning(msg *api.Message) string {
	if strings.TrimSpace(msg.ReasoningContent) != "" {
		return msg.ReasoningContent
	}
	return msg.Reasoning
}

func anthropicContentBlocksFromOpenAIMessage(msg *api.Message) []api.AnthropicContentBlock {
	blocks := make([]api.AnthropicContentBlock, 0, 2+len(msg.ToolCalls))
	if reasoning := strings.TrimSpace(openAIMessageReasoning(msg)); reasoning != "" {
		blocks = append(blocks, api.AnthropicContentBlock{
			Type:     "thinking",
			Thinking: reasoning,
		})
	}
	if text := contentAsString(msg.Content); strings.TrimSpace(text) != "" {
		blocks = append(blocks, api.AnthropicContentBlock{
			Type: "text",
			Text: text,
		})
	}
	if strings.TrimSpace(msg.Refusal) != "" {
		blocks = append(blocks, api.AnthropicContentBlock{
			Type: "text",
			Text: msg.Refusal,
		})
	}
	for i, call := range msg.ToolCalls {
		callID := call.ID
		if strings.TrimSpace(callID) == "" {
			callID = syntheticToolCallID("", i)
		}
		input := parseToolArguments(call.Function.Arguments)
		if input == nil {
			input = map[string]interface{}{}
		}
		blocks = append(blocks, api.AnthropicContentBlock{
			Type:  "tool_use",
			ID:    callID,
			Name:  call.Function.Name,
			Input: input,
		})
	}
	return blocks
}

func anthropicMessageTextAndReasoning(role string, content interface{}) (string, string) {
	if role != "assistant" {
		return anthropicContentText(content), ""
	}
	switch value := content.(type) {
	case nil:
		return "", ""
	case string:
		return value, ""
	case []interface{}:
		textParts := make([]string, 0, len(value))
		reasoningParts := make([]string, 0)
		for _, raw := range value {
			text, reasoning := anthropicContentPartTextAndReasoning(raw)
			if text != "" {
				textParts = append(textParts, text)
			}
			if reasoning != "" {
				reasoningParts = append(reasoningParts, reasoning)
			}
		}
		return strings.Join(textParts, "\n"), strings.Join(reasoningParts, "\n")
	case map[string]interface{}:
		return anthropicContentPartTextAndReasoning(value)
	default:
		return anthropicContentText(value), ""
	}
}

func anthropicContentPartTextAndReasoning(content interface{}) (string, string) {
	switch value := content.(type) {
	case map[string]interface{}:
		if stringValue(value["type"]) == "thinking" {
			thinking, _ := value["thinking"].(string)
			return "", thinking
		}
		return anthropicContentText(value), ""
	default:
		return anthropicContentText(value), ""
	}
}

func anthropicContentBlocksText(blocks []api.AnthropicContentBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch block.Type {
		case "text":
			if strings.TrimSpace(block.Text) != "" {
				parts = append(parts, block.Text)
			}
		case "tool_use":
			input := toolArgumentsJSONString(block.Input)
			if strings.TrimSpace(block.Name) != "" {
				parts = append(parts, block.Name)
			}
			if strings.TrimSpace(input) != "" && input != "{}" {
				parts = append(parts, input)
			}
		case "thinking":
			if strings.TrimSpace(block.Thinking) != "" {
				parts = append(parts, block.Thinking)
			}
		default:
			data, err := json.Marshal(block)
			if err == nil && len(data) > 0 {
				parts = append(parts, string(data))
			}
		}
	}
	return strings.Join(parts, "\n")
}

func anthropicStopReason(choice api.OpenAIChoice) string {
	finishReason := openAIChoiceFinishReason(choice)
	switch finishReason {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	default:
		if choice.Message != nil && strings.TrimSpace(choice.Message.Refusal) != "" {
			return "refusal"
		}
		return "end_turn"
	}
}

func anthropicToolUseID(existing string, messageIndex, toolIndex int) string {
	if strings.TrimSpace(existing) != "" {
		return existing
	}
	return fmt.Sprintf("toolu_%d_%d", messageIndex, toolIndex)
}

func writeAnthropicMessageStart(w http.ResponseWriter, id, modelID string, inputTokens int) {
	writeAnthropicSSE(w, "message_start", map[string]interface{}{
		"type": "message_start",
		"message": map[string]interface{}{
			"id":            id,
			"type":          "message",
			"role":          "assistant",
			"content":       []interface{}{},
			"model":         modelID,
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]interface{}{
				"input_tokens":  inputTokens,
				"output_tokens": 0,
			},
		},
	})
}

func writeAnthropicStreamedMessage(w http.ResponseWriter, resp api.AnthropicMessageResponse) {
	writeAnthropicMessageStart(w, resp.ID, resp.Model, resp.Usage.InputTokens)
	for i, block := range resp.Content {
		writeAnthropicSSE(w, "content_block_start", map[string]interface{}{
			"type":          "content_block_start",
			"index":         i,
			"content_block": anthropicStreamStartBlock(block),
		})
		switch block.Type {
		case "text":
			if block.Text != "" {
				writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
					"type":  "content_block_delta",
					"index": i,
					"delta": map[string]interface{}{
						"type": "text_delta",
						"text": block.Text,
					},
				})
			}
		case "tool_use":
			partialJSON := toolArgumentsJSONString(block.Input)
			if strings.TrimSpace(partialJSON) != "" && partialJSON != "{}" {
				writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
					"type":  "content_block_delta",
					"index": i,
					"delta": map[string]interface{}{
						"type":         "input_json_delta",
						"partial_json": partialJSON,
					},
				})
			}
		case "thinking":
			if strings.TrimSpace(block.Thinking) != "" {
				writeAnthropicSSE(w, "content_block_delta", map[string]interface{}{
					"type":  "content_block_delta",
					"index": i,
					"delta": map[string]interface{}{
						"type":     "thinking_delta",
						"thinking": block.Thinking,
					},
				})
			}
		}
		writeAnthropicSSE(w, "content_block_stop", map[string]interface{}{
			"type":  "content_block_stop",
			"index": i,
		})
	}
	writeAnthropicSSE(w, "message_delta", map[string]interface{}{
		"type": "message_delta",
		"delta": map[string]interface{}{
			"stop_reason":   resp.StopReason,
			"stop_sequence": resp.StopSequence,
		},
		"usage": map[string]interface{}{
			"output_tokens": resp.Usage.OutputTokens,
		},
	})
	writeAnthropicSSE(w, "message_stop", map[string]interface{}{
		"type": "message_stop",
	})
}

func anthropicStreamStartBlock(block api.AnthropicContentBlock) map[string]interface{} {
	switch block.Type {
	case "tool_use":
		return map[string]interface{}{
			"type":  "tool_use",
			"id":    block.ID,
			"name":  block.Name,
			"input": map[string]interface{}{},
		}
	case "thinking":
		return map[string]interface{}{
			"type":      "thinking",
			"thinking":  "",
			"signature": block.Signature,
		}
	default:
		return map[string]interface{}{
			"type": "text",
			"text": "",
		}
	}
}

func writeAnthropicSSE(w http.ResponseWriter, event string, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	fmt.Fprintf(w, "event: %s\n", event)
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, msg string) {
	writeAnthropicErrorWithType(w, status, "invalid_request_error", msg)
}

func writeAnthropicInferenceError(w http.ResponseWriter, err error) {
	status := inference.HTTPStatusCode(err)
	if status == 0 {
		status = http.StatusInternalServerError
	}
	writeJSON(w, status, anthropicErrorPayloadFromInferenceError(err))
}

func writeAnthropicErrorWithType(w http.ResponseWriter, status int, errType, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(anthropicErrorPayloadWithStatus(status, errType, msg))
}

func anthropicErrorPayload(msg string) map[string]interface{} {
	return anthropicErrorPayloadWithStatus(http.StatusBadRequest, "invalid_request_error", msg)
}

func anthropicErrorPayloadFromInferenceError(err error) map[string]interface{} {
	status := inference.HTTPStatusCode(err)
	if status == 0 {
		status = http.StatusInternalServerError
	}
	payload := anthropicErrorPayloadWithStatus(status, anthropicErrorTypeForStatus(status), inference.HTTPErrorMessage(err))
	addClusterInferenceErrorDetails(payload, err)
	return payload
}

func anthropicErrorTypeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error"
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return "permission_error"
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	default:
		return "api_error"
	}
}

func anthropicErrorPayloadWithType(errType, msg string) map[string]interface{} {
	return anthropicErrorPayloadWithStatus(http.StatusInternalServerError, errType, msg)
}

func anthropicErrorPayloadWithStatus(status int, errType, msg string) map[string]interface{} {
	return map[string]interface{}{
		"type":      "error",
		"errorCode": status,
		"error": map[string]interface{}{
			"type":    errType,
			"message": msg,
		},
	}
}
