package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/pkg/api"
)

type parsedSSEEvent struct {
	Event string
	Data  string
	JSON  map[string]interface{}
}

func readSSEEvent(r *bufio.Reader) (parsedSSEEvent, error) {
	var ev parsedSSEEvent
	var dataLines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			if err == io.EOF && (ev.Event != "" || len(dataLines) > 0) {
				break
			}
			return parsedSSEEvent{}, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if ev.Event != "" || len(dataLines) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			ev.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	ev.Data = strings.Join(dataLines, "\n")
	if ev.Data != "" && ev.Data != "[DONE]" {
		if err := json.Unmarshal([]byte(ev.Data), &ev.JSON); err != nil {
			return ev, fmt.Errorf("decoding SSE event %q data %q: %w", ev.Event, ev.Data, err)
		}
	}
	return ev, nil
}

func readAllSSEEvents(t *testing.T, body string) []parsedSSEEvent {
	t.Helper()
	reader := bufio.NewReader(strings.NewReader(body))
	var events []parsedSSEEvent
	for {
		ev, err := readSSEEvent(reader)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read SSE event: %v\nbody:\n%s", err, body)
		}
		events = append(events, ev)
	}
	return events
}

func terminalResponseEvents(events []parsedSSEEvent) []parsedSSEEvent {
	var out []parsedSSEEvent
	for _, ev := range events {
		switch ev.Event {
		case "response.completed", "response.incomplete", "response.failed":
			out = append(out, ev)
		}
	}
	return out
}

func assertMonotonicSequences(t *testing.T, events []parsedSSEEvent) {
	t.Helper()
	last := 0
	for _, ev := range events {
		if ev.Event == "done" || ev.JSON == nil {
			continue
		}
		raw, ok := ev.JSON["sequence_number"].(float64)
		if !ok {
			t.Fatalf("event %q missing sequence_number: %#v", ev.Event, ev.JSON)
		}
		seq := int(raw)
		if seq <= last {
			t.Fatalf("event %q sequence_number=%d not > %d", ev.Event, seq, last)
		}
		last = seq
	}
}

func newResponsesStreamingTestServer(t *testing.T, engine inference.Engine) (*Server, *httptest.Server) {
	t.Helper()
	useIsolatedStorageHome(t)
	s := newTestServerWithConfig(t, &config.Config{ModelDir: t.TempDir()})
	s.engines["test/model"] = &managedEngine{engine: engine, numCtx: 16384, numParallel: 1, nGPULayers: -1}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", s.handleOpenAIResponses)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return s, ts
}

type fakeNonNativeToolStreamer struct {
	*fakeChatCompletionEngine
}

func (e *fakeNonNativeToolStreamer) SupportsNativeToolStreaming() bool {
	return false
}

func TestHandleOpenAIResponses_StreamsTextIncrementallyBeforeUpstreamFinishes(t *testing.T) {
	var (
		mu          sync.Mutex
		capturedReq map[string]interface{}
	)
	releaseUpstream := make(chan struct{})
	firstDeltaSent := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		capturedReq = body
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		// Heartbeat alone must not count as first real content.
		fmt.Fprint(w, ": keepalive\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"<thi"}}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"nk>secret</think>first-chunk "}}]}`+"\n\n")
		flusher.Flush()
		close(firstDeltaSent)

		<-releaseUpstream
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"second-chunk"}}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":34,"total_tokens":46}}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	s, ts := newResponsesStreamingTestServer(t, inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", ""))

	resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"write code","stream":true}`))
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d body=%s", resp.StatusCode, raw)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	var events []parsedSSEEvent
	sawFirstDelta := false
	deadline := time.After(5 * time.Second)
	eventCh := make(chan parsedSSEEvent, 16)
	errCh := make(chan error, 1)
	go func() {
		for {
			ev, err := readSSEEvent(reader)
			if err != nil {
				errCh <- err
				return
			}
			eventCh <- ev
		}
	}()

	for !sawFirstDelta {
		select {
		case ev := <-eventCh:
			events = append(events, ev)
			if ev.Event == "response.output_text.delta" {
				if delta, _ := ev.JSON["delta"].(string); delta == "first-chunk " {
					sawFirstDelta = true
				}
			}
		case err := <-errCh:
			t.Fatalf("stream ended before first real delta: %v (events=%#v)", err, events)
		case <-deadline:
			close(releaseUpstream)
			t.Fatalf("timed out waiting for first real content delta while upstream blocked (events=%#v)", events)
		}
	}

	// Ensure upstream is still blocked right when the first delta arrived.
	select {
	case <-firstDeltaSent:
	default:
		close(releaseUpstream)
		t.Fatal("first delta arrived before upstream sent it")
	}
	close(releaseUpstream)

	for done := false; !done; {
		select {
		case ev := <-eventCh:
			events = append(events, ev)
		case err := <-errCh:
			if err != io.EOF {
				t.Fatalf("unexpected stream error: %v", err)
			}
			done = true
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for stream completion")
		}
	}

	mu.Lock()
	gotStream, _ := capturedReq["stream"].(bool)
	streamOpts, _ := capturedReq["stream_options"].(map[string]interface{})
	mu.Unlock()
	if !gotStream {
		t.Fatalf("upstream stream = %v, want true", capturedReq["stream"])
	}
	if streamOpts["include_usage"] != true {
		t.Fatalf("upstream stream_options = %#v, want include_usage=true", streamOpts)
	}

	assertMonotonicSequences(t, events)
	terminals := terminalResponseEvents(events)
	if len(terminals) != 1 || terminals[0].Event != "response.completed" {
		t.Fatalf("terminal events = %#v, want single response.completed", terminals)
	}
	completedResp := terminals[0].JSON["response"].(map[string]interface{})
	if got := completedResp["output_text"]; got != "first-chunk second-chunk" {
		t.Fatalf("output_text = %#v, want %q", got, "first-chunk second-chunk")
	}
	usage := completedResp["usage"].(map[string]interface{})
	if usage["input_tokens"] != float64(12) || usage["output_tokens"] != float64(34) || usage["total_tokens"] != float64(46) {
		t.Fatalf("usage = %#v, want 12/34/46", usage)
	}

	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 || state.Records[0].InputTokens != 12 || state.Records[0].OutputTokens != 34 || state.Records[0].EstimatedRequests != 0 {
		t.Fatalf("apiUsage records = %#v, want exact 12/34", state.Records)
	}
}

func TestHandleOpenAIResponses_StreamsParallelToolArgumentsIncrementally(t *testing.T) {
	releaseUpstream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		fmt.Fprint(w, `data: {"id":"t1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"plan "}}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"t1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"a.go\","}},{"index":1,"id":"call_b","type":"function","function":{"name":"run_cmd","arguments":"{\"cmd\":"}}]}}]}`+"\n\n")
		flusher.Flush()

		<-releaseUpstream
		fmt.Fprint(w, `data: {"id":"t1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"content\":\"hi\"}"}},{"index":1,"function":{"arguments":"\"go test\"}"}}]}}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"t1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, `data: {"id":"t1","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":50,"total_tokens":70}}`+"\n\n")
		flusher.Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	_, ts := newResponsesStreamingTestServer(t, inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", ""))

	body := `{"model":"test/model","input":"do both","stream":true,"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}},{"type":"function","name":"run_cmd","parameters":{"type":"object"}}]}`
	resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST /v1/responses: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	eventCh := make(chan parsedSSEEvent, 32)
	errCh := make(chan error, 1)
	go func() {
		for {
			ev, err := readSSEEvent(reader)
			if err != nil {
				errCh <- err
				return
			}
			eventCh <- ev
		}
	}()

	var events []parsedSSEEvent
	sawCallAFirstDelta := false
	sawCallBFirstDelta := false
	sawReasoningDelta := false
	deadline := time.After(5 * time.Second)
	for !(sawCallAFirstDelta && sawCallBFirstDelta && sawReasoningDelta) {
		select {
		case ev := <-eventCh:
			events = append(events, ev)
			if ev.Event == "response.reasoning_text.delta" && ev.JSON["delta"] == "plan " {
				sawReasoningDelta = true
			}
			if ev.Event == "response.function_call_arguments.delta" {
				if ev.JSON["item_id"] == "call_a" && ev.JSON["delta"] == `{"path":"a.go",` {
					sawCallAFirstDelta = true
				}
				if ev.JSON["item_id"] == "call_b" && ev.JSON["delta"] == `{"cmd":` {
					sawCallBFirstDelta = true
				}
			}
		case err := <-errCh:
			t.Fatalf("stream ended before initial tool deltas: %v (events=%#v)", err, events)
		case <-deadline:
			close(releaseUpstream)
			t.Fatalf("timed out waiting for initial tool argument deltas while upstream blocked")
		}
	}
	close(releaseUpstream)

	for done := false; !done; {
		select {
		case ev := <-eventCh:
			events = append(events, ev)
		case err := <-errCh:
			if err != io.EOF {
				t.Fatalf("unexpected stream error: %v", err)
			}
			done = true
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for tool stream completion")
		}
	}

	assertMonotonicSequences(t, events)
	terminals := terminalResponseEvents(events)
	if len(terminals) != 1 || terminals[0].Event != "response.completed" {
		t.Fatalf("terminal events = %#v, want single response.completed", terminals)
	}
	completedResp := terminals[0].JSON["response"].(map[string]interface{})
	if completedResp["parallel_tool_calls"] != true {
		t.Fatalf("parallel_tool_calls = %#v, want true", completedResp["parallel_tool_calls"])
	}
	output := completedResp["output"].([]interface{})
	if len(output) != 3 {
		t.Fatalf("len(output) = %d, want 3 (reasoning + 2 calls): %#v", len(output), output)
	}
	callA := output[1].(map[string]interface{})
	callB := output[2].(map[string]interface{})
	if callA["call_id"] != "call_a" || callA["name"] != "write_file" || callA["arguments"] != `{"path":"a.go","content":"hi"}` {
		t.Fatalf("callA = %#v", callA)
	}
	if callB["call_id"] != "call_b" || callB["name"] != "run_cmd" || callB["arguments"] != `{"cmd":"go test"}` {
		t.Fatalf("callB = %#v", callB)
	}
	usage := completedResp["usage"].(map[string]interface{})
	if usage["input_tokens"] != float64(20) || usage["output_tokens"] != float64(50) || usage["total_tokens"] != float64(70) {
		t.Fatalf("usage = %#v, want 20/50/70", usage)
	}
}

func TestHandleOpenAIResponses_LongOutputTextAndToolStreams(t *testing.T) {
	const chunks = 2000
	var wantText strings.Builder
	var textStream strings.Builder
	for i := 0; i < chunks; i++ {
		piece := fmt.Sprintf("line_%d\n", i)
		wantText.WriteString(piece)
		raw, _ := json.Marshal(piece)
		fmt.Fprintf(&textStream, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":%s}}]}\n\n", raw)
	}
	textStream.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	textStream.WriteString("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10000,\"total_tokens\":10100}}\n\n")
	textStream.WriteString("data: [DONE]\n\n")

	t.Run("text", func(t *testing.T) {
		engine := &fakeChatCompletionEngine{streamBody: textStream.String()}
		_, ts := newResponsesStreamingTestServer(t, engine)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"long","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		deltaCount := 0
		var got strings.Builder
		for _, ev := range events {
			if ev.Event == "response.output_text.delta" {
				deltaCount++
				got.WriteString(ev.JSON["delta"].(string))
			}
		}
		if deltaCount != chunks {
			t.Fatalf("delta count = %d, want %d", deltaCount, chunks)
		}
		if got.String() != wantText.String() {
			t.Fatalf("concatenated text length = %d, want %d", got.Len(), wantText.Len())
		}
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.completed" {
			t.Fatalf("terminal events = %#v", terminals)
		}
	})

	t.Run("tool_arguments", func(t *testing.T) {
		var toolStream strings.Builder
		var wantArgs strings.Builder
		toolStream.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_long\",\"type\":\"function\",\"function\":{\"name\":\"write_file\",\"arguments\":\"{\\\"code\\\":\\\"\"}}]}}]}\n\n")
		wantArgs.WriteString(`{"code":"`)
		for i := 0; i < chunks; i++ {
			piece := fmt.Sprintf("x%d", i)
			wantArgs.WriteString(piece)
			raw, _ := json.Marshal(piece)
			fmt.Fprintf(&toolStream, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":%s}}]}}]}\n\n", raw)
		}
		toolStream.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"}\"}}]}}]}\n\n")
		wantArgs.WriteString(`"}`)
		toolStream.WriteString("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		toolStream.WriteString("data: [DONE]\n\n")

		engine := &fakeChatCompletionEngine{streamBody: toolStream.String()}
		_, ts := newResponsesStreamingTestServer(t, engine)
		body := `{"model":"test/model","input":"long tool","stream":true,"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}}]}`
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		deltaCount := 0
		var got strings.Builder
		for _, ev := range events {
			if ev.Event == "response.function_call_arguments.delta" {
				deltaCount++
				got.WriteString(ev.JSON["delta"].(string))
			}
		}
		if deltaCount != chunks+2 {
			t.Fatalf("arg delta count = %d, want %d", deltaCount, chunks+2)
		}
		if got.String() != wantArgs.String() {
			t.Fatalf("concatenated args length = %d, want %d", got.Len(), wantArgs.Len())
		}
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.completed" {
			t.Fatalf("terminal events = %#v", terminals)
		}
	})
}

func TestHandleOpenAIResponses_StreamLengthTruncation(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"content":"partial code"}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":10000,"total_tokens":10010}}`,
			`data: [DONE]`,
			"",
		}, "\n\n")
		_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: stream})
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"big","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.incomplete" {
			t.Fatalf("terminal events = %#v, want single response.incomplete", terminals)
		}
		incompleteResp := terminals[0].JSON["response"].(map[string]interface{})
		if incompleteResp["status"] != "incomplete" {
			t.Fatalf("status = %#v", incompleteResp["status"])
		}
		details := incompleteResp["incomplete_details"].(map[string]interface{})
		if details["reason"] != "max_output_tokens" {
			t.Fatalf("incomplete_details = %#v", details)
		}
		output := incompleteResp["output"].([]interface{})
		item := output[0].(map[string]interface{})
		if item["status"] != "incomplete" {
			t.Fatalf("item status = %#v, want incomplete", item["status"])
		}
		usage := incompleteResp["usage"].(map[string]interface{})
		if usage["output_tokens"] != float64(10000) {
			t.Fatalf("usage = %#v, want output_tokens=10000", usage)
		}
	})

	t.Run("tool_call_truncated_json_preserved", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_cut","type":"function","function":{"name":"write_file","arguments":"{\"code\":\"abc"}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":15,"completion_tokens":4096,"total_tokens":4111}}`,
			`data: [DONE]`,
			"",
		}, "\n\n")
		_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: stream})
		body := `{"model":"test/model","input":"big","stream":true,"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}}]}`
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.incomplete" {
			t.Fatalf("terminal events = %#v, want single response.incomplete", terminals)
		}
		incompleteResp := terminals[0].JSON["response"].(map[string]interface{})
		output := incompleteResp["output"].([]interface{})
		item := output[0].(map[string]interface{})
		if item["call_id"] != "call_cut" || item["status"] != "incomplete" || item["arguments"] != `{"code":"abc` {
			t.Fatalf("truncated tool item = %#v", item)
		}
		for _, ev := range events {
			if ev.Event == "response.function_call_arguments.done" && ev.JSON["arguments"] != `{"code":"abc` {
				t.Fatalf("function_call_arguments.done = %#v, want raw truncated JSON", ev.JSON)
			}
		}
	})
}

func TestHandleOpenAIResponses_StreamUpstreamInterruptionAndErrors(t *testing.T) {
	t.Run("eof_without_done_or_finish_reason", func(t *testing.T) {
		stream := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_partial","type":"function","function":{"name":"write_file","arguments":"{\"a\":"}}]}}]}` + "\n\n"
		s, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: stream})
		body := `{"model":"test/model","input":"drop","stream":true,"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}}]}`
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.failed" {
			t.Fatalf("terminal events = %#v, want single response.failed", terminals)
		}
		failedResp := terminals[0].JSON["response"].(map[string]interface{})
		output := failedResp["output"].([]interface{})
		if len(output) != 1 || output[0].(map[string]interface{})["call_id"] != "call_partial" {
			t.Fatalf("failed output = %#v, want call_partial preserved", output)
		}
		state, err := s.apiUsage.List(config.APIUsageListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Records) != 1 || state.Records[0].EstimatedRequests != 1 {
			t.Fatalf("apiUsage records = %#v, want estimated record on failed stream", state.Records)
		}
	})

	t.Run("truncated_chunk_or_upstream_error", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stream string
		}{
			{
				name:   "broken_json",
				stream: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {broken\n\n",
			},
			{
				name:   "upstream_error_event",
				stream: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\ndata: {\"error\":{\"message\":\"boom\"}}\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: tc.stream})
				resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"err","stream":true}`))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				raw, _ := io.ReadAll(resp.Body)
				events := readAllSSEEvents(t, string(raw))
				terminals := terminalResponseEvents(events)
				if len(terminals) != 1 || terminals[0].Event != "response.failed" {
					t.Fatalf("terminal events = %#v, want single response.failed", terminals)
				}
			})
		}
	})
}

func TestHandleOpenAIResponses_StreamClientCancellation(t *testing.T) {
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"hello "}}]}`+"\n\n")
		flusher.Flush()
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	_, ts := newResponsesStreamingTestServer(t, inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", ""))
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/v1/responses", strings.NewReader(`{"model":"test/model","input":"cancel me","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	sawDelta := false
	for !sawDelta {
		ev, err := readSSEEvent(reader)
		if err != nil {
			t.Fatalf("read before cancel: %v", err)
		}
		if ev.Event == "response.output_text.delta" && ev.JSON["delta"] == "hello " {
			sawDelta = true
		}
	}
	cancel()

	select {
	case <-upstreamCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream did not observe context cancellation")
	}

	// Directly verify streamOpenAIChatAsResponses emits no terminal event when canceled.
	canceledCtx, cancelDirect := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`data: {"choices":[{"index":0,"delta":{"content":"part"}}]}` + "\n\n"))
		cancelDirect()
		_ = pw.Close()
	}()
	rec := httptest.NewRecorder()
	streamOpenAIChatAsResponses(rec, canceledCtx, "resp_cancel", "test/model", 1, 5, pr, nil)
	events := readAllSSEEvents(t, rec.Body.String())
	if terminals := terminalResponseEvents(events); len(terminals) != 0 {
		t.Fatalf("canceled stream emitted terminal events: %#v", terminals)
	}
}

func TestHandleOpenAIResponses_StreamEdgeCasesAndFallbacks(t *testing.T) {
	t.Run("finish_reason_without_done_marker", func(t *testing.T) {
		stream := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"content":"done without sentinel"}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			"",
		}, "\n\n")
		_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: stream})
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"hi","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		events := readAllSSEEvents(t, string(raw))
		terminals := terminalResponseEvents(events)
		if len(terminals) != 1 || terminals[0].Event != "response.completed" {
			t.Fatalf("terminal events = %#v, want response.completed", terminals)
		}
	})

	t.Run("empty_tool_args_and_empty_stream", func(t *testing.T) {
		toolStream := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_empty","type":"function","function":{"name":"ping","arguments":""}}]}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
			"",
		}, "\n\n")
		_, ts := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: toolStream})
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"ping","stream":true,"tools":[{"type":"function","name":"ping","parameters":{"type":"object"}}]}`))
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
		if item["call_id"] != "call_empty" || item["arguments"] != "{}" {
			t.Fatalf("item = %#v, want call_empty with {}", item)
		}

		emptyStream := "data: [DONE]\n\n"
		_, ts2 := newResponsesStreamingTestServer(t, &fakeChatCompletionEngine{streamBody: emptyStream})
		resp2, err := http.Post(ts2.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"empty","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp2.Body.Close()
		raw2, _ := io.ReadAll(resp2.Body)
		events2 := readAllSSEEvents(t, string(raw2))
		terminals2 := terminalResponseEvents(events2)
		if len(terminals2) != 1 || terminals2[0].Event != "response.completed" {
			t.Fatalf("empty terminals = %#v", terminals2)
		}
	})

	t.Run("stream_false_remains_json", func(t *testing.T) {
		engine := &fakeChatCompletionEngine{
			resp: api.OpenAIChatResponse{
				ID:      "chatcmpl-1",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index:   0,
					Message: &api.Message{Role: "assistant", Content: "non-stream reply"},
				}},
				Usage: api.OpenAIUsage{PromptTokens: 4, CompletionTokens: 3, TotalTokens: 7},
			},
		}
		_, ts := newResponsesStreamingTestServer(t, engine)
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"hi","stream":false}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if engine.lastReq["stream"] != false {
			t.Fatalf("upstream stream = %#v, want false", engine.lastReq["stream"])
		}
		var body map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body["object"] != "response" || body["output_text"] != "non-stream reply" {
			t.Fatalf("body = %#v", body)
		}
	})

	t.Run("non_native_tool_streamer_buffers_tools_but_streams_plain_text", func(t *testing.T) {
		base := &fakeChatCompletionEngine{
			streamBody: "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"streamed\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n",
			resp: api.OpenAIChatResponse{
				ID:      "chatcmpl-2",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index:   0,
					Message: &api.Message{Role: "assistant", Content: "buffered"},
				}},
			},
		}
		_, ts := newResponsesStreamingTestServer(t, &fakeNonNativeToolStreamer{fakeChatCompletionEngine: base})

		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"hi","stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if base.lastReq["stream"] != true {
			t.Fatalf("plain text stream = %#v, want true", base.lastReq["stream"])
		}

		resp2, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"hi","stream":true,"tools":[{"type":"function","name":"ping","parameters":{"type":"object"}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp2.Body)
		_ = resp2.Body.Close()
		if base.lastReq["stream"] != false {
			t.Fatalf("tool stream for non-native engine = %#v, want false", base.lastReq["stream"])
		}
	})

	t.Run("upstream_json_fallback_when_ignoring_stream", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(api.OpenAIChatResponse{
				ID:      "chatcmpl-json",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test/model",
				Choices: []api.OpenAIChoice{{
					Index:   0,
					Message: &api.Message{Role: "assistant", Content: "json fallback"},
				}},
				Usage: api.OpenAIUsage{PromptTokens: 6, CompletionTokens: 2, TotalTokens: 8},
			})
		}))
		defer upstream.Close()

		_, ts := newResponsesStreamingTestServer(t, inference.NewOpenAICompatibleEngine(upstream.URL, "test/model", ""))
		resp, err := http.Post(ts.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test/model","input":"hi","stream":true}`))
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
		if got := terminals[0].JSON["response"].(map[string]interface{})["output_text"]; got != "json fallback" {
			t.Fatalf("output_text = %#v, want json fallback", got)
		}
	})
}
