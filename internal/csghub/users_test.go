package csghub

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetTokenDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/token/test-token" {
			t.Fatalf("path = %q, want %q", r.URL.Path, "/api/v1/token/test-token")
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(APIResponse[TokenDetail]{
			Msg: "OK",
			Data: TokenDetail{
				Token:       "test-token",
				TokenName:   "token-name",
				Application: "git",
				UserName:    "alice",
				UserUUID:    "user-1",
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "ignored-by-token-detail")
	detail, err := client.GetTokenDetail(context.Background(), "test-token")
	if err != nil {
		t.Fatalf("GetTokenDetail error: %v", err)
	}
	if detail.UserName != "alice" {
		t.Fatalf("UserName = %q, want %q", detail.UserName, "alice")
	}
	if detail.UserUUID != "user-1" {
		t.Fatalf("UserUUID = %q, want %q", detail.UserUUID, "user-1")
	}
}

func TestGetCurrentUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/token/test-token":
			if got := r.Header.Get("Authorization"); got != "" {
				t.Fatalf("Authorization for token detail = %q, want empty", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(APIResponse[TokenDetail]{
				Msg: "OK",
				Data: TokenDetail{
					Token:       "test-token",
					TokenName:   "token-name",
					Application: "git",
					UserName:    "alice",
					UserUUID:    "user-1",
				},
			})
		case "/api/v1/user/alice":
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Fatalf("Authorization for user = %q, want %q", got, "Bearer test-token")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(APIResponse[User]{
				Msg: "OK",
				Data: User{
					Username: "alice",
					Nickname: "Alice",
					Email:    "alice@example.com",
					UUID:     "user-1",
					Avatar:   "https://example.com/alice.png",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-token")
	user, err := client.GetCurrentUser(context.Background())
	if err != nil {
		t.Fatalf("GetCurrentUser error: %v", err)
	}
	if user.Username != "alice" {
		t.Fatalf("Username = %q, want %q", user.Username, "alice")
	}
	if user.Nickname != "Alice" {
		t.Fatalf("Nickname = %q, want %q", user.Nickname, "Alice")
	}
	if user.Email != "alice@example.com" {
		t.Fatalf("Email = %q, want %q", user.Email, "alice@example.com")
	}
}

func TestGetCurrentUserFallsBackToTokenOwner(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/token/test-token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(APIResponse[TokenDetail]{
				Msg: "OK",
				Data: TokenDetail{
					Token:    "test-token",
					UserName: "alice",
					UserUUID: "user-1",
				},
			})
		case "/api/v1/user/alice":
			http.Error(w, "boom", http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-token")
	user, err := client.GetCurrentUser(context.Background())
	if err != nil {
		t.Fatalf("GetCurrentUser error: %v", err)
	}
	if user.Username != "alice" {
		t.Fatalf("Username = %q, want %q", user.Username, "alice")
	}
	if user.UUID != "user-1" {
		t.Fatalf("UUID = %q, want %q", user.UUID, "user-1")
	}
}

func TestGetBuiltinAPIKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/namespaces/user-1/apikeys/builtin" {
			t.Fatalf("path = %q, want %q", r.URL.Path, "/api/v1/namespaces/user-1/apikeys/builtin")
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer test-token")
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(APIResponse[map[string]any]{
			Msg: "OK",
			Data: map[string]any{
				"api_key": "builtin-key",
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-token")
	apiKey, err := client.GetBuiltinAPIKey(context.Background(), "user-1")
	if err != nil {
		t.Fatalf("GetBuiltinAPIKey error: %v", err)
	}
	if apiKey != "builtin-key" {
		t.Fatalf("apiKey = %q, want builtin-key", apiKey)
	}
}

func TestGetCurrentUserUsesWhoamiFirst(t *testing.T) {
	legacyCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hf/api/whoami-v2":
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Fatalf("Authorization for whoami = %q, want %q", got, "Bearer test-token")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"alice"}`))
		case "/api/v1/token/test-token":
			legacyCalls++
			http.Error(w, `{"code":"AUTH-ERR-5"}`, http.StatusUnauthorized)
		case "/api/v1/user/alice":
			if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
				t.Fatalf("Authorization for user = %q, want %q", got, "Bearer test-token")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(APIResponse[User]{
				Msg: "OK",
				Data: User{
					Username: "alice",
					Nickname: "Alice",
					UUID:     "user-1",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	user, err := NewClient(server.URL, "test-token").GetCurrentUser(context.Background())
	if err != nil {
		t.Fatalf("GetCurrentUser error: %v", err)
	}
	if legacyCalls != 0 {
		t.Fatalf("legacy token endpoint called %d times, want 0", legacyCalls)
	}
	if user.Username != "alice" || user.UUID != "user-1" {
		t.Fatalf("user = %+v, want alice/user-1", user)
	}
}

func TestGetCurrentUserDoesNotFallbackOnWhoamiUnauthorized(t *testing.T) {
	legacyCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hf/api/whoami-v2":
			http.Error(w, `{"code":"AUTH-ERR-5"}`, http.StatusUnauthorized)
		case "/api/v1/token/bad-token":
			legacyCalls++
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	if _, err := NewClient(server.URL, "bad-token").GetCurrentUser(context.Background()); err == nil {
		t.Fatal("expected error for unauthorized token")
	}
	if legacyCalls != 0 {
		t.Fatalf("legacy token endpoint called %d times, want 0", legacyCalls)
	}
}

func TestGetBuiltinAPIKeyRejectsMaskedValue(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(APIResponse[map[string]any]{
			Msg: "OK",
			Data: map[string]any{
				"token": "gk********ab",
			},
		})
	}))
	defer server.Close()

	_, err := NewClient(server.URL, "test-token").GetBuiltinAPIKey(context.Background(), "user-1")
	if !errors.Is(err, ErrBuiltinAPIKeyMasked) {
		t.Fatalf("err = %v, want ErrBuiltinAPIKeyMasked", err)
	}
}

func TestCreateAPIKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/namespaces/ns-1/apikeys" {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization = %q, want Bearer test-token", got)
		}
		var body struct {
			Name   string              `json:"name"`
			Quotas []createAPIKeyQuota `json:"quotas"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body.Name != "csglite-1234" || len(body.Quotas) != 1 || body.Quotas[0].QuotaType != "unlimited" || body.Quotas[0].ValueType != "fee" {
			t.Fatalf("body = %+v", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(APIResponse[map[string]any]{
			Msg:  "OK",
			Data: map[string]any{"token": "gk-plain-secret-key"},
		})
	}))
	defer server.Close()

	key, err := NewClient(server.URL, "test-token").CreateAPIKey(context.Background(), "ns-1", "csglite-1234")
	if err != nil {
		t.Fatalf("CreateAPIKey error: %v", err)
	}
	if key != "gk-plain-secret-key" {
		t.Fatalf("key = %q, want gk-plain-secret-key", key)
	}
}

func TestCreateAPIKeyLimitReached(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"USER-ERR-31","msg":"API key limit reached"}`))
	}))
	defer server.Close()

	_, err := NewClient(server.URL, "test-token").CreateAPIKey(context.Background(), "ns-1", "csglite-1234")
	if !errors.Is(err, ErrAPIKeyLimitReached) {
		t.Fatalf("err = %v, want ErrAPIKeyLimitReached", err)
	}
}

func TestGetBuiltinAPIKeyReturnsNotFoundOnNullData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"msg":"OK","data":null}`))
	}))
	defer server.Close()

	_, err := NewClient(server.URL, "test-token").GetBuiltinAPIKey(context.Background(), "user-1")
	if !errors.Is(err, ErrBuiltinAPIKeyNotFound) {
		t.Fatalf("err = %v, want ErrBuiltinAPIKeyNotFound", err)
	}
}

func TestGetCurrentUserFallsBackOnWhoamiUnsupportedStatuses(t *testing.T) {
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/hf/api/whoami-v2":
					w.WriteHeader(status)
				case "/api/v1/token/test-token":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(APIResponse[TokenDetail]{
						Msg:  "OK",
						Data: TokenDetail{Token: "test-token", UserName: "alice", UserUUID: "user-1"},
					})
				case "/api/v1/user/alice":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(APIResponse[User]{
						Msg:  "OK",
						Data: User{Username: "alice", UUID: "user-1"},
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			user, err := NewClient(server.URL, "test-token").GetCurrentUser(context.Background())
			if err != nil {
				t.Fatalf("GetCurrentUser error: %v", err)
			}
			if user.Username != "alice" || user.UUID != "user-1" {
				t.Fatalf("user = %+v, want alice/user-1", user)
			}
		})
	}
}

func TestListAndDeleteAPIKey(t *testing.T) {
	deleted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Fatalf("Authorization = %q, want Bearer test-token", got)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/namespaces/ns-1/apikeys":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(APIResponse[[]NamespaceAPIKey]{
				Msg: "OK",
				Data: []NamespaceAPIKey{
					{ID: 1, TokenName: "builtin", TokenType: "builtin"},
					{ID: 42, TokenName: "csglite-abc123456789", TokenType: "owner"},
				},
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/namespaces/ns-1/apikeys/42":
			deleted = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"msg":"OK"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-token")
	keys, err := client.ListAPIKeys(context.Background(), "ns-1")
	if err != nil {
		t.Fatalf("ListAPIKeys error: %v", err)
	}
	if len(keys) != 2 || keys[1].ID != 42 || keys[1].TokenName != "csglite-abc123456789" {
		t.Fatalf("keys = %+v", keys)
	}
	if err := client.DeleteAPIKey(context.Background(), "ns-1", 42); err != nil {
		t.Fatalf("DeleteAPIKey error: %v", err)
	}
	if !deleted {
		t.Fatal("DeleteAPIKey did not send DELETE request")
	}
}
