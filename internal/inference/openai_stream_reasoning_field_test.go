package inference

import (
	"strings"
	"testing"
)

func TestHandleStreamReadsReasoningField(t *testing.T) {
	// Some OpenAI-compatible backends (e.g. OpenRouter, vLLM) stream the
	// thinking in delta.reasoning instead of delta.reasoning_content.
	stream := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning":"let me "}}]}`,
		`data: {"choices":[{"delta":{"reasoning":"think"}}]}`,
		`data: {"choices":[{"delta":{"content":"answer"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
		``,
	}, "\n")

	e := &openAIEngine{}
	var tokens []string
	got, err := e.handleStream(strings.NewReader(stream), func(s string) { tokens = append(tokens, s) })
	if err != nil {
		t.Fatalf("handleStream: %v", err)
	}
	want := "<think>let me think</think>answer"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if strings.Join(tokens, "") != want {
		t.Fatalf("streamed %q, want %q", strings.Join(tokens, ""), want)
	}
}

func TestHandleStreamPrefersReasoningContent(t *testing.T) {
	stream := `data: {"choices":[{"delta":{"reasoning_content":"A","reasoning":"A"}}]}` + "\n" +
		`data: {"choices":[{"delta":{"content":"x"},"finish_reason":"stop"}]}` + "\n" + "data: [DONE]\n"
	e := &openAIEngine{}
	got, err := e.handleStream(strings.NewReader(stream), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if got != "<think>A</think>x" {
		t.Fatalf("got %q", got)
	}
}
