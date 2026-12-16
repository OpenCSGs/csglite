package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
)

type captureGenerateSystemEngine struct {
	generateCalled bool
	generatePrompt string
	chatCalled     bool
	chatMessages   []inference.Message
}

func (e *captureGenerateSystemEngine) Generate(_ context.Context, prompt string, _ inference.Options, onToken inference.TokenCallback) (string, error) {
	e.generateCalled = true
	e.generatePrompt = prompt
	if onToken != nil {
		onToken("ok")
	}
	return "ok", nil
}

func (e *captureGenerateSystemEngine) Chat(_ context.Context, messages []inference.Message, _ inference.Options, onToken inference.TokenCallback) (string, error) {
	e.chatCalled = true
	e.chatMessages = append([]inference.Message(nil), messages...)
	if onToken != nil {
		onToken("ok")
	}
	return "ok", nil
}

func (e *captureGenerateSystemEngine) Close() error { return nil }

func (e *captureGenerateSystemEngine) ModelName() string { return "test/model" }

func TestHandleGenerateSystemPrompt(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		wantChat     bool
		wantGenerate bool
		wantSystem   string
		wantPrompt   string
	}{
		{
			name:       "non_streaming_with_system",
			body:       `{"model":"test/model","stream":false,"system":"You are concise.","prompt":"hi"}`,
			wantChat:   true,
			wantSystem: "You are concise.",
			wantPrompt: "hi",
		},
		{
			name:       "streaming_with_system",
			body:       `{"model":"test/model","stream":true,"system":"You are terse.","prompt":"hello"}`,
			wantChat:   true,
			wantSystem: "You are terse.",
			wantPrompt: "hello",
		},
		{
			name:         "without_system_uses_generate",
			body:         `{"model":"test/model","stream":false,"prompt":"hi"}`,
			wantGenerate: true,
			wantPrompt:   "hi",
		},
		{
			name:         "empty_system_uses_generate",
			body:         `{"model":"test/model","stream":false,"system":"","prompt":"hi"}`,
			wantGenerate: true,
			wantPrompt:   "hi",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			useIsolatedStorageHome(t)
			t.Setenv("PATH", "")
			t.Setenv("APPDATA", "")

			eng := &captureGenerateSystemEngine{}
			s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
			s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}

			req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			s.handleGenerate(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if eng.chatCalled != tc.wantChat {
				t.Fatalf("chatCalled = %v, want %v", eng.chatCalled, tc.wantChat)
			}
			if eng.generateCalled != tc.wantGenerate {
				t.Fatalf("generateCalled = %v, want %v", eng.generateCalled, tc.wantGenerate)
			}
			if tc.wantChat {
				if len(eng.chatMessages) != 2 {
					t.Fatalf("chatMessages len = %d, want 2", len(eng.chatMessages))
				}
				if eng.chatMessages[0].Role != "system" || eng.chatMessages[0].Content != tc.wantSystem {
					t.Errorf("messages[0] = %+v, want role=system content=%q", eng.chatMessages[0], tc.wantSystem)
				}
				if eng.chatMessages[1].Role != "user" || eng.chatMessages[1].Content != tc.wantPrompt {
					t.Errorf("messages[1] = %+v, want role=user content=%q", eng.chatMessages[1], tc.wantPrompt)
				}
			}
			if tc.wantGenerate && eng.generatePrompt != tc.wantPrompt {
				t.Errorf("generatePrompt = %q, want %q", eng.generatePrompt, tc.wantPrompt)
			}
		})
	}
}
