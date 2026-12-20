package cloudauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

func makeTestJWT(sid, iss string) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"at+jwt"}`))
	payloadBytes, _ := json.Marshal(map[string]any{"sid": sid, "iss": iss, "sub": "user-1"})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	return hdr + "." + payload + ".sig"
}

func TestManagerConcurrentRefreshDeduplicationAndCAS(t *testing.T) {
	var refreshCalls atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/oauth/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		call := refreshCalls.Add(1)
		time.Sleep(30 * time.Millisecond)
		if r.Form.Get("refresh_token") != "csg_rt_1" {
			t.Errorf("unexpected refresh_token %q on call %d", r.Form.Get("refresh_token"), call)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(csghub.OAuthTokenResponse{
			AccessToken:  makeTestJWT("sid-1", srv.URL),
			TokenType:    "Bearer",
			ExpiresIn:    1800,
			RefreshToken: "csg_rt_2",
			Scope:        "*",
		})
	}))
	defer srv.Close()

	store := config.NewOAuthStore(t.TempDir())
	mgr := NewManager(store, srv.Client())

	initial := &config.OAuthSession{
		ID:                 "grant-1",
		ServerURL:          srv.URL,
		Issuer:             srv.URL,
		ClientID:           "csglite",
		TokenEndpoint:      srv.URL + "/api/v1/oauth/token",
		RevocationEndpoint: srv.URL + "/api/v1/oauth/revoke",
		AccessToken:        makeTestJWT("sid-1", srv.URL),
		RefreshToken:       "csg_rt_1",
		ExpiresAt:          time.Now().UTC().Add(10 * time.Second), // within 60s refresh-ahead window
		UserUUID:           "user-1",
	}
	if err := mgr.SaveSession(context.Background(), initial); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}

	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := 0; i < len(tokens); i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tok, err := mgr.BearerToken(context.Background(), srv.URL, "", "")
			if err != nil {
				t.Errorf("BearerToken() error = %v", err)
				return
			}
			tokens[idx] = tok
		}(i)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refresh calls = %d, want 1 (deduplicated)", got)
	}
	loaded, err := store.Load()
	if err != nil || loaded == nil || loaded.RefreshToken != "csg_rt_2" {
		t.Fatalf("persisted session = (%+v, %v), want csg_rt_2", loaded, err)
	}
	for i, tok := range tokens {
		if tok != loaded.AccessToken {
			t.Fatalf("goroutine %d got token %q, want %q", i, tok, loaded.AccessToken)
		}
	}
}

func TestManagerInvalidGrantClearsSessionWhileTransientErrorPreservesIt(t *testing.T) {
	mode := "transient"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "transient" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()

	store := config.NewOAuthStore(t.TempDir())
	mgr := NewManager(store, srv.Client())
	var expiredCalled atomic.Bool
	mgr.SetOnSessionExpired(func() { expiredCalled.Store(true) })

	session := &config.OAuthSession{
		ID:                 "grant-1",
		ServerURL:          srv.URL,
		Issuer:             srv.URL,
		ClientID:           "csglite",
		TokenEndpoint:      srv.URL + "/api/v1/oauth/token",
		RevocationEndpoint: srv.URL + "/api/v1/oauth/revoke",
		AccessToken:        "at-old",
		RefreshToken:       "csg_rt_1",
		ExpiresAt:          time.Now().UTC().Add(-1 * time.Minute),
	}
	if err := mgr.SaveSession(context.Background(), session); err != nil {
		t.Fatalf("SaveSession() error = %v", err)
	}

	// Transient 503 must preserve cloud_oauth.json.
	if _, err := mgr.BearerToken(context.Background(), srv.URL, "", ""); err == nil {
		t.Fatal("expected error on 503")
	}
	if stillThere, err := store.Load(); err != nil || stillThere == nil {
		t.Fatalf("transient error must not delete session: (%+v, %v)", stillThere, err)
	}
	if expiredCalled.Load() {
		t.Fatal("onSessionExpired must not fire on transient 503")
	}

	// 400 invalid_grant must delete cloud_oauth.json and trigger callback.
	mode = "invalid_grant"
	if _, err := mgr.BearerToken(context.Background(), srv.URL, "", ""); !errors.Is(err, csghub.ErrOAuthInvalidGrant) {
		t.Fatalf("error = %v, want ErrOAuthInvalidGrant", err)
	}
	if after, err := store.Load(); err != nil || after != nil {
		t.Fatalf("invalid_grant must delete session: (%+v, %v)", after, err)
	}
	if !expiredCalled.Load() {
		t.Fatal("expected onSessionExpired callback on invalid_grant")
	}
}

func TestManagerCallerCancelDoesNotLoseRotatedRefreshToken(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_ = json.NewEncoder(w).Encode(csghub.OAuthTokenResponse{
			AccessToken:  "at-rotated",
			TokenType:    "Bearer",
			ExpiresIn:    1800,
			RefreshToken: "csg_rt_rotated",
			Scope:        "*",
		})
	}))
	defer srv.Close()

	store := config.NewOAuthStore(t.TempDir())
	mgr := NewManager(store, srv.Client())
	_ = mgr.SaveSession(context.Background(), &config.OAuthSession{
		ID:                 "grant-1",
		ServerURL:          srv.URL,
		Issuer:             srv.URL,
		ClientID:           "csglite",
		TokenEndpoint:      srv.URL + "/api/v1/oauth/token",
		RevocationEndpoint: srv.URL + "/api/v1/oauth/revoke",
		AccessToken:        "at-1",
		RefreshToken:       "csg_rt_1",
		ExpiresAt:          time.Now().UTC().Add(-1 * time.Minute),
	})

	reqCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.BearerToken(reqCtx, srv.URL, "", "")
		errCh <- err
	}()

	<-started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	close(release)

	// Wait for the background rotation to persist under the lock.
	lock, err := store.LockRefresh(context.Background())
	if err != nil {
		t.Fatalf("LockRefresh() error = %v", err)
	}
	_ = lock.Close()

	loaded, err := store.Load()
	if err != nil || loaded == nil || loaded.RefreshToken != "csg_rt_rotated" {
		t.Fatalf("rotated token was lost on caller cancel: (%+v, %v)", loaded, err)
	}
}

func TestManagerRejectsCrossLoginRetry(t *testing.T) {
	store := config.NewOAuthStore(t.TempDir())
	mgr := NewManager(store, nil)
	issuer := "https://hub.example.com"
	_ = mgr.SaveSession(context.Background(), &config.OAuthSession{
		ID:                 "grant-new",
		ServerURL:          issuer,
		Issuer:             issuer,
		ClientID:           "csglite",
		TokenEndpoint:      issuer + "/api/v1/oauth/token",
		RevocationEndpoint: issuer + "/api/v1/oauth/revoke",
		AccessToken:        makeTestJWT("sid-new", issuer),
		RefreshToken:       "csg_rt_new",
		ExpiresAt:          time.Now().UTC().Add(20 * time.Minute),
	})

	// A 401 retry carrying an older login's sid must not receive the new login's token.
	tok, err := mgr.BearerToken(context.Background(), issuer, "", makeTestJWT("sid-old", issuer))
	if err != nil || tok != "" {
		t.Fatalf("cross-login retry returned (%q, %v), want empty", tok, err)
	}
}

func TestNewRetryHTTPClientReplaysOnceOn401(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if r.Header.Get("Authorization") == "Bearer at-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") == "Bearer at-2" && n == 2 {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	client := NewRetryHTTPClient(srv.Client(), func(ctx context.Context, rejected string) (string, error) {
		if rejected == "at-1" {
			return "at-2", nil
		}
		return "", nil
	})

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer at-1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || attempts.Load() != 2 {
		t.Fatalf("status=%d attempts=%d, want 200 and 2", resp.StatusCode, attempts.Load())
	}
}
