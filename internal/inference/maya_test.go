package inference

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/opencsgs/csglite/internal/mayaruntime"
)

func TestMayaRequiresSelectedCompleteGGUF(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Maya-S-v2-IQ2_XXS")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var gguf bytes.Buffer
	gguf.WriteString("GGUF")
	write := func(value any) {
		if err := binary.Write(&gguf, binary.LittleEndian, value); err != nil {
			t.Fatal(err)
		}
	}
	write(uint32(3))
	write(uint64(0))
	write(uint64(1))
	str := func(value string) { write(uint64(len(value))); gguf.WriteString(value) }
	str("general.architecture")
	write(uint32(8))
	str("glm5-next")
	var m mayaruntime.Manifest
	for _, suffix := range []string{"00001", "00002", "00003"} {
		name := "GLM-5.3-Flash-Maya-S-v2-IQ2_XXS-" + suffix + "-of-00003.gguf"
		if err := os.WriteFile(filepath.Join(dir, name), gguf.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		m.Shards = append(m.Shards, mayaruntime.Shard{Name: name, Size: int64(gguf.Len())})
	}
	for _, dtype := range []string{"", "IQ2_XXS"} {
		found, err := mayaModelDir(root, dtype, m)
		if err != nil || found != dir {
			t.Fatalf("dtype %q: %q, %v", dtype, found, err)
		}
	}
	if _, err := mayaModelDir(root, "Q4_K_M", m); err == nil {
		t.Fatal("accepted different requested quant")
	}
	if err := os.Remove(filepath.Join(dir, m.Shards[2].Name)); err != nil {
		t.Fatal(err)
	}
	if _, err := mayaModelDir(root, "", m); err == nil {
		t.Fatal("accepted missing shard")
	}
}

func TestValidateMayaOptions(t *testing.T) {
	for _, tc := range []struct {
		ctx, parallel, layers int
		cache                 string
		ok                    bool
	}{
		{32768, 1, -1, "", true}, {1048576, 8, -1, "", true}, {32768, 9, -1, "", false}, {1048577, 1, -1, "", false}, {32768, 1, 0, "", false}, {32768, 1, -1, "q8_0", false},
	} {
		err := ValidateMayaOptions(tc.ctx, tc.parallel, tc.layers, "", tc.cache, SpeculativeConfig{})
		if (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestMayaServiceLifecycle(t *testing.T) {
	if addr := os.Getenv("LITE_TEST_MAYA_ADDR"); addr != "" {
		http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer session-key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"ok","model":%q}`, os.Getenv("LITE_TEST_MAYA_MODEL"))
		})
		if err := http.ListenAndServe(addr, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, served := range []string{"expected", "wrong"} {
		t.Run(served, func(t *testing.T) {
			port, err := findFreePort()
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestMayaServiceLifecycle$")
			cmd.Dir = filepath.Join(root, "session")
			if err := os.Mkdir(cmd.Dir, 0700); err != nil {
				t.Fatal(err)
			}
			cmd.Env = append(os.Environ(), "LITE_TEST_MAYA_ADDR=127.0.0.1:"+strconv.Itoa(port), "LITE_TEST_MAYA_MODEL="+served)
			timeout := 10 * time.Second
			if served == "wrong" {
				timeout = 1500 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			engine, err := startMayaService(ctx, cmd, root, "expected", port, "session-key", nil)
			if served == "wrong" {
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("wrong-model readiness: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := engine.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := os.Stat(cmd.Dir); !os.IsNotExist(err) {
				t.Fatalf("session not removed: %v", err)
			}
		})
	}
}
