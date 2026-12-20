package cli

import (
	"fmt"
	"net/http"
	"time"

	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/spf13/cobra"
)

func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Sign out of CSGHub and revoke the active OAuth session",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}

			// If a local service is running, let it revoke the session, clear
			// config.json, and invalidate in-memory caches atomically.
			baseURL := serverBaseURL(cfg)
			serverHandled := false
			if serverHealthy(baseURL) {
				req, reqErr := http.NewRequestWithContext(cmd.Context(), http.MethodDelete, baseURL+"/api/cloud/auth/token", nil)
				if reqErr == nil {
					resp, doErr := (&http.Client{Timeout: 10 * time.Second}).Do(req)
					if doErr == nil {
						_ = resp.Body.Close()
						if resp.StatusCode >= 200 && resp.StatusCode < 300 {
							serverHandled = true
						}
					}
				}
			}

			if !serverHandled {
				if mgr, mgrErr := cloudauth.DefaultManager(); mgrErr == nil {
					if err := mgr.RevokeAndDelete(cmd.Context()); err != nil {
						return fmt.Errorf("clearing OAuth session: %w", err)
					}
				}
				cfg.Token = ""
				cfg.OpenCSGAPIKey = ""
				if err := config.Save(cfg); err != nil {
					return fmt.Errorf("saving config: %w", err)
				}
				warnIfAuthReloadFailed(cfg)
			}

			fmt.Println("Signed out of CSGHub.")
			return nil
		},
	}
}
