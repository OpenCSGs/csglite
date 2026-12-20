package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/tts"
	"github.com/opencsgs/csglite/pkg/api"
)

type failingRoutedSpeechEngine struct{ gatewaySpeechEngine }

func (*failingRoutedSpeechEngine) RoutedNode() (string, string) { return "node-1", "worker" }

func (*failingRoutedSpeechEngine) SpeakStream(context.Context, api.OpenAIAudioSpeechRequest, func(tts.Chunk) error) error {
	return inference.NewHTTPStatusError(http.StatusForbidden, "model is not shared by this node")
}

func TestStreamAudioSpeechRoutedErrorKeepsStatusAndLocalEngine(t *testing.T) {
	s := newLocalAuxiliaryProtocolTestServer(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)

	s.streamAudioSpeech(w, r, &failingRoutedSpeechEngine{}, api.OpenAIAudioSpeechRequest{Model: "org/speech", ResponseFormat: "mp3", Stream: true})

	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "not shared") {
		t.Fatalf("upstream error not preserved: %d %s", w.Code, w.Body.String())
	}
	if _, ok := s.ttsEngines["org/speech"]; !ok {
		t.Fatal("routed failure evicted the local speech engine")
	}
}
