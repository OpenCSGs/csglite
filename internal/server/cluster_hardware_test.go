package server

import "testing"

func TestParseNVIDIAGPUStatusesGB10UnifiedMemory(t *testing.T) {
	// Real GB10 nvidia-smi reports [Not Supported] for memory.used and memory.total.
	csv := []byte("0, NVIDIA GB10, [Not Supported], [Not Supported], 12, 41, 24.5, [N/A], 0x0000000000000001\n")
	gpus, ok := parseNVIDIAGPUStatuses(csv)
	if !ok || len(gpus) != 1 {
		t.Fatalf("parseNVIDIAGPUStatuses = (%+v, %v), want 1 GPU", gpus, ok)
	}
	g := gpus[0]
	if !g.Shared || g.UsageKnown || g.VRAMTotal != 0 || g.VRAMUsed != 0 {
		t.Fatalf("unexpected GB10 GPU status before RAM fill: %+v", g)
	}
	if g.Util == nil || *g.Util != 12 || g.Temperature == nil || *g.Temperature != 41 || g.Throttled {
		t.Fatalf("unexpected telemetry fields: %+v", g)
	}

	// fillSharedGPUVRAM fills unified VRAMTotal without touching discrete GPUs.
	const ram121GiB = uint64(121) << 30
	gpus = fillSharedGPUVRAM(gpus, ram121GiB)
	if gpus[0].VRAMTotal != ram121GiB {
		t.Fatalf("GB10 VRAMTotal = %d, want %d", gpus[0].VRAMTotal, ram121GiB)
	}

	// Discrete GPU keeps exact nvidia-smi VRAM numbers and Shared == false.
	discreteCSV := []byte("0, NVIDIA GeForce RTX 4090, 2048, 24576, 5, 38, 45.0, 450.0, 0x0000000000000000\n")
	dgpus, ok := parseNVIDIAGPUStatuses(discreteCSV)
	dgpus = fillSharedGPUVRAM(dgpus, ram121GiB)
	if !ok || len(dgpus) != 1 || dgpus[0].Shared || !dgpus[0].UsageKnown || dgpus[0].VRAMTotal != 24576<<20 {
		t.Fatalf("unexpected discrete GPU status: (%+v, %v)", dgpus, ok)
	}

	// Other NVIDIA UMA platforms (Jetson Orin / Thor) are recognized when VRAM is unsupported,
	// whereas a discrete GPU returning [N/A] is NOT misclassified as Shared.
	orinCSV := []byte("0, Orin (nvgpu), [N/A], [N/A], 0, 35, [N/A], [N/A], 0x0\n1, NVIDIA H100, [N/A], [N/A], 0, 35, [N/A], [N/A], 0x0\n")
	mixed, ok := parseNVIDIAGPUStatuses(orinCSV)
	mixed = fillSharedGPUVRAM(mixed, uint64(64)<<30)
	if !ok || len(mixed) != 2 {
		t.Fatalf("unexpected mixed parse: (%+v, %v)", mixed, ok)
	}
	if !mixed[0].Shared || mixed[0].VRAMTotal != uint64(64)<<30 {
		t.Fatalf("expected Orin UMA Shared=true with RAM fallback, got %+v", mixed[0])
	}
	if mixed[1].Shared || mixed[1].VRAMTotal != 0 {
		t.Fatalf("discrete H100 with [N/A] must not be misclassified as Shared: %+v", mixed[1])
	}
}
