import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import {
  createDistributedDeployment,
  preflightDistributedDeployment,
  startDistributedDeployment,
  updateDistributedDeployment,
} from "../api/client";
import type {
  ClusterNodeView,
  ClusterView,
  DistributedDeployment,
  DistributedDeploymentSpec,
  DistributedPreflightResponse,
} from "../api/client";
import { t } from "../i18n";

const DEFAULT_VLLM_IMAGE = "nvcr.io/nvidia/vllm:26.12-py3";
const DEFAULT_SGLANG_IMAGE = "lmsysorg/sglang:latest";
const DEFAULT_MODEL_REPO = "Qwen/Qwen3-0.6B";
const DEFAULT_OPENCSG_URL = "https://hub.opencsg.com";
const DEFAULT_MODELSCOPE_URL = "https://modelscope.cn";
const DEFAULT_HF_URL = "https://huggingface.co";
const CHINA_HF_URL = "https://hf-mirror.com";

export interface HistoricalEngineImage {
  engine: "vllm" | "sglang";
  ref: string;
}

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
      if (quote === '"' && ch === "\\" && i + 1 < text.length && (text[i + 1] === '"' || text[i + 1] === "\\")) {
        cur += text[i + 1];
        i++;
      } else if (ch === quote) {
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

function formatExtraArgs(args?: string[]): string {
  if (!args || args.length === 0) return "";
  return args
    .map(arg => {
      if (!/[\s"']/.test(arg)) return arg;
      if (!arg.includes("'")) return `'${arg}'`;
      return `"${arg.replace(/\\/g, "\\\\").replace(/"/g, '\\"')}"`;
    })
    .join(" ");
}

function formatExtraEnv(env?: Record<string, string>): string {
  if (!env) return "";
  return Object.keys(env)
    .sort()
    .map(k => `${k}=${env[k]}`)
    .join("\n");
}

function isValidRepoID(repo: string): boolean {
  const trimmed = repo.trim();
  if (!trimmed || /\s/.test(trimmed)) return false;
  const parts = trimmed.split("/");
  return parts.length === 2 && parts[0].length > 0 && parts[1].length > 0;
}

function isAbsolutePosixPath(p: string): boolean {
  const trimmed = p.trim();
  return trimmed.startsWith("/") && !/[\r\n\0]/.test(trimmed);
}

function isValidHTTPURL(u: string): boolean {
  const trimmed = u.trim();
  return /^https?:\/\/[^/\s]+/i.test(trimmed);
}

function resolveDefaultEngineImage(engine: "vllm" | "sglang", historicalImages?: HistoricalEngineImage[]): string {
  const matched = historicalImages?.find(item => item.engine === engine && item.ref.trim());
  if (matched) return matched.ref.trim();
  return engine === "sglang" ? DEFAULT_SGLANG_IMAGE : DEFAULT_VLLM_IMAGE;
}

function resolveDefaultLocalModel(view: ClusterView): { repo: string; source: string } {
  const candidates: Array<{ repo: string; source: string }> = [];
  const seen = new Set<string>();
  for (const member of view.members) {
    for (const mod of member.status?.models ?? []) {
      if (!mod.id || mod.id.startsWith("deployment/")) continue;
      let source = "opencsg";
      if (mod.id.startsWith("huggingface/")) source = "huggingface";
      else if (mod.id.startsWith("modelscope/")) source = "modelscope";
      const repo = (mod.repo || mod.id.replace(/^(huggingface|modelscope|opencsg)\//, "")).trim();
      if (!isValidRepoID(repo)) continue;
      const key = `${source}|${repo}`;
      if (seen.has(key)) continue;
      seen.add(key);
      candidates.push({ repo, source });
    }
  }
  const opencsgFirst = candidates.find(c => c.source === "opencsg");
  if (opencsgFirst) return opencsgFirst;
  if (candidates.length > 0) return candidates[0];
  return { repo: DEFAULT_MODEL_REPO, source: "opencsg" };
}

interface NodeVRAMHeadroom {
  nodeName: string;
  freeBytes: number;
  totalBytes: number;
  freeRatio: number;
}

function computeNodeVRAMHeadroom(node: ClusterNodeView): NodeVRAMHeadroom | null {
  const st = node.status;
  if (!st || !st.gpus || st.gpus.length === 0) return null;
  let sharedChecked = false;
  let best: NodeVRAMHeadroom | null = null;
  const nodeName = node.name || node.uuid.slice(0, 8);

  for (const g of st.gpus) {
    if (g.shared_memory) {
      if (sharedChecked) continue;
      sharedChecked = true;
      const gt = g.vram_total > 0 ? g.vram_total : st.ram?.total ?? 0;
      if (gt <= 0) continue;
      let free = 0;
      if (!g.usage_known) {
        if (!st.ram || st.ram.total <= 0) continue;
        free = Math.max(0, st.ram.total - st.ram.used);
        if (free > gt) free = gt;
      } else {
        free = Math.max(0, gt - g.vram_used);
      }
      const ratio = free / gt;
      if (!best || ratio < best.freeRatio) {
        best = { nodeName, freeBytes: free, totalBytes: gt, freeRatio: ratio };
      }
      continue;
    }
    if (!g.usage_known || g.vram_total <= 0) continue;
    const free = Math.max(0, g.vram_total - g.vram_used);
    const ratio = free / g.vram_total;
    if (!best || ratio < best.freeRatio) {
      best = { nodeName, freeBytes: free, totalBytes: g.vram_total, freeRatio: ratio };
    }
  }
  return best;
}

function suggestedGPUUtilCeiling(freeRatio: number): number | null {
  const val = Math.floor((freeRatio - 0.05 + 1e-9) * 20) / 20;
  return val >= 0.05 ? Number(val.toFixed(2)) : null;
}

function formatGPUUtil(n: number): string {
  if (Math.abs(n * 100 - Math.round(n * 100)) > 1e-9) {
    return String(Number(n.toFixed(4)));
  }
  return n.toFixed(2);
}

export function DistributedDeployWizard({
  view,
  initialDeployment,
  historicalImages,
  onClose,
  onCreated,
  onSaved,
  onRefreshed,
}: {
  view: ClusterView;
  initialDeployment?: DistributedDeployment;
  historicalImages?: HistoricalEngineImage[];
  onClose: () => void;
  onCreated: (d: DistributedDeployment) => void;
  onSaved?: (d: DistributedDeployment) => void;
  onRefreshed?: () => void;
}) {
  const isEditMode = Boolean(initialDeployment);
  const initSpec = initialDeployment?.spec;
  const defaultModel = useMemo(() => resolveDefaultLocalModel(view), [view]);

  const controllerModelSource = useMemo(() => {
    const local = view.members.find(m => m.local);
    return local?.status?.model_source;
  }, [view]);

  function controllerEndpointForSource(src: string): { effective: string; isAutoHF: boolean } {
    const normalized = src.trim().toLowerCase();
    if (normalized === "modelscope") {
      const ep = (controllerModelSource?.modelscope_endpoint || "").trim().replace(/\/+$/, "");
      return { effective: ep || DEFAULT_MODELSCOPE_URL, isAutoHF: false };
    }
    if (normalized === "huggingface") {
      const ep = (controllerModelSource?.hf_endpoint || "").trim().replace(/\/+$/, "");
      const isAuto =
        !ep ||
        ep.toLowerCase() === DEFAULT_HF_URL ||
        ep.toLowerCase() === CHINA_HF_URL;
      return { effective: isAuto ? "" : ep, isAutoHF: isAuto };
    }
    const ep = (controllerModelSource?.server_url || "").trim().replace(/\/+$/, "");
    return { effective: ep || DEFAULT_OPENCSG_URL, isAutoHF: false };
  }

  function defaultCustomBaseURLForSource(src: string): string {
    const normalized = src.trim().toLowerCase();
    if (normalized === "modelscope") {
      return (controllerModelSource?.modelscope_endpoint || "").trim().replace(/\/+$/, "") || DEFAULT_MODELSCOPE_URL;
    }
    if (normalized === "huggingface") {
      return (controllerModelSource?.hf_endpoint || "").trim().replace(/\/+$/, "") || DEFAULT_HF_URL;
    }
    return (controllerModelSource?.server_url || "").trim().replace(/\/+$/, "") || DEFAULT_OPENCSG_URL;
  }

  const [step, setStep] = useState<1 | 2 | 3>(1);
  const [name, setName] = useState(initialDeployment?.name ?? "");
  const [engine, setEngine] = useState<"vllm" | "sglang">(initSpec?.engine ?? "vllm");
  const [vllmMode, setVLLMMode] = useState<"auto" | "ray" | "headless">(initSpec?.vllm_mode ?? "auto");
  const [kind, setKind] = useState<"chat" | "embedding">(initSpec?.kind ?? "chat");
  const [selectedNodeUUIDs, setSelectedNodeUUIDs] = useState<string[]>(() => {
    if (initSpec?.nodes?.length) {
      return [...initSpec.nodes].sort((a, b) => a.rank - b.rank).map(n => n.node_uuid);
    }
    const capable = view.members.filter(nodeSupportsDistributed);
    const gpuReady = capable.filter(nodeHasDockerGPU);
    return (gpuReady.length > 0 ? gpuReady : capable).map(n => n.uuid);
  });
  const [tp, setTp] = useState(() => {
    if (initSpec?.tensor_parallel_size) return Math.max(1, initSpec.tensor_parallel_size);
    const capable = view.members.filter(nodeSupportsDistributed);
    const gpuReady = capable.filter(nodeHasDockerGPU);
    return Math.max(1, (gpuReady.length > 0 ? gpuReady : capable).length);
  });
  const [pp, setPp] = useState(initSpec?.pipeline_parallel_size ?? 1);

  const [imageRef, setImageRef] = useState(() => {
    if (initSpec?.image?.ref) return initSpec.image.ref;
    return resolveDefaultEngineImage(initSpec?.engine ?? "vllm", historicalImages);
  });
  const [imageTouched, setImageTouched] = useState(isEditMode);
  const [imageSource, setImageSource] = useState<"registry" | "http_archive" | "peer" | "local">(
    initSpec?.image?.source_type ?? "registry",
  );
  const [pullPolicy, setPullPolicy] = useState<"if_not_present" | "always" | "never">(
    initSpec?.image?.pull_policy ?? "if_not_present",
  );
  const [imageURL, setImageURL] = useState(initSpec?.image?.archive_url ?? "");
  const [imageSourceNode, setImageSourceNode] = useState(initSpec?.image?.source_node_uuid ?? "");
  const [registryUser, setRegistryUser] = useState("");
  const [registryPassword, setRegistryPassword] = useState("");

  const [modelSource, setModelSource] = useState<"registry" | "custom_url" | "peer" | "local_path">(
    initSpec?.model?.source_type ?? "registry",
  );
  const [modelRepo, setModelRepo] = useState(() => {
    if (initSpec) return initSpec.model.repository ?? "";
    return defaultModel.repo;
  });
  const [artifactSource, setArtifactSource] = useState(() => {
    if (initSpec?.model?.artifact_source) return initSpec.model.artifact_source;
    if (initSpec) return "opencsg";
    return defaultModel.source;
  });
  const [modelBaseURL, setModelBaseURL] = useState(initSpec?.model?.custom_base_url ?? "");
  const [baseURLAutoFilled, setBaseURLAutoFilled] = useState(false);
  const [modelArchiveURL, setModelArchiveURL] = useState(initSpec?.model?.archive_url ?? "");
  const [modelSourceNode, setModelSourceNode] = useState(initSpec?.model?.source_node_uuid ?? "");
  const [localPath, setLocalPath] = useState(initSpec?.model?.local_path ?? "");
  const [modelAuthToken, setModelAuthToken] = useState("");

  const [gpuMem, setGpuMem] = useState(
    initSpec?.gpu_memory_utilization ? String(initSpec.gpu_memory_utilization) : "",
  );
  const [readyTimeout, setReadyTimeout] = useState(String(initSpec?.ready_timeout_seconds ?? 1800));
  const [extraEnvText, setExtraEnvText] = useState(() => formatExtraEnv(initSpec?.extra_env));
  const [extraArgsText, setExtraArgsText] = useState(() => formatExtraArgs(initSpec?.extra_args));
  const [privileged, setPrivileged] = useState(Boolean(initSpec?.privileged));
  const [autoRecover, setAutoRecover] = useState(initSpec?.auto_recover ?? true);
  const [advancedOpen, setAdvancedOpen] = useState(() =>
    Boolean(
      initSpec &&
        (initSpec.gpu_memory_utilization ||
          (initSpec.ready_timeout_seconds && initSpec.ready_timeout_seconds !== 1800) ||
          (initSpec.extra_env && Object.keys(initSpec.extra_env).length > 0) ||
          (initSpec.extra_args && initSpec.extra_args.length > 0) ||
          initSpec.privileged ||
          initSpec.auto_recover === false),
    ),
  );

  const [preflightBusy, setPreflightBusy] = useState(false);
  const [preflight, setPreflight] = useState<DistributedPreflightResponse | null>(null);
  const [launchBusy, setLaunchBusy] = useState(false);
  const [error, setError] = useState("");

  const nameInputRef = useRef<HTMLInputElement>(null);
  const imageInputRef = useRef<HTMLInputElement>(null);
  const imageURLInputRef = useRef<HTMLInputElement>(null);
  const modelRepoInputRef = useRef<HTMLInputElement>(null);
  const modelBaseURLInputRef = useRef<HTMLInputElement>(null);
  const modelArchiveURLInputRef = useRef<HTMLInputElement>(null);
  const localPathInputRef = useRef<HTMLInputElement>(null);

  const quickImageSuggestions = useMemo(() => {
    const out: string[] = [];
    const seen = new Set<string>();
    const add = (ref: string) => {
      const r = ref.trim();
      if (!r || seen.has(r)) return;
      seen.add(r);
      out.push(r);
    };
    for (const h of historicalImages ?? []) {
      if (h.engine === engine) add(h.ref);
    }
    if (engine === "vllm") {
      add(DEFAULT_VLLM_IMAGE);
      add("nvcr.io/nvidia/vllm:26.01-py3");
      add("vllm/vllm-openai:latest");
    } else {
      add(DEFAULT_SGLANG_IMAGE);
    }
    return out;
  }, [engine, historicalImages]);

  const vramBottleneck = useMemo(() => {
    let worst: NodeVRAMHeadroom | null = null;
    for (const uuid of selectedNodeUUIDs) {
      const node = view.members.find(m => m.uuid === uuid);
      if (!node) continue;
      const h = computeNodeVRAMHeadroom(node);
      if (!h) continue;
      if (!worst || h.freeRatio < worst.freeRatio) {
        worst = h;
      }
    }
    return worst;
  }, [view, selectedNodeUUIDs]);

  const parsedGpuMem = useMemo(() => {
    const trimmed = gpuMem.trim();
    if (!trimmed) {
      return { valid: true, provided: false, value: engine === "sglang" ? 0.85 : 0.9 };
    }
    const n = Number(trimmed);
    if (!Number.isFinite(n) || n < 0.05 || n > 0.98) {
      return { valid: false, provided: true, value: n };
    }
    return { valid: true, provided: true, value: n };
  }, [gpuMem, engine]);

  const vramExceeded = Boolean(
    vramBottleneck && parsedGpuMem.valid && parsedGpuMem.value > vramBottleneck.freeRatio,
  );
  const hasVRAMAlert = !parsedGpuMem.valid || vramExceeded;

  useEffect(() => {
    if (hasVRAMAlert) {
      setAdvancedOpen(true);
    }
  }, [hasVRAMAlert]);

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

  function validateStep1(): boolean {
    if (!name.trim()) {
      setError(t("cluster.distNameRequired"));
      nameInputRef.current?.focus();
      return false;
    }
    if (selectedNodeUUIDs.length === 0) {
      setError(t("cluster.distNodesRequired"));
      return false;
    }
    return true;
  }

  function validateStep2(): boolean {
    if (!imageRef.trim()) {
      setError(t("cluster.distImageRequired"));
      imageInputRef.current?.focus();
      return false;
    }
    if (imageSource === "http_archive" && !isValidHTTPURL(imageURL)) {
      setError(t("cluster.distImageURLRequired"));
      imageURLInputRef.current?.focus();
      return false;
    }
    if (modelSource === "registry" || modelSource === "peer") {
      if (!isValidRepoID(modelRepo)) {
        setError(t("cluster.distModelRepoRequired"));
        modelRepoInputRef.current?.focus();
        return false;
      }
    } else if (modelSource === "local_path") {
      if (!isAbsolutePosixPath(localPath)) {
        setError(t("cluster.distLocalPathRequired"));
        localPathInputRef.current?.focus();
        return false;
      }
    } else if (modelSource === "custom_url") {
      const hasArchive = Boolean(modelArchiveURL.trim());
      const effectiveBase =
        hasArchive && !modelRepo.trim() && baseURLAutoFilled ? "" : modelBaseURL.trim();
      if (!effectiveBase && !hasArchive) {
        setError(t("cluster.distCustomURLRequired"));
        modelBaseURLInputRef.current?.focus();
        return false;
      }
      if (effectiveBase && !isValidHTTPURL(effectiveBase)) {
        setError(t("cluster.distInvalidHTTPURL"));
        modelBaseURLInputRef.current?.focus();
        return false;
      }
      if (hasArchive && !isValidHTTPURL(modelArchiveURL)) {
        setError(t("cluster.distInvalidHTTPURL"));
        modelArchiveURLInputRef.current?.focus();
        return false;
      }
      if (effectiveBase && !isValidRepoID(modelRepo)) {
        setError(t("cluster.distModelRepoRequired"));
        modelRepoInputRef.current?.focus();
        return false;
      }
    }
    if (!parsedGpuMem.valid) {
      setAdvancedOpen(true);
      setError(t("cluster.distGPUMemRangeError"));
      return false;
    }
    return true;
  }

  function goToStep(next: 1 | 2 | 3) {
    if (next > step) {
      if (step === 1 && !validateStep1()) return;
      if (step === 1 && next === 3) {
        if (!validateStep2()) {
          setStep(2);
          return;
        }
      } else if (step === 2 && !validateStep2()) {
        return;
      }
    }
    setError("");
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

    const hasArchive = modelSource === "custom_url" && Boolean(modelArchiveURL.trim());
    const effectiveCustomBaseURL =
      modelSource === "custom_url" && !(hasArchive && !modelRepo.trim() && baseURLAutoFilled)
        ? modelBaseURL.trim()
        : "";

    const spec: DistributedDeploymentSpec = {
      name: name.trim(),
      engine,
      vllm_mode: engine === "vllm" ? vllmMode : undefined,
      kind,
      nodes: selectedNodeUUIDs.map((uuid, rank) => ({ node_uuid: uuid, rank })),
      tensor_parallel_size: Math.max(1, tp),
      pipeline_parallel_size: Math.max(1, pp),
      gpu_memory_utilization: gpuMem.trim() ? Number(gpuMem) : undefined,
      serve_port: initSpec?.serve_port || undefined,
      dist_port: initSpec?.dist_port || undefined,
      served_model_name: initSpec?.served_model_name || undefined,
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
        repository:
          modelSource !== "local_path" && modelRepo.trim() ? modelRepo.trim() : undefined,
        artifact_source:
          modelSource === "registry" || modelSource === "peer" || (modelSource === "custom_url" && effectiveCustomBaseURL)
            ? artifactSource
            : undefined,
        revision: initSpec?.model?.revision || undefined,
        custom_base_url: effectiveCustomBaseURL || undefined,
        archive_url: hasArchive ? modelArchiveURL.trim() : undefined,
        source_node_uuid: modelSource === "peer" && modelSourceNode ? modelSourceNode : undefined,
        local_path: modelSource === "local_path" ? localPath.trim() : undefined,
      },
    };
    return spec;
  }

  function buildTransientAuth() {
    const regAuth =
      registryUser.trim() || registryPassword
        ? { username: registryUser.trim(), password: registryPassword }
        : undefined;
    const tok = modelAuthToken.trim() || undefined;
    return { registry_auth: regAuth, model_auth_token: tok };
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
      const auth = buildTransientAuth();
      const created = await createDistributedDeployment({
        ...buildSpec(),
        registry_auth: auth.registry_auth,
        model_auth_token: auth.model_auth_token,
      });
      onCreated(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLaunchBusy(false);
    }
  }

  async function handleSaveEdit(andStart: boolean) {
    if (!initialDeployment) return;
    setLaunchBusy(true);
    setError("");
    try {
      const updated = await updateDistributedDeployment(initialDeployment.id, buildSpec());
      if (!andStart) {
        (onSaved ?? onCreated)(updated);
        return;
      }
      try {
        const started = await startDistributedDeployment(initialDeployment.id, buildTransientAuth());
        (onSaved ?? onCreated)(started);
      } catch (startErr) {
        onRefreshed?.();
        setError(startErr instanceof Error ? startErr.message : String(startErr));
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLaunchBusy(false);
    }
  }

  const effectiveEndpointInfo = controllerEndpointForSource(artifactSource);
  const nameEmpty = !name.trim();
  const imageEmpty = !imageRef.trim();
  const imageURLEmpty = imageSource === "http_archive" && !isValidHTTPURL(imageURL);
  const customBaseURLInvalid =
    modelSource === "custom_url" &&
    ((!modelBaseURL.trim() && !modelArchiveURL.trim()) ||
      (Boolean(modelBaseURL.trim()) && !isValidHTTPURL(modelBaseURL)));
  const customArchiveURLInvalid =
    modelSource === "custom_url" && Boolean(modelArchiveURL.trim()) && !isValidHTTPURL(modelArchiveURL);
  const modelRepoNeedsValue =
    modelSource === "registry" ||
    modelSource === "peer" ||
    (modelSource === "custom_url" && Boolean(modelBaseURL.trim()) && !(Boolean(modelArchiveURL.trim()) && baseURLAutoFilled));
  const modelRepoInvalid = modelRepoNeedsValue && !isValidRepoID(modelRepo);
  const localPathInvalid = modelSource === "local_path" && !isAbsolutePosixPath(localPath);

  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-black/40 p-4">
      <div class="flex max-h-[90vh] w-full max-w-3xl flex-col rounded-2xl border border-gray-200 bg-white shadow-xl">
        <div class="flex items-center justify-between border-b border-gray-100 px-6 py-4">
          <h3 class="text-base font-semibold text-gray-900">
            {isEditMode ? t("cluster.distWizardEditTitle") : t("cluster.distWizardTitle")}
          </h3>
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
                  <label class="mb-1 block text-xs font-medium text-gray-700">
                    {t("cluster.distName")} <span class="text-red-500">*</span>
                  </label>
                  <input
                    ref={nameInputRef}
                    type="text"
                    value={name}
                    onInput={e => {
                      setName((e.target as HTMLInputElement).value);
                      if (error) setError("");
                    }}
                    placeholder={t("cluster.distNamePlaceholder")}
                    class={`w-full rounded-lg border px-3 py-2 text-sm focus:outline-none ${
                      nameEmpty
                        ? "border-red-400 bg-red-50/30 focus:border-red-500"
                        : "border-gray-200 focus:border-indigo-500"
                    }`}
                  />
                  {nameEmpty && <p class="mt-1 text-[11px] text-red-600">{t("cluster.distNameRequired")}</p>}
                </div>
                <div>
                  <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distEngine")}</label>
                  <select
                    value={engine}
                    onChange={e => {
                      const val = (e.target as HTMLSelectElement).value as "vllm" | "sglang";
                      setEngine(val);
                      if (!imageTouched) {
                        setImageRef(resolveDefaultEngineImage(val, historicalImages));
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
                    const hasRDMA = Boolean(
                      node.status?.capabilities?.network?.rdma_verbs_available &&
                        (node.status?.capabilities?.network?.roce_available ||
                          node.status?.capabilities?.network?.infiniband_available),
                    );
                    const unauthorizedLAN =
                      capable &&
                      !node.local &&
                      view.mode !== "gateway" &&
                      node.status?.managed_by !== view.node.uuid;
                    return (
                      <label
                        key={node.uuid}
                        class={`flex items-center justify-between gap-2 rounded-xl border px-3.5 py-2.5 text-xs ${
                          capable || checked
                            ? checked
                              ? "border-indigo-300 bg-indigo-50/40 cursor-pointer"
                              : "border-gray-200 hover:bg-gray-50 cursor-pointer"
                            : "border-gray-100 bg-gray-50 text-gray-400 cursor-not-allowed"
                        }`}
                      >
                        <div class="flex items-center gap-2.5">
                          <input
                            type="checkbox"
                            disabled={!capable && !checked}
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
              <div class="rounded-xl border border-gray-200 bg-gray-50/40 p-4">
                <div class="mb-3 text-xs font-semibold text-gray-900">{t("cluster.distImageSection")}</div>
                <div class="grid gap-4 sm:grid-cols-2">
                  <div class="sm:col-span-2">
                    <label class="mb-1 block text-xs font-medium text-gray-700">
                      {t("cluster.distImageRef")} <span class="text-red-500">*</span>
                    </label>
                    <input
                      ref={imageInputRef}
                      type="text"
                      list="csglite-dist-engine-images"
                      value={imageRef}
                      placeholder={engine === "sglang" ? DEFAULT_SGLANG_IMAGE : DEFAULT_VLLM_IMAGE}
                      onInput={e => {
                        setImageTouched(true);
                        setImageRef((e.target as HTMLInputElement).value);
                        if (error) setError("");
                      }}
                      class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs focus:outline-none ${
                        imageEmpty
                          ? "border-red-400 bg-red-50/30 focus:border-red-500"
                          : "border-gray-200 focus:border-indigo-500"
                      }`}
                    />
                    <datalist id="csglite-dist-engine-images">
                      {quickImageSuggestions.map(ref => (
                        <option key={ref} value={ref} />
                      ))}
                    </datalist>
                    {imageEmpty && <p class="mt-1 text-[11px] text-red-600">{t("cluster.distImageRequired")}</p>}
                    <div class="mt-1.5 flex flex-wrap items-center gap-1.5 text-[11px] text-gray-500">
                      <span>{t("cluster.distImageQuickFill")}</span>
                      {quickImageSuggestions.map(ref => (
                        <button
                          key={ref}
                          type="button"
                          onClick={() => {
                            setImageTouched(true);
                            setImageRef(ref);
                            if (error) setError("");
                          }}
                          class={`rounded-md border px-2 py-0.5 font-mono text-[10px] transition ${
                            imageRef.trim() === ref
                              ? "border-indigo-300 bg-indigo-50 text-indigo-700"
                              : "border-gray-200 bg-white text-gray-600 hover:bg-gray-100"
                          }`}
                        >
                          {ref}
                        </button>
                      ))}
                    </div>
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
                      class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm"
                    >
                      <option value="registry">{t("cluster.distImageSourceRegistry")}</option>
                      <option value="http_archive">{t("cluster.distImageSourceArchive")}</option>
                      <option value="peer">{t("cluster.distImageSourcePeer")}</option>
                      <option value="local">{t("cluster.distImageSourceLocal")}</option>
                    </select>
                  </div>
                  <div>
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distPullPolicy")}</label>
                    <select
                      value={imageSource === "local" ? "never" : pullPolicy}
                      disabled={imageSource === "local"}
                      onChange={e => setPullPolicy((e.target as HTMLSelectElement).value as typeof pullPolicy)}
                      class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm disabled:bg-gray-100 disabled:text-gray-500"
                    >
                      <option value="if_not_present">if_not_present</option>
                      <option value="always">always</option>
                      <option value="never">never</option>
                    </select>
                  </div>
                  {imageSource === "http_archive" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">
                        {t("cluster.distImageURL")} <span class="text-red-500">*</span>
                      </label>
                      <input
                        ref={imageURLInputRef}
                        type="text"
                        value={imageURL}
                        onInput={e => {
                          setImageURL((e.target as HTMLInputElement).value);
                          if (error) setError("");
                        }}
                        placeholder="http://10.0.0.10/images/vllm.tar.gz"
                        class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs ${
                          imageURLEmpty ? "border-red-400 bg-red-50/30" : "border-gray-200"
                        }`}
                      />
                      {imageURLEmpty && <p class="mt-1 text-[11px] text-red-600">{t("cluster.distImageURLRequired")}</p>}
                    </div>
                  )}
                  {imageSource === "peer" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distImageSourceNode")}</label>
                      <select
                        value={imageSourceNode}
                        onChange={e => setImageSourceNode((e.target as HTMLSelectElement).value)}
                        class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm"
                      >
                        <option value="">{t("cluster.distImageAutoNode")}</option>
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
                          placeholder={t("cluster.distRegistryUserPlaceholder")}
                          class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-xs"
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
                          placeholder={t("cluster.distTokenInMemoryPlaceholder")}
                          class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-xs"
                        />
                      </div>
                    </>
                  )}
                </div>
              </div>

              <div class="rounded-xl border border-gray-200 bg-gray-50/40 p-4">
                <div class="mb-3 text-xs font-semibold text-gray-900">{t("cluster.distModelSection")}</div>
                <div class="grid gap-4 sm:grid-cols-2">
                  <div>
                    <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelSource")}</label>
                    <select
                      value={modelSource}
                      onChange={e => {
                        const next = (e.target as HTMLSelectElement).value as typeof modelSource;
                        setModelSource(next);
                        if (next === "custom_url" && !modelBaseURL.trim() && !modelArchiveURL.trim()) {
                          setModelBaseURL(defaultCustomBaseURLForSource(artifactSource));
                          setBaseURLAutoFilled(true);
                        }
                      }}
                      class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm"
                    >
                      <option value="registry">{t("cluster.distModelSourceRegistry")}</option>
                      <option value="custom_url">{t("cluster.distModelSourceCustomURL")}</option>
                      <option value="peer">{t("cluster.distModelSourcePeer")}</option>
                      <option value="local_path">{t("cluster.distModelSourceLocalPath")}</option>
                    </select>
                  </div>
                  {modelSource !== "local_path" && (
                    <div>
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelRegistry")}</label>
                      <select
                        value={artifactSource}
                        onChange={e => {
                          const nextSrc = (e.target as HTMLSelectElement).value;
                          setArtifactSource(nextSrc);
                          if (modelSource === "custom_url" && (!modelBaseURL.trim() || baseURLAutoFilled) && !modelArchiveURL.trim()) {
                            setModelBaseURL(defaultCustomBaseURLForSource(nextSrc));
                            setBaseURLAutoFilled(true);
                          }
                        }}
                        class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm"
                      >
                        <option value="opencsg">OpenCSG</option>
                        <option value="huggingface">HuggingFace</option>
                        <option value="modelscope">ModelScope</option>
                      </select>
                    </div>
                  )}
                  {modelSource === "registry" && (
                    <div class="sm:col-span-2 -mt-2 rounded-lg border border-indigo-100 bg-indigo-50/50 px-3 py-1.5 text-[11px] text-indigo-800">
                      {t(
                        "cluster.distModelEffectiveEndpoint",
                        effectiveEndpointInfo.isAutoHF
                          ? t("cluster.distModelAutoEndpoint")
                          : effectiveEndpointInfo.effective,
                      )}
                    </div>
                  )}
                  {modelSource !== "local_path" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">
                        {t("cluster.distModelRepo")}
                        {modelRepoNeedsValue && <span class="text-red-500"> *</span>}
                      </label>
                      <input
                        ref={modelRepoInputRef}
                        type="text"
                        list="csglite-cluster-existing-models"
                        value={modelRepo}
                        onInput={e => {
                          setModelRepo((e.target as HTMLInputElement).value);
                          if (error) setError("");
                        }}
                        placeholder={DEFAULT_MODEL_REPO}
                        class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs focus:outline-none ${
                          modelRepoInvalid
                            ? "border-red-400 bg-red-50/30 focus:border-red-500"
                            : "border-gray-200 focus:border-indigo-500"
                        }`}
                      />
                      {modelRepoInvalid && <p class="mt-1 text-[11px] text-red-600">{t("cluster.distModelRepoRequired")}</p>}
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
                          ref={modelBaseURLInputRef}
                          type="text"
                          value={modelBaseURL}
                          onInput={e => {
                            setBaseURLAutoFilled(false);
                            setModelBaseURL((e.target as HTMLInputElement).value);
                            if (error) setError("");
                          }}
                          placeholder={DEFAULT_OPENCSG_URL}
                          class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs ${
                            customBaseURLInvalid ? "border-red-400 bg-red-50/30" : "border-gray-200"
                          }`}
                        />
                        {customBaseURLInvalid && (
                          <p class="mt-1 text-[11px] text-red-600">
                            {modelBaseURL.trim() ? t("cluster.distInvalidHTTPURL") : t("cluster.distCustomURLRequired")}
                          </p>
                        )}
                      </div>
                      <div>
                        <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelArchiveURL")}</label>
                        <input
                          ref={modelArchiveURLInputRef}
                          type="text"
                          value={modelArchiveURL}
                          onInput={e => {
                            const val = (e.target as HTMLInputElement).value;
                            setModelArchiveURL(val);
                            if (val.trim() && baseURLAutoFilled) {
                              setModelBaseURL("");
                              setBaseURLAutoFilled(false);
                            }
                            if (error) setError("");
                          }}
                          placeholder="http://10.0.0.10/model.tar.gz"
                          class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs ${
                            customArchiveURLInvalid ? "border-red-400 bg-red-50/30" : "border-gray-200"
                          }`}
                        />
                        {customArchiveURLInvalid && (
                          <p class="mt-1 text-[11px] text-red-600">{t("cluster.distInvalidHTTPURL")}</p>
                        )}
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
                        placeholder={t("cluster.distModelTokenPlaceholder")}
                        class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-xs"
                      />
                    </div>
                  )}
                  {modelSource === "peer" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">{t("cluster.distModelSourceNode")}</label>
                      <select
                        value={modelSourceNode}
                        onChange={e => setModelSourceNode((e.target as HTMLSelectElement).value)}
                        class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm"
                      >
                        <option value="">{t("cluster.distModelAutoNode")}</option>
                        {view.members.map(n => (
                          <option key={n.uuid} value={n.uuid}>{n.name || n.uuid}</option>
                        ))}
                      </select>
                    </div>
                  )}
                  {modelSource === "local_path" && (
                    <div class="sm:col-span-2">
                      <label class="mb-1 block text-xs font-medium text-gray-700">
                        {t("cluster.distLocalPath")} <span class="text-red-500">*</span>
                      </label>
                      <input
                        ref={localPathInputRef}
                        type="text"
                        value={localPath}
                        onInput={e => {
                          setLocalPath((e.target as HTMLInputElement).value);
                          if (error) setError("");
                        }}
                        placeholder="/models/Qwen3-8B"
                        class={`w-full rounded-lg border bg-white px-3 py-2 font-mono text-xs ${
                          localPathInvalid ? "border-red-400 bg-red-50/30" : "border-gray-200"
                        }`}
                      />
                      {localPathInvalid && <p class="mt-1 text-[11px] text-red-600">{t("cluster.distLocalPathRequired")}</p>}
                    </div>
                  )}
                </div>
              </div>

              <details
                open={advancedOpen}
                onToggle={e => setAdvancedOpen((e.currentTarget as HTMLDetailsElement).open)}
                class={`rounded-xl border p-3.5 ${
                  hasVRAMAlert ? "border-amber-300 bg-amber-50/40" : "border-gray-100 bg-gray-50/50"
                }`}
              >
                <summary class="flex cursor-pointer items-center justify-between text-xs font-semibold text-gray-700">
                  <span>{t("cluster.distAdvanced")}</span>
                  {hasVRAMAlert && (
                    <span class="rounded-full bg-amber-100 px-2 py-0.5 text-[10px] font-semibold text-amber-800">
                      {t("cluster.distVRAMAlertBadge")}
                    </span>
                  )}
                </summary>
                <div class="mt-3 grid gap-3 sm:grid-cols-2">
                  <div>
                    <label class="mb-1 block text-xs text-gray-600">{t("cluster.distGPUMem")}</label>
                    <input
                      type="text"
                      value={gpuMem}
                      onInput={e => {
                        setGpuMem((e.target as HTMLInputElement).value);
                        if (error) setError("");
                      }}
                      placeholder={
                        vramBottleneck && suggestedGPUUtilCeiling(vramBottleneck.freeRatio) !== null
                          ? suggestedGPUUtilCeiling(vramBottleneck.freeRatio)!.toFixed(2)
                          : (engine === "sglang" ? 0.85 : 0.9).toFixed(2)
                      }
                      class={`w-full rounded-lg border bg-white px-2.5 py-1.5 text-xs focus:outline-none ${
                        !parsedGpuMem.valid
                          ? "border-red-400 bg-red-50/30 focus:border-red-500"
                          : vramExceeded
                          ? "border-amber-400 bg-amber-50/30 focus:border-amber-500"
                          : "border-gray-200 focus:border-indigo-500"
                      }`}
                    />
                    {!parsedGpuMem.valid && (
                      <p class="mt-1 text-[11px] text-red-600">{t("cluster.distGPUMemRangeError")}</p>
                    )}
                    {!parsedGpuMem.provided && !vramExceeded && (
                      <p class="mt-1 text-[11px] text-gray-500">
                        {t("cluster.distVRAMDefaultHint", formatGPUUtil(parsedGpuMem.value))}
                      </p>
                    )}
                    {vramBottleneck && (
                      <div class="mt-1 space-y-0.5 text-[11px]">
                        {(() => {
                          const freeGiB = (vramBottleneck.freeBytes / 1024 ** 3).toFixed(1);
                          const totalGiB = (vramBottleneck.totalBytes / 1024 ** 3).toFixed(1);
                          const pct = (vramBottleneck.freeRatio * 100).toFixed(1);
                          const ceil = suggestedGPUUtilCeiling(vramBottleneck.freeRatio);
                          const valText = formatGPUUtil(parsedGpuMem.value);
                          return (
                            <>
                              <p class="text-gray-500">
                                {ceil !== null
                                  ? t("cluster.distVRAMHeadroom", vramBottleneck.nodeName, freeGiB, totalGiB, pct, ceil.toFixed(2))
                                  : t("cluster.distVRAMHeadroomLow", vramBottleneck.nodeName, freeGiB, totalGiB, pct)}
                              </p>
                              {vramExceeded && (
                                <p class="font-medium text-amber-800">
                                  {parsedGpuMem.provided
                                    ? ceil !== null
                                      ? t("cluster.distVRAMExceeded", valText, vramBottleneck.nodeName, pct, ceil.toFixed(2))
                                      : t("cluster.distVRAMExceededLow", valText, vramBottleneck.nodeName, pct)
                                    : ceil !== null
                                    ? t("cluster.distVRAMDefaultExceeded", valText, vramBottleneck.nodeName, pct, ceil.toFixed(2))
                                    : t("cluster.distVRAMDefaultExceededLow", valText, vramBottleneck.nodeName, pct)}
                                </p>
                              )}
                            </>
                          );
                        })()}
                      </div>
                    )}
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
            ) : isEditMode ? (
              <>
                <button
                  type="button"
                  onClick={() => void handleSaveEdit(false)}
                  disabled={launchBusy || !name.trim() || selectedNodeUUIDs.length === 0}
                  class="rounded-lg border border-indigo-200 bg-indigo-50 px-4 py-1.5 text-xs font-medium text-indigo-700 hover:bg-indigo-100 disabled:opacity-50"
                >
                  {launchBusy ? t("cluster.distSaving") : t("cluster.distSaveChanges")}
                </button>
                <button
                  type="button"
                  onClick={() => void handleSaveEdit(true)}
                  disabled={launchBusy || !name.trim() || selectedNodeUUIDs.length === 0}
                  class="rounded-lg bg-emerald-600 px-4 py-1.5 text-xs font-medium text-white hover:bg-emerald-700 disabled:opacity-50"
                >
                  {launchBusy ? t("cluster.distLaunching") : t("cluster.distSaveAndStart")}
                </button>
              </>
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
