package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestGatewaySharingCLI(t *testing.T) {
	const providers = "/api/providers?source=third_party"
	const pool = `{"id":"pool-1","model":"lab","enabled":true,"inference_protocols":["chat/completions"],"members":[{"source":"provider:lan","model":"alias"}]}`
	const saved = `{"providers":[{"id":"lan","name":"office","enabled":true,"base_url":"http://lan:8000/v1","api_key":"test-upstream-key","headers":[{"name":"X-Site","value":"office"}]}]}`
	type step struct{ method, path, body, reply string }
	status := step{"GET", "/api/edge", "", `{"signed_in":true,"enabled":true}`}
	list := step{"GET", servicesPath, "", `{"pools":[` + pool + `]}`}
	selectModel := step{"POST", "/api/tags/manage?provider=lan", `{"model":"org/chat"}`, `{"model":"alias"}`}
	createPool := step{"POST", servicesPath, `{"model":"lab","name":"lab","policy":"fixed","members":[{"id":"MEMBER_ID","source":"provider:lan","model":"alias","weight":100}]}`, pool}
	submit := step{"POST", "/api/edge/applications", `{"local_model_id":"edge:gateway:pool-1","model_name":"lab","description":"","prompt_price":0,"completion_price":1,"max_concurrency":4}`, `{"data":{"status":"pending"}}`}
	share := []string{"gateway", "share", "lab", "--prompt-price", "0", "--completion-price", "1"}
	lanEndpoint := append(append([]string{}, share...), "--endpoint", "http://lan:8000/v1", "--endpoint-name", "office")
	fromLAN := append(append([]string{}, lanEndpoint...), "--model", "org/chat")
	fromImageLAN := append(append([]string{}, lanEndpoint...), "--model", "org/image-edit", "--api-key", "test-upstream-key", "--header", "X-Site=office", "--media-price", "10")

	for _, tc := range []struct {
		name      string
		args      []string
		steps     []step
		wantError string
	}{
		{"register endpoint", []string{"gateway", "add-endpoint", "office", "--endpoint", "http://lan:8000/v1"}, []step{
			{"GET", providers, "", saved},
		}, ""},
		{"existing gateway service", share, []step{status, list, submit}, ""},
		{"resume configured endpoint and service", fromLAN, []step{status, list, {"GET", providers, "", saved}, {"GET", "/api/tags?provider=lan", "", `{"models":[{"model":"alias","origin":"org/chat"}]}`}, submit}, ""},
		{"create and share on private instance", append(append([]string{}, fromLAN...), "--api-key", "test-upstream-key", "--header", "X-Site=office", "--server-url", "https://hub.example", "--ai-gateway-url", "https://gateway.example/ai", "--token", "test-user-token", "--name", "public-chat", "--description", "Office chat", "--max-concurrency", "2"), []step{
			{"POST", "/api/settings", `{"server_url":"https://hub.example","ai_gateway_url":"https://gateway.example/ai"}`, "{}"},
			{"POST", "/api/cloud/auth/token", `{"token":"test-user-token"}`, `{"authenticated":true}`},
			{"GET", "/api/edge", "", `{"signed_in":true,"enabled":false}`},
			{"GET", servicesPath, "", `{"pools":[]}`},
			{"GET", providers, "", `{"providers":[]}`},
			{"POST", "/api/providers", `{"name":"office","base_url":"http://lan:8000/v1","api_key":"test-upstream-key","provider":"openai","headers":[{"name":"X-Site","value":"office"}]}`, `{"id":"lan"}`},
			selectModel,
			createPool,
			{"PUT", "/api/edge", `{"enabled":true}`, `{"signed_in":true,"enabled":true}`},
			{"POST", "/api/edge/applications", `{"local_model_id":"edge:gateway:pool-1","model_name":"public-chat","description":"Office chat","prompt_price":0,"completion_price":1,"max_concurrency":2}`, submit.reply},
		}, ""},
		{"share image edit endpoint", fromImageLAN, []step{
			status,
			{"GET", servicesPath, "", `{"pools":[]}`},
			{"GET", providers, "", saved},
			{"POST", selectModel.path, `{"model":"org/image-edit"}`, `{"model":"alias","pipeline_tag":"image-to-image"}`},
			{"POST", servicesPath, createPool.body, strings.Replace(pool, "chat/completions", "images/edits", 1)},
			{"POST", submit.path, strings.Replace(submit.body, `"max_concurrency"`, `"media_price":10,"max_concurrency"`, 1), submit.reply},
		}, ""},
		{"endpoint mismatch", fromLAN, []step{status, list, {"GET", providers, "", strings.Replace(saved, "http://lan:", "http://another:", 1)}}, "different settings"},
		{"embedding service", share, []step{status, {"GET", servicesPath, "", strings.Replace(list.reply, "chat/completions", "embeddings", 1)}, submit}, ""},
		{"unavailable model", share, []step{status, {"GET", servicesPath, "", strings.Replace(list.reply, "chat/completions", "rerank", 1)}}, "supported inference protocol"},
		{"invalid token", append(append([]string{}, share...), "--token", "test-user-token"), []step{{"POST", "/api/cloud/auth/token", `{"token":"test-user-token"}`, `{"authenticated":false}`}}, "authenticate"},
		{"signed out", share, []step{{"GET", "/api/edge", "", `{"signed_in":false}`}}, "--token"},
		{"missing endpoint", append(append([]string{}, share...), "--api-key", "test-upstream-key"), nil, "requires --endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCLIConfigHome(t)
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls >= len(tc.steps) {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				want := tc.steps[calls]
				calls++
				if r.Method != want.method || r.URL.RequestURI() != want.path {
					t.Errorf("got %s %s, want %s %s", r.Method, r.URL, want.method, want.path)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.Method == "POST" && r.URL.Path == servicesPath {
					var req struct{ Members []struct{ ID string } }
					if err := json.Unmarshal(body, &req); err != nil || len(req.Members) != 1 || uuid.Validate(req.Members[0].ID) != nil {
						t.Error("expected a member UUID")
					} else {
						want.body = strings.Replace(want.body, "MEMBER_ID", req.Members[0].ID, 1)
					}
				}
				var gotBody, wantBody any
				if len(body) != 0 || want.body != "" {
					if json.Unmarshal(body, &gotBody) != nil || json.Unmarshal([]byte(want.body), &wantBody) != nil || !reflect.DeepEqual(gotBody, wantBody) {
						t.Errorf("body %s, want %s", body, want.body)
					}
				}
				_, _ = io.WriteString(w, want.reply)
			}))
			defer srv.Close()
			saveListenAddr(t, strings.TrimPrefix(srv.URL, "http://"))
			out, err := runModelCLI(tc.args, "")
			if tc.wantError == "" {
				if err != nil || !json.Valid([]byte(out)) || strings.Contains(out, "test-upstream-key") || strings.Contains(out, "test-user-token") {
					t.Fatalf("output %q, err %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || out != "" {
				t.Fatalf("output %q, err %v, want %q", out, err, tc.wantError)
			}
			if calls != len(tc.steps) {
				t.Errorf("got %d calls, want %d", calls, len(tc.steps))
			}
		})
	}
}
