package csghub

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBrowserLoginTokenVerifiesOwner(t *testing.T) {
	for _, scenario := range []string{"reuse", "create", "masked", "wrong_owner", "invalid_jwt", "expired", "limit_reached"} {
		t.Run(scenario, func(t *testing.T) {
			creates := 0
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/hf/api/whoami-v2":
					auth := r.Header.Get("Authorization")
					switch auth {
					case "Bearer sso-jwt":
						if scenario == "invalid_jwt" {
							w.WriteHeader(401)
							return
						}
						_, _ = w.Write([]byte(`{"name":"alice"}`))
					case "Bearer account-token":
						owner := "alice"
						if scenario == "wrong_owner" {
							owner = "bob"
						}
						_, _ = w.Write([]byte(`{"name":"` + owner + `"}`))
					default:
						w.WriteHeader(401)
					}
				case r.URL.Path == "/api/v1/user/alice/tokens":
					if got := r.URL.Query().Get("app"); got != "git" {
						t.Errorf("tokens app query = %q, want git", got)
					}
					tokens := []map[string]string{{"token": "account-token", "application": "git"}}
					switch scenario {
					case "create":
						tokens = nil
					case "masked", "limit_reached":
						tokens = []map[string]string{{"token": "ac********en", "application": "git"}}
					case "expired":
						tokens[0]["expire_at"] = "2020-01-01T00:00:00Z"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": tokens})
				case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/v1/token/git/csglite-"):
					creates++
					if scenario == "limit_reached" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"code":"USER-ERR-32","msg":"Access token limit reached"}`))
						return
					}
					_, _ = w.Write([]byte(`{"data":{"token":"account-token"}}`))
				case strings.HasPrefix(r.URL.Path, "/api/v1/user/"):
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"username": strings.TrimPrefix(r.URL.Path, "/api/v1/user/")}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer hub.Close()
			token, err := NewClient(hub.URL, "sso-jwt").BrowserLoginToken(t.Context())
			if scenario == "limit_reached" {
				if !errors.Is(err, ErrAccessTokenLimitReached) || token != "" {
					t.Fatalf("got token=%q err=%v, want ErrAccessTokenLimitReached", token, err)
				}
				return
			}
			rejected := scenario == "wrong_owner" || scenario == "invalid_jwt"
			if rejected {
				if err == nil || token != "" {
					t.Fatal("accepted an unverified or mismatched identity")
				}
				return
			}
			if err != nil || token != "account-token" {
				t.Fatalf("login failed: %v", err)
			}
			wantCreates := 0
			if scenario == "create" || scenario == "masked" || scenario == "expired" {
				wantCreates = 1
			}
			if creates != wantCreates {
				t.Fatalf("created %d credentials, want %d", creates, wantCreates)
			}
		})
	}
}
