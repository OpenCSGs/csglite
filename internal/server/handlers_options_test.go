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

type captureOptsEngine struct {
	opts inference.Options
}

func (e *captureOptsEngine) Generate(_ context.Context, _ string, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.opts = opts
	return "ok", nil
}

func (e *captureOptsEngine) Chat(_ context.Context, _ []inference.Message, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.opts = opts
	return "ok", nil
}

func (e *captureOptsEngine) Close() error { return nil }

func (e *captureOptsEngine) ModelName() string { return "test/model" }

func TestOllamaEndpointsHonorExplicitZeroSamplingOptions(t *testing.T) {
	if inference.DefaultOptions().Temperature == 0 || inference.DefaultOptions().TopP == 0 {
		t.Fatal("test assumes non-zero default temperature and top_p")
	}
	cases := []struct {
		name    string
		path    string
		body    string
		handler func(*Server) http.HandlerFunc
	}{
		{"chat", "/api/chat", `{"model":"test/model","stream":false,"messages":[{"role":"user","content":"hi"}],"options":{"temperature":0,"top_p":0}}`,
			func(s *Server) http.HandlerFunc { return s.handleChat }},
		{"generate", "/api/generate", `{"model":"test/model","stream":false,"prompt":"hi","options":{"temperature":0,"top_p":0}}`,
			func(s *Server) http.HandlerFunc { return s.handleGenerate }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := &captureOptsEngine{}
			s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
			s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			tc.handler(s)(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if eng.opts.Temperature != 0 {
				t.Errorf("temperature = %v, want 0", eng.opts.Temperature)
			}
			if eng.opts.TopP != 0 {
				t.Errorf("top_p = %v, want 0", eng.opts.TopP)
			}
		})
	}
}
