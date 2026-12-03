package cli

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/pkg/api"
)

func TestCLIImportLocal(t *testing.T) {
	for _, kind := range []string{"directory", "archive", "weights"} {
		t.Run(kind, func(t *testing.T) {
			serveCLI(t, func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("local import made an HTTP request: %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusInternalServerError)
			})
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			cfg.ModelDir = filepath.Join(t.TempDir(), "library")
			source := t.TempDir()
			expectedPath := "model.gguf"
			switch kind {
			case "directory":
				expectedPath = "weights/model.gguf"
				for name, data := range map[string]string{
					"weights/model.gguf": "data",
					"config.json":        "{}",
					".git/config":        "ignored",
					"README.md":          "---\ndescription: Test model description\nlicense: apache-2.0\n---\n",
				} {
					writeImportFixture(t, filepath.Join(source, filepath.FromSlash(name)), []byte(data))
				}
			case "archive":
				var archive bytes.Buffer
				writer := zip.NewWriter(&archive)
				f, err := writer.Create("wrapped/" + expectedPath)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.Write([]byte("data")); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				source = filepath.Join(source, "model.zip")
				writeImportFixture(t, source, archive.Bytes())
			case "weights":
				source = filepath.Join(source, " "+expectedPath)
				writeImportFixture(t, source, []byte("data"))
			}
			out, err := runModelCLI([]string{"import", "org/model", source}, "")
			if err != nil {
				t.Fatal(err)
			}
			var result api.ModelUploadResponse
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			if result.Status != "success" || result.Model != "org/model" || result.Details.Format != "gguf" {
				t.Fatalf("unexpected import result: %s", out)
			}
			if kind == "directory" && (result.Details.Description != "Test model description" || result.Details.License != "apache-2.0") {
				t.Fatalf("model card metadata missing from output: %s", out)
			}
			var entry api.ModelFileEntry
			for _, file := range result.Files {
				if file.Path == expectedPath {
					entry = file
				}
			}
			want := api.ModelFileEntry{
				Path:        expectedPath,
				Size:        4,
				SHA256:      fmt.Sprintf("%x", sha256.Sum256([]byte("data"))),
				DownloadURL: "/api/models/org/model/files/" + expectedPath,
			}
			if entry != want {
				t.Fatalf("file entry %+v, want %+v", entry, want)
			}
			modelDir := filepath.Join(cfg.ModelDir, "org", "model")
			data, err := os.ReadFile(filepath.Join(modelDir, filepath.FromSlash(expectedPath)))
			if err != nil || string(data) != "data" {
				t.Fatalf("installed weights %q, error %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(modelDir, ".git")); !os.IsNotExist(err) {
				t.Fatalf("expected .git to be omitted, stat error %v", err)
			}
			if _, err := os.Stat(source); err != nil {
				t.Fatalf("source after import: %v", err)
			}
		})
	}
}

func TestCLIImportProtectsExistingModel(t *testing.T) {
	setupCLIConfigHome(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "model.gguf")
	writeImportFixture(t, source, []byte("old"))
	args := []string{"import", "org/model", source}
	if _, err := runModelCLI(args, ""); err != nil {
		t.Fatal(err)
	}
	writeImportFixture(t, source, []byte("new"))
	if _, err := runModelCLI(args, ""); err == nil || !strings.Contains(err.Error(), "model already exists") {
		t.Fatalf("duplicate import error = %v", err)
	}
	overwrite := append(args, "--overwrite")
	deployments := filepath.Join(cfg.StorageDir(), "cluster", "deployments.json")
	writeImportFixture(t, deployments, []byte(`{"version":1,"assignments":{"id":{"name":"managed","repository":"org/model","artifact_source":"opencsg","desired":"running","status":{"phase":"running"}}}}`))
	if _, err := runModelCLI(overwrite, ""); err == nil || !strings.Contains(err.Error(), "used by managed deployment managed") {
		t.Fatalf("managed overwrite error = %v", err)
	}
	installed := filepath.Join(cfg.ModelDir, "org", "model", "model.gguf")
	if data, err := os.ReadFile(installed); err != nil || string(data) != "old" {
		t.Fatalf("weights after refused overwrite %q, error %v", data, err)
	}
	if err := os.Remove(deployments); err != nil {
		t.Fatal(err)
	}
	if _, err := runModelCLI(overwrite, ""); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(installed); err != nil || string(data) != "new" {
		t.Fatalf("weights after overwrite %q, error %v", data, err)
	}
}

func writeImportFixture(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
