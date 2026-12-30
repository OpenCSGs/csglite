// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ContainerRunSpec is the structured specification passed to ContainerExecutor.Run.
type ContainerRunSpec struct {
	Name        string
	Image       string
	Labels      map[string]string
	Env         map[string]string
	Mounts      []ContainerMount
	NetworkHost bool
	PortMap     []string // e.g., "127.0.0.1:18000:18000" for non-Linux / bridge tests
	IPCMode     string   // e.g., "host"
	GPUs        string   // e.g., "all"
	Devices     []string // e.g., "/dev/infiniband", "/dev/kfd", "/dev/dri"
	CapAdd      []string // e.g., "IPC_LOCK"
	GroupAdd    []string // e.g., "video"
	Ulimits     []string // e.g., "memlock=-1"
	Privileged  bool
	Entrypoint  string
	Cmd         []string
	// SecretKey, when non-empty, is delivered via a short-lived 0600 file
	// inside a 0700 host temp directory mounted at /run/csglite-secret,
	// consumed and unlinked on container startup, and never passed in Docker
	// env/argv so it cannot appear in `docker inspect`.
	SecretKey string
}

// ContainerMount defines one bind mount into the container.
type ContainerMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// ContainerState summarizes `docker inspect` state for one container.
type ContainerState struct {
	ID         string
	Name       string
	Running    bool
	OOMKilled  bool
	ExitCode   int
	Status     string
	Labels     map[string]string
	StartedAt  time.Time
	FinishedAt time.Time
}

// ContainerImageInfo holds normalized architecture and ID metadata for a local image.
type ContainerImageInfo struct {
	ID           string
	Architecture string
	Size         int64
}

// ContainerExecutor abstracts Docker operations so orchestration, preflight,
// rollback, multi-source image sync, and auto-recovery can be tested
// deterministically without a Docker daemon.
type ContainerExecutor interface {
	Run(ctx context.Context, spec ContainerRunSpec) (containerID string, err error)
	Stop(ctx context.Context, containerID string, timeout time.Duration) error
	Remove(ctx context.Context, containerID string, force bool) error
	Inspect(ctx context.Context, containerID string) (ContainerState, error)
	ListManaged(ctx context.Context, deploymentID string) ([]ContainerState, error)
	Logs(ctx context.Context, containerID string, tail int) ([]string, error)
	ImageInspect(ctx context.Context, ref string) (ContainerImageInfo, error)
	ImagePull(ctx context.Context, ref string, auth *DistributedRegistryAuth, onProgress func(string)) error
	ImageLoad(ctx context.Context, reader io.Reader) (loadedRefs []string, loadedIDs []string, err error)
	ImageSave(ctx context.Context, ref string, writer io.Writer) error
	ImageTag(ctx context.Context, source, target string) error
	CheckRay(ctx context.Context, imageRef string) (bool, error)
}

// CLIDockerExecutor implements ContainerExecutor via the standard `docker` CLI.
// All subprocesses inherit TMPDIR/TMP/TEMP pointed at TempDir (per storage.md).
type CLIDockerExecutor struct {
	DockerBin string
	TempDir   string
}

func newCLIDockerExecutor(tempDir string) *CLIDockerExecutor {
	return &CLIDockerExecutor{
		DockerBin: "docker",
		TempDir:   tempDir,
	}
}

func (e *CLIDockerExecutor) bin() string {
	if strings.TrimSpace(e.DockerBin) != "" {
		return e.DockerBin
	}
	if envBin := strings.TrimSpace(os.Getenv("CSGHUB_LITE_DOCKER_PATH")); envBin != "" {
		return envBin
	}
	if p, err := exec.LookPath("docker"); err == nil {
		return p
	}
	// Desktop GUI (Finder/Explorer) may launch csglite with a minimal PATH;
	// check standard platform Docker CLI install locations before falling back.
	var candidates []string
	switch runtime.GOOS {
	case "windows":
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			candidates = append(candidates, filepath.Join(pf, "Docker", "Docker", "resources", "bin", "docker.exe"))
		}
	case "darwin":
		candidates = []string{"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/Applications/Docker.app/Contents/Resources/bin/docker"}
	default:
		candidates = []string{"/usr/bin/docker", "/usr/local/bin/docker"}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return "docker"
}

func (e *CLIDockerExecutor) ensureTempDir() (string, error) {
	dir := strings.TrimSpace(e.TempDir)
	if dir == "" {
		return "", errors.New("storage temp directory is not configured")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (e *CLIDockerExecutor) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.bin(), args...)
	if dir := strings.TrimSpace(e.TempDir); dir != "" {
		_ = os.MkdirAll(dir, 0o700)
		cmd.Env = withTempDirEnv(os.Environ(), dir)
	}
	return cmd
}

func withTempDirEnv(base []string, tempDir string) []string {
	filtered := make([]string, 0, len(base)+3)
	for _, kv := range base {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "TMPDIR=") || strings.HasPrefix(upper, "TMP=") || strings.HasPrefix(upper, "TEMP=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	return append(filtered, "TMPDIR="+tempDir, "TMP="+tempDir, "TEMP="+tempDir)
}

// Run starts a detached container. When spec.SecretKey is set, a 0700 temp
// directory containing a 0600 `key` file is bind-mounted at /run/csglite-secret
// and cleaned up as soon as the container unlinks the key file (or on failure).
func (e *CLIDockerExecutor) Run(ctx context.Context, spec ContainerRunSpec) (string, error) {
	var secDir string
	if spec.SecretKey != "" {
		tmpRoot, err := e.ensureTempDir()
		if err != nil {
			return "", err
		}
		var randBytes [8]byte
		_, _ = rand.Read(randBytes[:])
		secDir = filepath.Join(tmpRoot, "sec-"+hex.EncodeToString(randBytes[:]))
		if err := os.MkdirAll(secDir, 0o700); err != nil {
			return "", fmt.Errorf("create secret staging dir: %w", err)
		}
		keyPath := filepath.Join(secDir, "key")
		if err := os.WriteFile(keyPath, []byte(spec.SecretKey), 0o600); err != nil {
			_ = os.RemoveAll(secDir)
			return "", fmt.Errorf("stage ephemeral key: %w", err)
		}
		spec.Mounts = append(append([]ContainerMount(nil), spec.Mounts...), ContainerMount{
			Source:   secDir,
			Target:   "/run/csglite-secret",
			ReadOnly: false, // container entrypoint unlinks /run/csglite-secret/key immediately
		})
	}

	args := buildDockerRunArgs(spec)
	cmd := e.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if secDir != "" {
			_ = os.RemoveAll(secDir)
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("docker run: %s", RedactSecrets(msg, spec.SecretKey))
	}
	cid := strings.TrimSpace(stdout.String())
	if secDir != "" {
		go waitAndRemoveSecretDir(secDir, 30*time.Second)
	}
	return cid, nil
}

// waitAndRemoveSecretDir polls every 100ms until the container entrypoint has
// unlinked the `key` file (or maxWait elapses) and then deletes the directory.
func waitAndRemoveSecretDir(secDir string, maxWait time.Duration) {
	keyPath := filepath.Join(secDir, "key")
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(keyPath); errors.Is(err, os.ErrNotExist) {
			_ = os.RemoveAll(secDir)
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = os.RemoveAll(secDir)
}

func buildDockerRunArgs(spec ContainerRunSpec) []string {
	args := []string{"run", "-d"}
	if spec.Name != "" {
		args = append(args, "--name", spec.Name)
	}
	if spec.NetworkHost {
		args = append(args, "--network", "host")
	} else {
		for _, pm := range spec.PortMap {
			args = append(args, "-p", pm)
		}
	}
	if spec.IPCMode != "" {
		args = append(args, "--ipc", spec.IPCMode)
	}
	if spec.GPUs != "" {
		args = append(args, "--gpus", spec.GPUs)
	}
	if spec.Privileged {
		args = append(args, "--privileged")
	}
	for _, dev := range spec.Devices {
		args = append(args, "--device", dev)
	}
	for _, capName := range spec.CapAdd {
		args = append(args, "--cap-add", capName)
	}
	for _, grp := range spec.GroupAdd {
		args = append(args, "--group-add", grp)
	}
	for _, ul := range spec.Ulimits {
		args = append(args, "--ulimit", ul)
	}
	for _, k := range sortedKeys(spec.Labels) {
		args = append(args, "--label", k+"="+spec.Labels[k])
	}
	for _, k := range sortedKeys(spec.Env) {
		args = append(args, "-e", k+"="+spec.Env[k])
	}
	for _, m := range spec.Mounts {
		opt := m.Source + ":" + m.Target
		if m.ReadOnly {
			opt += ":ro"
		}
		args = append(args, "-v", opt)
	}
	if spec.Entrypoint != "" {
		args = append(args, "--entrypoint", spec.Entrypoint)
	}
	args = append(args, spec.Image)
	args = append(args, spec.Cmd...)
	return args
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

func (e *CLIDockerExecutor) Stop(ctx context.Context, containerID string, timeout time.Duration) error {
	sec := int(timeout.Seconds())
	if sec < 1 {
		sec = 10
	}
	cmd := e.command(ctx, "stop", "-t", strconv.Itoa(sec), containerID)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.ToLower(stderr.String())
		if strings.Contains(msg, "no such container") || strings.Contains(msg, "is not running") {
			return nil
		}
		return fmt.Errorf("docker stop: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (e *CLIDockerExecutor) Remove(ctx context.Context, containerID string, force bool) error {
	args := []string{"rm"}
	if force {
		args = append(args, "-f")
	}
	args = append(args, containerID)
	cmd := e.command(ctx, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.ToLower(stderr.String())
		if strings.Contains(msg, "no such container") {
			return nil
		}
		return fmt.Errorf("docker rm: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

type dockerInspectRecord struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	State struct {
		Status     string    `json:"Status"`
		Running    bool      `json:"Running"`
		OOMKilled  bool      `json:"OOMKilled"`
		ExitCode   int       `json:"ExitCode"`
		StartedAt  time.Time `json:"StartedAt"`
		FinishedAt time.Time `json:"FinishedAt"`
	} `json:"State"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
}

func (e *CLIDockerExecutor) Inspect(ctx context.Context, containerID string) (ContainerState, error) {
	cmd := e.command(ctx, "inspect", "--format", "{{json .}}", containerID)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ContainerState{}, ctx.Err()
		}
		return ContainerState{}, fmt.Errorf("docker inspect: %s", strings.TrimSpace(stderr.String()))
	}
	var rec dockerInspectRecord
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &rec); err != nil {
		return ContainerState{}, err
	}
	return ContainerState{
		ID:         rec.ID,
		Name:       strings.TrimPrefix(rec.Name, "/"),
		Running:    rec.State.Running,
		OOMKilled:  rec.State.OOMKilled,
		ExitCode:   rec.State.ExitCode,
		Status:     rec.State.Status,
		Labels:     rec.Config.Labels,
		StartedAt:  rec.State.StartedAt,
		FinishedAt: rec.State.FinishedAt,
	}, nil
}

func (e *CLIDockerExecutor) ListManaged(ctx context.Context, deploymentID string) ([]ContainerState, error) {
	args := []string{"ps", "-a", "--filter", "label=" + LabelManaged + "=true", "--format", "{{.ID}}"}
	if strings.TrimSpace(deploymentID) != "" {
		args = append(args, "--filter", "label="+LabelDeploymentID+"="+deploymentID)
	}
	cmd := e.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("docker ps: %s", strings.TrimSpace(stderr.String()))
	}
	var states []ContainerState
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		cid := strings.TrimSpace(line)
		if cid == "" {
			continue
		}
		st, err := e.Inspect(ctx, cid)
		if err != nil {
			continue
		}
		states = append(states, st)
	}
	return states, nil
}

func (e *CLIDockerExecutor) Logs(ctx context.Context, containerID string, tail int) ([]string, error) {
	if tail <= 0 {
		tail = defaultDistributedLogTail
	}
	if tail > maxDistributedLogTail {
		tail = maxDistributedLogTail
	}
	cmd := e.command(ctx, "logs", "--tail", strconv.Itoa(tail), containerID)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("docker logs: %w", err)
	}
	raw := strings.TrimRight(out.String(), "\n")
	if raw == "" {
		return []string{}, nil
	}
	return strings.Split(raw, "\n"), nil
}

func (e *CLIDockerExecutor) ImageInspect(ctx context.Context, ref string) (ContainerImageInfo, error) {
	cmd := e.command(ctx, "image", "inspect", "--format", "{{json .}}", ref)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ContainerImageInfo{}, ctx.Err()
		}
		return ContainerImageInfo{}, fmt.Errorf("image not found locally: %s", strings.TrimSpace(stderr.String()))
	}
	var rec struct {
		ID           string `json:"Id"`
		Architecture string `json:"Architecture"`
		Size         int64  `json:"Size"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &rec); err != nil {
		return ContainerImageInfo{}, err
	}
	return ContainerImageInfo{
		ID:           rec.ID,
		Architecture: normalizeDockerArch(rec.Architecture),
		Size:         rec.Size,
	}, nil
}

// ImagePull pulls an image using either host Docker credentials or an
// ephemeral temporary DOCKER_CONFIG directory (cleaned immediately after pull).
func (e *CLIDockerExecutor) ImagePull(ctx context.Context, ref string, auth *DistributedRegistryAuth, onProgress func(string)) error {
	var configDir string
	if auth != nil && !auth.IsEmpty() {
		tmpRoot, err := e.ensureTempDir()
		if err != nil {
			return err
		}
		var randBytes [8]byte
		_, _ = rand.Read(randBytes[:])
		configDir = filepath.Join(tmpRoot, "docker-cfg-"+hex.EncodeToString(randBytes[:]))
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(configDir) }()

		registryHost := dockerRegistryFromRef(ref)
		user := strings.TrimSpace(auth.Username)
		pass := auth.Password
		if user == "" && auth.Token != "" {
			user = "oauth2"
			pass = auth.Token
		}
		loginArgs := []string{"--config", configDir, "login", "--username", user, "--password-stdin"}
		if registryHost != "" {
			loginArgs = append(loginArgs, registryHost)
		}
		loginCmd := e.command(ctx, loginArgs...)
		loginCmd.Stdin = strings.NewReader(pass + "\n")
		var loginErr bytes.Buffer
		loginCmd.Stderr = &loginErr
		if err := loginCmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("docker login failed: %s", RedactSecrets(strings.TrimSpace(loginErr.String()), pass, auth.Token))
		}
	}

	args := []string{}
	if configDir != "" {
		args = append(args, "--config", configDir)
	}
	args = append(args, "pull", ref)
	cmd := e.command(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64<<10), 256<<10)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && onProgress != nil {
			onProgress(line)
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("docker pull: %s", msg)
	}
	return nil
}

func dockerRegistryFromRef(ref string) string {
	slash := strings.IndexByte(ref, '/')
	if slash <= 0 {
		return ""
	}
	first := ref[:slash]
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return first
	}
	return ""
}

func (e *CLIDockerExecutor) ImageLoad(ctx context.Context, reader io.Reader) ([]string, []string, error) {
	cmd := e.command(ctx, "load")
	cmd.Stdin = reader
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("docker load: %s", msg)
	}
	var refs, ids []string
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "Loaded image:"); ok {
			if ref := strings.TrimSpace(after); ref != "" {
				refs = append(refs, ref)
			}
		} else if after, ok := strings.CutPrefix(line, "Loaded image ID:"); ok {
			if id := strings.TrimSpace(after); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return refs, ids, nil
}

func (e *CLIDockerExecutor) ImageSave(ctx context.Context, ref string, writer io.Writer) error {
	cmd := e.command(ctx, "save", ref)
	cmd.Stdout = writer
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("docker save: %s", msg)
	}
	return nil
}

func (e *CLIDockerExecutor) ImageTag(ctx context.Context, source, target string) error {
	cmd := e.command(ctx, "tag", source, target)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("docker tag: %s", strings.TrimSpace(stderr.String()))
	}
	return nil
}

func (e *CLIDockerExecutor) CheckRay(ctx context.Context, imageRef string) (bool, error) {
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := e.command(checkCtx, "run", "--rm", "--entrypoint", "sh", imageRef, "-c", "command -v ray >/dev/null 2>&1 || python3 -c 'import ray' >/dev/null 2>&1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	if checkCtx.Err() != nil {
		return false, checkCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return false, nil
	}
	return false, fmt.Errorf("ray check failed: %s", strings.TrimSpace(stderr.String()))
}
