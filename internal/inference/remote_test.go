package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/opencsgs/csglite/internal/correlation"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestRemoteEngineChatIncludesRequestedContextOptions(t *testing.T) {
	var got api.ChatRequest
	values := correlation.Values{
		RequestID: "gateway-request", TraceID: "logical-trace",
		B3TraceID: "463ac35c9f6413ad", ThreadID: "thread-one",
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			t.Fatalf("path = %s, want /api/chat", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if r.Header.Get(correlation.RequestIDHeader) != values.RequestID ||
			r.Header.Get(correlation.B3TraceIDHeader) != values.B3TraceID {
			t.Fatalf("correlation headers = %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"message":{"role":"assistant","content":"ok"},"done":true}`)
	}))
	defer ts.Close()

	eng := NewRemoteEngine(ts.URL, "Qwen/Qwen3-0.6B-GGUF", 131072, 1, 48, "q8_0", "bf16", "q8_0")
	ctx := correlation.WithContext(context.Background(), values)
	resp, err := eng.Chat(ctx, []Message{{Role: "user", Content: "hi"}}, DefaultOptions(), nil)
	if err != nil {
		t.Fatalf("Chat returned error: %v", err)
	}
	if resp != "ok" {
		t.Fatalf("resp = %q, want ok", resp)
	}
	if got.Options == nil {
		t.Fatal("options missing from request")
	}
	if got.Options.MaxTokens != 0 {
		t.Fatalf("max_tokens = %d, want omitted", got.Options.MaxTokens)
	}
	if got.Options.NumCtx != 131072 {
		t.Fatalf("num_ctx = %d, want 131072", got.Options.NumCtx)
	}
	if got.Options.NumParallel != 1 {
		t.Fatalf("num_parallel = %d, want 1", got.Options.NumParallel)
	}
	if got.Options.NGPULayers == nil || *got.Options.NGPULayers != 48 {
		t.Fatalf("n_gpu_layers = %#v, want 48", got.Options.NGPULayers)
	}
	if got.Options.CacheTypeK != "q8_0" {
		t.Fatalf("cache_type_k = %q, want q8_0", got.Options.CacheTypeK)
	}
	if got.Options.CacheTypeV != "bf16" {
		t.Fatalf("cache_type_v = %q, want bf16", got.Options.CacheTypeV)
	}
	if got.Options.DType != "q8_0" {
		t.Fatalf("dtype = %q, want q8_0", got.Options.DType)
	}
}

func TestRemoteEngineChatStreamReturnsMidStreamError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"message\":{\"role\":\"assistant\",\"content\":\"partial\"},\"done\":false}\n\n")
		fmt.Fprint(w, "data: {\"message\":{\"role\":\"assistant\",\"content\":\"Error: llama-server exited\"},\"done\":true}\n\n")
	}))
	defer ts.Close()

	eng := NewRemoteEngine(ts.URL, "m", 0, 0, -1, "", "", "")
	var streamed string
	resp, err := eng.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, DefaultOptions(), func(token string) {
		streamed += token
	})
	if err == nil || err.Error() != "llama-server exited" {
		t.Fatalf("err = %v, want llama-server exited", err)
	}
	if resp != "partial" || streamed != "partial" {
		t.Fatalf("resp = %q, streamed = %q, want partial", resp, streamed)
	}
}
