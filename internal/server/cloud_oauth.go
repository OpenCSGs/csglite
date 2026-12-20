package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

const (
	oauthLoginTTL         = 15 * time.Minute
	maxPendingOAuthLogins = 32
)

type pendingOAuthAttempt struct {
	state       string
	platform    string
	clientID    string
	issuer      string
	tokenURL    string
	revokeURL   string
	redirectURI string
	verifier    string
	expires     time.Time
	revision    uint64
	cleanup     func()
	expireTimer *time.Timer
}

func (a *pendingOAuthAttempt) closeListener() {
	if a == nil {
		return
	}
	if a.expireTimer != nil {
		a.expireTimer.Stop()
		a.expireTimer = nil
	}
	if a.cleanup != nil {
		fn := a.cleanup
		a.cleanup = nil
		fn()
	}
}

func (s *Server) clearPendingOAuthAttemptsLocked() {
	for k, attempt := range s.oauthAttempts {
		attempt.closeListener()
		delete(s.oauthAttempts, k)
	}
}

func (s *Server) hasActiveOAuthSession() bool {
	if s == nil || s.cfg == nil || s.cloudAuth == nil {
		return false
	}
	serverURL, token, _, _ := s.cloudCredentialsSnapshot()
	_, ok := s.cloudAuth.ActiveSession(serverURL, token)
	return ok
}

func (s *Server) activeOAuthSession() (*config.OAuthSession, bool) {
	if s == nil || s.cfg == nil || s.cloudAuth == nil {
		return nil, false
	}
	serverURL, token, _, _ := s.cloudCredentialsSnapshot()
	return s.cloudAuth.ActiveSession(serverURL, token)
}

func (s *Server) cloudBearerToken(ctx context.Context, rejected string) (string, error) {
	if s == nil || s.cfg == nil {
		return "", nil
	}
	serverURL, token, _, _ := s.cloudCredentialsSnapshot()
	if token != "" {
		if strings.TrimSpace(rejected) != "" {
			return "", nil
		}
		return token, nil
	}
	if s.cloudAuth == nil {
		return "", nil
	}
	return s.cloudAuth.BearerToken(ctx, serverURL, "", rejected)
}

func (s *Server) newCSGHubClient() *csghub.Client {
	serverURL, token, _, _ := s.cloudCredentialsSnapshot()
	if token != "" || s.cloudAuth == nil {
		return csghub.NewClient(serverURL, token)
	}
	return csghub.NewClientWithTokenProvider(serverURL, func(ctx context.Context, rejected string) (string, error) {
		return s.cloudBearerToken(ctx, rejected)
	})
}

func (s *Server) cloudInferenceRetryToken(ctx context.Context, rejected string) (string, error) {
	// Never override a manually saved API Key with an OAuth access token.
	_, _, manualKey, _ := s.cloudCredentialsSnapshot()
	if manualKey != "" {
		return "", nil
	}
	return s.cloudBearerToken(ctx, rejected)
}

func (s *Server) cloudInferenceHTTPClient() *http.Client {
	return cloudauth.NewRetryHTTPClient(&http.Client{Timeout: 0}, s.cloudInferenceRetryToken)
}

func (s *Server) revokeAndClearOAuthBestEffort(ctx context.Context) {
	if s == nil || s.cloudAuth == nil {
		return
	}
	if err := s.cloudAuth.RevokeAndDelete(ctx); err != nil {
		log.Printf("cloud oauth: clearing stored session: %v", err)
	}
}

// startOAuthLoopbackLogin probes whether platform has OAuth 2.1 enabled for
// the configured client_id and loopback callback. When ready, it records a
// one-use PKCE login attempt and returns the validated Portal consent URL.
// When OAuth is not deployed or the client is not registered/enabled, it
// returns (ready=false, err=nil) so the caller seamlessly falls back to legacy
// Casdoor SSO.
func (s *Server) startOAuthLoopbackLogin(ctx context.Context, platform string, revision uint64) (loginURL string, ready bool, err error) {
	if s == nil || s.cloudAuth == nil {
		return "", false, nil
	}
	normalizedPlatform := config.NormalizeOAuthServerURL(platform)
	displayURL := cloudDisplayURL(normalizedPlatform)
	meta, err := csghub.DiscoverOAuthMetadata(ctx, s.oauthHTTPClient, normalizedPlatform, displayURL)
	if err != nil || meta == nil {
		return "", false, nil
	}

	callbackAddr, cleanupListener, err := s.ensureOAuthLoopbackCallback()
	if err != nil {
		return "", false, nil
	}
	redirectURI := "http://" + callbackAddr + csghub.OAuthCallbackPath

	verifier, challenge, err := csghub.GeneratePKCE()
	if err != nil {
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, err
	}
	state, err := csghub.GenerateOAuthState()
	if err != nil {
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, err
	}

	clientID := config.EffectiveOAuthClientID()
	authorizeURL, err := csghub.BuildAuthorizeURL(meta, clientID, redirectURI, challenge, state, "*")
	if err != nil {
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, nil
	}

	portalURL, ok, err := csghub.PreflightAuthorize(ctx, s.oauthHTTPClient, authorizeURL, redirectURI, meta.Issuer, displayURL)
	if err != nil || !ok {
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, nil
	}

	now := time.Now()
	s.cloudLoginMu.Lock()
	if platform != s.cfg.ServerURL || revision != s.cloudLoginRevision {
		s.cloudLoginMu.Unlock()
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, errors.New("community changed while starting browser login")
	}
	if s.oauthAttempts == nil {
		s.oauthAttempts = make(map[string]*pendingOAuthAttempt)
	}
	for key, attempt := range s.oauthAttempts {
		if now.After(attempt.expires) {
			attempt.closeListener()
			delete(s.oauthAttempts, key)
		}
	}
	if len(s.oauthAttempts) >= maxPendingOAuthLogins {
		s.cloudLoginMu.Unlock()
		if cleanupListener != nil {
			cleanupListener()
		}
		return "", false, errors.New("too many pending browser logins")
	}
	attempt := &pendingOAuthAttempt{
		state:       state,
		platform:    platform,
		clientID:    clientID,
		issuer:      meta.Issuer,
		tokenURL:    meta.TokenEndpoint,
		revokeURL:   meta.RevocationEndpoint,
		redirectURI: redirectURI,
		verifier:    verifier,
		expires:     now.Add(oauthLoginTTL),
		revision:    revision,
		cleanup:     cleanupListener,
	}
	if cleanupListener != nil {
		attempt.expireTimer = time.AfterFunc(oauthLoginTTL+5*time.Second, func() {
			s.cloudLoginMu.Lock()
			if cur, exists := s.oauthAttempts[state]; exists && cur == attempt {
				delete(s.oauthAttempts, state)
				cur.closeListener()
			}
			s.cloudLoginMu.Unlock()
		})
	}
	s.oauthAttempts[state] = attempt
	s.cloudLoginMu.Unlock()

	return portalURL, true, nil
}

func (s *Server) ensureOAuthLoopbackCallback() (addr string, cleanup func(), err error) {
	s.cloudLoginMu.Lock()
	bound := strings.TrimSpace(s.authCallbackBoundAddr)
	s.cloudLoginMu.Unlock()
	if bound != "" {
		return bound, nil, nil
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+csghub.OAuthCallbackPath, s.handleOAuthCallback)
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("cloud oauth temporary callback server stopped: %v", serveErr)
		}
	}()
	return ln.Addr().String(), func() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}()
	}, nil
}

// handleOAuthCallback completes an OAuth 2.1 authorization code + PKCE grant on
// the dedicated loopback /oauth/callback path.
func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	if state == "" || len(q["state"]) != 1 {
		writeCloudAuthCallbackPage(w, false, "invalid_state")
		return
	}

	s.cloudLoginMu.Lock()
	attempt, exists := s.oauthAttempts[state]
	if exists {
		// Consume immediately before token exchange so a duplicate callback can
		// never replay the one-time authorization code and trigger revocation.
		delete(s.oauthAttempts, state)
	}
	valid := exists &&
		secureTokenEqual(state, attempt.state) &&
		time.Now().Before(attempt.expires) &&
		attempt.platform == s.cfg.ServerURL &&
		attempt.revision == s.cloudLoginRevision
	s.cloudLoginMu.Unlock()

	if attempt != nil {
		defer attempt.closeListener()
	}
	if !valid {
		writeCloudAuthCallbackPage(w, false, "invalid_state")
		return
	}

	// RFC 9207 mix-up protection: iss must match the discovered issuer.
	if len(q["iss"]) != 1 || q.Get("iss") != attempt.issuer {
		writeCloudAuthCallbackPage(w, false, "invalid_issuer")
		return
	}
	if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
		writeCloudAuthCallbackPage(w, false, sanitizeCallbackErrorCode(errCode))
		return
	}
	code := strings.TrimSpace(q.Get("code"))
	if len(q["code"]) != 1 || code == "" {
		writeCloudAuthCallbackPage(w, false, "missing_code")
		return
	}

	tok, err := csghub.ExchangeOAuthCode(r.Context(), s.oauthHTTPClient, attempt.tokenURL, attempt.clientID, code, attempt.redirectURI, attempt.verifier)
	if err != nil {
		log.Printf("cloud oauth callback: code exchange failed (client_id=%s): %v", attempt.clientID, err)
		writeCloudAuthCallbackPage(w, false, "token_exchange_failed")
		return
	}

	now := time.Now().UTC()
	session := &config.OAuthSession{
		ID:                 uuid.NewString(),
		ServerURL:          config.NormalizeOAuthServerURL(attempt.platform),
		Issuer:             attempt.issuer,
		ClientID:           attempt.clientID,
		TokenEndpoint:      attempt.tokenURL,
		RevocationEndpoint: attempt.revokeURL,
		AccessToken:        tok.AccessToken,
		RefreshToken:       tok.RefreshToken,
		ExpiresAt:          now.Add(time.Duration(tok.ExpiresIn) * time.Second),
		Scope:              strings.TrimSpace(tok.Scope),
		UpdatedAt:          now,
	}

	verifyClient := csghub.NewClient(config.NormalizeOAuthServerURL(attempt.platform), tok.AccessToken)
	user, err := verifyClient.GetCurrentUser(r.Context())
	if err != nil || user == nil || strings.TrimSpace(user.Username) == "" {
		s.cloudAuth.RevokeSessionBestEffort(r.Context(), session)
		writeCloudAuthCallbackPage(w, false, "login_failed")
		return
	}
	session.UserUUID = strings.TrimSpace(user.UUID)
	session.Username = strings.TrimSpace(user.Username)

	s.cloudLoginMu.Lock()
	if attempt.platform != s.cfg.ServerURL || attempt.revision != s.cloudLoginRevision {
		s.cloudLoginMu.Unlock()
		s.cloudAuth.RevokeSessionBestEffort(r.Context(), session)
		writeCloudAuthCallbackPage(w, false, "login_cancelled")
		return
	}
	prevOAuth, err := s.saveOAuthSessionLocked(r.Context(), session)
	if err != nil {
		s.cloudLoginMu.Unlock()
		s.cloudAuth.RevokeSessionBestEffort(r.Context(), session)
		log.Printf("cloud oauth callback: saving session: %v", err)
		writeCloudAuthCallbackPage(w, false, "save_failed")
		return
	}
	s.cloudLoginMu.Unlock()
	if prevOAuth != nil && !prevOAuth.SameGrant(*session) {
		s.cloudAuth.RevokeSessionBestEffort(r.Context(), prevOAuth)
	}

	writeCloudAuthCallbackPage(w, true, "")
}

func (s *Server) saveOAuthSessionLocked(ctx context.Context, session *config.OAuthSession) (*config.OAuthSession, error) {
	prev, err := s.cloudAuth.SaveSessionReturningPrevious(ctx, session)
	if err != nil {
		return nil, err
	}
	previousToken, previousAPIKey := s.cfg.Token, s.cfg.OpenCSGAPIKey
	s.cfg.Token = ""
	// A new account session must not inherit an older manual gateway key.
	s.cfg.OpenCSGAPIKey = ""
	if err := config.Save(s.cfg); err != nil {
		s.cfg.Token, s.cfg.OpenCSGAPIKey = previousToken, previousAPIKey
		if prev != nil {
			_, _ = s.cloudAuth.SaveSessionReturningPrevious(ctx, prev)
		} else {
			_, _ = s.cloudAuth.DeleteSession(ctx)
		}
		return nil, err
	}
	s.cloudLoginRevision++
	clear(s.cloudLoginAttempts)
	s.clearPendingOAuthAttemptsLocked()
	s.refreshCloudCredentialsWithToken("")
	go s.reportLicenseActivation(s.engineLoadContext())
	return prev, nil
}

// handleCloudAuthReload reloads cloud credentials from disk after a CLI login
// or config update without accepting credentials over the HTTP body.
func (s *Server) handleCloudAuthReload(w http.ResponseWriter, r *http.Request) {
	if requestIsCrossOrigin(r) {
		writeError(w, http.StatusForbidden, "cloud auth reload is not available to cross-origin callers")
		return
	}
	if !isLoopbackRequest(r) {
		if authenticated, _ := r.Context().Value(publicAdminContextKey{}).(bool); !authenticated {
			writeError(w, http.StatusForbidden, "cloud auth reload is limited to local or authenticated admin requests")
			return
		}
	}
	cfgPath, err := config.ConfigPath()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "resolving config path: "+err.Error())
		return
	}
	var diskCfg config.Config
	data, readErr := os.ReadFile(cfgPath)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		writeError(w, http.StatusInternalServerError, "reading config: "+readErr.Error())
		return
	}
	if readErr == nil && len(strings.TrimSpace(string(data))) > 0 {
		if unmarshalErr := json.Unmarshal(data, &diskCfg); unmarshalErr != nil {
			writeError(w, http.StatusInternalServerError, "parsing config: "+unmarshalErr.Error())
			return
		}
	}
	config.ApplyEnvironmentDefaults(&diskCfg)
	if strings.TrimSpace(diskCfg.ServerURL) == "" {
		diskCfg.ServerURL = config.DefaultServerURL
	}

	s.cloudLoginMu.Lock()
	s.cfg.ServerURL = strings.TrimSpace(diskCfg.ServerURL)
	s.cfg.AIGatewayURL = strings.TrimSpace(diskCfg.AIGatewayURL)
	s.cfg.Token = strings.TrimSpace(diskCfg.Token)
	s.cfg.OpenCSGAPIKey = strings.TrimSpace(diskCfg.OpenCSGAPIKey)
	s.cloudLoginRevision++
	clear(s.cloudLoginAttempts)
	s.clearPendingOAuthAttemptsLocked()
	cloudURL := resolveCloudURL(s.cfg)
	s.cloudLoginMu.Unlock()
	if s.cloud != nil {
		s.cloud.SetBaseURL(cloudURL)
	}
	s.refreshCloudCredentials()
	go s.reportLicenseActivation(s.engineLoadContext())
	writeJSON(w, http.StatusOK, s.cloudAuthStatus(r.Context()))
}

func sanitizeCallbackErrorCode(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "oauth_error"
	}
	return b.String()
}
