package cli

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/opencsgs/csglite/internal/cloudauth"
	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
	"github.com/spf13/cobra"
)

var cliOAuthHTTPClient *http.Client

func newLoginCmd() *cobra.Command {
	var (
		token  string
		noOpen bool
	)

	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in to CSGHub (OAuth browser login with access token fallback)",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}

			token = strings.TrimSpace(token)
			if token == "" && isInteractiveInput(os.Stdin) {
				usedOAuth, oauthErr := runCLIOAuthLogin(cmd.Context(), cfg, noOpen)
				if oauthErr != nil {
					return oauthErr
				}
				if usedOAuth {
					return nil
				}
				fmt.Printf("OAuth browser login is not yet enabled on %s; falling back to access token login.\n", cfg.DisplayURL())
				fmt.Printf("Create a token at: %s/settings/access-token\n", strings.TrimRight(cfg.DisplayURL(), "/"))
			}

			if token == "" {
				fmt.Print("Enter your CSGHub access token: ")
				reader := bufio.NewReader(os.Stdin)
				input, err := reader.ReadString('\n')
				if err != nil && !errors.Is(err, io.EOF) {
					return fmt.Errorf("reading token: %w", err)
				}
				token = strings.TrimSpace(input)
			}

			if token == "" {
				return fmt.Errorf("token cannot be empty")
			}

			cfg.Token = token
			cfg.OpenCSGAPIKey = ""
			if err := config.Save(cfg); err != nil {
				return fmt.Errorf("saving config: %w", err)
			}
			if mgr, mgrErr := cloudauth.DefaultManager(); mgrErr == nil {
				_ = mgr.RevokeAndDelete(cmd.Context())
			}
			warnIfTokenSyncFailed(cfg)

			fmt.Println("Token saved successfully.")
			return nil
		},
	}

	cmd.Flags().StringVar(&token, "token", "", "CSGHub access token (skips browser OAuth login)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "print the OAuth authorization URL instead of opening a browser")
	return cmd
}

var isInteractiveInput = func(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

type cliOAuthCallbackResult struct {
	code     string
	state    string
	iss      string
	errCode  string
	hasCode  bool
	hasState bool
	hasIss   bool
}

func runCLIOAuthLogin(ctx context.Context, cfg *config.Config, noOpen bool) (bool, error) {
	serverURL := config.NormalizeOAuthServerURL(cfg.ServerURL)
	meta, err := csghub.DiscoverOAuthMetadata(ctx, cliOAuthHTTPClient, serverURL, cfg.DisplayURL())
	if err != nil || meta == nil {
		return false, nil
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false, fmt.Errorf("starting local OAuth callback listener: %w", err)
	}
	defer ln.Close()

	redirectURI := "http://" + ln.Addr().String() + csghub.OAuthCallbackPath
	verifier, challenge, err := csghub.GeneratePKCE()
	if err != nil {
		return false, fmt.Errorf("generating PKCE challenge: %w", err)
	}
	state, err := csghub.GenerateOAuthState()
	if err != nil {
		return false, fmt.Errorf("generating OAuth state: %w", err)
	}
	clientID := config.EffectiveOAuthClientID()
	authorizeURL, err := csghub.BuildAuthorizeURL(meta, clientID, redirectURI, challenge, state, "*")
	if err != nil {
		return false, nil
	}

	portalURL, ready, err := csghub.PreflightAuthorize(ctx, cliOAuthHTTPClient, authorizeURL, redirectURI, meta.Issuer, cfg.DisplayURL())
	if err != nil || !ready {
		return false, nil
	}

	cbCh := make(chan cliOAuthCallbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+csghub.OAuthCallbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := cliOAuthCallbackResult{
			code:     strings.TrimSpace(q.Get("code")),
			state:    q.Get("state"),
			iss:      q.Get("iss"),
			errCode:  strings.TrimSpace(q.Get("error")),
			hasCode:  len(q["code"]) == 1,
			hasState: len(q["state"]) == 1,
			hasIss:   len(q["iss"]) == 1,
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// Ignore stray or prefetched requests that do not carry this login's
		// state token so they cannot abort an in-progress browser login.
		if !res.hasState || subtle.ConstantTimeCompare([]byte(res.state), []byte(state)) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Invalid login state</title></head><body style="font-family:system-ui;display:grid;place-items:center;height:100vh;margin:0"><p>Invalid or expired login state. Please return to your browser sign-in flow.</p><script>history.replaceState(null,"",location.pathname);</script></body></html>`)
			return
		}
		select {
		case cbCh <- res:
		default:
		}
		w.WriteHeader(http.StatusOK)
		if res.errCode != "" || !res.hasCode || res.code == "" {
			_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Login failed</title></head><body style="font-family:system-ui;display:grid;place-items:center;height:100vh;margin:0"><p>Login was cancelled or failed. You can close this window and return to your terminal.</p><script>history.replaceState(null,"",location.pathname);</script></body></html>`)
			return
		}
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><title>Login complete</title></head><body style="font-family:system-ui;display:grid;place-items:center;height:100vh;margin:0"><p>Login complete. You can close this window and return to your terminal.</p><script>history.replaceState(null,"",location.pathname);window.close();</script></body></html>`)
	})
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	fmt.Printf("Open this URL in your browser to sign in to %s:\n\n  %s\n\n", cfg.DisplayURL(), portalURL)
	if !noOpen {
		if openErr := openBrowserFunc(portalURL); openErr != nil {
			fmt.Fprintf(os.Stderr, "Could not open browser automatically (%v); please copy the URL above.\n", openErr)
		}
	}
	fmt.Println("Waiting for browser authorization...")

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	var cb cliOAuthCallbackResult
	select {
	case cb = <-cbCh:
	case <-waitCtx.Done():
		return true, fmt.Errorf("OAuth login timed out or was cancelled: %w", waitCtx.Err())
	}

	if !cb.hasState || subtle.ConstantTimeCompare([]byte(cb.state), []byte(state)) != 1 {
		return true, errors.New("OAuth callback state mismatch")
	}
	if !cb.hasIss || cb.iss != meta.Issuer {
		return true, errors.New("OAuth callback issuer mismatch")
	}
	if cb.errCode != "" {
		return true, fmt.Errorf("OAuth authorization failed (%s)", cb.errCode)
	}
	if !cb.hasCode || cb.code == "" {
		return true, errors.New("OAuth callback missing authorization code")
	}

	tok, err := csghub.ExchangeOAuthCode(ctx, cliOAuthHTTPClient, meta.TokenEndpoint, clientID, cb.code, redirectURI, verifier)
	if err != nil {
		return true, fmt.Errorf("exchanging OAuth authorization code: %w", err)
	}

	now := time.Now().UTC()
	session := &config.OAuthSession{
		ID:                 uuid.NewString(),
		ServerURL:          serverURL,
		Issuer:             meta.Issuer,
		ClientID:           clientID,
		TokenEndpoint:      meta.TokenEndpoint,
		RevocationEndpoint: meta.RevocationEndpoint,
		AccessToken:        tok.AccessToken,
		RefreshToken:       tok.RefreshToken,
		ExpiresAt:          now.Add(time.Duration(tok.ExpiresIn) * time.Second),
		Scope:              strings.TrimSpace(tok.Scope),
		UpdatedAt:          now,
	}

	mgr, err := cloudauth.DefaultManager()
	if err != nil {
		_ = csghub.RevokeOAuthToken(context.WithoutCancel(ctx), cliOAuthHTTPClient, session.RevocationEndpoint, session.ClientID, session.RefreshToken, "refresh_token")
		return true, fmt.Errorf("initializing OAuth credential store: %w", err)
	}

	verifyClient := csghub.NewClient(serverURL, tok.AccessToken)
	user, err := verifyClient.GetCurrentUser(ctx)
	if err != nil || user == nil || strings.TrimSpace(user.Username) == "" {
		mgr.RevokeSessionBestEffort(ctx, session)
		if err == nil {
			err = errors.New("empty user profile")
		}
		return true, fmt.Errorf("verifying OAuth identity: %w", err)
	}
	session.UserUUID = strings.TrimSpace(user.UUID)
	session.Username = strings.TrimSpace(user.Username)

	prevOAuth, err := mgr.SaveSessionReturningPrevious(ctx, session)
	if err != nil {
		mgr.RevokeSessionBestEffort(ctx, session)
		return true, fmt.Errorf("saving OAuth session: %w", err)
	}

	previousToken, previousAPIKey := cfg.Token, cfg.OpenCSGAPIKey
	cfg.Token = ""
	cfg.OpenCSGAPIKey = ""
	if err := config.Save(cfg); err != nil {
		cfg.Token, cfg.OpenCSGAPIKey = previousToken, previousAPIKey
		if prevOAuth != nil {
			_, _ = mgr.SaveSessionReturningPrevious(ctx, prevOAuth)
		} else {
			_, _ = mgr.DeleteSession(ctx)
		}
		mgr.RevokeSessionBestEffort(ctx, session)
		return true, fmt.Errorf("updating config: %w", err)
	}
	if prevOAuth != nil && !prevOAuth.SameGrant(*session) {
		mgr.RevokeSessionBestEffort(ctx, prevOAuth)
	}
	warnIfAuthReloadFailed(cfg)

	fmt.Printf("Signed in as %s via OAuth.\n", session.Username)
	return true, nil
}
