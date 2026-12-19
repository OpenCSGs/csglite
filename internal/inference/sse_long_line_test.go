package inference

import (
	"strings"
	"testing"
)

func TestStreamHandlersAcceptLongSSELines(t *testing.T) {
	// Larger than bufio.MaxScanTokenSize (64 KiB).
	long := strings.Repeat("a", 128*1024)
	openAIStream := `data: {"choices":[{"delta":{"content":"` + long + `"}}]}` + "\n\ndata: [DONE]\n\n"
	remoteStream := `data: {"message":{"role":"assistant","content":"` + long + `"}}` + "\n\ndata: [DONE]\n\n"
	discard := func(string) {}

	tests := []struct {
		name   string
		handle func() (string, error)
	}{
		{"openai", func() (string, error) {
			return (&openAIEngine{}).handleStream(strings.NewReader(openAIStream), discard)
		}},
		{"llama", func() (string, error) {
			return (&llamaEngine{}).handleStream(strings.NewReader(openAIStream), discard, Options{})
		}},
		{"remote", func() (string, error) {
			return (&remoteEngine{}).handleSSEStream(strings.NewReader(remoteStream), discard)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.handle()
			if err != nil {
				t.Fatalf("stream error: %v", err)
			}
			if got != long {
				t.Fatalf("got %d bytes, want %d", len(got), len(long))
			}
		})
	}
}
