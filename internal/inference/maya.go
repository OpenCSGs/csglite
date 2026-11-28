package inference

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/convert"
	"github.com/opencsgs/csglite/internal/ggufmeta"
	"github.com/opencsgs/csglite/internal/logutil"
	"github.com/opencsgs/csglite/internal/mayaruntime"
	"github.com/opencsgs/csglite/internal/model"
)

const MayaBackend = "maya"

func mayaRoot(roots []string) string {
	if len(roots) > 0 && roots[0] != "" {
		return roots[0]
	}
	root, _ := config.DefaultStorageDir()
	return root
}

func mayaModelDir(dir, dtype string, m mayaruntime.Manifest) (string, error) {
	first, ok, err := convert.FindGGUFForDType(dir, dtype)
	if err != nil {
		return "", err
	}
	if !ok || len(m.Shards) == 0 || filepath.Base(first) != m.Shards[0].Name {
		return "", fmt.Errorf("selected weights do not match the installed Maya-S v2 GGUF")
	}
	arch, err := ggufmeta.ReadArchitecture(first)
	if err != nil {
		return "", err
	}
	if arch != "glm5-next" && arch != "glm5next" {
		return "", fmt.Errorf("unsupported Maya GGUF architecture %q", arch)
	}
	shardDir := filepath.Dir(first)
	for _, s := range m.Shards {
		info, err := os.Stat(filepath.Join(shardDir, s.Name))
		if err != nil {
			return "", err
		}
		if info.Size() != s.Size {
			return "", fmt.Errorf("incomplete Maya shard %s", s.Name)
		}
	}
	return shardDir, nil
}

func mayaCandidate(dir, dtype, root string, lm *model.LocalModel) error {
	if lm != nil && lm.PipelineTag != "" && !isTextGenerationModel(dir, lm) {
		return fmt.Errorf("Maya serves text generation only")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return fmt.Errorf("Maya requires Linux x86_64")
	}
	m, rd, err := mayaruntime.Installed(root)
	if err != nil {
		return fmt.Errorf("Maya runtime is unavailable: %w", err)
	}
	if _, err = mayaModelDir(dir, dtype, m); err != nil {
		return err
	}
	return mayaProbe(rd, m).err
}

type mayaProbeResult struct {
	dir     string
	visible string
	at      time.Time
	devices []string
	err     error
}

var mayaProbeMu sync.Mutex
var lastMayaProbe atomic.Pointer[mayaProbeResult]
var refreshingMayaProbe atomic.Bool

func cachedMayaProbe(dir string) *mayaProbeResult {
	visible, restricted := os.LookupEnv("CUDA_VISIBLE_DEVICES")
	cached := lastMayaProbe.Load()
	if cached != nil && cached.dir == dir && cached.visible == fmt.Sprintf("%t:%s", restricted, visible) && time.Since(cached.at) < 30*time.Second {
		return cached
	}
	return nil
}

func mayaProbe(dir string, m mayaruntime.Manifest) mayaProbeResult {
	mayaProbeMu.Lock()
	defer mayaProbeMu.Unlock()
	visible, restricted := os.LookupEnv("CUDA_VISIBLE_DEVICES")
	key := fmt.Sprintf("%t:%s", restricted, visible)
	if cached := cachedMayaProbe(dir); cached != nil {
		return *cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	devices, err := mayaruntime.Devices(ctx, m)
	if err == nil {
		err = mayaruntime.CheckLibraries(ctx, dir)
	}
	result := mayaProbeResult{dir: dir, visible: key, at: time.Now(), devices: devices, err: err}
	lastMayaProbe.Store(&result)
	return result
}

func MayaCapability(root string) RuntimeCapability { return mayaCapability(root, true) }

func mayaCapability(root string, wait bool) RuntimeCapability {
	c := RuntimeCapability{Backend: MayaBackend, Known: true, Formats: []string{"gguf"}, Tasks: []string{"chat"}, ToolCalling: "supported"}
	m, dir, err := mayaruntime.Installed(root)
	if err != nil {
		c.Reason = "Maya runtime is not installed"
		return c
	}
	c.Installed = true
	c.Version = m.Tag
	probe := cachedMayaProbe(dir)
	if probe == nil && !wait {
		if refreshingMayaProbe.CompareAndSwap(false, true) {
			go func() { defer refreshingMayaProbe.Store(false); mayaProbe(dir, m) }()
		}
		c.Known = false
		c.Reason = "Maya runtime detection is in progress"
		return c
	}
	if probe == nil {
		result := mayaProbe(dir, m)
		probe = &result
	}
	if probe.err != nil {
		c.Reason = probe.err.Error()
	} else {
		c.CUDA = true
		c.Available = true
	}
	return c
}

func ValidateMayaOptions(contextLength, parallel, gpuLayers int, cacheK, cacheV string, speculative SpeculativeConfig) error {
	if gpuLayers >= 0 || cacheK != "" || cacheV != "" || speculative.Enabled() {
		return fmt.Errorf("Maya does not accept llama.cpp GPU layer, KV dtype or speculative overrides")
	}
	if parallel > 8 || contextLength > 1048576 {
		return fmt.Errorf("Maya-S supports up to 8 parallel slots and 1048576 context tokens")
	}
	return nil
}

type mayaEngine struct {
	*openAIEngine
	cmd     *exec.Cmd
	parent  io.WriteCloser
	done    chan struct{}
	session string
	once    sync.Once
}

func (e *mayaEngine) RuntimeError() error {
	select {
	case <-e.done:
		return fmt.Errorf("Maya process exited")
	default:
		return nil
	}
}
func (e *mayaEngine) SupportsNativeToolStreaming() bool { return true }
func (e *mayaEngine) Close() error {
	e.once.Do(func() {
		e.parent.Close()
		_ = signalSGLangProcess(e.cmd, false)
		select {
		case <-e.done:
		case <-time.After(10 * time.Second):
		}
		if sglangGroupAlive(e.cmd) {
			_ = signalSGLangProcess(e.cmd, true)
		}
		<-e.done
		os.RemoveAll(e.session)
	})
	return nil
}

func newMayaEngine(ctx context.Context, root, dir, name, dtype string, numCtx, parallel int, progress ConvertProgressFunc) (Engine, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m, release, err := mayaruntime.Installed(root)
	if err != nil {
		return nil, err
	}
	shards, err := mayaModelDir(dir, dtype, m)
	if err != nil {
		return nil, err
	}
	probe := mayaProbe(release, m)
	if probe.err != nil {
		return nil, probe.err
	}
	port, err := findFreePort()
	if err != nil {
		return nil, err
	}
	if numCtx <= 0 {
		numCtx = 32768
	}
	if parallel <= 0 {
		parallel = 1
	}
	temp := config.TempDirForStorage(root)
	if err = os.MkdirAll(temp, 0700); err != nil {
		return nil, err
	}
	session, err := os.MkdirTemp(temp, "maya-session-")
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(shards)))
	cache := filepath.Join(root, "cache", "maya", filepath.Base(release), key)
	cmd := exec.Command(filepath.Join(release, "python/bin/python3"), filepath.Join(release, "launch.py"), "--model-dir", shards, "--model", name,
		"--cache", cache, "--session", session, "--port", strconv.Itoa(port), "--context", strconv.Itoa(numCtx), "--parallel", strconv.Itoa(parallel))
	cmd.Dir = session
	authToken := rand.Text()
	cmd.Env = append(os.Environ(), "MAYA_API_KEY="+authToken, "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp, "CUDA_VISIBLE_DEVICES="+strings.Join(probe.devices, ","),
		"MAYA_UPDATE_CHECK=0", "MAYA_MODEL_MANAGEMENT=0", "HOME="+session, "PATH="+filepath.Join(release, "python", "bin")+string(os.PathListSeparator)+os.Getenv("PATH"), "PYTHONDONTWRITEBYTECODE=1", "CUDA_CACHE_PATH="+filepath.Join(root, "cache", "cuda"), "XDG_CACHE_HOME="+filepath.Join(root, "cache"))
	return startMayaService(ctx, cmd, root, name, port, authToken, progress)
}

func startMayaService(ctx context.Context, cmd *exec.Cmd, root, name string, port int, authToken string, progress ConvertProgressFunc) (Engine, error) {
	session := cmd.Dir
	started := false
	defer func() {
		if !started {
			os.RemoveAll(session)
		}
	}()
	configureSGLangProcess(cmd)
	cmd.WaitDelay = 3 * time.Second
	parent, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	tail := newCappedWriter(8192)
	var logfile *os.File
	if config.FileLoggingEnabled() {
		logs := filepath.Join(root, config.LogsDir)
		if err = os.MkdirAll(logs, 0700); err != nil {
			parent.Close()
			return nil, err
		}
		logfile, err = logutil.OpenAppendFile(filepath.Join(logs, "maya-server.log"))
		if err != nil {
			parent.Close()
			return nil, err
		}
		cmd.Stdout = io.MultiWriter(tail, logfile)
	} else {
		cmd.Stdout = tail
	}
	cmd.Stderr = cmd.Stdout
	if err = cmd.Start(); err != nil {
		parent.Close()
		if logfile != nil {
			logfile.Close()
		}
		return nil, err
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	proxy := newSGLangOpenAIEngine(base, name)
	proxy.preferAnthropic = true
	proxy.token = authToken
	e := &mayaEngine{openAIEngine: proxy, cmd: cmd, parent: parent, session: session, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if logfile != nil {
			logfile.Close()
		}
		if err != nil {
			log.Printf("Maya exited: %v", err)
		}
		close(e.done)
	}()
	if progress != nil {
		progress("Preparing Maya pack and loading GGUF", 0, 0)
	}
	deadline, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	client := http.Client{Timeout: 2 * time.Second}
	for {
		select {
		case <-deadline.Done():
			e.Close()
			return nil, deadline.Err()
		case <-e.done:
			e.Close()
			return nil, fmt.Errorf("Maya failed to start: %s", tail.String())
		case <-tick.C:
			req, _ := http.NewRequestWithContext(deadline, http.MethodGet, base+"/health", nil)
			req.Header.Set("Authorization", "Bearer "+authToken)
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			var h struct{ Status, Model string }
			err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h)
			resp.Body.Close()
			if err == nil && resp.StatusCode == http.StatusOK && h.Status == "ok" && h.Model == name {
				started = true
				return e, nil
			}
		}
	}
}
