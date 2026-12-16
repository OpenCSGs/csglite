package inference

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestRemoteEngineForwardsStop(t *testing.T) {
	var got api.ChatRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(api.ChatResponse{Message: &api.Message{Role: "assistant", Content: "ok"}, Done: true})
	}))
	defer srv.Close()

	e := &remoteEngine{baseURL: srv.URL, modelName: "test/model", client: srv.Client()}
	opts := DefaultOptions()
	opts.Stop = []string{"END"}
	if _, err := e.Chat(context.Background(), []Message{{Role: "user", Content: "hi"}}, opts, nil); err != nil {
		t.Fatal(err)
	}
	if got.Options == nil || !slices.Equal([]string(got.Options.Stop), opts.Stop) {
		t.Errorf("options = %+v, want stop %q", got.Options, opts.Stop)
	}
}
