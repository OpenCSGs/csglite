package mayaruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"time"
)

const mirror = "https://opencsg-public-resource.oss-cn-beijing.aliyuncs.com/maya-releases"

func fetch(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	return resp.Body, nil
}

func downloadArchive(ctx context.Context, url, path string, m Manifest) error {
	body, err := fetch(ctx, url)
	if err != nil {
		return err
	}
	defer body.Close()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, m.Size+1))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return fmt.Errorf("Maya archive size or SHA256 mismatch")
	}
	return nil
}

func Install(ctx context.Context, storage string) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return fmt.Errorf("Maya requires Linux x86_64")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	base := strings.TrimRight(os.Getenv("CSGHUB_LITE_MAYA_MIRROR"), "/")
	if base == "" {
		base = mirror
		// G4 uses its own native CUDA binary. Respect CUDA_VISIBLE_DEVICES
		// when selecting the package on machines with different GPU types.
		if _, probeErr := Devices(ctx, Manifest{OS: "linux", Arch: "amd64", SM: []string{"12.0"}}); probeErr == nil {
			base += "/sm120"
		}
	}
	pointer, err := fetch(ctx, base+"/latest")
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(pointer, 128))
	pointer.Close()
	if err != nil {
		return err
	}
	tag := strings.TrimSpace(string(raw))
	if !releaseTag.MatchString(tag) {
		return fmt.Errorf("invalid Maya release pointer")
	}
	url := base + "/" + tag + "/"
	body, err := fetch(ctx, url+"manifest.json")
	if err != nil {
		return err
	}
	var m Manifest
	err = json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&m)
	body.Close()
	if err != nil {
		return err
	}
	digest, err := hex.DecodeString(m.SHA256)
	if !m.valid() || m.Tag != tag || m.Size <= 0 || len(digest) != 32 || err != nil || m.File == "" || filepath.Base(m.File) != m.File || !strings.HasSuffix(m.File, ".tar.gz") {
		return fmt.Errorf("invalid Maya release manifest")
	}
	if _, err = Devices(ctx, m); err != nil {
		return err
	}
	return activate(ctx, storage, url, m)
}

func activate(ctx context.Context, storage, url string, m Manifest) error {
	var err error
	root := Directory(storage)
	if err = os.MkdirAll(root, 0700); err != nil {
		return err
	}
	name := m.Tag + "-" + m.SHA256
	dest := filepath.Join(root, name)
	if _, dir, e := Installed(storage); e == nil && dir == dest {
		return CheckLibraries(ctx, dir)
	}
	tmp, err := os.MkdirTemp(root, ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "download.tgz")
	staging := filepath.Join(tmp, "package")
	if _, err = os.Stat(dest); os.IsNotExist(err) {
		if err = downloadArchive(ctx, url+m.File, archive, m); err != nil {
			return err
		}
		if err = os.Mkdir(staging, 0700); err != nil {
			return err
		}
		if out, e := exec.CommandContext(ctx, "tar", "--no-same-owner", "-xzf", archive, "-C", staging).CombinedOutput(); e != nil {
			return fmt.Errorf("extract Maya: %w (%s)", e, out)
		}
		if err = checkPackage(ctx, staging, tmp, m); err != nil {
			return err
		}
		if err = os.Rename(staging, dest); err != nil {
			if e := checkPackage(ctx, dest, tmp, m); e != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	} else if err = checkPackage(ctx, dest, tmp, m); err != nil {
		return err
	}
	link := filepath.Join(tmp, "current")
	if err = os.Symlink(name, link); err != nil {
		return err
	}
	return os.Rename(link, filepath.Join(root, "current"))
}

func checkPackage(ctx context.Context, dir, tmp string, m Manifest) error {
	content, e := os.ReadFile(filepath.Join(dir, "runtime.json"))
	if e != nil {
		return e
	}
	var inner Manifest
	if json.Unmarshal(content, &inner) != nil || !inner.valid() || inner.OS != m.OS || inner.Arch != m.Arch || inner.MinDriver != m.MinDriver || inner.Tag != m.Tag || !reflect.DeepEqual(inner.Shards, m.Shards) || !reflect.DeepEqual(inner.SM, m.SM) {
		return fmt.Errorf("Maya package does not match release manifest")
	}
	check := exec.CommandContext(ctx, filepath.Join(dir, "python/bin/python3"), filepath.Join(dir, "serve/server.py"), "--help")
	check.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1", "TMPDIR="+tmp, "TMP="+tmp, "TEMP="+tmp)
	if out, e := check.CombinedOutput(); e != nil {
		return fmt.Errorf("check Maya Python dependencies: %w (%s)", e, out)
	}
	return CheckLibraries(ctx, dir)
}

func CheckLibraries(ctx context.Context, dir string) error {
	out, err := exec.CommandContext(ctx, "ldd", filepath.Join(dir, "bin/maya")).CombinedOutput()
	if err != nil || strings.Contains(string(out), "not found") {
		return fmt.Errorf("Maya CUDA libraries unavailable: %s", out)
	}
	return nil
}
