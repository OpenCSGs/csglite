package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/csghub"
)

func TestSearchTruncatesDescriptionOnRuneBoundary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(csghub.ListResponse[csghub.Model]{
			Msg:   "OK",
			Data:  []csghub.Model{{Path: "ns/model", Description: "Qwen" + strings.Repeat("模型", 40)}},
			Total: 1,
		})
	}))
	defer server.Close()

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	config.Reset()
	t.Cleanup(config.Reset)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ServerURL = server.URL

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()

	cmd := newSearchCmd()
	cmd.SetArgs([]string{"model"})
	runErr := cmd.Execute()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}

	if !utf8.Valid(out) {
		t.Fatalf("output is not valid UTF-8: %q", out)
	}
	want := "Qwen" + strings.Repeat("模型", 26) + "模..."
	if !strings.Contains(string(out), want) {
		t.Fatalf("output %q does not contain %q", out, want)
	}
}

func TestTruncateKeepsMultibyteRunes(t *testing.T) {
	got := truncate("ab"+strings.Repeat("模", 130), 120)
	want := "ab" + strings.Repeat("模", 115) + "..."
	if got != want {
		t.Fatalf("truncate() = %q, want %q", got, want)
	}
}
