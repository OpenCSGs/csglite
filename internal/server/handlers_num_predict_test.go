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

type captureMaxTokensEngine struct {
	maxTokens int
}

func (e *captureMaxTokensEngine) Generate(_ context.Context, _ string, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.maxTokens = opts.MaxTokens
	return "ok", nil
}

func (e *captureMaxTokensEngine) Chat(_ context.Context, _ []inference.Message, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.maxTokens = opts.MaxTokens
	return "ok", nil
}

func (e *captureMaxTokensEngine) Close() error { return nil }

func (e *captureMaxTokensEngine) ModelName() string { return "test/model" }

func TestOllamaEndpointsForwardNumPredictOption(t *testing.T) {
	defaultMaxTokens := inference.DefaultOptions().MaxTokens
	endpoints := []struct {
		path    string
		input   string
		handler func(*Server) http.HandlerFunc
	}{
		{"/api/chat", `"messages":[{"role":"user","content":"hi"}]`,
			func(s *Server) http.HandlerFunc { return s.handleChat }},
		{"/api/generate", `"prompt":"hi"`,
			func(s *Server) http.HandlerFunc { return s.handleGenerate }},
	}
	cases := []struct {
		name    string
		options string
		want    int
	}{
		{"num_predict_positive", `{"num_predict":5}`, 5},
		{"max_tokens_positive", `{"max_tokens":12}`, 12},
		{"max_tokens_precedence", `{"max_tokens":12,"num_predict":5}`, 12},
		{"num_predict_zero", `{"num_predict":0}`, defaultMaxTokens},
		{"num_predict_negative", `{"num_predict":-1}`, defaultMaxTokens},
		{"omitted", `{}`, defaultMaxTokens},
	}
	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.path+"/"+tc.name, func(t *testing.T) {
				useIsolatedStorageHome(t)
				// Keep New() from probing installed app CLIs: they can still be
				// writing into the temp HOME when it is removed.
				t.Setenv("PATH", "")
				t.Setenv("APPDATA", "")
				eng := &captureMaxTokensEngine{}
				s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
				s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}

				body := `{"model":"test/model","stream":false,` + ep.input + `,"options":` + tc.options + `}`
				req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(body))
				w := httptest.NewRecorder()
				ep.handler(s)(w, req)

				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
				}
				if eng.maxTokens != tc.want {
					t.Errorf("maxTokens = %d, want %d", eng.maxTokens, tc.want)
				}
			})
		}
	}
}
