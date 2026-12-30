import { useState } from "preact/hooks";
import { createDistributedDeployment, preflightDistributedDeployment } from "../api/client";
import type {
  ClusterNodeView,
  ClusterView,
  DistributedDeployment,
  DistributedDeploymentSpec,
  DistributedPreflightResponse,
} from "../api/client";
import { t } from "../i18n";

function nodeSupportsDistributed(node: ClusterNodeView): boolean {
  return Boolean(node.online && node.status?.distributed_deployment_capable);
}

function nodeHasDockerGPU(node: ClusterNodeView): boolean {
  const dc = node.status?.capabilities?.docker;
  if (!dc || !dc.running || !dc.socket_accessible) return false;
  return Boolean(dc.nvidia_runtime || dc.nvidia_cdi || dc.nvidia_toolkit || dc.rocm_available);
}

// splitExtraArgs parses whitespace-separated CLI arguments while preserving
// quoted values (e.g. `--override-generation-config '{"temperature": 0.6}'`).
function splitExtraArgs(text: string): string[] {
  const args: string[] = [];
  let cur = "";
  let quote: "'" | '"' | "" = "";
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quote) {
      if (ch === quote) {
        quote = "";
      } else {
        cur += ch;
      }
      continue;
    }
    if (ch === "'" || ch === '"') {
      quote = ch;
    } else if (/\s/.test(ch)) {
      if (cur) {
        args.push(cur);
        cur = "";
      }
    } else {
      cur += ch;
    }
  }
  if (cur) args.push(cur);
  return args;
}

export function DistributedDeployWizard({
  view,
  onClose,
  onCreated,
}: {
  view: ClusterView;
  onClose: () => void;
  onCreated: (d: DistributedDeployment) => void;
}) {
  const [step, setStep] = useState<1 | 2 | 3>(1);
  const [name, setName] = useState("");
  const [engine, setEngine] = useState<"vllm" | "sglang">("vllm");
  const [vllmMode, setVLLMMode] = useState<"auto" | "ray" | "headless">("auto");
  const [kind, setKind] = useState<"chat" | "embedding">("chat");
  const [selectedNodeUUIDs, setSelectedNodeUUIDs] = useState<string[]>(() => {
    const capable = view.members.filter(nodeSupportsDistributed);
    const gpuReady = capable.filter(nodeHasDockerGPU);
    return (gpuReady.length > 0 ? gpuReady : capable).map(n => n.uuid);
  });
  const [tp, setTp] = useState(() => {
    const capable = view.members.filter(nodeSupportsDistributed);
    const gpuReady = capable.filter(nodeHasDockerGPU);
    return Math.max(1, (gpuReady.length > 0 ? gpuReady : capable).length);
  });
  const [pp, setPp] = useState(1);

  const [imageRef, setImageRef] = useState("vllm/vllm-openai:latest");
  const [imageSource, setImageSource] = useState<"registry" | "http_archive" | "peer" | "local">("registry");
  const [pullPolicy, setPullPolicy] = useState<"if_not_present" | "always" | "never">("if_not_present");
  const [imageURL, setImageURL] = useState("");
  const [imageSourceNode, setImageSourceNode] = useState("");
  const [registryUser, setRegistryUser] = useState("");
  const [registryPassword, setRegistryPassword] = useState("");

  const [modelSource, setModelSource] = useState<"registry" | "custom_url" | "peer" | "local_path">("registry");
  const [modelRepo, setModelRepo] = useState("");
  const [artifactSource, setArtifactSource] = useState("opencsg");
  const [modelBaseURL, setModelBaseURL] = useState("");
  const [modelArchiveURL, setModelArchiveURL] = useState("");
  const [modelSourceNode, setModelSourceNode] = useState("");
  const [localPath, setLocalPath] = useState("");
  const [modelAuthToken, setModelAuthToken] = useState("");

  const [gpuMem, setGpuMem] = useState("");
  const [readyTimeout, setReadyTimeout] = useState("1800");
  const [extraEnvText, setExtraEnvText] = useState("");
  const [extraArgsText, setExtraArgsText] = useState("");
  const [privileged, setPrivileged] = useState(false);
  const [autoRecover, setAutoRecover] = useState(true);

  const [preflightBusy, setPreflightBusy] = useState(false);
  const [preflight, setPreflight] = useState<DistributedPreflightResponse | null>(null);
  const [launchBusy, setLaunchBusy] = useState(false);
  const [error, setError] = useState("");

  function toggleNode(uuid: string) {
    setPreflight(null);
    setSelectedNodeUUIDs(prev => {
      const next = prev.includes(uuid) ? prev.filter(x => x !== uuid) : [...prev, uuid];
      setTp(Math.max(1, next.length));
      return next;
    });
  }

  function makeHead(uuid: string) {
    setPreflight(null);
    setSelectedNodeUUIDs(prev => [uuid, ...prev.filter(x => x !== uuid)]);
  }

  function goToStep(next: 1 | 2 | 3) {
    if (next < 3) setPreflight(null);
    setStep(next);
  }

  function buildSpec(): DistributedDeploymentSpec {
    const extraEnv: Record<string, string> = {};
    for (const raw of extraEnvText.split("\n")) {
      const line = raw.trim();
      if (!line || line.startsWith("#")) continue;
      const idx = line.indexOf("=");
      if (idx > 0) {
        extraEnv[line.slice(0, idx).trim()] = line.slice(idx + 1).trim();
      }
    }
    const extraArgs = splitExtraArgs(extraArgsText);

    const spec: DistributedDeploymentSpec = {
      name: name.trim(),
      engine,
      vllm_mode: engine === "vllm" ? vllmMode : undefined,
      kind,
      nodes: selectedNodeUUIDs.map((uuid, rank) => ({ node_uuid: uuid, rank })),
      tensor_parallel_size: Math.max(1, tp),
      pipeline_parallel_size: Math.max(1, pp),
      gpu_memory_utilization: gpuMem.trim() ? Number(gpuMem) : undefined,
      ready_timeout_seconds: Number(readyTimeout) || 1800,
      auto_recover: autoRecover,
      privileged,
      extra_env: Object.keys(extraEnv).length ? extraEnv : undefined,
      extra_args: extraArgs.length ? extraArgs : undefined,
      image: {
        ref: imageRef.trim(),
        source_type: imageSource,
        archive_url: imageSource === "http_archive" ? imageURL.trim() : undefined,
        source_node_uuid: imageSource === "peer" && imageSourceNode ? imageSourceNode : undefined,
        pull_policy: imageSource === "local" ? "never" : pullPolicy,
      },
      model: {
        source_type: modelSource,
        repository: modelSource !== "local_path" ? modelRepo.trim() : undefined,
        artifact_source: modelSource === "registry" || modelSource === "peer" || (modelSource === "custom_url" && modelBaseURL.trim()) ? artifactSource : undefined,
        custom_base_url: modelSource === "custom_url" && modelBaseURL.trim() ? modelBaseURL.trim() : undefined,
        archive_url: modelSource === "custom_url" && modelArchiveURL.trim() ? modelArchiveURL.trim() : undefined,
        source_node_uuid: modelSource === "peer" && modelSourceNode ? modelSourceNode : undefined,
        local_path: modelSource === "local_path" ? localPath.trim() : undefined,
      },
    };
    return spec;
  }

  async function handlePreflight() {
    setPreflightBusy(true);
    setError("");
    try {
      const res = await preflightDistributedDeployment(buildSpec());
      setPreflight(res);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setPreflightBusy(false);
    }
  }

  async function handleLaunch() {
    setLaunchBusy(true);
    setError("");
    try {
      const regAuth =
        registryUser.trim() || registryPassword
          ? { username: registryUser.trim(), password: registryPassword }
          : undefined;
      const created = await createDistributedDeployment({
        ...buildSpec(),
        registry_auth: regAuth,
        model_auth_token: modelAuthToken.trim() || undefined,
      });
      onCreated(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLaunchBusy(false);
    }
  }

  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4">
      <div class="flex max-h-[90vh] w-full max-w-3xl flex-col rounded-2xl border border-gray-200 bg-white shadow-xl">
        <div class="flex items-center justify-between border-b border-gray-100 px-6 py-4">
          <h3 class="text-base font-semibold text-gray-900">{t("cluster.distWizardTitle")}</h3>
          <button type="button" onClick={onClose} class="rounded-lg px-2 py-1 text-sm text-gray-500 hover:bg-gray-100">
            ✕
          </button>
        </div>

        <div class="flex items-center gap-2 border-b border-gray-100 bg-gray-50/70 px-6 py-2.5 text-xs font-medium">
          {[1, 2, 3].map(s => (
            <button
              key={s}
              type="button"
              onClick={() => goToStep(s as 1 | 2 | 3)}
              class={`rounded-full px-3 py-1 transition ${
                step === s ? "bg-indigo-600 text-white" : "bg-white text-gray-600 border border-gray-200"
              }`}
            >
              {s === 1 ? t("cluster.distStep1") : s === 2 ? t("cluster.distStep2") : t("cluster.distStep3")}
            </button>
          ))}
        </div>

        <div class="flex-1 space-y-4 overflow-y-auto px-6 py-5 text-sm">
          {error && <div class="rounded-xl border border-red-200 bg-red-50 px-4 py-2.5 text-xs text-red-700">{error}</div>}

          {step === 1 && (
            <>
              <div class="grid gap-4 sm:grid-cols-2">
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distName")}</label>
                  <input
                    type="text"
                    value={name}
                    onInput={e => setName((e.target as HTMLInputElement).value)}
                    placeholder={t("cluster.distNamePlaceholder")}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm focus:border-indigo-500 focus:outline-none"
                  />
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distEngine")}</label>
                  <select
                    value={engine}
                    onChange={e => {
                      const val = (e.target as HTMLSelectElement).value as "vllm" | "sglang";
                      setEngine(val);
                      if (val === "sglang" && imageRef === "vllm/vllm-openai:latest") {
                        setImageRef("lmsysorg/sglang:latest");
                      } else if (val === "vllm" && imageRef === "lmsysorg/sglang:latest") {
                        setImageRef("vllm/vllm-openai:latest");
                      }
                    }}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                  >
                    <option value="vllm">vLLM</option>
                    <option value="sglang">SGLang</option>
                  </select>
                </div>
                {engine === "vllm" && (
                  <div>
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distVLLMMode")}</label>
                    <select
                      value={vllmMode}
                      onChange={e => setVLLMMode((e.target as HTMLSelectElement).value as "auto" | "ray" | "headless")}
                      class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                    >
                      <option value="auto">Auto (Single / Ray)</option>
                      <option value="ray">Ray (Cross-node TP)</option>
                      <option value="headless">Headless (No Ray)</option>
                    </select>
                  </div>
                )}
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distKind")}</label>
                  <select
                    value={kind}
                    onChange={e => setKind((e.target as HTMLSelectElement).value as "chat" | "embedding")}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                  >
                    <option value="chat">Chat / Completion</option>
                    <option value="embedding">Embedding</option>
                  </select>
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distTP")}</label>
                  <input
                    type="number"
                    min={1}
                    value={tp}
                    onInput={e => setTp(Math.max(1, Number((e.target as HTMLInputElement).value) || 1))}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                  />
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distPP")}</label>
                  <input
                    type="number"
                    min={1}
                    value={pp}
                    onInput={e => setPp(Math.max(1, Number((e.target as HTMLInputElement).value) || 1))}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                  />
                </div>
              </div>

              <div>
                <label class="mb-2 block text-xs font-medium text-gray-700">{t("cluster.distSelectNodes")}</label>
                <div class="space-y-2">
                  {view.members.map(node => {
                    const capable = nodeSupportsDistributed(node);
                    const idx = selectedNodeUUIDs.indexOf(node.uuid);
                    const checked = idx >= 0;
                    const gpuReady = nodeHasDockerGPU(node);
                    const gpuCount = node.status?.gpus?.length ?? 0;
                    const hasRDMA = Boolean(node.status?.capabilities?.network?.rdma_verbs_available && (node.status?.capabilities?.network?.roce_available || node.status?.capabilities?.network?.infiniband_available));
                    const unauthorizedLAN =
                      capable &&
                      !node.local &&
                      view.mode !== "gateway" &&
                      node.status?.managed_by !== view.node.uuid;
                    return (
                      <label
                        key={node.uuid}
                        class={`flex items-center justify-between gap-2 rounded-xl border px-3.5 py-2.5 text-xs ${
                          capable
                            ? checked
                              ? "border-indigo-300 bg-indigo-50/40 cursor-pointer"
                              : "border-gray-200 hover:bg-gray-50 cursor-pointer"
                            : "border-gray-100 bg-gray-50 text-gray-400 cursor-not-allowed"
                        }`}
                      >
                        <div class="flex items-center gap-2.5">
                          <input
                            type="checkbox"
                            disabled={!capable}
                            checked={checked}
                            onChange={() => toggleNode(node.uuid)}
                            class="rounded border-gray-300"
                          />
                          <div>
                            <div class="flex flex-wrap items-center gap-1.5 font-medium text-gray-900">
                              <span>{node.name || node.uuid.slice(0, 8)}</span>
                              {node.status?.os || node.status?.arch ? (
                                <span class="font-mono text-[11px] font-normal text-gray-400">
                                  {[node.status?.os, node.status?.arch].filter(Boolean).join("/")}
                                </span>
                              ) : null}
                              {gpuCount > 0 && (
                                <span class="rounded bg-gray-100 px-1.5 py-0.5 text-[10px] font-medium text-gray-600">
                                  {gpuCount} GPU
                                </span>
                              )}
                              {gpuReady && (
                                <span class="rounded bg-emerald-50 px-1.5 py-0.5 text-[10px] font-medium text-emerald-700">
                                  Docker GPU
                                </span>
                              )}
                              {hasRDMA && (
                                <span class="rounded bg-indigo-50 px-1.5 py-0.5 text-[10px] font-medium text-indigo-700">
                                  RDMA
                                </span>
                              )}
                            </div>
                            {!capable && <div class="text-[11px] text-amber-600">{t("cluster.distNodeUpgrade")}</div>}
                            {unauthorizedLAN && <div class="text-[11px] text-amber-600">{t("cluster.distNotAuthorized")}</div>}
                          </div>
                        </div>
                        {checked && (
                          <div class="flex items-center gap-1.5">
                            {idx > 0 && (
                              <button
                                type="button"
                                onClick={e => {
                                  e.preventDefault();
                                  makeHead(node.uuid);
                                }}
                                class="rounded border border-indigo-200 bg-white px-2 py-0.5 text-[10px] font-medium text-indigo-600 hover:bg-indigo-50"
                              >
                                {t("cluster.distMakeHead")}
                              </button>
                            )}
                            <span class="rounded-full bg-indigo-100 px-2.5 py-0.5 font-medium text-indigo-700">
                              {idx === 0 ? t("cluster.distHead") : t("cluster.distWorker", idx)}
                            </span>
                          </div>
                        )}
                      </label>
                    );
                  })}
                </div>
              </div>
            </>
          )}

          {step === 2 && (
            <>
              <div class="grid gap-4 sm:grid-cols-2">
                <div class="sm:col-span-2">
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distImageRef")}</label>
                  <input
                    type="text"
                    value={imageRef}
                    onInput={e => setImageRef((e.target as HTMLInputElement).value)}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                  />
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distImageSource")}</label>
                  <select
                    value={imageSource}
                    onChange={e => {
                      const next = (e.target as HTMLSelectElement).value as typeof imageSource;
                      setImageSource(next);
                      if (next === "local") {
                        setPullPolicy("never");
                      } else if (pullPolicy === "never") {
                        setPullPolicy("if_not_present");
                      }
                    }}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                  >
                    <option value="registry">Public / Private Registry</option>
                    <option value="http_archive">LAN HTTP(S) Archive (.tar/.tar.gz/.tar.zst)</option>
                    <option value="peer">Cluster Peer Node</option>
                    <option value="local">Local Cached Image (Offline)</option>
                  </select>
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distPullPolicy")}</label>
                  <select
                    value={imageSource === "local" ? "never" : pullPolicy}
                    disabled={imageSource === "local"}
                    onChange={e => setPullPolicy((e.target as HTMLSelectElement).value as typeof pullPolicy)}
                    class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm disabled:bg-gray-100 disabled:text-gray-500"
                  >
                    <option value="if_not_present">if_not_present</option>
                    <option value="always">always</option>
                    <option value="never">never</option>
                  </select>
                </div>
                {imageSource === "http_archive" && (
                  <div class="sm:col-span-2">
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distImageURL")}</label>
                    <input
                      type="text"
                      value={imageURL}
                      onInput={e => setImageURL((e.target as HTMLInputElement).value)}
                      placeholder="http://10.0.0.10/images/vllm.tar.gz"
                      class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                    />
                  </div>
                )}
                {imageSource === "peer" && (
                  <div class="sm:col-span-2">
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distSourceNode")}</label>
                    <select
                      value={imageSourceNode}
                      onChange={e => setImageSourceNode((e.target as HTMLSelectElement).value)}
                      class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                    >
                      <option value="">Auto-detect node holding image</option>
                      {view.members.map(n => (
                        <option key={n.uuid} value={n.uuid}>{n.name || n.uuid}</option>
                      ))}
                    </select>
                  </div>
                )}
                {(imageSource === "registry" || imageSource === "http_archive") && (
                  <>
                    <div>
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distRegistryUser")}</label>
                      <input
                        type="text"
                        name="dist-registry-user"
                        autoComplete="off"
                        data-1p-ignore="true"
                        value={registryUser}
                        onInput={e => setRegistryUser((e.target as HTMLInputElement).value)}
                        placeholder="(optional, host docker config used by default)"
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 text-xs"
                      />
                    </div>
                    <div>
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distRegistryPass")}</label>
                      <input
                        type="password"
                        name="dist-registry-pass"
                        autoComplete="new-password"
                        data-1p-ignore="true"
                        value={registryPassword}
                        onInput={e => setRegistryPassword((e.target as HTMLInputElement).value)}
                        placeholder="In-memory only, never saved"
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 text-xs"
                      />
                    </div>
                  </>
                )}
              </div>

              <div class="border-t border-gray-100 pt-4">
                <div class="grid gap-4 sm:grid-cols-2">
                  <div>
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelSource")}</label>
                    <select
                      value={modelSource}
                      onChange={e => setModelSource((e.target as HTMLSelectElement).value as typeof modelSource)}
                      class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                    >
                      <option value="registry">Public Registry (OpenCSG / HF / ModelScope)</option>
                      <option value="custom_url">Private / LAN Mirror or HTTP URL</option>
                      <option value="peer">Cluster Source Node (High-Speed Peer)</option>
                      <option value="local_path">Whitelisted Local Directory</option>
                    </select>
                  </div>
                  {modelSource !== "local_path" && (
                    <div>
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelRegistry")}</label>
                      <select
                        value={artifactSource}
                        onChange={e => setArtifactSource((e.target as HTMLSelectElement).value)}
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                      >
                        <option value="opencsg">OpenCSG</option>
                        <option value="huggingface">HuggingFace</option>
                        <option value="modelscope">ModelScope</option>
                      </select>
                    </div>
                  )}
                  {modelSource !== "local_path" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelRepo")}</label>
                      <input
                        type="text"
                        list="csglite-cluster-existing-models"
                        value={modelRepo}
                        onInput={e => setModelRepo((e.target as HTMLInputElement).value)}
                        placeholder="Qwen/Qwen3-8B"
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                      />
                      <datalist id="csglite-cluster-existing-models">
                        {Array.from(
                          new Set(
                            view.members
                              .flatMap(m => m.status?.models ?? [])
                              .filter(mod => !mod.id.startsWith("deployment/"))
                              .map(mod => mod.repo || mod.id.replace(/^(huggingface|modelscope|opencsg)\//, ""))
                              .filter(Boolean),
                          ),
                        ).map(repo => (
                          <option key={repo} value={repo} />
                        ))}
                      </datalist>
                    </div>
                  )}
                  {modelSource === "custom_url" && (
                    <>
                      <div>
                        <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelBaseURL")}</label>
                        <input
                          type="text"
                          value={modelBaseURL}
                          onInput={e => setModelBaseURL((e.target as HTMLInputElement).value)}
                          placeholder="http://10.0.0.10:8080"
                          class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                        />
                      </div>
                      <div>
                        <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelArchiveURL")}</label>
                        <input
                          type="text"
                          value={modelArchiveURL}
                          onInput={e => setModelArchiveURL((e.target as HTMLInputElement).value)}
                          placeholder="http://10.0.0.10/model.tar.gz"
                          class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                        />
                      </div>
                    </>
                  )}
                  {(modelSource === "registry" || modelSource === "custom_url") && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelAuthToken")}</label>
                      <input
                        type="password"
                        name="dist-model-token"
                        autoComplete="new-password"
                        data-1p-ignore="true"
                        value={modelAuthToken}
                        onInput={e => setModelAuthToken((e.target as HTMLInputElement).value)}
                        placeholder="Optional transient token (in-memory only, never saved)"
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 text-xs"
                      />
                    </div>
                  )}
                  {modelSource === "peer" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distSourceNode")}</label>
                      <select
                        value={modelSourceNode}
                        onChange={e => setModelSourceNode((e.target as HTMLSelectElement).value)}
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 text-sm"
                      >
                        <option value="">Auto-select node holding model</option>
                        {view.members.map(n => (
                          <option key={n.uuid} value={n.uuid}>{n.name || n.uuid}</option>
                        ))}
                      </select>
                    </div>
                  )}
                  {modelSource === "local_path" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distLocalPath")}</label>
                      <input
                        type="text"
                        value={localPath}
                        onInput={e => setLocalPath((e.target as HTMLInputElement).value)}
                        placeholder="/models/Qwen3-8B"
                        class="w-full rounded-lg border border-gray-200 px-3 py-2 font-mono text-xs"
                      />
                    </div>
                  )}
                </div>
              </div>

              <details class="rounded-xl border border-gray-100 bg-gray-50/50 p-3.5">
                <summary class="cursor-pointer text-xs font-semibold text-gray-700">{t("cluster.distAdvanced")}</summary>
                <div class="mt-3 grid gap-3 sm:grid-cols-2">
                  <div>
                    <label class="mb-1 block text-xs text-gray-600">{t("cluster.distGPUMem")}</label>
                    <input
                      type="text"
                      value={gpuMem}
                      onInput={e => setGpuMem((e.target as HTMLInputElement).value)}
                      placeholder="0.85"
                      class="w-full rounded-lg border border-gray-200 bg-white px-2.5 py-1.5 text-xs"
                    />
                  </div>
                  <div>
                    <label class="mb-1 block text-xs text-gray-600">{t("cluster.distReadyTimeout")}</label>
                    <input
                      type="number"
                      min={60}
                      max={7200}
                      value={readyTimeout}
                      onInput={e => setReadyTimeout((e.target as HTMLInputElement).value)}
                      class="w-full rounded-lg border border-gray-200 bg-white px-2.5 py-1.5 text-xs"
                    />
                  </div>
                  <div class="sm:col-span-2">
                    <label class="mb-1 block text-xs text-gray-600">{t("cluster.distExtraEnv")}</label>
                    <textarea
                      rows={3}
                      value={extraEnvText}
                      onInput={e => setExtraEnvText((e.target as HTMLTextAreaElement).value)}
                      placeholder="NCCL_DEBUG=INFO"
                      class="w-full rounded-lg border border-gray-200 bg-white px-2.5 py-1.5 font-mono text-xs"
                    />
                  </div>
                  <div class="sm:col-span-2">
                    <label class="mb-1 block text-xs text-gray-600">{t("cluster.distExtraArgs")}</label>
                    <input
                      type="text"
                      value={extraArgsText}
                      onInput={e => setExtraArgsText((e.target as HTMLInputElement).value)}
                      placeholder="--max-model-len 8192"
                      class="w-full rounded-lg border border-gray-200 bg-white px-2.5 py-1.5 font-mono text-xs"
                    />
                  </div>
                  <label class="flex items-center gap-2 text-xs text-gray-700">
                    <input type="checkbox" checked={autoRecover} onChange={e => setAutoRecover((e.target as HTMLInputElement).checked)} />
                    {t("cluster.distAutoRecover")}
                  </label>
                  <label class="flex items-center gap-2 text-xs text-gray-700">
                    <input type="checkbox" checked={privileged} onChange={e => setPrivileged((e.target as HTMLInputElement).checked)} />
                    {t("cluster.distPrivileged")}
                  </label>
                </div>
              </details>
            </>
          )}

          {step === 3 && (
            <div class="space-y-4">
              <div class="flex items-center justify-between rounded-xl border border-gray-200 bg-gray-50 px-4 py-3">
                <div class="text-xs text-gray-600">
                  <div class="font-semibold text-gray-900">
                    {name || "(unnamed)"} · {engine.toUpperCase()} · {selectedNodeUUIDs.length} node(s) (TP={tp}, PP={pp})
                  </div>
                  <div class="mt-0.5 font-mono text-[11px] text-gray-500">
                    {imageRef} · {modelSource}: {modelSource === "local_path" ? localPath : modelRepo || modelArchiveURL}
                  </div>
                </div>
                <button
                  type="button"
                  onClick={() => void handlePreflight()}
                  disabled={preflightBusy}
                  class="rounded-lg bg-indigo-600 px-3.5 py-1.5 text-xs font-medium text-white hover:bg-indigo-700 disabled:opacity-50"
                >
                  {preflightBusy ? t("cluster.distPreflighting") : t("cluster.distRunPreflight")}
                </button>
              </div>

              {preflight && (
                <div class="space-y-3">
                  <div
                    class={`rounded-xl border px-4 py-2.5 text-xs font-medium ${
                      preflight.ok
                        ? "border-emerald-200 bg-emerald-50 text-emerald-800"
                        : "border-red-200 bg-red-50 text-red-800"
                    }`}
                  >
                    {preflight.ok ? t("cluster.distPreflightPass") : t("cluster.distPreflightFail")}
                    {preflight.interconnect_kind ? ` · ${preflight.interconnect_kind.toUpperCase()}` : ""}
                    {preflight.head_interconnect_ip ? ` · Head ${preflight.head_interconnect_ip}` : ""}
                  </div>

                  {(preflight.checks ?? []).map((c, idx) => (
                    <div key={idx} class="flex items-center gap-2 text-xs">
                      <CheckBadge status={c.status} />
                      <span class="font-mono text-gray-500">{c.name}</span>
                      <span class="text-gray-800">{c.message}</span>
                    </div>
                  ))}

                  {preflight.nodes.map(n => (
                    <div key={n.node_uuid} class="rounded-xl border border-gray-200 p-3">
                      <div class="mb-2 flex items-center justify-between text-xs font-semibold text-gray-800">
                        <span>
                          {n.role === "head" ? t("cluster.distHead") : t("cluster.distWorker", n.rank)} · {n.node_name || n.node_uuid.slice(0, 8)}
                        </span>
                        <CheckBadge status={n.ok ? "pass" : "fail"} />
                      </div>
                      <div class="space-y-1">
                        {n.checks.map((c, idx) => (
                          <div key={idx} class="flex items-center gap-2 text-xs">
                            <CheckBadge status={c.status} />
                            <span class="font-mono text-gray-500">{c.name}</span>
                            <span class="text-gray-700">{c.message}</span>
                          </div>
                        ))}
                      </div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          )}
        </div>

        <div class="flex items-center justify-between border-t border-gray-100 px-6 py-3.5">
          <button type="button" onClick={onClose} class="rounded-lg border border-gray-200 px-3.5 py-1.5 text-xs font-medium text-gray-600 hover:bg-gray-50">
            {t("cluster.distCancel")}
          </button>
          <div class="flex items-center gap-2">
            {step > 1 && (
              <button
                type="button"
                onClick={() => goToStep((step - 1) as 1 | 2 | 3)}
                class="rounded-lg border border-gray-200 px-3.5 py-1.5 text-xs font-medium text-gray-700 hover:bg-gray-50"
              >
                {t("cluster.distBack")}
              </button>
            )}
            {step < 3 ? (
              <button
                type="button"
                onClick={() => goToStep((step + 1) as 1 | 2 | 3)}
                class="rounded-lg bg-indigo-600 px-4 py-1.5 text-xs font-medium text-white hover:bg-indigo-700"
              >
                {t("cluster.distNext")}
              </button>
            ) : (
              <button
                type="button"
                onClick={() => void handleLaunch()}
                disabled={launchBusy || !name.trim() || selectedNodeUUIDs.length === 0}
                class="rounded-lg bg-emerald-600 px-4 py-1.5 text-xs font-medium text-white hover:bg-emerald-700 disabled:opacity-50"
              >
                {launchBusy ? t("cluster.distLaunching") : t("cluster.distLaunch")}
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}

function CheckBadge({ status }: { status: "pass" | "warn" | "fail" }) {
  const cls =
    status === "pass"
      ? "bg-emerald-100 text-emerald-700"
      : status === "warn"
      ? "bg-amber-100 text-amber-700"
      : "bg-red-100 text-red-700";
  return <span class={`rounded px-1.5 py-0.5 text-[10px] font-semibold uppercase ${cls}`}>{status}</span>;
}
