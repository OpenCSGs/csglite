package server

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/internal/realtime"
)

func edgeMultipartRequest(t *testing.T, path, modelID, fileField string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("model", modelID); err != nil {
		t.Fatal(err)
	}
	if err := form.WriteField("prompt", "Add color"); err != nil {
		t.Fatal(err)
	}
	part, err := form.CreateFormFile(fileField, "input.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte{0, 255, 1, 13, 10}); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	return req
}

func TestEdgeRoutesLocalMediaAndDecisions(t *testing.T) {
	s := newLocalAuxiliaryProtocolTestServer(t)
	handler := (edgeHost{s}).InferenceHandler()
	for _, tc := range []struct {
		protocol, model, fields, fileField, result string
	}{
		{"images/generations", "org/image", `,"prompt":"a cat","response_format":"b64_json"`, "", "ZmFrZS1wbmc="},
		{"images/edits", "org/edit", "", "image", "ZmFrZS1wbmc="},
		{"audio/transcriptions", "org/asr", "", "file", "recognized audio"},
		{"audio/speech", "org/speech", `,"input":"hello","response_format":"wav"`, "", "RIFF\x00\xffaudio"},
		{"decisions", "org/laya", `,"input":"I need a refund.","questions":[{"type":"predicate","name":"refund","instructions":"Refund requested?"}]`, "", `"probability":0.9`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			send := func(id string) *httptest.ResponseRecorder {
				t.Helper()
				path := "/v1/" + tc.protocol
				var req *http.Request
				if tc.fileField != "" {
					req = edgeMultipartRequest(t, path, id, tc.fileField)
				} else {
					req = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"`+id+`"`+tc.fields+`}`))
					req.Header.Set("Content-Type", "application/json")
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				return w
			}
			rec := send(tc.model)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.result) {
				t.Fatalf("local inference = %d %s", rec.Code, rec.Body)
			}
			rec = send("org/embedding")
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "endpoint does not match shared model capability") {
				t.Fatalf("mismatched model = %d %s, want 400", rec.Code, rec.Body)
			}
		})
	}
}

type edgeCountingBody struct {
	io.ReadCloser
	bytesRead int
}

func (b *edgeCountingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytesRead += n
	return n, err
}

func TestProviderPoolUsageMiddlewareDoesNotReadMultipart(t *testing.T) {
	for _, thread := range []string{"", "explicit-thread"} {
		req := edgeMultipartRequest(t, "/v1/images/edits", "org/edit", "image")
		req.Header.Set(observabilityThreadIDHeader, thread)
		body := &edgeCountingBody{ReadCloser: req.Body}
		req.Body = body
		handler := providerPoolUsageMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if body.bytesRead != 0 || r.Body != body {
				t.Errorf("middleware consumed or replaced the upload before routing")
			}
			want := ""
			if thread != "" {
				want = "thread::" + thread
			}
			if got := providerPoolUsageCaptureFromContext(r.Context()).affinity; got != want {
				t.Errorf("affinity = %q, want %q", got, want)
			}
		}))
		handler.ServeHTTP(httptest.NewRecorder(), req)
	}
}

func TestEdgeInferenceReportsBodyLimit(t *testing.T) {
	s := newTestServer(t)
	handler := (edgeHost{s}).InferenceHandler()
	multipartReq := edgeMultipartRequest(t, "/v1/images/edits", "org/edit", "image")
	jsonReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/chat"}`))
	jsonReq.Header.Set("Content-Type", "application/json")
	for _, req := range []*http.Request{multipartReq, jsonReq} {
		t.Run(req.URL.Path, func(t *testing.T) {
			w := httptest.NewRecorder()
			// Model the tunnel's reader with a small limit to exercise the
			// streaming failure without allocating a full-size upload.
			req.Body = http.MaxBytesReader(w, req.Body, req.ContentLength-1)
			handler.ServeHTTP(w, req)
			if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "edge request body is too large") {
				t.Fatalf("body limit = %d %s, want 413", w.Code, w.Body)
			}
		})
	}
}

func TestEdgeSubmitRejectsNegativeMediaPrice(t *testing.T) {
	s := newTestServer(t)
	w := httptest.NewRecorder()
	// A nil manager makes sure the handler refuses the price before contacting the gateway.
	s.handleEdgeSubmit(w, httptest.NewRequest(http.MethodPost, "/api/edge/applications",
		strings.NewReader(`{"model_name":"image","local_model_id":"org/image","media_price":-1}`)), nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "media_price must be non-negative") {
		t.Fatalf("invalid price = %d %s, want 400", w.Code, w.Body)
	}
}

func TestEdgeRealtimeBindsApprovedStorageIDs(t *testing.T) {
	s := newTestServer(t)
	const chat = "org/chat"
	const defaultASR = "Qwen/Qwen3-ASR-0.6B"
	const approvedASR = "Qwen/Qwen3-ASR-1.7B"
	const ttsModel = "hexgrad/Kokoro-82M"
	for _, item := range []*model.LocalModel{
		{Namespace: "org", Name: "chat", Format: model.FormatGGUF, PipelineTag: "text-generation"},
		{Namespace: "Qwen", Name: "Qwen3-ASR-0.6B", Format: model.FormatSafeTensors, PipelineTag: "automatic-speech-recognition"},
		{Namespace: "Qwen", Name: "Qwen3-ASR-1.7B", Format: model.FormatSafeTensors, PipelineTag: "automatic-speech-recognition"},
		{Namespace: "hexgrad", Name: "Kokoro-82M", Format: model.FormatSafeTensors, PipelineTag: "text-to-speech"},
	} {
		mustSaveLocalModel(t, s.cfg.ModelDir, item)
	}
	for _, id := range []string{defaultASR, approvedASR} {
		s.asrEngines[id] = &managedASREngine{engine: &fakeASREngine{}, keepAlive: -1}
	}
	host := edgeHost{s}
	handler := host.InferenceHandler()
	const voice = "/v1/realtime"
	const transcription = "/v1/realtime/transcription"
	for _, tc := range []struct {
		path, model, message string
		status               int
	}{
		{voice, "public/shared-chat", "shared local model is unavailable", http.StatusNotFound},
		{voice, "chat", "shared local model is unavailable", http.StatusNotFound},
		{transcription, "public/shared-asr", "shared local model is unavailable", http.StatusNotFound},
		{voice, approvedASR, "endpoint does not match shared model capability", http.StatusBadRequest},
		{transcription, chat, "endpoint does not match shared model capability", http.StatusBadRequest},
		{voice, chat, "requires the node's local ASR and TTS models", http.StatusServiceUnavailable},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path+"?model="+url.QueryEscape(tc.model), nil))
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("%s model=%q: %d %s, want %d %q", tc.path, tc.model, w.Code, w.Body, tc.status, tc.message)
		}
	}

	advertisesVoice := func() bool {
		t.Helper()
		for _, model := range host.localModels() {
			if model.ID == chat {
				return slices.Contains(model.InferenceProtocols, "realtime")
			}
		}
		t.Fatalf("%s is missing from the Edge catalog", chat)
		return false
	}
	if advertisesVoice() {
		t.Fatal("voice advertised without ASR and TTS defaults")
	}
	s.cfg.Realtime.DefaultASRModel = defaultASR
	s.cfg.Realtime.DefaultTTSModel = ttsModel
	if !advertisesVoice() {
		t.Fatal("voice missing from the catalog with both defaults ready")
	}

	server := httptest.NewServer(handler)
	defer server.Close()
	for _, tc := range []struct {
		path, model, sessionType, chat, asr, tts string
	}{
		{transcription, approvedASR, "transcription", "", approvedASR, ""},
		{voice, chat, "realtime", chat, defaultASR, ttsModel},
	} {
		t.Run(tc.sessionType, func(t *testing.T) {
			dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
			address := "ws" + strings.TrimPrefix(server.URL, "http") + tc.path + "?model=" + url.QueryEscape(tc.model)
			conn, resp, err := dialer.Dial(address, nil)
			if err != nil {
				if resp != nil {
					body, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					t.Fatalf("handshake = %d %s: %v", resp.StatusCode, body, err)
				}
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			var event realtime.ServerEvent
			if err := conn.ReadJSON(&event); err != nil {
				t.Fatal(err)
			}
			cfg := event.Session
			if event.Type != realtime.ServerSessionCreated || cfg == nil || cfg.Type != tc.sessionType ||
				cfg.Model != tc.chat || cfg.TranscriptionModel() != tc.asr ||
				cfg.Audio == nil || cfg.Audio.Output == nil || cfg.Audio.Output.Model != tc.tts {
				t.Fatalf("unexpected session binding: event=%+v session=%+v", event, cfg)
			}
		})
	}
}
