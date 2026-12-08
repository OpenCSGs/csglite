package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

// A backend that streams thinking in delta.reasoning reaches clients in two
// shapes: /v1/chat/completions forwards the upstream SSE as is, while
// /api/chat goes through Engine.Chat and wraps it in <think> tags.
func TestStreamedDeltaReasoningPerEndpoint(t *testing.T) {
	const reasoningChunk = `data: {"choices":[{"index":0,"delta":{"reasoning":"let me think"}}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, reasoningChunk+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"answer"}}]}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	useIsolatedStorageHome(t)
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", "")}

	post := func(path string, handler http.HandlerFunc) string {
		body := `{"model":"test/model","messages":[{"role":"user","content":"hi"}],"stream":true}`
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Accept", "text/event-stream")
		w := httptest.NewRecorder()
		handler(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d body=%s", path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	if got := post("/v1/chat/completions", s.handleOpenAIChatCompletions); !strings.Contains(got, reasoningChunk) {
		t.Errorf("/v1/chat/completions did not forward delta.reasoning: %s", got)
	}

	var reply strings.Builder
	for _, line := range strings.Split(post("/api/chat", s.handleChat), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var chunk api.ChatResponse
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			t.Fatalf("decode /api/chat chunk %q: %v", data, err)
		}
		if chunk.Message != nil {
			content, _ := chunk.Message.Content.(string)
			reply.WriteString(content)
		}
	}
	if got, want := reply.String(), "<think>let me think</think>answer"; got != want {
		t.Errorf("/api/chat reply = %q, want %q", got, want)
	}
}
