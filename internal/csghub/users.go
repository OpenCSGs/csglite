package csghub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	errCodeAPIKeyLimitReached      = "USER-ERR-31"
	errCodeAccessTokenLimitReached = "USER-ERR-32"
)

var (
	// ErrBuiltinAPIKeyMasked reports that the platform returned a display-masked
	// built-in API key instead of a usable secret.
	ErrBuiltinAPIKeyMasked = errors.New("built-in API key is masked")
	// ErrBuiltinAPIKeyNotFound reports that the built-in API key endpoint
	// succeeded but returned no key (for example, a read-only display endpoint
	// for an account that has never created a built-in key).
	ErrBuiltinAPIKeyNotFound = errors.New("built-in API key not found in response")
	// ErrAPIKeyLimitReached reports that the namespace cannot create another API key.
	ErrAPIKeyLimitReached = errors.New("API key limit reached")
	// ErrAccessTokenLimitReached reports that the account cannot create another personal access token.
	ErrAccessTokenLimitReached = errors.New("access token limit reached")
)

func isMaskedCredential(value string) bool {
	return strings.Contains(value, "****")
}

func isWhoamiUnsupported(err error) bool {
	httpErr, ok := AsHTTPError(err)
	if !ok {
		return false
	}
	return httpErr.StatusCode == http.StatusNotFound ||
		httpErr.StatusCode == http.StatusMethodNotAllowed ||
		httpErr.StatusCode == http.StatusNotImplemented
}

func (c *Client) whoami(ctx context.Context) (string, error) {
	var me struct {
		Name string `json:"name"`
	}
	if err := c.getJSON(ctx, "/hf/api/whoami-v2", &me); err != nil {
		return "", fmt.Errorf("resolving current user via whoami: %w", err)
	}
	username := strings.TrimSpace(me.Name)
	if username == "" {
		return "", fmt.Errorf("whoami response did not include username")
	}
	return username, nil
}

// GetTokenDetail returns the owner details for a token value.
func (c *Client) GetTokenDetail(ctx context.Context, tokenValue string) (*TokenDetail, error) {
	tokenValue = strings.TrimSpace(tokenValue)
	if tokenValue == "" {
		return nil, fmt.Errorf("token value is empty")
	}

	path := "/api/v1/token/" + url.PathEscape(tokenValue)
	var resp APIResponse[TokenDetail]

	anon := NewClient(c.baseURL, "")
	anon.httpClient = c.httpClient
	if err := anon.getJSON(ctx, path, &resp); err != nil {
		return nil, fmt.Errorf("getting token detail: %w", err)
	}

	return &resp.Data, nil
}

// GetUser returns details for a specific user.
func (c *Client) GetUser(ctx context.Context, username string) (*User, error) {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil, fmt.Errorf("username is empty")
	}

	path := "/api/v1/user/" + url.PathEscape(username)
	var resp APIResponse[User]
	if err := c.getJSON(ctx, path, &resp); err != nil {
		return nil, fmt.Errorf("getting user %s: %w", username, err)
	}

	return &resp.Data, nil
}

// GetCurrentUser resolves the current user from the configured access token.
// It prefers the authenticated /hf/api/whoami-v2 endpoint and falls back to the
// legacy anonymous /api/v1/token/{token} lookup only when a server does not
// implement whoami-v2.
func (c *Client) GetCurrentUser(ctx context.Context) (*User, error) {
	tokenValue, err := c.resolveToken(ctx, "")
	if err != nil {
		return nil, err
	}
	tokenValue = strings.TrimSpace(tokenValue)
	if tokenValue == "" {
		return nil, fmt.Errorf("missing access token")
	}

	username, err := c.whoami(ctx)
	var fallbackUUID string
	if err != nil {
		if !isWhoamiUnsupported(err) || c.tokenProvider != nil {
			return nil, err
		}
		detail, detailErr := c.GetTokenDetail(ctx, tokenValue)
		if detailErr != nil {
			return nil, detailErr
		}
		username = strings.TrimSpace(detail.UserName)
		if username == "" {
			return nil, fmt.Errorf("token owner username is empty")
		}
		fallbackUUID = strings.TrimSpace(detail.UserUUID)
	}

	user, err := c.GetUser(ctx, username)
	if err != nil {
		return &User{
			Username: username,
			UUID:     fallbackUUID,
		}, nil
	}

	if strings.TrimSpace(user.Username) == "" {
		user.Username = username
	}
	if strings.TrimSpace(user.UUID) == "" {
		user.UUID = fallbackUUID
	}

	return user, nil
}

// GetAccountBalance reads the personal account balance in the community's minor
// currency unit (the portal divides this value by 100 for display). The account
// is identified by the personal namespace UUID, not the user UUID.
func (c *Client) GetAccountBalance(ctx context.Context, accountUUID string) (float64, error) {
	accountUUID = strings.TrimSpace(accountUUID)
	if accountUUID == "" {
		return 0, fmt.Errorf("missing account UUID")
	}
	var resp APIResponse[struct {
		Balance *float64 `json:"balance"`
	}]
	path := "/api/v1/accounting/credit/" + url.PathEscape(accountUUID) + "/balance"
	if err := c.getJSON(ctx, path, &resp); err != nil {
		return 0, fmt.Errorf("getting account balance: %w", err)
	}
	if resp.Data.Balance == nil {
		return 0, fmt.Errorf("account balance missing from response")
	}
	return *resp.Data.Balance, nil
}

// GetBuiltinAPIKey returns the built-in AI Gateway API key for a user or organization namespace.
func (c *Client) GetBuiltinAPIKey(ctx context.Context, namespace string) (string, error) {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return "", fmt.Errorf("namespace is empty")
	}

	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/apikeys/builtin"
	var resp APIResponse[json.RawMessage]
	if err := c.getJSON(ctx, path, &resp); err != nil {
		return "", fmt.Errorf("getting built-in API key: %w", err)
	}

	apiKey := extractBuiltinAPIKey(resp.Data)
	if apiKey == "" {
		return "", ErrBuiltinAPIKeyNotFound
	}
	if isMaskedCredential(apiKey) {
		return "", ErrBuiltinAPIKeyMasked
	}
	return apiKey, nil
}

type createAPIKeyQuota struct {
	QuotaType string  `json:"quota_type"`
	ValueType string  `json:"quota_value_type"`
	Quota     float64 `json:"quota"`
}

// CreateAPIKey creates a namespace-scoped AI Gateway API key with an unlimited
// fee quota and returns the one-time plaintext secret.
func (c *Client) CreateAPIKey(ctx context.Context, namespace, name string) (string, error) {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return "", fmt.Errorf("namespace is empty")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("API key name is empty")
	}

	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/apikeys"
	req := struct {
		Name   string              `json:"name"`
		Quotas []createAPIKeyQuota `json:"quotas"`
	}{
		Name: name,
		Quotas: []createAPIKeyQuota{
			{QuotaType: "unlimited", ValueType: "fee", Quota: 0},
		},
	}
	var resp APIResponse[json.RawMessage]
	if err := c.postJSON(ctx, path, req, &resp); err != nil {
		if env, ok := ErrorEnvelopeOf(err); ok && env.Code == errCodeAPIKeyLimitReached {
			return "", fmt.Errorf("creating API key: %w", ErrAPIKeyLimitReached)
		}
		return "", fmt.Errorf("creating API key: %w", err)
	}

	apiKey := extractBuiltinAPIKey(resp.Data)
	if apiKey == "" || isMaskedCredential(apiKey) {
		return "", fmt.Errorf("created API key not found in response")
	}
	return apiKey, nil
}

// NamespaceAPIKey describes metadata for an API key in a namespace.
type NamespaceAPIKey struct {
	ID        int64  `json:"id"`
	TokenName string `json:"token_name"`
	TokenType string `json:"token_type"`
}

// ListAPIKeys returns the existing AI Gateway API keys in a namespace.
func (c *Client) ListAPIKeys(ctx context.Context, namespace string) ([]NamespaceAPIKey, error) {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return nil, fmt.Errorf("namespace is empty")
	}
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/apikeys"
	var resp APIResponse[[]NamespaceAPIKey]
	if err := c.getJSON(ctx, path, &resp); err != nil {
		return nil, fmt.Errorf("listing API keys: %w", err)
	}
	return resp.Data, nil
}

// DeleteAPIKey deletes a custom AI Gateway API key by ID in a namespace.
func (c *Client) DeleteAPIKey(ctx context.Context, namespace string, keyID int64) error {
	namespace = strings.TrimSpace(namespace)
	if namespace == "" {
		return fmt.Errorf("namespace is empty")
	}
	if keyID <= 0 {
		return fmt.Errorf("API key ID is invalid")
	}
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/apikeys/" + strconv.FormatInt(keyID, 10)
	req, err := c.newRequest(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return fmt.Errorf("deleting API key %d: %w", keyID, err)
	}
	_ = resp.Body.Close()
	return nil
}

func extractBuiltinAPIKey(data json.RawMessage) string {
	if len(data) == 0 {
		return ""
	}
	var value interface{}
	if err := json.Unmarshal(data, &value); err != nil {
		return ""
	}
	return extractBuiltinAPIKeyValue(value)
}

func extractBuiltinAPIKeyValue(value interface{}) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]interface{}:
		for _, key := range []string{"api_key", "apikey", "apiKey", "key", "token", "value", "secret"} {
			if raw, ok := v[key]; ok {
				if apiKey := extractBuiltinAPIKeyValue(raw); apiKey != "" {
					return apiKey
				}
			}
		}
		for _, raw := range v {
			if _, ok := raw.(string); ok {
				continue
			}
			if apiKey := extractBuiltinAPIKeyValue(raw); apiKey != "" {
				return apiKey
			}
		}
	case []interface{}:
		for _, raw := range v {
			if apiKey := extractBuiltinAPIKeyValue(raw); apiKey != "" {
				return apiKey
			}
		}
	}
	return ""
}
