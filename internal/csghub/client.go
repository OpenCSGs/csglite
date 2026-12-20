package csghub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// TokenProvider resolves a Bearer credential for outbound CSGHub requests.
// When rejectedToken is non-empty, the provider may refresh an expired OAuth
// access token if no other caller has already rotated past rejectedToken.
type TokenProvider func(ctx context.Context, rejectedToken string) (string, error)

// Client communicates with the CSGHub platform API.
type Client struct {
	baseURL       string
	token         string
	tokenProvider TokenProvider
	httpClient    *http.Client
}

// NewClient creates a new CSGHub API client.
func NewClient(baseURL, token string) *Client {
	if baseURL == "" {
		baseURL = "https://hub.opencsg.com"
	}
	return &Client{
		baseURL: baseURL,
		token:   token,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// NewClientWithTokenProvider creates a CSGHub API client that resolves fresh
// Bearer credentials dynamically and retries once on HTTP 401.
func NewClientWithTokenProvider(baseURL string, provider TokenProvider) *Client {
	c := NewClient(baseURL, "")
	c.tokenProvider = provider
	return c
}

func (c *Client) resolveToken(ctx context.Context, rejected string) (string, error) {
	if c == nil {
		return "", nil
	}
	if c.tokenProvider != nil {
		return c.tokenProvider(ctx, rejected)
	}
	if rejected != "" {
		return "", nil
	}
	return c.token, nil
}

func (c *Client) newRequest(ctx context.Context, method, rawPath string, body io.Reader) (*http.Request, error) {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, fmt.Errorf("parsing base URL: %w", err)
	}
	ref, err := url.Parse(rawPath)
	if err != nil {
		return nil, fmt.Errorf("parsing path: %w", err)
	}
	u := base.ResolveReference(ref).String()
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	tok, err := c.resolveToken(ctx, "")
	if err != nil {
		return nil, err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized && c.tokenProvider != nil && req.Context().Err() == nil && (req.Body == nil || req.GetBody != nil) {
		if rejected, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer "); ok && rejected != "" {
			if next, refreshErr := c.tokenProvider(req.Context(), rejected); refreshErr == nil && next != "" && next != rejected {
				_ = resp.Body.Close()
				retry := req.Clone(req.Context())
				if req.GetBody != nil {
					body, bodyErr := req.GetBody()
					if bodyErr != nil {
						return nil, fmt.Errorf("replaying request body: %w", bodyErr)
					}
					retry.Body = body
				}
				retry.Header.Set("Authorization", "Bearer "+next)
				resp, err = c.httpClient.Do(retry)
				if err != nil {
					return nil, fmt.Errorf("request failed: %w", err)
				}
			}
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, out interface{}) error {
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) postJSON(ctx context.Context, path string, body, out interface{}) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encoding request body: %w", err)
	}
	req, err := c.newRequest(ctx, http.MethodPost, path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// DownloadHTTPClient returns an HTTP client suitable for large file downloads
// (no timeout, so streaming works).
func (c *Client) DownloadHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 0,
	}
}

// BaseURL returns the configured base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// Token returns the configured token.
func (c *Client) Token() string {
	return c.token
}
