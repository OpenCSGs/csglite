package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestNormalizeResponsesVisibleTextStripsThinkBlocks(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "leading think block",
			in:   "<think>The user greeted us.</think>\n\nHi! How can I help?",
			want: "Hi! How can I help?",
		},
		{
			name: "case insensitive tags",
			in:   "<THINK>hidden</THINK>\nOK",
			want: "OK",
		},
		{
			name: "middle think block",
			in:   "hello <think>hidden</think> world",
			want: "hello  world",
		},
		{
			name: "unfinished think block",
			in:   "visible <think>hidden",
			want: "visible ",
		},
		{
			name: "plain text",
			in:   "show <thinking> as normal text",
			want: "show <thinking> as normal text",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeResponsesVisibleText(tt.in); got != tt.want {
				t.Fatalf("normalizeResponsesVisibleText() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResponsesThinkTagFilterHandlesSplitTags(t *testing.T) {
	filter := newResponsesThinkTagFilter()
	chunks := []string{
		"<thi",
		"nk>hidden reasoning</th",
		"ink>\n\nHi",
		" there",
	}
	var got string
	for _, chunk := range chunks {
		got += filter.Push(chunk)
	}
	got += filter.Flush()

	if want := "Hi there"; got != want {
		t.Fatalf("streamed visible text = %q, want %q", got, want)
	}
}

func TestResponsesThinkTagFilterPreservesNonTagPrefixAcrossChunks(t *testing.T) {
	filter := newResponsesThinkTagFilter()
	got := filter.Push("use <thi")
	got += filter.Push("s normally")
	got += filter.Flush()

	if want := "use <this normally"; got != want {
		t.Fatalf("streamed visible text = %q, want %q", got, want)
	}
}

func TestResponsesInputReasoningMergesIntoAssistantMessage(t *testing.T) {
	input := []interface{}{
		map[string]interface{}{
			"type": "reasoning",
			"content": []interface{}{
				map[string]interface{}{"type": "reasoning_text", "text": "hidden reasoning"},
			},
		},
		map[string]interface{}{
			"type": "message",
			"role": "assistant",
			"content": []interface{}{
				map[string]interface{}{"type": "output_text", "text": "visible answer"},
			},
		},
		map[string]interface{}{
			"type": "message",
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "input_text", "text": "continue"},
			},
		},
	}

	messages, err := responsesInputToOpenAIMessages(input)
	if err != nil {
		t.Fatalf("responsesInputToOpenAIMessages() error = %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(messages))
	}
	if messages[0].Role != "assistant" || messages[0].Content != "visible answer" || messages[0].ReasoningContent != "hidden reasoning" {
		t.Fatalf("assistant message = %#v, want content and reasoning_content preserved", messages[0])
	}
}

func TestResponsesInputReasoningAttachedToToolCallAssistant(t *testing.T) {
	input := []interface{}{
		map[string]interface{}{
			"type": "reasoning",
			"content": []interface{}{
				map[string]interface{}{"type": "reasoning_text", "text": "plan to list dir"},
			},
		},
		map[string]interface{}{
			"type":      "function_call",
			"call_id":   "call_1",
			"name":      "list_dir",
			"arguments": `{}`,
		},
		map[string]interface{}{
			"type": "function_call_output",
			"name": "list_dir", "call_id": "call_1",
			"output": "ok",
		},
		map[string]interface{}{
			"type": "message", "role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "input_text", "text": "thanks"},
			},
		},
	}

	messages, err := responsesInputToOpenAIMessages(input)
	if err != nil {
		t.Fatalf("responsesInputToOpenAIMessages() error = %v", err)
	}
	if len(messages) < 2 {
		t.Fatalf("len(messages) = %d, want >= 2", len(messages))
	}
	toolAssistant := messages[0]
	if len(toolAssistant.ToolCalls) != 1 || toolAssistant.ToolCalls[0].Function.Name != "list_dir" {
		t.Fatalf("tool assistant = %#v", toolAssistant)
	}
	if toolAssistant.ReasoningContent != "plan to list dir" {
		t.Fatalf("ReasoningContent = %q, want plan to list dir", toolAssistant.ReasoningContent)
	}
}

func TestResponsesInputEncryptedReasoningAttachedToToolCallAssistant(t *testing.T) {
	input := []interface{}{
		map[string]interface{}{
			"type":              "reasoning",
			"encrypted_content": "opaque reasoning replay",
		},
		map[string]interface{}{
			"type":      "function_call",
			"call_id":   "call_1",
			"name":      "list_dir",
			"arguments": `{}`,
		},
		map[string]interface{}{
			"type":    "function_call_output",
			"name":    "list_dir",
			"call_id": "call_1",
			"output":  "ok",
		},
	}

	messages, err := responsesInputToOpenAIMessages(input)
	if err != nil {
		t.Fatalf("responsesInputToOpenAIMessages() error = %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(messages))
	}
	toolAssistant := messages[0]
	if len(toolAssistant.ToolCalls) != 1 || toolAssistant.ToolCalls[0].Function.Name != "list_dir" {
		t.Fatalf("tool assistant = %#v", toolAssistant)
	}
	if toolAssistant.ReasoningContent != "opaque reasoning replay" {
		t.Fatalf("ReasoningContent = %q, want opaque reasoning replay", toolAssistant.ReasoningContent)
	}
}

func TestResponsesOutputFromOpenAIChatResponseIncludesReasoningItem(t *testing.T) {
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:             "assistant",
				Content:          "visible answer",
				ReasoningContent: "hidden reasoning",
			},
		}},
	}

	output, outputText := responsesOutputFromOpenAIChatResponse(resp)
	if outputText != "visible answer" {
		t.Fatalf("outputText = %q, want visible answer", outputText)
	}
	if len(output) != 2 {
		t.Fatalf("len(output) = %d, want reasoning and message items", len(output))
	}
	reasoning, ok := output[0].(map[string]interface{})
	if !ok {
		t.Fatalf("reasoning item = %#v", output[0])
	}
	if reasoning["type"] != "reasoning" || responsesReasoningItemText(reasoning) != "hidden reasoning" {
		t.Fatalf("reasoning item = %#v, want hidden reasoning", reasoning)
	}
	if reasoning["encrypted_content"] != "hidden reasoning" {
		t.Fatalf("encrypted_content = %#v, want hidden reasoning", reasoning["encrypted_content"])
	}
	summary, ok := reasoning["summary"].([]map[string]interface{})
	if !ok || len(summary) != 1 || summary[0]["text"] != "hidden reasoning" {
		t.Fatalf("summary = %#v, want hidden reasoning summary", reasoning["summary"])
	}
}

func TestResponsesUsageFromOpenAIDerivesOutputTokens(t *testing.T) {
	resp := api.OpenAIChatResponse{
		Usage: api.OpenAIUsage{PromptTokens: 20, TotalTokens: 120},
	}

	usage := responsesUsageFromOpenAI(resp, 10, "short reply")
	if usage["input_tokens"] != 20 || usage["output_tokens"] != 100 || usage["total_tokens"] != 120 {
		t.Fatalf("usage = %v, want input_tokens=20, output_tokens=100, total_tokens=120", usage)
	}
}

func TestResponsesUsageFromOpenAIPartialCounts(t *testing.T) {
	tests := []struct {
		name       string
		usage      api.OpenAIUsage
		wantInput  int
		wantOutput int
		wantTotal  int
	}{
		{
			name:       "prompt and completion without total",
			usage:      api.OpenAIUsage{PromptTokens: 20, CompletionTokens: 35},
			wantInput:  20,
			wantOutput: 35,
			wantTotal:  55,
		},
		{
			name:       "prompt only without total",
			usage:      api.OpenAIUsage{PromptTokens: 20},
			wantInput:  20,
			wantOutput: estimateAnthropicTokens("short reply"),
			wantTotal:  20 + estimateAnthropicTokens("short reply"),
		},
		{
			name:       "completion only without total",
			usage:      api.OpenAIUsage{CompletionTokens: 35},
			wantInput:  10,
			wantOutput: 35,
			wantTotal:  45,
		},
		{
			name:       "prompt equals total",
			usage:      api.OpenAIUsage{PromptTokens: 20, TotalTokens: 20},
			wantInput:  20,
			wantOutput: estimateAnthropicTokens("short reply"),
			wantTotal:  20 + estimateAnthropicTokens("short reply"),
		},
		{
			name:       "completion equals total",
			usage:      api.OpenAIUsage{CompletionTokens: 35, TotalTokens: 35},
			wantInput:  10,
			wantOutput: 35,
			wantTotal:  45,
		},
		{
			name:       "input derived from total and completion",
			usage:      api.OpenAIUsage{CompletionTokens: 35, TotalTokens: 50},
			wantInput:  15,
			wantOutput: 35,
			wantTotal:  50,
		},
		{
			name:       "total below the sum of both sides",
			usage:      api.OpenAIUsage{PromptTokens: 20, CompletionTokens: 35, TotalTokens: 40},
			wantInput:  20,
			wantOutput: 35,
			wantTotal:  55,
		},
		{
			name:       "all zero falls back to estimates",
			usage:      api.OpenAIUsage{},
			wantInput:  10,
			wantOutput: estimateAnthropicTokens("short reply"),
			wantTotal:  10 + estimateAnthropicTokens("short reply"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := api.OpenAIChatResponse{Usage: tt.usage}
			usage := responsesUsageFromOpenAI(resp, 10, "short reply")
			if usage["input_tokens"] != tt.wantInput || usage["output_tokens"] != tt.wantOutput || usage["total_tokens"] != tt.wantTotal {
				t.Fatalf("usage = %v, want input_tokens=%d, output_tokens=%d, total_tokens=%d",
					usage, tt.wantInput, tt.wantOutput, tt.wantTotal)
			}
		})
	}
}

func TestResponsesInputPreservesInputImageParts(t *testing.T) {
	const dataURL = "data:image/png;base64,iVBORw0KGgo="
	input := []interface{}{
		map[string]interface{}{
			"type": "message",
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "input_text", "text": "what is in these images?"},
				map[string]interface{}{"type": "input_image", "image_url": dataURL, "detail": "low"},
				map[string]interface{}{"type": "input_image", "image_url": "https://example.com/cat.png"},
			},
		},
		map[string]interface{}{
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "input_text", "text": "text only"},
			},
		},
	}
	want := []interface{}{
		map[string]interface{}{"type": "text", "text": "what is in these images?"},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": dataURL, "detail": "low"}},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "https://example.com/cat.png"}},
	}

	openAIMessages, err := responsesInputToOpenAIMessages(input)
	if err != nil {
		t.Fatalf("responsesInputToOpenAIMessages() error = %v", err)
	}
	if len(openAIMessages) != 2 {
		t.Fatalf("len(openAIMessages) = %d, want 2", len(openAIMessages))
	}
	if !reflect.DeepEqual(openAIMessages[0].Content, want) {
		t.Fatalf("openai content = %#v, want %#v", openAIMessages[0].Content, want)
	}
	if openAIMessages[1].Content != "text only" {
		t.Fatalf("text-only openai content = %#v, want plain string", openAIMessages[1].Content)
	}

	messages := responsesInputToMessages(input)
	if len(messages) != 2 {
		t.Fatalf("len(messages) = %d, want 2", len(messages))
	}
	if !reflect.DeepEqual(messages[0].Content, want) {
		t.Fatalf("inference content = %#v, want %#v", messages[0].Content, want)
	}
	if messages[1].Content != "text only" {
		t.Fatalf("text-only inference content = %#v, want plain string", messages[1].Content)
	}
}

func TestResponsesInputForwardsToolOutputImages(t *testing.T) {
	const dataURL = "data:image/png;base64,aGk="
	call := func(id string) map[string]interface{} {
		return map[string]interface{}{"type": "function_call", "call_id": id, "name": "view_image", "arguments": "{}"}
	}
	output := func(id string, value interface{}) map[string]interface{} {
		return map[string]interface{}{"type": "function_call_output", "call_id": id, "output": value}
	}
	image := []interface{}{map[string]interface{}{"type": "input_image", "image_url": dataURL}}
	imageMessage := `{"role":"user","content":[{"image_url":{"url":"` + dataURL + `"},"type":"image_url"}]}`
	assistant := func(ids ...string) string {
		calls := make([]string, 0, len(ids))
		for _, id := range ids {
			calls = append(calls, `{"id":"`+id+`","type":"function","function":{"name":"view_image","arguments":"{}"}}`)
		}
		return `{"role":"assistant","content":null,"tool_calls":[` + strings.Join(calls, ",") + `]}`
	}
	tool := func(id, content string) string {
		return `{"role":"tool","content":"` + content + `","tool_call_id":"` + id + `"}`
	}

	cases := []struct {
		name  string
		input interface{}
		want  []string
	}{
		{
			name: "parallel calls keep tool messages adjacent",
			input: []interface{}{
				call("call_1"), call("call_2"),
				output("call_1", image), output("call_2", "done"),
			},
			want: []string{assistant("call_1", "call_2"), tool("call_1", ""), tool("call_2", "done"), imageMessage},
		},
		{
			name: "images precede the next call",
			input: []interface{}{
				call("call_1"), output("call_1", image),
				call("call_2"), output("call_2", "done"),
			},
			want: []string{assistant("call_1"), tool("call_1", ""), imageMessage, assistant("call_2"), tool("call_2", "done")},
		},
		{
			name:  "single item input",
			input: output("call_1", image),
			want:  []string{tool("call_1", ""), imageMessage},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			messages, err := responsesInputToOpenAIMessages(tc.input)
			if err != nil {
				t.Fatalf("responsesInputToOpenAIMessages() error = %v", err)
			}
			data, err := json.Marshal(messages)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if want := "[" + strings.Join(tc.want, ",") + "]"; string(data) != want {
				t.Fatalf("messages =\n%s\nwant\n%s", data, want)
			}
		})
	}
}

func TestResponsesOutputFromOpenAIChatResponseUsesReasoningField(t *testing.T) {
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:      "assistant",
				Content:   "visible answer",
				Reasoning: "hidden reasoning",
			},
		}},
	}

	output, _ := responsesOutputFromOpenAIChatResponse(resp)
	if len(output) != 2 {
		t.Fatalf("len(output) = %d, want reasoning and message items", len(output))
	}
	reasoning, ok := output[0].(map[string]interface{})
	if !ok || reasoning["type"] != "reasoning" || responsesReasoningItemText(reasoning) != "hidden reasoning" {
		t.Fatalf("reasoning item = %#v, want hidden reasoning", output[0])
	}
}

func TestResponsesOutputFromOpenAIChatResponseSkipsBlankReasoningContent(t *testing.T) {
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{
				Role:             "assistant",
				Content:          "visible answer",
				ReasoningContent: "\n\n",
				Reasoning:        "hidden reasoning",
			},
		}},
	}

	output, _ := responsesOutputFromOpenAIChatResponse(resp)
	if len(output) != 2 {
		t.Fatalf("len(output) = %d, want reasoning and message items", len(output))
	}
	reasoning, ok := output[0].(map[string]interface{})
	if !ok || responsesReasoningItemText(reasoning) != "hidden reasoning" {
		t.Fatalf("reasoning item = %#v, want hidden reasoning", output[0])
	}
}
