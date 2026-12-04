package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/opencsgs/csglite/internal/realtime"
)

type edgeRealtimeKey struct{}

// A shared realtime session binds all models for the life of the connection.
// The approved ID is the ASR or chat model. Voice uses the node operator's
// configured local ASR and TTS models alongside the approved chat model.
type edgeRealtimeBinding struct {
	sessionType string
	chat        string
	asr         string
	tts         string
}

func (b edgeRealtimeBinding) apply(cfg *realtime.SessionConfig) {
	cfg.Type = b.sessionType
	cfg.Model = b.chat
	if cfg.Audio == nil {
		cfg.Audio = &realtime.SessionAudio{}
	}
	if cfg.Audio.Input == nil {
		cfg.Audio.Input = &realtime.SessionAudioInput{}
	}
	if cfg.Audio.Input.Transcription == nil {
		cfg.Audio.Input.Transcription = &realtime.Transcription{}
	}
	cfg.Audio.Input.Transcription.Model = b.asr
	if cfg.Audio.Output == nil {
		cfg.Audio.Output = &realtime.SessionAudioOutput{}
	}
	cfg.Audio.Output.Model = b.tts
}

func (h edgeHost) realtimeVoiceDefaults() (edgeRealtimeBinding, bool) {
	cfg := h.s.cfg.Realtime
	if strings.TrimSpace(cfg.DefaultASRModel) == "" || strings.TrimSpace(cfg.DefaultTTSModel) == "" {
		return edgeRealtimeBinding{}, false
	}
	asr := h.readyRealtimeHelper(cfg.DefaultASRModel, "audio/transcriptions")
	tts := h.readyRealtimeHelper(cfg.DefaultTTSModel, "audio/speech")
	return edgeRealtimeBinding{sessionType: "realtime", asr: asr, tts: tts}, asr != "" && tts != ""
}

func (h edgeHost) readyRealtimeHelper(id, protocol string) string {
	info, ok := h.localModelInfo(h.s.resolveLocalModelStorageID(id))
	if !ok || info.LocalInference == nil || !info.LocalInference.Supported || !slices.Contains(edgeLocalProtocols(info), protocol) {
		return ""
	}
	return info.ID
}

// The gateway replaces the public model name in ?model= with the approved
// application's local storage ID before opening the tunnel WebSocket.
func (h edgeHost) handleRealtime(w http.ResponseWriter, r *http.Request) {
	modelID := r.URL.Query().Get("model")
	transcription := r.URL.Path == "/v1/realtime/transcription"
	protocol := "chat/completions"
	if transcription {
		protocol = "realtime/transcription"
	}
	model, _, err := h.localModelRoute(modelID, protocol)
	if err != nil {
		writeOpenAIInferenceError(w, err)
		return
	}

	binding := edgeRealtimeBinding{sessionType: "transcription", asr: model}
	if !transcription {
		var ready bool
		binding, ready = h.realtimeVoiceDefaults()
		if !ready {
			writeOpenAIError(w, http.StatusServiceUnavailable, "server_error", "shared voice session requires the node's local ASR and TTS models")
			return
		}
		binding.chat = model
	}
	h.s.handleRealtimeWebSocket(w, r.WithContext(context.WithValue(r.Context(), edgeRealtimeKey{}, binding)))
}
