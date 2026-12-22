package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestHandleAnthropicMessagesForwardsTopK(t *testing.T) {
	tools := `"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`

	for name, tc := range map[string]struct {
		extra string
		want  interface{}
	}{
		"positive":   {extra: `,"top_k":20`, want: 20},
		"with tools": {extra: `,"top_k":20,` + tools, want: 20},
		"stream":     {extra: `,"top_k":20,"stream":true`, want: 20},
		"absent":     {},
		"null":       {extra: `,"top_k":null`},
		"zero":       {extra: `,"top_k":0`},
		"negative":   {extra: `,"top_k":-5`},
		"string":     {extra: `,"top_k":"20"`},
		"float":      {extra: `,"top_k":1.5`},
		"bool":       {extra: `,"top_k":true`},
		"object":     {extra: `,"top_k":{}`},
	} {
		t.Run(name, func(t *testing.T) {
			engine := &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
				},
			}
			s := newAnthropicProxyTestServer(t, engine)
			body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			rec := httptest.NewRecorder()

			s.handleAnthropicMessages(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if got := engine.lastReq["top_k"]; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("top_k = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestHandleAnthropicMessagesTopKOpenAICompatibleFallback(t *testing.T) {
	tools := `"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`

	for name, tc := range map[string]struct {
		extra string
	}{
		"non-stream": {extra: `,"top_k":20`},
		"with tools": {extra: `,"top_k":20,` + tools},
		"stream":     {extra: `,"top_k":20,"stream":true`},
	} {
		t.Run("strict openai-compatible omits top_k/"+name, func(t *testing.T) {
			var gotBody map[string]interface{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/messages") {
					http.NotFound(w, r)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
					t.Errorf("decode chat completions body: %v", err)
				}
				if strings.Contains(tc.extra, `"stream":true`) {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
					Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
				})
			}))
			defer upstream.Close()

			engine := inference.NewOpenAICompatibleEngine(upstream.URL+"/v1", "gpt-4o-mini", "test-key")
			s := newAnthropicProxyTestServer(t, engine)
			body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			rec := httptest.NewRecorder()

			s.handleAnthropicMessages(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if _, exists := gotBody["top_k"]; exists {
				t.Fatalf("strict OpenAI-compatible fallback forwarded top_k=%#v, want omitted", gotBody["top_k"])
			}
		})
	}

	t.Run("csghub openai engine forwards top_k", func(t *testing.T) {
		var gotBody map[string]interface{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode chat completions body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
			})
		}))
		defer upstream.Close()

		engine := inference.NewOpenAIEngine(upstream.URL, "csghub/model", "test-key")
		s := newAnthropicProxyTestServer(t, engine)
		body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"top_k":20}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()

		s.handleAnthropicMessages(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := gotBody["top_k"]; got != float64(20) {
			t.Fatalf("top_k = %#v, want 20", got)
		}
	})
}

func TestHandleAnthropicMessagesTopKProviderPool(t *testing.T) {
	t.Run("third-party openai member omits top_k", func(t *testing.T) {
		var gotBody map[string]interface{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode chat completions body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
			})
		}))
		defer upstream.Close()

		now := time.Now()
		poolEngine := newPoolRuntimeTestEngine(&now, providerPoolEngineMember{
			member: config.ProviderPoolMember{
				ID:     "m1",
				Source: "provider:openai",
				Model:  "gpt-4o-mini",
			},
			new: func() (inference.Engine, error) {
				return inference.NewOpenAICompatibleEngine(upstream.URL+"/v1", "gpt-4o-mini", "test-key"), nil
			},
		})
		s := newAnthropicProxyTestServer(t, poolEngine)
		body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"top_k":20}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()

		s.handleAnthropicMessages(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if _, exists := gotBody["top_k"]; exists {
			t.Fatalf("providerPoolEngine with third-party OpenAI member forwarded top_k=%#v, want omitted", gotBody["top_k"])
		}
	})

	t.Run("cloud member forwards top_k", func(t *testing.T) {
		var gotBody map[string]interface{}
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
				t.Errorf("decode chat completions body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
			})
		}))
		defer upstream.Close()

		now := time.Now()
		poolEngine := newPoolRuntimeTestEngine(&now, providerPoolEngineMember{
			member: config.ProviderPoolMember{
				ID:     "m1",
				Source: "cloud",
				Model:  "csghub/model",
			},
			new: func() (inference.Engine, error) {
				return inference.NewOpenAIEngine(upstream.URL, "csghub/model", "test-key"), nil
			},
		})
		s := newAnthropicProxyTestServer(t, poolEngine)
		body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"top_k":20}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		rec := httptest.NewRecorder()

		s.handleAnthropicMessages(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if got := gotBody["top_k"]; got != float64(20) {
			t.Fatalf("top_k = %#v, want 20", got)
		}
	})
}
