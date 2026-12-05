package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/observability"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestProviderPoolCRUD(t *testing.T) {
	s := newTestServer(t)
	create := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Code Pool",
		"model":"code-pool",
		"members":[
			{"id":"local-code","source":"local","model":"Qwen/Qwen3-Coder"},
			{"id":"cloud-backup","source":"cloud","model":"coder"}
		]
	}`))
	w := httptest.NewRecorder()
	s.handleProviderPoolCreate(w, create)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var created api.ProviderPool
	if err := json.NewDecoder(w.Body).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Model != "code-pool" || !created.Enabled ||
		created.Policy != config.ProviderPoolPolicyWeighted ||
		len(created.Members) != 2 || created.Members[0].Weight != 100 || created.Members[1].Weight != 100 {
		t.Fatalf("created pool = %#v", created)
	}

	w = httptest.NewRecorder()
	s.handleProviderPoolsList(w, httptest.NewRequest(http.MethodGet, "/api/provider-pools", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list status = %d body=%s", w.Code, w.Body.String())
	}
	var listed api.ProviderPoolsResponse
	if err := json.NewDecoder(w.Body).Decode(&listed); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listed.Pools) != 1 || listed.Pools[0].ID != created.ID || listed.Pools[0].Policy != config.ProviderPoolPolicyWeighted {
		t.Fatalf("listed pools = %#v", listed.Pools)
	}

	update := httptest.NewRequest(http.MethodPut, "/api/provider-pools/"+created.ID, strings.NewReader(`{
		"name":"Updated Pool",
		"enabled":false,
		"members":[{"id":"cloud-code","source":"cloud","model":"glm-5"}]
	}`))
	update.SetPathValue("id", created.ID)
	w = httptest.NewRecorder()
	s.handleProviderPoolUpdate(w, update)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
	}
	var updated api.ProviderPool
	if err := json.NewDecoder(w.Body).Decode(&updated); err != nil {
		t.Fatalf("decode update response: %v", err)
	}
	if updated.Name != "Updated Pool" || updated.Enabled ||
		updated.Policy != config.ProviderPoolPolicyWeighted ||
		updated.Members[0].Source != "cloud" {
		t.Fatalf("updated pool = %#v", updated)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/provider-pools/"+created.ID, nil)
	deleteReq.SetPathValue("id", created.ID)
	w = httptest.NewRecorder()
	s.handleProviderPoolDelete(w, deleteReq)
	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d body=%s", w.Code, w.Body.String())
	}
	if pools := config.GetProviderPools(); len(pools) != 0 {
		t.Fatalf("pools after delete = %#v", pools)
	}
}

func TestProviderPoolManualCapabilityRoutesVLLMAliasToEmbeddings(t *testing.T) {
	s := newTestServer(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"product-search","root":"example/bge-large","max_model_len":512}]}`))
		case "/v1/embeddings":
			var body api.OpenAIEmbeddingsRequest
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "product-search" {
				t.Errorf("upstream embedding request %+v, error %v", body, err)
			}
			_, _ = w.Write([]byte(`{"object":"list","model":"product-search","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}]}`))
		default:
			t.Errorf("unexpected upstream path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	if err := config.SaveProviders([]config.ThirdPartyProvider{{
		ID: "vllm", Name: "Mock vLLM", BaseURL: upstream.URL + "/v1", Enabled: true,
	}}); err != nil {
		t.Fatal(err)
	}

	catalog := httptest.NewRecorder()
	s.handleProviderTagsManageList(catalog, httptest.NewRequest(http.MethodGet, "/api/tags/manage?provider=vllm", nil))
	var models api.TagsResponse
	if err := json.Unmarshal(catalog.Body.Bytes(), &models); err != nil || catalog.Code != http.StatusOK ||
		len(models.Models) != 1 || models.Models[0].PipelineTag != "text-generation" {
		t.Fatalf("catalog returned %d %s, error %v", catalog.Code, catalog.Body, err)
	}
	if err := config.AddProviderModelSelection("vllm", config.ProviderModelSelection{Model: "product-search", PipelineTag: models.Models[0].PipelineTag}); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"Search","model":"search","category":"chat","members":[{"id":"source","source":"provider:vllm","model":"product-search","category":"embedding"}]}`
	created := httptest.NewRecorder()
	s.handleProviderPoolCreate(created, httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(body)))
	if created.Code != http.StatusCreated {
		t.Fatalf("create returned %d %s", created.Code, created.Body)
	}
	config.ResetProviderPools()
	pools := config.GetProviderPools()
	if len(pools) != 1 || len(pools[0].Members) != 1 || pools[0].Members[0].Category != "embedding" {
		t.Fatalf("manual capability not retained after reload: %+v", pools)
	}
	details := s.providerPoolView(pools[0])
	if details.Category != "embedding" || !slices.Equal(details.InferenceProtocols, []string{"embeddings"}) {
		t.Fatalf("unexpected routing capability: %+v", details)
	}
	_, key, err := s.apiKeys.Create("embedding-test")
	if err != nil {
		t.Fatal(err)
	}
	response := gatewayRequest(s.routes(), http.MethodPost, "/ai-gateway/v1/embeddings", `{"model":"search","input":"test"}`, key)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"embedding":[0.1,0.2]`) {
		t.Fatalf("embedding endpoint returned %d %s", response.Code, response.Body)
	}
}

func TestProviderPoolRejectsInvalidPolicy(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Invalid","model":"invalid","policy":"random",
		"members":[{"id":"member","source":"local","model":"model"}]
	}`))
	w := httptest.NewRecorder()
	s.handleProviderPoolCreate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestProviderPoolRejectsRemovedSemanticPolicy(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Semantic","model":"semantic-pool","policy":"semantic",
		"members":[{"id":"member","source":"local","model":"model"}]
	}`))
	w := httptest.NewRecorder()
	s.handleProviderPoolCreate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
}

func TestProviderPoolRejectsDuplicateModelAndUnavailableProvider(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "existing", Name: "Existing", Model: "shared-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "model"}},
	}}); err != nil {
		t.Fatalf("save pool: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Other",
		"model":"shared-model",
		"members":[{"id":"missing","source":"provider:missing","model":"gpt"}]
	}`))
	w := httptest.NewRecorder()
	s.handleProviderPoolCreate(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	if len(config.GetProviderPools()) != 1 {
		t.Fatal("invalid pool was saved")
	}
}

func TestProviderPoolAllowsExistingProviderModelAndDoesNotHijackLegacyRouting(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviders([]config.ThirdPartyProvider{{
		ID: "provider1", Name: "Provider", BaseURL: "https://example.com/v1", APIKey: "secret", Enabled: true,
	}}); err != nil {
		t.Fatalf("save provider: %v", err)
	}
	if err := config.ReplaceProviderModelAllowlist("provider1", []string{"shared-model"}); err != nil {
		t.Fatalf("save provider models: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Conflicting Pool",
		"model":"shared-model",
		"members":[{"id":"provider","source":"provider:provider1","model":"shared-model"}]
	}`))
	w := httptest.NewRecorder()
	s.handleProviderPoolCreate(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}

	// Unscoped legacy requests retain the existing direct model route, even
	// when a new service uses the same ID for a different source.
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "conflict", Name: "Conflict", Model: "shared-model", Enabled: true, Policy: "fixed",
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "fallback-model"}},
	}}); err != nil {
		t.Fatalf("save conflicting pool: %v", err)
	}
	eng, err := s.getChatEngine(t.Context(), "shared-model", "", 0, 0, -1, "", "", "")
	if err != nil {
		t.Fatalf("get existing provider engine: %v", err)
	}
	if _, ok := eng.(*providerPoolEngine); ok {
		t.Fatal("provider pool hijacked an existing provider model route")
	}
}

func TestProviderPoolRoutesToFallbackMember(t *testing.T) {
	s := newTestServer(t)
	var receivedModel string
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"busy"}}`, http.StatusServiceUnavailable)
	}))
	defer failing.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		receivedModel, _ = payload["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer working.Close()
	if err := config.SaveProviders([]config.ThirdPartyProvider{
		{ID: "first", Name: "First", BaseURL: failing.URL + "/v1", APIKey: "one", Enabled: true},
		{ID: "second", Name: "Second", BaseURL: working.URL + "/v1", APIKey: "two", Enabled: true},
	}); err != nil {
		t.Fatalf("save providers: %v", err)
	}
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "code", Name: "Code", Model: "code-pool", Enabled: true,
		Members: []config.ProviderPoolMember{
			{ID: "first", Source: "provider:first", Model: "upstream-first", Priority: 0, Weight: 10},
			{ID: "second", Source: "provider:second", Model: "upstream-second", Priority: 1, Weight: 1},
		},
	}}); err != nil {
		t.Fatalf("save pools: %v", err)
	}
	eng, err := s.getChatEngine(t.Context(), "code-pool", "", 0, 0, -1, "", "", "")
	if err != nil {
		t.Fatalf("get pool engine: %v", err)
	}
	proxy, ok := eng.(inference.ChatCompletionProxier)
	if !ok {
		t.Fatal("pool engine does not proxy chat completions")
	}
	resp, err := proxy.ChatCompletion(t.Context(), map[string]any{
		"model": "code-pool", "messages": []any{},
	})
	if err != nil {
		t.Fatalf("chat completion: %v", err)
	}
	resp.Body.Close()
	if receivedModel != "upstream-second" {
		t.Fatalf("fallback received model = %q, want upstream-second", receivedModel)
	}
	if got := resp.Header.Get(providerPoolMemberSourceHeader); got != "provider:second" {
		t.Fatalf("member source header = %q, want provider:second", got)
	}
	if got := resp.Header.Get(providerPoolMemberModelHeader); got != "upstream-second" {
		t.Fatalf("member model header = %q, want upstream-second", got)
	}
	if got := resp.Header.Get(providerPoolFallbackCountHeader); got != "1" {
		t.Fatalf("fallback count header = %q, want 1", got)
	}
}

func TestProviderPoolFailedRequestIsObservedWithFailedMember(t *testing.T) {
	s := newTestServer(t)
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
	}))
	defer limited.Close()
	if err := config.SaveProviders([]config.ThirdPartyProvider{
		{ID: "first", Name: "First", BaseURL: limited.URL + "/v1", APIKey: "one", Enabled: true},
		{ID: "second", Name: "Second", BaseURL: limited.URL + "/v1", APIKey: "two", Enabled: true},
	}); err != nil {
		t.Fatalf("save providers: %v", err)
	}
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "code", Name: "Code", Model: "code-pool", Enabled: true,
		Members: []config.ProviderPoolMember{
			{ID: "first", Source: "provider:first", Model: "upstream-first", Priority: 0, Weight: 1},
			{ID: "second", Source: "provider:second", Model: "upstream-second", Priority: 1, Weight: 1},
		},
	}}); err != nil {
		t.Fatalf("save pools: %v", err)
	}

	send := func() {
		body := `{"model":"code-pool","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, req)
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429; body=%s", w.Code, w.Body.String())
		}
	}
	latest := func() observability.RequestRecord {
		s.observabilityMu.RLock()
		defer s.observabilityMu.RUnlock()
		page, err := s.observability.ListRequests(t.Context(), observability.RequestFilter{})
		if err != nil || len(page.Items) == 0 {
			t.Fatalf("list observations = %#v, %v", page, err)
		}
		return page.Items[0]
	}

	send()
	attempted := latest()
	if attempted.Status != "failed" || attempted.PoolName != "Code" || attempted.MemberModel != "upstream-second" ||
		attempted.ActualMemberID != "second" || attempted.SourceName != "Second" || attempted.FallbackCount != 2 {
		t.Fatalf("attempted failure observation = %#v", attempted)
	}

	send()
	skipped := latest()
	if skipped.ID == attempted.ID || skipped.PoolName != "Code" || skipped.MemberModel != "" ||
		!strings.Contains(skipped.ErrorMessage, "upstream-first: cooling down") ||
		!strings.Contains(skipped.ErrorMessage, "upstream-second: cooling down") {
		t.Fatalf("skipped failure observation = %#v", skipped)
	}
}
