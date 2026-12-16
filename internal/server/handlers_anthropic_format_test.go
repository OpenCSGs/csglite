package server

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestHandleAnthropicMessagesForwardsOutputFormat(t *testing.T) {
	schema := map[string]interface{}{"type": "object"}
	want := map[string]interface{}{
		"type": "json_schema",
		"json_schema": map[string]interface{}{
			"name":   "response",
			"schema": schema,
		},
	}
	format := `"output_config":{"format":{"type":"json_schema","schema":{"type":"object"}}}`
	tools := `"tools":[{"name":"lookup","input_schema":{"type":"object"}}]`

	for name, tc := range map[string]struct {
		extra string
		want  interface{}
	}{
		"json_schema":      {extra: "," + format, want: want},
		"with tools":       {extra: "," + format + "," + tools, want: want},
		"stream":           {extra: "," + format + `,"stream":true`, want: want},
		"effort only":      {extra: `,"output_config":{"effort":"low"}`},
		"no output_config": {},
		"missing schema":   {extra: `,"output_config":{"format":{"type":"json_schema"}}`},
		"null schema":      {extra: `,"output_config":{"format":{"type":"json_schema","schema":null}}`},
		"string schema":    {extra: `,"output_config":{"format":{"type":"json_schema","schema":"object"}}`},
		"number schema":    {extra: `,"output_config":{"format":{"type":"json_schema","schema":1}}`},
	} {
		t.Run(name, func(t *testing.T) {
			engine := &fakeChatCompletionEngine{
				resp: api.OpenAIChatResponse{
					Choices: []api.OpenAIChoice{{Message: &api.Message{Role: "assistant", Content: "{}"}}},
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
			if got := engine.lastReq["response_format"]; !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("response_format = %#v, want %#v", got, tc.want)
			}
		})
	}
}
