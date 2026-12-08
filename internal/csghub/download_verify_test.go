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
	"testing"
	"time"
)

func TestDownloadLFSFileVerifiesSHA256(t *testing.T) {
	const content = "BBBBBBBB"
	sum := sha256.Sum256([]byte(content))
	oid := hex.EncodeToString(sum[:])

	tests := []struct {
		name    string
		partial string // left over from an earlier pull
		served  string
		wantErr bool
	}{
		{name: "stale partial is downloaded again", partial: "AAAA", served: content},
		{name: "stale partial past the end of the object", partial: "AAAAAAAAAA", served: content},
		{name: "corrupt response is rejected", served: "CCCCCCCC", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "model.bin", time.Time{}, bytes.NewReader([]byte(tt.served)))
			}))
			defer server.Close()

			dest := filepath.Join(t.TempDir(), "model.bin")
			size := int64(len(content))
			if tt.partial != "" {
				if err := os.WriteFile(dest, []byte(tt.partial), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if int64(len(tt.partial)) > size {
				size = 0 // size unknown: the server answers the Range with 416
			}

			err := NewClient(server.URL, "").DownloadFile(context.Background(), "ns", "name", "model.bin", dest, true, size, oid, nil)
			if tt.wantErr {
				if err == nil {
					t.Fatal("DownloadFile succeeded, want checksum error")
				}
				if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
					t.Fatalf("corrupt file was left on disk: %v", statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("DownloadFile error: %v", err)
			}
			data, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != content {
				t.Fatalf("file content = %q, want %q", data, content)
			}
		})
	}
}
