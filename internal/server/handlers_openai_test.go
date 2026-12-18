package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/cloud"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/pkg/api"
)

type fakeChatCompletionEngine struct {
	resp       api.OpenAIChatResponse
	lastReq    map[string]interface{}
	streamBody string
}

type fakeNativeToolStreamingEngine struct {
	*fakeChatCompletionEngine
}

func (e *fakeNativeToolStreamingEngine) SupportsNativeToolStreaming() bool {
	return true
}

type chunkedOpenAIStreamReader struct {
	chunks []string
}

func (r *chunkedOpenAIStreamReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[0])
	r.chunks = r.chunks[1:]
	return n, nil
}

type trackingFlushResponseWriter struct {
	*httptest.ResponseRecorder
	flushedBodies []string
}

func (w *trackingFlushResponseWriter) Flush() {
	w.flushedBodies = append(w.flushedBodies, w.Body.String())
	w.ResponseRecorder.Flush()
}

func (e *fakeChatCompletionEngine) Generate(context.Context, string, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *fakeChatCompletionEngine) Chat(context.Context, []inference.Message, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *fakeChatCompletionEngine) Close() error { return nil }

func (e *fakeChatCompletionEngine) ModelName() string { return "test/model" }

func (e *fakeChatCompletionEngine) ChatCompletion(_ context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	e.lastReq = reqBody
	if stream, _ := reqBody["stream"].(bool); stream {
		if e.streamBody != "" {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(e.streamBody)),
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			}, nil
		}
		var body strings.Builder
		for _, choice := range e.resp.Choices {
			delta := choice.Message
			if delta == nil {
				delta = choice.Delta
			}
			chunk := api.OpenAIChatResponse{
				ID:      e.resp.ID,
				Object:  "chat.completion.chunk",
				Created: e.resp.Created,
				Model:   e.resp.Model,
				Choices: []api.OpenAIChoice{{
					Index: choice.Index,
					Delta: delta,
				}},
			}
			data, err := json.Marshal(chunk)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&body, "data: %s\n\n", data)

			finishReason := openAIChoiceFinishReason(choice)
			finishChunk := api.OpenAIChatResponse{
				ID:      e.resp.ID,
				Object:  "chat.completion.chunk",
				Created: e.resp.Created,
				Model:   e.resp.Model,
				Choices: []api.OpenAIChoice{{
					Index:        choice.Index,
					Delta:        &api.Message{Role: "assistant", Content: ""},
					FinishReason: &finishReason,
				}},
				Usage: e.resp.Usage,
			}
			data, err = json.Marshal(finishChunk)
			if err != nil {
				return nil, err
			}
			fmt.Fprintf(&body, "data: %s\n\n", data)
		}
		body.WriteString("data: [DONE]\n\n")
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body.String())),
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}, nil
	}
	data, err := json.Marshal(e.resp)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(data)),
		Header:     make(http.Header),
	}, nil
}

func TestOpenAIStreamWriterFlushesEachUpstreamChunk(t *testing.T) {
	reader := &chunkedOpenAIStreamReader{chunks: []string{
		"data: first\n\n",
		"data: second\n\n",
		"data: [DONE]\n\n",
	}}
	recorder := &trackingFlushResponseWriter{ResponseRecorder: httptest.NewRecorder()}

	if _, err := io.Copy(openAIStreamWriter{ResponseWriter: recorder}, reader); err != nil {
		t.Fatalf("copy stream: %v", err)
	}

	if len(recorder.flushedBodies) != 3 {
		t.Fatalf("flush count = %d, want 3", len(recorder.flushedBodies))
	}
	for i, want := range []string{"data: first\n\n", "data: second\n\n", "data: [DONE]\n\n"} {
		if !strings.HasSuffix(recorder.flushedBodies[i], want) {
			t.Fatalf("flush %d body = %q, want suffix %q", i, recorder.flushedBodies[i], want)
		}
	}
}

func TestOpenAIStreamEnabled(t *testing.T) {
	enabled := true
	disabled := false
	tests := []struct {
		name           string
		requested      *bool
		defaultEnabled bool
		want           bool
	}{
		{name: "omitted uses disabled default", requested: nil, defaultEnabled: false, want: false},
		{name: "omitted uses enabled default", requested: nil, defaultEnabled: true, want: true},
		{name: "explicit true overrides default", requested: &enabled, defaultEnabled: false, want: true},
		{name: "explicit false overrides default", requested: &disabled, defaultEnabled: true, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := openAIStreamEnabled(tt.requested, tt.defaultEnabled); got != tt.want {
				t.Fatalf("openAIStreamEnabled() = %t, want %t", got, tt.want)
			}
		})
	}
}

type fakeEmbeddingsEngine struct {
	resp    api.OpenAIEmbeddingsResponse
	lastReq map[string]interface{}
}

func (e *fakeEmbeddingsEngine) Generate(context.Context, string, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *fakeEmbeddingsEngine) Chat(context.Context, []inference.Message, inference.Options, inference.TokenCallback) (string, error) {
	return "", nil
}

func (e *fakeEmbeddingsEngine) Close() error { return nil }

func (e *fakeEmbeddingsEngine) ModelName() string { return "BAAI/bge-m3" }

func (e *fakeEmbeddingsEngine) Embeddings(_ context.Context, reqBody map[string]interface{}) (*http.Response, error) {
	e.lastReq = reqBody
	data, err := json.Marshal(e.resp)
	if err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(data)),
		Header:     make(http.Header),
	}, nil
}

func newCloudOpenAIAPIServer(t *testing.T, expectedToken string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"id":           "cloud/model",
						"object":       "model",
						"created":      456,
						"owned_by":     "opencsg",
						"task":         "text-generation",
						"display_name": "Cloud Model",
						"public":       true,
					},
				},
			})
		case "/v1/chat/completions":
			if expectedToken != "" {
				if got := r.Header.Get("Authorization"); got != "Bearer "+expectedToken {
					t.Fatalf("Authorization = %q, want %q", got, "Bearer "+expectedToken)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				ID:      "chatcmpl-cloud",
				Object:  "chat.completion",
				Created: 789,
				Model:   "cloud/model",
				Choices: []api.OpenAIChoice{{
					Index: 0,
					Message: &api.Message{
						Role:    "assistant",
						Content: "cloud reply",
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestNormalizeOpenAIToolResponseFromJSONText(t *testing.T) {
	tools := []api.Tool{{
		Type: "function",
		Function: api.ToolFunction{
			Name:       "get_weather",
			Parameters: map[string]interface{}{"type": "object", "required": []interface{}{"city"}},
		},
	}}
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:    "assistant",
				Content: "{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Beijing\"}}",
			},
		}},
	}

	got := normalizeOpenAIToolResponse(resp, tools)
	if got.Choices[0].Message == nil || len(got.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected synthesized tool call, got %#v", got.Choices[0].Message)
	}
	call := got.Choices[0].Message.ToolCalls[0]
	if call.Function.Name != "get_weather" {
		t.Fatalf("unexpected tool name: %#v", call.Function.Name)
	}
	if call.Function.Arguments != "{\"city\":\"Beijing\"}" {
		t.Fatalf("unexpected arguments payload: %#v", call.Function.Arguments)
	}
	if got.Choices[0].Message.Content != nil {
		t.Fatalf("expected response content to be cleared, got %#v", got.Choices[0].Message.Content)
	}
	if got.Choices[0].FinishReason == nil || *got.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected finish reason: %#v", got.Choices[0].FinishReason)
	}
}

func TestNormalizeOpenAIToolResponseFromBareToolName(t *testing.T) {
	tools := []api.Tool{{
		Type: "function",
		Function: api.ToolFunction{
			Name:       "get_time",
			Parameters: map[string]interface{}{"type": "object", "properties": map[string]interface{}{}},
		},
	}}
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:    "assistant",
				Content: "get_time",
			},
		}},
	}

	got := normalizeOpenAIToolResponse(resp, tools)
	if got.Choices[0].Message == nil || len(got.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected synthesized tool call, got %#v", got.Choices[0].Message)
	}
	call := got.Choices[0].Message.ToolCalls[0]
	if call.Function.Name != "get_time" {
		t.Fatalf("unexpected tool name: %#v", call.Function.Name)
	}
	if call.Function.Arguments != "{}" {
		t.Fatalf("unexpected arguments payload: %#v", call.Function.Arguments)
	}
}

func TestHandleOpenAIEmbeddingsProxiesLocalEmbeddingEngine(t *testing.T) {
	engine := &fakeEmbeddingsEngine{
		resp: api.OpenAIEmbeddingsResponse{
			Object: "list",
			Model:  "BAAI/bge-m3",
			Data: []api.OpenAIEmbeddingObject{{
				Object:    "embedding",
				Embedding: []float64{0.1, 0.2, 0.3},
				Index:     0,
			}},
			Usage: api.OpenAIUsage{PromptTokens: 3, TotalTokens: 3},
		},
	}
	cfg := &config.Config{ModelDir: t.TempDir()}
	s := newTestServerWithConfig(t, cfg)
	s.engines[engineCacheKey("BAAI/bge-m3", engineModeEmbed)] = &managedEngine{
		engine:    engine,
		lastUsed:  time.Now(),
		keepAlive: DefaultKeepAlive,
	}

	body := `{"model":"BAAI/bge-m3","input":["hello","world"],"encoding_format":"float","source":"local"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIEmbeddings(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	var resp api.OpenAIEmbeddingsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("unexpected embeddings response: %#v", resp)
	}
	embedding, ok := resp.Data[0].Embedding.([]interface{})
	if !ok || len(embedding) != 3 {
		t.Fatalf("unexpected embeddings response: %#v", resp)
	}
	if engine.lastReq["model"] != "BAAI/bge-m3" {
		t.Fatalf("model was not forwarded: %#v", engine.lastReq["model"])
	}
	if engine.lastReq["encoding_format"] != "float" {
		t.Fatalf("encoding_format was not preserved: %#v", engine.lastReq["encoding_format"])
	}
	if _, ok := engine.lastReq["source"]; ok {
		t.Fatalf("source should not be forwarded upstream: %#v", engine.lastReq)
	}
}

func TestHandleChatWithEmbeddingModelReturnsEmbeddingJSON(t *testing.T) {
	engine := &fakeEmbeddingsEngine{
		resp: api.OpenAIEmbeddingsResponse{
			Object: "list",
			Model:  "BAAI/bge-m3",
			Data: []api.OpenAIEmbeddingObject{{
				Object:    "embedding",
				Embedding: []float64{0.1, 0.2},
				Index:     0,
			}},
			Usage: api.OpenAIUsage{PromptTokens: 2, TotalTokens: 2},
		},
	}
	cfg := &config.Config{ModelDir: t.TempDir()}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:   "BAAI",
		Name:        "bge-m3",
		Format:      model.FormatPyTorch,
		Files:       []string{"pytorch_model.bin"},
		PipelineTag: "feature-extraction",
	}); err != nil {
		t.Fatalf("save manifest: %v", err)
	}

	s := newTestServerWithConfig(t, cfg)
	s.engines[engineCacheKey("BAAI/bge-m3", engineModeEmbed)] = &managedEngine{
		engine:    engine,
		lastUsed:  time.Now(),
		keepAlive: DefaultKeepAlive,
	}

	body := `{"model":"BAAI/bge-m3","source":"local","messages":[{"role":"user","content":"hello world"}],"stream":true,"web_search":{"enabled":true}}`
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("X-CSGHUB-Stream", "sse")
	w := httptest.NewRecorder()

	s.handleChat(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	respBody := w.Body.String()
	if strings.Contains(respBody, "searching") || strings.Contains(respBody, "search_results") || strings.Contains(respBody, "search_route") {
		t.Fatalf("embedding chat should not emit search events: %s", respBody)
	}
	if !strings.Contains(respBody, "embedding") || !strings.Contains(respBody, "0.1") {
		t.Fatalf("embedding chat response missing vector JSON: %s", respBody)
	}
	if engine.lastReq["input"] != "hello world" {
		t.Fatalf("embedding input = %#v, want hello world", engine.lastReq["input"])
	}
}

func TestHandleOpenAIChatCompletionsWithToolsSynthesizesToolCalls(t *testing.T) {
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
					Content: "get_time",
				},
			}},
		},
	}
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
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"Call get_time if a tool is available."}],
	  "tools": [{
	    "type":"function",
	    "function":{
	      "name":"get_time",
	      "description":"Get current time",
	      "parameters":{"type":"object","properties":{}}
	    }
	  }],
	  "tool_choice":"auto",
	  "parallel_tool_calls": false,
	  "stream": false
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.OpenAIChatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Choices) != 1 || resp.Choices[0].Message == nil {
		t.Fatalf("unexpected choices payload: %#v", resp.Choices)
	}
	if len(resp.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("expected one tool call, got %#v", resp.Choices[0].Message.ToolCalls)
	}
	if resp.Choices[0].Message.ToolCalls[0].Function.Name != "get_time" {
		t.Fatalf("unexpected tool call: %#v", resp.Choices[0].Message.ToolCalls[0])
	}
	if resp.Choices[0].FinishReason == nil || *resp.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected finish reason: %#v", resp.Choices[0].FinishReason)
	}

	if engine.lastReq["tool_choice"] != "auto" {
		t.Fatalf("tool_choice was not forwarded: %#v", engine.lastReq["tool_choice"])
	}
	if engine.lastReq["parallel_tool_calls"] != false {
		t.Fatalf("parallel_tool_calls was not forwarded: %#v", engine.lastReq["parallel_tool_calls"])
	}
	if engine.lastReq["stream"] != false {
		t.Fatalf("expected upstream tool request to disable streaming, got %#v", engine.lastReq["stream"])
	}
	tools, ok := engine.lastReq["tools"].([]api.Tool)
	if !ok || len(tools) != 1 {
		t.Fatalf("expected forwarded tools, got %#v", engine.lastReq["tools"])
	}
}

func TestHandleOpenAIChatCompletionsLocalNativeToolStreamProxiesSSE(t *testing.T) {
	baseEngine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-local-stream",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index: 0,
				Message: &api.Message{
					Role:    "assistant",
					Content: "partial",
					ToolCalls: []api.ToolCall{{
						ID:   "call_1",
						Type: "function",
						Function: api.ToolFunction{
							Name:      "get_time",
							Arguments: `{}`,
						},
					}},
				},
			}},
		},
	}
	engine := &fakeNativeToolStreamingEngine{fakeChatCompletionEngine: baseEngine}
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
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 1}

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"Call get_time."}],
	  "tools": [{
	    "type":"function",
	    "function":{"name":"get_time","description":"Get current time","parameters":{"type":"object","properties":{}}}
	  }],
	  "stream": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if baseEngine.lastReq["stream"] != true {
		t.Fatalf("expected local native tool request to keep streaming enabled, got %#v", baseEngine.lastReq["stream"])
	}
	respBody := w.Body.String()
	if !strings.Contains(respBody, `"content":"partial"`) {
		t.Fatalf("stream body missing content delta: %s", respBody)
	}
	if !strings.Contains(respBody, `"name":"get_time"`) {
		t.Fatalf("stream body missing tool call delta: %s", respBody)
	}
	if !strings.Contains(respBody, "data: [DONE]") {
		t.Fatalf("stream body missing [DONE]: %s", respBody)
	}
}

func TestHandleOpenAIModelsUsesCsghubOwner(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir()}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:    "Qwen",
		Name:         "Qwen3.5-2B",
		Format:       model.FormatGGUF,
		Size:         4_000_000_000,
		Files:        []string{"model.gguf"},
		DownloadedAt: time.Unix(123, 0),
	}); err != nil {
		t.Fatalf("save model manifest: %v", err)
	}

	s := &Server{
		cfg:     cfg,
		manager: model.NewManager(cfg),
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	w := httptest.NewRecorder()

	s.handleOpenAIModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.OpenAIModelList
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("expected one model, got %#v", resp.Data)
	}
	if resp.Data[0].ID != "Qwen3.5-2B" {
		t.Fatalf("unexpected model id: %#v", resp.Data[0].ID)
	}
	if resp.Data[0].OwnedBy != "csghub" {
		t.Fatalf("unexpected owner: %#v", resp.Data[0].OwnedBy)
	}
}

func TestHandleOpenAIModelsIncludesCloudModels(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir(), Token: "test-token"}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:    "Qwen",
		Name:         "Qwen3.5-2B",
		Format:       model.FormatGGUF,
		Size:         4_000_000_000,
		Files:        []string{"model.gguf"},
		DownloadedAt: time.Unix(123, 0),
	}); err != nil {
		t.Fatalf("save model manifest: %v", err)
	}

	apiServer := newCloudOpenAIAPIServer(t, "test-token")
	defer apiServer.Close()

	s := &Server{
		cfg:     cfg,
		manager: model.NewManager(cfg),
		cloud:   cloud.NewService(apiServer.URL),
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	w := httptest.NewRecorder()

	s.handleOpenAIModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.OpenAIModelList
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("expected two models, got %#v", resp.Data)
	}
	if resp.Data[0].ID != "Qwen3.5-2B" {
		t.Fatalf("first model id = %q, want local model", resp.Data[0].ID)
	}
	if resp.Data[1].ID != "cloud/model" {
		t.Fatalf("second model id = %q, want cloud/model", resp.Data[1].ID)
	}
}

func TestHandleModelsAnthropicFormatIncludesCloudModels(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir(), Token: "test-token"}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:    "Qwen",
		Name:         "Qwen3.5-2B",
		Format:       model.FormatGGUF,
		Size:         4_000_000_000,
		Files:        []string{"model.gguf"},
		DownloadedAt: time.Unix(123, 0),
	}); err != nil {
		t.Fatalf("save model manifest: %v", err)
	}
	modelDir := filepath.Join(cfg.ModelDir, "Qwen", "Qwen3.5-2B")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir model dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"max_position_embeddings":65536}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	apiServer := newCloudOpenAIAPIServer(t, "test-token")
	defer apiServer.Close()

	s := &Server{
		cfg:     cfg,
		manager: model.NewManager(cfg),
		cloud:   cloud.NewService(apiServer.URL),
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.AnthropicModelListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data) != 2 {
		t.Fatalf("expected two models, got %#v", resp.Data)
	}
	if resp.Data[0].ID != "Qwen3.5-2B" {
		t.Fatalf("first model id = %q, want local model", resp.Data[0].ID)
	}
	if resp.Data[1].ID != "cloud/model" {
		t.Fatalf("second model id = %q, want cloud/model", resp.Data[1].ID)
	}
	if resp.Data[1].Type != "model" {
		t.Fatalf("cloud model type = %q, want model", resp.Data[1].Type)
	}
	if resp.Data[0].MaxInputTokens != defaultAnthropicMaxInputTokens {
		t.Fatalf("local max_input_tokens = %d, want %d", resp.Data[0].MaxInputTokens, defaultAnthropicMaxInputTokens)
	}
	if resp.FirstID != "Qwen3.5-2B" || resp.LastID != "cloud/model" {
		t.Fatalf("unexpected pagination metadata: %#v", resp)
	}
}

func TestHandleModelsAnthropicFormatUsesCloudTokenLimits(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"id":           "provider/model",
						"task":         "text-generation",
						"display_name": "Provider Model",
						"metadata": map[string]any{
							"contextWindow":   262144,
							"maxOutputTokens": 12288,
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	cfg := &config.Config{ModelDir: t.TempDir()}
	s := newTestServerWithConfig(t, cfg)
	s.cloud = cloud.NewService(apiServer.URL)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.AnthropicModelListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Data) != 1 {
		t.Fatalf("expected one model, got %#v", resp.Data)
	}
	if resp.Data[0].ID != "provider/model" {
		t.Fatalf("model id = %q, want provider/model", resp.Data[0].ID)
	}
	if resp.Data[0].MaxInputTokens != 262144 {
		t.Fatalf("max_input_tokens = %d, want 262144", resp.Data[0].MaxInputTokens)
	}
	if resp.Data[0].MaxTokens != 12288 {
		t.Fatalf("max_tokens = %d, want 12288", resp.Data[0].MaxTokens)
	}
}

func TestHandleOpenAIChatCompletionsForwardsChatTemplateKwargs(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "Qwen3.5-2B",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "ok"},
			}},
		},
	}
	cfg := &config.Config{ModelDir: t.TempDir()}
	s := newTestServerWithConfig(t, cfg)
	s.engines["Qwen3.5-2B"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	body := `{
	  "model": "Qwen3.5-2B",
	  "messages": [{"role":"user","content":"hi"}],
	  "stream": false,
	  "chat_template_kwargs": {"enable_thinking": false, "custom": "value"}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	kwargs, ok := engine.lastReq["chat_template_kwargs"].(map[string]interface{})
	if !ok {
		t.Fatalf("chat_template_kwargs missing or wrong type: %#v", engine.lastReq)
	}
	if got, ok := kwargs["enable_thinking"].(bool); !ok || got {
		t.Fatalf("enable_thinking = %#v, want false", kwargs["enable_thinking"])
	}
	if got := kwargs["custom"]; got != "value" {
		t.Fatalf("custom = %#v, want value", got)
	}
}

func TestHandleOpenAIChatCompletionsForwardsLogprobsAndResponseFormat(t *testing.T) {
	logprobs := json.RawMessage(`{"content":[{"token":"A","logprob":-0.1,"top_logprobs":[{"token":"A","logprob":-0.1},{"token":"B","logprob":-2.3}]}]}`)
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:    0,
				Message:  &api.Message{Role: "assistant", Content: "A"},
				Logprobs: logprobs,
			}},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"A or B?"}],
	  "stream": false,
	  "logprobs": true,
	  "top_logprobs": 2,
	  "logit_bias": {"32": 5, "33": 5},
	  "response_format": {"type":"json_schema","json_schema":{"name":"pick","schema":{"enum":["A","B"]}}}
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	if got := engine.lastReq["logprobs"]; got != true {
		t.Fatalf("logprobs = %#v, want true", got)
	}
	if got := engine.lastReq["top_logprobs"]; got != 2 {
		t.Fatalf("top_logprobs = %#v, want 2", got)
	}
	if bias, ok := engine.lastReq["logit_bias"].(map[string]float64); !ok || bias["32"] != 5 || bias["33"] != 5 {
		t.Fatalf("logit_bias = %#v", engine.lastReq["logit_bias"])
	}
	format, ok := engine.lastReq["response_format"].(map[string]interface{})
	if !ok || format["type"] != "json_schema" {
		t.Fatalf("response_format = %#v", engine.lastReq["response_format"])
	}

	var resp api.OpenAIChatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Choices) != 1 || !bytes.Contains(resp.Choices[0].Logprobs, []byte(`"top_logprobs"`)) {
		t.Fatalf("logprobs not relayed: %s", w.Body.String())
	}
}

func TestHandleOpenAIChatCompletionsWithToolsKeepsLogprobs(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:    0,
				Message:  &api.Message{Role: "assistant", Content: "no tool needed"},
				Logprobs: json.RawMessage(`{"content":[{"token":"no","logprob":-0.5}]}`),
			}},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	body := `{
	  "model": "test/model",
	  "messages": [{"role":"user","content":"hi"}],
	  "tools": [{"type":"function","function":{"name":"get_time","parameters":{"type":"object","properties":{}}}}],
	  "stream": false,
	  "logprobs": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	var resp api.OpenAIChatResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(resp.Choices) != 1 || !bytes.Contains(resp.Choices[0].Logprobs, []byte(`"logprob":-0.5`)) {
		t.Fatalf("logprobs not kept on tool path: %s", w.Body.String())
	}
}

func TestOpenAIChatRequestToProxyBodyValidatesTopLogprobs(t *testing.T) {
	enabled, disabled := true, false
	tooMany, two := maxOpenAITopLogprobs+1, 2
	tests := []struct {
		name string
		req  api.OpenAIChatRequest
	}{
		{name: "without logprobs", req: api.OpenAIChatRequest{TopLogprobs: &two}},
		{name: "logprobs false", req: api.OpenAIChatRequest{Logprobs: &disabled, TopLogprobs: &two}},
		{name: "above limit", req: api.OpenAIChatRequest{Logprobs: &enabled, TopLogprobs: &tooMany}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := openAIChatRequestToProxyBody(tt.req, inference.DefaultOptions(), false); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestHandleOpenAIChatCompletionsDisableThinkingHeaderSetsTemplateKwargs(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 123,
			Model:   "Qwen3.5-2B",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "ok"},
			}},
		},
	}
	cfg := &config.Config{ModelDir: t.TempDir()}
	s := newTestServerWithConfig(t, cfg)
	s.engines["Qwen3.5-2B"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

	body := `{"model":"Qwen3.5-2B","messages":[{"role":"user","content":"hi"}],"chat_template_kwargs":{"enable_thinking":true}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("X-CSGHUB-Disable-Thinking", "true")
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}
	kwargs, ok := engine.lastReq["chat_template_kwargs"].(map[string]interface{})
	if !ok {
		t.Fatalf("chat_template_kwargs missing or wrong type: %#v", engine.lastReq)
	}
	if got, ok := kwargs["enable_thinking"].(bool); !ok || got {
		t.Fatalf("enable_thinking = %#v, want false", kwargs["enable_thinking"])
	}
}

func TestHandleModelsAnthropicFormatUsesLoadedContextWhenLarger(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir()}
	if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
		Namespace:    "MiniMaxAI",
		Name:         "MiniMax-M2.5",
		Format:       model.FormatGGUF,
		Size:         4_000_000_000,
		Files:        []string{"model.gguf", "config.json"},
		DownloadedAt: time.Unix(123, 0),
	}); err != nil {
		t.Fatalf("save model manifest: %v", err)
	}
	modelDir := filepath.Join(cfg.ModelDir, "MiniMaxAI", "MiniMax-M2.5")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatalf("mkdir model dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "config.json"), []byte(`{"max_position_embeddings":196608}`), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	s := newTestServerWithConfig(t, cfg)
	s.engines["MiniMaxAI/MiniMax-M2.5"] = &managedEngine{
		engine:      &fakeChatCompletionEngine{},
		numCtx:      160000,
		numParallel: 4,
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleModels(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
	}

	var resp api.AnthropicModelListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	var target *api.AnthropicModelInfo
	for i := range resp.Data {
		if resp.Data[i].ID == "MiniMax-M2.5" {
			target = &resp.Data[i]
			break
		}
	}
	if target == nil {
		t.Fatalf("MiniMax model not found in %#v", resp.Data)
	}
	if target.MaxInputTokens != 160000 {
		t.Fatalf("local max_input_tokens = %d, want 160000", target.MaxInputTokens)
	}
}

func TestHandleAnthropicMessagesSupportsCloudModels(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir(), OpenCSGAPIKey: "test-token"}
	apiServer := newCloudOpenAIAPIServer(t, "test-token")
	defer apiServer.Close()

	s := newTestServerWithConfig(t, cfg)
	s.cloud = cloud.NewService(apiServer.URL)

	body := `{"model":"cloud/model","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	w := httptest.NewRecorder()

	s.handleAnthropicMessages(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp api.AnthropicMessageResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Model != "cloud/model" {
		t.Fatalf("model = %q, want cloud/model", resp.Model)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "cloud reply" {
		t.Fatalf("unexpected content: %#v", resp.Content)
	}
}

func TestHandleOpenAIChatCompletionsCloudStreamPreservesReasoningContent(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir(), OpenCSGAPIKey: "test-token"}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"deepseek-v4-pro","object":"model","created":456,"owned_by":"opencsg"}]}`))
		case "/v1/chat/completions":
			if got := r.Header.Get("Accept"); got != "text/event-stream" {
				t.Fatalf("Accept = %q, want text/event-stream", got)
			}
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode upstream request: %v", err)
			}
			if body["stream"] != true {
				t.Fatalf("stream = %#v, want true", body["stream"])
			}
			streamOptions, ok := body["stream_options"].(map[string]interface{})
			if !ok || streamOptions["include_usage"] != true {
				t.Fatalf("stream_options = %#v, want include_usage=true", body["stream_options"])
			}
			if streamOptions["custom"] != "preserved" {
				t.Fatalf("custom stream option = %#v, want preserved", streamOptions["custom"])
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"think\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	s := newTestServerWithConfig(t, cfg)
	s.cloud = cloud.NewService(apiServer.URL)

	body := `{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true,"custom":"preserved"}}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	respBody := w.Body.String()
	if !strings.Contains(respBody, `"reasoning_content":"think"`) {
		t.Fatalf("stream body missing reasoning_content: %s", respBody)
	}
	if strings.Contains(respBody, "<think>") {
		t.Fatalf("stream body converted reasoning to think tags: %s", respBody)
	}
}

func TestHandleOpenAIChatCompletionsCloudStreamWithToolsProxiesSSE(t *testing.T) {
	cfg := &config.Config{ModelDir: t.TempDir(), OpenCSGAPIKey: "test-token"}
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"hy3","object":"model","created":456,"owned_by":"opencsg"}]}`))
		case "/v1/chat/completions":
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode upstream request: %v", err)
			}
			if body["stream"] != true {
				t.Fatalf("stream = %#v, want true", body["stream"])
			}
			streamOptions, ok := body["stream_options"].(map[string]interface{})
			if !ok || streamOptions["include_usage"] != true {
				t.Fatalf("default stream_options = %#v, want include_usage=true", body["stream_options"])
			}
			if _, ok := body["tools"]; !ok {
				t.Fatalf("upstream request missing tools: %#v", body)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"partial\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_time\",\"arguments\":\"{}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	s := newTestServerWithConfig(t, cfg)
	s.cloud = cloud.NewService(apiServer.URL)

	body := `{
	  "model": "hy3",
	  "messages": [{"role":"user","content":"what time is it"}],
	  "tools": [{
	    "type":"function",
	    "function":{"name":"get_time","description":"Get current time","parameters":{"type":"object","properties":{}}}
	  }],
	  "stream": true
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", got)
	}
	respBody := w.Body.String()
	if !strings.Contains(respBody, `"content":"partial"`) {
		t.Fatalf("stream body missing upstream content chunk: %s", respBody)
	}
	if !strings.Contains(respBody, `"name":"get_time"`) {
		t.Fatalf("stream body missing upstream tool_calls delta: %s", respBody)
	}
	if !strings.Contains(respBody, "data: [DONE]") {
		t.Fatalf("stream body missing [DONE]: %s", respBody)
	}
}

func TestHandleOpenAIChatCompletionsCloudWithoutTokenReturnsUnauthorized(t *testing.T) {
	s := newTestServer(t)
	apiServer := newCloudOpenAIAPIServer(t, "")
	defer apiServer.Close()
	s.cloud = cloud.NewService(apiServer.URL)

	body := `{"model":"cloud/model","messages":[{"role":"user","content":"hi"}],"stream":false}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusUnauthorized, w.Body.String())
	}

	var resp struct {
		ErrorCode int `json:"errorCode"`
		Error     struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Type != "authentication_error" {
		t.Fatalf("error type = %q, want authentication_error", resp.Error.Type)
	}
	if resp.ErrorCode != http.StatusUnauthorized {
		t.Fatalf("errorCode = %d, want %d", resp.ErrorCode, http.StatusUnauthorized)
	}
	if !strings.Contains(resp.Error.Message, "Cloud login required") {
		t.Fatalf("error message = %q, want Cloud login required", resp.Error.Message)
	}
}

func TestHandleOpenAIResponsesCloudWithoutTokenReturnsUnauthorized(t *testing.T) {
	s := newTestServer(t)
	apiServer := newCloudOpenAIAPIServer(t, "")
	defer apiServer.Close()
	s.cloud = cloud.NewService(apiServer.URL)

	body := `{"model":"cloud/model","input":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIResponses(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusUnauthorized, w.Body.String())
	}

	var resp struct {
		ErrorCode int `json:"errorCode"`
		Error     struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Error.Type != "authentication_error" {
		t.Fatalf("error type = %q, want authentication_error", resp.Error.Type)
	}
	if resp.ErrorCode != http.StatusUnauthorized {
		t.Fatalf("errorCode = %d, want %d", resp.ErrorCode, http.StatusUnauthorized)
	}
	if !strings.Contains(resp.Error.Message, "Cloud login required") {
		t.Fatalf("error message = %q, want Cloud login required", resp.Error.Message)
	}
}

func TestHandleOpenAIChatCompletionsDoesNotForwardClientROMAHeaders(t *testing.T) {
	type receivedHeaders struct {
		host   string
		hwID   string
		appKey string
	}
	received := make(chan receivedHeaders, 1)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"object":"list","data":[{"id":"DeepSeekR1","object":"model","owned_by":"opencsg"}]}`)
		case "/v1/chat/completions":
			received <- receivedHeaders{
				host:   r.Host,
				hwID:   r.Header.Get("X-HW-ID"),
				appKey: r.Header.Get("X-HW-AppKey"),
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	cfg := &config.Config{ModelDir: t.TempDir(), OpenCSGAPIKey: "test-token"}
	s := newTestServerWithConfig(t, cfg)
	s.cloud = cloud.NewService(apiServer.URL)

	req := httptest.NewRequest(
		http.MethodPost,
		"/v1/chat/completions",
		strings.NewReader(`{"model":"DeepSeekR1","messages":[{"role":"user","content":"hi"}],"stream":false}`),
	)
	req.Host = "roma-group.example.gov.cn"
	req.Header.Set("X-HW-ID", "integration-key")
	req.Header.Set("X-HW-AppKey", "integration-secret")
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", w.Code, http.StatusOK, w.Body.String())
	}
	got := <-received
	wantHost := strings.TrimPrefix(apiServer.URL, "http://")
	if got.host != wantHost {
		t.Fatalf("Host = %q, want upstream host %q", got.host, wantHost)
	}
	if got.hwID != "" {
		t.Fatalf("X-HW-ID = %q, want client header omitted", got.hwID)
	}
	if got.appKey != "" {
		t.Fatalf("X-HW-AppKey = %q, want client header omitted", got.appKey)
	}
}

func TestProviderConfiguredHeadersAreAutomaticallyAddedToClientChatRequest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.ResetProviders()
	config.ResetProviderModelAllowlist()
	t.Cleanup(config.ResetProviders)
	t.Cleanup(config.ResetProviderModelAllowlist)

	type receivedHeaders struct {
		host   string
		hwID   string
		appKey string
		custom string
	}
	received := make(chan receivedHeaders, 2)
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- receivedHeaders{
			host:   r.Host,
			hwID:   r.Header.Get("X-HW-ID"),
			appKey: r.Header.Get("X-HW-AppKey"),
			custom: r.Header.Get("X-Custom-Header"),
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"DeepSeekR1"}]}`)
		case "/v1/chat/completions":
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	s := newTestServer(t)
	createReq := httptest.NewRequest(http.MethodPost, "/api/providers", strings.NewReader(`{
		"name": "ROMA",
		"base_url": "`+apiServer.URL+`/v1",
		"api_key": "provider-token",
		"provider": "openai",
		"headers": [
			{"name": "Host", "value": "roma.example.gov.cn"},
			{"name": "X-HW-ID", "value": "integration-key"},
			{"name": "X-HW-AppKey", "value": "integration-secret"},
			{"name": "X-Custom-Header", "value": "custom-value"}
		]
	}`))
	createRecorder := httptest.NewRecorder()
	s.handleProviderCreate(createRecorder, createReq)
	if createRecorder.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", createRecorder.Code, createRecorder.Body.String())
	}
	var created api.ThirdPartyProvider
	if err := json.NewDecoder(createRecorder.Body).Decode(&created); err != nil {
		t.Fatalf("decode provider response: %v", err)
	}

	validationHeaders := <-received
	assertProviderHeaders := func(t *testing.T, got receivedHeaders) {
		t.Helper()
		if got.host != "roma.example.gov.cn" {
			t.Fatalf("Host = %q, want configured host", got.host)
		}
		if got.hwID != "integration-key" {
			t.Fatalf("X-HW-ID = %q, want configured value", got.hwID)
		}
		if got.appKey != "integration-secret" {
			t.Fatalf("X-HW-AppKey = %q, want configured value", got.appKey)
		}
		if got.custom != "custom-value" {
			t.Fatalf("X-Custom-Header = %q, want configured value", got.custom)
		}
	}
	assertProviderHeaders(t, validationHeaders)

	clientReq := httptest.NewRequest(
		http.MethodPost,
		"/v1/chat/completions",
		strings.NewReader(`{
			"model": "DeepSeekR1",
			"source": "provider:`+created.ID+`",
			"messages": [{"role": "user", "content": "hi"}],
			"stream": false
		}`),
	)
	clientReq.Host = "client.example.com"
	clientReq.Header.Set("X-HW-ID", "client-key")
	clientReq.Header.Set("X-HW-AppKey", "client-secret")
	clientReq.Header.Set("X-Custom-Header", "client-value")
	clientRecorder := httptest.NewRecorder()
	s.handleOpenAIChatCompletions(clientRecorder, clientReq)
	if clientRecorder.Code != http.StatusOK {
		t.Fatalf("chat status = %d body=%s", clientRecorder.Code, clientRecorder.Body.String())
	}

	assertProviderHeaders(t, <-received)
}

func TestHandleOpenAIChatCompletionsProxyStreamRecordsUpstreamUsage(t *testing.T) {
	useIsolatedStorageHome(t)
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

	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-usage",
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
	s := newTestServerWithConfig(t, cfg)
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}

	body := `{"model":"test/model","messages":[{"role":"user","content":"what is the answer to everything"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if engine.lastReq == nil {
		t.Fatal("proxy request was not made")
	}
	if opts, ok := engine.lastReq["stream_options"].(map[string]interface{}); !ok || opts["include_usage"] != true {
		t.Fatalf("stream_options.include_usage not set in proxy request: %#v", engine.lastReq["stream_options"])
	}
	if !strings.Contains(w.Body.String(), `"prompt_tokens":120`) {
		t.Fatalf("streamed usage chunk was not forwarded: %s", w.Body.String())
	}
	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v", state.Records)
	}
	record := state.Records[0]
	if record.InputTokens != 120 || record.OutputTokens != 8 || record.TotalTokens != 128 {
		t.Fatalf("usage tokens = input %d output %d total %d, want 120/8/128",
			record.InputTokens, record.OutputTokens, record.TotalTokens)
	}
	if record.EstimatedRequests != 0 {
		t.Fatalf("estimated requests = %d, want 0 (real usage should not be marked estimated)", record.EstimatedRequests)
	}
}

func TestHandleOpenAIChatCompletionsProxyNonStreamUsageCounters(t *testing.T) {
	for name, usage := range map[string]api.OpenAIUsage{
		"all counters":              {PromptTokens: 20, CompletionTokens: 100, TotalTokens: 120},
		"completion tokens omitted": {PromptTokens: 20, TotalTokens: 120},
	} {
		t.Run(name, func(t *testing.T) {
			useIsolatedStorageHome(t)
			cfg := &config.Config{ModelDir: t.TempDir()}
			if err := model.SaveManifest(cfg.ModelDir, &model.LocalModel{
				Namespace:    "test",
				Name:         "model",
				Format:       model.FormatGGUF,
				Size:         1,
				Files:        []string{"model.gguf"},
				DownloadedAt: time.Now(),
			}); err != nil {
				t.Fatalf("save model manifest: %v", err)
			}
			s := newTestServerWithConfig(t, cfg)
			s.engines["test/model"] = &managedEngine{engine: &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "Okay"}}},
					Usage:   usage,
				},
			}, numCtx: 16384, numParallel: 4}

			body := `{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":false}`
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			w := httptest.NewRecorder()

			s.handleOpenAIChatCompletions(w, req)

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
			if record.InputTokens != 20 || record.OutputTokens != 100 || record.EstimatedRequests != 0 {
				t.Fatalf("usage = input %d output %d estimated %d, want 20/100/0",
					record.InputTokens, record.OutputTokens, record.EstimatedRequests)
			}
		})
	}
}

func TestHandleOpenAIChatCompletionsProxyStreamFallsBackWithoutUpstreamUsage(t *testing.T) {
	useIsolatedStorageHome(t)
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

	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			ID:      "chatcmpl-no-usage",
			Object:  "chat.completion",
			Created: 123,
			Model:   "test/model",
			Choices: []api.OpenAIChoice{{
				Index:   0,
				Message: &api.Message{Role: "assistant", Content: "answer"},
			}},
		},
	}
	s := newTestServerWithConfig(t, cfg)
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}

	body := `{"model":"test/model","messages":[{"role":"user","content":"what is the answer to everything"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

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
	if want := countMessageTokens([]api.Message{{Role: "user", Content: "what is the answer to everything"}}); record.InputTokens != int64(want) {
		t.Fatalf("input tokens = %d, want fallback estimate %d", record.InputTokens, want)
	}
	if record.OutputTokens != 1 {
		t.Fatalf("output tokens = %d, want 1 (estimated from stream content)", record.OutputTokens)
	}
	if record.EstimatedRequests != 1 {
		t.Fatalf("estimated requests = %d, want 1", record.EstimatedRequests)
	}
}

func TestHandleOpenAIChatCompletionsProxyStreamRecordsOnMidStreamError(t *testing.T) {
	useIsolatedStorageHome(t)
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

	streamBody := "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"model\":\"test/model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial answer here\"}}]}\n\n"
	engine := &fakeChatCompletionEngine{
		streamBody: streamBody + "data: [BROKEN",
	}
	s := newTestServerWithConfig(t, cfg)
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 4}

	body := `{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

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

func TestHandleOpenAIResponsesForwardsTextFormat(t *testing.T) {
	cases := []struct {
		name   string
		format string
		check  func(t *testing.T, got interface{})
	}{
		{
			name:   "json_schema",
			format: `{"type":"json_schema","name":"pick","strict":true,"schema":{"type":"object","properties":{"answer":{"enum":["A","B"]}}}}`,
			check: func(t *testing.T, got interface{}) {
				format, ok := got.(map[string]interface{})
				if !ok || format["type"] != "json_schema" {
					t.Fatalf("response_format = %#v", got)
				}
				schema, ok := format["json_schema"].(map[string]interface{})
				if !ok || schema["name"] != "pick" || schema["strict"] != true || schema["schema"] == nil {
					t.Fatalf("response_format.json_schema = %#v", format["json_schema"])
				}
			},
		},
		{
			name:   "json_object",
			format: `{"type":"json_object"}`,
			check: func(t *testing.T, got interface{}) {
				format, ok := got.(map[string]interface{})
				if !ok || format["type"] != "json_object" || len(format) != 1 {
					t.Fatalf("response_format = %#v", got)
				}
			},
		},
		{
			name:   "text",
			format: `{"type":"text"}`,
			check: func(t *testing.T, got interface{}) {
				if got != nil {
					t.Fatalf("response_format = %#v, want unset", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					ID:      "chatcmpl-test",
					Object:  "chat.completion",
					Created: 123,
					Model:   "test/model",
					Choices: []api.OpenAIChoice{{
						Index:   0,
						Message: &api.Message{Role: "assistant", Content: `{"answer":"A"}`},
					}},
				},
			}
			s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
			s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 8192, numParallel: 1}

			body := `{"model":"test/model","input":"A or B?","text":{"format":` + tc.format + `}}`
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			w := httptest.NewRecorder()

			s.handleOpenAIResponses(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
			}
			tc.check(t, engine.lastReq["response_format"])
		})
	}
}

func TestHandleOpenAIResponses_ForwardsReasoningEffort(t *testing.T) {
	cases := []struct {
		name string
		body string
		want interface{}
	}{
		{
			name: "forwards effort",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":"high"}}`,
			want: "high",
		},
		{
			name: "trims effort whitespace",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":" low "}}`,
			want: "low",
		},
		{
			name: "forwards effort with tools",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":"medium"},"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`,
			want: "medium",
		},
		{
			name: "omits when reasoning absent",
			body: `{"model":"test/model","input":"solve"}`,
			want: nil,
		},
		{
			name: "omits when reasoning null",
			body: `{"model":"test/model","input":"solve","reasoning":null}`,
			want: nil,
		},
		{
			name: "omits when reasoning not object",
			body: `{"model":"test/model","input":"solve","reasoning":"high"}`,
			want: nil,
		},
		{
			name: "omits when effort missing",
			body: `{"model":"test/model","input":"solve","reasoning":{}}`,
			want: nil,
		},
		{
			name: "omits when effort null",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":null}}`,
			want: nil,
		},
		{
			name: "omits when effort blank",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":"   "}}`,
			want: nil,
		},
		{
			name: "omits when effort not string",
			body: `{"model":"test/model","input":"solve","reasoning":{"effort":123}}`,
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					ID:      "chatcmpl-test",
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

			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(tc.body))
			w := httptest.NewRecorder()

			s.handleOpenAIResponses(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("unexpected status code: %d body=%s", w.Code, w.Body.String())
			}
			got, exists := engine.lastReq["reasoning_effort"]
			if tc.want == nil {
				if exists {
					t.Fatalf("reasoning_effort = %#v, want unset", got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("reasoning_effort = %#v, want %#v", got, tc.want)
			}
		})
	}
}
