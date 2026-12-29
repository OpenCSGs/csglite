import { useEffect, useState } from "preact/hooks";
import { useLocation } from "preact-iso";
import { getClusterCapabilities, isFeatureNotLicensedError, refreshClusterCapabilities } from "../api/client";
import type { ClusterCapabilitiesView, ClusterNodeCapabilitiesView, ClusterView } from "../api/client";
import { t } from "../i18n";

function formatGiB(bytes: number): string {
  return (bytes / 1024 ** 3).toFixed(1);
}

function formatInterconnectLabel(value?: string): string {
  switch (value) {
    case "infiniband":
      return "InfiniBand";
    case "roce":
      return "RoCEv2";
    case "ethernet":
      return "Ethernet";
    default:
      return "—";
  }
}

function renderDockerBadge(node: ClusterNodeCapabilitiesView) {
  const d = node.capabilities?.docker;
  if (!d) return <span class="text-xs text-gray-400">—</span>;
  if (!d.installed) {
    return <span class="inline-flex items-center rounded-md bg-gray-100 px-2 py-0.5 text-xs font-medium text-gray-600">{t("cluster.capDockerNotInstalled")}</span>;
  }
  if (!d.running || !d.socket_accessible) {
    return (
      <div class="flex flex-col gap-0.5">
        <span class="inline-flex w-fit items-center rounded-md bg-amber-50 px-2 py-0.5 text-xs font-medium text-amber-700">{t("cluster.capDockerUnavailable")}</span>
        {d.error && <span class="text-[11px] text-gray-400">{d.error}</span>}
      </div>
    );
  }
  const nvidiaReady = d.nvidia_runtime || d.nvidia_cdi || d.nvidia_toolkit;
  return (
    <div class="flex flex-wrap items-center gap-1.5">
      <span class="inline-flex items-center rounded-md bg-emerald-50 px-2 py-0.5 text-xs font-medium text-emerald-700">
        Docker {d.version || "ready"}
      </span>
      {nvidiaReady ? (
        <span class="inline-flex items-center rounded-md bg-indigo-50 px-2 py-0.5 text-xs font-medium text-indigo-700">
          {d.nvidia_runtime || d.nvidia_toolkit ? t("cluster.capDockerNvidiaReady") : t("cluster.capDockerCDIReady")}
        </span>
      ) : d.rocm_available ? (
        <span class="inline-flex items-center rounded-md bg-indigo-50 px-2 py-0.5 text-xs font-medium text-indigo-700">
          {t("cluster.capDockerROCmReady")}
        </span>
      ) : (
        <span class="inline-flex items-center rounded-md bg-amber-50 px-2 py-0.5 text-xs font-medium text-amber-700">
          {t("cluster.capDockerNoNvidia")}
        </span>
      )}
    </div>
  );
}

function renderInterconnect(node: ClusterNodeCapabilitiesView) {
  const net = node.capabilities?.network;
  if (!net) return <span class="text-xs text-gray-400">—</span>;
  const rdmaReady = net.rdma_verbs_available && (net.roce_available || net.infiniband_available);
  const upIfaces = (net.interfaces ?? []).filter(i => i.state?.toLowerCase() === "up");
  const topIface = upIfaces[0] ?? net.interfaces?.[0];
  const activeRDMA = (net.rdma_devices ?? []).filter(dev => dev.state?.toUpperCase() === "ACTIVE" && dev.gid_valid !== false);
  const rdmaNames = [...new Set(activeRDMA.map(dev => dev.name).filter(Boolean))];
  const totalLinkDowned = activeRDMA.reduce((acc, dev) => acc + (dev.link_downed ?? 0), 0);
  const speedText = net.max_link_mbps && net.max_link_mbps >= 1000 ? `${Math.round(net.max_link_mbps / 1000)}GbE` : "";
  const highlightedIfaces = upIfaces
    .filter(i => i.rdma_device || (i.speed_mbps ?? 0) >= 10000 || (i.ipv4_addrs?.length ?? 0) > 0)
    .slice(0, 2);

  return (
    <div class="flex flex-col gap-1">
      <div class="flex flex-wrap items-center gap-1.5">
        {rdmaReady ? (
          <span class="inline-flex items-center rounded-md bg-emerald-50 px-2 py-0.5 text-xs font-medium text-emerald-700">
            {[speedText, net.infiniband_available ? "InfiniBand" : "RoCEv2"].filter(Boolean).join(" ")}
          </span>
        ) : speedText ? (
          <span class="inline-flex items-center rounded-md bg-gray-100 px-2 py-0.5 text-xs font-medium text-gray-700">
            {speedText}
          </span>
        ) : (
          <span class="text-xs text-gray-500">{topIface ? topIface.name : "—"}</span>
        )}
        {topIface?.mtu && topIface.mtu > 1500 && (
          <span class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-[11px] text-gray-600">MTU {topIface.mtu}</span>
        )}
        {totalLinkDowned > 0 && (
          <span class="rounded bg-amber-50 px-1.5 py-0.5 font-mono text-[11px] font-medium text-amber-700">
            {t("cluster.capLinkDowned", totalLinkDowned)}
          </span>
        )}
      </div>
      {rdmaNames.length > 0 && (
        <span class="font-mono text-[11px] text-gray-400">{rdmaNames.join(", ")}</span>
      )}
      {highlightedIfaces.length > 0 && (
        <div class="flex flex-col gap-0.5 font-mono text-[11px] text-gray-500">
          {highlightedIfaces.map(iface => {
            const lowRdmaMtu = Boolean(iface.rdma_device && iface.link_layer !== "infiniband" && iface.mtu && iface.mtu < 4096);
            const prefix = [iface.name, iface.ipv4_addrs?.[0]].filter(Boolean).join(" · ");
            return (
              <span key={iface.name}>
                {prefix}
                {iface.mtu ? (
                  <>
                    {prefix ? " · " : ""}
                    <span class={lowRdmaMtu ? "font-medium text-amber-700" : ""}>MTU {iface.mtu}</span>
                  </>
                ) : null}
              </span>
            );
          })}
        </div>
      )}
    </div>
  );
}

function renderOSBaseline(node: ClusterNodeCapabilitiesView) {
  const base = node.capabilities?.os_baseline;
  if (!base) return <span class="text-xs text-gray-400">—</span>;
  if (!base.applicable) {
    return (
      <div class="flex flex-wrap items-center gap-1.5">
        <span class="text-xs text-gray-400">{t("cluster.capBaselineNA")}</span>
        {node.unified_memory && (
          <span class="rounded bg-indigo-50 px-1.5 py-0.5 text-[11px] font-medium text-indigo-700">{t("cluster.capBaselineUMA")}</span>
        )}
      </div>
    );
  }
  return (
    <div class="flex flex-wrap items-center gap-1.5 text-[11px]">
      {base.memlock_unlimited ? (
        <span class="rounded bg-emerald-50 px-1.5 py-0.5 font-medium text-emerald-700">{t("cluster.capBaselineMemlockUnlimited")}</span>
      ) : base.memlock_limit_bytes ? (
        <span class="rounded bg-amber-50 px-1.5 py-0.5 font-medium text-amber-700">
          {t("cluster.capBaselineMemlockLimited", Math.round(base.memlock_limit_bytes / (1024 * 1024)))}
        </span>
      ) : null}
      {base.shm_total_bytes ? (
        <span class="rounded bg-gray-100 px-1.5 py-0.5 text-gray-600">{t("cluster.capBaselineShm", formatGiB(base.shm_total_bytes))}</span>
      ) : null}
      {(base.swap_used_bytes ?? 0) >= 1024 ** 3 && (
        <span class="rounded bg-amber-50 px-1.5 py-0.5 font-medium text-amber-700">
          {t("cluster.capBaselineSwapUsed", formatGiB(base.swap_used_bytes!))}
        </span>
      )}
      {(base.gpu_unified_memory || node.unified_memory) && (
        <span class="rounded bg-indigo-50 px-1.5 py-0.5 font-medium text-indigo-700">{t("cluster.capBaselineUMA")}</span>
      )}
      {base.nvidia_driver_version && (
        <span class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-gray-600">{t("cluster.capBaselineDriver", base.nvidia_driver_version)}</span>
      )}
      {base.boot_id && (
        <span title={base.boot_id} class="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-gray-500">
          {t("cluster.capBaselineBoot", base.boot_id.slice(0, 8))}
        </span>
      )}
    </div>
  );
}

function reasonText(reason?: string): string {
  switch (reason) {
    case "connectivity_only":
      return t("cluster.capReasonConnectivityOnly");
    case "offline":
      return t("cluster.capReasonOffline");
    default:
      return t("cluster.capReasonNotReported");
  }
}

export function ClusterCapabilitiesCard({ view }: { view: ClusterView }) {
  const { route } = useLocation();
  const [data, setData] = useState<ClusterCapabilitiesView | null>(null);
  const [loading, setLoading] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [locked, setLocked] = useState(!view.distributed_cluster_enabled);
  const [error, setError] = useState("");

  const enabled = Boolean(view.distributed_cluster_enabled);
  const memberKey = view.members
    .map(m => `${m.uuid}:${m.online ? 1 : 0}:${m.status?.capabilities?.probed_at ?? ""}`)
    .join(",");

  useEffect(() => {
    if (!enabled) {
      setLocked(true);
      setData(null);
      setError("");
      return;
    }
    let active = true;
    setLocked(false);
    setLoading(true);
    getClusterCapabilities()
      .then(res => {
        if (!active) return;
        setData(res);
        setError("");
      })
      .catch(err => {
        if (!active) return;
        if (isFeatureNotLicensedError(err)) {
          setLocked(true);
          setData(null);
          setError("");
          return;
        }
        setError(err instanceof Error && err.message ? err.message : t("cluster.capLoadFailed"));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => { active = false; };
  }, [enabled, memberKey]);

  const handleRefresh = async () => {
    if (refreshing || locked) return;
    setRefreshing(true);
    setError("");
    try {
      const res = await refreshClusterCapabilities();
      setData(res);
    } catch (err) {
      if (isFeatureNotLicensedError(err)) {
        setLocked(true);
        setData(null);
      } else {
        setError(err instanceof Error && err.message ? err.message : t("cluster.capLoadFailed"));
      }
    } finally {
      setRefreshing(false);
    }
  };

  if (locked) {
    return (
      <section class="rounded-xl border border-gray-200 bg-white p-5 sm:p-6" data-cluster-capabilities-locked>
        <div class="flex flex-wrap items-center justify-between gap-4">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2">
              <h2 class="text-sm font-semibold text-gray-900">{t("cluster.capLockedTitle")}</h2>
              <span class="rounded-full bg-indigo-50 px-2 py-0.5 text-[11px] font-medium text-indigo-700">
                {t("cluster.capEnterpriseBadge")}
              </span>
            </div>
            <p class="mt-1.5 text-sm text-gray-500">{t("cluster.capLockedDesc")}</p>
          </div>
          <a
            href="/settings"
            onClick={(e) => { e.preventDefault(); route("/settings"); }}
            class="inline-flex shrink-0 items-center rounded-lg border border-indigo-200 bg-indigo-50 px-3.5 py-2 text-xs font-medium text-indigo-700 transition-colors hover:bg-indigo-100"
          >
            {t("cluster.capReachedLink")}
          </a>
        </div>
      </section>
    );
  }

  return (
    <section class="overflow-hidden rounded-xl border border-gray-200 bg-white" data-cluster-capabilities>
      <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-5 py-4 sm:px-6">
        <div class="min-w-0">
          <div class="flex flex-wrap items-center gap-2">
            <h2 class="text-sm font-semibold text-gray-900">{t("cluster.capTitle")}</h2>
            <span class="rounded-full bg-indigo-50 px-2 py-0.5 text-[11px] font-medium text-indigo-700">
              {t("cluster.capEnterpriseBadge")}
            </span>
          </div>
          <p class="mt-0.5 text-xs text-gray-500">{t("cluster.capSubtitle")}</p>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          {data && (
            <div class="flex flex-wrap items-center gap-1.5 text-xs">
              <span class="rounded-md bg-gray-100 px-2 py-1 font-medium text-gray-700">
                {t("cluster.capSummaryDocker", data.summary.docker_ready_nodes, data.summary.total_nodes)}
              </span>
              <span class="rounded-md bg-indigo-50 px-2 py-1 font-medium text-indigo-700">
                {t("cluster.capSummaryNVIDIA", data.summary.nvidia_runtime_ready_nodes, data.summary.total_nodes)}
              </span>
              <span class="rounded-md bg-emerald-50 px-2 py-1 font-medium text-emerald-700">
                {t("cluster.capSummaryRDMA", data.summary.rdma_ready_nodes, data.summary.total_nodes)}
              </span>
              {data.summary.recommended_interconnect && data.summary.recommended_interconnect !== "none" && (
                <span class="rounded-md border border-gray-200 px-2 py-1 text-gray-600">
                  {t("cluster.capInterconnectLabel", formatInterconnectLabel(data.summary.recommended_interconnect))}
                </span>
              )}
            </div>
          )}
          <button
            type="button"
            disabled={refreshing || loading}
            onClick={() => void handleRefresh()}
            class="inline-flex items-center rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs font-medium text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-50"
          >
            {refreshing ? t("cluster.capRefreshing") : t("cluster.capRefresh")}
          </button>
        </div>
      </div>

      {error && (
        <p role="alert" class="m-5 rounded-lg bg-red-50 px-3.5 py-2.5 text-xs text-red-700">{error}</p>
      )}

      {loading && !data ? (
        <p class="px-5 py-8 text-center text-sm text-gray-400">{t("cluster.loading")}</p>
      ) : data ? (
        <div class="overflow-x-auto">
          <table class="w-full text-left text-sm">
            <thead>
              <tr class="border-b border-gray-100 bg-gray-50/60 text-xs font-medium text-gray-500">
                <th class="px-5 py-2.5 sm:px-6">{t("cluster.capColNode")}</th>
                <th class="px-4 py-2.5">{t("cluster.capColDocker")}</th>
                <th class="px-4 py-2.5">{t("cluster.capColInterconnect")}</th>
                <th class="px-5 py-2.5 sm:px-6">{t("cluster.capColBaseline")}</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-gray-100">
              {data.nodes.map(node => (
                <tr key={node.uuid} class={node.online ? "" : "bg-gray-50/50 text-gray-400"}>
                  <td class="px-5 py-3.5 align-top sm:px-6">
                    <div class="flex flex-wrap items-center gap-1.5">
                      <span class="font-medium text-gray-900">{node.name}</span>
                      {node.local && (
                        <span class="rounded bg-gray-100 px-1.5 py-0.5 text-[10px] text-gray-500">{t("cluster.thisNode")}</span>
                      )}
                      {!node.online && (
                        <span class="rounded bg-amber-50 px-1.5 py-0.5 text-[10px] font-medium text-amber-700">{t("cluster.capReasonOffline")}</span>
                      )}
                    </div>
                    {(node.os || node.arch) && (
                      <div class="mt-1 font-mono text-[11px] text-gray-400">
                        {[node.os, node.arch].filter(Boolean).join("/")}
                      </div>
                    )}
                  </td>
                  {node.capabilities ? (
                    <>
                      <td class="px-4 py-3.5 align-top">{renderDockerBadge(node)}</td>
                      <td class="px-4 py-3.5 align-top">{renderInterconnect(node)}</td>
                      <td class="px-5 py-3.5 align-top sm:px-6">{renderOSBaseline(node)}</td>
                    </>
                  ) : (
                    <td colSpan={3} class="px-4 py-3.5 align-top text-xs text-gray-400">
                      {reasonText(node.reason)}
                    </td>
                  )}
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : null}
    </section>
  );
}
