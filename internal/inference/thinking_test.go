package inference

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeTemplateThinkingRequestBody(t *testing.T) {
	t.Run("mirrors top-level enable_thinking false", func(t *testing.T) {
		in := map[string]interface{}{
			"model":           "Qwen/Qwen3-8B",
			"enable_thinking": false,
		}
		got := normalizeTemplateThinkingRequestBody(in)
		kwargs, ok := got["chat_template_kwargs"].(map[string]interface{})
		if !ok || kwargs["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs = %#v, want enable_thinking=false", got["chat_template_kwargs"])
		}
		if got["enable_thinking"] != false {
			t.Fatalf("top-level enable_thinking = %#v, want preserved false", got["enable_thinking"])
		}
		if _, mutated := in["chat_template_kwargs"]; mutated {
			t.Fatalf("input map was mutated: %#v", in)
		}
	})

	t.Run("mirrors thinking type disabled", func(t *testing.T) {
		in := map[string]interface{}{
			"model":    "James/DeepSeek-V4.1-Flash-1017",
			"thinking": map[string]interface{}{"type": "disabled"},
		}
		got := normalizeTemplateThinkingRequestBody(in)
		kwargs, ok := got["chat_template_kwargs"].(map[string]interface{})
		if !ok || kwargs["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs = %#v, want enable_thinking=false", got["chat_template_kwargs"])
		}
		if _, ok := got["thinking"]; !ok {
			t.Fatal("original thinking field should be preserved")
		}
	})

	t.Run("mirrors thinking type enabled", func(t *testing.T) {
		in := map[string]interface{}{
			"model":    "James/DeepSeek-V4.1-Flash-1017",
			"thinking": map[string]interface{}{"type": "enabled"},
		}
		got := normalizeTemplateThinkingRequestBody(in)
		kwargs, ok := got["chat_template_kwargs"].(map[string]interface{})
		if !ok || kwargs["enable_thinking"] != true {
			t.Fatalf("chat_template_kwargs = %#v, want enable_thinking=true", got["chat_template_kwargs"])
		}
	})

	t.Run("mirrors reasoning_effort none only", func(t *testing.T) {
		noneBody := normalizeTemplateThinkingRequestBody(map[string]interface{}{
			"model":            "James/DeepSeek-V4.1-Flash-1017",
			"reasoning_effort": "none",
		})
		kwargs, ok := noneBody["chat_template_kwargs"].(map[string]interface{})
		if !ok || kwargs["enable_thinking"] != false {
			t.Fatalf("chat_template_kwargs = %#v, want enable_thinking=false", noneBody["chat_template_kwargs"])
		}

		highBody := normalizeTemplateThinkingRequestBody(map[string]interface{}{
			"model":            "James/DeepSeek-V4.1-Flash-1017",
			"reasoning_effort": "high",
		})
		if _, exists := highBody["chat_template_kwargs"]; exists {
			t.Fatalf("reasoning_effort=high should not inject chat_template_kwargs: %#v", highBody)
		}
	})

	t.Run("preserves explicit chat_template_kwargs enable_thinking", func(t *testing.T) {
		origKwargs := map[string]interface{}{"enable_thinking": true, "custom": "keep"}
		in := map[string]interface{}{
			"model":                "Qwen/Qwen3-8B",
			"enable_thinking":      false,
			"chat_template_kwargs": origKwargs,
		}
		got := normalizeTemplateThinkingRequestBody(in)
		kwargs := got["chat_template_kwargs"].(map[string]interface{})
		if kwargs["enable_thinking"] != true || kwargs["custom"] != "keep" {
			t.Fatalf("explicit chat_template_kwargs overwritten: %#v", kwargs)
		}
	})
}

func TestSGLangEngineChatCompletionAdaptsThinkingControl(t *testing.T) {
	var captured map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"James/DeepSeek-V4.1-Flash-1017","choices":[{"index":0,"message":{"role":"assistant","content":"{\"tasks\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer srv.Close()

	eng := &sglangEngine{
		openAIEngine: newSGLangOpenAIEngine(srv.URL, "James/DeepSeek-V4.1-Flash-1017"),
		modelName:    "James/DeepSeek-V4.1-Flash-1017",
	}

	resp, err := eng.ChatCompletion(context.Background(), map[string]interface{}{
		"model":                 "James/DeepSeek-V4.1-Flash-1017",
		"messages":              []map[string]interface{}{{"role": "user", "content": "plan"}},
		"thinking":              map[string]interface{}{"type": "disabled"},
		"max_completion_tokens": 2048,
	})
	if err != nil {
		t.Fatalf("ChatCompletion failed: %v", err)
	}
	_ = resp.Body.Close()

	kwargs, ok := captured["chat_template_kwargs"].(map[string]interface{})
	if !ok || kwargs["enable_thinking"] != false {
		t.Fatalf("sglang chat_template_kwargs = %#v, want enable_thinking=false", captured["chat_template_kwargs"])
	}
	if captured["max_completion_tokens"] != float64(2048) {
		t.Fatalf("max_completion_tokens = %#v, want 2048", captured["max_completion_tokens"])
	}
	if _, hasTemp := captured["temperature"]; hasTemp {
		t.Fatalf("temperature should remain omitted, got %#v", captured["temperature"])
	}
}
