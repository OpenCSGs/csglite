package imagegen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/opencsgs/csglite/internal/config"
	"github.com/opencsgs/csglite/internal/hardware"
	"github.com/opencsgs/csglite/internal/model"
)

const (
	runtimeDirName        = "ai-runtime"
	asrRuntimeDirName     = "asr-runtime"
	ttsRuntimeDirName     = "tts-runtime"
	uvCacheDirName        = "uv-cache"
	tmpDirName            = "tmp"
	legacyRuntimeDirName  = "image-runtime"
	venvDirName           = "venv"
	manifestFileName      = "runtime.json"
	aliyunPyPIIndex       = "https://mirrors.aliyun.com/pypi/simple"
	aliyunTorchRoot       = "https://mirrors.aliyun.com/pytorch-wheels"
	tsinghuaPyPIIndex     = "https://pypi.tuna.tsinghua.edu.cn/simple"
	officialTorchRoot     = "https://download.pytorch.org/whl"
	mirrorModeEnv         = "CSGHUB_LITE_PACKAGE_MIRROR"
	regionEnv             = "CSGHUB_LITE_REGION"
	torchIndexOverrideEnv = "CSGHUB_LITE_TORCH_INDEX_URL"
	pypiIndexOverrideEnv  = "CSGHUB_LITE_PYPI_INDEX_URL"
	aiRuntimeDeviceEnv    = "CSGHUB_LITE_AI_RUNTIME_DEVICE"
)

var requiredPythonPackages = []string{
	"torch",
	"diffusers",
	"transformers",
	"accelerate",
	"safetensors",
	"sentencepiece",
	"google.protobuf",
	"PIL",
}

var requiredASRPythonPackages = []string{
	"fastapi",
	"funasr",
	"modelscope",
	"transformers",
	"safetensors",
	"soundfile",
	"librosa",
	"imageio_ffmpeg",
	"uvicorn",
}

var asrPythonPackages = []string{
	"fastapi",
	"funasr",
	"modelscope",
	"transformers",
	"safetensors",
	"soundfile",
	"librosa",
	"imageio-ffmpeg",
	"uvicorn",
}

// Text-to-speech models run in their own venv for the same reason ASR does: the
// vocoder or codec decoder that turns model output into a waveform lives in the
// model's own inference stack, so llama.cpp cannot serve these models at all.
var requiredTTSPythonPackages = []string{
	"fastapi",
	"transformers",
	"safetensors",
	"soundfile",
	"librosa",
	"numpy",
	"imageio_ffmpeg",
	"uvicorn",
}

var ttsPythonPackages = []string{
	"fastapi",
	// A floor with an upper bound, never an exact pin. Several backends share
	// this venv, so a pin lets whichever was installed last dictate the version
	// for all of them and the environment thrashes between installs. Unlike
	// the Diffusers runtime, which carries no transformers upper bound because
	// Qwen-Image-2.1 needs diffusers 0.41+ and therefore transformers 5.x, this
	// bound is measured, not guessed: qwen-tts fails on transformers 5.x with
	// "check_model_inputs() missing 1 required positional argument", while
	// Kokoro and the transformers-native backends work across the whole range.
	"transformers>=4.57.3,<5.0",
	"safetensors",
	"soundfile",
	"librosa",
	"numpy",
	"imageio-ffmpeg",
	"uvicorn",
}

// modelTTSPackages maps a model family to the extra packages that provide its
// inference code, installed on first use so the base runtime stays small.
// Kokoro needs misaki's Chinese grapheme-to-phoneme extra as well: the base
// package only carries English, and Chinese input otherwise fails at synthesis
// time with a missing-module error.
var modelTTSPackages = map[string][]string{
	"kokoro":    {"kokoro", "misaki[zh]"},
	"qwen3-tts": {"qwen-tts"},
	"qwen3_tts": {"qwen-tts"},
	// voxcpm declares only >= bounds, so it installs into the shared venv
	// without moving torch, transformers, numpy or protobuf.
	"voxcpm": {"voxcpm"},
}

var requiredEmbeddingPythonPackages = []string{
	"transformers",
	"peft",
	"PIL",
	"numpy",
	"librosa",
	"soundfile",
}

var requiredQwenASRPythonPackages = []string{
	"qwen_asr",
}

var torchPackages = []string{
	"torch",
	"torchvision",
	"torchaudio",
}

// HardwareKind describes the PyTorch wheel/runtime family to use.
type HardwareKind string

const (
	HardwareCPU  HardwareKind = "cpu"
	HardwareMPS  HardwareKind = "mps"
	HardwareCUDA HardwareKind = "cuda"
	HardwareROCm HardwareKind = "rocm"
)

// RuntimeStatus describes whether the Diffusers runtime is ready.
type RuntimeStatus struct {
	Ready                  bool         `json:"ready"`
	RuntimeDir             string       `json:"runtime_dir"`
	VenvDir                string       `json:"venv_dir"`
	Python                 string       `json:"python,omitempty"`
	Platform               string       `json:"platform"`
	Arch                   string       `json:"arch"`
	Hardware               HardwareKind `json:"hardware"`
	TorchIndexURL          string       `json:"torch_index_url,omitempty"`
	TorchVersion           string       `json:"torch_version,omitempty"`
	TorchCUDAVersion       string       `json:"torch_cuda_version,omitempty"`
	TorchHIPVersion        string       `json:"torch_hip_version,omitempty"`
	TorchCUDA              bool         `json:"torch_cuda_available"`
	TorchDevice            string       `json:"torch_device,omitempty"`
	MissingPackages        []string     `json:"missing_packages,omitempty"`
	InstallCommand         []string     `json:"install_command,omitempty"`
	Error                  string       `json:"error,omitempty"`
	DiffusersVersion       string       `json:"diffusers_version,omitempty"`
	DiffusersLatestVersion string       `json:"diffusers_latest_version,omitempty"`

	// torchProbeFailed is set when Status tried to probe the venv's PyTorch
	// build and the probe itself failed without proving the wheel unusable
	// (timeout, canceled caller, broken interpreter). An unimportable wheel is
	// reported through MissingPackages instead, because reinstalling it does
	// repair it; callers must not answer this flag with a reinstall.
	torchProbeFailed bool
}

// TorchProbeFailed reports whether the last Status call could not probe the
// venv's PyTorch build (timeout, broken interpreter). Callers that auto-install
// on a not-ready status should skip the install in this case and surface the
// probe error instead.
func (s RuntimeStatus) TorchProbeFailed() bool {
	return s.torchProbeFailed
}

type RuntimeManifest struct {
	Python      string       `json:"python"`
	Platform    string       `json:"platform"`
	Arch        string       `json:"arch"`
	Hardware    HardwareKind `json:"hardware"`
	CreatedAt   time.Time    `json:"created_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
	TorchIndex  string       `json:"torch_index_url,omitempty"`
	PyPIIndex   string       `json:"pypi_index_url,omitempty"`
	PackageSpec []string     `json:"package_spec"`
}

type PackageMirror string

const (
	PackageMirrorOfficial PackageMirror = "official"
	PackageMirrorAliyun   PackageMirror = "aliyun"
	PackageMirrorTsinghua PackageMirror = "tsinghua"
)

type PackageIndexes struct {
	Mirror            PackageMirror
	TorchIndexURL     string
	TorchFindLinksURL string
	PyPIIndexURL      string
}

type RuntimeManager struct {
	rootDir string
}

type ProgressFunc func(step string, current, total int)

func NewRuntimeManager() (*RuntimeManager, error) {
	home, err := config.AppHome()
	if err != nil {
		return nil, err
	}
	rootDir := filepath.Join(home, runtimeDirName)
	if err := migrateLegacyRuntimeDir(filepath.Join(home, legacyRuntimeDirName), rootDir); err != nil {
		return nil, err
	}
	return NewRuntimeManagerAt(rootDir), nil
}

func NewASRRuntimeManager() (*RuntimeManager, error) {
	home, err := config.AppHome()
	if err != nil {
		return nil, err
	}
	return NewRuntimeManagerAt(filepath.Join(home, asrRuntimeDirName)), nil
}

func NewTTSRuntimeManager() (*RuntimeManager, error) {
	home, err := config.AppHome()
	if err != nil {
		return nil, err
	}
	return NewRuntimeManagerAt(filepath.Join(home, ttsRuntimeDirName)), nil
}

func NewRuntimeManagerAt(rootDir string) *RuntimeManager {
	return &RuntimeManager{rootDir: filepath.Clean(rootDir)}
}

func migrateLegacyRuntimeDir(legacyDir, rootDir string) error {
	legacyDir = filepath.Clean(legacyDir)
	rootDir = filepath.Clean(rootDir)
	if legacyDir == rootDir {
		return nil
	}
	if _, err := os.Stat(rootDir); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking AI runtime directory: %w", err)
	}
	if _, err := os.Stat(legacyDir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("checking legacy image runtime directory: %w", err)
	}
	if err := os.Rename(legacyDir, rootDir); err != nil {
		return fmt.Errorf("migrating legacy image runtime to AI runtime: %w", err)
	}
	return nil
}

func (m *RuntimeManager) RootDir() string {
	return m.rootDir
}

func (m *RuntimeManager) VenvDir() string {
	return filepath.Join(m.rootDir, venvDirName)
}

func (m *RuntimeManager) PythonPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(m.VenvDir(), "Scripts", "python.exe")
	}
	return filepath.Join(m.VenvDir(), "bin", "python")
}

func (m *RuntimeManager) uvPath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(m.VenvDir(), "Scripts", "uv.exe")
	}
	return filepath.Join(m.VenvDir(), "bin", "uv")
}

// checkVenvPython validates that the venv exists and that its interpreter is
// still usable. It returns a description of what needs to happen:
//   - recreate=true  the venv is missing, unusable, or pinned to a Python
//     older than the runtime requires, so it must be (re)created from a host
//     interpreter;
//   - recreate=false and hostPython!="" the venv works but is older than the
//     best host interpreter found; recreating it picks up the newer Python.
func (m *RuntimeManager) checkVenvPython(ctx context.Context) (recreate bool, hostPython string, err error) {
	python := m.PythonPath()
	if _, statErr := os.Stat(python); statErr != nil {
		if !errors.Is(statErr, os.ErrNotExist) {
			return false, "", fmt.Errorf("checking runtime venv python: %w", statErr)
		}
		host, hostErr := findHostPython()
		if hostErr != nil {
			return false, "", hostErr
		}
		return true, host, nil
	}
	venvVersion, probeErr := probePythonVersionAt(ctx, python)
	if probeErr == nil && hostPythonSupported(venvVersion) {
		host, hostErr := findHostPython()
		if hostErr != nil {
			// The existing venv is fine; keep using it even when no better
			// host interpreter can be detected right now.
			return false, "", nil
		}
		return false, host, nil
	}
	// Broken interpreter (e.g. venv pointing at a removed framework) or a
	// Python older than the supported range: rebuild it on a fresh host.
	// Include what is wrong with the venv so the error is actionable.
	venvProblem := fmt.Sprintf("existing runtime venv %s", python)
	switch {
	case probeErr != nil:
		venvProblem = fmt.Sprintf("existing runtime venv python %s is not runnable: %v", python, probeErr)
	case venvVersion != "":
		venvProblem = fmt.Sprintf("existing runtime venv %s uses Python %s", python, venvVersion)
	}
	host, hostErr := findHostPython()
	if hostErr != nil {
		return false, "", fmt.Errorf("%s; no suitable host Python was found: %w", venvProblem, hostErr)
	}
	return true, host, nil
}

// ensureVenvForInstall recreates the runtime venv when it is missing,
// unusable, or pinned to a Python older than the runtime requires. A healthy
// venv is kept as-is: an upgrade to a newer host Python only happens when the
// caller explicitly asks for one (upgradePackages), because rebuilding it
// forces a full torch/funasr reinstall and can regress a working install.
func (m *RuntimeManager) ensureVenvForInstall(ctx context.Context, progress ProgressFunc, step, total int, upgradePackages bool) error {
	recreate, hostPython, err := m.checkVenvPython(ctx)
	if err != nil {
		return err
	}
	if !recreate {
		if upgradePackages && hostPython != "" && m.venvIsOlderThan(ctx, hostPython) {
			progress("upgrade runtime venv to newer Python", step, total)
			if err := m.recreateVenv(ctx, hostPython); err != nil {
				return err
			}
		}
		return nil
	}
	if m.venvExists() {
		progress("remove outdated runtime venv", step, total)
		if err := os.RemoveAll(m.VenvDir()); err != nil {
			return fmt.Errorf("removing outdated runtime venv: %w", err)
		}
	}
	progress("create Python venv", step, total)
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), hostPython, "-m", "venv", m.VenvDir()); err != nil {
		return fmt.Errorf("creating Python venv: %w", err)
	}
	return nil
}

func (m *RuntimeManager) recreateVenv(ctx context.Context, hostPython string) error {
	if err := os.RemoveAll(m.VenvDir()); err != nil {
		return fmt.Errorf("removing outdated runtime venv: %w", err)
	}
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), hostPython, "-m", "venv", m.VenvDir()); err != nil {
		return fmt.Errorf("creating Python venv: %w", err)
	}
	return nil
}

func (m *RuntimeManager) venvExists() bool {
	_, err := os.Stat(m.PythonPath())
	return err == nil
}

func (m *RuntimeManager) venvIsOlderThan(ctx context.Context, hostPython string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	venvVersion, err := probePythonVersionAt(ctx, m.PythonPath())
	if err != nil {
		return false
	}
	hostVersion, err := probePythonVersionAt(ctx, hostPython)
	if err != nil {
		return false
	}
	venvMinor, venvOK := parsePythonMinor(venvVersion)
	hostMinor, hostOK := parsePythonMinor(hostVersion)
	return venvOK && hostOK && hostMinor > venvMinor
}

func (m *RuntimeManager) Status(ctx context.Context) RuntimeStatus {
	return m.statusForHardware(ctx, DetectHardware())
}

func (m *RuntimeManager) statusForHardware(ctx context.Context, hardware HardwareKind) RuntimeStatus {
	status := RuntimeStatus{
		RuntimeDir:    m.rootDir,
		VenvDir:       m.VenvDir(),
		Python:        m.PythonPath(),
		Platform:      runtime.GOOS,
		Arch:          runtime.GOARCH,
		Hardware:      hardware,
		TorchIndexURL: redactIndexURL(torchSourceURL(torchInstallIndexes(hardware))),
	}
	status.InstallCommand = redactStatusCommand(m.InstallCommand(status.Hardware))

	if _, err := os.Stat(status.Python); err != nil {
		status.Error = "Diffusers runtime is not installed"
		status.MissingPackages = append([]string(nil), requiredPythonPackages...)
		return status
	}
	missing, err := missingPackages(ctx, status.Python, requiredPythonPackages)
	if err != nil {
		status.Error = err.Error()
		status.MissingPackages = append([]string(nil), requiredPythonPackages...)
		return status
	}
	status.MissingPackages = missing
	status.Ready = len(missing) == 0
	if !status.Ready {
		status.Error = "Diffusers runtime is missing Python packages"
		return status
	}
	if hardware != HardwareCUDA && hardware != HardwareROCm {
		return status
	}
	info, err := m.probeTorchAccelerator(ctx, status.Python)
	if err != nil {
		status.Ready = false
		if errors.Is(err, errTorchImportFailed) {
			// find_spec still finds a wheel that cannot be imported, so this
			// case is not in MissingPackages. Report it as missing anyway:
			// reinstalling torch repairs the wheel, and recording it as a
			// probe failure would skip the install.
			status.MissingPackages = append(status.MissingPackages, "torch")
			status.Error = "Diffusers runtime cannot import torch: " + err.Error()
			return status
		}
		status.Error = err.Error()
		status.torchProbeFailed = true
		return status
	}
	applyTorchProbe(&status, info)
	if !info.CUDAAvailable {
		status.Ready = false
		status.Error = torchAcceleratorError(info, hardware)
	}
	return status
}

// torchProbe is what the runtime venv reports about its PyTorch build. A GPU
// host whose venv holds a CPU-only wheel passes every package check but runs
// image generation on the CPU, so Status probes this instead of trusting the
// wheel family chosen at install time.
type torchProbe struct {
	Version       string `json:"version"`
	CUDAVersion   string `json:"cuda_version"`
	HIPVersion    string `json:"hip_version"`
	CUDAAvailable bool   `json:"cuda_available"`
	DeviceCount   int    `json:"device_count"`
	DeviceName    string `json:"device_name"`
}

const (
	torchProbeTimeout       = 90 * time.Second
	torchProbeCacheTTL      = 5 * time.Minute
	torchProbeErrorCacheTTL = 30 * time.Second
)

var torchProbeCache struct {
	mu   sync.Mutex
	key  string
	at   time.Time
	info torchProbe
	err  error
}

// probeTorchAccelerator runs the venv's own torch probe. Importing torch takes
// seconds on a CUDA build and Status is served to the settings and image pages,
// so a successful probe is cached for a few minutes. A failed probe is cached
// only briefly: it still stops a broken runtime from spawning a Python process
// on every status poll, but a transient failure (a timeout, a busy machine)
// clears quickly instead of keeping the runtime not ready. Failures caused by
// the caller going away are not cached at all, because the next Status call
// would otherwise report not ready and trigger a reinstall.
func (m *RuntimeManager) probeTorchAccelerator(ctx context.Context, python string) (torchProbe, error) {
	if info, err, ok := cachedTorchProbe(python); ok {
		return info, err
	}

	info, err := probeTorchRuntime(ctx, python)
	if ctx.Err() != nil {
		// The caller canceled (for example the settings page was closed). The
		// killed probe says nothing about the runtime, so do not cache it.
		return info, err
	}
	torchProbeCache.mu.Lock()
	torchProbeCache.key = python
	torchProbeCache.at = time.Now()
	torchProbeCache.info = info
	torchProbeCache.err = err
	torchProbeCache.mu.Unlock()
	return info, err
}

func cachedTorchProbe(python string) (torchProbe, error, bool) {
	torchProbeCache.mu.Lock()
	defer torchProbeCache.mu.Unlock()
	if torchProbeCache.key != python {
		return torchProbe{}, nil, false
	}
	ttl := torchProbeCacheTTL
	if torchProbeCache.err != nil {
		ttl = torchProbeErrorCacheTTL
	}
	if time.Since(torchProbeCache.at) >= ttl {
		return torchProbe{}, nil, false
	}
	return torchProbeCache.info, torchProbeCache.err, true
}

func invalidateTorchProbeCache() {
	torchProbeCache.mu.Lock()
	torchProbeCache.key = ""
	torchProbeCache.at = time.Time{}
	torchProbeCache.info = torchProbe{}
	torchProbeCache.err = nil
	torchProbeCache.mu.Unlock()
}

// errTorchImportFailed marks a probe where torch is installed but cannot be
// imported. Unlike a timeout or a broken interpreter, the wheel itself is
// unusable, so reinstalling it is the repair.
var errTorchImportFailed = errors.New("importing torch failed")

func probeTorchRuntime(ctx context.Context, python string) (torchProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, torchProbeTimeout)
	defer cancel()
	script := `import json
try:
    import torch
except Exception as exc:
    print(json.dumps({"error": str(exc)}))
    raise SystemExit(0)
info = {
    "version": getattr(torch, "__version__", ""),
    "cuda_version": torch.version.cuda or "",
    "hip_version": getattr(torch.version, "hip", None) or "",
    "cuda_available": bool(torch.cuda.is_available()),
    "device_count": 0,
    "device_name": "",
}
try:
    info["device_count"] = int(torch.cuda.device_count())
    if info["device_count"] > 0:
        info["device_name"] = torch.cuda.get_device_name(0)
except Exception:
    pass
print(json.dumps(info))
`
	out, err := exec.CommandContext(ctx, python, "-c", script).Output()
	if err != nil {
		return torchProbe{}, fmt.Errorf("probing PyTorch accelerator support: %w", err)
	}
	var payload struct {
		torchProbe
		Error string `json:"error"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return torchProbe{}, fmt.Errorf("decoding PyTorch accelerator probe: %w", err)
	}
	if payload.Error != "" {
		return torchProbe{}, fmt.Errorf("%w: %s", errTorchImportFailed, payload.Error)
	}
	return payload.torchProbe, nil
}

func applyTorchProbe(status *RuntimeStatus, info torchProbe) {
	status.TorchVersion = info.Version
	status.TorchCUDAVersion = info.CUDAVersion
	status.TorchHIPVersion = info.HIPVersion
	status.TorchCUDA = info.CUDAAvailable
	status.TorchDevice = info.DeviceName
}

func acceleratorLabel(hardware HardwareKind) string {
	if hardware == HardwareROCm {
		return "ROCm"
	}
	return "CUDA"
}

func acceleratorVisibilityEnv(hardware HardwareKind) string {
	if hardware == HardwareROCm {
		return "HIP_VISIBLE_DEVICES"
	}
	return "CUDA_VISIBLE_DEVICES"
}

// torchBuildSupportsAccelerator reports whether the wheel was built for the
// hardware family we detected. A CUDA build whose device is not visible
// (driver, permissions, CUDA_VISIBLE_DEVICES) must not be reinstalled: another
// download cannot make the device appear.
func torchBuildSupportsAccelerator(info torchProbe, hardware HardwareKind) bool {
	if hardware == HardwareROCm {
		return info.HIPVersion != ""
	}
	return info.CUDAVersion != ""
}

// torchAcceleratorError explains why a torch build that should use hardware
// cannot see it, and what to do about it.
func torchAcceleratorError(info torchProbe, hardware HardwareKind) string {
	if torchBuildSupportsAccelerator(info, hardware) {
		return fmt.Sprintf(
			"PyTorch %s has %s support but cannot see a device; check the GPU driver, device permissions, and %s, or set %s=cpu to run on the CPU",
			info.Version, acceleratorLabel(hardware), acceleratorVisibilityEnv(hardware), aiRuntimeDeviceEnv,
		)
	}
	return fmt.Sprintf(
		"PyTorch %s was installed without %s support; reinstall the image runtime with the %s wheels (csghub-lite runtime upgrade)",
		info.Version, acceleratorLabel(hardware), acceleratorLabel(hardware),
	)
}

// ensureTorchAccelerator verifies that the venv's torch can see the GPU whose
// wheel family was chosen. uv treats an existing +cpu wheel as satisfying
// "torch", so a runtime installed while hardware detection missed the GPU
// keeps that wheel forever unless it is explicitly reinstalled.
func (m *RuntimeManager) ensureTorchAccelerator(ctx context.Context, python string, hardware HardwareKind, indexes PackageIndexes, progress ProgressFunc) error {
	if hardware != HardwareCUDA && hardware != HardwareROCm {
		return nil
	}
	info, err := probeTorchRuntime(ctx, python)
	if errors.Is(err, errTorchImportFailed) {
		// The wheel is present but unusable. A plain install leaves it in
		// place because uv only checks the version, so reinstall it before
		// deciding anything about the accelerator.
		progress("reinstall PyTorch after a failed import", 5, 6)
		if err := m.uvPipInstallReinstall(ctx, python, indexes, torchPackages); err != nil {
			return fmt.Errorf("reinstalling PyTorch after a failed import: %w", err)
		}
		info, err = probeTorchRuntime(ctx, python)
	}
	if err != nil {
		return fmt.Errorf("verifying PyTorch accelerator support: %w", err)
	}
	if info.CUDAAvailable {
		return nil
	}
	if torchBuildSupportsAccelerator(info, hardware) {
		return errors.New(torchAcceleratorError(info, hardware))
	}
	progress("reinstall PyTorch with "+acceleratorLabel(hardware)+" support", 5, 6)
	if err := m.uvPipInstallReinstall(ctx, python, indexes, torchPackages); err != nil {
		return fmt.Errorf("reinstalling PyTorch with %s support: %w", acceleratorLabel(hardware), err)
	}
	info, err = probeTorchRuntime(ctx, python)
	if err != nil {
		return fmt.Errorf("verifying PyTorch accelerator support after reinstalling: %w", err)
	}
	if !info.CUDAAvailable {
		return fmt.Errorf("PyTorch %s still cannot see a %s device after reinstalling; check that the %s wheels are available from %s",
			info.Version, acceleratorLabel(hardware), acceleratorLabel(hardware), redactIndexURL(torchSourceURL(indexes)))
	}
	return nil
}

// StatusWithVersions returns Status enriched with the installed diffusers
// package version and the latest version available from the configured package
// index, falling back to the official PyPI API when no mirror is configured or
// the mirror lookup fails (the fallback result then no longer describes the
// configured index). The version lookup uses a short timeout so an unreachable
// index never blocks the caller; the installed-version probe is a fast local
// Python call. Both fields are left empty when the runtime is not ready.
func (m *RuntimeManager) StatusWithVersions(ctx context.Context) RuntimeStatus {
	status := m.Status(ctx)
	if !status.Ready {
		return status
	}
	status.DiffusersVersion = installedPackageVersion(ctx, status.Python, "diffusers")
	indexes := ResolvePackageIndexes(status.Hardware)
	status.DiffusersLatestVersion = latestPyPIPackageVersion("diffusers", indexes.PyPIIndexURL)
	return status
}

// pythonClassNameRe matches a Python class name, so the pipeline probe
// rejects values that could never name a Diffusers pipeline class before any
// Python process starts.
var pythonClassNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// DiffusersHasPipeline reports whether the installed Diffusers exposes the
// named pipeline class, for example QwenImage21Pipeline for Qwen-Image-2.1.
// An empty class name counts as present: there is nothing to verify. A false
// result with a nil error means the class is genuinely absent; a non-nil
// error means the probe itself failed (a broken import, not a missing class)
// and carries the redacted Python output so callers can surface the real
// cause instead of blaming the package index.
func (m *RuntimeManager) DiffusersHasPipeline(ctx context.Context, pipelineClass string) (bool, error) {
	pipelineClass = strings.TrimSpace(pipelineClass)
	if pipelineClass == "" {
		return true, nil
	}
	if !pythonClassNameRe.MatchString(pipelineClass) {
		return false, fmt.Errorf("%q is not a Python class name", pipelineClass)
	}
	python := m.PythonPath()
	if _, err := os.Stat(python); err != nil {
		return false, fmt.Errorf("checking the %s pipeline class: %w", pipelineClass, err)
	}
	// Exit code 3 marks the AttributeError from this getattr and nothing
	// else: an AttributeError raised anywhere else (a broken import, a
	// "Did you mean" suggestion naming the class, the traceback echoing the
	// probe's own source line) must stay a probe failure, which text
	// matching on the traceback cannot guarantee. Exit code 4 marks an
	// attribute that is not a DiffusionPipeline subclass, so plain module
	// attributes such as __version__ cannot pass as a pipeline class.
	script := fmt.Sprintf(`import diffusers
from diffusers import DiffusionPipeline
try:
    obj = getattr(diffusers, %q)
except AttributeError:
    raise SystemExit(3)
if not (isinstance(obj, type) and issubclass(obj, DiffusionPipeline)):
    raise SystemExit(4)
`, pipelineClass)
	code, tail, err := runPythonScript(ctx, python, script)
	switch {
	case err != nil:
		return false, fmt.Errorf("checking the %s pipeline class: %v", pipelineClass, err)
	case code == 0:
		return true, nil
	case code == 3:
		return false, nil
	case code == 4:
		return false, fmt.Errorf("Diffusers exposes %s, but it is not a DiffusionPipeline class", pipelineClass)
	}
	return false, fmt.Errorf("checking the %s pipeline class: %s", pipelineClass, tail)
}

// DiffusersVersion returns the installed diffusers package version, or empty
// when the runtime venv or the package is missing. Unlike StatusWithVersions
// it never queries the network, so callers that only need the installed
// version do not pay for a latest-version lookup.
func (m *RuntimeManager) DiffusersVersion(ctx context.Context) string {
	python := m.PythonPath()
	if _, err := os.Stat(python); err != nil {
		return ""
	}
	return installedPackageVersion(ctx, python, "diffusers")
}

func (m *RuntimeManager) EnsureReady(ctx context.Context) error {
	status := m.Status(ctx)
	if status.Ready {
		return nil
	}
	return &RuntimeNotReadyError{Status: status}
}

func (m *RuntimeManager) ASRStatus(ctx context.Context) RuntimeStatus {
	hardware := DetectHardware()
	status := RuntimeStatus{
		RuntimeDir:    m.rootDir,
		VenvDir:       m.VenvDir(),
		Python:        m.PythonPath(),
		Platform:      runtime.GOOS,
		Arch:          runtime.GOARCH,
		Hardware:      hardware,
		TorchIndexURL: redactIndexURL(torchSourceURL(torchInstallIndexes(hardware))),
	}
	status.InstallCommand = redactStatusCommand(m.ASRInstallCommand(status.Hardware))

	if _, err := os.Stat(status.Python); err != nil {
		status.Error = "ASR runtime is not installed"
		status.MissingPackages = append([]string{"torch", "torchaudio"}, requiredASRPythonPackages...)
		return status
	}
	venvVersion, probeErr := probePythonVersionAt(ctx, status.Python)
	if probeErr != nil {
		status.Error = fmt.Sprintf("runtime venv python %s is not runnable: %v", status.Python, probeErr)
		status.MissingPackages = append([]string{"torch", "torchaudio"}, requiredASRPythonPackages...)
		return status
	}
	if !hostPythonSupported(venvVersion) {
		status.Error = fmt.Sprintf("runtime venv uses Python %s; %s is required", venvVersion, pythonVersionRangeHint)
		status.MissingPackages = append([]string{"torch", "torchaudio"}, requiredASRPythonPackages...)
		return status
	}
	missing, err := missingPackages(ctx, status.Python, append([]string{"torch", "torchaudio"}, requiredASRPythonPackages...))
	if err != nil {
		status.Error = err.Error()
		status.MissingPackages = append([]string{"torch", "torchaudio"}, requiredASRPythonPackages...)
		return status
	}
	status.MissingPackages = missing
	status.Ready = len(missing) == 0
	if !status.Ready {
		status.Error = "ASR runtime is missing Python packages"
	}
	return status
}

func (m *RuntimeManager) EnsureASRReady(ctx context.Context) error {
	status := m.ASRStatus(ctx)
	if status.Ready {
		return nil
	}
	return &RuntimeNotReadyError{Status: status}
}

// pythonRuntimeStatus reports whether a venv-backed Python runtime is usable.
// label names the runtime in error messages; torchPkgs and requiredPkgs are the
// import names probed inside the venv.
func (m *RuntimeManager) pythonRuntimeStatus(ctx context.Context, label string, torchPkgs, requiredPkgs []string, installCommand []string) RuntimeStatus {
	hardware := DetectHardware()
	status := RuntimeStatus{
		RuntimeDir:     m.rootDir,
		VenvDir:        m.VenvDir(),
		Python:         m.PythonPath(),
		Platform:       runtime.GOOS,
		Arch:           runtime.GOARCH,
		Hardware:       hardware,
		TorchIndexURL:  redactIndexURL(torchSourceURL(torchInstallIndexes(hardware))),
		InstallCommand: redactStatusCommand(installCommand),
	}
	all := append(append([]string{}, torchPkgs...), requiredPkgs...)

	if _, err := os.Stat(status.Python); err != nil {
		status.Error = label + " runtime is not installed"
		status.MissingPackages = all
		return status
	}
	venvVersion, probeErr := probePythonVersionAt(ctx, status.Python)
	if probeErr != nil {
		status.Error = fmt.Sprintf("runtime venv python %s is not runnable: %v", status.Python, probeErr)
		status.MissingPackages = all
		return status
	}
	if !hostPythonSupported(venvVersion) {
		status.Error = fmt.Sprintf("runtime venv uses Python %s; %s is required", venvVersion, pythonVersionRangeHint)
		status.MissingPackages = all
		return status
	}
	missing, err := missingPackages(ctx, status.Python, all)
	if err != nil {
		status.Error = err.Error()
		status.MissingPackages = all
		return status
	}
	status.MissingPackages = missing
	status.Ready = len(missing) == 0
	if !status.Ready {
		status.Error = label + " runtime is missing Python packages"
	}
	return status
}

func (m *RuntimeManager) TTSStatus(ctx context.Context) RuntimeStatus {
	return m.pythonRuntimeStatus(ctx, "text-to-speech",
		[]string{"torch", "torchaudio"}, requiredTTSPythonPackages,
		m.TTSInstallCommand(DetectHardware()))
}

func (m *RuntimeManager) EnsureTTSReady(ctx context.Context) error {
	status := m.TTSStatus(ctx)
	if status.Ready {
		return nil
	}
	return &RuntimeNotReadyError{Status: status}
}

// ttsOverlayPackagesFor lists, per backend and platform, the packages kept out
// of the shared venv and installed into a private overlay instead. The overlay
// is installed --no-deps, so every wheel the backend needs is named here and
// anything not named is taken from the venv.
//
// Qwen3-TTS on Apple Silicon runs through MLX. The same checkpoint measured
// five times faster there than through PyTorch's Metal backend on this
// hardware: 0.12s to first audio and a real-time factor of 0.5, against 1.65s
// and 2.6. mlx-audio pins transformers>=5.14 while qwen-tts, which stays
// installed for the fallback, pins <5; it imports and synthesises correctly
// against the venv's 4.57, which is why only the mlx packages go into the
// overlay and transformers is left where it is.
func ttsOverlayPackagesFor(backend, goos, goarch string) []string {
	if backend == "qwen3-tts" && goos == "darwin" && goarch == "arm64" {
		return []string{"mlx-audio", "mlx", "mlx-metal", "miniaudio", "sounddevice"}
	}
	return nil
}

// ttsOverlayProjectRootMarker names the marker some packages look for when they
// call pyrootutils.setup_root(__file__, indicator=".project-root"), walking up
// from the installed module. Upstream repositories keep it at their project
// root; installed as a package there is none, so the overlay provides it.
const ttsOverlayProjectRootMarker = ".project-root"

// TTSOverlayDir reports where a backend's private packages live. Empty when the
// backend needs none, which is the common case.
func (m *RuntimeManager) TTSOverlayDir(backend string) string {
	if len(ttsOverlayPackagesFor(backend, runtime.GOOS, runtime.GOARCH)) == 0 {
		return ""
	}
	return filepath.Join(m.rootDir, "overlays", backend)
}

// EnsureTTSOverlay installs a backend's private packages if they are missing and
// returns the directory to put on PYTHONPATH, or "" when the backend shares
// everything.
func (m *RuntimeManager) EnsureTTSOverlay(ctx context.Context, backend string) (string, error) {
	packages := ttsOverlayPackagesFor(backend, runtime.GOOS, runtime.GOARCH)
	if len(packages) == 0 {
		return "", nil
	}
	dir := m.TTSOverlayDir(backend)
	python := m.PythonPath()
	missing, err := missingPackagesWithPath(ctx, python, dir, importNamesFor(packages))
	if err != nil {
		return "", err
	}
	if len(missing) == 0 {
		return dir, writeOverlayProjectRoot(dir)
	}
	indexes := mlxPackageIndexes()
	if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
		return "", err
	}
	if err := m.uvPipInstallTarget(ctx, python, dir, indexes, packages); err != nil {
		return "", fmt.Errorf("installing %s overlay packages: %w", backend, err)
	}
	if err := writeOverlayProjectRoot(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// imageOverlayPackagesFor lists dependencies which are private to image
// backends. MFLUX is deliberately isolated from the Diffusers environment:
// it owns the MLX implementation and is only usable on Apple Silicon.
// mfluxQwen21Version is the only MFLUX release the MLX Qwen-Image-2.1 worker
// supports; keep it in step with MFLUX_QWEN21_VERSION in diffusers_worker.py.
const mfluxQwen21Version = "0.20.0"

func imageOverlayPackagesFor(backend, goos, goarch string) []string {
	if backend == model.ImageBackendMLXQwen21 && goos == "darwin" && goarch == "arm64" {
		// Pinned: the worker loads pre-converted MLX checkpoints through
		// MFLUX 0.20's Qwen-Image-2.1 internals. 0.21 renamed them and moved
		// to a video VAE layout, and its own loader rejects these checkpoints.
		return []string{"mflux==" + mfluxQwen21Version, "mlx", "mlx-metal"}
	}
	return nil
}

// ImageOverlayDir reports the private package directory used by an image
// backend, or "" when it runs entirely from the shared image venv.
func (m *RuntimeManager) ImageOverlayDir(backend string) string {
	if len(imageOverlayPackagesFor(backend, runtime.GOOS, runtime.GOARCH)) == 0 {
		return ""
	}
	return filepath.Join(m.rootDir, "overlays", backend)
}

// EnsureImageOverlay installs a backend's private packages and returns the
// directory which must be prepended to PYTHONPATH for its worker.
func (m *RuntimeManager) EnsureImageOverlay(ctx context.Context, backend string) (string, error) {
	packages := imageOverlayPackagesFor(backend, runtime.GOOS, runtime.GOARCH)
	if len(packages) == 0 {
		if backend == model.ImageBackendMLXQwen21 {
			return "", fmt.Errorf("%s requires macOS on Apple Silicon", backend)
		}
		return "", nil
	}
	dir := m.ImageOverlayDir(backend)
	python := m.PythonPath()
	missing, err := missingPackagesWithPath(ctx, python, dir, importNamesFor(packages))
	if err != nil {
		return "", err
	}
	mfluxVersion, versionErr := installedPackageVersionWithPath(ctx, python, dir, "mflux")
	if len(missing) == 0 && versionErr == nil && CompareVersions(mfluxVersion, mfluxQwen21Version) == 0 {
		return dir, writeOverlayProjectRoot(dir)
	}
	// A prior unpinned install can leave another MFLUX release in the overlay.
	// Remove it before installing so Python cannot mix modules from releases.
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("removing outdated %s overlay: %w", backend, err)
	}
	indexes := mlxPackageIndexes()
	if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
		return "", err
	}
	// MFLUX needs transformers 5.x and several dependencies which must stay
	// private to this backend; installing them into the shared Diffusers venv
	// would let one model's requirements move every other model's packages.
	if err := m.uvPipInstallTargetWithDeps(ctx, python, dir, indexes, packages); err != nil {
		return "", fmt.Errorf("installing %s overlay packages: %w", backend, err)
	}
	if err := writeOverlayProjectRoot(dir); err != nil {
		return "", err
	}
	return dir, nil
}

func writeOverlayProjectRoot(dir string) error {
	marker := filepath.Join(dir, ttsOverlayProjectRootMarker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		return fmt.Errorf("writing overlay project root marker: %w", err)
	}
	return nil
}

// EnsureModelTTSPackages installs the inference package a specific model family
// needs, mirroring EnsureQwenASRReady. Missing entries are not an error: a model
// served by plain transformers needs nothing extra.
func (m *RuntimeManager) EnsureModelTTSPackages(ctx context.Context, modelName, modelDir string) error {
	packages := modelTTSPackagesFor(modelName, modelDir)
	if len(packages) == 0 {
		return nil
	}
	missing, err := missingPackages(ctx, m.PythonPath(), importNamesFor(packages))
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	indexes := ResolvePackageIndexes(DetectHardware())
	if err := m.ensurePipAndUV(ctx, m.PythonPath(), indexes); err != nil {
		return err
	}
	if err := m.uvPipInstall(ctx, m.PythonPath(), indexes, packages, false, false); err != nil {
		return fmt.Errorf("installing %s dependencies: %w", strings.Join(packages, " "), err)
	}
	// A model's extra packages may hard-pin transformers -- qwen-tts pins
	// transformers==4.57.3 -- which would drag the shared venv below the range
	// the runtime declares and leave the version thrashing between installs.
	// Re-assert the declared constraint afterwards so it only ever moves forward.
	if err := m.uvPipInstall(ctx, m.PythonPath(), indexes, []string{transformersConstraint()}, true, false); err != nil {
		return fmt.Errorf("restoring the transformers version after installing %s: %w", strings.Join(packages, " "), err)
	}
	return nil
}

// transformersConstraint returns the transformers requirement the text-to-speech
// runtime declares, so the restore step cannot drift from the package list.
func transformersConstraint() string {
	for _, spec := range ttsPythonPackages {
		if strings.HasPrefix(spec, "transformers") {
			return spec
		}
	}
	return "transformers"
}

func modelTTSPackagesFor(modelName, modelDir string) []string {
	haystack := strings.ToLower(modelName + " " + filepath.Base(filepath.Clean(modelDir)))
	for family, packages := range modelTTSPackages {
		if strings.Contains(haystack, family) {
			return packages
		}
	}
	return nil
}

// importNamesFor turns package specs into the module names to probe inside the
// venv, dropping extras and normalising separators: "misaki[zh]" is imported as
// "misaki", and an extra that is missing shows up as the base module missing
// only when the base package itself is absent. ordered_set is probed directly
// because it is what misaki's Chinese extra pulls in and what its absence
// breaks.
func importNamesFor(packages []string) []string {
	names := make([]string, 0, len(packages)+1)
	for _, spec := range packages {
		name := strings.TrimSpace(spec)
		for _, sep := range []string{">=", "<=", "==", "!=", "~=", ">", "<"} {
			if index := strings.Index(name, sep); index >= 0 {
				name = strings.TrimSpace(name[:index])
				break
			}
		}
		if index := strings.IndexByte(name, '['); index >= 0 {
			if strings.Contains(spec, "[zh]") {
				names = append(names, "ordered_set")
			}
			name = name[:index]
		}
		name = strings.NewReplacer("-", "_", ".", "_").Replace(name)
		if name == "qwen_tts" {
			names = append(names, "qwen_tts")
			continue
		}
		if name == "mlx_metal" {
			// mlx-metal ships no module of its own, only the Metal library mlx
			// loads; mlx.core importing is what proves it is there.
			names = append(names, "mlx.core")
			continue
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

type RuntimeNotReadyError struct {
	Status RuntimeStatus
}

func (e *RuntimeNotReadyError) Error() string {
	if e.Status.Error != "" {
		return e.Status.Error
	}
	return "Diffusers runtime is not ready"
}

func IsRuntimeNotReady(err error) bool {
	var target *RuntimeNotReadyError
	return errors.As(err, &target)
}

func RuntimeStatusFromError(err error) (RuntimeStatus, bool) {
	var target *RuntimeNotReadyError
	if errors.As(err, &target) {
		return target.Status, true
	}
	return RuntimeStatus{}, false
}

func (m *RuntimeManager) Install(ctx context.Context) (RuntimeStatus, error) {
	return m.InstallWithProgress(ctx, nil)
}

func (m *RuntimeManager) InstallWithProgress(ctx context.Context, progress ProgressFunc) (RuntimeStatus, error) {
	return m.InstallWithProgressOptions(ctx, progress, false)
}

func (m *RuntimeManager) InstallWithProgressOptions(ctx context.Context, progress ProgressFunc, upgradePackages bool) (RuntimeStatus, error) {
	if progress == nil {
		progress = func(string, int, int) {}
	}
	hardware := DetectHardware()
	indexes := ResolvePackageIndexes(hardware)
	torchIndexes := torchInstallIndexes(hardware)
	progress(fmt.Sprintf("detect system %s/%s %s mirror=%s", runtime.GOOS, runtime.GOARCH, hardware, indexes.Mirror), 1, 6)
	progress("prepare image runtime", 2, 6)
	if err := os.MkdirAll(m.rootDir, 0o755); err != nil {
		return m.Status(ctx), fmt.Errorf("creating image runtime directory: %w", err)
	}
	if err := m.ensureVenvForInstall(ctx, progress, 3, 6, upgradePackages); err != nil {
		return m.Status(ctx), err
	}

	python := m.PythonPath()
	progress("prepare pip and uv", 4, 6)
	if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
		return m.Status(ctx), err
	}
	if torchIndexes.TorchIndexURL != "" {
		progress("install PyTorch from "+redactIndexURL(torchIndexes.TorchIndexURL), 5, 6)
	} else if torchIndexes.TorchFindLinksURL != "" && torchIndexes.PyPIIndexURL != "" {
		progress("install PyTorch from "+string(torchIndexes.Mirror)+" mirror", 5, 6)
	} else if torchIndexes.TorchFindLinksURL != "" {
		progress("install PyTorch from "+redactIndexURL(torchIndexes.TorchFindLinksURL), 5, 6)
	} else if torchIndexes.PyPIIndexURL != "" {
		progress("install PyTorch from "+redactIndexURL(torchIndexes.PyPIIndexURL), 5, 6)
	} else {
		progress("install PyTorch", 5, 6)
	}
	if err := m.uvPipInstall(ctx, python, torchIndexes, torchPackages, false, true); err != nil {
		return m.Status(ctx), fmt.Errorf("installing PyTorch: %w", err)
	}
	if err := m.ensureTorchAccelerator(ctx, python, hardware, torchIndexes, progress); err != nil {
		return m.Status(ctx), err
	}
	invalidateTorchProbeCache()
	// transformers carries no upper bound here on purpose: every Diffusers
	// that runs Qwen-Image-2.1 (0.41.0+) requires huggingface-hub>=1.32, while
	// all transformers 4.x cap hub below 1.0, so a transformers<5.0 bound would
	// pin Diffusers to 0.39 and keep QwenImage21Pipeline out of reach. The
	// text-to-speech runtime keeps its own measured <5.0 bound.
	diffusersDeps := []string{"diffusers>=0.34.0", "transformers>=4.48.0", "accelerate", "safetensors", "sentencepiece", "protobuf", "pillow"}
	if indexes.PyPIIndexURL != "" {
		if upgradePackages {
			progress("upgrade Diffusers dependencies from "+redactIndexURL(indexes.PyPIIndexURL), 6, 6)
		} else {
			progress("install Diffusers dependencies from "+redactIndexURL(indexes.PyPIIndexURL), 6, 6)
		}
	} else {
		if upgradePackages {
			progress("upgrade Diffusers dependencies", 6, 6)
		} else {
			progress("install Diffusers dependencies", 6, 6)
		}
	}
	if err := m.uvPipInstall(ctx, python, indexes, diffusersDeps, upgradePackages, false); err != nil {
		return m.Status(ctx), fmt.Errorf("installing Diffusers dependencies: %w", err)
	}

	now := time.Now()
	manifest := RuntimeManifest{
		Python:      python,
		Platform:    runtime.GOOS,
		Arch:        runtime.GOARCH,
		Hardware:    hardware,
		CreatedAt:   now,
		UpdatedAt:   now,
		TorchIndex:  torchSourceURL(torchIndexes),
		PyPIIndex:   indexes.PyPIIndexURL,
		PackageSpec: append(torchPackages, "diffusers", "transformers", "accelerate", "safetensors", "sentencepiece", "protobuf", "pillow"),
	}
	if err := writeManifest(filepath.Join(m.rootDir, manifestFileName), manifest); err != nil {
		return m.Status(ctx), err
	}
	return m.StatusWithVersions(ctx), nil
}

func (m *RuntimeManager) InstallASRWithProgressOptions(ctx context.Context, progress ProgressFunc, upgradePackages bool) (RuntimeStatus, error) {
	if progress == nil {
		progress = func(string, int, int) {}
	}

	hardware := DetectHardware()
	indexes := ResolvePackageIndexes(hardware)
	torchIndexes := torchInstallIndexes(hardware)
	progress(fmt.Sprintf("detect system %s/%s %s mirror=%s", runtime.GOOS, runtime.GOARCH, hardware, indexes.Mirror), 1, 5)
	progress("prepare ASR runtime", 2, 5)
	if err := os.MkdirAll(m.rootDir, 0o755); err != nil {
		return m.ASRStatus(ctx), fmt.Errorf("creating runtime directory: %w", err)
	}
	if err := m.ensureVenvForInstall(ctx, progress, 3, 5, upgradePackages); err != nil {
		return m.ASRStatus(ctx), err
	}

	python := m.PythonPath()
	torchMissing, err := missingPackages(ctx, python, []string{"torch", "torchaudio"})
	if err != nil {
		return m.ASRStatus(ctx), err
	}
	if len(torchMissing) > 0 || upgradePackages {
		if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
			return m.ASRStatus(ctx), err
		}
		if torchIndexes.TorchIndexURL != "" {
			progress("install PyTorch from "+redactIndexURL(torchIndexes.TorchIndexURL), 4, 5)
		} else if torchIndexes.TorchFindLinksURL != "" && torchIndexes.PyPIIndexURL != "" {
			progress("install PyTorch from "+string(torchIndexes.Mirror)+" mirror", 4, 5)
		} else if torchIndexes.TorchFindLinksURL != "" {
			progress("install PyTorch from "+redactIndexURL(torchIndexes.TorchFindLinksURL), 4, 5)
		} else if torchIndexes.PyPIIndexURL != "" {
			progress("install PyTorch from "+redactIndexURL(torchIndexes.PyPIIndexURL), 4, 5)
		} else {
			progress("install PyTorch", 4, 5)
		}
		if err := m.uvPipInstall(ctx, python, torchIndexes, torchPackages, upgradePackages, true); err != nil {
			return m.ASRStatus(ctx), fmt.Errorf("installing PyTorch: %w", err)
		}
	}

	asrMissing, err := missingPackages(ctx, python, requiredASRPythonPackages)
	if err != nil {
		return m.ASRStatus(ctx), err
	}
	if len(asrMissing) == 0 && !upgradePackages {
		return m.ASRStatus(ctx), nil
	}
	installPackages := asrPythonPackages
	if !upgradePackages {
		installPackages = asrMissing
	}
	if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
		return m.ASRStatus(ctx), err
	}
	if indexes.PyPIIndexURL != "" {
		if upgradePackages {
			progress("upgrade ASR dependencies from "+redactIndexURL(indexes.PyPIIndexURL), 5, 5)
		} else {
			progress("install ASR dependencies from "+redactIndexURL(indexes.PyPIIndexURL), 5, 5)
		}
	} else {
		if upgradePackages {
			progress("upgrade ASR dependencies", 5, 5)
		} else {
			progress("install ASR dependencies", 5, 5)
		}
	}
	if err := m.uvPipInstall(ctx, python, indexes, installPackages, upgradePackages, false); err != nil {
		return m.ASRStatus(ctx), fmt.Errorf("installing ASR dependencies: %w", err)
	}

	now := time.Now()
	manifest := RuntimeManifest{
		Python:      python,
		Platform:    runtime.GOOS,
		Arch:        runtime.GOARCH,
		Hardware:    DetectHardware(),
		CreatedAt:   now,
		UpdatedAt:   now,
		TorchIndex:  torchSourceURL(torchIndexes),
		PyPIIndex:   indexes.PyPIIndexURL,
		PackageSpec: append(torchPackages, asrPythonPackages...),
	}
	if err := writeManifest(filepath.Join(m.rootDir, manifestFileName), manifest); err != nil {
		return m.ASRStatus(ctx), err
	}
	return m.ASRStatus(ctx), nil
}

func (m *RuntimeManager) InstallTTSWithProgressOptions(ctx context.Context, progress ProgressFunc, upgradePackages bool) (RuntimeStatus, error) {
	if progress == nil {
		progress = func(string, int, int) {}
	}

	hardware := DetectHardware()
	indexes := ResolvePackageIndexes(hardware)
	torchIndexes := torchInstallIndexes(hardware)
	progress(fmt.Sprintf("detect system %s/%s %s mirror=%s", runtime.GOOS, runtime.GOARCH, hardware, indexes.Mirror), 1, 5)
	progress("prepare text-to-speech runtime", 2, 5)
	if err := os.MkdirAll(m.rootDir, 0o755); err != nil {
		return m.TTSStatus(ctx), fmt.Errorf("creating runtime directory: %w", err)
	}
	if err := m.ensureVenvForInstall(ctx, progress, 3, 5, upgradePackages); err != nil {
		return m.TTSStatus(ctx), err
	}

	python := m.PythonPath()
	torchMissing, err := missingPackages(ctx, python, []string{"torch", "torchaudio"})
	if err != nil {
		return m.TTSStatus(ctx), err
	}
	if len(torchMissing) > 0 || upgradePackages {
		if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
			return m.TTSStatus(ctx), err
		}
		progress("install PyTorch", 4, 5)
		if err := m.uvPipInstall(ctx, python, torchIndexes, torchPackages, upgradePackages, true); err != nil {
			return m.TTSStatus(ctx), fmt.Errorf("installing PyTorch: %w", err)
		}
	}

	ttsMissing, err := missingPackages(ctx, python, requiredTTSPythonPackages)
	if err != nil {
		return m.TTSStatus(ctx), err
	}
	if len(ttsMissing) == 0 && !upgradePackages {
		return m.TTSStatus(ctx), nil
	}
	installPackages := ttsPythonPackages
	if !upgradePackages {
		installPackages = ttsMissing
	}
	if err := m.ensurePipAndUV(ctx, python, indexes); err != nil {
		return m.TTSStatus(ctx), err
	}
	progress("install text-to-speech dependencies", 5, 5)
	if err := m.uvPipInstall(ctx, python, indexes, installPackages, upgradePackages, false); err != nil {
		return m.TTSStatus(ctx), fmt.Errorf("installing text-to-speech dependencies: %w", err)
	}

	now := time.Now()
	manifest := RuntimeManifest{
		Python:      python,
		Platform:    runtime.GOOS,
		Arch:        runtime.GOARCH,
		Hardware:    DetectHardware(),
		CreatedAt:   now,
		UpdatedAt:   now,
		TorchIndex:  torchSourceURL(torchIndexes),
		PyPIIndex:   indexes.PyPIIndexURL,
		PackageSpec: append(torchPackages, ttsPythonPackages...),
	}
	if err := writeManifest(filepath.Join(m.rootDir, manifestFileName), manifest); err != nil {
		return m.TTSStatus(ctx), err
	}
	return m.TTSStatus(ctx), nil
}

func (m *RuntimeManager) EnsureQwenASRReady(ctx context.Context) error {
	if venvVersion, err := probePythonVersionAt(ctx, m.PythonPath()); err == nil && !hostPythonSupported(venvVersion) {
		return fmt.Errorf("runtime venv uses Python %s; %s is required, please reinstall the ASR runtime", venvVersion, pythonVersionRangeHint)
	}
	missing, err := missingPackages(ctx, m.PythonPath(), requiredQwenASRPythonPackages)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	if err := m.ensurePipAndUV(ctx, m.PythonPath(), ResolvePackageIndexes(DetectHardware())); err != nil {
		return err
	}
	if err := m.uvPipInstall(ctx, m.PythonPath(), ResolvePackageIndexes(DetectHardware()), []string{"qwen-asr"}, false, false); err != nil {
		return fmt.Errorf("installing Qwen ASR dependencies: %w", err)
	}
	return nil
}

func (m *RuntimeManager) InstallCommand(hw HardwareKind) []string {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "py -3"
	}
	venv := m.VenvDir()
	if strings.ContainsAny(venv, " \t") {
		venv = fmt.Sprintf("%q", venv)
	}
	pythonPath := m.PythonPath()
	uvPath := m.uvPath()
	indexes := ResolvePackageIndexes(hw)
	torchIndexes := torchInstallIndexes(hw)
	cmd := []string{python, "-m", "venv", venv, "&&", pythonPath, "-m", "ensurepip", "--upgrade", "&&", pythonPath, "-m", "pip", "install", "--upgrade", "pip"}
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", pythonPath, "-m", "pip", "install", "uv")
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath)
	cmd = append(cmd, torchPackageSpecs(hw, torchIndexes)...)
	cmd = append(cmd, torchInstallIndexArgs(torchIndexes)...)
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath, "diffusers>=0.34.0", "transformers>=4.48.0", "accelerate", "safetensors", "sentencepiece", "protobuf", "pillow")
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "--index-url", indexes.PyPIIndexURL)
	}
	return cmd
}

func (m *RuntimeManager) ASRInstallCommand(hw HardwareKind) []string {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "py -3"
	}
	venv := m.VenvDir()
	if strings.ContainsAny(venv, " \t") {
		venv = fmt.Sprintf("%q", venv)
	}
	pythonPath := m.PythonPath()
	uvPath := m.uvPath()
	indexes := ResolvePackageIndexes(hw)
	torchIndexes := torchInstallIndexes(hw)
	cmd := []string{python, "-m", "venv", venv, "&&", pythonPath, "-m", "ensurepip", "--upgrade", "&&", pythonPath, "-m", "pip", "install", "--upgrade", "pip"}
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", pythonPath, "-m", "pip", "install", "uv")
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath)
	cmd = append(cmd, torchPackageSpecs(hw, torchIndexes)...)
	cmd = append(cmd, torchInstallIndexArgs(torchIndexes)...)
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath)
	cmd = append(cmd, asrPythonPackages...)
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "--index-url", indexes.PyPIIndexURL)
	}
	return cmd
}

func (m *RuntimeManager) TTSInstallCommand(hw HardwareKind) []string {
	return m.venvInstallCommand(hw, torchPackages, ttsPythonPackages)
}

// venvInstallCommand renders the shell command a user can run by hand to build
// one of the Python runtimes, matching what the installer does.
func (m *RuntimeManager) venvInstallCommand(hw HardwareKind, torchPkgs, packages []string) []string {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "py -3"
	}
	venv := m.VenvDir()
	if strings.ContainsAny(venv, " \t") {
		venv = fmt.Sprintf("%q", venv)
	}
	pythonPath := m.PythonPath()
	uvPath := m.uvPath()
	indexes := ResolvePackageIndexes(hw)
	torchIndexes := torchInstallIndexes(hw)
	cmd := []string{python, "-m", "venv", venv, "&&", pythonPath, "-m", "ensurepip", "--upgrade", "&&", pythonPath, "-m", "pip", "install", "--upgrade", "pip"}
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", pythonPath, "-m", "pip", "install", "uv")
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "-i", indexes.PyPIIndexURL)
	}
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath)
	cmd = append(cmd, torchPkgs...)
	cmd = append(cmd, torchInstallIndexArgs(torchIndexes)...)
	cmd = append(cmd, "&&", uvPath, "pip", "install", "--python", pythonPath)
	cmd = append(cmd, packages...)
	if indexes.PyPIIndexURL != "" {
		cmd = append(cmd, "--index-url", indexes.PyPIIndexURL)
	}
	return cmd
}

// DetectHardware picks the PyTorch wheel family before torch is installed.
// nvidia-smi is the strongest signal, but GPU containers often ship the driver
// libraries and device nodes without the binary, so those count too. Getting
// this wrong installs a CPU-only wheel and silently runs image generation on
// the CPU (issue #370).
//
// CSGHUB_LITE_AI_RUNTIME_DEVICE=cpu forces the CPU path. It is an escape hatch
// for GPU hosts where the device is visible to detection but unusable by
// torch (broken driver, missing libraries, CUDA_VISIBLE_DEVICES=""): without
// it those hosts cannot run image generation at all. macOS is excluded because
// MPS is the intended accelerator there and the override targets CUDA/ROCm
// wheel-family misdetection; forcing CPU would silently disable MPS.
func DetectHardware() HardwareKind {
	if hw, ok := hardwareOverride(runtime.GOOS, os.Getenv(aiRuntimeDeviceEnv)); ok {
		return hw
	}
	return detectHardware(runtime.GOOS, pathExists, exec.LookPath, hardware.ResolveNVIDIASMI)
}

func hardwareOverride(goos, value string) (HardwareKind, bool) {
	if goos == "darwin" {
		return "", false
	}
	if strings.EqualFold(strings.TrimSpace(value), "cpu") {
		return HardwareCPU, true
	}
	return "", false
}

func detectHardware(goos string, exists func(string) bool, lookPath func(string) (string, error), resolveNVIDIASMI func() (string, error)) HardwareKind {
	switch goos {
	case "darwin":
		return HardwareMPS
	case "linux":
		if hasNVIDIAGPU(goos, exists, resolveNVIDIASMI) {
			return HardwareCUDA
		}
		if hasROCmGPU(exists, lookPath) {
			return HardwareROCm
		}
	case "windows":
		if hasNVIDIAGPU(goos, exists, resolveNVIDIASMI) {
			return HardwareCUDA
		}
	}
	return HardwareCPU
}

// hasNVIDIAGPU accepts the device nodes and nvidia-smi as proof: GPU containers
// commonly mount the driver libraries and /dev/nvidia* without the nvidia-smi
// binary (issue #370). NVIDIA_VISIBLE_DEVICES is deliberately not consulted,
// because CUDA base images set it in their own environment even when no GPU is
// attached; trusting it would turn a working CPU setup into a failing CUDA
// one. /proc/driver/nvidia/version is not consulted either: /proc reflects the
// host kernel, so it is visible in containers that were started without GPU
// devices, which would make every CPU container on a GPU host look like CUDA.
func hasNVIDIAGPU(goos string, exists func(string) bool, resolveNVIDIASMI func() (string, error)) bool {
	if _, err := resolveNVIDIASMI(); err == nil {
		return true
	}
	if goos != "linux" {
		return false
	}
	for _, path := range []string{"/dev/nvidia0", "/dev/nvidiactl"} {
		if exists(path) {
			return true
		}
	}
	return false
}

// hasROCmGPU requires both ROCm userspace (the tools or /opt/rocm) and the
// /dev/kfd device node. Userspace alone is not proof: a ROCm-capable image
// started without the device is still a CPU runtime, and choosing the ROCm
// wheel there would install it and then block image generation. /dev/kfd alone
// is not proof either, because AMD display systems load it without ROCm.
func hasROCmGPU(exists func(string) bool, lookPath func(string) (string, error)) bool {
	if !exists("/dev/kfd") {
		return false
	}
	if _, err := lookPath("rocminfo"); err == nil {
		return true
	}
	if _, err := lookPath("rocm-smi"); err == nil {
		return true
	}
	return exists("/opt/rocm")
}

func TorchIndexURL(hw HardwareKind) string {
	return torchSourceURL(torchInstallIndexes(hw))
}

func PyPIIndexURL() string {
	return ResolvePackageIndexes(DetectHardware()).PyPIIndexURL
}

func torchPackageSpecs(hw HardwareKind, indexes PackageIndexes) []string {
	return append([]string(nil), torchPackages...)
}

func ResolvePackageIndexes(hw HardwareKind) PackageIndexes {
	mirror := ResolvePackageMirror()
	indexes := PackageIndexes{Mirror: mirror}
	switch mirror {
	case PackageMirrorAliyun:
		indexes.PyPIIndexURL = aliyunPyPIIndex
		switch hw {
		case HardwareCUDA:
			indexes.TorchFindLinksURL = aliyunTorchRoot + "/cu128"
		case HardwareROCm:
			indexes.TorchFindLinksURL = aliyunTorchRoot + "/rocm7.1"
		case HardwareCPU:
			indexes.TorchFindLinksURL = aliyunTorchRoot + "/cpu"
		case HardwareMPS:
			// macOS MPS wheels are published through PyPI; use the Aliyun PyPI
			// mirror rather than a CUDA/ROCm-specific PyTorch wheel index.
		}
	case PackageMirrorTsinghua:
		indexes.PyPIIndexURL = tsinghuaPyPIIndex
	case PackageMirrorOfficial:
		switch hw {
		case HardwareCUDA:
			indexes.TorchIndexURL = officialTorchRoot + "/cu128"
		case HardwareROCm:
			indexes.TorchIndexURL = officialTorchRoot + "/rocm7.1"
		case HardwareCPU:
			indexes.TorchIndexURL = officialTorchRoot + "/cpu"
		case HardwareMPS:
			// macOS torch wheels are served from PyPI.
		}
	}
	if v := strings.TrimSpace(os.Getenv(torchIndexOverrideEnv)); v != "" {
		indexes.TorchIndexURL = v
		indexes.TorchFindLinksURL = ""
	}
	if v := strings.TrimSpace(os.Getenv(pypiIndexOverrideEnv)); v != "" {
		indexes.PyPIIndexURL = v
	}
	return indexes
}

// torchInstallIndexes keeps PyTorch on the Aliyun wheel mirror. CUDA, ROCm,
// and CPU builds are published there as find-links, while their dependencies
// stay on the Aliyun PyPI index. CSGHUB_LITE_TORCH_INDEX_URL replaces that
// choice; the general PyPI mirror does not.
func torchInstallIndexes(hw HardwareKind) PackageIndexes {
	if v := strings.TrimSpace(os.Getenv(torchIndexOverrideEnv)); v != "" {
		return PackageIndexes{TorchIndexURL: v}
	}
	indexes := PackageIndexes{Mirror: PackageMirrorAliyun, PyPIIndexURL: aliyunPyPIIndex}
	switch hw {
	case HardwareCUDA:
		indexes.TorchFindLinksURL = aliyunTorchRoot + "/cu128"
	case HardwareROCm:
		indexes.TorchFindLinksURL = aliyunTorchRoot + "/rocm7.1"
	case HardwareCPU:
		indexes.TorchFindLinksURL = aliyunTorchRoot + "/cpu"
	}
	return indexes
}

// mlxPackageIndexes installs the private MLX image overlay from the Tsinghua
// PyPI mirror. An explicit PyPI override applies here too.
func mlxPackageIndexes() PackageIndexes {
	if v := strings.TrimSpace(os.Getenv(pypiIndexOverrideEnv)); v != "" {
		return PackageIndexes{PyPIIndexURL: v}
	}
	return PackageIndexes{Mirror: PackageMirrorTsinghua, PyPIIndexURL: tsinghuaPyPIIndex}
}

func torchSourceURL(indexes PackageIndexes) string {
	if indexes.TorchIndexURL != "" {
		return indexes.TorchIndexURL
	}
	return indexes.TorchFindLinksURL
}

func ResolvePackageMirror() PackageMirror {
	switch normalizeMirrorValue(os.Getenv(mirrorModeEnv)) {
	case "tsinghua", "tuna":
		return PackageMirrorTsinghua
	case "aliyun":
		return PackageMirrorAliyun
	case "cn", "china", "domestic":
		return PackageMirrorTsinghua
	case "official", "global", "foreign", "overseas", "off":
		return PackageMirrorOfficial
	}

	switch normalizeMirrorValue(os.Getenv(regionEnv)) {
	case "cn", "china", "mainland":
		return PackageMirrorTsinghua
	case "intl", "international", "global", "foreign", "overseas":
		return PackageMirrorOfficial
	}

	if isChinaLocale() {
		return PackageMirrorTsinghua
	}
	return PackageMirrorOfficial
}

func normalizeMirrorValue(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func isChinaLocale() bool {
	for _, key := range []string{"LC_ALL", "LC_MESSAGES", "LC_CTYPE", "LANG"} {
		if strings.Contains(strings.ToLower(os.Getenv(key)), "zh_cn") {
			return true
		}
	}
	tz := strings.ToLower(os.Getenv("TZ"))
	switch tz {
	case "asia/shanghai", "asia/chongqing", "asia/harbin", "asia/urumqi", "prc":
		return true
	}
	return false
}

// minimumHostPythonMinor is the lowest minor version accepted for host
// Python interpreters. qwen-asr pins accelerate versions that require
// Python>=3.10, so anything older cannot run the full ASR stack.
const minimumHostPythonMinor = 10

// maxHostPythonMinor is the newest minor version accepted for host Python
// interpreters. The ASR stack (torch, funasr, qwen-asr) is verified to
// install and run on this range; pre-release Pythons stay out.
const maxHostPythonMinor = 14

// pythonVersionRangeHint mirrors the supported range in user-facing errors.
const pythonVersionRangeHint = "Python 3.10-3.14"

// hostPythonEnv lets users point the runtime at a specific interpreter,
// which is also the escape hatch when automatic detection picks wrong.
const hostPythonEnv = "CSGHUB_LITE_HOST_PYTHON"

// candidateHostPythons lists interpreters from newest to oldest so a
// machine with several Pythons gets the newest compatible one, falling
// back to older Pythons (including the macOS system 3.9) only when no
// newer interpreter exists.
func candidateHostPythons() []string {
	versioned := make([]string, 0, maxHostPythonMinor-minimumHostPythonMinor+1)
	for minor := maxHostPythonMinor; minor >= minimumHostPythonMinor; minor-- {
		versioned = append(versioned, fmt.Sprintf("python3.%d", minor))
	}
	return append(versioned, "python3", "python")
}

// wellKnownHostPythonPaths lists absolute interpreter locations that GUI
// processes may not see on PATH. Desktop csghub-lite is launched by
// Finder/launchd with a minimal PATH (/usr/bin:/bin:...), so Homebrew,
// python.org, MacPorts, pyenv, and user-level installs are invisible to
// exec.LookPath even though the user installed them. Like internal/convert,
// probe these well-known locations as a fallback, newest to oldest.
func wellKnownHostPythonPaths() []string {
	userLocal := func(sub ...string) string {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		return filepath.Join(append([]string{home, ".local", "bin"}, sub...)...)
	}
	pyenvShims := func(sub ...string) string {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		return filepath.Join(append([]string{home, ".pyenv", "shims"}, sub...)...)
	}

	var paths []string
	switch runtime.GOOS {
	case "darwin":
		for minor := maxHostPythonMinor; minor >= minimumHostPythonMinor; minor-- {
			v := fmt.Sprintf("3.%d", minor)
			paths = append(paths,
				fmt.Sprintf("/opt/homebrew/bin/python%s", v),
				fmt.Sprintf("/usr/local/bin/python%s", v),
				fmt.Sprintf("/Library/Frameworks/Python.framework/Versions/%s/bin/python%s", v, v),
				fmt.Sprintf("/opt/local/bin/python%s", v),
			)
		}
		paths = append(paths, "/opt/homebrew/bin/python3", "/usr/local/bin/python3", "/opt/local/bin/python3")
	case "linux":
		for minor := maxHostPythonMinor; minor >= minimumHostPythonMinor; minor-- {
			v := fmt.Sprintf("3.%d", minor)
			paths = append(paths,
				fmt.Sprintf("/usr/local/bin/python%s", v),
				fmt.Sprintf("/usr/bin/python%s", v),
				fmt.Sprintf("/snap/bin/python%s", v),
			)
		}
		paths = append(paths, "/usr/local/bin/python3", "/usr/bin/python3", "/snap/bin/python3")
	}
	for _, fancy := range []func(...string) string{userLocal, pyenvShims} {
		for minor := maxHostPythonMinor; minor >= minimumHostPythonMinor; minor-- {
			if p := fancy(fmt.Sprintf("python3.%d", minor)); p != "" {
				paths = append(paths, p)
			}
		}
		if p := fancy("python3"); p != "" {
			paths = append(paths, p)
		}
		if p := fancy("python"); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

func hostPythonSupported(version string) bool {
	minor, ok := parsePythonMinor(version)
	return ok && minor >= minimumHostPythonMinor && minor <= maxHostPythonMinor
}

func parsePythonMinor(version string) (int, bool) {
	parts := strings.SplitN(strings.TrimSpace(version), ".", 3)
	if len(parts) < 2 || parts[0] != "3" {
		return 0, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, false
	}
	return minor, true
}

func findHostPython() (string, error) {
	return findHostPythonWithContext(context.Background())
}

func findHostPythonWithContext(ctx context.Context) (string, error) {
	if path := strings.TrimSpace(os.Getenv(hostPythonEnv)); path != "" {
		version, err := probePythonVersionAt(ctx, path)
		if err != nil {
			return "", fmt.Errorf("%s=%s 不是可用的 Python 解释器", hostPythonEnv, path)
		}
		if !hostPythonSupported(version) {
			return "", fmt.Errorf("%s=%s 是 Python %s，请使用 %s", hostPythonEnv, path, version, pythonVersionRangeHint)
		}
		log.Printf("PYTHON: selected host interpreter path=%s version=%s source=%s", path, version, hostPythonEnv)
		return path, nil
	}
	if runtime.GOOS == "windows" {
		return findWindowsHostPython()
	}
	return findHostPythonFrom(ctx, candidateHostPythons(), wellKnownHostPythonPaths())
}

// findHostPythonFrom scans explicit candidate lists; split out so tests can
// inject fake interpreter locations instead of depending on what the host
// machine happens to have installed.
func findHostPythonFrom(ctx context.Context, pathCandidates, wellKnownPaths []string) (string, error) {
	var lastUnsupported string

	// Candidates are ordered newest-first by name, but a name says nothing about
	// what it points at: a machine can have a python3.11 binary while plain
	// python3 is 3.14. Taking the first name that resolves would then pick 3.11
	// and constrain every wheel the runtime installs. Probe the candidates and
	// keep the highest supported version instead, preferring the earlier
	// candidate on a tie so an explicit python3.X still wins over a bare
	// python3 of the same version.
	bestPath, bestMinor := "", 0
	scan := func(path string) {
		if path == "" {
			return
		}
		version, err := probePythonVersionAt(ctx, path)
		if err != nil {
			return
		}
		if !hostPythonSupported(version) {
			if lastUnsupported == "" {
				lastUnsupported = fmt.Sprintf("%s (Python %s)", path, version)
			}
			return
		}
		minor, _ := parsePythonMinor(version)
		if minor > bestMinor {
			bestPath, bestMinor = path, minor
		}
	}

	for _, candidate := range pathCandidates {
		if path, err := exec.LookPath(candidate); err == nil {
			scan(path)
			// Nothing can beat the top of the supported range, so stop probing.
			if bestMinor == maxHostPythonMinor {
				break
			}
		}
	}
	// Well-known absolute paths are only consulted when PATH yielded nothing:
	// a GUI launch has a minimal PATH and cannot see Homebrew or pyenv.
	if bestPath == "" {
		for _, path := range wellKnownPaths {
			if _, err := os.Stat(path); err == nil {
				scan(path)
				if bestMinor == maxHostPythonMinor {
					break
				}
			}
		}
	}
	if bestPath != "" {
		log.Printf("PYTHON: selected host interpreter path=%s version=3.%d", bestPath, bestMinor)
		return bestPath, nil
	}
	if lastUnsupported != "" {
		return "", fmt.Errorf("检测到 %s，AI 运行时需要 %s，请安装后重试", lastUnsupported, pythonVersionRangeHint)
	}
	return "", errors.New("未找到可用的 Python 解释器，AI 运行时需要 " + pythonVersionRangeHint)
}

func findWindowsHostPython() (string, error) {
	candidates := []struct {
		name string
		args []string
	}{
		{name: "py", args: []string{"-3.14"}},
		{name: "py", args: []string{"-3.13"}},
		{name: "py", args: []string{"-3.12"}},
		{name: "py", args: []string{"-3.11"}},
		{name: "py", args: []string{"-3.10"}},
		{name: "python"},
	}
	var detectedVersion string
	for _, candidate := range candidates {
		if _, err := exec.LookPath(candidate.name); err != nil {
			continue
		}
		path, version, err := probePython(candidate.name, candidate.args...)
		if err != nil {
			continue
		}
		if detectedVersion == "" {
			detectedVersion = version
		}
		if hostPythonSupported(version) {
			log.Printf("PYTHON: selected host interpreter path=%s version=%s", path, version)
			return path, nil
		}
	}
	if detectedVersion != "" {
		return "", fmt.Errorf("检测到 Python %s，其 Windows wheel 生态尚不完整，请安装 Python %s", detectedVersion, pythonVersionRangeHint)
	}
	return "", errors.New(pythonVersionRangeHint + " is required to install the Diffusers runtime")
}

func probePython(name string, args ...string) (string, string, error) {
	script := "import sys\nprint(sys.executable)\nprint(f'{sys.version_info[0]}.{sys.version_info[1]}')\n"
	cmdArgs := append(append([]string{}, args...), "-c", script)
	out, err := exec.Command(name, cmdArgs...).Output()
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return "", "", fmt.Errorf("unexpected Python probe output: %q", strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), nil
}

// probePythonVersionAt reports the version of a specific interpreter path.
func probePythonVersionAt(ctx context.Context, path string) (string, error) {
	_, version, err := probePythonWithContext(ctx, path)
	return version, err
}

func probePythonWithContext(ctx context.Context, name string, args ...string) (string, string, error) {
	script := "import sys\nprint(sys.executable)\nprint(f'{sys.version_info[0]}.{sys.version_info[1]}')\n"
	cmdArgs := append(append([]string{}, args...), "-c", script)
	out, err := exec.CommandContext(ctx, name, cmdArgs...).Output()
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return "", "", fmt.Errorf("unexpected Python probe output: %q", strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1]), nil
}

func missingPackages(ctx context.Context, python string, packages []string) ([]string, error) {
	script := `import importlib.util, json, sys
missing = [name for name in sys.argv[1:] if importlib.util.find_spec(name) is None]
print(json.dumps(missing))
`
	args := append([]string{"-c", script}, packages...)
	cmd := exec.CommandContext(ctx, python, args...)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("checking Diffusers runtime packages: %w", err)
	}
	var missing []string
	if err := json.Unmarshal(out, &missing); err != nil {
		return nil, fmt.Errorf("decoding runtime package check: %w", err)
	}
	return missing, nil
}

// installedPackageVersion returns the version string of an installed pip
// package by probing the venv's Python interpreter. Returns "" when the
// package is not installed or the probe fails.
func installedPackageVersion(ctx context.Context, python, pkg string) string {
	script := fmt.Sprintf(`import importlib.metadata; print(importlib.metadata.version("%s"))`, pkg)
	out, err := exec.CommandContext(ctx, python, "-c", script).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// installedPackageVersionWithPath probes a package version with a private
// overlay preceding the shared runtime packages.
func installedPackageVersionWithPath(ctx context.Context, python, overlayDir, pkg string) (string, error) {
	script := fmt.Sprintf(`import importlib.metadata; print(importlib.metadata.version("%s"))`, pkg)
	cmd := exec.CommandContext(ctx, python, "-c", script)
	cmd.Env = WithPythonPath(os.Environ(), overlayDir)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// redactIndexURL hides credentials embedded in a package index URL. Private
// mirrors are sometimes configured as https://user:token@host/... through
// CSGHUB_LITE_PYPI_INDEX_URL or CSGHUB_LITE_TORCH_INDEX_URL, and progress
// messages must not print them to terminals, logs, or SSE streams. The query
// string is dropped entirely: indexes sometimes carry tokens there, and a
// progress message never needs it. The last @ in the authority separates the
// credentials, so a password containing an unescaped @ is hidden whole.
func redactIndexURL(url string) string {
	if q := strings.IndexAny(url, "?#"); q >= 0 {
		url = url[:q]
	}
	scheme := strings.Index(url, "://")
	if scheme < 0 {
		return url
	}
	rest := url[scheme+3:]
	authority := rest
	if slash := strings.Index(rest, "/"); slash >= 0 {
		authority = rest[:slash]
	}
	at := strings.LastIndex(authority, "@")
	if at < 0 {
		return url
	}
	return url[:scheme+3] + "***" + rest[at:]
}

// redactStatusCommand redacts credentials embedded in package index URLs from
// a rendered install command before it lands in a RuntimeStatus, which the
// server serves over HTTP. The command is unchanged for public mirrors, where
// the index URL carries no credentials.
func redactStatusCommand(cmd []string) []string {
	redacted := make([]string, len(cmd))
	for i, arg := range cmd {
		redacted[i] = redactIndexURL(arg)
	}
	return redacted
}

// urlUserinfoRe matches credentials embedded in a URL authority, as in
// https://user:token@mirror.example.com/simple. The repeated group is greedy
// up to the last @ of the authority, so a password containing an unescaped @
// (https://user:p@ss@mirror.example.com) is redacted whole instead of
// leaving a tail behind.
var urlUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)([^/@\s"']+@)+`)

// urlQueryRe matches a URL's query string, as in
// https://mirror.example.com/simple?X-Amz-Signature=abc123. Private indexes
// authenticate through query parameters whose names cannot be enumerated
// (token=..., X-Amz-Signature=..., X-Amz-Credential=...), so the whole query
// is dropped, matching what redactIndexURL does for progress messages.
var urlQueryRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://[^\s"'<>?]+)\?[^\s"'<>]+`)

// credentialParamRe matches credential-looking parameters outside a URL, as
// in "authentication failed for token=secret". URLs are handled above by
// dropping the whole query.
var credentialParamRe = regexp.MustCompile(`(?i)(token|password|passwd|secret|api[_-]?key|access[_-]?key|auth)=[^&\s"']+`)

// redactSecrets removes credential-bearing URLs and query parameters from a
// line of pip/uv output, which echoes the configured index URLs when
// resolution fails.
func redactSecrets(line string) string {
	line = urlUserinfoRe.ReplaceAllString(line, "$1***@")
	line = urlQueryRe.ReplaceAllString(line, "$1")
	return credentialParamRe.ReplaceAllString(line, "$1=***")
}

// redactingWriter forwards pip/uv output with credentials redacted. Lines are
// flushed at \n and \r boundaries, the latter because progress bars redraw
// with carriage returns; a URL split across writes stays buffered until its
// line completes.
type redactingWriter struct {
	w   io.Writer
	buf []byte
}

func (r *redactingWriter) Write(p []byte) (int, error) {
	r.buf = append(r.buf, p...)
	for {
		i := bytes.IndexAny(r.buf, "\n\r")
		if i < 0 {
			break
		}
		line := r.buf[:i+1]
		r.buf = r.buf[i+1:]
		if _, err := r.w.Write([]byte(redactSecrets(string(line)))); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Flush writes a trailing partial line, redacted, so buffered output cannot
// outlive the command.
func (r *redactingWriter) Flush() error {
	if len(r.buf) == 0 {
		return nil
	}
	_, err := r.w.Write([]byte(redactSecrets(string(r.buf))))
	r.buf = nil
	return err
}

// latestPyPIPackageVersion queries for the latest released version of a package.
// When a mirror index URL is configured (e.g. Aliyun), it parses the mirror's
// simple index page so the "latest version" reflects what the installer can
// actually install from that mirror. Falls back to the official PyPI JSON API
// when no mirror is configured or the mirror lookup fails; the fallback means
// the result no longer describes the configured index.
func latestPyPIPackageVersion(pkg, pypiIndexURL string) string {
	return latestVersionWithFallback(pkg, pypiIndexURL, fmt.Sprintf("https://pypi.org/pypi/%s/json", pkg))
}

// latestVersionWithFallback resolves the latest version of pkg from the
// configured mirror index, falling back to the official index URL when the
// mirror lookup fails. Both URLs are parameters so tests can point them at
// local servers.
func latestVersionWithFallback(pkg, mirrorIndexURL, fallbackURL string) string {
	if mirrorIndexURL != "" {
		simpleURL := strings.TrimSuffix(mirrorIndexURL, "/") + "/" + pkg + "/"
		if v := latestVersionFromSimplePage(simpleURL); v != "" {
			return v
		}
	}
	return fetchPyPIVersion(fallbackURL)
}

func fetchPyPIVersion(url string) string {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var data struct {
		Info struct {
			Version string `json:"version"`
		} `json:"info"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ""
	}
	return data.Info.Version
}

// latestVersionFromSimplePage fetches a PEP 503 simple index page and returns
// the highest version number found. The page lists files as
// <a href="...">pkg-1.2.3-py3-none-any.whl</a>; we extract version numbers and
// pick the maximum by semantic ordering.
func latestVersionFromSimplePage(url string) string {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return ""
	}
	// Match version-like strings in href text: pkg-1.2.3[-...]
	re := regexp.MustCompile(`-(\d+\.\d+\.\d+(?:\.\d+)*)`)
	matches := re.FindAllStringSubmatch(string(body), -1)
	var best string
	for _, m := range matches {
		v := m[1]
		if CompareVersions(v, best) > 0 {
			best = v
		}
	}
	return best
}

// CompareVersions returns 1 if a > b, -1 if a < b, 0 if equal. It compares
// dot-separated numeric version strings such as Python package versions and is
// exported so CLI reporting can reuse it instead of growing another copy.
func CompareVersions(a, b string) int {
	if b == "" {
		return 1
	}
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var na, nb int
		if i < len(pa) {
			na, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			nb, _ = strconv.Atoi(pb[i])
		}
		if na > nb {
			return 1
		}
		if na < nb {
			return -1
		}
	}
	return 0
}

// missingPackagesWithPath probes for packages with an overlay directory placed
// ahead of the venv's site-packages, the same way the worker will see them.
func missingPackagesWithPath(ctx context.Context, python, overlayDir string, packages []string) ([]string, error) {
	// find_spec on a dotted name imports the parent first and raises when the
	// parent is absent, so a probe such as mlx.core has to count that as
	// missing rather than fail the whole check.
	script := `import importlib.util, json, sys
def missing(name):
    try:
        return importlib.util.find_spec(name) is None
    except Exception:
        return True
print(json.dumps([name for name in sys.argv[1:] if missing(name)]))
`
	args := append([]string{"-c", script}, packages...)
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.Env = WithPythonPath(os.Environ(), overlayDir)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("checking overlay packages: %w", err)
	}
	var missing []string
	if err := json.Unmarshal(out, &missing); err != nil {
		return nil, fmt.Errorf("decoding overlay package check: %w", err)
	}
	return missing, nil
}

// WithPythonPath prepends dir to PYTHONPATH. Entries there are searched before
// the venv's site-packages, which is what makes an overlay override a shared
// package for one backend only.
func WithPythonPath(env []string, dir string) []string {
	if strings.TrimSpace(dir) == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	existing := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, "PYTHONPATH=") {
			existing = strings.TrimPrefix(entry, "PYTHONPATH=")
			continue
		}
		out = append(out, entry)
	}
	value := dir
	if existing != "" {
		value = dir + string(os.PathListSeparator) + existing
	}
	return append(out, "PYTHONPATH="+value)
}

// runPythonScript runs python -c script and reports the process exit code
// together with the tail of its output, so callers can treat a deliberate
// exit code as a result and everything else as a failure. The output is
// redacted before it is truncated: a truncation boundary falling inside a
// credential-bearing URL would leave a fragment the redactor can no longer
// recognize.
func runPythonScript(ctx context.Context, python, script string) (int, string, error) {
	cmd := exec.CommandContext(ctx, python, "-c", script)
	out, err := cmd.CombinedOutput()
	tail := redactSecrets(strings.TrimSpace(string(out)))
	if len(tail) > 2048 {
		tail = tail[len(tail)-2048:]
	}
	if err == nil {
		return 0, tail, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), tail, nil
	}
	return -1, tail, err
}

func verifyPythonScript(ctx context.Context, python, script string) error {
	code, tail, err := runPythonScript(ctx, python, script)
	if err == nil && code == 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("python import check failed: %v: %s", err, tail)
	}
	return fmt.Errorf("python import check failed: %s", tail)
}

func (m *RuntimeManager) uninstallBrokenWindowsTorchaudio(ctx context.Context, python string) error {
	missing, err := missingPackages(ctx, python, []string{"torchaudio"})
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		return nil
	}
	if err := runCommand(ctx, python, "-c", "import torchaudio"); err == nil {
		return nil
	}
	log.Printf("EMBEDDING RUNTIME: torchaudio is installed but fails to import; removing it (see issue #54)")
	// Use the venv's own pip so removal works offline; fall back to ensurepip
	// once if the venv somehow lacks pip.
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), python, "-m", "pip", "uninstall", "-y", "torchaudio"); err != nil {
		if bootErr := runCommandEnv(ctx, m.installSubprocessEnv(), python, "-m", "ensurepip", "--upgrade"); bootErr != nil {
			return fmt.Errorf("removing broken torchaudio from embedding runtime: %w", err)
		}
		if err := runCommandEnv(ctx, m.installSubprocessEnv(), python, "-m", "pip", "uninstall", "-y", "torchaudio"); err != nil {
			return fmt.Errorf("removing broken torchaudio from embedding runtime: %w", err)
		}
	}
	log.Printf("EMBEDDING RUNTIME: removed broken torchaudio")
	return nil
}

func (m *RuntimeManager) ensurePipAndUV(ctx context.Context, python string, indexes PackageIndexes) error {
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), python, "-m", "ensurepip", "--upgrade"); err != nil {
		return fmt.Errorf("bootstrapping pip: %w", err)
	}
	pipArgs := []string{"-m", "pip", "install", "--upgrade", "pip"}
	if indexes.PyPIIndexURL != "" {
		pipArgs = append(pipArgs, "-i", indexes.PyPIIndexURL)
	}
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), python, pipArgs...); err != nil {
		return fmt.Errorf("upgrading pip: %w", err)
	}
	if _, err := os.Stat(m.uvPath()); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking uv: %w", err)
	}
	uvArgs := []string{"-m", "pip", "install", "uv"}
	if indexes.PyPIIndexURL != "" {
		uvArgs = append(uvArgs, "-i", indexes.PyPIIndexURL)
	}
	if err := runCommandEnv(ctx, m.installSubprocessEnv(), python, uvArgs...); err != nil {
		return fmt.Errorf("installing uv: %w", err)
	}
	return nil
}

func (m *RuntimeManager) uvPipInstall(ctx context.Context, python string, indexes PackageIndexes, packages []string, upgrade, torchInstall bool) error {
	if len(packages) == 0 {
		return nil
	}
	args := []string{"pip", "install", "--python", python}
	if upgrade {
		args = append(args, "--upgrade")
	}
	args = append(args, packages...)
	if torchInstall {
		args = append(args, torchInstallIndexArgs(indexes)...)
	} else if indexes.PyPIIndexURL != "" {
		args = append(args, "--index-url", indexes.PyPIIndexURL)
	}
	return runCommandEnv(ctx, m.installSubprocessEnv(), m.uvPath(), args...)
}

// uvPipInstallReinstall replaces the given packages even when the installed
// version satisfies the request. A plain install leaves an existing +cpu torch
// in place, which is how a GPU host can keep a CPU wheel indefinitely.
func (m *RuntimeManager) uvPipInstallReinstall(ctx context.Context, python string, indexes PackageIndexes, packages []string) error {
	if len(packages) == 0 {
		return nil
	}
	args := []string{"pip", "install", "--python", python, "--reinstall"}
	args = append(args, packages...)
	args = append(args, torchInstallIndexArgs(indexes)...)
	return runCommandEnv(ctx, m.installSubprocessEnv(), m.uvPath(), args...)
}

// uvPipInstallTarget installs into a plain directory instead of the venv, so a
// package can be present for one backend without changing what every other
// backend imports. --no-deps is deliberate: the overlay holds only the packages
// that actually conflict, and everything else is reused from the shared venv.
func (m *RuntimeManager) uvPipInstallTarget(ctx context.Context, python, targetDir string, indexes PackageIndexes, packages []string) error {
	if len(packages) == 0 {
		return nil
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("creating overlay directory: %w", err)
	}
	args := []string{"pip", "install", "--python", python, "--target", targetDir, "--no-deps"}
	args = append(args, packages...)
	if indexes.PyPIIndexURL != "" {
		args = append(args, "--index-url", indexes.PyPIIndexURL)
	}
	return runCommandEnv(ctx, m.installSubprocessEnv(), m.uvPath(), args...)
}

func (m *RuntimeManager) uvPipInstallTargetWithDeps(ctx context.Context, python, targetDir string, indexes PackageIndexes, packages []string) error {
	if len(packages) == 0 {
		return nil
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("creating overlay directory: %w", err)
	}
	args := []string{"pip", "install", "--python", python, "--target", targetDir}
	args = append(args, packages...)
	if indexes.PyPIIndexURL != "" {
		args = append(args, "--index-url", indexes.PyPIIndexURL)
	}
	return runCommandEnv(ctx, m.installSubprocessEnv(), m.uvPath(), args...)
}

func torchInstallIndexArgs(indexes PackageIndexes) []string {
	args := make([]string, 0, 4)
	if indexes.TorchIndexURL != "" {
		args = append(args, "--index-url", indexes.TorchIndexURL)
	} else if indexes.PyPIIndexURL != "" {
		args = append(args, "--index-url", indexes.PyPIIndexURL)
	}
	if indexes.TorchFindLinksURL != "" {
		args = append(args, "--find-links", indexes.TorchFindLinksURL)
	}
	return args
}

// installSubprocessEnv returns the environment every install subprocess runs
// with: the shared uv cache plus a temp directory under the storage root, so
// pip and uv build and unpack scratch files never spill into the system temp
// directory. TMPDIR covers Unix and TMP/TEMP Windows; all three are set so
// the same environment works on every platform.
func (m *RuntimeManager) installSubprocessEnv() []string {
	storageRoot := filepath.Dir(m.rootDir)
	cacheDir := filepath.Join(storageRoot, uvCacheDirName)
	_ = os.MkdirAll(cacheDir, 0o755)
	tmpDir := filepath.Join(storageRoot, tmpDirName)
	_ = os.MkdirAll(tmpDir, 0o755)
	return []string{
		"UV_CACHE_DIR=" + cacheDir,
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
	}
}

func runCommand(ctx context.Context, name string, args ...string) error {
	return runCommandEnv(ctx, nil, name, args...)
}

// syncBuffer serializes writes from the concurrent stdout and stderr copy
// goroutines os/exec starts when both streams are captured; a plain
// bytes.Buffer would race and could lose or corrupt captured diagnostics.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func runCommandEnv(ctx context.Context, extraEnv []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	// pip and uv echo the configured index URLs, which may carry credentials,
	// so each stream is redacted line by line before its bytes reach both the
	// terminal and the shared capture. Redaction must complete within a
	// stream: a credential-bearing URL can arrive split across writes, and
	// redacting only the combined capture would miss it once the other
	// stream's output lands between the halves. os/exec copies the two
	// streams from separate goroutines, so the shared capture must also be
	// synchronized or concurrent writes race and can corrupt diagnostics.
	output := &syncBuffer{}
	stdout := &redactingWriter{w: io.MultiWriter(os.Stdout, output)}
	stderr := &redactingWriter{w: io.MultiWriter(os.Stderr, output)}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	if err := stdout.Flush(); err != nil && runErr == nil {
		runErr = err
	}
	if err := stderr.Flush(); err != nil && runErr == nil {
		runErr = err
	}
	if runErr != nil {
		msg := cleanCommandOutput(output.String())
		if len(msg) > 4096 {
			msg = msg[len(msg)-4096:]
		}
		if msg != "" {
			return fmt.Errorf("%w: %s", runErr, msg)
		}
		return runErr
	}
	return nil
}

// cleanCommandOutput strips HTML error pages from captured command output so a
// network or mirror failure surfaces a readable message instead of a full HTML
// document. pip and uv sometimes print the body of an HTML response (a block or
// landing page from an intercepting proxy, or a misconfigured index URL) when a
// request to the package index fails; without filtering that markup becomes the
// user-facing error. The full output still reaches os.Stdout/os.Stderr (logs).
func cleanCommandOutput(raw string) string {
	raw = redactSecrets(strings.TrimSpace(raw))
	if raw == "" {
		return ""
	}
	if !containsHTMLMarker(raw) {
		return raw
	}
	var keep []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if isHTMLLine(trimmed) {
			continue
		}
		if trimmed != "" {
			keep = append(keep, trimmed)
		}
	}
	cleaned := strings.TrimSpace(strings.Join(keep, "\n"))
	if cleaned == "" {
		return "package index returned an HTML page instead of a package index; check network/proxy and CSGHUB_LITE_PYPI_INDEX_URL / CSGHUB_LITE_PACKAGE_MIRROR settings"
	}
	return cleaned
}

// containsHTMLMarker reports whether captured output embeds an HTML document
// (a DOCTYPE or <html> tag), used to decide whether to filter markup out.
func containsHTMLMarker(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html")
}

// isHTMLLine reports whether a line is HTML markup rather than pip/uv text. It
// matches opening and closing tags of the elements that make up an error/landing
// page, while leaving lines such as "<frozen importlib>" in Python tracebacks
// untouched.
func isHTMLLine(line string) bool {
	if line == "" {
		return false
	}
	lower := strings.ToLower(line)
	body := lower
	switch {
	case strings.HasPrefix(body, "</"):
		body = body[2:]
	case strings.HasPrefix(body, "<"):
		body = body[1:]
	default:
		return false
	}
	for _, tag := range []string{"!doctype", "!--", "html", "head", "body", "meta", "link", "title", "style", "script", "div", "p>", "p "} {
		if strings.HasPrefix(body, tag) {
			return true
		}
	}
	return false
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeManifest(path string, manifest RuntimeManifest) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	// 0o600: the manifest records the configured package index URLs, which
	// can embed private mirror credentials.
	return os.WriteFile(path, data, 0o600)
}
