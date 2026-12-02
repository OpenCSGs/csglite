package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/opencsgs/csglite/ee/edge"
	"github.com/opencsgs/csglite/pkg/api"
	"github.com/spf13/cobra"
)

func newGatewayShareCmd() *cobra.Command {
	var account edgeAccountOptions
	var endpoint gatewayEndpointOptions
	var endpointName, upstreamModel string
	var application edge.SubmitRequest
	cmd := &cobra.Command{
		Use: "share SERVICE", Short: "Submit a gateway model service for review on CSGHub",
		Example: "  csghub-lite gateway share lab-chat --endpoint http://192.168.1.20:8000/v1 --model org/chat --prompt-price 100 --completion-price 200",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			service := strings.TrimSpace(args[0])
			if service == "" {
				return fmt.Errorf("gateway service model ID is required")
			}
			if !cmd.Flags().Changed("name") {
				application.ModelName = service
			}
			if err := validateEdgeApplication(application); err != nil {
				return err
			}

			var upstream *api.ThirdPartyProviderCreateRequest
			if cmd.Flags().Changed("endpoint") {
				upstreamModel = strings.TrimSpace(upstreamModel)
				if upstreamModel == "" {
					return fmt.Errorf("--model is required with --endpoint")
				}
				if !cmd.Flags().Changed("endpoint-name") {
					endpointName = service
				}
				req, err := endpoint.request(endpointName)
				if err != nil {
					return err
				}
				upstream = &req
			}

			if err := account.configure(cmd); err != nil {
				return err
			}

			var status struct {
				SignedIn bool `json:"signed_in"`
				Enabled  bool `json:"enabled"`
			}
			if err := requestLocalJSON(cmd, http.MethodGet, "/api/edge", nil, &status); err != nil {
				return err
			}
			if !status.SignedIn {
				return fmt.Errorf("supply --token or sign in with 'csghub-lite login' before sharing a service")
			}
			pool, err := gatewayServiceForShare(cmd, service, upstream, upstreamModel)
			if err != nil {
				return err
			}
			if !pool.Enabled || !slices.ContainsFunc(pool.InferenceProtocols, edge.SupportsProtocol) {
				return fmt.Errorf("gateway service %q must be enabled and provide a supported inference protocol", service)
			}
			if !status.Enabled {
				if err := requestLocalJSON(cmd, http.MethodPut, "/api/edge", map[string]bool{"enabled": true}, &status); err != nil {
					return fmt.Errorf("enabling edge connector for %q: %w", service, err)
				}
			}
			application.LocalModelID = edge.ModelServiceID(pool.ID)
			if err := printLocalResponse(cmd, http.MethodPost, "/api/edge/applications", application); err != nil {
				return fmt.Errorf("sharing gateway service %q (check 'csghub-lite edge applications' for submission status): %w", service, err)
			}
			return nil
		},
	}
	account.flags(cmd)
	endpoint.flags(cmd)
	cmd.Flags().StringVar(&endpointName, "endpoint-name", "", "gateway endpoint name (defaults to SERVICE)")
	cmd.Flags().StringVar(&upstreamModel, "model", "", "upstream model ID for --endpoint")
	cmd.MarkFlagsRequiredTogether("model", "endpoint")
	addEdgeApplicationFlags(cmd, &application)
	cmd.Flags().Lookup("name").Usage = "public model name (defaults to SERVICE)"
	cmd.PreRunE = func(cmd *cobra.Command, _ []string) error {
		for _, flag := range []string{"endpoint-name", "api-key", "header"} {
			if cmd.Flags().Changed(flag) && !cmd.Flags().Changed("endpoint") {
				return fmt.Errorf("--%s requires --endpoint", flag)
			}
		}
		return nil
	}
	return cmd
}

func gatewayServiceForShare(cmd *cobra.Command, service string, upstream *api.ThirdPartyProviderCreateRequest, model string) (api.ProviderPool, error) {
	var list api.ProviderPoolsResponse
	var pool api.ProviderPool
	if err := requestLocalJSON(cmd, http.MethodGet, servicesPath, nil, &list); err != nil {
		return pool, err
	}
	for _, p := range list.Pools {
		if p.Model == service {
			pool = p
			break
		}
	}
	if upstream == nil {
		if pool.ID == "" {
			return pool, fmt.Errorf("unknown gateway service %q (see 'gateway services' or supply --endpoint and --model)", service)
		}
		return pool, nil
	}

	var requiredID string
	if pool.ID != "" {
		if !pool.Enabled || len(pool.Members) != 1 || pool.Members[0].Disabled || !strings.HasPrefix(pool.Members[0].Source, "provider:") {
			return pool, fmt.Errorf("gateway service %q already exists with a different configuration", service)
		}
		requiredID = strings.TrimPrefix(pool.Members[0].Source, "provider:")
	}
	id, err := ensureGatewayEndpoint(cmd, *upstream, requiredID)
	if err != nil {
		return pool, err
	}
	if pool.ID != "" {
		// An existing binding may use a renamed model. Check its upstream ID
		// without selecting a new model on a conflicting service.
		var selected api.TagsResponse
		if err := requestLocalJSON(cmd, http.MethodGet, "/api/tags?provider="+url.QueryEscape(id), nil, &selected); err != nil {
			return pool, err
		}
		original := pool.Members[0].Model
		for _, m := range selected.Models {
			if m.Model == original && m.Origin != "" {
				original = m.Origin
				break
			}
		}
		if original != model {
			return pool, fmt.Errorf("gateway service %q already uses a different model", service)
		}
		return pool, nil
	}
	// The catalog validates the upstream ID and returns the configured model
	// alias when a previously selected model has been renamed in the gateway.
	var selected api.ModelInfo
	path := "/api/tags/manage?provider=" + url.QueryEscape(id)
	if err := requestLocalJSON(cmd, http.MethodPost, path, api.ProviderTagModelRequest{Model: model}, &selected); err != nil {
		return pool, fmt.Errorf("selecting model %q on endpoint %q: %w", model, upstream.Name, err)
	}
	if selected.Model == "" {
		return pool, fmt.Errorf("endpoint %q returned an empty model ID", upstream.Name)
	}
	req := api.ProviderPoolCreateRequest{
		Name: service, Model: service, Category: "chat", Policy: "fixed",
		Members: []api.ProviderPoolMember{{ID: uuid.NewString(), Source: "provider:" + id, Model: selected.Model, Weight: 100}},
	}
	err = requestLocalJSON(cmd, http.MethodPost, servicesPath, req, &pool)
	return pool, err
}
