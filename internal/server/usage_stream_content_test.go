package server

import "testing"

func TestExtractStreamContentDataWithoutSpace(t *testing.T) {
	openAI := []byte("data:{\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata:[DONE]\n\n")
	if got := extractOpenAIStreamContent(openAI); got != "hi" {
		t.Errorf("extractOpenAIStreamContent = %q, want %q", got, "hi")
	}

	anthropic := []byte("event:content_block_delta\ndata:{\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n")
	if got := extractAnthropicStreamContent(anthropic); got != "hi" {
		t.Errorf("extractAnthropicStreamContent = %q, want %q", got, "hi")
	}
}
