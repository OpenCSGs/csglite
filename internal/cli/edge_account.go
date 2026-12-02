package cli

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/opencsgs/csglite/pkg/api"
	"github.com/spf13/cobra"
)

// Edge serves approved applications after the CLI exits, using the account
// and gateway configured on the running Lite service.
type edgeAccountOptions struct {
	token, serverURL, gatewayURL string
}

func (o *edgeAccountOptions) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&o.token, "token", "", "save and use this CSGHub user access token")
	cmd.Flags().StringVar(&o.serverURL, "server-url", "", "set the CSGHub platform base URL")
	cmd.Flags().StringVar(&o.gatewayURL, "ai-gateway-url", "", "set the CSGHub AI Gateway base URL for edge serving")
}

func (o edgeAccountOptions) configure(cmd *cobra.Command) error {
	token := strings.TrimSpace(o.token)
	if cmd.Flags().Changed("token") && token == "" {
		return fmt.Errorf("--token cannot be empty")
	}

	var settings api.SettingsUpdateRequest
	if cmd.Flags().Changed("server-url") {
		serverURL := strings.TrimRight(strings.TrimSpace(o.serverURL), "/")
		if !validSharingBaseURL(serverURL) {
			return fmt.Errorf("--server-url must be an HTTP(S) base URL without credentials, query or fragment")
		}
		settings.ServerURL = &serverURL
	}
	if cmd.Flags().Changed("ai-gateway-url") {
		gatewayURL := strings.TrimRight(strings.TrimSpace(o.gatewayURL), "/")
		if !validSharingBaseURL(gatewayURL) {
			return fmt.Errorf("--ai-gateway-url must be an HTTP(S) base URL without credentials, query or fragment")
		}
		settings.AIGatewayURL = &gatewayURL
	}
	// Changing the platform clears its old credentials. Set both destinations
	// before saving the token so it is verified against the selected platform.
	if settings.ServerURL != nil || settings.AIGatewayURL != nil {
		if err := requestLocalJSON(cmd, http.MethodPost, "/api/settings", settings, &struct{}{}); err != nil {
			return err
		}
	}
	if token == "" {
		return nil
	}
	var auth struct {
		Authenticated bool `json:"authenticated"`
	}
	if err := requestLocalJSON(cmd, http.MethodPost, "/api/cloud/auth/token", map[string]string{"token": token}, &auth); err != nil {
		return err
	}
	if !auth.Authenticated {
		return fmt.Errorf("the configured CSGHub server could not authenticate the supplied token")
	}
	return nil
}
