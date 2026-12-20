package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/internal/safefile"
)

// ErrOAuthSessionChanged reports that the persisted OAuth session was replaced,
// rotated, or cleared before a compare-and-swap update committed.
var ErrOAuthSessionChanged = errors.New("oauth session changed before commit")

// OAuthSession holds the persisted OAuth 2.1 authorization grant for a CSGHub
// server. It lives in its own 0600 file (<AppHome>/cloud_oauth.json) rather
// than config.json so unrelated setting saves can never clobber a rotated
// refresh token.
type OAuthSession struct {
	ID                 string    `json:"id"`
	ServerURL          string    `json:"server_url"`
	Issuer             string    `json:"issuer"`
	ClientID           string    `json:"client_id"`
	TokenEndpoint      string    `json:"token_endpoint"`
	RevocationEndpoint string    `json:"revocation_endpoint"`
	AccessToken        string    `json:"access_token"`
	RefreshToken       string    `json:"refresh_token"`
	ExpiresAt          time.Time `json:"expires_at"`
	Scope              string    `json:"scope,omitempty"`
	UserUUID           string    `json:"user_uuid,omitempty"`
	Username           string    `json:"username,omitempty"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// EffectiveOAuthClientID returns the configured OAuth public client ID,
// falling back to DefaultOAuthClientID when unset.
func EffectiveOAuthClientID() string {
	if v := strings.TrimSpace(os.Getenv(EnvOAuthClientID)); v != "" {
		return v
	}
	return DefaultOAuthClientID
}

// NormalizeOAuthServerURL canonicalizes a CSGHub server base URL for session
// matching.
func NormalizeOAuthServerURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return DefaultServerURL
	}
	return trimmed
}

// SameGrant reports whether two snapshots belong to the same OAuth login grant,
// surviving refresh token rotation.
func (s OAuthSession) SameGrant(other OAuthSession) bool {
	return s.ID != "" &&
		s.ID == other.ID &&
		NormalizeOAuthServerURL(s.ServerURL) == NormalizeOAuthServerURL(other.ServerURL) &&
		s.Issuer == other.Issuer &&
		s.ClientID == other.ClientID
}

// MatchesServer reports whether the session was issued for serverURL.
func (s *OAuthSession) MatchesServer(serverURL string) bool {
	if s == nil {
		return false
	}
	return strings.EqualFold(NormalizeOAuthServerURL(s.ServerURL), NormalizeOAuthServerURL(serverURL))
}

// Valid reports whether the session has the required non-empty fields and
// syntactically safe token values.
func (s *OAuthSession) Valid() bool {
	if s == nil {
		return false
	}
	return strings.TrimSpace(s.ID) != "" &&
		strings.TrimSpace(s.ServerURL) != "" &&
		strings.TrimSpace(s.Issuer) != "" &&
		strings.TrimSpace(s.ClientID) != "" &&
		strings.TrimSpace(s.TokenEndpoint) != "" &&
		strings.TrimSpace(s.RevocationEndpoint) != "" &&
		validOAuthCredentialValue(s.AccessToken) &&
		validOAuthCredentialValue(s.RefreshToken)
}

func validOAuthCredentialValue(value string) bool {
	return value != "" && len(value) <= 8192 && !strings.ContainsAny(value, " \r\n\t")
}

// Clone returns a shallow copy of the session.
func (s *OAuthSession) Clone() *OAuthSession {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

// OAuthStore persists OAuthSession in <appHome>/cloud_oauth.json with separate
// cross-process lock files for refresh rotation and short write commits.
type OAuthStore struct {
	path string
	mu   sync.Mutex
}

var (
	oauthPathLocksMu sync.Mutex
	oauthPathLocks   = map[string]*sync.Mutex{}
)

func oauthProcessMutex(path string) *sync.Mutex {
	cleaned := filepath.Clean(path)
	oauthPathLocksMu.Lock()
	defer oauthPathLocksMu.Unlock()
	m, ok := oauthPathLocks[cleaned]
	if !ok {
		m = &sync.Mutex{}
		oauthPathLocks[cleaned] = m
	}
	return m
}

// NewOAuthStore creates a store backed by <appHome>/cloud_oauth.json.
func NewOAuthStore(appHome string) *OAuthStore {
	return &OAuthStore{
		path: filepath.Join(appHome, OAuthSessionFile),
	}
}

// DefaultOAuthStore returns the OAuthStore under config.AppHome().
func DefaultOAuthStore() (*OAuthStore, error) {
	home, err := AppHome()
	if err != nil {
		return nil, err
	}
	return NewOAuthStore(home), nil
}

// Path returns the JSON file path backing the store.
func (s *OAuthStore) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// LockRefresh acquires the cross-process rotation lock that serializes
// refresh_token network exchanges across CLI and server processes.
func (s *OAuthStore) LockRefresh(ctx context.Context) (*os.File, error) {
	return LockFile(ctx, s.lockPath(".refresh.lock"))
}

// LockAuth acquires the short cross-process commit lock.
func (s *OAuthStore) LockAuth(ctx context.Context) (*os.File, error) {
	return LockFile(ctx, s.lockPath(".auth.lock"))
}

func (s *OAuthStore) lockPath(suffix string) string {
	dir := filepath.Dir(s.path)
	base := "." + strings.TrimSuffix(filepath.Base(s.path), filepath.Ext(s.path))
	return filepath.Join(dir, base+suffix)
}

// Load reads the persisted OAuth session, returning (nil, nil) if absent.
func (s *OAuthStore) Load() (*OAuthSession, error) {
	if s == nil || s.path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var session OAuthSession
	if err := json.Unmarshal(data, &session); err != nil {
		return nil, err
	}
	session.ServerURL = NormalizeOAuthServerURL(session.ServerURL)
	return &session, nil
}

// Replace atomically updates or deletes the stored OAuth session under both
// in-process and cross-process locks. When expected is non-nil, the update
// succeeds only if the current persisted session still matches expected's
// grant and tokens; otherwise ErrOAuthSessionChanged is returned.
func (s *OAuthStore) Replace(ctx context.Context, expected, next *OAuthSession) (*OAuthSession, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("oauth store path is empty")
	}
	procMu := oauthProcessMutex(s.path)
	procMu.Lock()
	defer procMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	lock, err := s.LockAuth(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()

	previous, err := s.Load()
	if err != nil {
		// If the caller is doing an unconditional replace/delete, tolerate a
		// corrupt file so sign-in or sign-out can always recover.
		if expected != nil {
			return nil, err
		}
		previous = nil
	}

	if expected != nil {
		if previous == nil ||
			!expected.SameGrant(*previous) ||
			previous.AccessToken != expected.AccessToken ||
			previous.RefreshToken != expected.RefreshToken {
			return nil, ErrOAuthSessionChanged
		}
	}

	if next == nil {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return previous, nil
	}

	toWrite := *next
	toWrite.ServerURL = NormalizeOAuthServerURL(toWrite.ServerURL)
	if toWrite.UpdatedAt.IsZero() {
		toWrite.UpdatedAt = time.Now().UTC()
	}
	data, err := json.MarshalIndent(&toWrite, "", "  ")
	if err != nil {
		return nil, err
	}
	data = append(data, '\n')
	if err := safefile.Write(s.path, data, 0o600); err != nil {
		return nil, err
	}
	return previous, nil
}

// Save unconditionally persists session and returns the previous session if any.
func (s *OAuthStore) Save(ctx context.Context, session *OAuthSession) (*OAuthSession, error) {
	return s.Replace(ctx, nil, session)
}

// Delete removes the stored session and returns the previous session if any.
func (s *OAuthStore) Delete(ctx context.Context) (*OAuthSession, error) {
	return s.Replace(ctx, nil, nil)
}
