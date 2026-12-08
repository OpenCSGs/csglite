package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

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
