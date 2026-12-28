// Copyright (c) OpenCSG. Licensed under the CSGLite Enterprise Edition License.
// See ee/LICENSE for details.

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

// dockerInfoSubset extracts only safe, non-secret daemon metadata from
// `docker info --format '{{json .}}'`.
type dockerInfoSubset struct {
	ServerVersion   string                     `json:"ServerVersion"`
	Architecture    string                     `json:"Architecture"`
	Driver          string                     `json:"Driver"`
	DefaultRuntime  string                     `json:"DefaultRuntime"`
	Runtimes        map[string]json.RawMessage `json:"Runtimes"`
	SecurityOptions []string                   `json:"SecurityOptions"`
	ServerErrors    []string                   `json:"ServerErrors"`
}

var defaultNVIDIACDIPaths = []string{
	"/etc/cdi/nvidia.yaml",
	"/var/run/cdi/nvidia.yaml",
	"/etc/cdi/nvidia.json",
	"/var/run/cdi/nvidia.json",
}

var defaultROCMDevPaths = []string{
	"/dev/kfd",
	"/dev/dri",
}

func probeDocker(ctx context.Context) DockerCapability {
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		return DockerCapability{
			Installed: false,
			Error:     "docker binary not found in PATH",
		}
	}
	return runDockerInfo(ctx, dockerBin, defaultProbeCmdTimeout, defaultNVIDIACDIPaths, defaultROCMDevPaths, detectNVIDIAToolkit())
}

func runDockerInfo(ctx context.Context, dockerBin string, timeout time.Duration, cdiPaths, rocmPaths []string, nvidiaToolkit bool) DockerCapability {
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, dockerBin, "info", "--format", "{{json .}}")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && cmdCtx.Err() != nil {
		err = cmdCtx.Err()
	}
	return parseDockerProbeResult(stdout.Bytes(), stderr.Bytes(), err, cdiPaths, rocmPaths, nvidiaToolkit)
}

// detectNVIDIAToolkit reports whether NVIDIA Container Toolkit binaries needed
// by Docker's native `--gpus all` hook are installed on the host, even when
// daemon.json does not explicitly register a custom "nvidia" runtime or CDI.
func detectNVIDIAToolkit() bool {
	hasCLI := lookPathOrFile("nvidia-container-cli", "/usr/bin/nvidia-container-cli")
	hasHook := lookPathOrFile("nvidia-container-runtime-hook", "/usr/bin/nvidia-container-runtime-hook") ||
		lookPathOrFile("nvidia-container-runtime", "/usr/bin/nvidia-container-runtime")
	return hasCLI && hasHook
}

func lookPathOrFile(bin string, fallback string) bool {
	if _, err := exec.LookPath(bin); err == nil {
		return true
	}
	if fallback != "" {
		if info, err := os.Stat(fallback); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func parseDockerProbeResult(stdout, stderr []byte, runErr error, cdiPaths, rocmPaths []string, nvidiaToolkit bool) DockerCapability {
	cap := DockerCapability{
		Installed:     true,
		NVIDIACDI:     hasAnyFile(cdiPaths),
		NVIDIAToolkit: nvidiaToolkit,
		ROCMAvailable: hasAllPaths(rocmPaths),
	}
	if runErr != nil {
		diag := stderr
		if len(bytes.TrimSpace(diag)) == 0 {
			diag = stdout
		}
		cap.Error = sanitizeDockerError(diag, runErr)
		return cap
	}
	var info dockerInfoSubset
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &info); err != nil {
		cap.Error = "failed to parse docker info output"
		return cap
	}
	// Some Docker CLI builds exit 0 even when daemon access failed, reporting
	// the failure inside JSON ServerErrors with an empty ServerVersion.
	if len(info.ServerErrors) > 0 || strings.TrimSpace(info.ServerVersion) == "" {
		diag := []byte(strings.Join(info.ServerErrors, "; "))
		if len(bytes.TrimSpace(diag)) == 0 {
			diag = stderr
		}
		cap.Error = sanitizeDockerError(diag, errors.New("docker server errors"))
		return cap
	}
	cap.Running = true
	cap.SocketAccessible = true
	cap.Version = strings.TrimSpace(info.ServerVersion)
	cap.Architecture = normalizeDockerArch(info.Architecture)
	cap.StorageDriver = strings.TrimSpace(info.Driver)
	cap.DefaultRuntime = strings.TrimSpace(info.DefaultRuntime)
	if strings.EqualFold(cap.DefaultRuntime, "nvidia") {
		cap.NVIDIARuntime = true
	}
	for name := range info.Runtimes {
		if strings.EqualFold(strings.TrimSpace(name), "nvidia") {
			cap.NVIDIARuntime = true
			break
		}
	}
	for _, opt := range info.SecurityOptions {
		if strings.Contains(strings.ToLower(opt), "name=rootless") {
			cap.Rootless = true
			break
		}
	}
	return cap
}

func normalizeDockerArch(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "aarch64", "arm64":
		return "arm64"
	case "x86_64", "amd64":
		return "amd64"
	default:
		return strings.TrimSpace(raw)
	}
}

// sanitizeDockerError returns a short, non-sensitive diagnosis instead of raw
// command output that could include environment or proxy details.
func sanitizeDockerError(out []byte, runErr error) string {
	if errors.Is(runErr, context.DeadlineExceeded) {
		return "docker info timed out"
	}
	lower := strings.ToLower(string(out) + " " + runErr.Error())
	switch {
	case strings.Contains(lower, "permission denied"):
		return "docker socket permission denied (add user to the docker group)"
	case strings.Contains(lower, "cannot connect to the docker daemon"),
		strings.Contains(lower, "is the docker daemon running"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "no such file or directory"):
		return "docker daemon not running or unreachable"
	default:
		return "docker daemon unavailable"
	}
}

func hasAnyFile(paths []string) bool {
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func hasAllPaths(paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	return true
}
