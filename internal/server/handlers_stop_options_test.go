package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
)

type captureStopEngine struct {
	captureMaxTokensEngine
	stop []string
}

func (e *captureStopEngine) Generate(_ context.Context, _ string, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.stop = opts.Stop
	return "ok", nil
}

func (e *captureStopEngine) Chat(_ context.Context, _ []inference.Message, opts inference.Options, _ inference.TokenCallback) (string, error) {
	e.stop = opts.Stop
	return "ok", nil
}

func TestOllamaEndpointsForwardStopOption(t *testing.T) {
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
		want    []string
	}{
		{"array", `{"stop":["\n","END"]}`, []string{"\n", "END"}},
		{"string", `{"stop":"END"}`, []string{"END"}},
		{"omitted", `{}`, nil},
		// Unsupported values were ignored before stop was read; keep accepting them.
		{"number", `{"stop":123}`, nil},
		{"bool", `{"stop":true}`, nil},
		{"object", `{"stop":{"a":1}}`, nil},
		{"mixed array", `{"stop":["END",1]}`, nil},
		{"null array", `{"stop":[null]}`, nil},
		{"array with null", `{"stop":["END",null]}`, nil},
	}
	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.path+"/"+tc.name, func(t *testing.T) {
				useIsolatedStorageHome(t)
				t.Setenv("PATH", "")
				t.Setenv("APPDATA", "")
				eng := &captureStopEngine{}
				s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
				s.engines["test/model"] = &managedEngine{engine: eng, numCtx: 8192, numParallel: 1}

				body := `{"model":"test/model","stream":false,` + ep.input + `,"options":` + tc.options + `}`
				req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(body))
				w := httptest.NewRecorder()
				ep.handler(s)(w, req)

				if w.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
				}
				if !slices.Equal(eng.stop, tc.want) {
					t.Errorf("stop = %q, want %q", eng.stop, tc.want)
				}
			})
		}
	}
}
