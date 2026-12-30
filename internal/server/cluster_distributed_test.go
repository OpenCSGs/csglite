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

	"github.com/opencsgs/csglite/ee/cluster"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/inference"
	"github.com/opencsgs/csglite/internal/license"
)

func TestDistributedClusterRoutesEEGatingAndSafeStopDelete(t *testing.T) {
	s := newTestServer(t)
	h := s.routes()

	// Without an Enterprise license, all 5 write/preflight/start/publish routes MUST return 403 feature_not_licensed.
	gated := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/cluster/distributed-deployments/preflight"},
		{http.MethodPost, "/api/cluster/distributed-deployments"},
		{http.MethodPut, "/api/cluster/distributed-deployments/dep-1"},
		{http.MethodPost, "/api/cluster/distributed-deployments/dep-1/start"},
		{http.MethodPost, "/api/cluster/distributed-deployments/dep-1/publish"},
	}
	for _, tc := range gated {
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s without EE license = %d, want 403 (body: %s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		var env struct {
			Code    string `json:"code"`
			Feature string `json:"feature"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode 403 body: %v", err)
		}
		if env.Code != "feature_not_licensed" || env.Feature != license.FeatureDistributedCluster.Key {
			t.Fatalf("%s %s unexpected 403 envelope: %+v", tc.method, tc.path, env)
		}
	}

	// Read, logs, stop, and delete routes MUST NOT be license-gated (expired-license operators can inspect & stop/delete).
	ungated := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/cluster/distributed-deployments"},
		{http.MethodGet, "/api/cluster/distributed-deployments/nonexistent"},
		{http.MethodGet, "/api/cluster/distributed-deployments/nonexistent/logs"},
		{http.MethodPost, "/api/cluster/distributed-deployments/nonexistent/stop"},
		{http.MethodDelete, "/api/cluster/distributed-deployments/nonexistent"},
	}
	for _, tc := range ungated {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusForbidden {
			t.Fatalf("ungated route %s %s unexpectedly returned 403: %s", tc.method, tc.path, rec.Body.String())
		}
	}
}

func TestPublishDistributedDeploymentAutoMergeAndCategoryConflict(t *testing.T) {
	s := newTestServer(t)
	h := &clusterHost{s: s}
	// Reset pools cleanly for this test.
	if err := config.SaveProviderPools(nil); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = config.SaveProviderPools(nil) }()

	d1 := cluster.DistributedDeployment{
		ID:   "dep-group-1",
		Name: "ds4-g1",
		Spec: cluster.DistributedDeploymentSpec{
			Kind:  "chat",
			Nodes: []cluster.DistributedNodeRole{{NodeUUID: "head-1", Rank: 0}},
		},
	}
	res1, err := h.PublishDistributedDeployment(d1, cluster.DistributedPublishRequest{ServiceModel: "deepseek-v4.1"})
	if err != nil {
		t.Fatalf("first publish failed: %v", err)
	}
	if res1.Merged || res1.MemberCount != 1 {
		t.Fatalf("unexpected first publish result: %+v", res1)
	}

	// Idempotent re-publish of the same group does not duplicate members.
	dup, err := h.PublishDistributedDeployment(d1, cluster.DistributedPublishRequest{ServiceModel: "deepseek-v4.1"})
	if err != nil || !dup.AlreadyAdded || dup.MemberCount != 1 {
		t.Fatalf("expected idempotent publish, got %+v err=%v", dup, err)
	}

	// Force existing pool to "fixed" to verify multi-group merge auto-upgrades to priority_weight.
	pools := config.GetProviderPools()
	pools[0].Policy = config.ProviderPoolPolicyFixed
	if err := config.SaveProviderPools(pools); err != nil {
		t.Fatal(err)
	}

	d2 := cluster.DistributedDeployment{
		ID:   "dep-group-2",
		Name: "ds4-g2",
		Spec: cluster.DistributedDeploymentSpec{
			Kind:  "chat",
			Nodes: []cluster.DistributedNodeRole{{NodeUUID: "head-2", Rank: 0}},
		},
	}
	res2, err := h.PublishDistributedDeployment(d2, cluster.DistributedPublishRequest{ServiceModel: "deepseek-v4.1"})
	if err != nil {
		t.Fatalf("second group merge failed: %v", err)
	}
	if !res2.Merged || res2.MemberCount != 2 || res2.Policy != config.DefaultProviderPoolPolicy {
		t.Fatalf("expected merged 2-member priority_weight pool, got %+v", res2)
	}

	// Category mismatch (embedding into chat pool) must be rejected.
	dEmbed := cluster.DistributedDeployment{
		ID:   "dep-embed",
		Name: "embed-g1",
		Spec: cluster.DistributedDeploymentSpec{
			Kind:  "embedding",
			Nodes: []cluster.DistributedNodeRole{{NodeUUID: "head-3", Rank: 0}},
		},
	}
	if _, err := h.PublishDistributedDeployment(dEmbed, cluster.DistributedPublishRequest{ServiceModel: "deepseek-v4.1"}); err == nil {
		t.Fatal("expected category mismatch error when publishing embedding group into chat pool")
	}
}

func TestNewLocalOpenAIEnginePreservesThinkingAndIgnoresProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")

	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	eng := inference.NewLocalOpenAIEngine(srv.URL, "deployment/dep-1", "csglite-secret-token")
	chatEng, ok := eng.(interface {
		ChatCompletion(context.Context, map[string]interface{}) (*http.Response, error)
	})
	if !ok {
		t.Fatal("NewLocalOpenAIEngine does not implement ChatCompletion")
	}
	resp, err := chatEng.ChatCompletion(context.Background(), map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("NewLocalOpenAIEngine failed (proxy should be bypassed): %v", err)
	}
	defer resp.Body.Close()
	if gotAuth != "Bearer csglite-secret-token" {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	if _, hasThinkingOverride := gotBody["chat_template_kwargs"]; hasThinkingOverride {
		t.Fatalf("NewLocalOpenAIEngine must not inject disableThinking chat_template_kwargs: %v", gotBody)
	}
}

func TestRegisterDistributedEngineOverwriteDoesNotDeadlock(t *testing.T) {
	s := newTestServer(t)
	h := &clusterHost{s: s}
	a := cluster.DistributedAssignment{
		ID:   "dep-overwrite",
		Name: "overwrite-test",
		Spec: cluster.DistributedDeploymentSpec{Engine: "vllm", Kind: "chat"},
	}
	onCloseCalled := false
	err := h.RegisterDistributedEngine(a, "http://127.0.0.1:18999", "deployment/dep-overwrite", "key1", nil, func() error {
		onCloseCalled = true
		return h.UnregisterDistributedEngine(a.ID, a.Spec.Kind)
	})
	if err != nil {
		t.Fatalf("first RegisterDistributedEngine failed: %v", err)
	}
	// Overwriting the same deployment ID must NOT deadlock on h.s.mu and must NOT call old onClose!
	err = h.RegisterDistributedEngine(a, "http://127.0.0.1:18999", "deployment/dep-overwrite", "key2", nil, nil)
	if err != nil {
		t.Fatalf("second RegisterDistributedEngine failed: %v", err)
	}
	if onCloseCalled {
		t.Fatal("overwriting RegisterDistributedEngine must not trigger old container onClose")
	}
	if !h.DistributedEngineRunning(a.ID, a.Spec.Kind) {
		t.Fatal("expected replacement engine to remain registered")
	}
}

func TestDistributedContainerEngineForwardsProxierInterfaces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			_, _ = w.Write([]byte(`{"id":"chatcmpl-dist","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello from dist"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
		case "/v1/embeddings":
			_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","embedding":[0.1,0.2],"index":0}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := newTestServer(t)
	h := &clusterHost{s: s}
	a := cluster.DistributedAssignment{
		ID:   "dep-proxy-check",
		Name: "proxy-check",
		Spec: cluster.DistributedDeploymentSpec{Engine: "vllm", Kind: "chat"},
	}
	if err := h.RegisterDistributedEngine(a, srv.URL, "deployment/dep-proxy-check", "secret-key", nil, nil); err != nil {
		t.Fatalf("RegisterDistributedEngine failed: %v", err)
	}
	s.mu.RLock()
	me := s.engines[engineCacheKey(cluster.DeploymentModelPrefix+a.ID, engineModeChat)]
	s.mu.RUnlock()
	if me == nil || me.engine == nil {
		t.Fatal("expected registered engine")
	}
	chatProxy, ok := me.engine.(inference.ChatCompletionProxier)
	if !ok {
		t.Fatal("distributedContainerEngine must implement inference.ChatCompletionProxier for AI Gateway pools")
	}
	resp, err := chatProxy.ChatCompletion(context.Background(), map[string]any{
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if err != nil {
		t.Fatalf("ChatCompletion proxy failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "hello from dist") {
		t.Fatalf("unexpected ChatCompletion body: %s", body)
	}
	embedProxy, ok := me.engine.(inference.EmbeddingsProxier)
	if !ok {
		t.Fatal("distributedContainerEngine must implement inference.EmbeddingsProxier")
	}
	eresp, err := embedProxy.Embeddings(context.Background(), map[string]any{"input": "hello"})
	if err != nil {
		t.Fatalf("Embeddings proxy failed: %v", err)
	}
	defer func() { _ = eresp.Body.Close() }()
	if eresp.StatusCode != http.StatusOK {
		t.Fatalf("Embeddings status = %d, want 200", eresp.StatusCode)
	}
}

func TestPrepareRegistryModelCrossOriginOverrideClearsLocalToken(t *testing.T) {
	var gotAuth string
	var gotPath string
	overrideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"msg":"not found"}`))
	}))
	defer overrideSrv.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = "https://yan.opencsg.com"
	s.cfg.Token = "yan-static-token"
	h := &clusterHost{s: s}

	// 1. Cross-origin override without explicit authToken must NOT leak worker's yan-static-token.
	_, err := h.PrepareRegistryModel(context.Background(), "Qwen/Qwen2.5-0.5B-Instruct", "opencsg", "", overrideSrv.URL, "", nil)
	if err == nil {
		t.Fatal("expected 404 error from mock override server")
	}
	if gotPath != "/api/v1/models/Qwen/Qwen2.5-0.5B-Instruct" {
		t.Fatalf("expected request to hit override server, got path=%q", gotPath)
	}
	if gotAuth != "" {
		t.Fatalf("cross-origin override leaked worker static token: Authorization=%q", gotAuth)
	}
	if s.cfg.ServerURL != "https://yan.opencsg.com" || s.cfg.Token != "yan-static-token" {
		t.Fatalf("PrepareRegistryModel mutated persisted worker config: url=%q tok=%q", s.cfg.ServerURL, s.cfg.Token)
	}

	// 2. Explicit transient authToken IS forwarded to the override server.
	gotAuth = ""
	_, _ = h.PrepareRegistryModel(context.Background(), "Qwen/Qwen2.5-0.5B-Instruct", "opencsg", "", overrideSrv.URL, "transient-tok", nil)
	if gotAuth != "Bearer transient-tok" {
		t.Fatalf("expected explicit transient token to be forwarded, got Authorization=%q", gotAuth)
	}

	// 3. Same-origin override (even with trailing slash difference) preserves worker's static token.
	s.cfg.ServerURL = overrideSrv.URL + "/"
	gotAuth = ""
	_, _ = h.PrepareRegistryModel(context.Background(), "Qwen/Qwen2.5-0.5B-Instruct", "opencsg", "", overrideSrv.URL, "", nil)
	if gotAuth != "Bearer yan-static-token" {
		t.Fatalf("same-origin override should preserve worker static token, got Authorization=%q", gotAuth)
	}
}
