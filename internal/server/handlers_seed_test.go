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

type captureSeedEngine struct {
	seed int
}

func (e *captureSeedEngine) Generate(_ context.Context, _ string, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.seed = opts.Seed
	return "ok", nil
}

func (e *captureSeedEngine) Chat(_ context.Context, _ []inference.Message, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.seed = opts.Seed
	return "ok", nil
}

func (e *captureSeedEngine) Close() error { return nil }

func (e *captureSeedEngine) ModelName() string { return "test/model" }

func TestOllamaEndpointsForwardSeedOption(t *testing.T) {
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
		{"explicit", `{"seed":42}`, 42},
		{"zero", `{"seed":0}`, 0},
		{"omitted", `{}`, inference.DefaultOptions().Seed},
	}
	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.path+"/"+tc.name, func(t *testing.T) {
				useIsolatedStorageHome(t)
				// Keep New() from probing installed app CLIs: they can still be
				// writing into the temp HOME when it is removed.
				t.Setenv("PATH", "")
				t.Setenv("APPDATA", "")
				eng := &captureSeedEngine{}
				s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
				s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}

				body := `{"model":"test/model","stream":false,` + ep.input + `,"options":` + tc.options + `}`
				req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(body))
				w := httptest.NewRecorder()
				ep.handler(s)(w, req)

				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
				}
				if eng.seed != tc.want {
					t.Errorf("seed = %d, want %d", eng.seed, tc.want)
				}
			})
		}
	}
}
