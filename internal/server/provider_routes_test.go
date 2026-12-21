package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/model"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestProviderRouteSourceReservedIDs(t *testing.T) {
	for input, want := range map[string]string{
		"local":  "local",
		"LOCAL":  "local",
		"cloud":  "cloud",
		"csghub": "cloud",
	} {
		got, err := providerRouteSource(input)
		if err != nil {
			t.Fatalf("providerRouteSource(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("providerRouteSource(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestEffectiveRequestSourceUsesProviderRoute(t *testing.T) {
	ctx := context.WithValue(context.Background(), providerRouteSourceContextKey{}, "cloud")
	if got, err := effectiveRequestSource(ctx, ""); err != nil || got != "cloud" {
		t.Fatalf("effectiveRequestSource(empty) = %q, %v", got, err)
	}
	if _, err := effectiveRequestSource(ctx, "local"); err == nil {
		t.Fatal("effectiveRequestSource accepted conflicting body source")
	}
}

func TestProviderScopedBaseURL(t *testing.T) {
	got, err := providerScopedBaseURL("http://localhost:11435/", "cloud")
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://localhost:11435/ai-gateway/providers/csghub" {
		t.Fatalf("providerScopedBaseURL = %q", got)
	}
}

func TestProviderScopedBaseURLSupportsProviderPool(t *testing.T) {
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := providerScopedBaseURL("http://localhost:11435/", poolSource("pool-one"))
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://localhost:11435/ai-gateway" {
		t.Fatalf("providerScopedBaseURL = %q", got)
	}
}

func TestProviderScopedBaseURLRejectsDisabledProviderPool(t *testing.T) {
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: false,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := providerScopedBaseURL("http://localhost:11435/", poolSource("pool-one")); err == nil {
		t.Fatal("providerScopedBaseURL accepted a disabled provider pool")
	}
}

func TestFilterModelsByProviderRoute(t *testing.T) {
	models := []api.ModelInfo{
		{Model: "shared", Source: "local"},
		{Model: "shared", Source: "cloud"},
	}
	got := filterModelsByProviderRoute(models, "cloud")
	if len(got) != 1 || got[0].Source != "cloud" {
		t.Fatalf("filterModelsByProviderRoute = %#v", got)
	}
}

func TestProviderRouteUnknownEndpointReturnsJSON404(t *testing.T) {
	s := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/providers/local/v1/unknown", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", w.Code, w.Body.String())
	}
	if contentType := w.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", contentType)
	}
}

func TestProviderRouteFiltersPoolModels(t *testing.T) {
	s := newTestServer(t)
	storageID := "acme/member-model"
	mustSaveLocalModel(t, s.cfg.ModelDir, &model.LocalModel{Namespace: "acme", Name: "member-model", Format: model.FormatGGUF, Files: []string{"model.gguf"}, DownloadedAt: time.Unix(100, 0)})
	memberID := s.localInferenceModelID(storageID)
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: memberID}},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/providers/pool-one/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if !bytes.Contains(w.Body.Bytes(), []byte(`"id":"public-model"`)) {
		t.Fatalf("pool model missing from response: %s", w.Body.String())
	}
	pools := config.GetProviderPools()
	pools[0].Members[0].Model = "missing-model"
	if err := config.SaveProviderPools(pools); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK || bytes.Contains(w.Body.Bytes(), []byte(`"id":"public-model"`)) {
		t.Fatalf("unavailable pool model leaked: %d %s", w.Code, w.Body.String())
	}
}

func TestProviderRouteRejectsDisabledPool(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: false,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/providers/pool-one/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", w.Code, w.Body.String())
	}
}

func TestProviderRouteRejectsUnsupportedPoolEndpoint(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/providers/pool-one/v1/images/generations", bytes.NewBufferString(`{"model":"public-model","prompt":"hello"}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body=%s", w.Code, w.Body.String())
	}
}

func TestProviderPoolRouteRequiresPublicModel(t *testing.T) {
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := providerPoolForRequest("other-model", poolSource("pool-one")); ok {
		t.Fatal("providerPoolForRequest accepted a model other than the pool's public model")
	}
}

func TestProviderPoolRouteResolvesMemberSourceOutsideRouteScope(t *testing.T) {
	upstreamCalled := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalled = true
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("upstream path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-test","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer upstream.Close()

	s := newTestServer(t)
	if err := config.SaveProviders([]config.ThirdPartyProvider{{
		ID: "member-provider", Name: "Member Provider", BaseURL: upstream.URL + "/v1", APIKey: "test-key", Enabled: true,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{
			ID: "member", Source: providerSource("member-provider"), Model: "upstream-model",
		}},
	}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/providers/pool-one/v1/chat/completions", bytes.NewBufferString(`{
		"model":"public-model",
		"messages":[{"role":"user","content":"hello"}],
		"stream":false
	}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if !upstreamCalled {
		t.Fatal("provider pool member upstream was not called")
	}
}

func TestProviderRouteLegacyAuthPath(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/providers/cloud/v1/messages", nil)
	if !requiresRemoteAPIAuth(req) {
		t.Fatal("provider-scoped messages route should require remote API auth")
	}
}

func TestProviderPoolRouteIsObserved(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/providers/pool-one/v1/chat/completions", nil)
	if !isObservedRequest(req) {
		t.Fatal("provider pool chat route should be observed")
	}
}

func TestProviderRouteRejectsConflictingRequestSource(t *testing.T) {
	s := newTestServer(t)
	body := []byte(`{"model":"shared","source":"cloud","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/providers/local/v1/messages", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestProviderNamesAreUniqueCaseInsensitively(t *testing.T) {
	providers := []config.ThirdPartyProvider{{ID: "one", Name: "DeepSeek"}}
	if !providerNameExists(providers, " deepseek ", "") {
		t.Fatal("provider name uniqueness should ignore case and surrounding spaces")
	}
	if providerNameExists(providers, "DeepSeek", "one") {
		t.Fatal("provider update should exclude its own stable ID")
	}
}

// An AI app can be pinned to a provider, a pool, the local node or the cloud.
// The cluster and a single node are routable sources too, and leaving them out
// of the route vocabulary is what made every app integration reject them:
// providerScopedBaseURL backs all of them.
func TestProviderScopedBaseURLAcceptsClusterSources(t *testing.T) {
	const uuid = "8a27c5f0-1c2b-4a77-9f1e-0c3b8d2f4a61"
	for _, tc := range []struct{ source, want string }{
		{cluster.SourceCluster, "http://localhost:11435/ai-gateway/providers/cluster"},
		{cluster.SourceNodePrefix + uuid, "http://localhost:11435/ai-gateway/providers/node:" + uuid},
	} {
		got, err := providerScopedBaseURL("http://localhost:11435/", tc.source)
		if err != nil {
			t.Fatalf("providerScopedBaseURL(%q): %v", tc.source, err)
		}
		if got != tc.want {
			t.Fatalf("providerScopedBaseURL(%q) = %q, want %q", tc.source, got, tc.want)
		}
	}
}

// The scoped URL has to round-trip: whatever providerScopedBaseURL puts in the
// path, the route middleware must turn back into the same source.
func TestClusterProviderRouteRoundTrips(t *testing.T) {
	const uuid = "8a27c5f0-1c2b-4a77-9f1e-0c3b8d2f4a61"
	for _, source := range []string{cluster.SourceCluster, cluster.SourceNodePrefix + uuid} {
		id, err := providerRouteIDForSource(source)
		if err != nil {
			t.Fatalf("providerRouteIDForSource(%q): %v", source, err)
		}
		back, err := providerRouteSource(id)
		if err != nil {
			t.Fatalf("providerRouteSource(%q): %v", id, err)
		}
		if back != source {
			t.Fatalf("round trip of %q gave %q", source, back)
		}
	}
}

func TestProviderScopedDecisionsRoutesCloudModel(t *testing.T) {
	g := &fakeSystemOneGateway{
		models:        cloudDecisionModels,
		systemOneBody: `{"answers":{"q000":{"type":"noul","noul":0.9}},"usage":{"input_tokens":12}}`,
	}
	s := newCloudDecisionTestServer(t, g)

	req := httptest.NewRequest(http.MethodPost, "/providers/csghub/v1/decisions", bytes.NewBufferString(`{
		"model":"jev-1.13",
		"input":"I was charged twice.",
		"questions":[{"type":"predicate","name":"refund","instructions":"Is this a refund request?"}]
	}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(g.systemOneBodies) != 1 || !bytes.Contains([]byte(g.systemOneBodies[0]), []byte(`"model":"jev-1.13"`)) {
		t.Fatalf("System One bodies = %q", g.systemOneBodies)
	}
}

func TestProviderScopedDecisionsRejectsThirdPartyProvider(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviders([]config.ThirdPartyProvider{{
		ID: "provider1", Name: "Provider One", BaseURL: "http://127.0.0.1:1/v1", APIKey: "test-key", Enabled: true,
	}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/providers/provider1/v1/decisions", bytes.NewBufferString(`{
		"model":"jev-1.13",
		"input":"x",
		"questions":[{"type":"predicate","instructions":"q"}]
	}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("only available for local and cloud")) {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestProviderScopedDecisionsRejectsProviderPool(t *testing.T) {
	s := newTestServer(t)
	if err := config.SaveProviderPools([]config.ProviderPool{{
		ID: "pool-one", Name: "Pool One", Model: "public-model", Enabled: true,
		Members: []config.ProviderPoolMember{{ID: "local", Source: "local", Model: "member-model"}},
	}}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/providers/pool-one/v1/decisions", bytes.NewBufferString(`{
		"model":"public-model",
		"input":"x",
		"questions":[{"type":"predicate","instructions":"q"}]
	}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("only available for local and cloud")) {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
}

func TestProviderScopedDecisionsRejectsCloudModelOnLocalRoute(t *testing.T) {
	g := &fakeSystemOneGateway{models: cloudDecisionModels}
	s := newCloudDecisionTestServer(t, g)

	req := httptest.NewRequest(http.MethodPost, "/providers/local/v1/decisions", bytes.NewBufferString(`{
		"model":"jev-1.13",
		"input":"x",
		"questions":[{"type":"predicate","instructions":"q"}]
	}`))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("not a downloaded local model")) {
		t.Fatalf("status = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if len(g.systemOneBodies) != 0 {
		t.Fatalf("local route forwarded to the gateway: %q", g.systemOneBodies)
	}
}

func TestOpenRouterDecisionsRoutingAndModelService(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.ResetProviders()
	config.ResetProviderPools()
	config.ResetProviderModelAllowlist()
	t.Cleanup(config.ResetProviders)
	t.Cleanup(config.ResetProviderPools)
	t.Cleanup(config.ResetProviderModelAllowlist)

	var seenBodies []string
	var seenAuth []string
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":   "typesafe/jev-1.16",
						"name": "TypeSafe: Jev 1.16",
						"architecture": map[string]any{
							"modality":          "text+image->decisions",
							"input_modalities":  []string{"text", "image"},
							"output_modalities": []string{"decisions"},
						},
					},
				},
			})
		case "/api/v1/decisions":
			body, _ := io.ReadAll(r.Body)
			seenBodies = append(seenBodies, string(body))
			seenAuth = append(seenAuth, r.Header.Get("Authorization"))
			_, _ = io.WriteString(w, `{"answers":{"q000":{"type":"noul","noul":0.94},"q001":{"type":"choice","choice":"billing","probabilities":{"billing":0.8,"technical":0.2}}},"usage":{"input_tokens":42}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiServer.Close()

	s := newTestServer(t)
	if err := config.SaveProviders([]config.ThirdPartyProvider{
		{ID: "or1", Name: "OpenRouter", BaseURL: apiServer.URL + "/api/v1", APIKey: "sk-or", Provider: "openrouter", Enabled: true},
		{ID: "oa1", Name: "OpenAI", BaseURL: "http://127.0.0.1:1/v1", APIKey: "sk-oa", Provider: "openai", Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Catalog exposes typesafe/jev-1.16 as decision-only typed-decisions model.
	catReq := httptest.NewRequest(http.MethodGet, "/api/tags/manage?provider=or1&q=jev", nil)
	catW := httptest.NewRecorder()
	s.handleProviderTagsManageList(catW, catReq)
	if catW.Code != http.StatusOK {
		t.Fatalf("catalog status = %d body=%s", catW.Code, catW.Body.String())
	}
	var catResp struct {
		RemoteSearch bool `json:"remote_search"`
		Models       []struct {
			Model            string   `json:"model"`
			Category         string   `json:"category"`
			PipelineTag      string   `json:"pipeline_tag"`
			OutputModalities []string `json:"output_modalities"`
			TypedDecisions   bool     `json:"typed_decisions"`
			DecisionOnly     bool     `json:"decision_only"`
		} `json:"models"`
	}
	if err := json.Unmarshal(catW.Body.Bytes(), &catResp); err != nil {
		t.Fatal(err)
	}
	if !catResp.RemoteSearch || len(catResp.Models) != 1 {
		t.Fatalf("catalog = %s", catW.Body.String())
	}
	m := catResp.Models[0]
	if m.Model != "typesafe/jev-1.16" || m.Category != "decision" || m.PipelineTag != "typed-decisions" || !m.TypedDecisions || !m.DecisionOnly {
		t.Fatalf("unexpected model metadata: %+v", m)
	}
	if len(m.OutputModalities) != 1 || m.OutputModalities[0] != "decisions" {
		t.Fatalf("output_modalities = %#v, want [decisions]", m.OutputModalities)
	}

	// Provider-scoped /decisions route forwards to OpenRouter /decisions.
	decBody := `{
		"model":"typesafe/jev-1.16",
		"input":"I was charged twice.",
		"questions":[
			{"type":"predicate","name":"refund","instructions":"Is this a refund request?"},
			{"type":"choice","name":"department","instructions":"Which department?","choices":[{"value":"billing"},{"value":"technical"}]}
		]
	}`
	req := httptest.NewRequest(http.MethodPost, "/providers/or1/v1/decisions", bytes.NewBufferString(decBody))
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("provider decisions status = %d body=%s", w.Code, w.Body.String())
	}
	if len(seenBodies) != 1 || !strings.Contains(seenBodies[0], `"model":"typesafe/jev-1.16"`) || !strings.Contains(seenBodies[0], `"state":"I was charged twice."`) {
		t.Fatalf("openrouter bodies = %q", seenBodies)
	}
	if seenAuth[0] != "Bearer sk-or" {
		t.Fatalf("Authorization = %q, want Bearer sk-or", seenAuth[0])
	}
	var decResp struct {
		Model   string           `json:"model"`
		Answers []map[string]any `json:"answers"`
		Usage   map[string]any   `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &decResp); err != nil {
		t.Fatal(err)
	}
	if len(decResp.Answers) != 2 || decResp.Answers[0]["probability"] != 0.94 || decResp.Answers[1]["choice"] != "billing" || decResp.Usage["input_tokens"] != float64(42) {
		t.Fatalf("decision response = %s", w.Body.String())
	}

	// Non-OpenRouter third-party decision override is rejected.
	badPoolReq := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"bad-decision","model":"bad-decision","enabled":true,"category":"decision",
		"members":[{"id":"m1","source":"provider:oa1","model":"gpt-4o","category":"decision"}]
	}`))
	badPoolW := httptest.NewRecorder()
	s.handleProviderPoolCreate(badPoolW, badPoolReq)
	if badPoolW.Code != http.StatusBadRequest || !strings.Contains(badPoolW.Body.String(), "OpenRouter") {
		t.Fatalf("non-openrouter decision pool status = %d body=%s", badPoolW.Code, badPoolW.Body.String())
	}

	// OpenRouter decision model service publishes the decisions protocol and serves /ai-gateway/v1/decisions.
	poolReq := httptest.NewRequest(http.MethodPost, "/api/provider-pools", strings.NewReader(`{
		"name":"Jev 1.16","model":"jev-public","enabled":true,"category":"decision",
		"members":[{"id":"m1","source":"provider:or1","model":"typesafe/jev-1.16","category":"decision"}]
	}`))
	poolW := httptest.NewRecorder()
	s.handleProviderPoolCreate(poolW, poolReq)
	if poolW.Code != http.StatusCreated {
		t.Fatalf("openrouter decision pool status = %d body=%s", poolW.Code, poolW.Body.String())
	}
	var poolResp struct {
		Category           string   `json:"category"`
		InferenceProtocols []string `json:"inference_protocols"`
		TypedDecisions     bool     `json:"typed_decisions"`
		DecisionOnly       bool     `json:"decision_only"`
	}
	if err := json.Unmarshal(poolW.Body.Bytes(), &poolResp); err != nil {
		t.Fatal(err)
	}
	if poolResp.Category != "decision" || !poolResp.TypedDecisions || !poolResp.DecisionOnly || len(poolResp.InferenceProtocols) != 1 || poolResp.InferenceProtocols[0] != "decisions" {
		t.Fatalf("pool metadata = %+v", poolResp)
	}

	gwReq := httptest.NewRequest(http.MethodPost, "/ai-gateway/v1/decisions", bytes.NewBufferString(strings.Replace(decBody, "typesafe/jev-1.16", "jev-public", 1)))
	gwReq.RemoteAddr = "127.0.0.1:12345"
	gwReq.Header.Set("Content-Type", "application/json")
	gwW := httptest.NewRecorder()
	s.routes().ServeHTTP(gwW, gwReq)
	if gwW.Code != http.StatusOK {
		t.Fatalf("gateway decisions status = %d body=%s", gwW.Code, gwW.Body.String())
	}
	var gwResp struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(gwW.Body.Bytes(), &gwResp); err != nil {
		t.Fatal(err)
	}
	if gwResp.Model != "jev-public" {
		t.Fatalf("gateway response model = %q, want jev-public", gwResp.Model)
	}
	if len(seenBodies) != 2 || !strings.Contains(seenBodies[1], `"model":"typesafe/jev-1.16"`) {
		t.Fatalf("openrouter gateway bodies = %q", seenBodies)
	}
}
