package cloudauth

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

const refreshAheadWindow = 60 * time.Second

// Manager coordinates persisted OAuth 2.1 sessions alongside legacy static PAT
// credentials, providing cross-process refresh locking, compare-and-swap
// persistence, revocation on logout/replacement, and a unified csghub.Client
// factory.
type Manager struct {
	store      *config.OAuthStore
	httpClient *http.Client
	now        func() time.Time

	mu               sync.RWMutex
	onSessionExpired func()
}

// NewManager creates a Manager backed by store.
func NewManager(store *config.OAuthStore, httpClient *http.Client) *Manager {
	return &Manager{
		store:      store,
		httpClient: httpClient,
		now:        time.Now,
	}
}

// DefaultManager creates a Manager backed by <AppHome>/cloud_oauth.json.
func DefaultManager() (*Manager, error) {
	store, err := config.DefaultOAuthStore()
	if err != nil {
		return nil, err
	}
	return NewManager(store, nil), nil
}

// Store returns the underlying OAuthStore.
func (m *Manager) Store() *config.OAuthStore {
	if m == nil {
		return nil
	}
	return m.store
}

// SetOnSessionExpired registers a hook invoked when an OAuth refresh returns
// invalid_grant and the local OAuth session is cleared.
func (m *Manager) SetOnSessionExpired(fn func()) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.onSessionExpired = fn
	m.mu.Unlock()
}

func (m *Manager) notifySessionExpired() {
	if m == nil {
		return
	}
	m.mu.RLock()
	fn := m.onSessionExpired
	m.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *Manager) currentTime() time.Time {
	if m != nil && m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

// ActiveSession returns the stored OAuth session when no static PAT is set and
// the session is valid for serverURL.
func (m *Manager) ActiveSession(serverURL, staticPAT string) (*config.OAuthSession, bool) {
	if m == nil || m.store == nil || strings.TrimSpace(staticPAT) != "" {
		return nil, false
	}
	session, err := m.store.Load()
	if err != nil || !validSessionForServer(session, serverURL) {
		return nil, false
	}
	return session, true
}

func validSessionForServer(session *config.OAuthSession, serverURL string) bool {
	return session != nil &&
		session.Valid() &&
		session.MatchesServer(serverURL) &&
		csghub.ValidOAuthEndpoint(session.Issuer, session.TokenEndpoint) &&
		csghub.ValidOAuthEndpoint(session.Issuer, session.RevocationEndpoint)
}

// ValidSession resolves an active OAuth session for outbound requests,
// proactively refreshing within 60 seconds of expiry or when rejectedToken
// matches the current access token.
func (m *Manager) ValidSession(ctx context.Context, serverURL, staticPAT, rejectedToken string) (*config.OAuthSession, bool, error) {
	initial, ok := m.ActiveSession(serverURL, staticPAT)
	if !ok {
		return nil, false, nil
	}
	rejectedToken = strings.TrimSpace(rejectedToken)
	if rejectedToken != "" && rejectedToken != initial.AccessToken {
		// Prevent an in-flight request from an older login from replaying with
		// credentials from a newer OAuth session.
		if !sameOAuthJWTGrant(rejectedToken, initial.AccessToken) {
			return nil, false, nil
		}
		if initial.ExpiresAt.Sub(m.currentTime()) > refreshAheadWindow {
			return initial, true, nil
		}
	}
	if rejectedToken == "" && initial.ExpiresAt.Sub(m.currentTime()) > refreshAheadWindow {
		return initial, true, nil
	}

	lock, err := m.store.LockRefresh(ctx)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		_ = lock.Close()
		return nil, false, err
	}

	type refreshResult struct {
		session *config.OAuthSession
		ok      bool
		err     error
	}
	done := make(chan refreshResult, 1)
	// Once a refresh_token request starts, abandoning its response on caller
	// cancellation could drop the rotated refresh_token and break the session.
	go func() {
		defer func() { _ = lock.Close() }()
		rotCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		session, ok, err := m.refreshLocked(rotCtx, serverURL, initial)
		done <- refreshResult{session: session, ok: ok, err: err}
	}()

	select {
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case res := <-done:
		return res.session, res.ok, res.err
	}
}

func (m *Manager) refreshLocked(ctx context.Context, serverURL string, initial *config.OAuthSession) (*config.OAuthSession, bool, error) {
	current, err := m.store.Load()
	if err != nil || !validSessionForServer(current, serverURL) || !initial.SameGrant(*current) {
		return nil, false, err
	}
	if current.AccessToken != initial.AccessToken || current.RefreshToken != initial.RefreshToken {
		// Another goroutine or process already rotated the token.
		return current, true, nil
	}

	tok, err := csghub.RefreshOAuthToken(ctx, m.httpClient, current.TokenEndpoint, current.ClientID, current.RefreshToken)
	if err != nil {
		if errors.Is(err, csghub.ErrOAuthInvalidGrant) {
			if _, delErr := m.store.Replace(ctx, current, nil); delErr == nil {
				m.notifySessionExpired()
			}
			return nil, false, csghub.ErrOAuthInvalidGrant
		}
		// Preserve cloud_oauth.json on transient network/5xx failures.
		return nil, false, err
	}
	if tok.RefreshToken == current.RefreshToken {
		return nil, false, errors.New("oauth server did not rotate refresh token")
	}

	now := m.currentTime()
	next := current.Clone()
	next.AccessToken = tok.AccessToken
	next.RefreshToken = tok.RefreshToken
	next.ExpiresAt = now.Add(time.Duration(tok.ExpiresIn) * time.Second)
	if strings.TrimSpace(tok.Scope) != "" {
		next.Scope = strings.TrimSpace(tok.Scope)
	}
	next.UpdatedAt = now

	if _, err := m.store.Replace(ctx, current, next); err != nil {
		// Never leak an uncommitted rotated session if logout/re-login won.
		m.RevokeSessionBestEffort(ctx, next)
		if errors.Is(err, config.ErrOAuthSessionChanged) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("saving rotated oauth session: %w", err)
	}
	return next, true, nil
}

// BearerToken returns a valid Bearer credential for either static PAT or OAuth
// mode. In PAT mode, a non-empty rejectedToken returns ("", nil) since static
// PATs cannot be refreshed.
func (m *Manager) BearerToken(ctx context.Context, serverURL, staticPAT, rejectedToken string) (string, error) {
	if pat := strings.TrimSpace(staticPAT); pat != "" {
		if strings.TrimSpace(rejectedToken) != "" {
			return "", nil
		}
		return pat, nil
	}
	session, ok, err := m.ValidSession(ctx, serverURL, "", rejectedToken)
	if err != nil || !ok || session == nil {
		return "", err
	}
	return session.AccessToken, nil
}

// SaveSession atomically saves session and returns any superseded grant so the
// caller can revoke it outside any critical lock. Callers that do not need
// deferred revocation may call RevokeSessionBestEffort on the returned session
// or use SaveSessionAndRevoke.
func (m *Manager) SaveSession(ctx context.Context, session *config.OAuthSession) error {
	prev, err := m.SaveSessionReturningPrevious(ctx, session)
	if err != nil {
		return err
	}
	if prev != nil && (session == nil || !prev.SameGrant(*session)) {
		m.RevokeSessionBestEffort(ctx, prev)
	}
	return nil
}

// SaveSessionReturningPrevious atomically saves session and returns the
// previous persisted grant (if any) without making network revocation calls.
func (m *Manager) SaveSessionReturningPrevious(ctx context.Context, session *config.OAuthSession) (*config.OAuthSession, error) {
	if m == nil || m.store == nil {
		return nil, errors.New("oauth store unavailable")
	}
	return m.store.Save(ctx, session)
}

// DeleteSession removes the stored OAuth session from disk and returns the
// previous grant without making network revocation calls.
func (m *Manager) DeleteSession(ctx context.Context) (*config.OAuthSession, error) {
	if m == nil || m.store == nil {
		return nil, nil
	}
	return m.store.Delete(ctx)
}

// RevokeAndDelete clears the stored OAuth session first (so offline sign-out
// always succeeds) and then best-effort revokes the refresh token on the server.
func (m *Manager) RevokeAndDelete(ctx context.Context) error {
	if m == nil || m.store == nil {
		return nil
	}
	prev, err := m.store.Delete(ctx)
	if err != nil {
		return err
	}
	if prev != nil {
		m.RevokeSessionBestEffort(ctx, prev)
	}
	return nil
}

// RevokeSessionBestEffort attempts RFC 7009 refresh_token revocation without
// logging token values or failing the caller on network errors.
func (m *Manager) RevokeSessionBestEffort(ctx context.Context, session *config.OAuthSession) {
	if m == nil || session == nil || !session.Valid() {
		return
	}
	if !csghub.ValidOAuthEndpoint(session.Issuer, session.RevocationEndpoint) {
		return
	}
	revokeCtx := context.WithoutCancel(ctx)
	if err := csghub.RevokeOAuthToken(revokeCtx, m.httpClient, session.RevocationEndpoint, session.ClientID, session.RefreshToken, "refresh_token"); err != nil {
		log.Printf("cloud oauth: revoking previous session failed (client_id=%s): %v", session.ClientID, err)
	}
}

// TokenProvider builds a csghub.TokenProvider bound to serverURL and staticPAT.
func (m *Manager) TokenProvider(serverURL, staticPAT string) csghub.TokenProvider {
	return func(ctx context.Context, rejected string) (string, error) {
		return m.BearerToken(ctx, serverURL, staticPAT, rejected)
	}
}

// NewCSGHubClient builds a csghub.Client backed by this Manager for cfg.
func (m *Manager) NewCSGHubClient(cfg *config.Config) *csghub.Client {
	if cfg == nil {
		return csghub.NewClient("", "")
	}
	serverURL := strings.TrimSpace(cfg.ServerURL)
	pat := strings.TrimSpace(cfg.Token)
	if pat != "" || m == nil || m.store == nil {
		return csghub.NewClient(serverURL, pat)
	}
	return csghub.NewClientWithTokenProvider(serverURL, m.TokenProvider(serverURL, ""))
}

// NewCSGHubClient creates a csghub.Client using the default AppHome OAuthStore
// when cfg.Token is empty, falling back to static cfg.Token otherwise.
func NewCSGHubClient(cfg *config.Config) *csghub.Client {
	if cfg == nil {
		return csghub.NewClient("", "")
	}
	if strings.TrimSpace(cfg.Token) != "" {
		return csghub.NewClient(cfg.ServerURL, cfg.Token)
	}
	mgr, err := DefaultManager()
	if err != nil {
		return csghub.NewClient(cfg.ServerURL, "")
	}
	return mgr.NewCSGHubClient(cfg)
}

// ActiveToken resolves the current active Bearer token for cfg (static PAT or
// refreshed OAuth access token).
func ActiveToken(ctx context.Context, cfg *config.Config) (string, error) {
	if cfg == nil {
		return "", nil
	}
	if pat := strings.TrimSpace(cfg.Token); pat != "" {
		return pat, nil
	}
	mgr, err := DefaultManager()
	if err != nil {
		return "", nil
	}
	return mgr.BearerToken(ctx, cfg.ServerURL, "", "")
}

// HasActiveOAuthSession reports whether AppHome currently holds a valid OAuth
// session for cfg.ServerURL (when no static PAT overrides it).
func HasActiveOAuthSession(cfg *config.Config) bool {
	if cfg == nil || strings.TrimSpace(cfg.Token) != "" {
		return false
	}
	mgr, err := DefaultManager()
	if err != nil {
		return false
	}
	_, ok := mgr.ActiveSession(cfg.ServerURL, "")
	return ok
}

// NewRetryHTTPClient returns a copy of base whose Transport retries once on
// HTTP 401 when retryFn yields a newer Bearer token and the request body is
// absent or replayable via GetBody.
func NewRetryHTTPClient(base *http.Client, retryFn func(ctx context.Context, rejected string) (string, error)) *http.Client {
	c := http.Client{}
	if base != nil {
		c = *base
	}
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	c.Transport = retryAuthTransport{
		base:    transport,
		retryFn: retryFn,
	}
	return &c
}

type retryAuthTransport struct {
	base    http.RoundTripper
	retryFn func(ctx context.Context, rejected string) (string, error)
}

func (t retryAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || t.retryFn == nil || req.Context().Err() != nil {
		return resp, err
	}
	if req.Body != nil && req.GetBody == nil {
		return resp, nil
	}
	rejected, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(rejected) == "" {
		return resp, nil
	}
	next, refreshErr := t.retryFn(req.Context(), rejected)
	if refreshErr != nil || next == "" || next == rejected {
		return resp, nil
	}
	_ = resp.Body.Close()
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, bodyErr
		}
		retry.Body = body
	}
	retry.Header.Set("Authorization", "Bearer "+next)
	return t.base.RoundTrip(retry)
}

func sameOAuthJWTGrant(a, b string) bool {
	ca, okA := csghub.ParseJWTClaimsUnverified(a)
	cb, okB := csghub.ParseJWTClaimsUnverified(b)
	if !okA || !okB {
		// When tests or non-JWT mock tokens are used, allow retry only if
		// callers did not present conflicting JWT grants.
		return !okA && !okB
	}
	sidA, _ := ca["sid"].(string)
	sidB, _ := cb["sid"].(string)
	issA, _ := ca["iss"].(string)
	issB, _ := cb["iss"].(string)
	return sidA != "" && sidA == sidB && issA != "" && issA == issB
}
