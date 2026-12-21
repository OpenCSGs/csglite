package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

func TestCLIOAuthLoginAndLogout(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.Reset()
	t.Cleanup(config.Reset)

	var (
		capturedRedirect string
		capturedState    string
		revokeCalled     atomic.Bool
	)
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
			capturedRedirect = r.URL.Query().Get("redirect_uri")
			capturedState = r.URL.Query().Get("state")
			http.Redirect(w, r, hub.URL+"/oauth/authorize?flow_token=cli-flow", http.StatusFound)
		case "/api/v1/oauth/token":
			_ = r.ParseForm()
			if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "cli-code" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(csghub.OAuthTokenResponse{
				AccessToken:  "cli-at-1",
				TokenType:    "Bearer",
				ExpiresIn:    1800,
				RefreshToken: "csg_rt_cli_1",
				Scope:        "*",
			})
		case "/api/v1/oauth/revoke":
			_ = r.ParseForm()
			if r.Form.Get("token") == "csg_rt_cli_1" && r.Form.Get("token_type_hint") == "refresh_token" {
				revokeCalled.Store(true)
			}
			w.WriteHeader(http.StatusOK)
		case "/hf/api/whoami-v2":
			if r.Header.Get("Authorization") != "Bearer cli-at-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"name":"bob"}`))
		case "/api/v1/user/bob":
			_, _ = w.Write([]byte(`{"data":{"username":"bob","uuid":"uuid-bob"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	cfg.ServerURL = hub.URL
	cfg.ListenAddr = "127.0.0.1:1" // unreachable so no live server interferes
	cfg.Token = "old-pat"
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save() error = %v", err)
	}

	origOpen := openBrowserFunc
	origInteractive := isInteractiveInput
	t.Cleanup(func() {
		openBrowserFunc = origOpen
		isInteractiveInput = origInteractive
	})
	isInteractiveInput = func(*os.File) bool { return true }
	openBrowserFunc = func(rawURL string) error {
		go func() {
			u, parseErr := url.Parse(capturedRedirect)
			if parseErr != nil {
				return
			}
			// First send a stray callback with a mismatched state; CLI must
			// reject it (400) and keep waiting for the legitimate callback.
			badURL := *u
			badQ := badURL.Query()
			badQ.Set("code", "stray-code")
			badQ.Set("state", "wrong-state")
			badQ.Set("iss", hub.URL)
			badURL.RawQuery = badQ.Encode()
			if badResp, badErr := http.Get(badURL.String()); badErr == nil {
				_ = badResp.Body.Close()
			}

			q := u.Query()
			q.Set("code", "cli-code")
			q.Set("state", capturedState)
			q.Set("iss", hub.URL)
			u.RawQuery = q.Encode()
			resp, getErr := http.Get(u.String())
			if getErr == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}

	loginCmd := newLoginCmd()
	loginCmd.SetContext(context.Background())
	if err := loginCmd.Execute(); err != nil {
		t.Fatalf("login Execute() error = %v", err)
	}

	if !cloudauth.HasActiveOAuthSession(cfg) {
		t.Fatal("expected active OAuth session after CLI login")
	}
	if cfg.Token != "" {
		t.Fatalf("expected legacy PAT to be cleared, got %q", cfg.Token)
	}
	if got := displayCloudAuthToken(cfg); got != "(oauth session)" {
		t.Fatalf("displayCloudAuthToken() = %q, want (oauth session)", got)
	}
	showOut := captureCLIStdout(t, func() {
		if showErr := runConfigShow(nil, nil); showErr != nil {
			t.Fatalf("runConfigShow() error = %v", showErr)
		}
	})
	if !strings.Contains(showOut, "auth_mode:       oauth") || !strings.Contains(showOut, "token:           (oauth session)") || strings.Contains(showOut, "cli-at-1") || strings.Contains(showOut, "csg_rt_cli_1") {
		t.Fatalf("unexpected config show output in OAuth mode: %q", showOut)
	}

	logoutCmd := newLogoutCmd()
	logoutCmd.SetContext(context.Background())
	if err := logoutCmd.Execute(); err != nil {
		t.Fatalf("logout Execute() error = %v", err)
	}
	if !revokeCalled.Load() {
		t.Fatal("expected CLI logout to call OAuth revocation endpoint")
	}
	if cloudauth.HasActiveOAuthSession(cfg) {
		t.Fatal("expected OAuth session to be removed after CLI logout")
	}
}

func TestCLILoginTokenFlagReplacesOAuthSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.Reset()
	t.Cleanup(config.Reset)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load() error = %v", err)
	}
	cfg.ServerURL = "https://hub.example.com"
	cfg.ListenAddr = "127.0.0.1:1"
	if err := config.Save(cfg); err != nil {
		t.Fatalf("config.Save() error = %v", err)
	}

	loginCmd := newLoginCmd()
	loginCmd.SetArgs([]string{"--token", "manual-pat-123"})
	if err := loginCmd.Execute(); err != nil {
		t.Fatalf("login --token error = %v", err)
	}
	if cfg.Token != "manual-pat-123" {
		t.Fatalf("cfg.Token = %q, want manual-pat-123", cfg.Token)
	}
}
