package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/internal/observability"
	"github.com/opencsgs/csglite/pkg/api"
)

type delayedAnthropicStreamEngine struct {
	body    io.ReadCloser
	lastReq map[string]interface{}
}

type nativeAnthropicTestProxy struct {
	status  int
	body    string
	headers http.Header
	calls   int
}

func (p *nativeAnthropicTestProxy) AnthropicMessages(context.Context, map[string]interface{}, http.Header) (*http.Response, error) {
	p.calls++
	return &http.Response{
		StatusCode: p.status,
		Body:       io.NopCloser(strings.NewReader(p.body)),
		Header:     p.headers.Clone(),
	}, nil
}

func (e *delayedAnthropicStreamEngine) Generate(context.Context, string, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *delayedAnthropicStreamEngine) Chat(context.Context, []inference.Message, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *delayedAnthropicStreamEngine) Close() error { return nil }

func (e *delayedAnthropicStreamEngine) ModelName() string { return "test/model" }

func (e *delayedAnthropicStreamEngine) ChatCompletion(_ context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	e.lastReq = reqBody
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       e.body,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}, nil
}

type flushSignalResponseWriter struct {
	mu      sync.Mutex
	header  http.Header
	body    bytes.Buffer
	status  int
	flushed chan struct{}
}

func newFlushSignalResponseWriter() *flushSignalResponseWriter {
	return &flushSignalResponseWriter{
		header:  make(http.Header),
		flushed: make(chan struct{}, 32),
	}
}

func (w *flushSignalResponseWriter) Header() http.Header { return w.header }

func (w *flushSignalResponseWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}

func (w *flushSignalResponseWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(data)
}

func (w *flushSignalResponseWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func (w *flushSignalResponseWriter) BodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func newAnthropicProxyTestServer(t *testing.T, engine inference.Engine) *Server {
	t.Helper()

	cfg := &config.Config{ModelDir: t.TempDir()}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:    "test",
		Name:         "model",
		Format:       model.FormatGGUF,
		Size:         1,
		Files:        []string{"model.gguf", "config.json"},
		DownloadedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save model manifest: %v", err)
	}
	modelDir := filepath.Join(cfg.ModelDir, "test", "model")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir model dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"max_position_embeddings":40960}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	s := newTestServerWithConfig(t, cfg)
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: defaultAnthropicMaxInputTokens, numParallel: inference.ResolveNumParallel(0), nGPULayers: inference.ResolveNGPULayers(-1)}
	return s
}

func TestAnthropicPreferredNumCtxPromotesLocalModelDefault(t *testing.T) {
	s := newAnthropicProxyTestServer(t, &fakeChatCompletionEngine{})
	s.engines["test/model"].numCtx = 16384

	if got := s.anthropicPreferredNumCtx("test/model"); got != defaultAnthropicMaxInputTokens {
		t.Fatalf("anthropicPreferredNumCtx = %d, want %d", got, defaultAnthropicMaxInputTokens)
	}
}

func TestAnthropicPreferredNumCtxPrefersLargerLoadedEngine(t *testing.T) {
	s := newAnthropicProxyTestServer(t, &fakeChatCompletionEngine{})
	s.engines["test/model"].numCtx = 160000

	if got := s.anthropicPreferredNumCtx("test/model"); got != 160000 {
		t.Fatalf("anthropicPreferredNumCtx = %d, want 160000", got)
	}
}

func TestAnthropicPreferredNumCtxRespectsExplicitEnvOverride(t *testing.T) {
	t.Setenv("CSGHUB_LITE_LLAMA_NUM_CTX", "24576")
	s := newAnthropicProxyTestServer(t, &fakeChatCompletionEngine{})
	s.engines["test/model"].numCtx = 16384

	if got := s.anthropicPreferredNumCtx("test/model"); got != 24576 {
		t.Fatalf("anthropicPreferredNumCtx = %d, want 24576", got)
	}
}

func TestAnthropicMessagesToOpenAI_ToolLoop(t *testing.T) {
	req := api.AnthropicMessageRequest{
		Model:  "test/model",
		System: []interface{}{map[string]interface{}{"type": "text", "text": "You are helpful."}},
		Messages: []api.AnthropicMessage{
			{
				Role: "user",
				Content: []interface{}{
					map[string]interface{}{"type": "text", "text": "run pwd"},
				},
			},
			{
				Role: "assistant",
				Content: []interface{}{
					map[string]interface{}{"type": "text", "text": "Let me check."},
					map[string]interface{}{
						"type":  "tool_use",
						"id":    "toolu_123",
						"name":  "exec",
						"input": map[string]interface{}{"command": "pwd"},
					},
				},
			},
			{
				Role: "user",
				Content: []interface{}{
					map[string]interface{}{
						"type":        "tool_result",
						"tool_use_id": "toolu_123",
						"content": []interface{}{
							map[string]interface{}{"type": "text", "text": "/tmp/project"},
						},
					},
				},
			},
		},
	}

	got, err := anthropicMessagesToOpenAI(req)
	if err != nil {
		t.Fatalf("anthropicMessagesToOpenAI returned error: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("expected 4 messages, got %d: %#v", len(got), got)
	}
	if got[0]["role"] != "system" || got[0]["content"] != "You are helpful." {
		t.Fatalf("unexpected system message: %#v", got[0])
	}
	if got[1]["role"] != "user" || got[1]["content"] != "run pwd" {
		t.Fatalf("unexpected user message: %#v", got[1])
	}
	if got[2]["role"] != "assistant" || got[2]["content"] != "Let me check." {
		t.Fatalf("unexpected assistant message: %#v", got[2])
	}

	assistantCalls, ok := got[2]["tool_calls"].([]map[string]interface{})
	if !ok || len(assistantCalls) != 1 {
		t.Fatalf("expected one assistant tool call, got %#v", got[2]["tool_calls"])
	}
	call := assistantCalls[0]
	if call["id"] != "toolu_123" {
		t.Fatalf("tool call id = %#v, want toolu_123", call["id"])
	}
	function, ok := call["function"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected function payload, got %#v", call["function"])
	}
	if function["name"] != "exec" {
		t.Fatalf("tool name = %#v, want exec", function["name"])
	}
	if function["arguments"] != "{\"command\":\"pwd\"}" {
		t.Fatalf("arguments = %#v, want JSON payload", function["arguments"])
	}

	if got[3]["role"] != "tool" {
		t.Fatalf("unexpected tool message role: %#v", got[3])
	}
	if got[3]["tool_call_id"] != "toolu_123" {
		t.Fatalf("tool_call_id = %#v, want toolu_123", got[3]["tool_call_id"])
	}
	if got[3]["name"] != "exec" {
		t.Fatalf("tool name = %#v, want exec", got[3]["name"])
	}
	if got[3]["content"] != "/tmp/project" {
		t.Fatalf("tool content = %#v, want /tmp/project", got[3]["content"])
	}
}

func TestAnthropicMessagesToOpenAI_PreservesThinkingAsReasoningContent(t *testing.T) {
	req := api.AnthropicMessageRequest{
		Model: "test/model",
		Messages: []api.AnthropicMessage{
			{
				Role: "assistant",
				Content: []interface{}{
					map[string]interface{}{"type": "thinking", "thinking": "plan the command"},
					map[string]interface{}{"type": "text", "text": "Let me check."},
					map[string]interface{}{
						"type":  "tool_use",
						"id":    "toolu_123",
						"name":  "exec",
						"input": map[string]interface{}{"command": "pwd"},
					},
				},
			},
			{
				Role: "user",
				Content: []interface{}{
					map[string]interface{}{
						"type":        "tool_result",
						"tool_use_id": "toolu_123",
						"content":     "ok",
					},
				},
			},
		},
	}

	got, err := anthropicMessagesToOpenAI(req)
	if err != nil {
		t.Fatalf("anthropicMessagesToOpenAI returned error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 messages, got %d: %#v", len(got), got)
	}
	if got[0]["role"] != "assistant" || got[0]["content"] != "Let me check." {
		t.Fatalf("unexpected assistant message: %#v", got[0])
	}
	if got[0]["reasoning_content"] != "plan the command" {
		t.Fatalf("reasoning_content = %#v, want plan the command", got[0]["reasoning_content"])
	}
	if _, ok := got[0]["tool_calls"]; !ok {
		t.Fatalf("assistant tool_calls missing: %#v", got[0])
	}
	if got[1]["role"] != "tool" || got[1]["content"] != "ok" {
		t.Fatalf("unexpected tool message: %#v", got[1])
	}
}

func TestAnthropicMessagesToInference_PreservesThinkingAsReasoningContent(t *testing.T) {
	req := api.AnthropicMessageRequest{
		Model: "test/model",
		Messages: []api.AnthropicMessage{{
			Role: "assistant",
			Content: []interface{}{
				map[string]interface{}{"type": "thinking", "thinking": "hidden reasoning"},
				map[string]interface{}{"type": "text", "text": "visible answer"},
			},
		}},
	}

	got := anthropicMessagesToInference(req)
	if len(got) != 1 {
		t.Fatalf("expected 1 message, got %#v", got)
	}
	if got[0].Role != "assistant" || got[0].Content != "visible answer" || got[0].ReasoningContent != "hidden reasoning" {
		t.Fatalf("unexpected inference message: %#v", got[0])
	}
}

func TestAnthropicMessageResponseFromOpenAI_ToolUse(t *testing.T) {
	openAIResp := api.OpenAIChatResponse{
		Model: "test/model",
		Usage: api.OpenAIUsage{
			PromptTokens:     42,
			CompletionTokens: 7,
		},
		Choices: []api.OpenAIChoice{{
			Index: 0,
			Message: &api.Message{
				Role:    "assistant",
				Content: "Checking...",
				ToolCalls: []api.ToolCall{{
					ID:   "call_123",
					Type: "function",
					Function: api.ToolFunction{
						Name:      "exec",
						Arguments: "{\"command\":\"pwd\"}",
					},
				}},
			},
		}},
	}

	got, err := anthropicMessageResponseFromOpenAI("msg_test", "test/model", openAIResp, 5)
	if err != nil {
		t.Fatalf("anthropicMessageResponseFromOpenAI returned error: %v", err)
	}
	if got.StopReason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", got.StopReason)
	}
	if got.Usage.InputTokens != 42 || got.Usage.OutputTokens != 7 {
		t.Fatalf("unexpected usage: %#v", got.Usage)
	}
	if len(got.Content) != 2 {
		t.Fatalf("expected 2 content blocks, got %#v", got.Content)
	}
	if got.Content[0].Type != "text" || got.Content[0].Text != "Checking..." {
		t.Fatalf("unexpected first block: %#v", got.Content[0])
	}
	if got.Content[1].Type != "tool_use" || got.Content[1].ID != "call_123" || got.Content[1].Name != "exec" {
		t.Fatalf("unexpected tool block: %#v", got.Content[1])
	}
	input, ok := got.Content[1].Input.(map[string]interface{})
	if !ok {
		t.Fatalf("expected decoded tool input, got %#v", got.Content[1].Input)
	}
	if input["command"] != "pwd" {
		t.Fatalf("tool input = %#v, want command=pwd", input)
	}
}

func TestAnthropicMessageResponseFromOpenAI_PreservesReasoningContent(t *testing.T) {
	openAIResp := api.OpenAIChatResponse{
		Model: "test/model",
		Choices: []api.OpenAIChoice{{
			Index: 0,
			Message: &api.Message{
				Role:             "assistant",
				ReasoningContent: "hidden reasoning",
				Content:          "visible answer",
				ToolCalls: []api.ToolCall{{
					ID:   "call_123",
					Type: "function",
					Function: api.ToolFunction{
						Name:      "exec",
						Arguments: "{\"command\":\"pwd\"}",
					},
				}},
			},
		}},
	}

	got, err := anthropicMessageResponseFromOpenAI("msg_test", "test/model", openAIResp, 5)
	if err != nil {
		t.Fatalf("anthropicMessageResponseFromOpenAI returned error: %v", err)
	}
	if len(got.Content) != 3 {
		t.Fatalf("expected 3 content blocks, got %#v", got.Content)
	}
	if got.Content[0].Type != "thinking" || got.Content[0].Thinking != "hidden reasoning" {
		t.Fatalf("unexpected thinking block: %#v", got.Content[0])
	}
	if got.Content[1].Type != "text" || got.Content[1].Text != "visible answer" {
		t.Fatalf("unexpected text block: %#v", got.Content[1])
	}
	if got.Content[2].Type != "tool_use" || got.Content[2].ID != "call_123" {
		t.Fatalf("unexpected tool block: %#v", got.Content[2])
	}
}

func TestHandleAnthropicMessagesWithTools(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:    "assistant",
					Content: nil,
					ToolCalls: []api.ToolCall{{
						ID:   "call_123",
						Type: "function",
						Function: api.ToolFunction{
							Name:      "exec",
							Arguments: "{\"command\":\"pwd\"}",
						},
					}},
				},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":[{"type":"text","text":"run pwd"}]}],
	  "tools": [{
	    "name":"exec",
	    "description":"Run a command",
	    "input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}
	  }],
	  "tool_choice":{"type":"any"},
	  "stream": false
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.AnthropicMessageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.StopReason != "tool_use" {
		t.Fatalf("stop_reason = %q, want tool_use", resp.StopReason)
	}
	if len(resp.Content) != 1 || resp.Content[0].Type != "tool_use" {
		t.Fatalf("unexpected content blocks: %#v", resp.Content)
	}
	if resp.Content[0].Name != "exec" || resp.Content[0].ID != "call_123" {
		t.Fatalf("unexpected tool block: %#v", resp.Content[0])
	}

	if engine.lastReq["tool_choice"] != "required" {
		t.Fatalf("tool_choice = %#v, want required", engine.lastReq["tool_choice"])
	}
	tools, ok := engine.lastReq["tools"].([]api.Tool)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected forwarded tools, got %#v", engine.lastReq["tools"])
	}
	messages, ok := engine.lastReq["messages"].([]map[string]interface{})
	if !ok || len(messages) != 1 {
		t.Fatalf("expected one forwarded message, got %#v", engine.lastReq["messages"])
	}
	if messages[0]["role"] != "user" || messages[0]["content"] != "run pwd" {
		t.Fatalf("unexpected forwarded message: %#v", messages[0])
	}
}

func TestHandleAnthropicMessagesProxyPreservesReasoningContent(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:             "assistant",
					ReasoningContent: "next hidden reasoning",
					Content:          "next visible answer",
				},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{
	  "model": "test/model",
	  "messages": [
	    {"role":"assistant","content":[
	      {"type":"thinking","thinking":"previous hidden reasoning"},
	      {"type":"text","text":"previous visible answer"}
	    ]},
	    {"role":"user","content":"continue"}
	  ],
	  "stream": false
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	messages, ok := engine.lastReq["messages"].([]map[string]interface{})
	if !ok || len(messages) != 2 {
		t.Fatalf("expected two forwarded messages, got %#v", engine.lastReq["messages"])
	}
	if messages[0]["role"] != "assistant" || messages[0]["content"] != "previous visible answer" {
		t.Fatalf("unexpected forwarded assistant message: %#v", messages[0])
	}
	if messages[0]["reasoning_content"] != "previous hidden reasoning" {
		t.Fatalf("forwarded reasoning_content = %#v", messages[0]["reasoning_content"])
	}

	var resp api.AnthropicMessageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Content) != 2 {
		t.Fatalf("expected thinking and text blocks, got %#v", resp.Content)
	}
	if resp.Content[0].Type != "thinking" || resp.Content[0].Thinking != "next hidden reasoning" {
		t.Fatalf("unexpected thinking block: %#v", resp.Content[0])
	}
	if resp.Content[1].Type != "text" || resp.Content[1].Text != "next visible answer" {
		t.Fatalf("unexpected text block: %#v", resp.Content[1])
	}
}

func TestHandleAnthropicMessagesProxyFlushesBeforeUpstreamCompletion(t *testing.T) {
	reader, writer := io.Pipe()
	engine := &delayedAnthropicStreamEngine{body: reader}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"write a long response"}],
	  "stream": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	response := newFlushSignalResponseWriter()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleAnthropicMessages(response, req)
	}()

	select {
	case <-response.flushed:
	case <-time.After(time.Second):
		t.Fatal("message_start was not flushed while upstream body remained open")
	}
	if stream, _ := engine.lastReq["stream"].(bool); !stream {
		t.Fatalf("upstream stream = %#v, want true", engine.lastReq["stream"])
	}
	if got := response.BodyString(); !strings.Contains(got, `event: message_start`) {
		t.Fatalf("initial stream body = %q, want message_start", got)
	}

	_, _ = io.WriteString(writer, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n")
	_, _ = io.WriteString(writer, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	_, _ = io.WriteString(writer, "data: [DONE]\n\n")
	_ = writer.Close()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stream handler did not finish after upstream [DONE]")
	}
	got := response.BodyString()
	if !strings.Contains(got, `"text":"hello"`) || !strings.Contains(got, `"type":"text_delta"`) {
		t.Fatalf("stream body missing translated text delta: %s", got)
	}
	if !strings.Contains(got, `event: message_stop`) {
		t.Fatalf("stream body missing message_stop: %s", got)
	}
}

func TestHandleAnthropicMessagesProxyStreamsReasoningContent(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:             "assistant",
					ReasoningContent: "stream hidden reasoning",
					Content:          "stream visible answer",
				},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"hi"}],
	  "stream": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", w.Header().Get("Content-Type"))
	}
	bodyText := w.Body.String()
	if !strings.Contains(bodyText, `"type":"thinking"`) {
		t.Fatalf("expected thinking block in stream, got %s", bodyText)
	}
	if !strings.Contains(bodyText, `"type":"thinking_delta"`) || !strings.Contains(bodyText, `"thinking":"stream hidden reasoning"`) {
		t.Fatalf("expected thinking delta in stream, got %s", bodyText)
	}
	if !strings.Contains(bodyText, `"type":"text_delta"`) || !strings.Contains(bodyText, `"text":"stream visible answer"`) {
		t.Fatalf("expected text delta in stream, got %s", bodyText)
	}
	if stream, _ := engine.lastReq["stream"].(bool); !stream {
		t.Fatalf("upstream stream = %#v, want true", engine.lastReq["stream"])
	}
}

func TestHandleAnthropicMessagesStreamWithTools(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:    "assistant",
					Content: "Checking...",
					ToolCalls: []api.ToolCall{{
						ID:   "call_123",
						Type: "function",
						Function: api.ToolFunction{
							Name:      "exec",
							Arguments: "{\"command\":\"pwd\"}",
						},
					}},
				},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"run pwd"}],
	  "tools": [{
	    "name":"exec",
	    "description":"Run a command",
	    "input_schema":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}
	  }],
	  "tool_choice":{"type":"auto"},
	  "stream": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", w.Header().Get("Content-Type"))
	}
	bodyText := w.Body.String()
	if !strings.Contains(bodyText, `event: content_block_start`) {
		t.Fatalf("expected content_block_start event, got %s", bodyText)
	}
	if !strings.Contains(bodyText, `"type":"tool_use"`) {
		t.Fatalf("expected tool_use block in stream, got %s", bodyText)
	}
	if !strings.Contains(bodyText, `"type":"input_json_delta"`) {
		t.Fatalf("expected input_json_delta in stream, got %s", bodyText)
	}
	if !strings.Contains(bodyText, `"stop_reason":"tool_use"`) {
		t.Fatalf("expected tool_use stop reason in stream, got %s", bodyText)
	}
	if stream, _ := engine.lastReq["stream"].(bool); !stream {
		t.Fatalf("upstream stream = %#v, want true", engine.lastReq["stream"])
	}
}

func TestTryNativeAnthropicMessagesRelaysSuccessfulResponse(t *testing.T) {
	s := newTestServer(t)
	proxy := &nativeAnthropicTestProxy{
		status: http.StatusOK,
		body:   `{"type":"message","content":[{"type":"text","text":"native"}],"usage":{"input_tokens":4,"output_tokens":2}}`,
		headers: http.Header{
			"Content-Type":        {"application/json"},
			"Request-Id":          {"req_native"},
			"X-Internal-Secret":   {"do-not-forward"},
			"Anthropic-Ratelimit": {"remaining=10"},
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	w := httptest.NewRecorder()

	handled, err := s.tryNativeAnthropicMessages(
		w,
		req,
		api.AnthropicMessageRequest{Model: "test/model", Source: "provider:test"},
		map[string]interface{}{"model": "test/model"},
		proxy,
		4,
	)
	if err != nil {
		t.Fatalf("tryNativeAnthropicMessages returned error: %v", err)
	}
	if !handled || proxy.calls != 1 {
		t.Fatalf("handled=%v calls=%d, want native response handled", handled, proxy.calls)
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"text":"native"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("Request-Id") != "req_native" || w.Header().Get("Anthropic-Ratelimit") != "remaining=10" {
		t.Fatalf("response headers = %#v", w.Header())
	}
	if w.Header().Get("X-Internal-Secret") != "" {
		t.Fatalf("internal upstream header leaked: %#v", w.Header())
	}
}

func TestTryNativeAnthropicMessagesStreamRecordsUpstreamUsage(t *testing.T) {
	s := newTestServer(t)
	stream := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":120,"output_tokens":0}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":9}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")
	proxy := &nativeAnthropicTestProxy{
		status:  http.StatusOK,
		body:    stream,
		headers: http.Header{"Content-Type": {"text/event-stream"}},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	w := httptest.NewRecorder()

	handled, err := s.tryNativeAnthropicMessages(
		w,
		req,
		api.AnthropicMessageRequest{Model: "test/model", Source: "provider:test", Stream: true},
		map[string]interface{}{"model": "test/model"},
		proxy,
		4,
	)
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v, want native stream relayed", handled, err)
	}
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"text_delta"`) {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v", state.Records)
	}
	record := state.Records[0]
	if record.InputTokens != 120 || record.OutputTokens != 9 || record.TotalTokens != 129 {
		t.Fatalf("usage tokens = input %d output %d total %d, want 120/9/129",
			record.InputTokens, record.OutputTokens, record.TotalTokens)
	}
}

func TestTryNativeAnthropicMessagesRecordsCacheInputTokens(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantInput int64
		wantOut   int64
	}{
		{
			name:      "read and creation cache tokens",
			body:      `{"type":"message","content":[{"type":"text","text":"native"}],"usage":{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":8}}`,
			wantInput: 100,
			wantOut:   8,
		},
		{
			name:      "zero uncached input with cache read tokens",
			body:      `{"type":"message","content":[{"type":"text","text":"native"}],"usage":{"input_tokens":0,"cache_read_input_tokens":500,"output_tokens":5}}`,
			wantInput: 500,
			wantOut:   5,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			proxy := &nativeAnthropicTestProxy{
				status:  http.StatusOK,
				body:    tc.body,
				headers: http.Header{"Content-Type": {"application/json"}},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			w := httptest.NewRecorder()

			handled, err := s.tryNativeAnthropicMessages(
				w,
				req,
				api.AnthropicMessageRequest{Model: "test/model", Source: "provider:test"},
				map[string]interface{}{"model": "test/model"},
				proxy,
				4,
			)
			if err != nil || !handled {
				t.Fatalf("handled=%v err=%v, want native response handled", handled, err)
			}
			state, err := s.apiUsage.List(config.APIUsageListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Records) != 1 {
				t.Fatalf("usage records = %#v", state.Records)
			}
			record := state.Records[0]
			wantTotal := tc.wantInput + tc.wantOut
			if record.InputTokens != tc.wantInput || record.OutputTokens != tc.wantOut || record.TotalTokens != wantTotal {
				t.Fatalf("usage tokens = input %d output %d total %d, want %d/%d/%d",
					record.InputTokens, record.OutputTokens, record.TotalTokens,
					tc.wantInput, tc.wantOut, wantTotal)
			}
		})
	}
}

func TestTryNativeAnthropicMessagesStreamRecordsCacheInputTokens(t *testing.T) {
	tests := []struct {
		name      string
		usageJSON string
		deltas    int
		wantInput int64
	}{
		{
			name:      "read and creation cache tokens",
			usageJSON: `{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":1}`,
			wantInput: 100,
		},
		{
			name:      "creation cache tokens only",
			usageJSON: `{"input_tokens":10,"cache_creation_input_tokens":200,"output_tokens":1}`,
			wantInput: 210,
		},
		{
			name:      "stream longer than the usage tail",
			usageJSON: `{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":1}`,
			deltas:    2000,
			wantInput: 100,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			stream := strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"usage":` + tc.usageJSON + `}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
				``,
				strings.Repeat(`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"more"}}`+"\n\n", tc.deltas),
				`event: message_delta`,
				`data: {"type":"message_delta","usage":{"output_tokens":9}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")
			proxy := &nativeAnthropicTestProxy{
				status:  http.StatusOK,
				body:    stream,
				headers: http.Header{"Content-Type": {"text/event-stream"}},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			w := httptest.NewRecorder()

			handled, err := s.tryNativeAnthropicMessages(
				w,
				req,
				api.AnthropicMessageRequest{Model: "test/model", Source: "provider:test", Stream: true},
				map[string]interface{}{"model": "test/model"},
				proxy,
				4,
			)
			if err != nil || !handled {
				t.Fatalf("handled=%v err=%v, want native stream relayed", handled, err)
			}
			state, err := s.apiUsage.List(config.APIUsageListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Records) != 1 {
				t.Fatalf("usage records = %#v", state.Records)
			}
			record := state.Records[0]
			wantTotal := tc.wantInput + 9
			if record.InputTokens != tc.wantInput || record.OutputTokens != 9 || record.TotalTokens != wantTotal {
				t.Fatalf("usage tokens = input %d output %d total %d, want %d/9/%d",
					record.InputTokens, record.OutputTokens, record.TotalTokens,
					tc.wantInput, wantTotal)
			}
		})
	}
}

func TestTryNativeAnthropicMessagesFallsBackOnlyForUnsupportedEndpoint(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s := newTestServer(t)
			proxy := &nativeAnthropicTestProxy{status: status, headers: make(http.Header)}
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			w := httptest.NewRecorder()

			handled, err := s.tryNativeAnthropicMessages(
				w,
				req,
				api.AnthropicMessageRequest{Model: "test/model"},
				map[string]interface{}{"model": "test/model"},
				proxy,
				1,
			)
			if err != nil || handled {
				t.Fatalf("handled=%v err=%v, want Chat Completions fallback", handled, err)
			}
		})
	}

	s := newTestServer(t)
	proxy := &nativeAnthropicTestProxy{
		status:  http.StatusUnauthorized,
		body:    `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`,
		headers: http.Header{"Content-Type": {"application/json"}},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	w := httptest.NewRecorder()
	handled, err := s.tryNativeAnthropicMessages(
		w,
		req,
		api.AnthropicMessageRequest{Model: "test/model"},
		map[string]interface{}{"model": "test/model"},
		proxy,
		1,
	)
	if err != nil || !handled || w.Code != http.StatusUnauthorized {
		t.Fatalf("handled=%v status=%d err=%v, want native authentication error relayed", handled, w.Code, err)
	}
}

func TestHandleAnthropicMessagesProxyStreamRecordsUpstreamUsage(t *testing.T) {
	useIsolatedStorageHome(t)
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-anthropic-usage",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "the answer is 42"},
			}},
			Usage: api.OpenAIUsage{PromptTokens: 120, CompletionTokens: 8, TotalTokens: 128},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{"model":"test/model","messages":[{"role":"user","content":"what is the answer to everything"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if engine.lastReq == nil {
		t.Fatal("proxy request was not made")
	}
	if opts, ok := engine.lastReq["stream_options"].(map[string]interface{}); !ok || opts["include_usage"] != true {
		t.Fatalf("stream_options.include_usage not set in proxy request: %#v", engine.lastReq["stream_options"])
	}
	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v", state.Records)
	}
	record := state.Records[0]
	if record.InputTokens != 120 || record.OutputTokens != 8 {
		t.Fatalf("usage tokens = input %d output %d, want 120/8", record.InputTokens, record.OutputTokens)
	}
	if record.EstimatedRequests != 0 {
		t.Fatalf("estimated requests = %d, want 0 (real usage should not be marked estimated)", record.EstimatedRequests)
	}
}

func TestHandleAnthropicMessagesProxyStreamFallsBackWithoutUpstreamUsage(t *testing.T) {
	useIsolatedStorageHome(t)
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-anthropic-no-usage",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "answer"},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{"model":"test/model","messages":[{"role":"user","content":"what is the answer to everything"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v", state.Records)
	}
	record := state.Records[0]
	if record.EstimatedRequests != 1 {
		t.Fatalf("estimated requests = %d, want 1 (no upstream usage should be marked estimated)", record.EstimatedRequests)
	}
}

func TestHandleAnthropicMessagesProxyStreamRecordsOnMidStreamError(t *testing.T) {
	useIsolatedStorageHome(t)
	// Simulate a stream that sends one content chunk, then breaks.
	streamBody := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"test/model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial answer here\"}}]}\n\n"
	engine := &fakeChatCompletionEngine{
		streamBody: streamBody + "data: [BROKEN",
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v (want 1 record even on stream error)", state.Records)
	}
	record := state.Records[0]
	if record.EstimatedRequests != 1 {
		t.Fatalf("estimated requests = %d, want 1 (mid-stream error should be marked estimated)", record.EstimatedRequests)
	}
	if record.OutputTokens == 0 {
		t.Fatalf("output tokens = 0, want >0 (should estimate from partial stream content)")
	}
}

func TestAnthropicMessagesToOpenAI_PreservesImageBlocks(t *testing.T) {
	base64Image := map[string]interface{}{
		"type":   "image",
		"source": map[string]interface{}{"type": "base64", "media_type": "image/png", "data": "aGk="},
	}
	req := api.AnthropicMessageRequest{
		Model: "test/model",
		Messages: []api.AnthropicMessage{
			{
				Role: "user",
				Content: []interface{}{
					base64Image,
					map[string]interface{}{"type": "text", "text": "what is this?"},
					map[string]interface{}{
						"type":   "image",
						"source": map[string]interface{}{"type": "url", "url": "https://example.com/a.png"},
					},
				},
			},
			{
				Role: "assistant",
				Content: []interface{}{
					map[string]interface{}{"type": "tool_use", "id": "toolu_1", "name": "screenshot"},
					map[string]interface{}{"type": "tool_use", "id": "toolu_2", "name": "pwd"},
				},
			},
			{
				Role: "user",
				Content: []interface{}{
					map[string]interface{}{"type": "tool_result", "tool_use_id": "toolu_1", "content": []interface{}{base64Image}},
					map[string]interface{}{"type": "tool_result", "tool_use_id": "toolu_2", "content": "/tmp"},
				},
			},
		},
	}

	got, err := anthropicMessagesToOpenAI(req)
	if err != nil {
		t.Fatalf("anthropicMessagesToOpenAI returned error: %v", err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	const dataPart = `{"image_url":{"url":"data:image/png;base64,aGk="},"type":"image_url"}`
	want := `[{"content":[` + dataPart + `,{"text":"what is this?","type":"text"},{"image_url":{"url":"https://example.com/a.png"},"type":"image_url"}],"role":"user"},` +
		`{"content":null,"role":"assistant","tool_calls":[{"function":{"arguments":"{}","name":"screenshot"},"id":"toolu_1","type":"function"},{"function":{"arguments":"{}","name":"pwd"},"id":"toolu_2","type":"function"}]},` +
		`{"content":"","name":"screenshot","role":"tool","tool_call_id":"toolu_1"},` +
		`{"content":"/tmp","name":"pwd","role":"tool","tool_call_id":"toolu_2"},` +
		`{"content":[` + dataPart + `],"role":"user"}]`
	if string(data) != want {
		t.Fatalf("messages =\n%s\nwant\n%s", data, want)
	}
}

func TestAnthropicRequestToProxyBodyForwardsDisableParallelToolUse(t *testing.T) {
	cases := []struct {
		name       string
		toolChoice string
		want       interface{}
	}{
		{name: "auto disabled", toolChoice: `{"type":"auto","disable_parallel_tool_use":true}`, want: false},
		{name: "any disabled", toolChoice: `{"type":"any","disable_parallel_tool_use":true}`, want: false},
		{name: "tool disabled", toolChoice: `{"type":"tool","name":"exec","disable_parallel_tool_use":true}`, want: false},
		{name: "explicitly allowed", toolChoice: `{"type":"auto","disable_parallel_tool_use":false}`, want: nil},
		{name: "unset", toolChoice: `{"type":"auto"}`, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{
			  "model": "test/model",
			  "max_tokens": 64,
			  "messages": [{"role":"user","content":"run pwd"}],
			  "tools": [{"name":"exec","input_schema":{"type":"object"}}],
			  "tool_choice": ` + tc.toolChoice + `
			}`
			var req api.AnthropicMessageRequest
			if err := json.Unmarshal([]byte(raw), &req); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			body, err := anthropicRequestToProxyBody(req, inference.Options{}, false)
			if err != nil {
				t.Fatalf("anthropicRequestToProxyBody: %v", err)
			}
			got, ok := body["parallel_tool_calls"]
			if tc.want == nil {
				if ok {
					t.Fatalf("parallel_tool_calls = %#v, want unset", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("parallel_tool_calls = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestAnthropicRequestToProxyBody_OmitsUnsetSamplingParams(t *testing.T) {
	opts := inference.DefaultOptions()

	t.Run("neither set", func(t *testing.T) {
		req := api.AnthropicMessageRequest{
			Model:    "test/model",
			Messages: []api.AnthropicMessage{{Role: "user", Content: "hi"}},
		}
		body, err := anthropicRequestToProxyBody(req, opts, false)
		if err != nil {
			t.Fatalf("anthropicRequestToProxyBody returned error: %v", err)
		}
		if _, ok := body["temperature"]; ok {
			t.Fatalf("expected temperature to be omitted when nil, got %v", body["temperature"])
		}
		if _, ok := body["top_p"]; ok {
			t.Fatalf("expected top_p to be omitted when nil, got %v", body["top_p"])
		}
	})

	t.Run("only temperature set", func(t *testing.T) {
		temp := 0.0
		req := api.AnthropicMessageRequest{
			Model:       "test/model",
			Messages:    []api.AnthropicMessage{{Role: "user", Content: "hi"}},
			Temperature: &temp,
		}
		body, err := anthropicRequestToProxyBody(req, opts, false)
		if err != nil {
			t.Fatalf("anthropicRequestToProxyBody returned error: %v", err)
		}
		if got, ok := body["temperature"]; !ok || got != 0.0 {
			t.Fatalf("temperature = %v (present=%v), want 0.0", got, ok)
		}
		if _, ok := body["top_p"]; ok {
			t.Fatalf("expected top_p to be omitted when nil, got %v", body["top_p"])
		}
	})

	t.Run("only top_p set", func(t *testing.T) {
		topP := 0.8
		req := api.AnthropicMessageRequest{
			Model:    "test/model",
			Messages: []api.AnthropicMessage{{Role: "user", Content: "hi"}},
			TopP:     &topP,
		}
		body, err := anthropicRequestToProxyBody(req, opts, false)
		if err != nil {
			t.Fatalf("anthropicRequestToProxyBody returned error: %v", err)
		}
		if _, ok := body["temperature"]; ok {
			t.Fatalf("expected temperature to be omitted when nil, got %v", body["temperature"])
		}
		if got, ok := body["top_p"]; !ok || got != 0.8 {
			t.Fatalf("top_p = %v (present=%v), want 0.8", got, ok)
		}
	})

	t.Run("both set", func(t *testing.T) {
		temp := 0.5
		topP := 0.85
		req := api.AnthropicMessageRequest{
			Model:       "test/model",
			Messages:    []api.AnthropicMessage{{Role: "user", Content: "hi"}},
			Temperature: &temp,
			TopP:        &topP,
		}
		body, err := anthropicRequestToProxyBody(req, opts, false)
		if err != nil {
			t.Fatalf("anthropicRequestToProxyBody returned error: %v", err)
		}
		if got, ok := body["temperature"]; !ok || got != 0.5 {
			t.Fatalf("temperature = %v (present=%v), want 0.5", got, ok)
		}
		if got, ok := body["top_p"]; !ok || got != 0.85 {
			t.Fatalf("top_p = %v (present=%v), want 0.85", got, ok)
		}
	})
}

func TestAnthropicMessageResponseFromOpenAI_UsesReasoningField(t *testing.T) {
	openAIResp := api.OpenAIChatResponse{
		Model: "test/model",
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:      "assistant",
				Reasoning: "hidden reasoning",
				Content:   "visible answer",
			},
		}},
	}

	got, err := anthropicMessageResponseFromOpenAI("msg_test", "test/model", openAIResp, 5)
	if err != nil {
		t.Fatalf("anthropicMessageResponseFromOpenAI returned error: %v", err)
	}
	if len(got.Content) != 2 || got.Content[0].Type != "thinking" || got.Content[0].Thinking != "hidden reasoning" {
		t.Fatalf("expected thinking block from message.reasoning, got %#v", got.Content)
	}
}

func TestHandleAnthropicMessagesProxyStreamsReasoningField(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Message: &api.Message{
					Role:      "assistant",
					Reasoning: "stream hidden reasoning",
					Content:   "stream visible answer",
				},
			}},
		},
	}
	s := newAnthropicProxyTestServer(t, engine)

	body := `{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"thinking":"stream hidden reasoning"`) {
		t.Fatalf("expected thinking delta from delta.reasoning, got %s", w.Body.String())
	}
}

func TestStreamOpenAIChatAsAnthropicPrefersThinkingOverReasoning(t *testing.T) {
	body := `data: {"choices":[{"index":0,"delta":{"thinking":"from thinking","reasoning":"from reasoning"}}]}` + "\n\ndata: [DONE]\n\n"
	w := httptest.NewRecorder()

	if _, _, _, err := streamOpenAIChatAsAnthropic(w, strings.NewReader(body)); err != nil {
		t.Fatalf("stream conversion failed: %v", err)
	}

	got := w.Body.String()
	if !strings.Contains(got, `"thinking":"from thinking"`) || strings.Contains(got, "from reasoning") {
		t.Fatalf("expected thinking delta from delta.thinking, got %s", got)
	}
}

func TestAnthropicContentBlocksSkipsBlankReasoningContent(t *testing.T) {
	blocks := anthropicContentBlocksFromOpenAIMessage(&api.Message{
		Role:             "assistant",
		ReasoningContent: "\n\n",
		Reasoning:        "hidden reasoning",
		Content:          "visible answer",
	})
	if len(blocks) != 2 || blocks[0].Type != "thinking" || blocks[0].Thinking != "hidden reasoning" {
		t.Fatalf("expected thinking block from message.reasoning, got %#v", blocks)
	}
}

func TestStreamOpenAIChatAsAnthropicToolCallsWithoutIndex(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"NYC\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"id":"call_2","type":"function","function":{"name":"get_time","arguments":"{\"tz\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"function":{"arguments":"\"UTC\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	w := httptest.NewRecorder()

	if _, _, _, err := streamOpenAIChatAsAnthropic(w, strings.NewReader(body)); err != nil {
		t.Fatalf("stream conversion failed: %v", err)
	}

	got := w.Body.String()
	if !strings.Contains(got, `"id":"call_1"`) || !strings.Contains(got, `"name":"get_weather"`) {
		t.Fatalf("expected first tool_use block for call_1, got:\n%s", got)
	}
	if !strings.Contains(got, `"id":"call_2"`) || !strings.Contains(got, `"name":"get_time"`) {
		t.Fatalf("expected second tool_use block for call_2, got:\n%s", got)
	}
	if !strings.Contains(got, `"partial_json":"{\"city\":\"NYC\"}"`) {
		t.Fatalf("expected call_1 arguments to stay intact, got:\n%s", got)
	}
	if !strings.Contains(got, `"partial_json":"{\"tz\":\"UTC\"}"`) {
		t.Fatalf("expected call_2 arguments to stay intact, got:\n%s", got)
	}
}

func TestStreamOpenAIChatAsAnthropicToolCallsWithoutIndexOrID(t *testing.T) {
	body := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"NYC\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"type":"function","function":{"name":"get_time","arguments":"{\"tz\":\"UTC\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	w := httptest.NewRecorder()

	if _, _, _, err := streamOpenAIChatAsAnthropic(w, strings.NewReader(body)); err != nil {
		t.Fatalf("stream conversion failed: %v", err)
	}

	got := w.Body.String()
	if !strings.Contains(got, `"name":"get_weather"`) || !strings.Contains(got, `"name":"get_time"`) {
		t.Fatalf("expected both tool_use blocks when index and id are omitted, got:\n%s", got)
	}
	if !strings.Contains(got, `"partial_json":"{\"city\":\"NYC\"}"`) || !strings.Contains(got, `"partial_json":"{\"tz\":\"UTC\"}"`) {
		t.Fatalf("expected both tool call arguments to stay separate, got:\n%s", got)
	}
}

func TestObservabilityAnthropicCacheCreationOnlyUsage(t *testing.T) {
	s := newTestServer(t)
	handler := s.observabilityMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"usage":{"input_tokens":10,"cache_creation_input_tokens":200,"output_tokens":8}}`))
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"test/model"}`)))

	list, err := s.observability.ListRequests(context.Background(), observability.RequestFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].InputTokens != 210 {
		t.Fatalf("observability records = %#v, want one with 210 input tokens", list.Items)
	}
}

func TestAnthropicMessageResponseFromOpenAI_Refusal(t *testing.T) {
	t.Run("refusal text with stop finish_reason", func(t *testing.T) {
		finishStop := "stop"
		openAIResp := api.OpenAIChatResponse{
			Model: "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:    "assistant",
					Content: nil,
					Refusal: "I cannot help with that.",
				},
				FinishReason: &finishStop,
			}},
		}

		got, err := anthropicMessageResponseFromOpenAI("msg_refusal", "test/model", openAIResp, 5)
		if err != nil {
			t.Fatalf("anthropicMessageResponseFromOpenAI returned error: %v", err)
		}
		if got.StopReason != "refusal" {
			t.Fatalf("stop_reason = %q, want refusal", got.StopReason)
		}
		if len(got.Content) != 1 || got.Content[0].Type != "text" || got.Content[0].Text != "I cannot help with that." {
			t.Fatalf("content = %#v, want single text block with refusal text", got.Content)
		}
	})

	t.Run("content_filter finish_reason", func(t *testing.T) {
		finishFilter := "content_filter"
		openAIResp := api.OpenAIChatResponse{
			Model: "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:    "assistant",
					Content: "Partial output",
				},
				FinishReason: &finishFilter,
			}},
		}

		got, err := anthropicMessageResponseFromOpenAI("msg_filter", "test/model", openAIResp, 5)
		if err != nil {
			t.Fatalf("anthropicMessageResponseFromOpenAI returned error: %v", err)
		}
		if got.StopReason != "refusal" {
			t.Fatalf("stop_reason = %q, want refusal", got.StopReason)
		}
	})
}

func TestStreamOpenAIChatAsAnthropic_Refusal(t *testing.T) {
	t.Run("streamed refusal delta", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"role":"assistant","refusal":"I cannot "}}]}`,
			`data: {"choices":[{"index":0,"delta":{"refusal":"help with that."}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"
		w := httptest.NewRecorder()

		if _, _, _, err := streamOpenAIChatAsAnthropic(w, strings.NewReader(body)); err != nil {
			t.Fatalf("stream conversion failed: %v", err)
		}

		got := w.Body.String()
		if !strings.Contains(got, `"text":"I cannot "`) || !strings.Contains(got, `"text":"help with that."`) {
			t.Fatalf("expected streamed refusal text deltas, got:\n%s", got)
		}
		if !strings.Contains(got, `"stop_reason":"refusal"`) {
			t.Fatalf("expected stop_reason=refusal, got:\n%s", got)
		}
	})

	t.Run("content_filter finish_reason", func(t *testing.T) {
		body := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"Partial"}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"content_filter"}]}`,
			`data: [DONE]`,
		}, "\n\n") + "\n\n"
		w := httptest.NewRecorder()

		if _, _, _, err := streamOpenAIChatAsAnthropic(w, strings.NewReader(body)); err != nil {
			t.Fatalf("stream conversion failed: %v", err)
		}

		got := w.Body.String()
		if !strings.Contains(got, `"stop_reason":"refusal"`) {
			t.Fatalf("expected stop_reason=refusal for content_filter, got:\n%s", got)
		}
	})
}

func TestAnthropicMessagesToolUsePreservesInt64Precision(t *testing.T) {
	const exactID = "9007199254740993" // 2^53 + 1; float64 rounds this to 9007199254740992

	t.Run("request history and response tool_use", func(t *testing.T) {
		var capturedReq map[string]interface{}
		engine := &delayedAnthropicStreamEngine{
			body: io.NopCloser(strings.NewReader(`{
				"id": "chatcmpl_1",
				"object": "chat.completion",
				"model": "test/model",
				"choices": [{
					"index": 0,
					"message": {
						"role": "assistant",
						"tool_calls": [{
							"id": "call_resp",
							"type": "function",
							"function": {
								"name": "lookup_order",
								"arguments": "{\"order_id\":9007199254740993}"
							}
						}]
					},
					"finish_reason": "tool_calls"
				}],
				"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
			}`)),
		}
		s := newAnthropicProxyTestServer(t, engine)

		reqBody := `{
			"model": "test/model",
			"source": "local",
			"max_tokens": 128,
			"tools": [{
				"name": "lookup_order",
				"description": "Look up an order by ID",
				"input_schema": {"type": "object", "properties": {"order_id": {"type": "integer"}}}
			}],
			"messages": [
				{"role": "user", "content": "check my order"},
				{"role": "assistant", "content": [{
					"type": "tool_use",
					"id": "toolu_hist",
					"name": "lookup_order",
					"input": {"order_id": 9007199254740993}
				}]},
				{"role": "user", "content": [{
					"type": "tool_result",
					"tool_use_id": "toolu_hist",
					"content": "pending"
				}]}
			]
		}`
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
		s.handleAnthropicMessages(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}

		capturedReq = engine.lastReq
		reqJSON, err := json.Marshal(capturedReq)
		if err != nil {
			t.Fatalf("marshal captured request: %v", err)
		}
		if !strings.Contains(string(reqJSON), exactID) {
			t.Fatalf("forwarded OpenAI request lost 64-bit integer precision: %s", string(reqJSON))
		}
		if !strings.Contains(rec.Body.String(), `"order_id":`+exactID) {
			t.Fatalf("Anthropic response lost 64-bit integer precision: %s", rec.Body.String())
		}
	})

	t.Run("parseToolArguments and toolArgumentsJSONStringForTool", func(t *testing.T) {
		parsed := parseToolArguments(`{"order_id":9007199254740993}`)
		marshaled, err := json.Marshal(parsed)
		if err != nil {
			t.Fatalf("marshal parsed: %v", err)
		}
		if string(marshaled) != `{"order_id":9007199254740993}` {
			t.Fatalf("parseToolArguments = %s, want exact 64-bit integer", string(marshaled))
		}

		tool := api.Tool{
			Type: "function",
			Function: api.ToolFunction{
				Name: "lookup_order",
				Parameters: map[string]interface{}{
					"type":       "object",
					"required":   []interface{}{"order_id"},
					"properties": map[string]interface{}{"order_id": map[string]interface{}{"type": "integer"}},
				},
			},
		}
		wrapped := toolArgumentsJSONStringForTool("9007199254740993", tool)
		if wrapped != `{"order_id":9007199254740993}` {
			t.Fatalf("toolArgumentsJSONStringForTool = %s, want exact 64-bit integer", wrapped)
		}
	})
}
