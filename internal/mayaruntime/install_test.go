package mayaruntime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestSelectDevices(t *testing.T) {
	output := "0, GPU-aaa, 8.6, 580.1\n1, GPU-bbb, 8.0, 574.5\n2, GPU-ccc, 8.9, 580.1\n3, GPU-ddd, 8.0, 575.18\n"
	manifest := Manifest{MinDriver: 575, SM: []string{"8.0", "8.6"}}
	for _, tc := range []struct {
		mask       string
		restricted bool
		want       []string
	}{
		{"", false, []string{"GPU-aaa", "GPU-ddd"}}, {"3,0", true, []string{"GPU-ddd", "GPU-aaa"}}, {"3,-1,0", true, []string{"GPU-ddd"}}, {"GPU-dd", true, []string{"GPU-ddd"}}, {"0,1,2", true, []string{"GPU-aaa"}}, {"", true, nil}, {"-1", true, nil},
	} {
		got, err := selectDevices(output, tc.mask, tc.restricted, manifest)
		if (err != nil) != (tc.want == nil) || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("mask %q, restricted %t: %v, %v", tc.mask, tc.restricted, got, err)
		}
	}
}

func TestBlackwellPackageRespectsVisibility(t *testing.T) {
	output := "0, GPU-ampere, 8.0, 580.1\n1, GPU-g4, 12.0, 580.1\n"
	m := Manifest{SM: []string{"12.0"}, MinDriver: 575}
	for _, tc := range []struct {
		mask string
		ok   bool
	}{{"0", false}, {"1", true}, {"GPU-g4", true}, {"0,1", true}, {"", false}} {
		devices, err := selectDevices(output, tc.mask, true, m)
		if (err == nil) != tc.ok || (tc.ok && !reflect.DeepEqual(devices, []string{"GPU-g4"})) {
			t.Errorf("mask %q: %v, %v", tc.mask, devices, err)
		}
	}
}

func TestInstallActivationAndBadUpgrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux package uses tar and POSIX executable modes")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ldd"), []byte("#!/bin/sh\necho libc.so\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := Manifest{SchemaVersion: 1, Tag: "v1.0.0", OS: "linux", Arch: "amd64", SM: []string{"8.6"}, MinDriver: 575, File: "package.tar.gz"}
	for _, name := range []string{"a.gguf", "b.gguf", "c.gguf"} {
		m.Shards = append(m.Shards, Shard{Name: name, Size: 1, Digests: []string{strings.Repeat("0", 64)}})
	}
	metadata, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tarball := tar.NewWriter(gz)
	for name, body := range map[string]string{"runtime.json": string(metadata), "python/bin/python3": "#!/bin/sh\nexit 0\n", "bin/maya": "#!/bin/sh\nexit 0\n"} {
		if err = tarball.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err = tarball.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err = tarball.Close(); err != nil {
		t.Fatal(err)
	}
	if err = gz.Close(); err != nil {
		t.Fatal(err)
	}
	m.Size = int64(buf.Len())
	m.SHA256 = fmt.Sprintf("%x", sha256.Sum256(buf.Bytes()))
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; _, _ = w.Write(buf.Bytes()) }))
	defer server.Close()
	root := t.TempDir()
	for i := 0; i < 2; i++ {
		if err := activate(context.Background(), root, server.URL+"/", m); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 1 {
		t.Fatalf("downloaded identical release %d times", requests)
	}
	m.Tag = "v1.0.1"
	m.SHA256 = strings.Repeat("a", 64)
	if err := activate(context.Background(), root, server.URL+"/", m); err == nil {
		t.Fatal("activated corrupt release")
	}
	cached := filepath.Join(Directory(root), m.Tag+"-"+m.SHA256)
	if err := os.Mkdir(cached, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cached, "runtime.json"), metadata, 0600); err != nil {
		t.Fatal(err)
	}
	if err := activate(context.Background(), root, server.URL+"/", m); err == nil {
		t.Fatal("activated mismatched cached release")
	}
	active, _, err := Installed(root)
	if err != nil || active.Tag != "v1.0.0" {
		t.Fatalf("previous release lost: %v, %v", active, err)
	}
}
