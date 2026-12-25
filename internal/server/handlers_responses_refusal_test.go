package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func TestResponsesPreservesRefusal(t *testing.T) {
	const refusal = "I cannot help with that."
	resp := api.OpenAIChatResponse{
		Choices: []api.OpenAIChoice{{
			Message: &api.Message{Role: "assistant", Refusal: refusal},
		}},
	}

	body, err := json.Marshal(buildResponsesToolResponse("resp_1", "test/model", 1, resp, 1, "completed"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `"content":[{"refusal":"I cannot help with that.","type":"refusal"}]`; !strings.Contains(string(body), want) {
		t.Fatalf("response = %s, want %s", body, want)
	}

	w := httptest.NewRecorder()
	writeResponsesToolStream(w, "resp_1", "test/model", 1, resp, 1)
	stream := w.Body.String()
	for _, want := range []string{
		"event: response.refusal.delta",
		"event: response.refusal.done",
		`"delta":"I cannot help with that."`,
		`"part":{"refusal":"I cannot help with that.","type":"refusal"}`,
	} {
		if !strings.Contains(stream, want) {
			t.Fatalf("stream is missing %s:\n%s", want, stream)
		}
	}
	if strings.Contains(stream, "output_text.") {
		t.Fatalf("refusal-only stream has output_text events:\n%s", stream)
	}
}

func TestResponsesInputPreservesRefusal(t *testing.T) {
	messages, err := responsesInputToOpenAIMessages([]interface{}{
		map[string]interface{}{
			"type": "message",
			"role": "assistant",
			"content": []interface{}{
				map[string]interface{}{"type": "refusal", "refusal": "I cannot help with that."},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].Refusal != "I cannot help with that." || messages[0].Content != nil {
		t.Fatalf("messages = %#v, want one assistant refusal with null content", messages)
	}
}
