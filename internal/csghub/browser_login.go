package csghub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// BrowserLoginToken turns a platform-verified SSO JWT into the same CSGHub
// access token the legacy lite callback uses. The JWT is never persisted.
func (c *Client) BrowserLoginToken(ctx context.Context) (string, error) {
	username, err := c.whoami(ctx)
	if err != nil {
		return "", fmt.Errorf("platform did not verify the browser login")
	}
	var tokens APIResponse[[]TokenDetail]
	path := "/api/v1/user/" + url.PathEscape(username) + "/tokens?app=git"
	if err := c.getJSON(ctx, path, &tokens); err != nil {
		return "", fmt.Errorf("read browser login credentials: %w", err)
	}
	for _, token := range tokens.Data {
		value := strings.TrimSpace(token.Token)
		app := strings.TrimSpace(token.Application)
		if value != "" && !isMaskedCredential(value) &&
			(app == "" || app == "git" || app == "csghub") &&
			(token.ExpireAt.IsZero() || token.ExpireAt.After(time.Now())) {
			return c.verifyBrowserLoginToken(ctx, value, username)
		}
	}
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	var created APIResponse[struct {
		Token string `json:"token"`
	}]
	if err := c.postJSON(ctx, "/api/v1/token/git/csglite-"+hex.EncodeToString(random[:]), map[string]string{}, &created); err != nil {
		if env, ok := ErrorEnvelopeOf(err); ok && env.Code == errCodeAccessTokenLimitReached {
			return "", fmt.Errorf("create browser login credential: %w", ErrAccessTokenLimitReached)
		}
		return "", fmt.Errorf("create browser login credential: %w", err)
	}
	tokenValue := strings.TrimSpace(created.Data.Token)
	if tokenValue == "" || isMaskedCredential(tokenValue) {
		return "", fmt.Errorf("platform returned an empty login credential")
	}
	return c.verifyBrowserLoginToken(ctx, tokenValue, username)
}

// Confirm that the reusable credential belongs to the verified SSO identity.
func (c *Client) verifyBrowserLoginToken(ctx context.Context, token, username string) (string, error) {
	client := NewClient(c.baseURL, token)
	client.httpClient = c.httpClient
	user, err := client.GetCurrentUser(ctx)
	if err != nil || user == nil || user.Username != username {
		return "", fmt.Errorf("browser login credential does not match the verified identity")
	}
	return token, nil
}
