package csghub

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadLFSFileVerifiesSHA256(t *testing.T) {
	const content = "BBBBBBBB"
	sum := sha256.Sum256([]byte(content))
	oid := hex.EncodeToString(sum[:])

	tests := []struct {
		name       string
		destFile   string // incomplete file written by an older version
		partFile   string // partial left at destPath+".part"
		served     string
		size       int64 // 0 means the size is unknown
		wantErr    bool
		wantNoHTTP bool
	}{
		{name: "legacy partial is resumed and verified", destFile: "AAAA", served: content, size: int64(len(content))},
		{name: "legacy partial past the end of the object", destFile: "AAAAAAAAAA", served: content, size: 0},
		{name: "size-correct corrupt file is repaired", destFile: "CCCCCCCC", served: content, size: int64(len(content))},
		{name: "verified complete file needs no request", destFile: content, size: int64(len(content)), wantNoHTTP: true},
		{name: "corrupt response is rejected", served: "CCCCCCCC", size: int64(len(content)), wantErr: true},
		{name: "interrupted verification is retried", partFile: "CCCCCCCC", served: content, size: int64(len(content))},
		{name: "verified partial is finalized without a download", partFile: content, size: int64(len(content)), wantNoHTTP: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&requests, 1)
				http.ServeContent(w, r, "model.bin", time.Time{}, bytes.NewReader([]byte(tt.served)))
			}))
			defer server.Close()

			dest := filepath.Join(t.TempDir(), "model.bin")
			partial := dest + ".part"
			if tt.destFile != "" {
				if err := os.WriteFile(dest, []byte(tt.destFile), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.partFile != "" {
				if err := os.WriteFile(partial, []byte(tt.partFile), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			err := NewClient(server.URL, "").DownloadFile(context.Background(), "ns", "name", "model.bin", dest, true, tt.size, oid, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatal("DownloadFile succeeded, want an integrity error")
				}
				for _, path := range []string{dest, partial} {
					if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
						t.Fatalf("corrupt file was left on disk: %s: %v", path, statErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("DownloadFile error: %v", err)
			}
			if tt.wantNoHTTP {
				if got := atomic.LoadInt32(&requests); got != 0 {
					t.Fatalf("requests = %d, want 0", got)
				}
			}
			data, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != content {
				t.Fatalf("file content = %q, want %q", data, content)
			}
			if _, statErr := os.Stat(partial); !os.IsNotExist(statErr) {
				t.Fatalf("partial file was left on disk: %v", statErr)
			}
		})
	}
}

func TestDownloadLFSFileRejectsTruncatedResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "model.bin", time.Time{}, bytes.NewReader([]byte("BBBB")))
	}))
	defer server.Close()

	dest := filepath.Join(t.TempDir(), "model.bin")
	err := NewClient(server.URL, "").DownloadFile(context.Background(), "ns", "name", "model.bin", dest, true, 8, "", nil)
	if err == nil {
		t.Fatal("DownloadFile succeeded, want a size error")
	}
	for _, path := range []string{dest, dest + ".part"} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("incomplete file was left on disk: %s: %v", path, statErr)
		}
	}
}
