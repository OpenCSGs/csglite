// Package mayaruntime installs and inspects the versioned Linux CUDA runtime.
package mayaruntime

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/opencsgs/csglite/internal/hardware"
	"golang.org/x/sys/cpu"
)

var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

type Shard struct {
	Name    string   `json:"name"`
	Size    int64    `json:"size"`
	Digests []string `json:"digests"`
}

type Manifest struct {
	SchemaVersion int `json:"schema_version"`
	Tag           string
	File          string
	Size          int64
	SHA256        string
	OS            string
	Arch          string
	SM            []string
	MinDriver     int `json:"min_driver_major"`
	Shards        []Shard
}

func (m Manifest) valid() bool {
	if m.SchemaVersion != 1 || !releaseTag.MatchString(m.Tag) || m.OS != "linux" || m.Arch != "amd64" || len(m.SM) == 0 || m.MinDriver <= 0 || len(m.Shards) != 3 {
		return false
	}
	seen := make(map[string]bool)
	for _, shard := range m.Shards {
		if filepath.Base(shard.Name) != shard.Name || !strings.HasSuffix(shard.Name, ".gguf") || seen[shard.Name] || shard.Size <= 0 || len(shard.Digests) == 0 {
			return false
		}
		seen[shard.Name] = true
		for _, hash := range shard.Digests {
			digest, err := hex.DecodeString(hash)
			if err != nil || len(digest) != 32 {
				return false
			}
		}
	}
	return true
}

func Directory(storage string) string { return filepath.Join(storage, "runtimes", "maya") }

func Installed(storage string) (Manifest, string, error) {
	var m Manifest
	dir, err := filepath.EvalSymlinks(filepath.Join(Directory(storage), "current"))
	if err != nil {
		return m, "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "runtime.json"))
	if err != nil {
		return m, "", err
	}
	if err = json.Unmarshal(data, &m); err != nil {
		return m, "", err
	}
	if !m.valid() {
		return m, "", fmt.Errorf("invalid installed Maya manifest")
	}
	return m, dir, nil
}

// Devices returns UUIDs so CUDA's device enumeration cannot change the placement.
func Devices(ctx context.Context, m Manifest) ([]string, error) {
	if runtime.GOOS != m.OS || runtime.GOARCH != m.Arch {
		return nil, fmt.Errorf("Maya %s targets %s/%s", m.Tag, m.OS, m.Arch)
	}
	flags, err := os.ReadFile("/proc/cpuinfo")
	if err != nil || !cpu.X86.HasAVX2 || !cpu.X86.HasFMA || !cpu.X86.HasBMI2 || !slices.Contains(strings.Fields(string(flags)), "f16c") {
		return nil, errors.New("Maya requires AVX2, FMA, BMI2 and F16C CPU instructions")
	}
	smi, err := hardware.ResolveNVIDIASMI()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, smi, "--query-gpu=index,uuid,compute_cap,driver_version", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return nil, fmt.Errorf("query NVIDIA devices: %w", err)
	}
	visible, restricted := os.LookupEnv("CUDA_VISIBLE_DEVICES")
	return selectDevices(string(out), visible, restricted, m)
}

func selectDevices(output, visible string, restricted bool, m Manifest) ([]string, error) {
	type device struct {
		index, uuid string
		supported   bool
	}
	var physical []device
	var devices []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 4 {
			continue
		}
		for i := range fields {
			fields[i] = strings.TrimSpace(fields[i])
		}
		driver, _ := strconv.Atoi(strings.Split(fields[3], ".")[0])
		item := device{index: fields[0], uuid: fields[1], supported: driver >= m.MinDriver && slices.Contains(m.SM, fields[2])}
		physical = append(physical, item)
		if !restricted && item.supported {
			devices = append(devices, item.uuid)
		}
	}
	if restricted {
		// CUDA renumbers visible devices in mask order. An invalid ordinal
		// terminates the mask. Keep eligible workers in the caller's order.
		for _, entry := range strings.Split(visible, ",") {
			entry = strings.TrimSpace(entry)
			i := slices.IndexFunc(physical, func(d device) bool {
				return d.index == entry || (strings.HasPrefix(entry, "GPU-") && strings.HasPrefix(d.uuid, entry))
			})
			if i < 0 {
				break
			}
			if d := physical[i]; d.supported && !slices.Contains(devices, d.uuid) {
				devices = append(devices, d.uuid)
			}
		}
	}
	if len(devices) == 0 {
		return nil, fmt.Errorf("no visible NVIDIA GPU with compute capability %v and driver >= %d", m.SM, m.MinDriver)
	}
	return devices, nil
}
