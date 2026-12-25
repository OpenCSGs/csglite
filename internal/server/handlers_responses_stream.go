package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

// responsesShouldBufferToolStream keeps the aggregate-and-normalize path only
// for engines that explicitly report no native streaming tool-call support
// (such as a local llama.cpp Jinja template that emits tool calls as text).
// Engines that omit NativeToolStreamer (such as provider pools and remote
// proxies) still stream so upstream SSE deltas reach clients incrementally.
func responsesShouldBufferToolStream(req openAIResponsesRequest, eng inference.Engine) bool {
	if len(responsesToolsToOpenAITools(req.Tools)) == 0 {
		return false
	}
	streamer, ok := eng.(inference.NativeToolStreamer)
	return ok && !streamer.SupportsNativeToolStreaming()
}

func (s *Server) handleOpenAIResponsesProxyStream(
	w http.ResponseWriter,
	r *http.Request,
	req openAIResponsesRequest,
	eng inference.Engine,
	opts inference.Options,
	withTools bool,
) {
	chatReq, toolRegistry, err := responsesRequestToOpenAIChatRequestWithRegistry(req)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	reqBody, err := openAIChatRequestToProxyBody(chatReq, opts, true)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	resp, err := runWithLocalInferenceSelfHeal(s, req.Source, req.Model, engineModeChat, eng,
		func(engine inference.Engine) (*http.Response, error) {
			proxyEngine, ok := engine.(inference.ChatCompletionProxier)
			if !ok {
				if withTools {
					return nil, fmt.Errorf("selected model backend does not support tool calling")
				}
				return nil, fmt.Errorf("selected model backend does not support responses proxying")
			}
			return proxyEngine.ChatCompletion(r.Context(), reqBody)
		},
		func() (inference.Engine, error) {
			return s.getChatEngine(r.Context(), req.Model, req.Source, 0, 0, -1, "", "", "")
		},
	)
	if err != nil {
		writeOpenAIInferenceError(w, err)
		return
	}
	defer resp.Body.Close()
	copyClusterNodeHeaders(w, resp.Header)

	// If an upstream ignores stream=true and returns a complete JSON response,
	// decode and emit it through the existing buffered SSE writer.
	if contentType := strings.ToLower(resp.Header.Get("Content-Type")); strings.Contains(contentType, "application/json") && !strings.Contains(contentType, "text/event-stream") {
		s.writeOpenAIResponsesBufferedStream(w, r, req, chatReq, resp, withTools, toolRegistry)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	id := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	created := time.Now().Unix()
	inputTokens := countResponsesTokens(req)

	result := streamOpenAIChatAsResponses(w, r.Context(), id, req.Model, created, inputTokens, resp.Body, toolRegistry)
	s.recordResolvedUsage(r, req.Model, req.Source, result.realInputTokens, result.realOutputTokens, inputTokens, result.estimatedOutputTokens)
}

func (s *Server) writeOpenAIResponsesBufferedStream(
	w http.ResponseWriter,
	r *http.Request,
	req openAIResponsesRequest,
	chatReq api.OpenAIChatRequest,
	resp *http.Response,
	withTools bool,
	reg *responsesToolRegistry,
) {
	var openAIResp api.OpenAIChatResponse
	if err := json.NewDecoder(resp.Body).Decode(&openAIResp); err != nil {
		errMsg := "decoding response: " + err.Error()
		if withTools {
			errMsg = "decoding tool response: " + err.Error()
		}
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", errMsg)
		return
	}
	if withTools {
		openAIResp = normalizeOpenAIToolResponse(openAIResp, chatReq.Tools)
	}
	id := fmt.Sprintf("resp_%d", time.Now().UnixNano())
	created := time.Now().Unix()
	inputTokens := countResponsesTokens(req)
	recordInputTokens, outputTokens := openAIUsageTokens(openAIResp)
	if recordInputTokens == 0 {
		recordInputTokens = inputTokens
		r = markUsageEstimated(r)
	}
	if outputTokens == 0 && openAIResp.Usage.CompletionTokens == 0 {
		outputTokens = estimateOpenAIOutputTokens(openAIResp)
		r = markUsageEstimated(r)
	}
	s.recordAPIUsage(r, req.Model, req.Source, recordInputTokens, outputTokens)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	writeResponsesToolStreamWithRegistry(w, id, req.Model, created, openAIResp, inputTokens, reg)
	fmt.Fprintf(w, "event: done\ndata: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

type responsesStreamResult struct {
	realInputTokens       int64
	realOutputTokens      int64
	estimatedOutputTokens int
}

type responsesStreamTextItem struct {
	outputIndex int
	itemID      string
	text        strings.Builder
}

type responsesStreamToolCall struct {
	outputIndex int
	opened      bool
	id          string
	callID      string
	itemID      string
	name        string
	arguments   strings.Builder
}

func streamOpenAIChatAsResponses(
	w http.ResponseWriter,
	ctx context.Context,
	id, modelID string,
	created int64,
	inputTokens int,
	body io.Reader,
	reg *responsesToolRegistry,
) responsesStreamResult {
	idSuffix := strings.TrimPrefix(id, "resp_")
	sequence := 0
	nextSequence := func() int {
		sequence++
		return sequence
	}
	nextOutputIndex := 0
	allocOutputIndex := func() int {
		idx := nextOutputIndex
		nextOutputIndex++
		return idx
	}

	outputItems := make([]map[string]interface{}, 0, 4)
	setOutputItem := func(index int, item map[string]interface{}) {
		for len(outputItems) <= index {
			outputItems = append(outputItems, nil)
		}
		outputItems[index] = item
	}

	var (
		activeReasoning *responsesStreamTextItem
		activeMessage   *responsesStreamTextItem
		fullVisibleText strings.Builder
		estimateText    strings.Builder
		usage           api.OpenAIUsage
		finishReason    string
		sawFinishReason bool
	)
	thinkFilter := newResponsesThinkTagFilter()
	tools := make(map[int]*responsesStreamToolCall)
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

	writeResponsesSSE(w, "response.created", map[string]interface{}{
		"type":            "response.created",
		"sequence_number": nextSequence(),
		"response": map[string]interface{}{
			"id":                  id,
			"object":              "response",
			"created_at":          created,
			"status":              "in_progress",
			"model":               modelID,
			"output":              []interface{}{},
			"output_text":         "",
			"parallel_tool_calls": false,
			"usage": map[string]interface{}{
				"input_tokens":  inputTokens,
				"output_tokens": 0,
				"total_tokens":  inputTokens,
			},
		},
	})

	closeReasoning := func(status string) {
		if activeReasoning == nil {
			return
		}
		itemID := activeReasoning.itemID
		index := activeReasoning.outputIndex
		text := activeReasoning.text.String()
		item := buildResponsesReasoningItem(itemID, text, status)
		writeResponsesSSE(w, "response.reasoning_text.done", map[string]interface{}{
			"type":            "response.reasoning_text.done",
			"sequence_number": nextSequence(),
			"item_id":         itemID,
			"output_index":    index,
			"content_index":   0,
			"text":            text,
		})
		writeResponsesSSE(w, "response.output_item.done", map[string]interface{}{
			"type":            "response.output_item.done",
			"sequence_number": nextSequence(),
			"output_index":    index,
			"item":            item,
		})
		setOutputItem(index, item)
		activeReasoning = nil
	}

	closeMessage := func(status string) {
		if activeMessage == nil {
			return
		}
		itemID := activeMessage.itemID
		index := activeMessage.outputIndex
		text := activeMessage.text.String()
		item := buildResponsesOutputItem(itemID, text, status)
		writeResponsesSSE(w, "response.output_text.done", map[string]interface{}{
			"type":            "response.output_text.done",
			"sequence_number": nextSequence(),
			"output_index":    index,
			"content_index":   0,
			"item_id":         itemID,
			"text":            text,
		})
		writeResponsesSSE(w, "response.content_part.done", map[string]interface{}{
			"type":            "response.content_part.done",
			"sequence_number": nextSequence(),
			"output_index":    index,
			"content_index":   0,
			"item_id":         itemID,
			"part": map[string]interface{}{
				"type":        "output_text",
				"text":        text,
				"annotations": []interface{}{},
			},
		})
		writeResponsesSSE(w, "response.output_item.done", map[string]interface{}{
			"type":            "response.output_item.done",
			"sequence_number": nextSequence(),
			"output_index":    index,
			"item":            item,
		})
		setOutputItem(index, item)
		activeMessage = nil
	}

	appendReasoning := func(delta string) {
		if delta == "" {
			return
		}
		if activeMessage != nil {
			if tail := thinkFilter.Flush(); tail != "" {
				activeMessage.text.WriteString(tail)
				fullVisibleText.WriteString(tail)
				estimateText.WriteString(tail)
				writeResponsesSSE(w, "response.output_text.delta", map[string]interface{}{
					"type":            "response.output_text.delta",
					"sequence_number": nextSequence(),
					"output_index":    activeMessage.outputIndex,
					"content_index":   0,
					"item_id":         activeMessage.itemID,
					"delta":           tail,
				})
			}
			closeMessage("completed")
		}
		if activeReasoning == nil {
			index := allocOutputIndex()
			itemID := fmt.Sprintf("rs_%s_%d", idSuffix, index)
			activeReasoning = &responsesStreamTextItem{outputIndex: index, itemID: itemID}
			item := buildResponsesReasoningItem(itemID, "", "in_progress")
			setOutputItem(index, item)
			writeResponsesSSE(w, "response.output_item.added", map[string]interface{}{
				"type":            "response.output_item.added",
				"sequence_number": nextSequence(),
				"output_index":    index,
				"item":            item,
			})
		}
		activeReasoning.text.WriteString(delta)
		estimateText.WriteString(delta)
		writeResponsesSSE(w, "response.reasoning_text.delta", map[string]interface{}{
			"type":            "response.reasoning_text.delta",
			"sequence_number": nextSequence(),
			"item_id":         activeReasoning.itemID,
			"output_index":    activeReasoning.outputIndex,
			"content_index":   0,
			"delta":           delta,
		})
	}

	appendMessage := func(visible string) {
		if visible == "" {
			return
		}
		closeReasoning("completed")
		if activeMessage == nil {
			index := allocOutputIndex()
			itemID := fmt.Sprintf("msg_%s_%d", idSuffix, index)
			activeMessage = &responsesStreamTextItem{outputIndex: index, itemID: itemID}
			item := buildResponsesOutputItem(itemID, "", "in_progress")
			setOutputItem(index, item)
			writeResponsesSSE(w, "response.output_item.added", map[string]interface{}{
				"type":            "response.output_item.added",
				"sequence_number": nextSequence(),
				"output_index":    index,
				"item":            item,
			})
			writeResponsesSSE(w, "response.content_part.added", map[string]interface{}{
				"type":            "response.content_part.added",
				"sequence_number": nextSequence(),
				"output_index":    index,
				"content_index":   0,
				"item_id":         itemID,
				"part": map[string]interface{}{
					"type":        "output_text",
					"text":        "",
					"annotations": []interface{}{},
				},
			})
		}
		activeMessage.text.WriteString(visible)
		fullVisibleText.WriteString(visible)
		estimateText.WriteString(visible)
		writeResponsesSSE(w, "response.output_text.delta", map[string]interface{}{
			"type":            "response.output_text.delta",
			"sequence_number": nextSequence(),
			"output_index":    activeMessage.outputIndex,
			"content_index":   0,
			"item_id":         activeMessage.itemID,
			"delta":           visible,
		})
	}

	handleToolCallDelta := func(position, deltaCount int, call api.ToolCall) {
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
		case deltaCount == 1 && lastToolIndex >= 0:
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
			state = &responsesStreamToolCall{}
			tools[index] = state
		}
		lastToolIndex = index
		if call.ID != "" {
			toolIndexByID[call.ID] = index
			if !state.opened {
				state.id = call.ID
			}
		}
		if call.Function.Name != "" {
			state.name = call.Function.Name
		}
		argDelta := openAIToolArgumentsDelta(call.Function.Arguments)

		if !state.opened && state.name == "" && argDelta == "" {
			return
		}
		if !state.opened {
			closeReasoning("completed")
			if activeMessage != nil {
				if tail := thinkFilter.Flush(); tail != "" {
					appendMessage(tail)
				}
				closeMessage("completed")
			}
			state.outputIndex = allocOutputIndex()
			state.callID = syntheticToolCallID(state.id, index)
			state.itemID = state.callID
			state.opened = true
			namespace, origName := reg.resolve(state.name)
			item := map[string]interface{}{
				"id":        state.itemID,
				"type":      "function_call",
				"call_id":   state.callID,
				"name":      origName,
				"arguments": "",
				"status":    "in_progress",
			}
			if namespace != "" {
				item["namespace"] = namespace
			}
			setOutputItem(state.outputIndex, item)
			writeResponsesSSE(w, "response.output_item.added", map[string]interface{}{
				"type":            "response.output_item.added",
				"sequence_number": nextSequence(),
				"output_index":    state.outputIndex,
				"item":            item,
			})
		}
		if argDelta != "" {
			state.arguments.WriteString(argDelta)
			estimateText.WriteString(argDelta)
			writeResponsesSSE(w, "response.function_call_arguments.delta", map[string]interface{}{
				"type":            "response.function_call_arguments.delta",
				"sequence_number": nextSequence(),
				"item_id":         state.itemID,
				"output_index":    state.outputIndex,
				"delta":           argDelta,
			})
		}
	}

	sawDone, streamErr := scanOpenAIChatStreamWithDone(body, func(chunk api.OpenAIChatResponse) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mergeOpenAIStreamUsage(&usage, chunk.Usage)
		if len(chunk.Choices) == 0 {
			return nil
		}
		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			finishReason = *choice.FinishReason
			sawFinishReason = true
		}
		if choice.Delta == nil {
			return nil
		}
		delta := choice.Delta
		// Chunks are not trimmed: whitespace can be split across deltas.
		reasoning := delta.ReasoningContent
		if reasoning == "" {
			reasoning = delta.Thinking
		}
		if reasoning == "" {
			reasoning = delta.Reasoning
		}
		appendReasoning(reasoning)

		if content := anthropicContentText(delta.Content); content != "" {
			appendMessage(thinkFilter.Push(content))
		}
		for position, call := range delta.ToolCalls {
			handleToolCallDelta(position, len(delta.ToolCalls), call)
		}
		return nil
	})

	usageMap, realIn, realOut, estOut := resolveResponsesStreamUsage(usage, inputTokens, estimateText.String())
	result := responsesStreamResult{
		realInputTokens:       realIn,
		realOutputTokens:      realOut,
		estimatedOutputTokens: estOut,
	}

	// Never emit a completion or error terminal event after the client cancels.
	if ctx.Err() != nil {
		return result
	}

	if streamErr == nil && !sawDone && !sawFinishReason {
		streamErr = fmt.Errorf("upstream stream ended before completion")
	}

	if streamErr != nil {
		snapshotOpenResponsesItems(activeReasoning, activeMessage, tools, setOutputItem, "incomplete", reg)
		output := compactResponsesOutputItems(outputItems)
		writeResponsesSSE(w, "response.failed", map[string]interface{}{
			"type":            "response.failed",
			"sequence_number": nextSequence(),
			"response": map[string]interface{}{
				"id":                  id,
				"object":              "response",
				"created_at":          created,
				"status":              "failed",
				"model":               modelID,
				"output":              output,
				"output_text":         fullVisibleText.String(),
				"parallel_tool_calls": responsesParallelToolCalls(output),
				"usage":               usageMap,
				"error": map[string]interface{}{
					"code":    "server_error",
					"message": "reading upstream stream: " + streamErr.Error(),
				},
			},
		})
		fmt.Fprintf(w, "event: done\ndata: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return result
	}

	cutOff := isCutOffFinishReason(&finishReason)
	itemStatus := "completed"
	respStatus := "completed"
	terminalEvent := "response.completed"
	if cutOff {
		itemStatus = "incomplete"
		respStatus = "incomplete"
		terminalEvent = "response.incomplete"
	}

	if tail := thinkFilter.Flush(); tail != "" {
		appendMessage(tail)
	}
	closeReasoning(itemStatus)
	closeMessage(itemStatus)

	openedTools := sortedOpenedResponsesTools(tools)
	for _, state := range openedTools {
		args := state.arguments.String()
		if args == "" && !cutOff {
			args = "{}"
		}
		namespace, origName := reg.resolve(state.name)
		item := map[string]interface{}{
			"id":        state.itemID,
			"type":      "function_call",
			"call_id":   state.callID,
			"name":      origName,
			"arguments": args,
			"status":    itemStatus,
		}
		if namespace != "" {
			item["namespace"] = namespace
		}
		doneArgs := map[string]interface{}{
			"type":            "response.function_call_arguments.done",
			"sequence_number": nextSequence(),
			"item_id":         state.itemID,
			"output_index":    state.outputIndex,
			"name":            origName,
			"arguments":       args,
		}
		if namespace != "" {
			doneArgs["namespace"] = namespace
		}
		writeResponsesSSE(w, "response.function_call_arguments.done", doneArgs)
		writeResponsesSSE(w, "response.output_item.done", map[string]interface{}{
			"type":            "response.output_item.done",
			"sequence_number": nextSequence(),
			"output_index":    state.outputIndex,
			"item":            item,
		})
		setOutputItem(state.outputIndex, item)
	}

	output := compactResponsesOutputItems(outputItems)
	if len(output) == 0 {
		itemID := fmt.Sprintf("msg_%s_0", idSuffix)
		inProgress := buildResponsesOutputItem(itemID, "", "in_progress")
		doneItem := buildResponsesOutputItem(itemID, "", itemStatus)
		writeResponsesSSE(w, "response.output_item.added", map[string]interface{}{
			"type":            "response.output_item.added",
			"sequence_number": nextSequence(),
			"output_index":    0,
			"item":            inProgress,
		})
		writeResponsesSSE(w, "response.content_part.added", map[string]interface{}{
			"type":            "response.content_part.added",
			"sequence_number": nextSequence(),
			"output_index":    0,
			"content_index":   0,
			"item_id":         itemID,
			"part": map[string]interface{}{
				"type":        "output_text",
				"text":        "",
				"annotations": []interface{}{},
			},
		})
		writeResponsesSSE(w, "response.output_text.done", map[string]interface{}{
			"type":            "response.output_text.done",
			"sequence_number": nextSequence(),
			"output_index":    0,
			"content_index":   0,
			"item_id":         itemID,
			"text":            "",
		})
		writeResponsesSSE(w, "response.content_part.done", map[string]interface{}{
			"type":            "response.content_part.done",
			"sequence_number": nextSequence(),
			"output_index":    0,
			"content_index":   0,
			"item_id":         itemID,
			"part": map[string]interface{}{
				"type":        "output_text",
				"text":        "",
				"annotations": []interface{}{},
			},
		})
		writeResponsesSSE(w, "response.output_item.done", map[string]interface{}{
			"type":            "response.output_item.done",
			"sequence_number": nextSequence(),
			"output_index":    0,
			"item":            doneItem,
		})
		output = []interface{}{doneItem}
	}

	response := map[string]interface{}{
		"id":                  id,
		"object":              "response",
		"created_at":          created,
		"status":              respStatus,
		"model":               modelID,
		"output":              output,
		"output_text":         fullVisibleText.String(),
		"parallel_tool_calls": responsesParallelToolCalls(output),
		"usage":               usageMap,
	}
	if cutOff {
		reason := finishReason
		if reason == "length" {
			reason = "max_output_tokens"
		}
		response["incomplete_details"] = map[string]interface{}{"reason": reason}
	}
	writeResponsesSSE(w, terminalEvent, map[string]interface{}{
		"type":            terminalEvent,
		"sequence_number": nextSequence(),
		"response":        response,
	})
	fmt.Fprintf(w, "event: done\ndata: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return result
}

func mergeOpenAIStreamUsage(dst *api.OpenAIUsage, src api.OpenAIUsage) {
	if src.PromptTokens > 0 {
		dst.PromptTokens = src.PromptTokens
	}
	if src.CompletionTokens > 0 {
		dst.CompletionTokens = src.CompletionTokens
	}
	if src.TotalTokens > 0 {
		dst.TotalTokens = src.TotalTokens
	}
	if src.PromptTokensDetails != nil {
		dst.PromptTokensDetails = src.PromptTokensDetails
	}
	if src.CachedTokens > 0 {
		dst.CachedTokens = src.CachedTokens
	}
}

func resolveResponsesStreamUsage(usage api.OpenAIUsage, inputTokens int, estimateText string) (map[string]interface{}, int64, int64, int) {
	estOut := estimateAnthropicTokens(estimateText)
	if usage.TotalTokens > 0 || usage.PromptTokens > 0 || usage.CompletionTokens > 0 {
		in, out := usage.PromptTokens, usage.CompletionTokens
		if out == 0 && in > 0 && usage.TotalTokens > in {
			out = usage.TotalTokens - in
		}
		total := usage.TotalTokens
		if total == 0 {
			total = in + out
		}
		usageIn := in
		if usageIn == 0 {
			usageIn = inputTokens
		}
		usageOut := out
		if usageOut == 0 && usage.CompletionTokens == 0 && usage.TotalTokens == 0 {
			usageOut = estOut
		}
		if total < usageIn+usageOut {
			total = usageIn + usageOut
		}
		return map[string]interface{}{
			"input_tokens":  usageIn,
			"output_tokens": usageOut,
			"total_tokens":  total,
		}, int64(in), int64(out), estOut
	}
	return map[string]interface{}{
		"input_tokens":  inputTokens,
		"output_tokens": estOut,
		"total_tokens":  inputTokens + estOut,
	}, 0, 0, estOut
}

func sortedOpenedResponsesTools(tools map[int]*responsesStreamToolCall) []*responsesStreamToolCall {
	opened := make([]*responsesStreamToolCall, 0, len(tools))
	for _, state := range tools {
		if state.opened {
			opened = append(opened, state)
		}
	}
	sort.Slice(opened, func(i, j int) bool {
		return opened[i].outputIndex < opened[j].outputIndex
	})
	return opened
}

func snapshotOpenResponsesItems(
	activeReasoning, activeMessage *responsesStreamTextItem,
	tools map[int]*responsesStreamToolCall,
	setOutputItem func(int, map[string]interface{}),
	status string,
	reg *responsesToolRegistry,
) {
	if activeReasoning != nil {
		setOutputItem(activeReasoning.outputIndex, buildResponsesReasoningItem(activeReasoning.itemID, activeReasoning.text.String(), status))
	}
	if activeMessage != nil {
		setOutputItem(activeMessage.outputIndex, buildResponsesOutputItem(activeMessage.itemID, activeMessage.text.String(), status))
	}
	for _, state := range sortedOpenedResponsesTools(tools) {
		namespace, origName := reg.resolve(state.name)
		item := map[string]interface{}{
			"id":        state.itemID,
			"type":      "function_call",
			"call_id":   state.callID,
			"name":      origName,
			"arguments": state.arguments.String(),
			"status":    status,
		}
		if namespace != "" {
			item["namespace"] = namespace
		}
		setOutputItem(state.outputIndex, item)
	}
}

func compactResponsesOutputItems(items []map[string]interface{}) []interface{} {
	out := make([]interface{}, 0, len(items))
	for _, item := range items {
		if item != nil {
			out = append(out, item)
		}
	}
	return out
}
