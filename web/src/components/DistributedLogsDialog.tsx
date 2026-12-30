import { useEffect, useState } from "preact/hooks";
import { getDistributedDeploymentLogs } from "../api/client";
import type { DistributedDeployment, DistributedNodeLog } from "../api/client";
import { t } from "../i18n";

export function DistributedLogsDialog({
  deployment,
  onClose,
}: {
  deployment: DistributedDeployment;
  onClose: () => void;
}) {
  const [nodes, setNodes] = useState<DistributedNodeLog[]>([]);
  const [selectedUUID, setSelectedUUID] = useState("");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");

  async function refresh() {
    setLoading(true);
    setError("");
    try {
      const resp = await getDistributedDeploymentLogs(deployment.id, 300);
      setNodes(resp.nodes ?? []);
      if (resp.nodes?.length && !resp.nodes.some(n => n.node_uuid === selectedUUID)) {
        setSelectedUUID(resp.nodes[0].node_uuid);
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    void refresh();
  }, [deployment.id]);

  const active = nodes.find(n => n.node_uuid === selectedUUID) ?? nodes[0];

  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4">
      <div class="flex max-h-[85vh] w-full max-w-4xl flex-col rounded-2xl border border-gray-200 bg-white shadow-xl">
        <div class="flex items-center justify-between border-b border-gray-100 px-5 py-4">
          <div>
            <h3 class="text-base font-semibold text-gray-900">
              {t("cluster.distLogsTitle")} — {deployment.name}
            </h3>
            <p class="text-xs text-gray-500">
              {deployment.spec.engine.toUpperCase()} · {deployment.spec.nodes.length} node(s)
            </p>
          </div>
          <div class="flex items-center gap-2">
            <button
              type="button"
              onClick={() => void refresh()}
              disabled={loading}
              class="rounded-lg border border-gray-200 px-3 py-1.5 text-xs font-medium text-gray-700 hover:bg-gray-50 disabled:opacity-50"
            >
              {t("cluster.distRefresh")}
            </button>
            <button
              type="button"
              onClick={onClose}
              class="rounded-lg border border-gray-200 px-3 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50"
            >
              ✕
            </button>
          </div>
        </div>

        <div class="flex flex-wrap gap-1.5 border-b border-gray-100 bg-gray-50/70 px-5 py-2.5">
          {nodes.map(n => (
            <button
              key={n.node_uuid}
              type="button"
              onClick={() => setSelectedUUID(n.node_uuid)}
              class={`rounded-lg px-2.5 py-1 text-xs font-medium transition ${
                active?.node_uuid === n.node_uuid
                  ? "bg-indigo-600 text-white"
                  : "bg-white text-gray-700 border border-gray-200 hover:bg-gray-100"
              }`}
            >
              {n.role === "head" ? t("cluster.distHead") : t("cluster.distWorker", n.rank)} · {n.node_name || n.node_uuid.slice(0, 8)}
              {n.error ? " ⚠" : ""}
            </button>
          ))}
        </div>

        <div class="flex-1 overflow-auto bg-gray-950 p-4 font-mono text-xs text-gray-100">
          {error && <div class="mb-2 rounded bg-red-900/50 p-2 text-red-200">{error}</div>}
          {loading && nodes.length === 0 ? (
            <div class="text-gray-400">Loading…</div>
          ) : active?.error ? (
            <div class="text-amber-300">{active.error}</div>
          ) : active?.lines?.length ? (
            <pre class="whitespace-pre-wrap break-all leading-relaxed">{active.lines.join("\n")}</pre>
          ) : (
            <div class="text-gray-400">(no logs yet)</div>
          )}
        </div>
      </div>
    </div>
  );
}
