package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/cloud"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/opencsgs/csglite/internal/inference"
)

func newCloudAuthAPIServer(t *testing.T, token, username string) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/token/" + token:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"token":       token,
					"token_name":  "token-name",
					"application": "git",
					"user_name":   username,
					"user_uuid":   "user-1",
				},
			})
		case "/api/v1/user/" + username:
			if got := r.Header.Get("Authorization"); got != "Bearer "+token {
				t.Fatalf("Authorization = %q, want %q", got, "Bearer "+token)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username": username,
					"nickname": "Alice",
					"email":    "alice@example.com",
					"avatar":   "https://example.com/alice.png",
					"uuid":     "user-1",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestHandleCloudAuthStatus(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/cloud/auth", nil)
	w := httptest.NewRecorder()
	s.handleCloudAuthStatus(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}

	var resp cloudAuthStatus
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if resp.AuthMode != "token" {
		t.Fatalf("AuthMode = %q, want token", resp.AuthMode)
	}
	if resp.LoginURL != cloud.DefaultLoginURL {
		t.Fatalf("LoginURL = %q, want %q", resp.LoginURL, cloud.DefaultLoginURL)
	}
	if resp.HasToken {
		t.Fatalf("HasToken = true, want false")
	}
	if resp.Authenticated {
		t.Fatalf("Authenticated = true, want false")
	}
	if resp.User != nil {
		t.Fatalf("User = %#v, want nil", resp.User)
	}
}

func TestCloudAuthStatusKeepsAPIKeyUsableWhenJWTExpires(t *testing.T) {
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer authServer.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = authServer.URL
	s.cfg.Token = "expired-token"
	s.cfg.OpenCSGAPIKey = "gateway-key"

	status := s.cloudAuthStatus(t.Context())
	if status.Authenticated {
		t.Fatal("expired JWT should not be reported as authenticated")
	}
	if !status.HasToken || !status.HasAPIKey || status.APIKeySource != "manual" {
		t.Fatalf("status = %+v, want expired token plus usable manual API Key", status)
	}
}

func TestCloudAPIKeyUsesManualKeyWithoutValidatingExpiredJWT(t *testing.T) {
	authRequests := 0
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		authRequests++
		http.Error(w, "expired", http.StatusUnauthorized)
	}))
	defer authServer.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = authServer.URL
	s.cfg.Token = "expired-token"
	s.cfg.OpenCSGAPIKey = "gateway-key"

	apiKey, err := s.cloudAPIKey(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if apiKey != "gateway-key" {
		t.Fatalf("API Key = %q, want gateway-key", apiKey)
	}
	if authRequests != 0 {
		t.Fatalf("JWT validation requests = %d, want 0 when a manual API Key is configured", authRequests)
	}
}

func TestHandleCloudAuthStatusWithUser(t *testing.T) {
	api := newCloudAuthAPIServer(t, "test-token", "alice")
	defer api.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = api.URL
	s.cfg.Token = "test-token"

	req := httptest.NewRequest(http.MethodGet, "/api/cloud/auth", nil)
	w := httptest.NewRecorder()
	s.handleCloudAuthStatus(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}

	var resp cloudAuthStatus
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if !resp.HasToken {
		t.Fatalf("HasToken = false, want true")
	}
	if !resp.Authenticated {
		t.Fatalf("Authenticated = false, want true")
	}
	if resp.User == nil {
		t.Fatal("User = nil, want non-nil")
	}
	if resp.User.Username != "alice" {
		t.Fatalf("Username = %q, want %q", resp.User.Username, "alice")
	}
	if resp.User.Email != "alice@example.com" {
		t.Fatalf("Email = %q, want %q", resp.User.Email, "alice@example.com")
	}
}

func TestHandleCloudAuthTokenSaveAndDelete(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	api := newCloudAuthAPIServer(t, "test-token", "alice")
	defer api.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = api.URL
	s.cfg.OpenCSGAPIKey = "previous-account-key"

	saveReq := httptest.NewRequest(http.MethodPost, "/api/cloud/auth/token", strings.NewReader(`{"token":" test-token "}`))
	w := httptest.NewRecorder()
	s.handleCloudAuthTokenSave(w, saveReq)

	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d, want %d", w.Code, http.StatusOK)
	}
	if s.cfg.Token != "test-token" {
		t.Fatalf("saved token = %q, want %q", s.cfg.Token, "test-token")
	}
	if s.cfg.OpenCSGAPIKey != "" {
		t.Fatal("new login retained the previous account's manual key")
	}
	cfgPath, err := config.ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "previous-account-key") {
		t.Fatal("previous account's key was retained in config.json")
	}

	var saveResp cloudAuthStatus
	if err := json.NewDecoder(w.Body).Decode(&saveResp); err != nil {
		t.Fatalf("decode save response: %v", err)
	}
	if !saveResp.Authenticated {
		t.Fatalf("Authenticated after save = false, want true")
	}
	if saveResp.User == nil || saveResp.User.Username != "alice" {
		t.Fatalf("saved user = %#v, want alice", saveResp.User)
	}

	s.cfg.OpenCSGAPIKey = "session-manual-key"
	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/cloud/auth/token", nil)
	w = httptest.NewRecorder()
	s.handleCloudAuthTokenDelete(w, deleteReq)

	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d, want %d", w.Code, http.StatusOK)
	}
	if s.cfg.Token != "" {
		t.Fatalf("token after delete = %q, want empty", s.cfg.Token)
	}
	if s.cfg.OpenCSGAPIKey != "" {
		t.Fatal("logout retained the session's manual key")
	}

	var deleteResp cloudAuthStatus
	if err := json.NewDecoder(w.Body).Decode(&deleteResp); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if deleteResp.HasToken {
		t.Fatalf("HasToken after delete = true, want false")
	}
	if deleteResp.Authenticated {
		t.Fatalf("Authenticated after delete = true, want false")
	}
	if deleteResp.HasAPIKey {
		t.Fatal("signed-out status still reports an API key")
	}
}

func TestHandleCloudAuthCallback(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	s := newTestServer(t)
	s.cfg.OpenCSGAPIKey = "previous-account-key"

	saveReq := httptest.NewRequest(http.MethodGet, "/api/cloud/auth/callback?token=%20test-token%20", nil)
	w := httptest.NewRecorder()
	s.handleCloudAuthCallback(w, saveReq)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", ct)
	}
	if !strings.Contains(w.Body.String(), "Login complete") {
		t.Fatalf("body = %q, want success page", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "window.close()") {
		t.Fatalf("body = %q, want success page to close the tab", w.Body.String())
	}
	if s.cfg.Token != "test-token" {
		t.Fatalf("saved token = %q, want %q", s.cfg.Token, "test-token")
	}
	if s.cfg.OpenCSGAPIKey != "" {
		t.Fatal("SSO callback retained the previous account's manual key")
	}
}

func TestHandleCloudAuthCallbackMissingToken(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/cloud/auth/callback", nil)
	w := httptest.NewRecorder()
	s.handleCloudAuthCallback(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
	}
	if !strings.Contains(w.Body.String(), "Login failed") || !strings.Contains(w.Body.String(), "missing_token") {
		t.Fatalf("body = %q, want failure page with missing_token", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "window.close()") {
		t.Fatalf("body = %q, want failure page to stay open for reading", w.Body.String())
	}
}

func TestHandleCloudAPIKeySaveAndDelete(t *testing.T) {
	config.Reset()
	t.Cleanup(config.Reset)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	s := newTestServer(t)

	saveReq := httptest.NewRequest(http.MethodPost, "/api/cloud/api-key", strings.NewReader(`{"api_key":" manual-key "}`))
	w := httptest.NewRecorder()
	s.handleCloudAPIKeySave(w, saveReq)

	if w.Code != http.StatusOK {
		t.Fatalf("save status = %d, want %d", w.Code, http.StatusOK)
	}
	if s.cfg.OpenCSGAPIKey != "manual-key" {
		t.Fatalf("saved API key = %q, want manual-key", s.cfg.OpenCSGAPIKey)
	}

	var saveResp cloudAuthStatus
	if err := json.NewDecoder(w.Body).Decode(&saveResp); err != nil {
		t.Fatalf("decode save response: %v", err)
	}
	if !saveResp.HasAPIKey || saveResp.APIKeySource != "manual" {
		t.Fatalf("API key status = has:%v source:%q, want manual key", saveResp.HasAPIKey, saveResp.APIKeySource)
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/api/cloud/api-key", nil)
	w = httptest.NewRecorder()
	s.handleCloudAPIKeyDelete(w, deleteReq)

	if w.Code != http.StatusOK {
		t.Fatalf("delete status = %d, want %d", w.Code, http.StatusOK)
	}
	if s.cfg.OpenCSGAPIKey != "" {
		t.Fatalf("API key after delete = %q, want empty", s.cfg.OpenCSGAPIKey)
	}
}

func TestNewCloudEngineUsesBuiltinAPIKey(t *testing.T) {
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/token/access-token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"token":     "access-token",
					"user_name": "alice",
					"user_uuid": "user-1",
				},
			})
		case "/api/v1/user/alice":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username":   "alice",
					"uuid":       "user-1",
					"namespaces": []map[string]any{{"Path": "alice", "Type": "user", "UUID": "personal-ns-1"}},
				},
			})
		case "/api/v1/namespaces/personal-ns-1/apikeys/builtin":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"api_key": "builtin-key",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer builtin-key" {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer builtin-key")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": "ok"},
			}},
		})
	}))
	defer modelServer.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = authServer.URL
	s.cfg.OpenCSGAPIKey = "stale-key-that-would-return-401"
	if err := s.saveCloudAccessToken("access-token"); err != nil {
		t.Fatal(err)
	}
	s.cloud = cloud.NewService(modelServer.URL)

	eng, err := s.newCloudEngine(context.Background(), "cloud/model")
	if err != nil {
		t.Fatalf("newCloudEngine error: %v", err)
	}
	got, err := eng.Generate(context.Background(), "hi", inference.DefaultOptions(), nil)
	if err != nil {
		t.Fatalf("Generate error: %v", err)
	}
	if got != "ok" {
		t.Fatalf("response = %q, want ok", got)
	}
}

func TestBuiltinCloudAPIKeyFallsBackToUserUUID(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/user-1/apikeys/builtin" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"msg":  "OK",
			"data": map[string]any{"api_key": "builtin-key"},
		})
	}))
	defer upstream.Close()

	s := newTestServer(t)
	client := csghub.NewClient(upstream.URL, "access-token")
	key, err := s.builtinCloudAPIKey(context.Background(), client, &csghub.User{Username: "alice", UUID: "user-1"})
	if err != nil {
		t.Fatalf("builtinCloudAPIKey error: %v", err)
	}
	if key != "builtin-key" {
		t.Fatalf("key = %q, want builtin-key", key)
	}
}

func TestNewCloudEngineResolvesProviderModelAlias(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.ResetProviderModelAllowlist()
	t.Cleanup(config.ResetProviderModelAllowlist)

	var upstreamModel string
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		upstreamModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": "ok"},
			}},
		})
	}))
	defer modelServer.Close()

	s := newTestServer(t)
	s.cfg.OpenCSGAPIKey = "test-key"
	s.cloud = cloud.NewService(modelServer.URL)
	if err := config.AddProviderModelSelection(config.DefaultCloudProviderName, config.ProviderModelSelection{
		Model:         "cloud-alias",
		OriginalModel: "cloud/original",
	}); err != nil {
		t.Fatalf("save cloud model alias: %v", err)
	}

	eng, err := s.newCloudEngine(context.Background(), "cloud-alias")
	if err != nil {
		t.Fatalf("newCloudEngine error: %v", err)
	}
	if _, err := eng.Generate(context.Background(), "hi", inference.DefaultOptions(), nil); err != nil {
		t.Fatalf("Generate error: %v", err)
	}
	if upstreamModel != "cloud/original" {
		t.Fatalf("upstream model = %q, want cloud/original", upstreamModel)
	}
}

func newCloudAuthTestServer(t *testing.T, serverURL string) *Server {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := t.TempDir()
	cfg := &config.Config{
		ServerURL:  serverURL,
		ListenAddr: ":0",
		ModelDir:   filepath.Join(dir, "models"),
		DatasetDir: filepath.Join(dir, "datasets"),
	}
	return &Server{
		cfg:         cfg,
		storageRoot: dir,
		cloud:       cloud.NewService(""),
	}
}

func TestCloudAPIKeyProvisionsWhenBuiltinMasked(t *testing.T) {
	var createCalls atomic.Int32
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username":   "alice",
					"uuid":       "user-1",
					"namespaces": []map[string]any{{"Path": "alice", "Type": "user", "UUID": "personal-ns-1"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys/builtin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk********ab"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys":
			createCalls.Add(1)
			time.Sleep(25 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk-provisioned-key"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s := newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "access-token"

	// Read-only status polling must not create API keys and should surface a
	// user-facing explanation rather than a raw sentinel error.
	status := s.cloudAuthStatus(t.Context())
	if !status.Authenticated || status.HasAPIKey || !strings.Contains(status.APIKeyError, "first cloud request") {
		t.Fatalf("status = %+v, want authenticated without API key and with user-facing APIKeyError", status)
	}
	if createCalls.Load() != 0 {
		t.Fatalf("status poll created %d API keys, want 0", createCalls.Load())
	}

	// Concurrent inference callers must share a single provisioning request.
	const callers = 5
	keys := make([]string, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(idx int) {
			defer wg.Done()
			keys[idx], errs[idx] = s.cloudAPIKey(t.Context())
		}(i)
	}
	wg.Wait()
	for i := 0; i < callers; i++ {
		if errs[i] != nil || keys[i] != "gk-provisioned-key" {
			t.Fatalf("caller %d got key=%q err=%v, want gk-provisioned-key", i, keys[i], errs[i])
		}
	}
	if s.cfg.OpenCSGAPIKey != "gk-provisioned-key" {
		t.Fatalf("persisted = %q, want gk-provisioned-key", s.cfg.OpenCSGAPIKey)
	}
	if createCalls.Load() != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls.Load())
	}
}

func TestCloudAPIKeyProvisionsWhenBuiltinDataNull(t *testing.T) {
	var createCalls atomic.Int32
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"newuser"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/newuser":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username":   "newuser",
					"uuid":       "user-new",
					"namespaces": []map[string]any{{"Path": "newuser", "Type": "user", "UUID": "ns-new"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/ns-new/apikeys/builtin":
			_, _ = w.Write([]byte(`{"msg":"OK","data":null}`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/ns-new/apikeys":
			createCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk-new-user-key"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s := newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "new-user-token"

	key, err := s.cloudAPIKey(t.Context())
	if err != nil {
		t.Fatalf("cloudAPIKey error: %v", err)
	}
	if key != "gk-new-user-key" || s.cfg.OpenCSGAPIKey != "gk-new-user-key" || createCalls.Load() != 1 {
		t.Fatalf("key=%q persisted=%q createCalls=%d", key, s.cfg.OpenCSGAPIKey, createCalls.Load())
	}
}

func TestCloudAPIKeyLimitReachedError(t *testing.T) {
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username":   "alice",
					"uuid":       "user-1",
					"namespaces": []map[string]any{{"Path": "alice", "Type": "user", "UUID": "personal-ns-1"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys/builtin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk********ab"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":"USER-ERR-31","msg":"API key limit reached"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s := newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "access-token"

	_, err := s.cloudAPIKey(t.Context())
	if err == nil {
		t.Fatal("expected API key limit error")
	}
	if inference.HTTPStatusCode(err) != http.StatusBadRequest ||
		!strings.Contains(inference.HTTPErrorMessage(err), "API Key limit reached") ||
		!strings.Contains(inference.HTTPErrorMessage(err), "/settings/api-keys") {
		t.Fatalf("err = %v, want 400 with API Key limit reached message and settings URL", err)
	}
}

func TestCloudAPIKeyReplacesSameDeviceKeyOnRelogin(t *testing.T) {
	var createdName string
	var deletedIDs []string
	var postCalls atomic.Int32
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": map[string]any{
					"username":   "alice",
					"uuid":       "user-1",
					"namespaces": []map[string]any{{"Path": "alice", "Type": "user", "UUID": "personal-ns-1"}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys/builtin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk********ab"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys":
			var body struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdName = body.Name
			if postCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"USER-ERR-31","msg":"API key limit reached"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk-rotated-same-device"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/personal-ns-1/apikeys":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg": "OK",
				"data": []map[string]any{
					{"id": 1, "token_name": createdName, "token_type": "builtin"},
					{"id": 10, "token_name": "my-manual-key", "token_type": "owner"},
					{"id": 20, "token_name": "csglite-otherdevice1", "token_type": "owner"},
					{"id": 30, "token_name": createdName, "token_type": "owner"},
				},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/personal-ns-1/apikeys/"):
			deletedIDs = append(deletedIDs, strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/personal-ns-1/apikeys/"))
			_, _ = w.Write([]byte(`{"msg":"OK"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s := newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "access-token"

	key, err := s.cloudAPIKey(t.Context())
	if err != nil {
		t.Fatalf("cloudAPIKey error: %v", err)
	}
	if key != "gk-rotated-same-device" || s.cfg.OpenCSGAPIKey != "gk-rotated-same-device" {
		t.Fatalf("key = %q, persisted = %q, want gk-rotated-same-device", key, s.cfg.OpenCSGAPIKey)
	}
	if len(deletedIDs) != 1 || deletedIDs[0] != "30" {
		t.Fatalf("deletedIDs = %v, want only [30] (same-device owner key)", deletedIDs)
	}
	if postCalls.Load() != 2 {
		t.Fatalf("postCalls = %d, want 2", postCalls.Load())
	}
}

func TestCloudAPIKeyProvisionDoesNotSaveAfterLogout(t *testing.T) {
	var s *Server
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"username": "alice", "uuid": "user-1"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/user-1/apikeys/builtin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk********ab"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/user-1/apikeys":
			// Simulate concurrent disconnect while the key creation request is in flight.
			delW := httptest.NewRecorder()
			s.handleCloudAuthTokenDelete(delW, httptest.NewRequest(http.MethodDelete, "/api/cloud/auth/token", nil))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk-stale-key"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s = newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "access-token"

	if _, err := s.cloudAPIKey(t.Context()); err == nil {
		t.Fatal("expected error when session logged out during provisioning")
	}
	if s.cfg.OpenCSGAPIKey != "" {
		t.Fatalf("OpenCSGAPIKey = %q, want empty after logout", s.cfg.OpenCSGAPIKey)
	}
}

func TestCloudAPIKeyProvisionDoesNotSaveAfterAIGatewayChange(t *testing.T) {
	var s *Server
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/hf/api/whoami-v2":
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user/alice":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"username": "alice", "uuid": "user-1"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/user-1/apikeys/builtin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk********ab"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/namespaces/user-1/apikeys":
			// Simulate concurrent AI Gateway URL change while provisioning is in flight.
			req := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"ai_gateway_url":"https://other-gateway.example"}`))
			rec := httptest.NewRecorder()
			s.handleSettingsUpdate(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("handleSettingsUpdate status = %d: %s", rec.Code, rec.Body.String())
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"msg":  "OK",
				"data": map[string]any{"token": "gk-old-gateway-key"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	s = newCloudAuthTestServer(t, authServer.URL)
	s.cfg.Token = "access-token"

	if _, err := s.cloudAPIKey(t.Context()); err == nil {
		t.Fatal("expected error when AI Gateway URL changed during provisioning")
	}
	if _, _, apiKey, _ := s.cloudCredentialsSnapshot(); apiKey != "" {
		t.Fatalf("OpenCSGAPIKey = %q, want empty after gateway change", apiKey)
	}
}
