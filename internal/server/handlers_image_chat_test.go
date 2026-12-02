package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/model"
)

// newImageGenerationTestModel creates a local Diffusers checkpoint without a
// root config.json, the layout that used to send image models into the
// llama.cpp SafeTensors converter.
func newImageGenerationTestModel(t *testing.T) (*Server, string) {
	t.Helper()
	s := newTestServerWithConfig(t, &config.Config{
		ModelDir:   config.ModelDirForStorage(t.TempDir()),
		DatasetDir: config.DatasetDirForStorage(t.TempDir()),
	})
	lm := &model.LocalModel{
		Namespace:   "Qwen",
		Name:        "Qwen-Image-2.1",
		Format:      model.FormatSafeTensors,
		PipelineTag: "text-to-image",
		Files:       []string{"model_index.json", "transformer/model.safetensors"},
	}
	modelDir := model.ModelDir(s.cfg.ModelDir, lm.Namespace, lm.Name)
	if err := os.MkdirAll(filepath.Join(modelDir, "transformer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "model_index.json"), []byte(`{"_class_name":"QwenImage21Pipeline"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "transformer", "model.safetensors"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := model.SaveManifestInDir(modelDir, lm); err != nil {
		t.Fatal(err)
	}
	return s, lm.Namespace + "/" + lm.Name
}

func TestTextGenerationRuntimeRefusesImageModel(t *testing.T) {
	s, modelID := newImageGenerationTestModel(t)
	if !s.modelUsesImageGenerationEngine(modelID) {
		t.Fatalf("modelUsesImageGenerationEngine(%q) = false, want true", modelID)
	}

	_, err := s.getOrLoadEngineFullMode(modelID, nil, 0, 0, -1, "", "", "", engineModeChat, inference.SpeculativeConfig{}, false)
	if err == nil {
		t.Fatal("getOrLoadEngineFullMode succeeded, want an image generation refusal")
	}
	if got := inference.HTTPStatusCode(err); got != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %v", got, http.StatusBadRequest, err)
	}
	for _, want := range []string{"image generation", "/v1/images/generations", "/v1/images/edits"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to mention %q", err, want)
		}
	}
}

func TestChatRefusesImageModel(t *testing.T) {
	s, modelID := newImageGenerationTestModel(t)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":false}`, modelID)
	req := httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleChat(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "image generation") {
		t.Fatalf("body = %s, want an image generation refusal", w.Body.String())
	}
}

func TestGenerateRefusesImageModel(t *testing.T) {
	s, modelID := newImageGenerationTestModel(t)
	body := fmt.Sprintf(`{"model":%q,"prompt":"hello","stream":false}`, modelID)
	req := httptest.NewRequest(http.MethodPost, "/api/generate", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleGenerate(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "image generation") {
		t.Fatalf("body = %s, want an image generation refusal", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "inference error") {
		t.Fatalf("body = %s, want a clean error message", w.Body.String())
	}
}

func TestOpenAIChatCompletionsRefusesImageModel(t *testing.T) {
	s, modelID := newImageGenerationTestModel(t)
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hello"}],"stream":false}`, modelID)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()

	s.handleOpenAIChatCompletions(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "image generation") {
		t.Fatalf("body = %s, want an image generation refusal", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "invalid_request_error") {
		t.Fatalf("body = %s, want invalid_request_error", w.Body.String())
	}
}
