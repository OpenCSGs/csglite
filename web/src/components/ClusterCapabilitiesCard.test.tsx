// @vitest-environment jsdom
// @vitest-environment-options {"url":"http://localhost"}
import { render } from "preact";
import { act } from "preact/test-utils";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ApiError, getClusterCapabilities, refreshClusterCapabilities } from "../api/client";
import type { ClusterCapabilitiesView, ClusterView } from "../api/client";
import { ClusterCapabilitiesCard } from "./ClusterCapabilitiesCard";

vi.hoisted(() => {
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: { getItem: () => "en", setItem: () => undefined },
  });
});

vi.mock("preact-iso", () => ({
  useLocation: () => ({ route: vi.fn() }),
}));

vi.mock("../api/client", async () => {
  const actual = await vi.importActual<typeof import("../api/client")>("../api/client");
  return {
    ...actual,
    getClusterCapabilities: vi.fn(),
    refreshClusterCapabilities: vi.fn(),
  };
});

const baseView = (enabled: boolean): ClusterView => ({
  node: { uuid: "n1", name: "gb10-1", version: "1.1.0", cluster_port: 11438, api_port: 11435 },
  cluster: { uuid: "c1", name: "gb10-lab", created_at: "2026-12-28T00:00:00Z" },
  node_limit: enabled ? 0 : 2,
  licensed: enabled,
  distributed_cluster_enabled: enabled,
  join_token_available: true,
  settings: { accept_work: true, prefer_local: true, routing_mode: "balanced", affinity_max_queue: 2, disk_reserve_gb: 2, weight: 100, state: "active", static_addresses: {} },
  members: [{ uuid: "n1", name: "gb10-1", local: true, health: "healthy", online: true }],
  discovered_count: 0,
  model_source_mixed: false,
  active: true,
});

const sampleCapabilities: ClusterCapabilitiesView = {
  in_cluster: true,
  summary: {
    total_nodes: 2,
    online_nodes: 2,
    probed_nodes: 1,
    docker_ready_nodes: 1,
    nvidia_runtime_ready_nodes: 1,
    rdma_ready_nodes: 1,
    recommended_interconnect: "roce",
  },
  nodes: [
    {
      uuid: "n1",
      name: "gb10-1",
      local: true,
      online: true,
      os: "linux",
      arch: "arm64",
      gpu_name: "NVIDIA GB10",
      gpu_count: 1,
      vram_total: 121 * 1024 ** 3,
      vram_free: 103 * 1024 ** 3,
      unified_memory: true,
      probed: true,
      capabilities: {
        probed_at: "2026-12-28T09:00:00Z",
        docker: { installed: true, running: true, socket_accessible: true, version: "27.5.1", nvidia_runtime: true, nvidia_cdi: false },
        network: {
          interfaces: [
            { name: "enp1s0f0np0", state: "up", mtu: 9000, speed_mbps: 200000, ipv4_addrs: ["192.168.100.11"], ipv4_cidrs: ["192.168.100.11/24"], rdma_device: "rocep1s0f0" },
            { name: "enP2p1s0f0np0", state: "up", mtu: 1500, speed_mbps: 200000, ipv4_addrs: ["192.168.101.11"], ipv4_cidrs: ["192.168.101.11/24"], rdma_device: "roceP2p1s0f0" },
          ],
          rdma_devices: [
            { name: "rocep1s0f0", port: 1, state: "ACTIVE", link_layer: "RoCEv2", rate_mbps: 200000, net_dev: "enp1s0f0np0", gid_valid: true, rocev2_ipv4_gid: true },
            { name: "rocep1s0f0", port: 2, state: "ACTIVE", link_layer: "RoCEv2", rate_mbps: 200000, net_dev: "enp1s0f0np0", gid_valid: true, link_downed: 5 },
            { name: "mlx5_down", port: 1, state: "DOWN", link_layer: "InfiniBand", rate_mbps: 400000, gid_valid: false },
          ],
          rdma_verbs_available: true,
          roce_available: true,
          infiniband_available: false,
          max_link_mbps: 200000,
        },
        os_baseline: {
          applicable: true,
          memlock_unlimited: true,
          shm_total_bytes: 64 * 1024 ** 3,
          swap_total_bytes: 16 * 1024 ** 3,
          swap_used_bytes: 2 * 1024 ** 3,
          gpu_unified_memory: true,
          nvidia_driver_version: "580.65.06",
          boot_id: "8f3c1e2a-4b5d-6e7f-8a9b-0c1d2e3f4a5b",
        },
      },
    },
    {
      uuid: "n2",
      name: "legacy-node",
      local: false,
      online: true,
      gpu_count: 0,
      vram_total: 0,
      vram_free: 0,
      probed: false,
      reason: "not_reported",
    },
  ],
};

beforeEach(() => {
  vi.clearAllMocks();
});

afterEach(() => {
  render(null, document.body);
});

it("renders the Enterprise lock card without calling the API in Community edition", async () => {
  await act(async () => {
    render(<ClusterCapabilitiesCard view={baseView(false)} />, document.body);
  });
  expect(getClusterCapabilities).not.toHaveBeenCalled();
  expect(document.querySelector("[data-cluster-capabilities-locked]")).not.toBeNull();
  expect(document.body.textContent).toContain("Enterprise");
});

it("renders GB10 Docker/RDMA/UMA capabilities and refreshes on demand in Enterprise edition", async () => {
  vi.mocked(getClusterCapabilities).mockResolvedValueOnce(sampleCapabilities);
  vi.mocked(refreshClusterCapabilities).mockResolvedValueOnce(sampleCapabilities);

  await act(async () => {
    render(<ClusterCapabilitiesCard view={baseView(true)} />, document.body);
  });
  await act(async () => {
    await Promise.resolve();
  });

  expect(getClusterCapabilities).toHaveBeenCalledTimes(1);
  expect(document.querySelector("[data-cluster-capabilities]")).not.toBeNull();
  const text = document.body.textContent || "";
  expect(text).toContain("Docker 27.5.1");
  expect(text).toContain("200GbE RoCEv2");
  expect(text).toContain("MTU 9000");
  expect(text).toContain("rocep1s0f0");
  expect(text).not.toContain("rocep1s0f0, rocep1s0f0");
  expect(text).not.toContain("mlx5_down");
  expect(text).toContain("192.168.100.11");
  expect(text).toContain("MTU 1500");
  expect(text).toContain("link flaps: 5");
  expect(text).toContain("Swap 2.0 GiB");
  const amberTexts = Array.from(document.querySelectorAll(".text-amber-700")).map(el => el.textContent);
  expect(amberTexts.some(t => t?.includes("MTU 1500"))).toBe(true);
  expect(amberTexts.some(t => t?.includes("link flaps: 5"))).toBe(true);
  expect(amberTexts.some(t => t?.includes("Swap 2.0 GiB"))).toBe(true);
  expect(text).toContain("memlock unlimited");
  expect(text).toContain("Unified Memory");
  expect(text).toContain("Driver 580.65.06");
  expect(text).toContain("boot 8f3c1e2a");
  expect(text).toContain("legacy-node");

  const refreshBtn = document.querySelector("button")!;
  await act(async () => {
    refreshBtn.click();
    await Promise.resolve();
  });
  expect(refreshClusterCapabilities).toHaveBeenCalledTimes(1);
});

it("refetches capabilities when a peer reports a new probed_at timestamp", async () => {
  vi.mocked(getClusterCapabilities).mockResolvedValue(sampleCapabilities);
  const initial = baseView(true);
  await act(async () => {
    render(<ClusterCapabilitiesCard view={initial} />, document.body);
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(getClusterCapabilities).toHaveBeenCalledTimes(1);

  const updated: ClusterView = {
    ...initial,
    members: [
      {
        ...initial.members[0],
        status: {
          uuid: "n1",
          name: "gb10-1",
          version: "1.1.0",
          protocol: 1,
          licensed: true,
          node_limit: 0,
          accept_work: true,
          state: "active",
          weight: 100,
          api_port: 11435,
          cluster_port: 11438,
          gpus: [],
          cpu: { cores: 20 },
          ram: { total: 121 * 1024 ** 3, used: 18 * 1024 ** 3, unified: true },
          disk: { path: "/", total: 100, free: 50, io_busy: false },
          net: {},
          jobs: { pulling: [], converting: [] },
          model_source: { server_url: "https://hub.opencsg.com" },
          models: [],
          inflight: 0,
          uptime_sec: 10,
          time: "2026-12-28T09:05:00Z",
          capabilities: sampleCapabilities.nodes[0].capabilities,
        },
      },
    ],
  };
  await act(async () => {
    render(<ClusterCapabilitiesCard view={updated} />, document.body);
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(getClusterCapabilities).toHaveBeenCalledTimes(2);
});

it("falls back to the Enterprise lock card when the server returns 403 feature_not_licensed", async () => {
  vi.mocked(getClusterCapabilities).mockRejectedValueOnce(
    new ApiError("Enterprise license required", 403, { code: "feature_not_licensed" }),
  );
  await act(async () => {
    render(<ClusterCapabilitiesCard view={baseView(true)} />, document.body);
  });
  await act(async () => {
    await Promise.resolve();
  });
  expect(document.querySelector("[data-cluster-capabilities-locked]")).not.toBeNull();
});
