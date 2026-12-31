// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ClusterView, DistributedDeployment } from "../api/client";
import { DistributedDeployWizard } from "./DistributedDeployWizard";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => "en", setItem: () => undefined },
  });
});

const mockPreflight = vi.fn();
const mockCreate = vi.fn();
const mockUpdate = vi.fn();
const mockStart = vi.fn();

vi.mock("../api/client", async () => {
  const actual = await vi.importActual<typeof import("../api/client")>("../api/client");
  return {
    ...actual,
    preflightDistributedDeployment: (...args: unknown[]) => mockPreflight(...args),
    createDistributedDeployment: (...args: unknown[]) => mockCreate(...args),
    updateDistributedDeployment: (...args: unknown[]) => mockUpdate(...args),
    startDistributedDeployment: (...args: unknown[]) => mockStart(...args),
  };
});

async function flush() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
}

function makeBaseView(overrides?: Partial<ClusterView>): ClusterView {
  return {
    node: { uuid: "n1", name: "gb10-1", version: "1.1.0", cluster_port: 11438, api_port: 11435 },
    cluster: { uuid: "c1", name: "lab", created_at: "2026-01-01T00:00:00Z" },
    node_limit: 0,
    licensed: true,
    distributed_cluster_enabled: true,
    join_token_available: true,
    settings: {
      accept_work: true,
      prefer_local: true,
      routing_mode: "local_first",
      affinity_max_queue: 2,
      disk_reserve_gb: 10,
      weight: 100,
      state: "active",
      static_addresses: {},
    },
    members: [
      {
        uuid: "n1",
        name: "gb10-1",
        local: true,
        online: true,
        health: "healthy",
        status: {
          distributed_deployment_capable: true,
          arch: "arm64",
          model_source: { server_url: "https://hub.opencsg.com", modelscope_endpoint: "https://modelscope.cn" },
          models: [],
          gpus: [],
          ram: { total: 0, used: 0, unified: false },
        } as unknown as ClusterView["members"][0]["status"],
      },
      {
        uuid: "n2",
        name: "legacy-node",
        local: false,
        online: true,
        health: "healthy",
        status: { distributed_deployment_capable: false, arch: "amd64" } as ClusterView["members"][0]["status"],
      },
    ],
    discovered_count: 0,
    model_source_mixed: false,
    ...overrides,
  };
}

describe("DistributedDeployWizard", () => {
  let root: HTMLDivElement;

  beforeEach(() => {
    vi.clearAllMocks();
    root = document.createElement("div");
    document.body.appendChild(root);
  });

  afterEach(() => {
    render(null, root);
    root.remove();
  });

  it("blocks advancing with empty name, uses smart defaults, and runs preflight before launch", async () => {
    const view = makeBaseView();

    mockPreflight.mockResolvedValue({
      ok: true,
      interconnect_kind: "roce",
      head_interconnect_ip: "192.168.100.11",
      checks: [{ name: "arch_parity", status: "pass", message: "all match arm64" }],
      nodes: [{ node_uuid: "n1", node_name: "gb10-1", rank: 0, role: "head", ok: true, checks: [] }],
    });
    mockCreate.mockResolvedValue({ id: "dep-new", name: "my-cluster" });

    const onCreated = vi.fn();
    render(<DistributedDeployWizard view={view} onClose={vi.fn()} onCreated={onCreated} />, root);
    await flush();

    // Updated wizard title (no "One-Click Distributed").
    expect(root.textContent).toContain("Container Deployment Wizard");
    expect(root.textContent).toContain("2. Engine Image & Model");
    expect(root.textContent).toContain("3. Preflight & Launch");

    const checkboxes = root.querySelectorAll('input[type="checkbox"]');
    expect((checkboxes[0] as HTMLInputElement).disabled).toBe(false);
    expect((checkboxes[1] as HTMLInputElement).disabled).toBe(true);

    // Name input shows red border when empty and blocks advancing to Step 2.
    const nameInput = root.querySelector('input[type="text"]') as HTMLInputElement;
    expect(nameInput.className).toContain("border-red-400");

    const nextBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn!.click();
    });
    await flush();
    expect(root.textContent).toContain("Please enter a deployment name before continuing.");
    // Still on Step 1.
    expect(root.textContent).not.toContain("Inference Engine Image (Docker)");

    // Fill name and advance to Step 2.
    await act(async () => {
      nameInput.value = "my-cluster";
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => {
      nextBtn!.click();
    });
    await flush();

    // Step 2 clearly separates Engine Image & Model sections and pre-fills defaults.
    expect(root.textContent).toContain("Inference Engine Image (Docker)");
    expect(root.textContent).toContain("Model Source & Repository");
    expect(root.textContent).toContain("Engine Docker Image");
    expect(root.textContent).toContain("https://hub.opencsg.com");

    const textInputs = Array.from(root.querySelectorAll('input[type="text"]')) as HTMLInputElement[];
    expect(textInputs[0].value).toBe("nvcr.io/nvidia/vllm:26.12-py3");
    const repoInput = textInputs.find(el => el.getAttribute("list") === "csglite-cluster-existing-models")!;
    expect(repoInput.value).toBe("Qwen/Qwen3-0.6B");

    // Advance to Step 3, run preflight, and launch.
    const nextBtn2 = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn2!.click();
    });
    await flush();

    const preflightBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("Run Preflight"));
    await act(async () => {
      preflightBtn!.click();
    });
    await flush();
    expect(mockPreflight).toHaveBeenCalledTimes(1);

    const launchBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("Launch Deployment"));
    await act(async () => {
      launchBtn!.click();
    });
    await flush();
    expect(mockCreate).toHaveBeenCalledTimes(1);
    expect(onCreated).toHaveBeenCalledTimes(1);
  });

  it("prefers matching-engine historical image, aligns local model source, and warns on GB10 UMA VRAM shortfall", async () => {
    const view = makeBaseView({
      members: [
        {
          uuid: "n1",
          name: "GB10T02-N03",
          local: true,
          online: true,
          health: "healthy",
          status: {
            distributed_deployment_capable: true,
            arch: "arm64",
            model_source: { server_url: "https://hub.opencsg.com" },
            models: [{ id: "modelscope/Qwen/Qwen2.5-0.5B-Instruct", repo: "Qwen/Qwen2.5-0.5B-Instruct" }],
            gpus: [{ index: 0, name: "NVIDIA GB10", vram_total: 121.63 * 1024 ** 3, vram_used: 0, shared_memory: true, usage_known: false, throttled: false }],
            ram: { total: 121.63 * 1024 ** 3, used: 91.55 * 1024 ** 3, unified: true },
          } as unknown as ClusterView["members"][0]["status"],
        },
      ],
    });

    render(
      <DistributedDeployWizard
        view={view}
        historicalImages={[
          { engine: "sglang", ref: "lmsysorg/sglang:spark" },
          { engine: "vllm", ref: "nvcr.io/nvidia/vllm:26.01-py3" },
        ]}
        onClose={vi.fn()}
        onCreated={vi.fn()}
      />,
      root,
    );
    await flush();

    const nameInput = root.querySelector('input[type="text"]') as HTMLInputElement;
    await act(async () => {
      nameInput.value = "gb10-check";
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const nextBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn!.click();
    });
    await flush();

    // Must pick latest vLLM image (not SGLang image!) and align local model + modelscope source.
    const imageInput = root.querySelector('input[list="csglite-dist-engine-images"]') as HTMLInputElement;
    expect(imageInput.value).toBe("nvcr.io/nvidia/vllm:26.01-py3");
    const repoInput = root.querySelector('input[list="csglite-cluster-existing-models"]') as HTMLInputElement;
    expect(repoInput.value).toBe("Qwen/Qwen2.5-0.5B-Instruct");

    // Advanced options auto-open with engine-default VRAM warning because 24.7% free < default 0.90.
    const detailsEl = root.querySelector("details") as HTMLDetailsElement;
    expect(detailsEl.open).toBe(true);
    expect(root.textContent).toContain("VRAM Warning");
    expect(root.textContent).toContain("GB10T02-N03");
    expect(root.textContent).toContain("Leaving this empty uses the engine default (0.90)");
    expect(root.textContent).toContain("0.15");

    // Placeholder matches 2-decimal ceiling and typing an explicit value within free VRAM (0.15) clears warning.
    const gpuInput = Array.from(root.querySelectorAll("details input[type='text']"))[0] as HTMLInputElement;
    expect(gpuInput.placeholder).toBe("0.15");
    await act(async () => {
      gpuInput.value = "0.15";
      gpuInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await flush();
    expect(root.textContent).not.toContain("VRAM Warning");
    expect(root.textContent).not.toContain("Leaving this empty uses the engine default");

    // Typing an explicit 3-decimal value above 24.7% free (0.248) preserves precision in warning text.
    await act(async () => {
      gpuInput.value = "0.248";
      gpuInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await flush();
    expect(root.textContent).toContain("VRAM Warning");
    expect(root.textContent).toContain("Entered 0.248 exceeds GB10T02-N03 free VRAM");
  });

  it("updates empty-field engine default hint and placeholder when switching between vLLM and SGLang", async () => {
    // 88% free VRAM: exceeds vLLM default (0.90) -> warns, fits SGLang default (0.85) -> neutral hint.
    const view = makeBaseView({
      members: [
        {
          uuid: "n1",
          name: "gpu-88",
          local: true,
          online: true,
          health: "healthy",
          status: {
            distributed_deployment_capable: true,
            arch: "amd64",
            model_source: { server_url: "https://hub.opencsg.com" },
            gpus: [{ index: 0, name: "A100", vram_total: 100 * 1024 ** 3, vram_used: 12 * 1024 ** 3, shared_memory: false, usage_known: true, throttled: false }],
          } as unknown as ClusterView["members"][0]["status"],
        },
      ],
    });

    render(<DistributedDeployWizard view={view} onClose={vi.fn()} onCreated={vi.fn()} />, root);
    await flush();

    const nameInput = root.querySelector('input[type="text"]') as HTMLInputElement;
    await act(async () => {
      nameInput.value = "engine-switch";
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const nextBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn!.click();
    });
    await flush();

    // vLLM default 0.90 > 88% free -> default-exceeded warning.
    expect(root.textContent).toContain("Leaving this empty uses the engine default (0.90)");
    expect(root.textContent).toContain("VRAM Warning");
    const gpuInput = Array.from(root.querySelectorAll("details input[type='text']"))[0] as HTMLInputElement;
    expect(gpuInput.placeholder).toBe("0.80");

    // Go back to Step 1, switch engine to SGLang (default 0.85 <= 88% free), return to Step 2.
    const backBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Back");
    await act(async () => {
      backBtn!.click();
    });
    await flush();

    const engineSelect = root.querySelector("select") as HTMLSelectElement;
    await act(async () => {
      engineSelect.value = "sglang";
      engineSelect.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await flush();

    const nextBtnAgain = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtnAgain!.click();
    });
    await flush();

    expect(root.textContent).not.toContain("VRAM Warning");
    expect(root.textContent).toContain("Leaving this empty uses the engine default (0.85).");
  });

  it("supports editing a stopped deployment, preserving non-UI fields, and saving & restarting", async () => {
    const view = makeBaseView();
    const existing: DistributedDeployment = {
      id: "dep-edit-1",
      name: "qwen-2node",
      controller_uuid: "n1",
      generation: 2,
      desired: "stopped",
      created_at: "2026-12-30T00:00:00Z",
      updated_at: "2026-12-30T01:00:00Z",
      spec: {
        name: "qwen-2node",
        engine: "vllm",
        vllm_mode: "ray",
        kind: "chat",
        nodes: [{ node_uuid: "n1", rank: 0 }],
        tensor_parallel_size: 1,
        pipeline_parallel_size: 1,
        gpu_memory_utilization: 0.15,
        serve_port: 18050,
        served_model_name: "custom-alias",
        ready_timeout_seconds: 1200,
        extra_args: ["--max-model-len", "2048", "--override-generation-config", '{"temperature": 0.6}'],
        image: { ref: "nvcr.io/nvidia/vllm:26.01-py3", source_type: "local", pull_policy: "never" },
        model: { source_type: "registry", repository: "Qwen/Qwen3-0.6B", artifact_source: "opencsg", revision: "main" },
      },
      status: { phase: "stopped", updated_at: "2026-12-30T01:00:00Z" },
    };

    mockUpdate.mockResolvedValue({ ...existing, spec: { ...existing.spec, gpu_memory_utilization: 0.2 } });
    mockStart.mockResolvedValue({ ...existing, desired: "running", status: { phase: "starting", updated_at: "2026-12-30T01:05:00Z" } });

    const onSaved = vi.fn();
    render(
      <DistributedDeployWizard
        view={view}
        initialDeployment={existing}
        onClose={vi.fn()}
        onCreated={vi.fn()}
        onSaved={onSaved}
      />,
      root,
    );
    await flush();

    expect(root.textContent).toContain("Edit Container Deployment");

    const step3Btn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("3. Preflight"));
    await act(async () => {
      step3Btn!.click();
    });
    await flush();

    const saveStartBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("Save & Start"));
    expect(saveStartBtn).toBeTruthy();
    await act(async () => {
      saveStartBtn!.click();
    });
    await flush();

    expect(mockUpdate).toHaveBeenCalledTimes(1);
    const [updatedID, updatedSpec] = mockUpdate.mock.calls[0];
    expect(updatedID).toBe("dep-edit-1");
    expect(updatedSpec.serve_port).toBe(18050);
    expect(updatedSpec.served_model_name).toBe("custom-alias");
    expect(updatedSpec.model.revision).toBe("main");
    expect(updatedSpec.extra_args).toEqual(["--max-model-len", "2048", "--override-generation-config", '{"temperature": 0.6}']);
    expect(mockStart).toHaveBeenCalledTimes(1);
    expect(onSaved).toHaveBeenCalledTimes(1);
  });

  it("blocks Step 2 -> Step 3 when engine image is cleared or GPU memory is out of range", async () => {
    const view = makeBaseView();
    render(<DistributedDeployWizard view={view} onClose={vi.fn()} onCreated={vi.fn()} />, root);
    await flush();

    const nameInput = root.querySelector('input[type="text"]') as HTMLInputElement;
    await act(async () => {
      nameInput.value = "val-test";
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const nextBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn!.click();
    });
    await flush();

    // Clearing engine image shows red border and blocks advancing to Step 3.
    const imageInput = root.querySelector('input[list="csglite-dist-engine-images"]') as HTMLInputElement;
    await act(async () => {
      imageInput.value = "";
      imageInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    expect(imageInput.className).toContain("border-red-400");

    const nextBtn2 = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Next");
    await act(async () => {
      nextBtn2!.click();
    });
    await flush();
    expect(root.textContent).toContain("Please enter an engine Docker image reference.");

    // Restore via quick-fill chip.
    const chip = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "nvcr.io/nvidia/vllm:26.12-py3");
    await act(async () => {
      chip!.click();
    });
    await flush();
    expect(imageInput.value).toBe("nvcr.io/nvidia/vllm:26.12-py3");

    // Enter out-of-range GPU memory utilization (0.99) -> blocks advancing.
    const gpuInput = Array.from(root.querySelectorAll("details input[type='text']"))[0] as HTMLInputElement;
    await act(async () => {
      gpuInput.value = "0.99";
      gpuInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => {
      nextBtn2!.click();
    });
    await flush();
    expect(root.textContent).toContain("GPU memory utilization must be a number between 0.05 and 0.98.");

    // Clear GPU mem, switch modelSource to custom_url, verify default https://hub.opencsg.com and invalid URL blocking.
    await act(async () => {
      gpuInput.value = "";
      gpuInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    const selects = Array.from(root.querySelectorAll("select")) as HTMLSelectElement[];
    const modelSrcSelect = selects.find(s => Array.from(s.options).some(o => o.value === "custom_url"))!;
    await act(async () => {
      modelSrcSelect.value = "custom_url";
      modelSrcSelect.dispatchEvent(new Event("change", { bubbles: true }));
    });
    await flush();
    const baseURLInput = Array.from(root.querySelectorAll('input[type="text"]')).find(
      el => (el as HTMLInputElement).placeholder === "https://hub.opencsg.com",
    ) as HTMLInputElement;
    expect(baseURLInput.value).toBe("https://hub.opencsg.com");

    await act(async () => {
      baseURLInput.value = "not-a-url";
      baseURLInput.dispatchEvent(new Event("input", { bubbles: true }));
    });
    await act(async () => {
      nextBtn2!.click();
    });
    await flush();
    expect(root.textContent).toContain("URL must start with http:// or https://.");
  });
});
