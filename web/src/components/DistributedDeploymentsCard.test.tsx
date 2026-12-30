// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../api/client";
import type { ClusterView } from "../api/client";
import { DistributedDeploymentsCard } from "./DistributedDeploymentsCard";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => "en", setItem: () => undefined },
  });
});

vi.mock("preact-iso", () => ({
  useLocation: () => ({ route: vi.fn() }),
}));

const mockList = vi.fn();
const mockCaps = vi.fn();
const mockStop = vi.fn();
const mockDelete = vi.fn();
const mockPublish = vi.fn();

vi.mock("../api/client", async () => {
  const actual = await vi.importActual<typeof import("../api/client")>("../api/client");
  return {
    ...actual,
    listDistributedDeployments: (...args: unknown[]) => mockList(...args),
    getClusterCapabilities: (...args: unknown[]) => mockCaps(...args),
    stopDistributedDeployment: (...args: unknown[]) => mockStop(...args),
    deleteDistributedDeployment: (...args: unknown[]) => mockDelete(...args),
    publishDistributedDeployment: (...args: unknown[]) => mockPublish(...args),
  };
});

function baseView(licensed: boolean): ClusterView {
  return {
    node: { uuid: "n1", name: "node-1", version: "1.1.0", cluster_port: 11438, api_port: 11435 },
    cluster: { uuid: "c1", name: "lab", created_at: "2026-01-01T00:00:00Z" },
    node_limit: licensed ? 0 : 2,
    licensed,
    distributed_cluster_enabled: licensed,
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
        name: "node-1",
        local: true,
        online: true,
        health: "healthy",
        status: {
          distributed_deployment_capable: licensed,
          arch: "arm64",
        } as ClusterView["members"][0]["status"],
      },
    ],
    discovered_count: 0,
    model_source_mixed: false,
  };
}

async function flush() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
}

describe("DistributedDeploymentsCard", () => {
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

  it("shows EE lock card when unlicensed while keeping stop/delete usable for existing deployments", async () => {
    mockList.mockResolvedValue({
      deployments: [
        {
          id: "dep-1",
          name: "existing-vllm",
          controller_uuid: "n1",
          generation: 1,
          desired: "running",
          created_at: "2026-12-29T00:00:00Z",
          updated_at: "2026-12-29T00:00:00Z",
          spec: {
            name: "existing-vllm",
            engine: "vllm",
            nodes: [{ node_uuid: "n1", rank: 0 }],
            tensor_parallel_size: 1,
            image: { ref: "vllm/vllm-openai:latest" },
            model: { source_type: "local_path", local_path: "/models/qwen" },
          },
          status: {
            phase: "ready",
            interconnect_kind: "roce",
            nodes: { n1: { node_uuid: "n1", node_name: "node-1", role: "head", rank: 0, phase: "ready" } },
          },
        },
      ],
    });
    mockCaps.mockRejectedValue(new ApiError("enterprise required", 403, { code: "feature_not_licensed" }));
    mockStop.mockResolvedValue({});

    await act(async () => {
      render(<DistributedDeploymentsCard view={baseView(false)} />, root);
    });
    await flush();

    expect(root.textContent).toContain("existing-vllm");
    expect(root.textContent).toContain("Enterprise Feature");

    const stopBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.trim() === "Stop");
    expect(stopBtn).toBeTruthy();
    await act(async () => {
      stopBtn!.click();
    });
    await flush();
    expect(mockStop).toHaveBeenCalledWith("dep-1");
  });

  it("enables deployment creation when licensed", async () => {
    mockList.mockResolvedValue({
      deployments: [
        {
          id: "dep-2",
          name: "ds4-cluster",
          controller_uuid: "n1",
          generation: 1,
          desired: "running",
          created_at: "2026-12-29T00:00:00Z",
          updated_at: "2026-12-29T00:00:00Z",
          spec: {
            name: "ds4-cluster",
            engine: "sglang",
            nodes: [{ node_uuid: "n1", rank: 0 }],
            tensor_parallel_size: 1,
            image: { ref: "lmsysorg/sglang:latest" },
            model: { source_type: "registry", repository: "Qwen/Qwen3-8B" },
          },
          status: {
            phase: "ready",
            nodes: { n1: { node_uuid: "n1", node_name: "node-1", role: "head", rank: 0, phase: "ready" } },
          },
        },
      ],
    });
    mockCaps.mockResolvedValue({ summary: {}, nodes: [] });

    await act(async () => {
      render(<DistributedDeploymentsCard view={baseView(true)} />, root);
    });
    await flush();

    expect(root.textContent).toContain("ds4-cluster");
    const newBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("New Container Deployment"));
    expect(newBtn).toBeTruthy();
    expect(newBtn!.disabled).toBe(false);
    // Ready deployment must not show Edit button.
    const editBtns = Array.from(root.querySelectorAll("button")).filter(b => b.textContent?.trim() === "Edit");
    expect(editBtns.length).toBe(0);
  });

  it("shows Edit button on stopped and failed deployments and opens wizard in edit mode", async () => {
    mockList.mockResolvedValue({
      deployments: [
        {
          id: "dep-stopped",
          name: "stopped-one",
          controller_uuid: "n1",
          generation: 1,
          desired: "stopped",
          created_at: "2026-12-30T00:00:00Z",
          updated_at: "2026-12-30T01:00:00Z",
          spec: {
            name: "stopped-one",
            engine: "vllm",
            nodes: [{ node_uuid: "n1", rank: 0 }],
            tensor_parallel_size: 1,
            image: { ref: "nvcr.io/nvidia/vllm:26.01-py3" },
            model: { source_type: "registry", repository: "Qwen/Qwen3-0.6B" },
          },
          status: { phase: "stopped", updated_at: "2026-12-30T01:00:00Z" },
        },
        {
          id: "dep-failed",
          name: "failed-one",
          controller_uuid: "n1",
          generation: 1,
          desired: "running",
          created_at: "2026-12-30T00:00:00Z",
          updated_at: "2026-12-30T02:00:00Z",
          spec: {
            name: "failed-one",
            engine: "vllm",
            nodes: [{ node_uuid: "n1", rank: 0 }],
            tensor_parallel_size: 1,
            image: { ref: "nvcr.io/nvidia/vllm:26.01-py3" },
            model: { source_type: "registry", repository: "Qwen/Qwen3-0.6B" },
          },
          status: { phase: "failed", error: "vram low", updated_at: "2026-12-30T02:00:00Z" },
        },
      ],
    });
    mockCaps.mockResolvedValue({ summary: {}, nodes: [] });

    await act(async () => {
      render(<DistributedDeploymentsCard view={baseView(true)} />, root);
    });
    await flush();

    const editBtns = Array.from(root.querySelectorAll("button")).filter(b => b.textContent?.trim() === "Edit");
    expect(editBtns.length).toBe(2);

    await act(async () => {
      editBtns[0].click();
    });
    await flush();
    expect(root.textContent).toContain("Edit Container Deployment");
  });
});
