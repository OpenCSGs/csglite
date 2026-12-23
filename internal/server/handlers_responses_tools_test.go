package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestResponsesToolsToOpenAITools_NamespaceSingleTopLevelAndMixed14Plus72(t *testing.T) {
	t.Run("single_grouped_tool_preserves_schema_and_strict", func(t *testing.T) {
		rawTools := []map[string]interface{}{
			{
				"type":        "namespace",
				"name":        "mcp__csgclaw",
				"description": "CSGClaw tools",
				"tools": []interface{}{
					map[string]interface{}{
						"type":        "function",
						"name":        "room_scion_inspect",
						"description": "Read one issue",
						"strict":      true,
						"parameters": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"number": map[string]interface{}{"type": "integer"},
							},
							"required": []interface{}{"number"},
						},
					},
				},
			},
		}

		tools, reg := responsesToolsToOpenAIToolsWithRegistry(rawTools)
		if len(tools) != 1 {
			t.Fatalf("len(tools) = %d, want 1", len(tools))
		}
		fn := tools[0].Function
		if fn.Name != "mcp__csgclaw__room_scion_inspect" {
			t.Fatalf("name = %q, want mcp__csgclaw__room_scion_inspect", fn.Name)
		}
		if fn.Description != "Read one issue" {
			t.Fatalf("description = %q, want Read one issue", fn.Description)
		}
		if fn.Strict == nil || !*fn.Strict {
			t.Fatalf("strict = %v, want true", fn.Strict)
		}
		params, ok := fn.Parameters.(map[string]interface{})
		if !ok || params["type"] != "object" {
			t.Fatalf("parameters = %#v", fn.Parameters)
		}
		ns, name := reg.resolve(fn.Name)
		if ns != "mcp__csgclaw" || name != "room_scion_inspect" {
			t.Fatalf("resolved = (%q, %q), want (mcp__csgclaw, room_scion_inspect)", ns, name)
		}
	})

	t.Run("pure_top_level_tools_unchanged", func(t *testing.T) {
		rawTools := []map[string]interface{}{
			{
				"type":        "function",
				"name":        "shell",
				"description": "Run shell",
				"strict":      false,
				"parameters":  map[string]interface{}{"type": "object"},
			},
			{
				"type":        "function",
				"name":        "read_file",
				"description": "Read a file",
				"parameters":  map[string]interface{}{"type": "object"},
			},
		}

		tools, reg := responsesToolsToOpenAIToolsWithRegistry(rawTools)
		if len(tools) != 2 {
			t.Fatalf("len(tools) = %d, want 2", len(tools))
		}
		if tools[0].Function.Name != "shell" || tools[1].Function.Name != "read_file" {
			t.Fatalf("tools = %#v", tools)
		}
		if tools[0].Function.Strict == nil || *tools[0].Function.Strict {
			t.Fatalf("strict = %v, want false", tools[0].Function.Strict)
		}
		if ns, name := reg.resolve("shell"); ns != "" || name != "shell" {
			t.Fatalf("resolved shell = (%q, %q)", ns, name)
		}
	})

	t.Run("mixed_14_top_level_and_72_namespaced_tools", func(t *testing.T) {
		rawTools := make([]map[string]interface{}, 0, 17)
		for i := 0; i < 14; i++ {
			rawTools = append(rawTools, map[string]interface{}{
				"type":        "function",
				"name":        fmt.Sprintf("top_tool_%d", i),
				"description": fmt.Sprintf("Top %d", i),
				"parameters":  map[string]interface{}{"type": "object"},
			})
		}
		for g := 0; g < 3; g++ {
			grouped := make([]interface{}, 0, 24)
			for j := 0; j < 24; j++ {
				grouped = append(grouped, map[string]interface{}{
					"type":        "function",
					"name":        fmt.Sprintf("mcp_tool_%d", j),
					"description": fmt.Sprintf("Group %d tool %d", g, j),
					"parameters":  map[string]interface{}{"type": "object"},
				})
			}
			rawTools = append(rawTools, map[string]interface{}{
				"type":  "namespace",
				"name":  fmt.Sprintf("mcp__ns_%d", g),
				"tools": grouped,
			})
		}

		tools, reg := responsesToolsToOpenAIToolsWithRegistry(rawTools)
		if len(tools) != 86 {
			t.Fatalf("len(tools) = %d, want 86 (14 top-level + 72 namespaced)", len(tools))
		}
		seen := make(map[string]struct{}, len(tools))
		for _, tool := range tools {
			wire := tool.Function.Name
			if _, dup := seen[wire]; dup {
				t.Fatalf("duplicate wire tool name %q", wire)
			}
			seen[wire] = struct{}{}
			ns, name := reg.resolve(wire)
			if ns == "" && !strings.HasPrefix(name, "top_tool_") {
				t.Fatalf("unexpected top-level tool %q", wire)
			}
			if ns != "" && !strings.HasPrefix(name, "mcp_tool_") {
				t.Fatalf("unexpected namespaced tool %q -> (%q, %q)", wire, ns, name)
			}
		}
	})
}

func TestResponsesToolsToOpenAITools_CollisionsLongNamesAndNestedNamespaces(t *testing.T) {
	rawTools := []map[string]interface{}{
		// Top-level name collides with the default alias of (mcp__csgclaw, inspect).
		{
			"type":       "function",
			"name":       "mcp__csgclaw__inspect",
			"parameters": map[string]interface{}{"type": "object"},
		},
		{
			"type": "namespace",
			"name": "mcp__csgclaw",
			"tools": []map[string]interface{}{
				{"type": "function", "name": "inspect", "parameters": map[string]interface{}{"type": "object"}},
				{"type": "function", "name": "dup_same", "parameters": map[string]interface{}{"type": "object"}},
			},
		},
		{
			"type":        "namespace",
			"name":        "mcp__other",
			"description": "Fallback namespace description",
			"tools": []map[string]interface{}{
				{"type": "function", "name": "dup_same", "parameters": map[string]interface{}{"type": "object"}},
			},
		},
		// Sanitized collisions (dot vs underscore).
		{
			"type": "namespace",
			"name": "a.b",
			"tools": []interface{}{
				map[string]interface{}{"type": "function", "name": "c", "parameters": map[string]interface{}{"type": "object"}},
			},
		},
		{
			"type": "namespace",
			"name": "a_b",
			"tools": []interface{}{
				map[string]interface{}{"type": "function", "name": "c", "parameters": map[string]interface{}{"type": "object"}},
			},
		},
		// Over-64-char namespaced alias.
		{
			"type": "namespace",
			"name": "mcp__very_long_namespace_identifier_that_exceeds_sixty_four_chars",
			"tools": []interface{}{
				map[string]interface{}{"type": "function", "name": "very_long_tool_name_part_one", "parameters": map[string]interface{}{"type": "object"}},
				map[string]interface{}{"type": "function", "name": "very_long_tool_name_part_two", "parameters": map[string]interface{}{"type": "object"}},
			},
		},
		// Nested namespace inside namespace.
		{
			"type": "namespace",
			"name": "outer",
			"tools": []interface{}{
				map[string]interface{}{
					"type": "namespace",
					"name": "inner",
					"tools": []interface{}{
						map[string]interface{}{"type": "function", "name": "leaf", "parameters": map[string]interface{}{"type": "object"}},
					},
				},
			},
		},
	}

	tools, reg := responsesToolsToOpenAIToolsWithRegistry(rawTools)
	if len(tools) != 9 {
		t.Fatalf("len(tools) = %d, want 9: %#v", len(tools), tools)
	}
	seen := make(map[string]struct{}, len(tools))
	for _, tool := range tools {
		wire := tool.Function.Name
		if _, dup := seen[wire]; dup {
			t.Fatalf("duplicate wire name %q", wire)
		}
		seen[wire] = struct{}{}
		if ns, _ := reg.resolve(wire); ns != "" && !isValidOpenAIToolName(wire) {
			t.Fatalf("invalid wire alias %q (len=%d) for namespace %q", wire, len(wire), ns)
		}
	}

	// Top-level must keep its exact name.
	if ns, name := reg.resolve("mcp__csgclaw__inspect"); ns != "" || name != "mcp__csgclaw__inspect" {
		t.Fatalf("top-level collision winner = (%q, %q), want (\"\", mcp__csgclaw__inspect)", ns, name)
	}
	nsAlias := reg.wireNameForInput("mcp__csgclaw", "inspect")
	if nsAlias == "mcp__csgclaw__inspect" {
		t.Fatalf("namespaced tool collided with top-level tool name")
	}
	if ns, name := reg.resolve(nsAlias); ns != "mcp__csgclaw" || name != "inspect" {
		t.Fatalf("resolved nsAlias = (%q, %q)", ns, name)
	}
	if got := tools[3].Function.Description; got != "Fallback namespace description" {
		t.Fatalf("namespace fallback description = %q", got)
	}
	if ns, name := reg.resolve(reg.wireNameForInput("outer__inner", "leaf")); ns != "outer__inner" || name != "leaf" {
		t.Fatalf("nested namespace resolved = (%q, %q)", ns, name)
	}
}

func TestHandleOpenAIResponses_NamespaceToolsRoundTripNonStreamStreamAndSecondTurn(t *testing.T) {
	namespaceToolsJSON := `[{"type":"namespace","name":"mcp__alpha","tools":[{"type":"function","name":"inspect","description":"Alpha inspect","strict":true,"parameters":{"type":"object","properties":{"number":{"type":"integer"}},"required":["number"]}}]},{"type":"namespace","name":"mcp__beta","tools":[{"type":"function","name":"inspect","description":"Beta inspect","parameters":{"type":"object","properties":{"number":{"type":"integer"}},"required":["number"]}}]}]`

	t.Run("non_stream_restores_namespace_and_forwards_tool_choice", func(t *testing.T) {
		engine := &fakeChatCompletionEngine{
			resp: api.OpenAIChatResponse{
				ID:      "chatcmpl-ns",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index: 0,
					Message: &api.Message{
						Role: "assistant",
						ToolCalls: []api.ToolCall{
							{ID: "call_1", Type: "function", Function: api.ToolFunction{Name: "mcp__alpha__inspect", Arguments: `{"number":4}`}},
							{ID: "call_2", Type: "function", Function: api.ToolFunction{Name: "mcp__beta__inspect", Arguments: `{"number":3}`}},
						},
					},
				}},
				Usage: api.OpenAIUsage{PromptTokens: 10, CompletionTokens: 8, TotalTokens: 18},
			},
		}
		_, ts := newResponsesStreamingTestServer(t, engine)

		reqBody := fmt.Sprintf(`{"model":"test/model","input":"inspect issues","stream":false,"tools":%s,"tool_choice":{"type":"function","namespace":"mcp__alpha","name":"inspect"}}`, namespaceToolsJSON)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		choice, ok := engine.lastReq["tool_choice"].(map[string]interface{})
		if !ok {
			t.Fatalf("upstream tool_choice = %#v", engine.lastReq["tool_choice"])
		}
		fnChoice := choice["function"].(map[string]interface{})
		if fnChoice["name"] != "mcp__alpha__inspect" {
			t.Fatalf("upstream tool_choice.function.name = %#v, want mcp__alpha__inspect", fnChoice["name"])
		}

		var body map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		output := body["output"].([]interface{})
		if len(output) != 2 {
			t.Fatalf("len(output) = %d, want 2", len(output))
		}
		c1 := output[0].(map[string]interface{})
		c2 := output[1].(map[string]interface{})
		if c1["call_id"] != "call_1" || c1["namespace"] != "mcp__alpha" || c1["name"] != "inspect" {
			t.Fatalf("call 1 = %#v", c1)
		}
		if c2["call_id"] != "call_2" || c2["namespace"] != "mcp__beta" || c2["name"] != "inspect" {
			t.Fatalf("call 2 = %#v", c2)
		}
	})

	t.Run("stream_restores_namespace_across_added_done_and_completed", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"mcp__alpha__inspect","arguments":"{\"num"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ber\":3}"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}`,
			`data: [DONE]`,
			"",
		}, "\n\n")
		_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: stream})

		reqBody := fmt.Sprintf(`{"model":"test/model","input":"inspect 3","stream":true,"tools":%s}`, namespaceToolsJSON)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))

		var sawAdded, sawArgsDone, sawItemDone, sawCompleted bool
		for _, ev := range events {
			switch ev.Event {
			case "response.output_item.added":
				item := ev.JSON["item"].(map[string]interface{})
				if item["call_id"] != "call_a" || item["namespace"] != "mcp__alpha" || item["name"] != "inspect" {
					t.Fatalf("added item = %#v", item)
				}
				sawAdded = true
			case "response.function_call_arguments.done":
				if ev.JSON["namespace"] != "mcp__alpha" || ev.JSON["name"] != "inspect" || ev.JSON["arguments"] != `{"number":3}` {
					t.Fatalf("arguments.done = %#v", ev.JSON)
				}
				sawArgsDone = true
			case "response.output_item.done":
				item := ev.JSON["item"].(map[string]interface{})
				if item["call_id"] != "call_a" || item["namespace"] != "mcp__alpha" || item["name"] != "inspect" {
					t.Fatalf("done item = %#v", item)
				}
				sawItemDone = true
			case "response.completed":
				item := ev.JSON["response"].(map[string]interface{})["output"].([]interface{})[0].(map[string]interface{})
				if item["call_id"] != "call_a" || item["namespace"] != "mcp__alpha" || item["name"] != "inspect" {
					t.Fatalf("completed item = %#v", item)
				}
				sawCompleted = true
			}
		}
		if !sawAdded || !sawArgsDone || !sawItemDone || !sawCompleted {
			t.Fatalf("missing expected events: added=%v argsDone=%v itemDone=%v completed=%v", sawAdded, sawArgsDone, sawItemDone, sawCompleted)
		}
	})

	t.Run("upstream_json_fallback_and_failed_stream_restore_namespace", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				ID:      "chatcmpl-ns-json",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index: 0,
					Message: &api.Message{
						Role: "assistant",
						ToolCalls: []api.ToolCall{
							{ID: "call_j", Type: "function", Function: api.ToolFunction{Name: "mcp__beta__inspect", Arguments: `{"number":9}`}},
						},
					},
				}},
			})
		}))
		defer upstream.Close()

		_, ts := newResponsesStreamingTestServer(t, inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", ""))
		reqBody := fmt.Sprintf(`{"model":"test/model","input":"inspect 9","stream":true,"tools":%s}`, namespaceToolsJSON)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.completed" {
			t.Fatalf("terminals = %#v", terminals)
		}
		item := terminals[0].JSON["response"].(map[string]interface{})["output"].([]interface{})[0].(map[string]interface{})
		if item["call_id"] != "call_j" || item["namespace"] != "mcp__beta" || item["name"] != "inspect" {
			t.Fatalf("json fallback item = %#v", item)
		}

		brokenStream := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_fail","type":"function","function":{"name":"mcp__alpha__inspect","arguments":"{\"num"}}]}}]}
` + "\n"
		_, tsFail := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: brokenStream})
		respFail, err := http.Post(tsFail.URL+"/v1/responses", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer respFail.Body.Close()
		rawFail, _ := io.ReadAll(respFail.Body)
		failEvents := readAllSSEEvents(t, string(rawFail))
		failTerms := terminalResponseEvents(failEvents)
		if len(failTerms) != 1 || failTerms[0].Event != "response.failed" {
			t.Fatalf("fail terminals = %#v", failTerms)
		}
		failItem := failTerms[0].JSON["response"].(map[string]interface{})["output"].([]interface{})[0].(map[string]interface{})
		if failItem["call_id"] != "call_fail" || failItem["namespace"] != "mcp__alpha" || failItem["name"] != "inspect" {
			t.Fatalf("failed snapshot item = %#v", failItem)
		}
	})

	t.Run("second_turn_replay_maps_namespace_call_and_output_and_echoes_receipt", func(t *testing.T) {
		const receipt = "receipt-7f3a9c"
		engine := &fakeChatCompletionEngine{
			resp: api.OpenAIChatResponse{
				ID:      "chatcmpl-round2",
				Object:  "chat.completion",
				Created: 124,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index:   0,
					Message: &api.Message{Role: "assistant", Content: "Tool returned " + receipt},
				}},
			},
		}
		_, ts := newResponsesStreamingTestServer(t, engine)

		reqBody := fmt.Sprintf(`{
			"model": "test/model",
			"stream": false,
			"tools": %s,
			"input": [
				{"role": "user", "content": "check issue 3"},
				{"type": "function_call", "call_id": "call_r1", "namespace": "mcp__alpha", "name": "inspect", "arguments": "{\"number\":3}"},
				{"type": "function_call_output", "call_id": "call_r1", "name": "inspect", "namespace": "mcp__alpha", "output": "{\"receipt\":\"%s\"}"}
			]
		}`, namespaceToolsJSON, receipt)

		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		msgs := engine.lastReq["messages"].([]map[string]interface{})
		if len(msgs) != 3 {
			t.Fatalf("upstream messages len = %d, want 3: %#v", len(msgs), msgs)
		}
		assistantMsg := msgs[1]
		toolCalls := assistantMsg["tool_calls"].([]map[string]interface{})
		tc := toolCalls[0]
		if tc["id"] != "call_r1" {
			t.Fatalf("replayed tool_call id = %#v, want call_r1", tc["id"])
		}
		tcFn := tc["function"].(map[string]interface{})
		if tcFn["name"] != "mcp__alpha__inspect" {
			t.Fatalf("replayed tool_call name = %#v, want mcp__alpha__inspect", tcFn["name"])
		}
		toolMsg := msgs[2]
		if toolMsg["tool_call_id"] != "call_r1" || toolMsg["name"] != "mcp__alpha__inspect" {
			t.Fatalf("replayed tool message = %#v, want tool_call_id=call_r1 name=mcp__alpha__inspect", toolMsg)
		}

		var body map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if got := body["output_text"]; got != "Tool returned "+receipt {
			t.Fatalf("output_text = %#v, want receipt echoed", got)
		}
	})
}
