package registry

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestDownloadOnceResumesOnlyValidPartialResponse(t *testing.T) {
	content := []byte("complete")
	sum := fmt.Sprintf("%x", sha256.Sum256(content))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=3-" {
			t.Errorf("Range = %q, want bytes=3-", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 3-7/8")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[3:])
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(dest+".part", content[:3], 0o644); err != nil {
		t.Fatal(err)
	}
	client := NewClient(server.URL, "", "")
	if err := client.DownloadOnce(context.Background(), server.URL, dest, int64(len(content)), sum, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(dest)
	if err != nil || string(body) != string(content) {
		t.Fatalf("downloaded body = %q, %v", body, err)
	}
}

func TestDownloadOnceWithTokenProviderRefreshesOn401(t *testing.T) {
	content := []byte("private-dataset-payload")
	sum := fmt.Sprintf("%x", sha256.Sum256(content))
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") == "Bearer expired-at" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer refreshed-at" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
	}))
	defer server.Close()

	current := "expired-at"
	client := NewClientWithTokenProvider(server.URL, func(ctx context.Context, rejected string) (string, error) {
		if rejected == "expired-at" {
			current = "refreshed-at"
		}
		return current, nil
	}, "")

	dest := filepath.Join(t.TempDir(), "dataset.bin")
	if err := client.DownloadOnce(context.Background(), server.URL+"/csg/datasets/org/ds/resolve/main/dataset.bin", dest, int64(len(content)), sum, nil); err != nil {
		t.Fatalf("DownloadOnce() error = %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 requests (initial 401 + refreshed retry), got %d", calls)
	}
	body, err := os.ReadFile(dest)
	if err != nil || string(body) != string(content) {
		t.Fatalf("downloaded body = %q, %v", body, err)
	}
}
