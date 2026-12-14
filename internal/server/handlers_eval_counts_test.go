package server

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

type usageReportingEngine struct {
	promptTokens     int64
	completionTokens int64
	tokens           []string
	reply            string
}

func (e *usageReportingEngine) Generate(_ context.Context, _ string, opts inference.Options, onToken inference.TokenCallback) (string, error) {
	if onToken != nil {
		for _, tok := range e.tokens {
			onToken(tok)
		}
	}
	if opts.OnUsage != nil && (e.promptTokens > 0 || e.completionTokens > 0) {
		opts.OnUsage(e.promptTokens, e.completionTokens)
	}
	return e.reply, nil
}

func (e *usageReportingEngine) Chat(_ context.Context, _ []inference.Message, opts inference.Options, onToken inference.TokenCallback) (string, error) {
	if onToken != nil {
		for _, tok := range e.tokens {
			onToken(tok)
		}
	}
	if opts.OnUsage != nil && (e.promptTokens > 0 || e.completionTokens > 0) {
		opts.OnUsage(e.promptTokens, e.completionTokens)
	}
	return e.reply, nil
}

func (e *usageReportingEngine) Close() error      { return nil }
func (e *usageReportingEngine) ModelName() string { return "test/model" }

func parseSSEDataLines(t *testing.T, body string) []string {
	t.Helper()
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(body))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "data:") {
			lines = append(lines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan SSE: %v", err)
	}
	return lines
}

func TestOllamaEndpointsReportEvalCounts(t *testing.T) {
	newServer := func(t *testing.T, eng inference.Engine) *Server {
		t.Helper()
		useIsolatedStorageHome(t)
		t.Setenv("PATH", "")
		t.Setenv("APPDATA", "")
		s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
		s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}
		return s
	}

	t.Run("generate_non_stream_reported", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{promptTokens: 17, completionTokens: 23, reply: "hello"})
		req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"model":"test/model","prompt":"hi","stream":false}`))
		w := httptest.NewRecorder()
		s.handleGenerate(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var got api.GenerateResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.PromptEvalCount != 17 || got.EvalCount != 23 {
			t.Fatalf("counts = (%d, %d), want (17, 23)", got.PromptEvalCount, got.EvalCount)
		}
	})

	t.Run("generate_stream_sse_reported", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{promptTokens: 11, completionTokens: 19, tokens: []string{"hi", "!"}, reply: "hi!"})
		req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(`{"model":"test/model","prompt":"hi","stream":true}`))
		w := httptest.NewRecorder()
		s.handleGenerate(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		frames := parseSSEDataLines(t, w.Body.String())
		if len(frames) < 2 {
			t.Fatalf("expected >=2 SSE frames, got %d: %s", len(frames), w.Body.String())
		}
		var first, last api.GenerateResponse
		if err := json.Unmarshal([]byte(frames[0]), &first); err != nil {
			t.Fatalf("unmarshal first: %v", err)
		}
		if first.Done || first.PromptEvalCount != 0 || first.EvalCount != 0 {
			t.Fatalf("first chunk = %+v, want done=false and zero counts", first)
		}
		if err := json.Unmarshal([]byte(frames[len(frames)-1]), &last); err != nil {
			t.Fatalf("unmarshal last: %v", err)
		}
		if !last.Done || last.PromptEvalCount != 11 || last.EvalCount != 19 {
			t.Fatalf("last chunk = %+v, want done=true and counts (11, 19)", last)
		}
	})

	t.Run("chat_non_stream_reported", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{promptTokens: 31, completionTokens: 42, reply: "world"})
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		w := httptest.NewRecorder()
		s.handleChat(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var got api.ChatResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.PromptEvalCount != 31 || got.EvalCount != 42 {
			t.Fatalf("counts = (%d, %d), want (31, 42)", got.PromptEvalCount, got.EvalCount)
		}
	})

	t.Run("chat_stream_ndjson_reported", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{promptTokens: 13, completionTokens: 29, tokens: []string{"ok"}, reply: "ok"})
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		w := httptest.NewRecorder()
		s.handleChat(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
		if len(lines) < 2 {
			t.Fatalf("expected >=2 NDJSON lines, got %d: %s", len(lines), w.Body.String())
		}
		var first, last api.ChatResponse
		if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
			t.Fatalf("unmarshal first: %v", err)
		}
		if first.Done || first.PromptEvalCount != 0 || first.EvalCount != 0 {
			t.Fatalf("first chunk = %+v, want done=false and zero counts", first)
		}
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
			t.Fatalf("unmarshal last: %v", err)
		}
		if !last.Done || last.PromptEvalCount != 13 || last.EvalCount != 29 {
			t.Fatalf("last chunk = %+v, want done=true and counts (13, 29)", last)
		}
	})

	t.Run("chat_stream_sse_reported", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{promptTokens: 7, completionTokens: 9, tokens: []string{"ok"}, reply: "ok"})
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`))
		req.Header.Set("Accept", "text/event-stream")
		w := httptest.NewRecorder()
		s.handleChat(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		frames := parseSSEDataLines(t, w.Body.String())
		if len(frames) < 2 {
			t.Fatalf("expected >=2 SSE frames, got %d: %s", len(frames), w.Body.String())
		}
		var last api.ChatResponse
		if err := json.Unmarshal([]byte(frames[len(frames)-1]), &last); err != nil {
			t.Fatalf("unmarshal last: %v", err)
		}
		if !last.Done || last.PromptEvalCount != 7 || last.EvalCount != 9 {
			t.Fatalf("last chunk = %+v, want done=true and counts (7, 9)", last)
		}
	})

	t.Run("chat_fallback_estimated", func(t *testing.T) {
		s := newServer(t, &usageReportingEngine{reply: "some response text"})
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hello world"}],"stream":false}`))
		w := httptest.NewRecorder()
		s.handleChat(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var got api.ChatResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if got.PromptEvalCount <= 0 || got.EvalCount <= 0 {
			t.Fatalf("estimated counts = (%d, %d), want both > 0", got.PromptEvalCount, got.EvalCount)
		}
	})

	t.Run("chat_with_tools_non_stream_and_stream", func(t *testing.T) {
		fake := &fakeChatCompletionEngine{
			resp: api.OpenAIChatResponse{
				Choices: []api.OpenAIChoice{{
					Message: &api.Message{Role: "assistant", Content: "done"},
				}},
				Usage: api.OpenAIUsage{PromptTokens: 55, CompletionTokens: 12, TotalTokens: 67},
			},
		}
		s := newServer(t, fake)

		// Non-stream
		req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"ping"}}],"stream":false}`))
		w := httptest.NewRecorder()
		s.handleChat(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("non-stream status = %d, want 200; body=%s", w.Code, w.Body.String())
		}
		var nonStream api.ChatResponse
		if err := json.Unmarshal(w.Body.Bytes(), &nonStream); err != nil {
			t.Fatalf("unmarshal non-stream: %v", err)
		}
		if nonStream.PromptEvalCount != 55 || nonStream.EvalCount != 12 {
			t.Fatalf("non-stream tool counts = (%d, %d), want (55, 12)", nonStream.PromptEvalCount, nonStream.EvalCount)
		}

		// Stream NDJSON
		req2 := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"model":"test/model","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"ping"}}],"stream":true}`))
		w2 := httptest.NewRecorder()
		s.handleChat(w2, req2)
		if w2.Code != http.StatusOK {
			t.Fatalf("stream status = %d, want 200; body=%s", w2.Code, w2.Body.String())
		}
		lines := strings.Split(strings.TrimSpace(w2.Body.String()), "\n")
		var last api.ChatResponse
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
			t.Fatalf("unmarshal stream last: %v", err)
		}
		if !last.Done || last.PromptEvalCount != 55 || last.EvalCount != 12 {
			t.Fatalf("stream tool last chunk = %+v, want done=true and counts (55, 12)", last)
		}
	})
}
