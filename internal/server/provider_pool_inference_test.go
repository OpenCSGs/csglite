package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
)

type poolRuntimeTestEngine struct {
	chat  func(inference.TokenCallback) (string, error)
	proxy func() (*http.Response, error)
}

func (e *poolRuntimeTestEngine) ModelName() string { return "test" }
func (e *poolRuntimeTestEngine) Close() error      { return nil }
func (e *poolRuntimeTestEngine) Generate(_ context.Context, _ string, _ inference.Options, callback inference.TokenCallback) (string, error) {
	return e.Chat(context.Background(), nil, inference.Options{}, callback)
}
func (e *poolRuntimeTestEngine) Chat(_ context.Context, _ []inference.Message, _ inference.Options, callback inference.TokenCallback) (string, error) {
	if e.chat != nil {
		return e.chat(callback)
	}
	return "ok", nil
}
func (e *poolRuntimeTestEngine) ChatCompletion(context.Context, map[string]interface{}) (*http.Response, error) {
	return e.proxy()
}

func newPoolRuntimeTestEngine(now *time.Time, members ...providerPoolEngineMember) *providerPoolEngine {
	return &providerPoolEngine{
		poolID:   "pool",
		modelID:  "pool-model",
		members:  members,
		mu:       &sync.Mutex{},
		current:  make(map[string]int),
		runtime:  make(map[string]*providerPoolMemberRuntime),
		affinity: make(map[string]providerPoolAffinityEntry),
		now:      func() time.Time { return *now },
	}
}

func poolRuntimeResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestProviderPoolRPMSlidingWindowSkipsExhaustedMember(t *testing.T) {
	now := time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
	firstCalls, fallbackCalls := 0, 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0, RequestsPM: 1},
			new: func() (inference.Engine, error) {
				firstCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{"usage":{"total_tokens":1}}`), nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)
	request := map[string]interface{}{"prompt": "x"}
	for i := 0; i < 2; i++ {
		response, err := engine.ChatCompletion(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	if firstCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls before expiry = first:%d fallback:%d", firstCalls, fallbackCalls)
	}
	now = now.Add(time.Minute + time.Nanosecond)
	response, err := engine.ChatCompletion(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if firstCalls != 2 {
		t.Fatalf("first calls after sliding-window expiry = %d, want 2", firstCalls)
	}
}

func TestProviderPoolWeightedRoundRobin(t *testing.T) {
	now := time.Now()
	calls := map[string]int{}
	member := func(id string, weight int) providerPoolEngineMember {
		return providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: id, Priority: 0, Weight: weight},
			new: func() (inference.Engine, error) {
				calls[id]++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		}
	}
	engine := newPoolRuntimeTestEngine(&now, member("heavy", 3), member("light", 1))
	for range 8 {
		response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	if calls["heavy"] != 6 || calls["light"] != 2 {
		t.Fatalf("weighted calls = %#v, want heavy:6 light:2", calls)
	}
}

func TestProviderPoolRequestAffinityKeyUsesExplicitThread(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/providers/pool/v1/chat/completions",
		strings.NewReader(`{"model":"pool-model","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set(observabilityTraceIDHeader, "trace-one")
	req.Header.Set(observabilityThreadIDHeader, "thread-one")

	if got := providerPoolRequestAffinityKey(req); got != "thread::thread-one" {
		t.Fatalf("affinity key = %q, want explicit thread", got)
	}
}

func TestProviderPoolRequestAffinityKeyFollowsAgentToolLoop(t *testing.T) {
	first := httptest.NewRequest(http.MethodPost, "/providers/pool/v1/chat/completions", strings.NewReader(`{
		"model":"pool-model",
		"messages":[
			{"role":"system","content":"system"},
			{"role":"user","content":"inspect the repository"}
		]
	}`))
	next := httptest.NewRequest(http.MethodPost, "/providers/pool/v1/chat/completions", strings.NewReader(`{
		"model":"pool-model",
		"messages":[
			{"role":"system","content":"system"},
			{"role":"user","content":"inspect the repository"},
			{"role":"assistant","tool_calls":[{"id":"call-1","type":"function","function":{"name":"Read","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call-1","content":"result"}
		]
	}`))
	other := httptest.NewRequest(http.MethodPost, "/providers/pool/v1/chat/completions", strings.NewReader(`{
		"model":"pool-model",
		"messages":[
			{"role":"system","content":"system"},
			{"role":"user","content":"a different task"}
		]
	}`))

	firstKey := providerPoolRequestAffinityKey(first)
	nextKey := providerPoolRequestAffinityKey(next)
	otherKey := providerPoolRequestAffinityKey(other)
	if firstKey == "" || firstKey != nextKey {
		t.Fatalf("tool-loop affinity keys differ: first=%q next=%q", firstKey, nextKey)
	}
	if otherKey == firstKey {
		t.Fatalf("different conversations share affinity key %q", firstKey)
	}
}

func TestProviderPoolAffinityKeepsSuccessfulMember(t *testing.T) {
	now := time.Now()
	calls := map[string]int{}
	member := func(id string) providerPoolEngineMember {
		return providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: id, Priority: 0, Weight: 1},
			new: func() (inference.Engine, error) {
				calls[id]++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		}
	}
	members := []providerPoolEngineMember{member("first"), member("second")}
	firstRequest := newPoolRuntimeTestEngine(&now, members...)
	firstRequest.affinityKey = "conversation:test"
	response, err := firstRequest.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()

	nextRequest := newPoolRuntimeTestEngine(&now, members...)
	nextRequest.mu = firstRequest.mu
	nextRequest.current = firstRequest.current
	nextRequest.runtime = firstRequest.runtime
	nextRequest.affinity = firstRequest.affinity
	nextRequest.affinityKey = firstRequest.affinityKey
	response, err = nextRequest.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if calls["first"] != 2 || calls["second"] != 0 {
		t.Fatalf("sticky calls = %#v, want first member twice", calls)
	}
}

func TestProviderPoolAffinityMovesAfterFailover(t *testing.T) {
	now := time.Now()
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0},
			new: func() (inference.Engine, error) {
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					response := poolRuntimeResponse(`{"error":"limited"}`)
					response.StatusCode = http.StatusTooManyRequests
					return response, nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 0},
			new: func() (inference.Engine, error) {
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)
	engine.affinityKey = "conversation:test"
	engine.rememberAffinity("first")

	response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if got := engine.preferredMemberID(); got != "fallback" {
		t.Fatalf("preferred member after failover = %q, want fallback", got)
	}
}

func TestProviderPoolAllMembersLimitedReturns429(t *testing.T) {
	now := time.Now()
	engine := newPoolRuntimeTestEngine(&now, providerPoolEngineMember{
		member: config.ProviderPoolMember{ID: "only", RequestsPM: 1},
		new: func() (inference.Engine, error) {
			return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
				return poolRuntimeResponse(`{}`), nil
			}}, nil
		},
	})
	response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if _, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"}); inference.HTTPStatusCode(err) != http.StatusTooManyRequests {
		t.Fatalf("exhausted pool error = %v, want HTTP 429", err)
	}
}

func TestProviderPoolMaxConcurrentFallsBackUntilBodyCloses(t *testing.T) {
	now := time.Now()
	firstCalls, fallbackCalls := 0, 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0, MaxConcurrent: 1},
			new: func() (inference.Engine, error) {
				firstCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)
	first, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = second.Body.Close()
	if firstCalls != 1 || fallbackCalls != 1 {
		t.Fatalf("calls while first body open = first:%d fallback:%d", firstCalls, fallbackCalls)
	}
	_ = first.Body.Close()
	third, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = third.Body.Close()
	if firstCalls != 2 {
		t.Fatalf("first calls after close = %d, want 2", firstCalls)
	}
}

func TestProviderPoolTPMReconcilesNonStreamingActualUsage(t *testing.T) {
	now := time.Now()
	firstCalls, fallbackCalls := 0, 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0, TokensPM: 11},
			new: func() (inference.Engine, error) {
				firstCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{"usage":{"total_tokens":2}}`), nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)
	request := map[string]interface{}{"prompt": "1234", "max_tokens": 8, "stream": false}
	for i := 0; i < 2; i++ {
		response, err := engine.ChatCompletion(t.Context(), request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadAll(response.Body); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	if firstCalls != 2 || fallbackCalls != 0 {
		t.Fatalf("actual-token reconciliation calls = first:%d fallback:%d", firstCalls, fallbackCalls)
	}
}

func TestProviderPoolTPMImageBase64UsesFixedTokenEstimate(t *testing.T) {
	now := time.Now()
	firstCalls := 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0, TokensPM: 10000},
			new: func() (inference.Engine, error) {
				firstCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{"usage":{"total_tokens":300}}`), nil
				}}, nil
			},
		},
	)

	largeBase64 := strings.Repeat("A", 200*1024)
	request := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "describe this image"},
					map[string]interface{}{
						"type": "image_url",
						"image_url": map[string]interface{}{
							"url": "data:image/png;base64," + largeBase64,
						},
					},
				},
			},
		},
		"stream": false,
	}

	response, err := engine.ChatCompletion(t.Context(), request)
	if err != nil {
		t.Fatalf("expected request with 200KB base64 image to be admitted under TokensPM=10000, got error: %v", err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()
	if firstCalls != 1 {
		t.Fatalf("expected 1 upstream call, got %d", firstCalls)
	}

	anthropicReq := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "describe this"},
					map[string]interface{}{
						"type": "image",
						"source": map[string]interface{}{
							"type":       "base64",
							"media_type": "image/png",
							"data":       largeBase64,
						},
					},
				},
			},
		},
	}
	if tokens := estimateProviderPoolRequestTokens(anthropicReq); tokens >= 10000 {
		t.Fatalf("anthropic base64 image estimate = %d, want < 10000", tokens)
	}

	typedMsgs := []inference.Message{
		{
			Role: "user",
			Content: []inference.ContentPart{
				{Type: "text", Text: "describe this"},
				{Type: "image_url", ImageURL: &inference.ImageURL{URL: "data:image/png;base64," + largeBase64}},
			},
		},
	}
	if tokens := estimateProviderPoolMessagesTokens(typedMsgs); tokens >= 10000 {
		t.Fatalf("typed ContentPart base64 image estimate = %d, want < 10000", tokens)
	}
}

func TestProviderPoolRetryAfterCooldownAndOrdinary4xx(t *testing.T) {
	now := time.Date(2026, 8, 7, 0, 0, 0, 0, time.UTC)
	firstCalls, fallbackCalls := 0, 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0},
			new: func() (inference.Engine, error) {
				firstCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					if firstCalls == 1 {
						response := poolRuntimeResponse(`{"error":"limited"}`)
						response.StatusCode = http.StatusTooManyRequests
						response.Header.Set("Retry-After", "30")
						return response, nil
					}
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)
	for _, advance := range []time.Duration{0, 10 * time.Second, 21 * time.Second} {
		now = now.Add(advance)
		response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
	}
	if firstCalls != 2 || fallbackCalls != 2 {
		t.Fatalf("cooldown calls = first:%d fallback:%d", firstCalls, fallbackCalls)
	}

	ordinaryCalls := 0
	engine = newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "bad", Priority: 0},
			new: func() (inference.Engine, error) {
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					response := poolRuntimeResponse(`{"error":"bad request"}`)
					response.StatusCode = http.StatusBadRequest
					return response, nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "unused", Priority: 1},
			new: func() (inference.Engine, error) {
				ordinaryCalls++
				return nil, errors.New("must not be called")
			},
		},
	)
	if _, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"}); inference.HTTPStatusCode(err) != http.StatusBadRequest {
		t.Fatalf("ordinary 4xx error = %v", err)
	}
	if ordinaryCalls != 0 {
		t.Fatalf("ordinary 4xx fallback calls = %d, want 0", ordinaryCalls)
	}
}

func TestProviderPoolFallsBackOnInsufficientBalance(t *testing.T) {
	now := time.Now()
	fallbackCalls := 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "depleted", Source: "cloud", Priority: 0},
			new: func() (inference.Engine, error) {
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					response := poolRuntimeResponse(`{"error":{"message":"Insufficient balance"}}`)
					response.StatusCode = http.StatusPaymentRequired
					return response, nil
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Source: "provider:fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)

	response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if fallbackCalls != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallbackCalls)
	}
	if got := response.Header.Get(providerPoolMemberSourceHeader); got != "provider:fallback" {
		t.Fatalf("member source = %q, want provider:fallback", got)
	}
	if got := response.Header.Get(providerPoolFallbackCountHeader); got != "1" {
		t.Fatalf("fallback count = %q, want 1", got)
	}
}

func TestProviderPoolFallsBackOnUnavailableCloudAuthentication(t *testing.T) {
	now := time.Now()
	fallbackCalls := 0
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "cloud", Source: "cloud", Priority: 0},
			new: func() (inference.Engine, error) {
				return nil, inference.NewHTTPStatusError(http.StatusUnauthorized, "Cloud login required")
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "local", Source: "local", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
					return poolRuntimeResponse(`{}`), nil
				}}, nil
			},
		},
	)

	response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if fallbackCalls != 1 {
		t.Fatalf("fallback calls = %d, want 1", fallbackCalls)
	}
	if got := response.Header.Get(providerPoolMemberSourceHeader); got != "local" {
		t.Fatalf("member source = %q, want local", got)
	}
}

func TestProviderPoolRetryableIncludesPaymentRequired(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "member authentication unavailable",
			err:  inference.NewHTTPStatusError(http.StatusUnauthorized, "Cloud login required"),
			want: true,
		},
		{
			name: "member access forbidden",
			err:  inference.NewHTTPStatusError(http.StatusForbidden, "model access forbidden"),
			want: true,
		},
		{
			name: "payment required without recognizable message",
			err:  inference.NewHTTPStatusError(http.StatusPaymentRequired, "billing unavailable"),
			want: true,
		},
		{
			name: "insufficient balance on another client error",
			err:  inference.NewHTTPStatusError(http.StatusForbidden, "Insufficient balance"),
			want: true,
		},
		{
			name: "ordinary client error",
			err:  inference.NewHTTPStatusError(http.StatusBadRequest, "bad request"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := providerPoolRetryable(tt.err); got != tt.want {
				t.Fatalf("providerPoolRetryable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestProviderPoolDoesNotRetryAfterStreamingToken(t *testing.T) {
	now := time.Now()
	fallbackCalls := 0
	streamErr := errors.New("stream failed")
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "first", Priority: 0},
			new: func() (inference.Engine, error) {
				return &poolRuntimeTestEngine{chat: func(callback inference.TokenCallback) (string, error) {
					callback("partial")
					return "", streamErr
				}}, nil
			},
		},
		providerPoolEngineMember{
			member: config.ProviderPoolMember{ID: "fallback", Priority: 1},
			new: func() (inference.Engine, error) {
				fallbackCalls++
				return &poolRuntimeTestEngine{}, nil
			},
		},
	)
	var tokens []string
	_, err := engine.Chat(t.Context(), []inference.Message{{Role: "user", Content: "x"}}, inference.DefaultOptions(), func(token string) {
		tokens = append(tokens, token)
	})
	if !errors.Is(err, streamErr) || fallbackCalls != 0 || len(tokens) != 1 {
		t.Fatalf("stream result err=%v fallback=%d tokens=%v", err, fallbackCalls, tokens)
	}
}

func TestProviderPoolDirectChatRecordsPoolAndMemberUsage(t *testing.T) {
	s := newTestServer(t)
	now := time.Now()
	capture := &providerPoolUsageCapture{}
	engine := newPoolRuntimeTestEngine(&now, providerPoolEngineMember{
		member: config.ProviderPoolMember{ID: "local", Source: "local", Model: "actual-model"},
		new: func() (inference.Engine, error) {
			return &poolRuntimeTestEngine{chat: func(inference.TokenCallback) (string, error) {
				return "answer", nil
			}}, nil
		},
	})
	engine.poolID = "chat-pool"
	engine.poolName = "Chat Pool"
	engine.modelID = "public-model"
	engine.usage = capture

	if _, err := engine.Chat(t.Context(), []inference.Message{{Role: "user", Content: "question"}}, inference.DefaultOptions(), nil); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	request = request.WithContext(context.WithValue(request.Context(), providerPoolUsageContextKey{}, capture))
	s.recordAPIUsage(request, "public-model", "pool:chat-pool", 2, 1)

	state, err := s.apiUsage.List(config.APIUsageListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Records) != 1 {
		t.Fatalf("usage records = %#v", state.Records)
	}
	record := state.Records[0]
	if record.PoolID != "chat-pool" || record.PoolName != "Chat Pool" ||
		record.PoolModel != "public-model" || record.Source != "local" ||
		record.MemberModel != "actual-model" {
		t.Fatalf("pool usage record = %#v", record)
	}
}

func TestProviderPoolRequestAffinityKeyCoversResponsesAndAnthropic(t *testing.T) {
	key := func(path, body string) string {
		return providerPoolRequestAffinityKey(httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
	}
	first := key("/v1/responses", `{"model":"m","instructions":"be brief","input":[
		{"type":"message","role":"user","content":"inspect the repository"}]}`)
	next := key("/v1/responses", `{"model":"m","instructions":"be brief","input":[
		{"type":"message","role":"user","content":"inspect the repository"},
		{"type":"function_call","call_id":"c1","name":"shell","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":"ok"}]}`)
	other := key("/v1/responses", `{"model":"m","instructions":"be brief","input":[
		{"type":"message","role":"user","content":"a different task"}]}`)
	if first == "" || first != next || first == other {
		t.Fatalf("responses keys: first=%q next=%q other=%q", first, next, other)
	}
	if key("/v1/responses", `{"model":"m","input":"hello"}`) == "" {
		t.Fatal("string input produced no key")
	}

	// Two Claude Code sessions whose first message matches but whose system
	// prompts (and so working directories) differ are separate conversations.
	a := key("/v1/messages", `{"model":"m","system":"cwd: /repo/a","messages":[{"role":"user","content":"run the tests"}]}`)
	b := key("/v1/messages", `{"model":"m","system":"cwd: /repo/b","messages":[{"role":"user","content":"run the tests"}]}`)
	if a == "" || a == b {
		t.Fatalf("anthropic keys: a=%q b=%q", a, b)
	}
}

func TestProviderPoolUsageMiddlewareTagsSlotAffinity(t *testing.T) {
	var got string
	handler := providerPoolUsageMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = providerPoolUsageCaptureFromContext(r.Context()).affinity
		if slot := inference.SlotAffinity(r.Context()); slot != got {
			t.Errorf("slot affinity = %q, want the pool affinity key %q", slot, got)
		}
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got == "" {
		t.Fatal("no affinity key computed")
	}
}

// Agent clients start every session with the same system prompt and the same
// injected reminder messages; only the task that follows tells two sessions
// apart.
func TestProviderPoolRequestAffinityKeySeparatesSessionsWithSharedPreamble(t *testing.T) {
	session := func(task string, tail string) string {
		body := `{"model":"m","messages":[
			{"role":"system","content":"You are an agent"},
			{"role":"user","content":"<system-reminder>skills: ...</system-reminder>"},
			{"role":"user","content":"<system-reminder>context: ...</system-reminder>"},
			{"role":"user","content":"` + task + `"}` + tail + `]}`
		return providerPoolRequestAffinityKey(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	}
	loop := `,{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"Read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"x"}`
	a, aNext, b := session("fix the login bug", ""), session("fix the login bug", loop), session("write release notes", "")
	if a == "" || a != aNext {
		t.Fatalf("one session changed key across turns: %q vs %q", a, aNext)
	}
	if a == b {
		t.Fatal("two sessions with a shared preamble got the same key")
	}
}

func TestProviderPoolFailureRecordsFailedMemberThenSkips(t *testing.T) {
	now := time.Date(2026, 10, 22, 16, 48, 47, 0, time.UTC)
	limited := func() (inference.Engine, error) {
		return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) {
			response := poolRuntimeResponse(`{"error":"limited"}`)
			response.StatusCode = http.StatusTooManyRequests
			return response, nil
		}}, nil
	}
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{member: config.ProviderPoolMember{ID: "m1", Source: "provider:minimax", Model: "MiniMax-M2", Priority: 0}, new: limited},
		providerPoolEngineMember{member: config.ProviderPoolMember{ID: "m2", Source: "provider:opencsg", Model: "DeepSeek-V3", Priority: 1}, new: limited},
	)
	engine.poolName = "Deepseek-V"
	engine.usage = &providerPoolUsageCapture{}

	if _, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"}); inference.HTTPStatusCode(err) != http.StatusTooManyRequests {
		t.Fatalf("upstream failure = %v, want HTTP 429", err)
	}
	source, failure := engine.usage.getFailure()
	if failure == nil || failure.ActualMemberID != "m2" || failure.MemberModel != "DeepSeek-V3" ||
		source != "provider:opencsg" || failure.PoolName != "Deepseek-V" ||
		failure.FallbackCount != 2 || failure.LimitedCount != 2 {
		t.Fatalf("upstream failure route = %q %#v", source, failure)
	}

	now = now.Add(8 * time.Second)
	engine.usage = &providerPoolUsageCapture{}
	_, err := engine.ChatCompletion(t.Context(), map[string]interface{}{"prompt": "x"})
	if inference.HTTPStatusCode(err) != http.StatusTooManyRequests {
		t.Fatalf("skipped pool error = %v, want HTTP 429", err)
	}
	for _, want := range []string{"MiniMax-M2: cooling down 52s", "DeepSeek-V3: cooling down 52s"} {
		if !strings.Contains(inference.HTTPErrorMessage(err), want) {
			t.Fatalf("skipped pool error = %q, want it to contain %q", inference.HTTPErrorMessage(err), want)
		}
	}
	source, failure = engine.usage.getFailure()
	if failure == nil || failure.ActualMemberID != "" || failure.MemberModel != "" || source != poolSource("pool") {
		t.Fatalf("skipped pool route = %q %#v", source, failure)
	}
}

func TestProviderPoolUsageMiddlewareAttributesFailedRequest(t *testing.T) {
	run := func(succeed bool) observationMetadataSnapshot {
		metadata := &observationMetadata{}
		handler := providerPoolUsageMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capture := providerPoolUsageCaptureFromContext(r.Context())
			capture.setFailure("provider:minimax", apiUsagePoolMetadata{PoolID: "p", PoolName: "Pool", PoolModel: "pool-model", ActualMemberID: "m1", MemberModel: "MiniMax-M2"})
			if succeed {
				capture.set("provider:opencsg", apiUsagePoolMetadata{PoolID: "p", MemberModel: "DeepSeek-V3"})
				observationFromContext(r.Context()).setUsage("pool-model", "provider:opencsg", "provider", "OpenCSG", 1, 1, &apiUsagePoolMetadata{PoolID: "p", MemberModel: "DeepSeek-V3"})
			}
		}))
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		request = request.WithContext(context.WithValue(request.Context(), observationContextKey{}, metadata))
		handler.ServeHTTP(httptest.NewRecorder(), request)
		return metadata.snapshot()
	}

	failed := run(false)
	if failed.pool == nil || failed.pool.MemberModel != "MiniMax-M2" || failed.source != "provider:minimax" || failed.model != "pool-model" {
		t.Fatalf("failed request observation = %#v", failed)
	}
	succeeded := run(true)
	if succeeded.pool == nil || succeeded.pool.MemberModel != "DeepSeek-V3" || succeeded.source != "provider:opencsg" {
		t.Fatalf("successful request observation = %#v", succeeded)
	}
}

func TestModelServicePoliciesAndDisabledSources(t *testing.T) {
	for _, policy := range []string{config.ProviderPoolPolicyFixed, config.ProviderPoolPolicyFailover, config.ProviderPoolPolicyWeighted} {
		t.Run(policy, func(t *testing.T) {
			now := time.Now()
			calls := []string{}
			member := func(id string, priority, weight int, fail bool) providerPoolEngineMember {
				return providerPoolEngineMember{member: config.ProviderPoolMember{ID: id, Priority: priority, Weight: weight}, new: func() (inference.Engine, error) {
					calls = append(calls, id)
					if fail {
						return nil, inference.NewHTTPStatusError(503, "temporarily unavailable")
					}
					return &poolRuntimeTestEngine{proxy: func() (*http.Response, error) { return poolRuntimeResponse(`{}`), nil }}, nil
				}}
			}
			engine := newPoolRuntimeTestEngine(&now, member("primary", 0, 1, true), member("backup", 1, 1, false))
			engine.policy = policy
			response, err := engine.ChatCompletion(t.Context(), map[string]interface{}{})
			if policy == config.ProviderPoolPolicyFixed {
				if err == nil || len(calls) != 1 {
					t.Fatalf("fixed source fell back: %v, %v", calls, err)
				}
			} else {
				if err != nil || len(calls) != 2 {
					t.Fatalf("fallback failed: %v, %v", calls, err)
				}
				_ = response.Body.Close()
			}
			calls = nil
			engine.members[0].member.Disabled = true
			response, err = engine.ChatCompletion(t.Context(), map[string]interface{}{})
			if policy == config.ProviderPoolPolicyFixed {
				if inference.HTTPStatusCode(err) != 503 || len(calls) != 0 {
					t.Fatalf("disabled fixed source must return 503: %v %v", calls, err)
				}
			} else {
				if err != nil || len(calls) != 1 || calls[0] != "backup" {
					t.Fatalf("disabled source was used: %v %v", calls, err)
				}
				_ = response.Body.Close()
			}
		})
	}
}

func TestModelServiceFailoverIgnoresWeightAndAffinity(t *testing.T) {
	now := time.Now()
	engine := newPoolRuntimeTestEngine(&now,
		providerPoolEngineMember{member: config.ProviderPoolMember{ID: "primary", Priority: 0, Weight: 1}},
		providerPoolEngineMember{member: config.ProviderPoolMember{ID: "backup", Priority: 1, Weight: 100}},
	)
	engine.policy = config.ProviderPoolPolicyFailover
	engine.affinityKey = "thread"
	engine.rememberAffinity("backup")
	for range 5 {
		if engine.orderedMembers()[0].member.ID != "primary" {
			t.Fatal("failover changed its primary")
		}
	}
	engine.policy = config.ProviderPoolPolicyWeighted
	engine.affinityKey = ""
	engine.members[1].member.Weight = 3
	counts := map[string]int{}
	for range 8 {
		counts[engine.orderedMembers()[0].member.ID]++
	}
	if counts["primary"] != 2 || counts["backup"] != 6 {
		t.Fatalf("weighted must include different priority groups: %v", counts)
	}
}
