package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/opencsgs/csglite/pkg/api"
	"github.com/spf13/cobra"
)

type gatewayEndpointOptions struct {
	baseURL string
	apiKey  string
	headers []string
}

func (o *gatewayEndpointOptions) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&o.baseURL, "endpoint", "", "OpenAI-compatible API base URL, including any /v1 prefix")
	cmd.Flags().StringVar(&o.apiKey, "api-key", "", "upstream endpoint API key")
	cmd.Flags().StringArrayVar(&o.headers, "header", nil, "upstream header as NAME=VALUE (repeatable)")
}

func (o gatewayEndpointOptions) request(name string) (api.ThirdPartyProviderCreateRequest, error) {
	req := api.ThirdPartyProviderCreateRequest{
		Name: strings.TrimSpace(name), BaseURL: strings.TrimRight(strings.TrimSpace(o.baseURL), "/"),
		APIKey: strings.TrimSpace(o.apiKey), Provider: "openai",
	}
	if req.Name == "" {
		return req, fmt.Errorf("endpoint name is required")
	}
	if !validSharingBaseURL(req.BaseURL) {
		return req, fmt.Errorf("--endpoint must be an HTTP(S) base URL without credentials, query or fragment")
	}
	for _, h := range o.headers {
		key, value, ok := strings.Cut(h, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" || value == "" {
			return req, fmt.Errorf("expected --header NAME=VALUE")
		}
		req.Headers = append(req.Headers, api.ProviderHeader{Name: key, Value: value})
	}
	return req, nil
}

func validSharingBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && !strings.ContainsAny(raw, "?#")
}

// Reuse an enabled endpoint on retries. Refuse a name collision before binding
// a service to a different upstream or silently ignoring supplied credentials.
func ensureGatewayEndpoint(cmd *cobra.Command, req api.ThirdPartyProviderCreateRequest, requiredID string) (string, error) {
	var list api.ThirdPartyProvidersResponse
	if err := requestLocalJSON(cmd, http.MethodGet, "/api/providers?source=third_party", nil, &list); err != nil {
		return "", err
	}
	for _, p := range list.Providers {
		if !strings.EqualFold(req.Name, p.Name) {
			continue
		}
		if !p.Enabled || req.BaseURL != strings.TrimRight(p.BaseURL, "/") ||
			(req.APIKey != "" && req.APIKey != p.APIKey) ||
			(len(req.Headers) > 0 && !slices.Equal(req.Headers, p.Headers)) ||
			(requiredID != "" && p.ID != requiredID) {
			return "", fmt.Errorf("endpoint %q already exists with different settings or is disabled", req.Name)
		}
		return p.ID, nil
	}
	if requiredID != "" {
		return "", fmt.Errorf("existing service uses a different endpoint")
	}
	var created api.ThirdPartyProvider
	if err := requestLocalJSON(cmd, http.MethodPost, "/api/providers", req, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", fmt.Errorf("gateway returned an empty endpoint ID")
	}
	return created.ID, nil
}

func newGatewayEndpointCmd() *cobra.Command {
	var opts gatewayEndpointOptions
	cmd := &cobra.Command{
		Use: "add-endpoint NAME --endpoint URL", Short: "Register an OpenAI-compatible endpoint with the gateway",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req, err := opts.request(args[0])
			if err != nil {
				return err
			}
			id, err := ensureGatewayEndpoint(cmd, req, "")
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"id": id, "source": "provider:" + id})
		},
	}
	opts.flags(cmd)
	_ = cmd.MarkFlagRequired("endpoint")
	return cmd
}
