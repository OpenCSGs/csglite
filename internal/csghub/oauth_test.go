package csghub

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testOAuthMetadataJSON(issuer string) string {
	meta := OAuthMetadata{
		Issuer:                                     issuer,
		AuthorizationEndpoint:                      issuer + "/api/v1/oauth/authorize",
		TokenEndpoint:                              issuer + "/api/v1/oauth/token",
		RevocationEndpoint:                         issuer + "/api/v1/oauth/revoke",
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		TokenEndpointAuthMethodsSupported:          []string{"none"},
		AuthorizationResponseIssParameterSupported: true,
		ScopesSupported:                            []string{"*"},
	}
	b, _ := json.Marshal(meta)
	return string(b)
}

func TestGeneratePKCEAndState(t *testing.T) {
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE() error = %v", err)
	}
	if len(verifier) < 43 || len(challenge) != 43 {
		t.Fatalf("unexpected PKCE lengths: verifier=%d challenge=%d", len(verifier), len(challenge))
	}
	sum := sha256.Sum256([]byte(verifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != want {
		t.Fatalf("challenge = %q, want %q", challenge, want)
	}
	state, err := GenerateOAuthState()
	if err != nil || len(state) < 24 {
		t.Fatalf("GenerateOAuthState() = (%q, %v)", state, err)
	}
}

func TestDiscoverOAuthMetadataFallbackAndNotFound(t *testing.T) {
	t.Run("well-known 302 not-found falls back to /api/v1/oauth/metadata", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case oauthDiscoveryWellKnownPath:
				http.Redirect(w, r, "/errors/not-found", http.StatusFound)
			case oauthDiscoveryFallbackPath:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(testOAuthMetadataJSON(srv.URL)))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		meta, err := DiscoverOAuthMetadata(context.Background(), srv.Client(), srv.URL, "")
		if err != nil {
			t.Fatalf("DiscoverOAuthMetadata() error = %v", err)
		}
		if meta == nil || meta.Issuer != srv.URL {
			t.Fatalf("meta = %+v, want issuer %s", meta, srv.URL)
		}
	})

	t.Run("both not found returns nil without error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == oauthDiscoveryWellKnownPath {
				http.Redirect(w, r, "/errors/not-found", http.StatusFound)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		meta, err := DiscoverOAuthMetadata(context.Background(), srv.Client(), srv.URL, "")
		if err != nil || meta != nil {
			t.Fatalf("DiscoverOAuthMetadata() = (%+v, %v), want (nil, nil)", meta, err)
		}
	})

	t.Run("rejects mismatched issuer or cross-origin token endpoint", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			meta := OAuthMetadata{
				Issuer:                        srv.URL,
				AuthorizationEndpoint:         srv.URL + "/api/v1/oauth/authorize",
				TokenEndpoint:                 "https://evil.example.com/api/v1/oauth/token",
				RevocationEndpoint:            srv.URL + "/api/v1/oauth/revoke",
				CodeChallengeMethodsSupported: []string{"S256"},
				AuthorizationResponseIssParameterSupported: true,
			}
			_ = json.NewEncoder(w).Encode(meta)
		}))
		defer srv.Close()

		if _, err := DiscoverOAuthMetadata(context.Background(), srv.Client(), srv.URL, ""); err == nil {
			t.Fatal("expected validation error for cross-origin token endpoint")
		}
	})
}

func TestPreflightAuthorize(t *testing.T) {
	redirectURI := "http://127.0.0.1:11437/oauth/callback"

	t.Run("flow_token redirect marks OAuth ready", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://opencsg.com/oauth/authorize?flow_token=signed-flow-jwt", http.StatusFound)
		}))
		defer srv.Close()

		portalURL, ready, err := PreflightAuthorize(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/authorize?client_id=csglite", redirectURI, "https://opencsg.com")
		if err != nil || !ready || !strings.Contains(portalURL, "flow_token=signed-flow-jwt") {
			t.Fatalf("PreflightAuthorize() = (%q, %v, %v)", portalURL, ready, err)
		}
	})

	t.Run("error_code=invalid_client returns ready=false for seamless fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://opencsg.com/oauth/authorize?error_code=invalid_client", http.StatusFound)
		}))
		defer srv.Close()

		_, ready, err := PreflightAuthorize(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/authorize?client_id=csglite", redirectURI)
		if err != nil || ready {
			t.Fatalf("PreflightAuthorize() = (ready=%v, err=%v), want (false, nil)", ready, err)
		}
	})

	t.Run("redirect back to callback with error returns ready=false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, redirectURI+"?error=invalid_scope", http.StatusFound)
		}))
		defer srv.Close()

		_, ready, err := PreflightAuthorize(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/authorize?client_id=csglite", redirectURI)
		if err != nil || ready {
			t.Fatalf("PreflightAuthorize() = (ready=%v, err=%v), want (false, nil)", ready, err)
		}
	})
}

func TestExchangeRefreshRevokeAndClient401Retry(t *testing.T) {
	var refreshCalls atomic.Int32
	var apiCalls atomic.Int32
	var revoked atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/oauth/token":
			_ = r.ParseForm()
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				if r.Form.Get("code") != "code-1" || r.Form.Get("code_verifier") != "verifier-1" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(OAuthTokenResponse{
					AccessToken:  "at-1",
					TokenType:    "Bearer",
					ExpiresIn:    1800,
					RefreshToken: "csg_rt_1",
					Scope:        "*",
				})
			case "refresh_token":
				refreshCalls.Add(1)
				if r.Form.Get("refresh_token") == "csg_rt_revoked" {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
					return
				}
				_ = json.NewEncoder(w).Encode(OAuthTokenResponse{
					AccessToken:  "at-2",
					TokenType:    "Bearer",
					ExpiresIn:    1800,
					RefreshToken: "csg_rt_2",
					Scope:        "*",
				})
			}
		case "/api/v1/oauth/revoke":
			_ = r.ParseForm()
			if r.Form.Get("token") == "csg_rt_2" && r.Form.Get("token_type_hint") == "refresh_token" {
				revoked.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		case "/hf/api/whoami-v2":
			apiCalls.Add(1)
			if r.Header.Get("Authorization") == "Bearer at-1" {
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get("Authorization") == "Bearer at-2" {
				_, _ = w.Write([]byte(`{"name":"alice"}`))
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/v1/user/alice":
			if r.Header.Get("Authorization") != "Bearer at-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"data":{"username":"alice","uuid":"uuid-alice"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tok, err := ExchangeOAuthCode(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/token", "csglite", "code-1", "http://127.0.0.1:11437/oauth/callback", "verifier-1")
	if err != nil || tok.AccessToken != "at-1" || tok.RefreshToken != "csg_rt_1" {
		t.Fatalf("ExchangeOAuthCode() = (%+v, %v)", tok, err)
	}

	// Verify invalid_grant maps to ErrOAuthInvalidGrant.
	if _, err := RefreshOAuthToken(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/token", "csglite", "csg_rt_revoked"); !errors.Is(err, ErrOAuthInvalidGrant) {
		t.Fatalf("RefreshOAuthToken(revoked) error = %v, want ErrOAuthInvalidGrant", err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("protocol error must not be retried, got %d calls", refreshCalls.Load())
	}

	// Verify Client with TokenProvider automatically refreshes once on HTTP 401.
	current := "at-1"
	client := NewClientWithTokenProvider(srv.URL, func(ctx context.Context, rejected string) (string, error) {
		if rejected == "at-1" {
			refreshed, err := RefreshOAuthToken(ctx, srv.Client(), srv.URL+"/api/v1/oauth/token", "csglite", "csg_rt_1")
			if err != nil {
				return "", err
			}
			current = refreshed.AccessToken
		}
		return current, nil
	})
	user, err := client.GetCurrentUser(context.Background())
	if err != nil {
		t.Fatalf("GetCurrentUser() after 401 refresh failed: %v", err)
	}
	if user.Username != "alice" || user.UUID != "uuid-alice" {
		t.Fatalf("user = %+v, want alice/uuid-alice", user)
	}
	if apiCalls.Load() != 2 {
		t.Fatalf("whoami calls = %d, want 2 (initial 401 + single retry)", apiCalls.Load())
	}

	if err := RevokeOAuthToken(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/revoke", "csglite", "csg_rt_2", "refresh_token"); err != nil {
		t.Fatalf("RevokeOAuthToken() error = %v", err)
	}
	if !revoked.Load() {
		t.Fatal("expected revocation endpoint to receive refresh_token")
	}
}

func TestGetCurrentUserOAuthDoesNotFallbackToTokenURLPath(t *testing.T) {
	var tokenEndpointHit atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/token/") {
			tokenEndpointHit.Store(true)
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := NewClientWithTokenProvider(srv.URL, func(ctx context.Context, rejected string) (string, error) {
		return "secret-oauth-jwt", nil
	})
	if _, err := client.GetCurrentUser(context.Background()); err == nil {
		t.Fatal("expected GetCurrentUser() to fail when whoami-v2 returns 404")
	}
	if tokenEndpointHit.Load() {
		t.Fatal("OAuth client must never leak access_token into /api/v1/token/{token} URL path")
	}
}

func TestPreflightAuthorizeRejectsUntrustedRedirectOrigin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/oauth/authorize?flow_token=stolen", http.StatusFound)
	}))
	defer srv.Close()

	_, ready, err := PreflightAuthorize(context.Background(), srv.Client(), srv.URL+"/api/v1/oauth/authorize?client_id=csglite", "http://127.0.0.1:11437/oauth/callback", srv.URL)
	if err != nil {
		t.Fatalf("PreflightAuthorize() error = %v", err)
	}
	if ready {
		t.Fatal("expected PreflightAuthorize to reject redirect to untrusted external origin")
	}
}

func TestDownloadRawFileRefreshesOn401(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/models/org/demo/raw/config.json" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer expired-at" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer refreshed-at" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"msg":"OK","data":"{\"arch\":\"qwen\"}"}`))
	}))
	defer srv.Close()

	current := "expired-at"
	client := NewClientWithTokenProvider(srv.URL, func(ctx context.Context, rejected string) (string, error) {
		if rejected == "expired-at" {
			current = "refreshed-at"
		}
		return current, nil
	})
	dest := filepath.Join(t.TempDir(), "config.json")
	if err := client.DownloadFile(context.Background(), "org", "demo", "config.json", dest, false, 0, "", nil); err != nil {
		t.Fatalf("DownloadFile(raw) error = %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 requests (initial 401 + refreshed retry), got %d", calls.Load())
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != `{"arch":"qwen"}` {
		t.Fatalf("downloaded raw file = (%q, %v)", string(got), err)
	}
}
