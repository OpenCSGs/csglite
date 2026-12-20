package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSystemOnePostsModelAndToken(t *testing.T) {
	var path, token string
	var body map[string]any
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		token = r.Header.Get("Authorization")
		data, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		_, _ = w.Write([]byte(`{"answers":{},"usage":{"input_tokens":3}}`))
	}))
	defer apiServer.Close()

	svc := NewService(apiServer.URL)
	data, err := svc.SystemOne(context.Background(), "test-key", "jev-1.13", []byte(`{"state":"hello","questions":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1/systemone" {
		t.Fatalf("path = %q, want /v1/systemone", path)
	}
	if token != "Bearer test-key" {
		t.Fatalf("Authorization = %q", token)
	}
	if body["model"] != "jev-1.13" || body["state"] != "hello" {
		t.Fatalf("body = %#v", body)
	}
	if string(data) != `{"answers":{},"usage":{"input_tokens":3}}` {
		t.Fatalf("data = %q", data)
	}
}

func TestSystemOneReturnsStatusError(t *testing.T) {
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("not found"))
	}))
	defer apiServer.Close()

	svc := NewService(apiServer.URL)
	_, err := svc.SystemOne(context.Background(), "", "jev-1.13", []byte(`{"state":"x"}`))
	var statusErr *StatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != http.StatusNotFound || statusErr.Message() != "not found" {
		t.Fatalf("err = %v", err)
	}
}

func TestSystemOneRequiresBaseURL(t *testing.T) {
	svc := NewService("")
	if _, err := svc.SystemOne(context.Background(), "", "jev-1.13", []byte(`{}`)); err == nil {
		t.Fatal("expected an error without a gateway URL")
	}
}

func TestSystemOneRespectsInferenceTokenProviderOn401(t *testing.T) {
	calls := 0
	apiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.Header.Get("Authorization") {
		case "Bearer manual-key":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("invalid manual key"))
		case "Bearer oauth-at-1":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("expired"))
		case "Bearer oauth-at-2":
			_, _ = w.Write([]byte(`{"answers":{"ok":true}}`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer apiServer.Close()

	svc := NewService(apiServer.URL)
	// Account token provider is set, while inference token provider blocks
	// retrying when a manual API key is active.
	svc.SetTokenProvider(func(ctx context.Context, rejected string) (string, error) {
		return "oauth-at-2", nil
	})
	svc.SetInferenceTokenProvider(func(ctx context.Context, rejected string) (string, error) {
		if rejected == "manual-key" {
			return "", nil
		}
		return "oauth-at-2", nil
	})

	if _, err := svc.SystemOne(context.Background(), "manual-key", "jev-1.13", []byte(`{}`)); err == nil {
		t.Fatal("expected 401 for invalid manual key without falling back to OAuth")
	}
	if calls != 1 {
		t.Fatalf("manual key 401 must not retry with OAuth token, got %d calls", calls)
	}

	calls = 0
	data, err := svc.SystemOne(context.Background(), "oauth-at-1", "jev-1.13", []byte(`{}`))
	if err != nil {
		t.Fatalf("expected OAuth 401 to refresh and succeed, got %v", err)
	}
	if calls != 2 || string(data) != `{"answers":{"ok":true}}` {
		t.Fatalf("unexpected retry outcome: calls=%d data=%q", calls, data)
	}
}
