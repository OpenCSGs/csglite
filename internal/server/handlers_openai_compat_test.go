package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

type rawResponseChatEngine struct {
	mu      sync.Mutex
	lastReq map[string]interface{}
	do      func(reqBody map[string]interface{}) (*http.Response, error)
}

func (e *rawResponseChatEngine) Generate(context.Context, string, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *rawResponseChatEngine) Chat(context.Context, []inference.Message, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *rawResponseChatEngine) Close() error { return nil }

func (e *rawResponseChatEngine) ModelName() string { return "test/model" }

func (e *rawResponseChatEngine) ChatCompletion(_ context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	e.mu.Lock()
	e.lastReq = reqBody
	e.mu.Unlock()
	return e.do(reqBody)
}

type failingReadCloser struct {
	prefix []byte
	sent   bool
	err    error
}

func (r *failingReadCloser) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		r.sent = true
		n := copy(p, r.prefix)
		return n, nil
	}
	return 0, r.err
}

func (r *failingReadCloser) Close() error { return nil }

func TestHandleOpenAIChatCompletionsPreservesStandardAndExtensionParamsWithoutInjectingSamplingDefaults(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-compat",
			Object:  "chat.completion",
			Created: 123,
			Model:   "James/DeepSeek-V4.1-Flash-1017",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: `{"tasks":[]}`},
			}},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["James/DeepSeek-V4.1-Flash-1017"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}

	body := `{
	  "model": "James/DeepSeek-V4.1-Flash-1017",
	  "messages": [{"role": "user", "content": "Create a structured plan"}],
	  "stream": false,
	  "max_completion_tokens": 4096,
	  "reasoning_effort": "low",
	  "thinking": {"type": "disabled"},
	  "enable_thinking": false,
	  "presence_penalty": 0.2,
	  "frequency_penalty": 0.1,
	  "n": 1,
	  "user": "planner-agent",
	  "store": false,
	  "metadata": {"task": "ppt"},
	  "service_tier": "auto",
	  "stop": "\nEND",
	  "response_format": {"type": "json_object"},
	  "top_k": 20,
	  "min_p": 0.05,
	  "id_slot": 99,
	  "lora": "/etc/passwd",
	  "api_key": "secret-leak"
	}`

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	got := engine.lastReq
	if _, hasTemp := got["temperature"]; hasTemp {
		t.Fatalf("temperature should not be injected when omitted by client, got %#v", got["temperature"])
	}
	if _, hasTopP := got["top_p"]; hasTopP {
		t.Fatalf("top_p should not be injected when omitted by client, got %#v", got["top_p"])
	}
	if _, hasMaxTokens := got["max_tokens"]; hasMaxTokens {
		t.Fatalf("max_tokens should not be synthesized when only max_completion_tokens is sent, got %#v", got["max_tokens"])
	}
	if got["max_completion_tokens"] != 4096 {
		t.Fatalf("max_completion_tokens = %#v, want 4096", got["max_completion_tokens"])
	}
	if got["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %#v, want low", got["reasoning_effort"])
	}
	if thinking, ok := got["thinking"].(map[string]interface{}); !ok || thinking["type"] != "disabled" {
		t.Fatalf("thinking = %#v, want {type:disabled}", got["thinking"])
	}
	if got["enable_thinking"] != false {
		t.Fatalf("enable_thinking = %#v, want false", got["enable_thinking"])
	}
	if got["presence_penalty"] != 0.2 || got["frequency_penalty"] != 0.1 {
		t.Fatalf("penalties = (%#v, %#v), want (0.2, 0.1)", got["presence_penalty"], got["frequency_penalty"])
	}
	if got["n"] != 1 || got["user"] != "planner-agent" || got["store"] != false || got["service_tier"] != "auto" {
		t.Fatalf("standard fields not preserved: %#v", got)
	}
	if stop, ok := got["stop"].([]string); !ok || len(stop) != 1 || stop[0] != "\nEND" {
		t.Fatalf("stop = %#v, want [\"\\nEND\"]", got["stop"])
	}
	if got["top_k"] != float64(20) || got["min_p"] != 0.05 {
		t.Fatalf("safe extension params lost: top_k=%#v min_p=%#v", got["top_k"], got["min_p"])
	}
	for _, blocked := range []string{"id_slot", "lora", "api_key"} {
		if _, exists := got[blocked]; exists {
			t.Fatalf("blocked internal/security key %q leaked into proxy body: %#v", blocked, got)
		}
	}
}

func TestHandleOpenAIChatCompletionsPreservesExplicitZeroTemperatureWithoutInjectingTopP(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-temp0",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "ok"},
			}},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "test/model",
		"messages": [{"role": "user", "content": "hi"}],
		"temperature": 0
	}`))
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if engine.lastReq["temperature"] != float64(0) {
		t.Fatalf("temperature = %#v, want 0", engine.lastReq["temperature"])
	}
	if _, hasTopP := engine.lastReq["top_p"]; hasTopP {
		t.Fatalf("top_p should remain omitted when client sent only temperature, got %#v", engine.lastReq["top_p"])
	}
}

func TestHandleOpenAIChatCompletionsDisableThinkingHeaderSetsDeepSeekThinkingField(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-ds",
			Object:  "chat.completion",
			Created: 123,
			Model:   "James/DeepSeek-V4.1-Flash-1017",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "ok"},
			}},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["James/DeepSeek-V4.1-Flash-1017"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "James/DeepSeek-V4.1-Flash-1017",
		"messages": [{"role": "user", "content": "hi"}]
	}`))
	req.Header.Set("X-CSGHUB-Disable-Thinking", "true")
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	kwargs, ok := engine.lastReq["chat_template_kwargs"].(map[string]interface{})
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("chat_template_kwargs = %#v, want enable_thinking=false", engine.lastReq["chat_template_kwargs"])
	}
	thinking, ok := engine.lastReq["thinking"].(map[string]interface{})
	if !ok || thinking["type"] != "disabled" {
		t.Fatalf("thinking = %#v, want {type:disabled}", engine.lastReq["thinking"])
	}
}

func TestHandleOpenAIChatCompletionsNonStreamRejectsReadFailureEmptyInvalidAndErrorBody(t *testing.T) {
	cases := []struct {
		name       string
		resp       *http.Response
		wantStatus int
		wantSubstr string
	}{
		{
			name: "read error does not send HTTP 200 empty body",
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       &failingReadCloser{err: errors.New("connection reset by peer")},
			},
			wantStatus: http.StatusBadGateway,
			wantSubstr: "reading upstream response failed",
		},
		{
			name: "empty upstream body returns 502",
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader("   ")),
			},
			wantStatus: http.StatusBadGateway,
			wantSubstr: "empty response body",
		},
		{
			name: "invalid truncated JSON returns 502",
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"chatcmpl-1","choices":[`)),
			},
			wantStatus: http.StatusBadGateway,
			wantSubstr: "invalid JSON response",
		},
		{
			name: "HTTP 200 error envelope without choices returns error status",
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"backend overloaded","type":"server_error"}}`)),
			},
			wantStatus: http.StatusBadGateway,
			wantSubstr: "backend overloaded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &rawResponseChatEngine{
				do: func(map[string]interface{}) (*http.Response, error) {
					return tc.resp, nil
				},
			}
			s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
			s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
				"model": "test/model",
				"messages": [{"role": "user", "content": "hi"}],
				"stream": false
			}`))
			w := httptest.NewRecorder()
			s.handleOpenAIChatCompletions(w, req)

			if w.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			var payload struct {
				Error struct {
					Message string `json:"message"`
					Type    string `json:"type"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
				t.Fatalf("error body is not valid JSON: %v (body=%q)", err, w.Body.String())
			}
			if !strings.Contains(payload.Error.Message, tc.wantSubstr) {
				t.Fatalf("error message = %q, want substring %q", payload.Error.Message, tc.wantSubstr)
			}
		})
	}
}

func TestHandleOpenAIChatCompletionsProxyStreamEmitsErrorEventOnReadFailure(t *testing.T) {
	firstChunk := "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"test/model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n"
	engine := &rawResponseChatEngine{
		do: func(map[string]interface{}) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body: &failingReadCloser{
					prefix: []byte(firstChunk),
					err:    errors.New("unexpected EOF"),
				},
			}, nil
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "test/model",
		"messages": [{"role": "user", "content": "hi"}],
		"stream": true
	}`))
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	body := w.Body.String()
	if !strings.Contains(body, `"content":"hello"`) {
		t.Fatalf("missing initial streamed chunk: %s", body)
	}
	if !strings.Contains(body, `"upstream stream interrupted: unexpected EOF"`) {
		t.Fatalf("missing SSE error event on mid-stream failure: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("missing [DONE] terminator after stream error: %s", body)
	}
}

func TestHandleOpenAIChatCompletionsWithToolsStreamIncludesToolIndexReasoningAndUsage(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-tools-sse",
			Object:  "chat.completion",
			Created: 456,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:             "assistant",
					Content:          nil,
					ReasoningContent: "deciding tool call",
					ToolCalls: []api.ToolCall{{
						ID:   "call_1",
						Type: "function",
						Function: api.ToolFunction{
							Name:      "search_docs",
							Arguments: `{"q":"plan"}`,
						},
					}},
				},
			}},
			Usage: api.OpenAIUsage{
				PromptTokens:     30,
				CompletionTokens: 12,
				TotalTokens:      42,
			},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "test/model",
		"messages": [{"role": "user", "content": "find docs"}],
		"tools": [{"type":"function","function":{"name":"search_docs","strict":true,"parameters":{"type":"object"}}}],
		"stream": true
	}`))
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	// Verify tool strict flag survived request marshaling.
	tools, ok := engine.lastReq["tools"].([]api.Tool)
	if !ok || len(tools) != 1 || tools[0].Function.Strict == nil || !*tools[0].Function.Strict {
		t.Fatalf("tools strict flag lost: %#v", engine.lastReq["tools"])
	}

	body := w.Body.String()
	if !strings.Contains(body, `"reasoning_content":"deciding tool call"`) {
		t.Fatalf("missing reasoning_content in synthesized SSE: %s", body)
	}
	if !strings.Contains(body, `"index":0,"id":"call_1"`) {
		t.Fatalf("missing tool_calls[].index in synthesized SSE: %s", body)
	}
	if !strings.Contains(body, `"prompt_tokens":30,"completion_tokens":12,"total_tokens":42`) {
		t.Fatalf("missing usage chunk in synthesized SSE: %s", body)
	}
	if !strings.Contains(body, "data: [DONE]\n\n") {
		t.Fatalf("missing [DONE] marker: %s", body)
	}
}

func TestHandleOpenAIChatCompletionsWithToolsStreamPreHeaderErrorReturnsHTTPStatus(t *testing.T) {
	engine := &rawResponseChatEngine{
		do: func(map[string]interface{}) (*http.Response, error) {
			return nil, inference.NewHTTPStatusError(http.StatusBadRequest, "invalid tool schema")
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model": "test/model",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [{"type":"function","function":{"name":"ping"}}],
		"stream": true
	}`))
	w := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid tool schema") {
		t.Fatalf("body = %s, want upstream error message", w.Body.String())
	}
}

func TestEdgeInferenceHandlerStructuredPlanConcurrentRequests(t *testing.T) {
	var mu sync.Mutex
	seen := 0
	engine := &rawResponseChatEngine{
		do: func(reqBody map[string]interface{}) (*http.Response, error) {
			mu.Lock()
			seen++
			mu.Unlock()
			if _, hasTemp := reqBody["temperature"]; hasTemp {
				return nil, errors.New("unexpected default temperature")
			}
			if _, hasTopP := reqBody["top_p"]; hasTopP {
				return nil, errors.New("unexpected default top_p")
			}
			if reqBody["max_completion_tokens"] != 2048 {
				return nil, errors.New("missing max_completion_tokens")
			}
			format, _ := reqBody["response_format"].(map[string]interface{})
			if format["type"] != "json_schema" {
				return nil, errors.New("missing response_format json_schema")
			}
			respBytes, _ := json.Marshal(api.OpenAIChatResponse{
				ID:      "chatcmpl-edge",
				Object:  "chat.completion",
				Created: 789,
				Model:   "James/DeepSeek-V4.1-Flash-1017",
				Choices: []api.OpenAIChoice{{
					Index: 0,
					Message: &api.Message{
						Role:    "assistant",
						Content: `{"steps":[{"id":"1","title":"Outline PPT"}]}`,
					},
				}},
				Usage: api.OpenAIUsage{PromptTokens: 20, CompletionTokens: 15, TotalTokens: 35},
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(bytes.NewReader(respBytes)),
			}, nil
		},
	}

	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["James/DeepSeek-V4.1-Flash-1017"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}
	handler := (edgeHost{s}).InferenceHandler()

	payload := `{
	  "model": "James/DeepSeek-V4.1-Flash-1017",
	  "messages": [
	    {"role": "system", "content": "Return JSON plan only."},
	    {"role": "user", "content": "Plan a 10-page annual summary PPT."}
	  ],
	  "stream": false,
	  "max_completion_tokens": 2048,
	  "thinking": {"type": "disabled"},
	  "response_format": {
	    "type": "json_schema",
	    "json_schema": {
	      "name": "plan",
	      "schema": {"type": "object", "properties": {"steps": {"type": "array"}}, "required": ["steps"]}
	    }
	  }
	}`

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errs <- errors.New(w.Body.String())
				return
			}
			var resp api.OpenAIChatResponse
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				errs <- err
				return
			}
			if len(resp.Choices) != 1 || resp.Choices[0].Message == nil {
				errs <- errors.New("missing choice message")
				return
			}
			var plan struct {
				Steps []struct {
					ID string `json:"id"`
				} `json:"steps"`
			}
			if err := json.Unmarshal([]byte(contentAsString(resp.Choices[0].Message.Content)), &plan); err != nil || len(plan.Steps) != 1 {
				errs <- errors.New("invalid structured plan JSON")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent edge request failed: %v", err)
	}
	if seen != 4 {
		t.Fatalf("handled %d requests, want 4", seen)
	}
}

func TestHandleOpenAIChatCompletionsToolModePreservesRefusal(t *testing.T) {
	const refusalText = "I cannot help with that."
	upstreamBody := `{"id":"chatcmpl-refusal","object":"chat.completion","created":123,"model":"test/model","choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"I cannot help with that."},"finish_reason":"stop"}]}`

	newServer := func() *Server {
		engine := &rawResponseChatEngine{
			do: func(map[string]interface{}) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(upstreamBody)),
				}, nil
			},
		}
		s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
		s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}
		return s
	}

	t.Run("non-streaming", func(t *testing.T) {
		s := newServer()
		reqBody := `{"model":"test/model","source":"local","messages":[{"role":"user","content":"do something unsafe"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"stream":false}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
		w := httptest.NewRecorder()
		s.handleOpenAIChatCompletions(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var resp struct {
			Choices []struct {
				Message map[string]interface{} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if len(resp.Choices) != 1 {
			t.Fatalf("choices len = %d, want 1", len(resp.Choices))
		}
		if got := resp.Choices[0].Message["refusal"]; got != refusalText {
			t.Fatalf("choices[0].message.refusal = %#v, want %q", got, refusalText)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		s := newServer()
		reqBody := `{"model":"test/model","source":"local","messages":[{"role":"user","content":"do something unsafe"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"stream":true}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
		w := httptest.NewRecorder()
		s.handleOpenAIChatCompletions(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var sawRefusal bool
		for _, line := range strings.Split(w.Body.String(), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimPrefix(line, "data: ")
			if payload == "[DONE]" {
				continue
			}
			var chunk struct {
				Choices []struct {
					Delta map[string]interface{} `json:"delta"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				t.Fatalf("unmarshal SSE chunk %q: %v", payload, err)
			}
			if len(chunk.Choices) > 0 && chunk.Choices[0].Delta["refusal"] == refusalText {
				sawRefusal = true
			}
		}
		if !sawRefusal {
			t.Fatalf("expected SSE stream to emit refusal delta %q; body=%s", refusalText, w.Body.String())
		}
	})

	t.Run("multi-turn request forwarding", func(t *testing.T) {
		var capturedBody map[string]interface{}
		engine := &rawResponseChatEngine{
			do: func(body map[string]interface{}) (*http.Response, error) {
				capturedBody = body
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(upstreamBody)),
				}, nil
			},
		}
		s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
		s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

		reqBody := `{"model":"test/model","source":"local","messages":[{"role":"user","content":"do something unsafe"},{"role":"assistant","content":null,"refusal":"I cannot help with that."},{"role":"user","content":"okay, something safe"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"stream":false}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
		w := httptest.NewRecorder()
		s.handleOpenAIChatCompletions(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		msgs, ok := capturedBody["messages"].([]map[string]interface{})
		if !ok || len(msgs) != 3 {
			t.Fatalf("proxied messages = %#v, want 3 messages", capturedBody["messages"])
		}
		if msgs[1]["role"] != "assistant" || msgs[1]["content"] != nil || msgs[1]["refusal"] != refusalText {
			t.Fatalf("proxied assistant history message = %#v, want role=assistant, content=nil, refusal=%q", msgs[1], refusalText)
		}
	})
}
