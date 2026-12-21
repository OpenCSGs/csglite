package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/cloud"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

func TestCloudOAuthLoopbackLoginRefreshAndLogout(t *testing.T) {
	var (
		capturedRedirect string
		capturedState    string
		refreshCalls     atomic.Int32
		revokeCalled     atomic.Bool
		gwCalls          atomic.Int32
	)

	var hub *httptest.Server
	hub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(csghub.OAuthMetadata{
				Issuer:                                     hub.URL,
				AuthorizationEndpoint:                      hub.URL + "/api/v1/oauth/authorize",
				TokenEndpoint:                              hub.URL + "/api/v1/oauth/token",
				RevocationEndpoint:                         hub.URL + "/api/v1/oauth/revoke",
				ResponseTypesSupported:                     []string{"code"},
				GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
				CodeChallengeMethodsSupported:              []string{"S256"},
				TokenEndpointAuthMethodsSupported:          []string{"none"},
				AuthorizationResponseIssParameterSupported: true,
				ScopesSupported:                            []string{"*"},
			})
		case "/api/v1/oauth/authorize":
			if r.URL.Query().Get("client_id") != "csglite" || r.URL.Query().Get("code_challenge_method") != "S256" {
				http.Redirect(w, r, hub.URL+"/oauth/authorize?error_code=invalid_client", http.StatusFound)
				return
			}
			capturedRedirect = r.URL.Query().Get("redirect_uri")
			capturedState = r.URL.Query().Get("state")
			http.Redirect(w, r, hub.URL+"/oauth/authorize?flow_token=test-flow-jwt", http.StatusFound)
		case "/api/v1/oauth/token":
			_ = r.ParseForm()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				if r.Form.Get("code") != "auth-code-1" || r.Form.Get("redirect_uri") != capturedRedirect || len(r.Form.Get("code_verifier")) < 43 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(csghub.OAuthTokenResponse{
					AccessToken:  "oauth-at-1",
					TokenType:    "Bearer",
					ExpiresIn:    1800,
					RefreshToken: "csg_rt_1",
					Scope:        "*",
				})
			case "refresh_token":
				refreshCalls.Add(1)
				if r.Form.Get("refresh_token") != "csg_rt_1" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(csghub.OAuthTokenResponse{
					AccessToken:  "oauth-at-2",
					TokenType:    "Bearer",
					ExpiresIn:    1800,
					RefreshToken: "csg_rt_2",
					Scope:        "*",
				})
			}
		case "/api/v1/oauth/revoke":
			_ = r.ParseForm()
			if r.Form.Get("token") == "csg_rt_2" && r.Form.Get("token_type_hint") == "refresh_token" {
				revokeCalled.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		case "/hf/api/whoami-v2":
			if r.Header.Get("Authorization") == "Bearer oauth-at-1" || r.Header.Get("Authorization") == "Bearer oauth-at-2" {
				_, _ = w.Write([]byte(`{"name":"alice"}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/v1/user/alice":
			_, _ = w.Write([]byte(`{"data":{"username":"alice","uuid":"uuid-alice","nickname":"Alice"}}`))
		case "/aigateway/v1/models":
			gwCalls.Add(1)
			if r.Header.Get("Authorization") == "Bearer oauth-at-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") == "Bearer oauth-at-2" {
				_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen/test","task":"text-generation"}]}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = hub.URL
	s.cfg.AIGatewayURL = hub.URL + "/aigateway"
	s.cloud = cloud.NewService(s.cfg.AIGatewayURL)
	s.cloud.SetTokenProvider(func(ctx context.Context, rejected string) (string, error) {
		return s.cloudBearerToken(ctx, rejected)
	})

	// 1. Start loopback login: should upgrade to OAuth 2.1.
	startReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/cloud/auth/login", strings.NewReader(`{"callback_mode":"loopback"}`))
	startReq.RemoteAddr = "127.0.0.1:54321"
	startRec := httptest.NewRecorder()
	s.handleCloudBrowserLogin(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("start login status=%d body=%s", startRec.Code, startRec.Body.String())
	}
	var startResp struct {
		LoginURL string `json:"login_url"`
		AuthMode string `json:"auth_mode"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode start response: %v", err)
	}
	if startResp.AuthMode != "oauth" || !strings.Contains(startResp.LoginURL, "flow_token=test-flow-jwt") {
		t.Fatalf("unexpected start response: %+v", startResp)
	}
	if !strings.HasPrefix(capturedRedirect, "http://127.0.0.1:") || !strings.HasSuffix(capturedRedirect, "/oauth/callback") {
		t.Fatalf("unexpected loopback redirect_uri: %q", capturedRedirect)
	}

	// 2. Deliver OAuth callback with valid code, state, and iss to the temporary loopback server.
	cbURL, err := url.Parse(capturedRedirect)
	if err != nil {
		t.Fatalf("parse capturedRedirect: %v", err)
	}
	q := cbURL.Query()
	q.Set("code", "auth-code-1")
	q.Set("state", capturedState)
	q.Set("iss", hub.URL)
	cbURL.RawQuery = q.Encode()

	cbResp, err := http.Get(cbURL.String())
	if err != nil {
		t.Fatalf("GET callback error = %v", err)
	}
	_ = cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("callback status = %d, want 200", cbResp.StatusCode)
	}

	// 3. Verify status reports OAuth mode, authenticated user, and direct OAuth gateway access (no auto API Key created).
	status := s.cloudAuthStatus(context.Background())
	if status.AuthMode != "oauth" || !status.Authenticated || !status.HasToken || !status.HasAPIKey || status.APIKeySource != "oauth" {
		t.Fatalf("unexpected OAuth status: %+v", status)
	}
	if !s.hasCloudCredential() {
		t.Fatal("hasCloudCredential() should be true in OAuth mode")
	}
	if s.cfg.Token != "" || s.cfg.OpenCSGAPIKey != "" {
		t.Fatalf("config.json must not hold legacy token/apiKey in OAuth mode: token=%q apiKey=%q", s.cfg.Token, s.cfg.OpenCSGAPIKey)
	}

	// 4. Verify cloudAPIKey returns OAuth access_token directly without provisioning a key.
	key, err := s.cloudAPIKey(context.Background())
	if err != nil || key != "oauth-at-1" {
		t.Fatalf("cloudAPIKey() = (%q, %v), want oauth-at-1", key, err)
	}

	// 5. Verify cloud.Service refreshes on 401 and retries with oauth-at-2.
	models, err := s.cloud.RefreshChatModels(context.Background())
	if err != nil || len(models) != 1 {
		t.Fatalf("RefreshChatModels() after 401 refresh = (%d models, %v)", len(models), err)
	}
	if refreshCalls.Load() != 1 || gwCalls.Load() != 2 {
		t.Fatalf("expected 1 refresh and 2 gateway calls, got refresh=%d gw=%d", refreshCalls.Load(), gwCalls.Load())
	}

	// 6. Verify Edge CloudAuth returns stable user UUID accountID across token rotation.
	_, edgeTok, edgeAccount, err := (edgeHost{s}).CloudAuth(context.Background(), "")
	if err != nil || edgeTok != "oauth-at-2" || edgeAccount != "oauth:uuid-alice" {
		t.Fatalf("edge CloudAuth() = (tok=%q, account=%q, err=%v)", edgeTok, edgeAccount, err)
	}

	// 7. Verify logout revokes refresh_token and clears local OAuth session.
	delReq := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1:11435/api/cloud/auth/token", nil)
	delRec := httptest.NewRecorder()
	s.handleCloudAuthTokenDelete(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("logout status = %d: %s", delRec.Code, delRec.Body.String())
	}
	if !revokeCalled.Load() {
		t.Fatal("expected logout to call /api/v1/oauth/revoke")
	}
	if s.hasActiveOAuthSession() || s.hasCloudCredential() {
		t.Fatal("expected OAuth session and credentials to be cleared after logout")
	}
}

func TestCloudOAuthFallbackWhenClientNotEnabled(t *testing.T) {
	var hub *httptest.Server
	hub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(csghub.OAuthMetadata{
				Issuer:                        hub.URL,
				AuthorizationEndpoint:         hub.URL + "/api/v1/oauth/authorize",
				TokenEndpoint:                 hub.URL + "/api/v1/oauth/token",
				RevocationEndpoint:            hub.URL + "/api/v1/oauth/revoke",
				CodeChallengeMethodsSupported: []string{"S256"},
				AuthorizationResponseIssParameterSupported: true,
			})
		case "/api/v1/oauth/authorize":
			// Server has OAuth deployed, but csglite client is not yet enabled.
			http.Redirect(w, r, hub.URL+"/oauth/authorize?error_code=invalid_client", http.StatusFound)
		case "/login":
			http.Redirect(w, r, "https://iam.example.test/authorize?client_id=legacy&state=casdoor", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	resetCommunityLoginCache()
	t.Cleanup(resetCommunityLoginCache)

	s := newTestServer(t)
	s.cfg.ServerURL = hub.URL

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/cloud/auth/login", strings.NewReader(`{"callback_mode":"loopback"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	s.handleCloudBrowserLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		LoginURL string `json:"login_url"`
		AuthMode string `json:"auth_mode"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.AuthMode != "token" || !strings.Contains(resp.LoginURL, "state=lite") {
		t.Fatalf("expected seamless fallback to legacy state=lite SSO, got %+v", resp)
	}
}

func TestCloudOAuthCallbackRejectsInvalidIssuer(t *testing.T) {
	s := newTestServer(t)
	s.cfg.ServerURL = "https://hub.example.com"
	s.oauthAttempts = map[string]*pendingOAuthAttempt{
		"valid-state-123456": {
			state:    "valid-state-123456",
			platform: s.cfg.ServerURL,
			issuer:   "https://hub.example.com",
			expires:  time.Now().Add(5 * time.Minute),
			revision: s.cloudLoginRevision,
		},
	}

	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:11437/oauth/callback?code=abc&state=valid-state-123456&iss=https://evil.example.com", nil)
	rec := httptest.NewRecorder()
	s.handleOAuthCallback(rec, req)
	if !strings.Contains(rec.Body.String(), "invalid_issuer") {
		t.Fatalf("expected invalid_issuer error page, got %s", rec.Body.String())
	}
}

func TestCloudOAuthRejectsLoopbackModeFromRemoteCaller(t *testing.T) {
	s := newTestServer(t)
	s.cfg.DesktopMode = false

	req := httptest.NewRequest(http.MethodPost, "http://192.168.1.10:11435/api/cloud/auth/login", strings.NewReader(`{"callback_mode":"loopback"}`))
	req.RemoteAddr = "192.168.1.50:54321"
	rec := httptest.NewRecorder()
	s.handleCloudBrowserLogin(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("remote loopback callback_mode status = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	if len(s.oauthAttempts) != 0 {
		t.Fatalf("remote caller must not create pending OAuth attempts, got %d", len(s.oauthAttempts))
	}

	badReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/cloud/auth/login", strings.NewReader(`{"callback_mode":"invalid"}`))
	badRec := httptest.NewRecorder()
	s.handleCloudBrowserLogin(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported callback_mode status = %d, want 400", badRec.Code)
	}
}

func TestCloudAuthReloadPreservesEnvOverrides(t *testing.T) {
	s := newTestServer(t)
	s.cfg.Token = "stale-in-memory-pat"
	diskCfg := *s.cfg
	diskCfg.ServerURL = ""
	diskCfg.AIGatewayURL = ""
	diskCfg.Token = ""
	if err := config.Save(&diskCfg); err != nil {
		t.Fatalf("config.Save() error = %v", err)
	}

	t.Setenv(config.EnvServerURL, "https://env-override.example.com")
	t.Setenv(config.EnvAIGatewayURL, "https://gw-override.example.com")

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/cloud/auth/reload", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	s.handleCloudAuthReload(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reload status = %d: %s", rec.Code, rec.Body.String())
	}
	if s.cfg.Token != "" {
		t.Fatalf("reload must pick up cleared token from disk, got %q", s.cfg.Token)
	}
	if s.cfg.ServerURL != "https://env-override.example.com" || s.cfg.AIGatewayURL != "https://gw-override.example.com" {
		t.Fatalf("reload clobbered env defaults: server=%q gw=%q", s.cfg.ServerURL, s.cfg.AIGatewayURL)
	}
}

func TestSettingsUpdateValidationFailurePreservesOAuthSession(t *testing.T) {
	var revokeCalled atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/oauth/revoke" {
			revokeCalled.Store(true)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer hub.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = hub.URL
	session := &config.OAuthSession{
		ID:                 "sess-preserve",
		ServerURL:          hub.URL,
		Issuer:             hub.URL,
		ClientID:           "csglite",
		TokenEndpoint:      hub.URL + "/api/v1/oauth/token",
		RevocationEndpoint: hub.URL + "/api/v1/oauth/revoke",
		AccessToken:        "at-live",
		RefreshToken:       "rt-live",
		ExpiresAt:          time.Now().Add(30 * time.Minute),
	}
	if err := s.cloudAuth.SaveSession(context.Background(), session); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}

	// Changing server_url alongside an invalid marketplace_model_source fails
	// with 400 and must NOT revoke or delete the active OAuth session.
	body := `{"server_url":"https://other.example.com","marketplace_model_source":"not-a-source"}`
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/settings", strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.handleSettingsUpdate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rec.Code, rec.Body.String())
	}
	if revokeCalled.Load() {
		t.Fatal("failed settings update must not revoke active OAuth session")
	}
	stored, err := s.cloudAuth.Store().Load()
	if err != nil || stored == nil || stored.ID != "sess-preserve" {
		t.Fatalf("failed settings update must preserve cloud_oauth.json, got (%+v, %v)", stored, err)
	}
}

func TestServerShutdownClosesPendingOAuthListener(t *testing.T) {
	var hub *httptest.Server
	hub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(csghub.OAuthMetadata{
				Issuer:                        hub.URL,
				AuthorizationEndpoint:         hub.URL + "/api/v1/oauth/authorize",
				TokenEndpoint:                 hub.URL + "/api/v1/oauth/token",
				RevocationEndpoint:            hub.URL + "/api/v1/oauth/revoke",
				CodeChallengeMethodsSupported: []string{"S256"},
				AuthorizationResponseIssParameterSupported: true,
			})
		case "/api/v1/oauth/authorize":
			http.Redirect(w, r, hub.URL+"/oauth/authorize?flow_token=shut-flow", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	s := newTestServer(t)
	s.cfg.ServerURL = hub.URL
	s.http = &http.Server{}

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435/api/cloud/auth/login", strings.NewReader(`{"callback_mode":"loopback"}`))
	req.RemoteAddr = "127.0.0.1:54321"
	rec := httptest.NewRecorder()
	s.handleCloudBrowserLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(s.oauthAttempts) != 1 {
		t.Fatalf("expected 1 pending OAuth attempt, got %d", len(s.oauthAttempts))
	}

	if err := s.shutdownHTTPServers(context.Background()); err != nil {
		t.Fatalf("shutdownHTTPServers() error = %v", err)
	}
	if len(s.oauthAttempts) != 0 {
		t.Fatalf("expected pending OAuth attempts to be cleared on shutdown, got %d", len(s.oauthAttempts))
	}
}

func TestCloudAuthRejectsCrossOriginRequests(t *testing.T) {
	s := newTestServer(t)
	s.cfg.DesktopMode = false
	handler := s.routes()

	for _, tc := range []struct {
		path string
		body string
	}{
		{path: "/api/cloud/auth/login", body: `{"callback_mode":"loopback"}`},
		{path: "/api/cloud/auth/reload", body: ""},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:11435"+tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Origin", "https://evil.example")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s cross-origin status = %d, want 403: %s", tc.path, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s cross-origin response must not emit Access-Control-Allow-Origin, got %q", tc.path, got)
		}
	}
}
