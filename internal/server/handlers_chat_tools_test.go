package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestOllamaMessagesToOpenAI_ToolLoop(t *testing.T) {
	messages := []api.Message{
		{Role: "user", Content: "scan files"},
		{
			Role: "assistant",
			ToolCalls: []api.ToolCall{
				{
					Type: "function",
					Function: api.ToolFunction{
						Name:      "exec",
						Arguments: map[string]interface{}{"command": "pwd"},
					},
				},
			},
		},
		{
			Role:     "tool",
			ToolName: "exec",
			Content:  "/Users/xiangzhen",
		},
	}

	got, err := ollamaMessagesToOpenAI(messages, nil)
	if err != nil {
		t.Fatalf("ollamaMessagesToOpenAI returned error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(got))
	}

	assistantCalls, ok := got[1]["tool_calls"].([]map[string]interface{})
	if !ok || len(assistantCalls) != 1 {
		t.Fatalf("expected one assistant tool call, got %#v", got[1]["tool_calls"])
	}
	call := assistantCalls[0]
	if call["id"] == "" {
		t.Fatalf("expected generated tool call id, got %#v", call)
	}
	function, ok := call["function"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected function payload, got %#v", call["function"])
	}
	if function["name"] != "exec" {
		t.Fatalf("expected exec tool name, got %#v", function["name"])
	}
	if function["arguments"] != "{\"command\":\"pwd\"}" {
		t.Fatalf("unexpected arguments payload: %#v", function["arguments"])
	}

	if got[2]["tool_call_id"] != call["id"] {
		t.Fatalf("expected tool result to reference generated call id, got %#v vs %#v", got[2]["tool_call_id"], call["id"])
	}
}

func TestOllamaMessagesToOpenAI_ToolArgumentsStringIsJSON(t *testing.T) {
	messages := []api.Message{
		{
			Role: "assistant",
			ToolCalls: []api.ToolCall{
				{
					Type: "function",
					Function: api.ToolFunction{
						Name:      "exec",
						Arguments: "pwd",
					},
				},
			},
		},
	}

	tools := []api.Tool{
		{
			Type: "function",
			Function: api.ToolFunction{
				Name: "exec",
				Parameters: map[string]interface{}{
					"type":     "object",
					"required": []interface{}{"command"},
					"properties": map[string]interface{}{
						"command": map[string]interface{}{"type": "string"},
					},
				},
			},
		},
	}

	got, err := ollamaMessagesToOpenAI(messages, tools)
	if err != nil {
		t.Fatalf("ollamaMessagesToOpenAI returned error: %v", err)
	}

	assistantCalls, ok := got[0]["tool_calls"].([]map[string]interface{})
	if !ok || len(assistantCalls) != 1 {
		t.Fatalf("expected one assistant tool call, got %#v", got[0]["tool_calls"])
	}
	function, ok := assistantCalls[0]["function"].(map[string]interface{})
	if !ok {
		t.Fatalf("expected function payload, got %#v", assistantCalls[0]["function"])
	}
	arguments, ok := function["arguments"].(string)
	if !ok {
		t.Fatalf("expected string arguments, got %#v", function["arguments"])
	}
	if !json.Valid([]byte(arguments)) {
		t.Fatalf("expected JSON arguments, got %q", arguments)
	}
	if arguments != `{"command":"pwd"}` {
		t.Fatalf("unexpected arguments payload: %#v", arguments)
	}
}

func TestOpenAIChatResponseToOllama_ToolCalls(t *testing.T) {
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{
			{
				Message: &api.Message{
					Role:    "assistant",
					Content: nil,
					ToolCalls: []api.ToolCall{
						{
							ID:   "call_123",
							Type: "function",
							Function: api.ToolFunction{
								Name:      "exec",
								Arguments: "{\"command\":\"pwd\"}",
							},
						},
					},
				},
			},
		},
	}

	got, err := openAIChatResponseToOllama("Qwen/Qwen3.5-2B", resp)
	if err != nil {
		t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
	}
	if got.Message == nil {
		t.Fatal("expected message in response")
	}
	if content, ok := got.Message.Content.(string); !ok || content != "" {
		t.Fatalf("expected empty string content, got %#v", got.Message.Content)
	}
	if len(got.Message.ToolCalls) != 1 {
		t.Fatalf("expected one tool call, got %#v", got.Message.ToolCalls)
	}
	call := got.Message.ToolCalls[0]
	if call.Function.Index == nil || *call.Function.Index != 0 {
		t.Fatalf("expected tool call index 0, got %#v", call.Function.Index)
	}
	args, ok := call.Function.Arguments.(map[string]interface{})
	if !ok {
		t.Fatalf("expected decoded arguments map, got %#v", call.Function.Arguments)
	}
	if args["command"] != "pwd" {
		t.Fatalf("expected decoded command, got %#v", args["command"])
	}
}

func TestOpenAIChatResponseToOllama_PreservesReasoningFields(t *testing.T) {
	t.Run("reasoning_content only", func(t *testing.T) {
		resp := api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:             "assistant",
						Content:          nil,
						ReasoningContent: "step-by-step reasoning",
					},
				},
			},
		}

		got, err := openAIChatResponseToOllama("Qwen/Qwen3-8B", resp)
		if err != nil {
			t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
		}
		if got.Message == nil {
			t.Fatal("expected message in response")
		}
		if got.Message.ReasoningContent != "step-by-step reasoning" {
			t.Fatalf("ReasoningContent = %q, want %q", got.Message.ReasoningContent, "step-by-step reasoning")
		}
		if !shouldEmitToolChunk(got.Message) {
			t.Fatal("expected shouldEmitToolChunk to return true for reasoning_content-only message")
		}

		nextTurn, err := ollamaMessagesToOpenAI([]api.Message{*got.Message}, nil)
		if err != nil {
			t.Fatalf("ollamaMessagesToOpenAI returned error: %v", err)
		}
		if nextTurn[0]["reasoning_content"] != "step-by-step reasoning" {
			t.Fatalf("forwarded reasoning_content = %#v, want %q", nextTurn[0]["reasoning_content"], "step-by-step reasoning")
		}
	})

	t.Run("reasoning only", func(t *testing.T) {
		resp := api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:      "assistant",
						Content:   nil,
						Reasoning: "provider reasoning trace",
					},
				},
			},
		}

		got, err := openAIChatResponseToOllama("Qwen/Qwen3-8B", resp)
		if err != nil {
			t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
		}
		if got.Message == nil {
			t.Fatal("expected message in response")
		}
		if got.Message.Reasoning != "provider reasoning trace" {
			t.Fatalf("Reasoning = %q, want %q", got.Message.Reasoning, "provider reasoning trace")
		}
		if !shouldEmitToolChunk(got.Message) {
			t.Fatal("expected shouldEmitToolChunk to return true for reasoning-only message")
		}

		nextTurn, err := ollamaMessagesToOpenAI([]api.Message{*got.Message}, nil)
		if err != nil {
			t.Fatalf("ollamaMessagesToOpenAI returned error: %v", err)
		}
		if nextTurn[0]["reasoning"] != "provider reasoning trace" {
			t.Fatalf("forwarded reasoning = %#v, want %q", nextTurn[0]["reasoning"], "provider reasoning trace")
		}
	})

	t.Run("all reasoning fields with tool call", func(t *testing.T) {
		resp := api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:             "assistant",
						Content:          nil,
						Thinking:         "ollama thinking",
						ReasoningContent: "deepseek reasoning",
						Reasoning:        "generic reasoning",
						ToolCalls: []api.ToolCall{
							{
								ID:   "call_1",
								Type: "function",
								Function: api.ToolFunction{
									Name:      "exec",
									Arguments: `{"command":"pwd"}`,
								},
							},
						},
					},
				},
			},
		}

		got, err := openAIChatResponseToOllama("Qwen/Qwen3-8B", resp)
		if err != nil {
			t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
		}
		if got.Message.Thinking != "ollama thinking" {
			t.Fatalf("Thinking = %q, want %q", got.Message.Thinking, "ollama thinking")
		}
		if got.Message.ReasoningContent != "deepseek reasoning" {
			t.Fatalf("ReasoningContent = %q, want %q", got.Message.ReasoningContent, "deepseek reasoning")
		}
		if got.Message.Reasoning != "generic reasoning" {
			t.Fatalf("Reasoning = %q, want %q", got.Message.Reasoning, "generic reasoning")
		}
	})

	t.Run("reasoning duplicating content is dropped", func(t *testing.T) {
		resp := api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:             "assistant",
						Content:          "same text",
						ReasoningContent: "same text",
						Reasoning:        "same text",
					},
				},
			},
		}

		got, err := openAIChatResponseToOllama("Qwen/Qwen3-8B", resp)
		if err != nil {
			t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
		}
		if got.Message.Content != "same text" {
			t.Fatalf("Content = %v, want %q", got.Message.Content, "same text")
		}
		if got.Message.ReasoningContent != "" {
			t.Fatalf("ReasoningContent = %q, want empty when it duplicates content", got.Message.ReasoningContent)
		}
		if got.Message.Reasoning != "" {
			t.Fatalf("Reasoning = %q, want empty when it duplicates content", got.Message.Reasoning)
		}
	})

	t.Run("identical reasoning fields prefer reasoning_content", func(t *testing.T) {
		resp := api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:             "assistant",
						Content:          "answer",
						ReasoningContent: "shared reasoning",
						Reasoning:        "shared reasoning",
					},
				},
			},
		}

		got, err := openAIChatResponseToOllama("Qwen/Qwen3-8B", resp)
		if err != nil {
			t.Fatalf("openAIChatResponseToOllama returned error: %v", err)
		}
		if got.Message.ReasoningContent != "shared reasoning" {
			t.Fatalf("ReasoningContent = %q, want %q", got.Message.ReasoningContent, "shared reasoning")
		}
		if got.Message.Reasoning != "" {
			t.Fatalf("Reasoning = %q, want empty when it duplicates reasoning_content", got.Message.Reasoning)
		}
	})
}

func TestHandleChatWithTools_StreamEmitsReasoningOnlyChunk(t *testing.T) {
	engine := &fakeChatCompletionEngine{
		resp: api.OpenAIChatResponse{
			Choices: []api.OpenAIChoice{
				{
					Message: &api.Message{
						Role:             "assistant",
						Content:          nil,
						ReasoningContent: "checking tool schema",
					},
				},
			},
		},
	}
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	req := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
	w := httptest.NewRecorder()

	s.handleChatWithTools(w, req, api.ChatRequest{
		Model:    "test/model",
		Messages: []api.Message{{Role: "user", Content: "hi"}},
		Tools: []api.Tool{{
			Type:     "function",
			Function: api.ToolFunction{Name: "exec"},
		}},
	}, engine, inference.Options{}, true)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 NDJSON chunks (reasoning + done), got %d: %s", len(lines), w.Body.String())
	}
	var chunk api.ChatResponse
	if err := json.Unmarshal([]byte(lines[0]), &chunk); err != nil {
		t.Fatalf("failed to decode first chunk: %v", err)
	}
	if chunk.Message == nil || chunk.Message.ReasoningContent != "checking tool schema" {
		t.Fatalf("first chunk message = %#v, want reasoning_content %q", chunk.Message, "checking tool schema")
	}
}
