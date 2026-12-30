import { useEffect, useState } from "preact/hooks";
import { useLocation } from "preact-iso";
import {
  deleteDistributedDeployment,
  getClusterCapabilities,
  isFeatureNotLicensedError,
  listDistributedDeployments,
  publishDistributedDeployment,
  startDistributedDeployment,
  stopDistributedDeployment,
} from "../api/client";
import type { ClusterView, DistributedDeployment } from "../api/client";
import { t } from "../i18n";
import { formatSpeed } from "../utils/format";
import { ConfirmDialog } from "./ConfirmDialog";
import { DistributedDeployWizard } from "./DistributedDeployWizard";
import { DistributedLogsDialog } from "./DistributedLogsDialog";

function phaseBadgeClass(phase: string): string {
  switch (phase) {
    case "ready":
      return "bg-emerald-50 text-emerald-700 border-emerald-200";
    case "failed":
      return "bg-red-50 text-red-700 border-red-200";
    case "stopped":
    case "deleted":
      return "bg-gray-100 text-gray-600 border-gray-200";
    default:
      return "bg-indigo-50 text-indigo-700 border-indigo-200";
  }
}

function formatBytes(n?: number): string {
  if (!n || n <= 0) return "";
  if (n >= 1024 ** 3) return `${(n / 1024 ** 3).toFixed(2)} GiB`;
  if (n >= 1024 ** 2) return `${(n / 1024 ** 2).toFixed(1)} MiB`;
  return `${Math.round(n / 1024)} KiB`;
}

export function DistributedDeploymentsCard({ view }: { view: ClusterView }) {
  const { route } = useLocation();
  const [deployments, setDeployments] = useState<DistributedDeployment[]>([]);
  const [licensed, setLicensed] = useState<boolean>(Boolean(view.distributed_cluster_enabled));
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");
  const [wizardOpen, setWizardOpen] = useState(false);
  const [editingDeployment, setEditingDeployment] = useState<DistributedDeployment | null>(null);
  const [logsTarget, setLogsTarget] = useState<DistributedDeployment | null>(null);
  const [publishTarget, setPublishTarget] = useState<DistributedDeployment | null>(null);
  const [publishServiceModel, setPublishServiceModel] = useState("");
  const [deleteTarget, setDeleteTarget] = useState<DistributedDeployment | null>(null);
  const [busyID, setBusyID] = useState("");

  async function loadDeployments() {
    setError("");
    try {
      const listRes = await listDistributedDeployments(false);
      setDeployments(listRes.deployments ?? []);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }

  useEffect(() => {
    setLicensed(Boolean(view.distributed_cluster_enabled));
    let cancelled = false;
    void getClusterCapabilities()
      .then(() => {
        if (!cancelled) setLicensed(true);
      })
      .catch(err => {
        if (!cancelled && isFeatureNotLicensedError(err)) {
          setLicensed(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [view.licensed, view.distributed_cluster_enabled]);

  useEffect(() => {
    void loadDeployments();
    const timer = setInterval(() => void loadDeployments(), 4000);
    return () => clearInterval(timer);
  }, [view.licensed, view.distributed_cluster_enabled]);

  async function handleStart(d: DistributedDeployment) {
    setBusyID(d.id);
    setError("");
    try {
      await startDistributedDeployment(d.id);
      await loadDeployments();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyID("");
    }
  }

  async function handleStop(d: DistributedDeployment) {
    setBusyID(d.id);
    setError("");
    try {
      await stopDistributedDeployment(d.id);
      await loadDeployments();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyID("");
    }
  }

  async function handleDelete(d: DistributedDeployment) {
    setBusyID(d.id);
    setError("");
    try {
      await deleteDistributedDeployment(d.id);
      setDeleteTarget(null);
      await loadDeployments();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyID("");
    }
  }

  async function handlePublish() {
    if (!publishTarget) return;
    setBusyID(publishTarget.id);
    setError("");
    setNotice("");
    try {
      const resp = await publishDistributedDeployment(publishTarget.id, {
        service_model: publishServiceModel.trim() || publishTarget.name,
      });
      setNotice(t("cluster.distPublished", resp.service_model, resp.member_count));
      setPublishTarget(null);
      setPublishServiceModel("");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusyID("");
    }
  }

  const historicalImages = (() => {
    const sorted = [...deployments].sort((a, b) => (b.updated_at || "").localeCompare(a.updated_at || ""));
    const seen = new Set<string>();
    const out: Array<{ engine: "vllm" | "sglang"; ref: string }> = [];
    for (const d of sorted) {
      const ref = d.spec?.image?.ref?.trim();
      const eng = d.spec?.engine;
      if (!ref || (eng !== "vllm" && eng !== "sglang")) continue;
      const key = `${eng}|${ref}`;
      if (seen.has(key)) continue;
      seen.add(key);
      out.push({ engine: eng, ref });
    }
    return out;
  })();

  return (
    <div class="space-y-4">
      <div class="rounded-2xl border border-gray-200 bg-white p-5 shadow-sm">
        <div class="flex flex-wrap items-start justify-between gap-4">
          <div>
            <div class="flex items-center gap-2">
              <h2 class="text-base font-semibold text-gray-900">{t("cluster.distTitle")}</h2>
              <span class="rounded-full bg-indigo-50 px-2 py-0.5 text-[11px] font-semibold text-indigo-700">EE</span>
            </div>
            <p class="mt-1 text-xs text-gray-500">{t("cluster.distSubtitle")}</p>
          </div>
          <button
            type="button"
            disabled={!licensed}
            onClick={() => {
              setEditingDeployment(null);
              setWizardOpen(true);
            }}
            class="rounded-xl bg-indigo-600 px-4 py-2 text-xs font-medium text-white shadow-sm hover:bg-indigo-700 disabled:cursor-not-allowed disabled:bg-gray-200 disabled:text-gray-500"
          >
            + {t("cluster.distNew")}
          </button>
        </div>

        {!licensed && (
          <div class="mt-4 flex flex-wrap items-center justify-between gap-3 rounded-xl border border-amber-200 bg-amber-50/70 px-4 py-3">
            <div>
              <div class="text-xs font-semibold text-amber-900">{t("cluster.distLockedTitle")}</div>
              <p class="mt-0.5 text-xs text-amber-800">{t("cluster.distLockedDesc")}</p>
            </div>
            <button
              type="button"
              onClick={() => route("/settings")}
              class="rounded-lg bg-amber-600 px-3 py-1.5 text-xs font-medium text-white hover:bg-amber-700"
            >
              {t("cluster.capReachedLink")}
            </button>
          </div>
        )}

        {error && <div class="mt-3 rounded-xl border border-red-200 bg-red-50 px-4 py-2.5 text-xs text-red-700">{error}</div>}
        {notice && <div class="mt-3 rounded-xl border border-emerald-200 bg-emerald-50 px-4 py-2.5 text-xs text-emerald-700">{notice}</div>}

        {loading && deployments.length === 0 ? (
          <div class="py-8 text-center text-xs text-gray-400">Loading…</div>
        ) : deployments.length === 0 ? (
          <div class="mt-4 rounded-xl border border-dashed border-gray-200 bg-gray-50/50 py-10 text-center text-xs text-gray-500">
            {t("cluster.distEmpty")}
          </div>
        ) : (
          <div class="mt-4 space-y-3">
            {deployments.map(d => (
              <div key={d.id} class="rounded-xl border border-gray-200 p-4">
                <div class="flex flex-wrap items-start justify-between gap-3">
                  <div>
                    <div class="flex flex-wrap items-center gap-2">
                      <span class="text-sm font-semibold text-gray-900">{d.name}</span>
                      <span class={`rounded-full border px-2 py-0.5 text-[11px] font-medium ${phaseBadgeClass(d.status.phase)}`}>
                        {d.status.phase}
                      </span>
                      <span class="rounded bg-gray-100 px-2 py-0.5 font-mono text-[11px] text-gray-700">
                        {d.spec.engine.toUpperCase()} · {d.spec.nodes.length}N · TP={d.spec.tensor_parallel_size}
                        {(d.spec.pipeline_parallel_size ?? 1) > 1 ? ` × PP=${d.spec.pipeline_parallel_size}` : ""}
                      </span>
                      {d.status.interconnect_kind && (
                        <span class="rounded bg-emerald-50 px-2 py-0.5 text-[11px] font-medium text-emerald-700">
                          {d.status.interconnect_kind.toUpperCase()}
                        </span>
                      )}
                      {(d.status.auto_recover_count ?? 0) > 0 && (
                        <span class="rounded bg-amber-50 px-2 py-0.5 text-[11px] font-medium text-amber-700">
                          {t("cluster.distAutoRecovered", d.status.auto_recover_count ?? 0)}
                        </span>
                      )}
                    </div>
                    <div class="mt-1 font-mono text-[11px] text-gray-500">
                      {d.spec.image.ref} · {d.spec.model.source_type}:{" "}
                      {d.spec.model.repository || d.spec.model.local_path || d.spec.model.archive_url}
                    </div>
                    {d.status.error && <div class="mt-1.5 text-xs text-red-600">{d.status.error}</div>}
                    {!d.status.error && d.status.detail && <div class="mt-1 text-xs text-gray-500">{d.status.detail}</div>}
                  </div>

                  <div class="flex flex-wrap items-center gap-1.5">
                    {d.status.phase === "ready" && licensed && (
                      <button
                        type="button"
                        disabled={busyID === d.id}
                        onClick={() => {
                          setPublishTarget(d);
                          setPublishServiceModel(d.name);
                        }}
                        class="rounded-lg bg-indigo-600 px-2.5 py-1 text-xs font-medium text-white hover:bg-indigo-700"
                      >
                        {t("cluster.distPublish")}
                      </button>
                    )}
                    {(d.status.phase === "stopped" || d.status.phase === "failed") && licensed && (
                      <>
                        <button
                          type="button"
                          disabled={busyID === d.id}
                          onClick={() => {
                            setWizardOpen(false);
                            setEditingDeployment(d);
                          }}
                          class="rounded-lg border border-indigo-200 bg-indigo-50 px-2.5 py-1 text-xs font-medium text-indigo-700 hover:bg-indigo-100"
                        >
                          {t("cluster.distEdit")}
                        </button>
                        <button
                          type="button"
                          disabled={busyID === d.id}
                          onClick={() => void handleStart(d)}
                          class="rounded-lg border border-emerald-200 bg-emerald-50 px-2.5 py-1 text-xs font-medium text-emerald-700 hover:bg-emerald-100"
                        >
                          {t("cluster.distStart")}
                        </button>
                      </>
                    )}
                    {d.status.phase !== "stopped" && d.status.phase !== "deleted" && (
                      <button
                        type="button"
                        disabled={busyID === d.id}
                        onClick={() => void handleStop(d)}
                        class="rounded-lg border border-gray-200 px-2.5 py-1 text-xs font-medium text-gray-700 hover:bg-gray-50"
                      >
                        {t("cluster.distStop")}
                      </button>
                    )}
                    <button
                      type="button"
                      onClick={() => setLogsTarget(d)}
                      class="rounded-lg border border-gray-200 px-2.5 py-1 text-xs font-medium text-gray-700 hover:bg-gray-50"
                    >
                      {t("cluster.distLogs")}
                    </button>
                    <button
                      type="button"
                      disabled={busyID === d.id}
                      onClick={() => setDeleteTarget(d)}
                      class="rounded-lg border border-red-200 px-2.5 py-1 text-xs font-medium text-red-600 hover:bg-red-50"
                    >
                      {t("cluster.distDelete")}
                    </button>
                  </div>
                </div>

                <div class="mt-3 grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
                  {d.spec.nodes.map(nr => {
                    const ns = d.status.nodes?.[nr.node_uuid];
                    const pct =
                      ns?.total_bytes && ns.total_bytes > 0
                        ? Math.min(100, Math.round(((ns.completed_bytes ?? 0) / ns.total_bytes) * 100))
                        : null;
                    return (
                      <div key={nr.node_uuid} class="rounded-lg border border-gray-100 bg-gray-50/70 px-3 py-2 text-xs">
                        <div class="flex items-center justify-between gap-1">
                          <span class="truncate font-medium text-gray-800">
                            {nr.rank === 0 ? "Head" : `W${nr.rank}`} · {ns?.node_name || nr.node_uuid.slice(0, 8)}
                          </span>
                          <span class="font-mono text-[10px] text-gray-500">{ns?.phase || "pending"}</span>
                        </div>
                        {pct !== null && (
                          <div class="mt-1.5">
                            <div class="h-1.5 w-full overflow-hidden rounded-full bg-gray-200">
                              <div class="h-full bg-indigo-500" style={{ width: `${pct}%` }} />
                            </div>
                            <div class="mt-0.5 flex justify-between font-mono text-[10px] text-gray-500">
                              <span>
                                {formatBytes(ns?.completed_bytes)} / {formatBytes(ns?.total_bytes)}
                                {ns?.speed_bytes_per_sec && ns.speed_bytes_per_sec > 0 ? ` · ${formatSpeed(ns.speed_bytes_per_sec)}` : ""}
                              </span>
                              <span>{pct}%</span>
                            </div>
                          </div>
                        )}
                        {!ns?.error && ns?.detail && ns.phase !== "ready" && ns.phase !== "stopped" && (
                          <div class="mt-1 truncate text-[11px] text-gray-500" title={ns.detail}>{ns.detail}</div>
                        )}
                        {ns?.error && <div class="mt-1 truncate text-[11px] text-red-600" title={ns.error}>{ns.error}</div>}
                      </div>
                    );
                  })}
                </div>
              </div>
            ))}
          </div>
        )}
      </div>

      {(wizardOpen || editingDeployment) && (
        <DistributedDeployWizard
          key={editingDeployment?.id ?? "new"}
          view={view}
          initialDeployment={editingDeployment ?? undefined}
          historicalImages={historicalImages}
          onClose={() => {
            setWizardOpen(false);
            setEditingDeployment(null);
          }}
          onCreated={() => {
            setWizardOpen(false);
            setEditingDeployment(null);
            void loadDeployments();
          }}
          onSaved={() => {
            setWizardOpen(false);
            setEditingDeployment(null);
            void loadDeployments();
          }}
          onRefreshed={() => void loadDeployments()}
        />
      )}

      {logsTarget && <DistributedLogsDialog deployment={logsTarget} onClose={() => setLogsTarget(null)} />}

      <ConfirmDialog
        open={deleteTarget !== null}
        title={t("cluster.distDeleteTitle")}
        name={deleteTarget?.name}
        description={t("cluster.distDeleteConfirm")}
        busy={deleteTarget !== null && busyID === deleteTarget.id}
        onCancel={() => setDeleteTarget(null)}
        onConfirm={() => {
          if (deleteTarget) void handleDelete(deleteTarget);
        }}
      />

      {publishTarget && (
        <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4">
          <div class="w-full max-w-md rounded-2xl border border-gray-200 bg-white p-5 shadow-xl">
            <h3 class="text-base font-semibold text-gray-900">{t("cluster.distPublishTitle")}</h3>
            <p class="mt-1 text-xs text-gray-500">{t("cluster.distPublishHint")}</p>
            <div class="mt-4">
              <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distServiceModel")}</label>
              <input
                type="text"
                value={publishServiceModel}
                onInput={e => setPublishServiceModel((e.target as HTMLInputElement).value)}
                class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
              />
            </div>
            <div class="mt-5 flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setPublishTarget(null)}
                class="rounded-lg border border-gray-200 px-3.5 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50"
              >
                {t("cluster.distCancel")}
              </button>
              <button
                type="button"
                disabled={busyID === publishTarget.id}
                onClick={() => void handlePublish()}
                class="rounded-lg bg-indigo-600 px-4 py-1.5 text-xs font-medium text-white hover:bg-indigo-700"
              >
                {t("cluster.distPublish")}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
