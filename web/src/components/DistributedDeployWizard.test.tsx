// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { ClusterView } from "../api/client";
import { DistributedDeployWizard } from "./DistributedDeployWizard";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => "en", setItem: () => undefined },
  });
});

const mockPreflight = vi.fn();
const mockCreate = vi.fn();

vi.mock("../api/client", async () => {
  const actual = await vi.importActual<typeof import("../api/client")>("../api/client");
  return {
    ...actual,
    preflightDistributedDeployment: (...args: unknown[]) => mockPreflight(...args),
    createDistributedDeployment: (...args: unknown[]) => mockCreate(...args),
  };
});

async function flush() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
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

  it("disables incapable older nodes and runs live preflight before launch", async () => {
    const view: ClusterView = {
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
        { uuid: "n1", name: "gb10-1", local: true, online: true, health: "healthy", status: { distributed_deployment_capable: true, arch: "arm64" } as ClusterView["members"][0]["status"] },
        { uuid: "n2", name: "legacy-node", local: false, online: true, health: "healthy", status: { distributed_deployment_capable: false, arch: "amd64" } as ClusterView["members"][0]["status"] },
      ],
      discovered_count: 0,
      model_source_mixed: false,
    };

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

    const checkboxes = root.querySelectorAll('input[type="checkbox"]');
    expect((checkboxes[0] as HTMLInputElement).disabled).toBe(false);
    expect((checkboxes[1] as HTMLInputElement).disabled).toBe(true);

    const nameInput = root.querySelector('input[type="text"]') as HTMLInputElement;
    await act(async () => {
      nameInput.value = "my-cluster";
      nameInput.dispatchEvent(new Event("input", { bubbles: true }));
    });

    const step3Btn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("3. Preflight"));
    await act(async () => {
      step3Btn!.click();
    });
    await flush();

    const preflightBtn = Array.from(root.querySelectorAll("button")).find(b => b.textContent?.includes("Run Live Preflight"));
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
});
