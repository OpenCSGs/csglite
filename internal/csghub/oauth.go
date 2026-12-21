package csghub

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	// OAuthCallbackPath is the dedicated loopback callback path for OAuth 2.1
	// authorization code grants, kept separate from the legacy SSO callback.
	OAuthCallbackPath = "/oauth/callback"

	oauthDiscoveryWellKnownPath = "/.well-known/oauth-authorization-server"
	oauthDiscoveryFallbackPath  = "/api/v1/oauth/metadata"
	oauthDefaultScope           = "*"
)

// ErrOAuthInvalidGrant indicates that the authorization server rejected an
// authorization code or refresh token as expired, revoked, or replayed.
var ErrOAuthInvalidGrant = errors.New("oauth session expired or revoked")

// OAuthMetadata mirrors RFC 8414 metadata served by StarHub Server.
type OAuthMetadata struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RevocationEndpoint                         string   `json:"revocation_endpoint"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
}

// OAuthTokenResponse is the RFC 6749 top-level token response.
type OAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// OAuthProtocolError models a sanitized OAuth 2.1 error response without
// leaking raw tokens or arbitrary upstream response bodies.
type OAuthProtocolError struct {
	HTTPStatus int
	Code       string
	Transport  bool
}

func (e *OAuthProtocolError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code == "invalid_grant" {
		return ErrOAuthInvalidGrant.Error()
	}
	if e.Code != "" {
		return fmt.Sprintf("oauth error (%s, HTTP %d)", e.Code, e.HTTPStatus)
	}
	if e.HTTPStatus > 0 {
		return fmt.Sprintf("oauth request failed (HTTP %d)", e.HTTPStatus)
	}
	return "oauth request failed"
}

func (e *OAuthProtocolError) Unwrap() error {
	if e != nil && e.Code == "invalid_grant" {
		return ErrOAuthInvalidGrant
	}
	return nil
}

// GeneratePKCE creates a 32-byte RFC 7636 S256 verifier and challenge pair.
func GeneratePKCE() (verifier, challenge string, err error) {
	verifier, err = randomBase64URL(32)
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// GenerateOAuthState creates a high-entropy CSRF state token.
func GenerateOAuthState() (string, error) {
	return randomBase64URL(24)
}

func randomBase64URL(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func oauthNoRedirectClient(base *http.Client, timeout time.Duration) *http.Client {
	c := http.Client{}
	if base != nil {
		c = *base
	}
	if timeout > 0 && (c.Timeout <= 0 || c.Timeout > timeout) {
		c.Timeout = timeout
	}
	c.Jar = nil
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

// DiscoverOAuthMetadata fetches and validates OAuth 2.1 metadata from serverURL.
// It tries /.well-known/oauth-authorization-server first and falls back to
// /api/v1/oauth/metadata. When both return not-found (including Portal-style
// 302 -> /errors/not-found), it returns (nil, nil) so callers can fall back to
// legacy SSO.
func DiscoverOAuthMetadata(ctx context.Context, baseClient *http.Client, serverURL, displayURL string) (*OAuthMetadata, error) {
	serverBase := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	if serverBase == "" {
		return nil, errors.New("server URL is empty")
	}
	displayBase := strings.TrimRight(strings.TrimSpace(displayURL), "/")
	client := oauthNoRedirectClient(baseClient, 5*time.Second)

	for _, path := range []string{oauthDiscoveryWellKnownPath, oauthDiscoveryFallbackPath} {
		reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		meta, err := fetchOAuthMetadata(reqCtx, client, serverBase+path)
		cancel()
		if err != nil {
			return nil, err
		}
		if meta == nil {
			continue
		}
		if err := validateOAuthMetadata(meta, serverBase, displayBase); err != nil {
			return nil, err
		}
		return meta, nil
	}
	return nil, nil
}

func fetchOAuthMetadata(ctx context.Context, client *http.Client, endpoint string) (*OAuthMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, &OAuthProtocolError{Transport: true}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusMovedPermanently || resp.StatusCode == http.StatusTemporaryRedirect {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "/errors/not-found" || strings.HasSuffix(loc, "/errors/not-found") {
			return nil, nil
		}
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &OAuthProtocolError{HTTPStatus: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, errors.New("could not read oauth metadata")
	}
	var meta OAuthMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, errors.New("invalid oauth metadata response")
	}
	return &meta, nil
}

func validateOAuthMetadata(meta *OAuthMetadata, serverBase, displayBase string) error {
	if meta == nil {
		return errors.New("empty oauth metadata")
	}
	issuer := strings.TrimRight(strings.TrimSpace(meta.Issuer), "/")
	if issuer == "" {
		return errors.New("oauth metadata missing issuer")
	}
	meta.Issuer = issuer
	allowedIssuer := strings.EqualFold(issuer, serverBase) || (displayBase != "" && strings.EqualFold(issuer, displayBase))
	if !allowedIssuer {
		return errors.New("oauth issuer does not match selected server")
	}
	if !ValidOAuthEndpoint(issuer, meta.AuthorizationEndpoint) ||
		!ValidOAuthEndpoint(issuer, meta.TokenEndpoint) ||
		!ValidOAuthEndpoint(issuer, meta.RevocationEndpoint) {
		return errors.New("oauth metadata contains invalid endpoints")
	}
	if !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") || !meta.AuthorizationResponseIssParameterSupported {
		return errors.New("oauth server missing required PKCE S256 or RFC 9207 iss support")
	}
	return nil
}

// ValidOAuthEndpoint verifies that issuer uses HTTPS (or loopback HTTP for
// local development) and that endpoint shares the exact same origin with a
// non-empty path and no userinfo, query, or fragment.
func ValidOAuthEndpoint(issuer, endpoint string) bool {
	base, err := url.Parse(strings.TrimSpace(issuer))
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return false
	}
	if base.Scheme != "https" && (base.Scheme != "http" || !isOAuthLoopbackHost(base.Hostname())) {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) || u.Path == "" {
		return false
	}
	return u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func isOAuthLoopbackHost(host string) bool {
	host = strings.Trim(strings.TrimSpace(host), "[]")
	return host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost")
}

// BuildAuthorizeURL constructs the OAuth 2.1 authorization code + PKCE S256 URL.
func BuildAuthorizeURL(meta *OAuthMetadata, clientID, redirectURI, codeChallenge, state, scope string) (string, error) {
	if meta == nil || !ValidOAuthEndpoint(meta.Issuer, meta.AuthorizationEndpoint) {
		return "", errors.New("invalid oauth authorization endpoint")
	}
	if strings.TrimSpace(clientID) == "" || strings.TrimSpace(redirectURI) == "" || strings.TrimSpace(codeChallenge) == "" || strings.TrimSpace(state) == "" {
		return "", errors.New("missing required oauth authorization parameters")
	}
	if strings.TrimSpace(scope) == "" {
		scope = oauthDefaultScope
	}
	u, err := url.Parse(meta.AuthorizationEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", strings.TrimSpace(clientID))
	q.Set("redirect_uri", strings.TrimSpace(redirectURI))
	q.Set("code_challenge", strings.TrimSpace(codeChallenge))
	q.Set("code_challenge_method", "S256")
	q.Set("state", strings.TrimSpace(state))
	q.Set("scope", strings.TrimSpace(scope))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// PreflightAuthorize performs a stateless non-redirecting GET on the
// authorization endpoint to confirm that client_id is registered and active and
// redirect_uri is accepted. When ready, it returns the validated Portal consent
// URL carrying flow_token. The resolved redirect target must stay on the same
// origin as authorizeURL or one of allowedOrigins.
func PreflightAuthorize(ctx context.Context, baseClient *http.Client, authorizeURL, redirectURI string, allowedOrigins ...string) (portalURL string, ready bool, err error) {
	client := oauthNoRedirectClient(baseClient, 5*time.Second)
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, authorizeURL, nil)
	if err != nil {
		return "", false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", false, &OAuthProtocolError{Transport: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode != http.StatusFound {
		return "", false, nil
	}
	rawLoc := strings.TrimSpace(resp.Header.Get("Location"))
	if rawLoc == "" {
		return "", false, nil
	}
	authParsed, err := url.Parse(authorizeURL)
	if err != nil {
		return "", false, nil
	}
	locParsed, err := url.Parse(rawLoc)
	if err != nil {
		return "", false, nil
	}
	resolved := authParsed.ResolveReference(locParsed)
	if resolved.Host == "" || resolved.User != nil {
		return "", false, nil
	}
	if resolved.Scheme != "https" && (resolved.Scheme != "http" || !isOAuthLoopbackHost(resolved.Hostname())) {
		return "", false, nil
	}
	if !matchesAnyOAuthOrigin(resolved, authParsed, allowedOrigins) {
		return "", false, nil
	}
	// Reject redirects back to redirect_uri (e.g., error=invalid_scope) or
	// Portal error pages (?error_code=invalid_client / invalid_redirect_uri).
	if redir, err := url.Parse(redirectURI); err == nil &&
		strings.EqualFold(resolved.Scheme, redir.Scheme) &&
		strings.EqualFold(resolved.Host, redir.Host) &&
		resolved.Path == redir.Path {
		return "", false, nil
	}
	q := resolved.Query()
	if strings.TrimSpace(q.Get("error_code")) != "" || strings.TrimSpace(q.Get("error")) != "" {
		return "", false, nil
	}
	if strings.TrimSpace(q.Get("flow_token")) == "" {
		return "", false, nil
	}
	return resolved.String(), true, nil
}

func matchesAnyOAuthOrigin(target, fallback *url.URL, allowed []string) bool {
	if target == nil {
		return false
	}
	if fallback != nil && strings.EqualFold(target.Scheme, fallback.Scheme) && strings.EqualFold(target.Host, fallback.Host) {
		return true
	}
	for _, raw := range allowed {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		if strings.EqualFold(target.Scheme, u.Scheme) && strings.EqualFold(target.Host, u.Host) {
			return true
		}
	}
	return false
}

// ExchangeOAuthCode exchanges an authorization code and PKCE verifier for tokens.
func ExchangeOAuthCode(ctx context.Context, baseClient *http.Client, tokenEndpoint, clientID, code, redirectURI, codeVerifier string) (*OAuthTokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {strings.TrimSpace(clientID)},
		"code":          {strings.TrimSpace(code)},
		"redirect_uri":  {strings.TrimSpace(redirectURI)},
		"code_verifier": {strings.TrimSpace(codeVerifier)},
	}
	client := oauthNoRedirectClient(baseClient, 15*time.Second)
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return postOAuthTokenForm(reqCtx, client, tokenEndpoint, form)
}

// RefreshOAuthToken rotates a refresh token within StarHub's 10-second
// idempotency grace window (8s overall budget, 4s per attempt, retrying once on
// transport errors only and never on OAuth protocol errors).
func RefreshOAuthToken(ctx context.Context, baseClient *http.Client, tokenEndpoint, clientID, refreshToken string) (*OAuthTokenResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {strings.TrimSpace(clientID)},
		"refresh_token": {strings.TrimSpace(refreshToken)},
	}
	overallCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	client := oauthNoRedirectClient(baseClient, 4*time.Second)

	tok, err := postOAuthTokenForm(overallCtx, client, tokenEndpoint, form)
	if err == nil {
		return tok, nil
	}
	var protoErr *OAuthProtocolError
	if overallCtx.Err() == nil && errors.As(err, &protoErr) && protoErr.Transport {
		return postOAuthTokenForm(overallCtx, client, tokenEndpoint, form)
	}
	return nil, err
}

func postOAuthTokenForm(ctx context.Context, client *http.Client, tokenEndpoint string, form url.Values) (*OAuthTokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &OAuthProtocolError{Transport: true}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, &OAuthProtocolError{HTTPStatus: resp.StatusCode, Transport: true}
	}
	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &errResp)
		return nil, &OAuthProtocolError{
			HTTPStatus: resp.StatusCode,
			Code:       strings.TrimSpace(errResp.Error),
		}
	}

	var tok OAuthTokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, errors.New("invalid oauth token response")
	}
	if !strings.EqualFold(strings.TrimSpace(tok.TokenType), "Bearer") ||
		!validOAuthTokenString(tok.AccessToken) ||
		!validOAuthTokenString(tok.RefreshToken) ||
		tok.ExpiresIn <= 0 {
		return nil, errors.New("incomplete oauth token response")
	}
	return &tok, nil
}

// RevokeOAuthToken calls the RFC 7009 revocation endpoint.
func RevokeOAuthToken(ctx context.Context, baseClient *http.Client, revocationEndpoint, clientID, token, tokenTypeHint string) error {
	if strings.TrimSpace(revocationEndpoint) == "" || strings.TrimSpace(token) == "" {
		return nil
	}
	form := url.Values{
		"client_id": {strings.TrimSpace(clientID)},
		"token":     {strings.TrimSpace(token)},
	}
	if hint := strings.TrimSpace(tokenTypeHint); hint != "" {
		form.Set("token_type_hint", hint)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client := oauthNoRedirectClient(baseClient, 10*time.Second)

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, revocationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return &OAuthProtocolError{Transport: true}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return &OAuthProtocolError{HTTPStatus: resp.StatusCode}
	}
	return nil
}

func validOAuthTokenString(value string) bool {
	return value != "" && len(value) <= 8192 && !strings.ContainsAny(value, " \r\n\t")
}

// ParseJWTClaimsUnverified decodes a JWT payload without verifying its
// signature. Callers may only use the result for local concurrency guards
// (such as comparing sid/iss across two Hub-issued tokens), never as a trusted
// source of authentication identity.
func ParseJWTClaimsUnverified(raw string) (map[string]any, bool) {
	parts := strings.Split(strings.TrimSpace(raw), ".")
	if len(parts) != 3 {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	return claims, true
}
