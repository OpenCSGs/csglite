package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestHandleAnthropicMessagesForwardsTopK(t *testing.T) {
	tools := `"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`

	for name, tc := range map[string]struct {
		extra string
		want  interface{}
	}{
		"positive":   {extra: `,"top_k":20`, want: 20},
		"with tools": {extra: `,"top_k":20,` + tools, want: 20},
		"stream":     {extra: `,"top_k":20,"stream":true`, want: 20},
		"absent":     {},
		"null":       {extra: `,"top_k":null`},
		"zero":       {extra: `,"top_k":0`},
		"negative":   {extra: `,"top_k":-5`},
		"string":     {extra: `,"top_k":"20"`},
		"float":      {extra: `,"top_k":1.5`},
		"bool":       {extra: `,"top_k":true`},
		"object":     {extra: `,"top_k":{}`},
	} {
		t.Run(name, func(t *testing.T) {
			engine := &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "ok"}}},
				},
			}
			s := newAnthropicProxyTestServer(t, engine)
			body := `{"model":"test/model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
			rec := httptest.NewRecorder()

			s.handleAnthropicMessages(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			if got := engine.lastReq["top_k"]; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("top_k = %#v, want %#v", got, tc.want)
			}
		})
	}
}
