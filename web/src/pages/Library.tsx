import { useEffect, useRef } from "preact/hooks";
import { signal } from "@preact/signals";
import { deleteModel, getModelConfig, getModelManifest, getPs, loadModel, searchLocalModels, setModelConfig, stopModel, uploadLocalModel } from "../api/client";
import type { ArtifactSource, LoadModelOptions, LocalModelUploadFile, ModelConfigResponse, ModelFileEntry, ModelInfo, RunningModel } from "../api/client";
import { locale, t } from "../i18n";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { useLocalDeployments } from "../components/LocalDeploymentModels";
import { DownloadProgressCell } from "../components/DownloadProgressPanel";
import { ApiInfoDialog } from "../components/ApiInfoDialog";
import { Pagination, DEFAULT_PAGE_SIZE, clampPage, paginate } from "../components/Pagination";
import type { PageSize } from "../components/Pagination";
import { isImageModel as isImageGenerationModel, isEmbeddingModel, isASRModel, isTTSModel, modelRuntimeKind, modelContextWindowApplies as numCtxApplies } from "../utils/modelRuntime";
import { ContextWindowField } from "../components/ContextWindowField";
import { formatLoadStep } from "../utils/loadSteps";
import { getDownloadTask, getDownloadTasks, clearDownloadTask, pauseDownload, startDownload, compareDownloadTasks, downloadRowTime, downloadCompletionVersion } from "../downloads";
import type { DownloadTask } from "../downloads";
import { deploymentLibraryRows, mergeDeploymentLibraryRows } from "../libraryDeployments";
import type { LibraryModelRow } from "../libraryDeployments";
import { deploymentPhaseKey } from "../deploymentModels";
import { downloadRowOriginKey, modelOriginKey } from "../artifactOrigin";
import { displayLocalModelID } from "../modelIds";
import { formatTableDateTime } from "../utils/tableDateTime";
import { SGLANG_DTYPE_OPTIONS, isSGLangCompatibleDType, persistedDTypeForBackend, sanitizeLoadOptionsForBackend } from "../modelRunOptions";

type FormatFilter = "all" | "gguf" | "safetensors";
type RunModelParams = {
  backend: string;
  numCtx: string;
  numParallel: string;
  nGpuLayers: string;
  cacheTypeK: string;
  cacheTypeV: string;
  dtype: string;
  keepAlive: string;
  specType: string;
  specNgram: string;
  specDraftModel: string;
  specDraftNMax: string;
  specDraftPMin: string;
};
type ModelTableRow = LibraryModelRow;
type UploadMode = "archive" | "directory" | "files";

const RUN_PARAMS_STORAGE_KEY = "csghub-lite-run-params";
const CACHE_TYPE_OPTIONS = ["f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"];
const DTYPE_OPTIONS = ["f32", "f16", "bf16", "q8_0", "tq1_0", "tq2_0", "auto"];
const GGUF_QUANT_RANKS: Record<string, number> = {
  f32: 1000,
  bf16: 990,
  f16: 980,
  fp16: 980,
  q8_0: 920,
  q8_1: 915,
  q6_k: 880,
  q5_k_m: 860,
  q5_k_s: 855,
  q5_k: 850,
  q5_1: 840,
  q5_0: 835,
  q4_k_m: 800,
  q4_k_s: 795,
  q4_k: 790,
  q4_1: 785,
  q4_0: 780,
  q3_k_l: 750,
  q3_k_m: 745,
  q3_k_s: 740,
  q3_k_xl: 738,
  q3_k: 735,
  q2_k: 700,
  tq2_0: 680,
  tq1_0: 670,
  iq4_nl: 650,
  iq4_xs: 640,
  iq3_m: 620,
  iq3_s: 610,
  iq3_xs: 600,
  iq3_xxs: 590,
  iq2_m: 570,
  iq2_xs: 560,
  iq2_xxs: 550,
  iq1_m: 520,
  iq1_s: 510,
};

const allModels = signal<ModelInfo[]>([]);
const runningModels = signal<RunningModel[]>([]);
const searchQuery = signal("");
const formatFilter = signal<FormatFilter>("all");
const sortField = signal<"name" | "size" | "modified_at">("modified_at");
const sortAsc = signal(false);
const currentPage = signal(1);
const pageSize = signal<PageSize>(DEFAULT_PAGE_SIZE);
const modelsLoading = signal(false);
const loadingRun = signal<string>("");
const stoppingModel = signal<string>("");
type LoadStepProgress = { step?: string; status?: string; current?: number; total?: number };
const loadProgress = signal<LoadStepProgress | null>(null);
const libraryError = signal<string>("");
type PendingDelete = { name: string; id?: string; displayName: string; task?: DownloadTask; downloadOnly: boolean };
const pendingDelete = signal<PendingDelete | null>(null);
const deleteBusy = signal(false);
const runDialogModel = signal<ModelInfo | null>(null);
const apiDialogModel = signal<ModelInfo | null>(null);
const runDialogError = signal<string>("");
const runDialogGGUFQuants = signal<string[]>([]);
const runDialogQuantsLoading = signal(false);
const runParams = signal<RunModelParams>(loadSavedRunParams());
const runDialogModelConfig = signal<ModelConfigResponse | null>(null);
// The dialog's per-model fields are blank until this fetch lands, so Run stays
// disabled while it is in flight rather than saving the blanks.
const runDialogConfigLoading = signal(false);
const uploadDialogOpen = signal(false);
const uploadModelID = signal("");
const uploadMode = signal<UploadMode>("files");
const uploadFiles = signal<LocalModelUploadFile[]>([]);
const uploadOverwrite = signal(false);
const uploadProgress = signal(0);
const uploadError = signal("");
const uploadBusy = signal(false);

let loadModelsRequestID = 0;

function defaultRunParams(): RunModelParams {
  return {
    backend: "",
    numCtx: "",
    numParallel: "",
    nGpuLayers: "",
    cacheTypeK: "",
    cacheTypeV: "",
    dtype: "",
    keepAlive: "",
    specType: "",
    specNgram: "",
    specDraftModel: "",
    specDraftNMax: "",
    specDraftPMin: "",
  };
}

function normalizeRunParams(raw: any): RunModelParams {
  const defaults = defaultRunParams();
  return {
    backend: String(raw?.backend ?? defaults.backend),
    numCtx: String(raw?.numCtx ?? raw?.num_ctx ?? defaults.numCtx),
    numParallel: String(raw?.numParallel ?? raw?.num_parallel ?? defaults.numParallel),
    nGpuLayers: String(raw?.nGpuLayers ?? raw?.n_gpu_layers ?? defaults.nGpuLayers),
    cacheTypeK: String(raw?.cacheTypeK ?? raw?.cache_type_k ?? defaults.cacheTypeK),
    cacheTypeV: String(raw?.cacheTypeV ?? raw?.cache_type_v ?? defaults.cacheTypeV),
    dtype: String(raw?.dtype ?? defaults.dtype),
    keepAlive: String(raw?.keepAlive ?? raw?.keep_alive ?? defaults.keepAlive),
    specType: String(raw?.specType ?? defaults.specType),
    specNgram: String(raw?.specNgram ?? defaults.specNgram),
    specDraftModel: String(raw?.specDraftModel ?? defaults.specDraftModel),
    specDraftNMax: String(raw?.specDraftNMax ?? defaults.specDraftNMax),
    specDraftPMin: String(raw?.specDraftPMin ?? defaults.specDraftPMin),
  };
}

function loadSavedRunParams(): RunModelParams {
  try {
    return normalizeRunParams(JSON.parse(localStorage.getItem(RUN_PARAMS_STORAGE_KEY) || "{}"));
  } catch {
    return defaultRunParams();
  }
}

function saveRunParams(params: RunModelParams) {
  try {
    // numCtx, numParallel, dtype and keepAlive are persisted per model through
    // /api/models/{model}/config, so they must not also be remembered
    // browser-wide for every other model.
    const {
      backend: _perModelBackend,
      numCtx: _perModelCtx,
      numParallel: _perModelParallel,
      dtype: _perModelDType,
      keepAlive: _perModelKeepAlive,
      ...shared
    } = params;
    localStorage.setItem(RUN_PARAMS_STORAGE_KEY, JSON.stringify(shared));
  } catch {
    /* ignore localStorage failures */
  }
}

function optionalText(value: string): string | undefined {
  const trimmed = value.trim();
  return trimmed ? trimmed : undefined;
}

function optionalInt(value: string, label: string, min: number): number | undefined {
  const trimmed = value.trim();
  if (!trimmed) return undefined;
  const parsed = Number(trimmed);
  if (!Number.isInteger(parsed)) {
    throw new Error(t("lib.runParamInteger", label));
  }
  if (parsed < min) {
    throw new Error(t("lib.runParamMin", label, min));
  }
  return parsed;
}

function optionalFloat(value: string, label: string, min: number, max: number): number | undefined {
  const trimmed = value.trim();
  if (!trimmed) return undefined;
  const parsed = Number(trimmed);
  if (!Number.isFinite(parsed) || parsed < min || parsed > max) {
    throw new Error(t("lib.runParamRange", label, min, max));
  }
  return parsed;
}

function buildLoadOptions(params: RunModelParams): LoadModelOptions {
  const types = params.specType ? [params.specType] : [];
  if (params.specNgram === "true" && !types.includes("ngram-mod")) {
    types.push("ngram-mod");
  }
  const usesDraft = params.specType.startsWith("draft-");
  const usesExternalDraft = usesDraft && params.specType !== "draft-mtp";
  const speculative = types.length > 0 ? {
    types,
    draft_model: usesExternalDraft ? optionalText(params.specDraftModel) : undefined,
    draft_n_max: usesDraft ? optionalInt(params.specDraftNMax, t("lib.runParamSpecDraftNMax"), 1) : undefined,
    draft_p_min: usesDraft ? optionalFloat(params.specDraftPMin, t("lib.runParamSpecDraftPMin"), 0, 1) : undefined,
  } : undefined;
  return {
    num_ctx: optionalInt(params.numCtx, t("lib.runParamNumCtx"), 1024),
    num_parallel: optionalInt(params.numParallel, t("lib.runParamNumParallel"), 1),
    n_gpu_layers: optionalInt(params.nGpuLayers, t("lib.runParamNGPULayers"), 0),
    cache_type_k: optionalText(params.cacheTypeK),
    cache_type_v: optionalText(params.cacheTypeV),
    dtype: optionalText(params.dtype),
    keep_alive: optionalText(params.keepAlive),
    speculative,
  };
}

function isVisionModel(model: Pick<ModelInfo, "pipeline_tag" | "input_modalities">): boolean {
  const tag = (model.pipeline_tag || "").toLowerCase();
  return tag === "image-text-to-text" || Boolean(model.input_modalities?.includes("image"));
}

function buildLoadOptionsForModel(model: ModelInfo, params: RunModelParams): LoadModelOptions {
	// These run in their own Python runtime, which takes none of the llama.cpp
	// load options; only how long to keep the model resident applies.
	if (!numCtxApplies(model)) {
		return {
			keep_alive: optionalText(params.keepAlive),
		};
	}
	if (isEmbeddingModel(model)) {
		return {
			num_ctx: optionalInt(params.numCtx, t("lib.runParamNumCtx"), 1024),
			// The dialog shows the slot count for these too, and llama.cpp serves
			// them with it: dropping it here would clear the saved value on save.
			num_parallel: optionalInt(params.numParallel, t("lib.runParamNumParallel"), 1),
			n_gpu_layers: optionalInt(params.nGpuLayers, t("lib.runParamNGPULayers"), 0),
			dtype: optionalText(params.dtype),
			keep_alive: optionalText(params.keepAlive),
		};
	}
	return buildLoadOptions(params);
}

function collectGGUFQuantOptions(files: ModelFileEntry[]): string[] {
  const found = new Set<string>();
  for (const file of files) {
    const path = String(file.path || "");
    const name = path.split(/[\\/]/).pop() || path;
    const lowerName = name.toLowerCase();
    if (!lowerName.endsWith(".gguf") || lowerName.includes("mmproj")) {
      continue;
    }
    const label = ggufQuantLabelFromPath(path);
    if (label) {
      found.add(label);
    }
  }
  return [...found].sort((a, b) => {
    const ar = GGUF_QUANT_RANKS[a.toLowerCase()] ?? -1;
    const br = GGUF_QUANT_RANKS[b.toLowerCase()] ?? -1;
    if (ar !== br) return br - ar;
    return a.localeCompare(b);
  });
}

function ggufQuantLabelFromPath(path: string): string {
  const normalized = path.replace(/\\/g, "/").trim();
  if (!normalized) return "";
  const parts = normalized.split("/").filter(Boolean);
  const filename = parts[parts.length - 1] || "";
  const fromName = ggufQuantLabelFromFilename(filename);
  if (fromName) return fromName;
  let best = "";
  let bestRank = -1;
  for (const part of parts.slice(0, -1)) {
    const key = part.trim().toLowerCase();
    const rank = GGUF_QUANT_RANKS[key];
    if (rank !== undefined && rank > bestRank) {
      best = key.toUpperCase();
      bestRank = rank;
    }
  }
  return best;
}

function ggufQuantLabelFromFilename(filename: string): string {
  const lower = filename.toLowerCase();
  if (!lower.endsWith(".gguf")) return "";
  // Normalize dot separators (e.g. Model.Q5_K_M.gguf) so the hyphen-based
  // tokenizer below can find the quant label (issue #75).
  const stem = lower.slice(0, -".gguf".length).replace(/-\d+-of-\d+$/, "").replace(/\./g, "-");
  const tokens = stem.split("-");
  for (let n = 3; n >= 1; n--) {
    if (tokens.length < n) continue;
    const key = tokens.slice(tokens.length - n).join("_");
    if (GGUF_QUANT_RANKS[key] !== undefined) {
      return key.toUpperCase();
    }
  }
  return "";
}

function loadingLabelForModel(model: ModelInfo): string {
  // Live SSE progress for the model launched from this page (issue #73:
  // surface the actual conversion step instead of a generic "Converting...").
  if (loadingRun.value === model.name && loadProgress.value) {
    const p = loadProgress.value;
    const label = p.step ? formatLoadStep(p.step, p.current, p.total) : p.status || "";
    if (label) return label;
  }
  // Load started elsewhere (or page reloaded): use the step reported by /api/ps.
  const running = runningModels.value.find((m) => m.name === model.name);
  if (running?.step) {
    const label = formatLoadStep(running.step, running.step_current, running.step_total);
    if (label) return label;
  }
  if (isImageGenerationModel(model)) return t("lib.loadingImageRuntime");
  if (isASRModel(model)) return t("lib.loadingASRRuntime");
  if (model.format !== "gguf") return t("lib.converting");
  return t("lib.loadingModel");
}

// Sort the combined rows (local models plus download-only task rows) so that
// toggling a header also reorders in-progress downloads (issue #67).
function sortModelRows(rows: ModelTableRow[]): ModelTableRow[] {
  const field = sortField.value;
  const asc = sortAsc.value;
  return [...rows].sort((a, b) => {
    let cmp = 0;
    if (field === "name") {
      cmp = displayLocalModelID(a.model).localeCompare(displayLocalModelID(b.model));
    } else if (field === "size") {
      cmp = (a.model.size || 0) - (b.model.size || 0);
    } else {
      const at = new Date(a.model.modified_at).getTime() || 0;
      const bt = new Date(b.model.modified_at).getTime() || 0;
      cmp = at - bt;
    }
    if (cmp === 0) cmp = displayLocalModelID(a.model).localeCompare(displayLocalModelID(b.model));
    return asc ? cmp : -cmp;
  });
}

function isCloudModel(model: Pick<ModelInfo, "source">): boolean {
  return model.source === "cloud";
}

function modelDetailHref(modelID: string): string {
  return `/library/detail/${encodeURIComponent(modelID)}`;
}

function modelIDBasename(modelID: string): string {
  const parts = modelID.trim().split("/").filter(Boolean);
  return parts[parts.length - 1] || modelID.trim();
}

function artifactSourceForModel(model: Pick<ModelInfo, "artifact_source">): ArtifactSource {
  if (model.artifact_source === "huggingface" || model.artifact_source === "modelscope") {
    return model.artifact_source;
  }
  return "opencsg";
}

function localModelMatchesDownloadTask(
  model: Pick<ModelInfo, "name" | "model" | "artifact_source" | "repository">,
  task: DownloadTask,
): boolean {
  const taskName = task.name.trim();
  if (!taskName) return false;
  if (artifactSourceForModel(model) !== (task.artifactSource || "opencsg")) return false;
  return model.repository === taskName || model.name === taskName || model.model === taskName || model.name === modelIDBasename(taskName);
}

function modelRows(models: ModelInfo[]): ModelTableRow[] {
  const rows = models.map((model) => ({
    model,
    task: getDownloadTask("model", model.repository || model.name, {
      artifactSource: artifactSourceForModel(model),
      revision: model.requested_revision,
    }),
    downloadOnly: false,
  }));
  const downloadTasks = [...getDownloadTasks("model")].sort(compareDownloadTasks);
  for (const task of downloadTasks) {
    if (models.some((model) => localModelMatchesDownloadTask(model, task))) continue;
    rows.push({
      model: {
        name: task.name,
        model: task.name,
        size: task.totalBytes || task.completedBytes,
        format: "",
        modified_at: downloadRowTime(task),
        origin: "marketplace",
        artifact_source: task.artifactSource || "opencsg",
        repository: task.name,
      },
      task,
      downloadOnly: true,
    });
  }
  return rows;
}

function uploadPathForFile(file: File): string {
  return ((file as any).webkitRelativePath || file.name || "").replace(/\\/g, "/");
}

function isArchivePath(path: string): boolean {
  const lower = path.toLowerCase();
  return lower.endsWith(".zip") || lower.endsWith(".tar") || lower.endsWith(".tar.gz") || lower.endsWith(".tgz");
}

function deriveUploadModelID(path: string): string {
  const base = (path.split("/").filter(Boolean).pop() || "uploaded-model")
    .replace(/\.(tar\.gz|tgz|zip|tar|gguf|safetensors|bin)$/i, "")
    .replace(/[^A-Za-z0-9._-]+/g, "-")
    .replace(/^[-._]+|[-._]+$/g, "");
  return `local/${base || "uploaded-model"}`;
}

function deriveUploadModelIDFromSelection(files: LocalModelUploadFile[], mode: UploadMode): string {
  if (mode === "directory") {
    const roots = files
      .map((item) => (item.path || item.file.name || "").replace(/\\/g, "/").split("/").filter(Boolean)[0])
      .filter(Boolean);
    if (roots.length > 0 && roots.every((root) => root === roots[0])) {
      return deriveUploadModelID(roots[0]);
    }
  }
  return deriveUploadModelID(files[0]?.path || files[0]?.file.name || "");
}

function setUploadSelection(files: LocalModelUploadFile[], mode: UploadMode) {
  uploadFiles.value = files;
  uploadMode.value = mode;
  uploadProgress.value = 0;
  uploadError.value = "";
  if (!uploadModelID.value.trim() && files.length > 0) {
    uploadModelID.value = deriveUploadModelIDFromSelection(files, mode);
  }
}

function filesFromInput(list: FileList | null): LocalModelUploadFile[] {
  return Array.from(list || []).map((file) => ({
    file,
    path: uploadPathForFile(file),
  }));
}

async function filesFromDrop(event: DragEvent): Promise<LocalModelUploadFile[]> {
  const items = Array.from(event.dataTransfer?.items || []);
  const entries = items
    .map((item: any) => (typeof item.webkitGetAsEntry === "function" ? item.webkitGetAsEntry() : null))
    .filter(Boolean);
  if (entries.length === 0) {
    return filesFromInput(event.dataTransfer?.files || null);
  }
  const result: LocalModelUploadFile[] = [];
  for (const entry of entries) {
    result.push(...(await filesFromEntry(entry, "")));
  }
  return result;
}

function filesFromEntry(entry: any, parentPath: string): Promise<LocalModelUploadFile[]> {
  const entryPath = parentPath ? `${parentPath}/${entry.name}` : entry.name;
  if (entry.isFile) {
    return new Promise((resolve, reject) => {
      entry.file(
        (file: File) => resolve([{ file, path: entryPath }]),
        (err: any) => reject(err)
      );
    });
  }
  if (!entry.isDirectory) return Promise.resolve([]);
  const reader = entry.createReader();
  const entries: any[] = [];
  return new Promise((resolve, reject) => {
    const readBatch = () => {
      reader.readEntries(
        async (batch: any[]) => {
          if (!batch.length) {
            try {
              const files: LocalModelUploadFile[] = [];
              for (const child of entries) {
                files.push(...(await filesFromEntry(child, entryPath)));
              }
              resolve(files);
            } catch (err) {
              reject(err);
            }
            return;
          }
          entries.push(...batch);
          readBatch();
        },
        (err: any) => reject(err)
      );
    };
    readBatch();
  });
}

async function loadModels() {
  const requestID = ++loadModelsRequestID;
  modelsLoading.value = true;
  libraryError.value = "";

  try {
    const models: ModelInfo[] = [];
    let offset = 0;
    const limit = 100;

    for (;;) {
      const resp = await searchLocalModels({
        q: searchQuery.value,
        format: formatFilter.value === "all" ? undefined : formatFilter.value,
        limit,
        offset,
      });

      models.push(...(resp.models || []).filter((model) => !isCloudModel(model)));

      if (!resp.has_more || !resp.models?.length) {
        break;
      }
      offset += resp.models.length;
    }

    if (requestID !== loadModelsRequestID) return;
    allModels.value = models;
  } catch (e: any) {
    if (requestID !== loadModelsRequestID) return;
    allModels.value = [];
    libraryError.value = e?.message || t("lib.failedLoadModels");
  } finally {
    if (requestID === loadModelsRequestID) {
      modelsLoading.value = false;
    }
  }
}

function loadRunningModels() {
  getPs().then((models) => (runningModels.value = models)).catch(() => {});
}

export function Library() {
  void locale.value;
  const managed = useLocalDeployments();
  const hasManaged = useRef(false);
  hasManaged.current = managed.tasks.length > 0;
  const fileInputRef = useRef<HTMLInputElement>(null);
  const folderInputRef = useRef<HTMLInputElement>(null);

  useEffect(() => {
    loadRunningModels();
    // Poll /api/ps while a model is loading so the current conversion step
    // stays visible even after a page reload (issue #73).
    const interval = window.setInterval(() => {
      if (hasManaged.current || loadingRun.value || runningModels.value.some((m) => m.status === "loading")) {
        loadRunningModels();
      }
    }, 3000);
    return () => window.clearInterval(interval);
  }, []);

  // Receipts announce when a downloaded/converted artifact becomes available
  // in the normal library. Refresh its real metadata once per phase change.
  const deploymentPhases = managed.tasks.map(d => `${d.id}:${d.status.phase}`).join("|");
  useEffect(() => { void loadModels(); }, [deploymentPhases]);

  useEffect(() => {
    if (downloadCompletionVersion.value > 0) void loadModels();
  }, [downloadCompletionVersion.value]);

  useEffect(() => {
    currentPage.value = 1;
    const timeout = window.setTimeout(() => {
      void loadModels();
    }, searchQuery.value.trim() ? 250 : 0);
    return () => window.clearTimeout(timeout);
  }, [searchQuery.value, formatFilter.value]);

  const requestDelete = (name: string, id: string | undefined, displayName: string, task?: DownloadTask, downloadOnly = false) => {
    pendingDelete.value = { name, id, displayName, task, downloadOnly };
  };

  const confirmDelete = async () => {
    const pending = pendingDelete.value;
    if (!pending || deleteBusy.value) return;
    deleteBusy.value = true;
    try {
      if (pending.downloadOnly && pending.task) {
        await clearDownloadTask(pending.task);
        await loadModels();
        return;
      }
      await deleteModel(pending.name, pending.id);
      for (const task of getDownloadTasks("model")) {
        const sourceQualifiedTaskName = task.artifactSource && task.artifactSource !== "opencsg"
          ? `${task.artifactSource}/${task.name}`
          : task.name;
        if (task.name === pending.name || sourceQualifiedTaskName === pending.name) {
          await clearDownloadTask(task);
        }
      }
      await loadModels();
      loadRunningModels();
    } catch (e: any) {
      libraryError.value = e?.message || t("lib.failedDelete");
    } finally {
      deleteBusy.value = false;
      pendingDelete.value = null;
    }
  };

  const handleRun = async (name: string, options: LoadModelOptions) => {
    loadingRun.value = name;
    loadProgress.value = null;
    libraryError.value = "";
    try {
      await loadModel(name, (p) => {
        if (p.step || p.status) {
          loadProgress.value = { step: p.step, status: p.status, current: p.current, total: p.total };
        }
      }, options);
      await loadModels();
      loadRunningModels();
    } catch (e: any) {
      libraryError.value = e?.message || t("lib.failedLoad");
    }
    loadingRun.value = "";
    loadProgress.value = null;
  };

  const handleStop = async (name: string) => {
    stoppingModel.value = name;
    libraryError.value = "";
    try {
      await stopModel(name);
      runningModels.value = runningModels.value.filter((model) => model.name !== name);
    } catch (e: any) {
      libraryError.value = e?.message || t("lib.failedStop");
    } finally {
      if (stoppingModel.value === name) stoppingModel.value = "";
    }
  };

  const openUploadDialog = () => {
    if (uploadBusy.value) return;
    uploadDialogOpen.value = true;
    uploadError.value = "";
    uploadProgress.value = 0;
  };

  const closeUploadDialog = () => {
    if (uploadBusy.value) return;
    uploadDialogOpen.value = false;
    uploadFiles.value = [];
    uploadError.value = "";
    uploadProgress.value = 0;
  };

  const selectUploadFiles = (files: LocalModelUploadFile[], fallbackMode: UploadMode) => {
    const mode = files.length === 1 && isArchivePath(files[0].path || files[0].file.name) ? "archive" : fallbackMode;
    setUploadSelection(files, mode);
  };

  const submitUpload = async () => {
    if (uploadBusy.value || uploadFiles.value.length === 0) return;
    uploadBusy.value = true;
    uploadError.value = "";
    uploadProgress.value = 0;
    try {
      await uploadLocalModel(
        {
          model: uploadModelID.value.trim(),
          mode: uploadMode.value,
          overwrite: uploadOverwrite.value,
          files: uploadFiles.value,
        },
        (percent) => (uploadProgress.value = percent)
      );
      uploadDialogOpen.value = false;
      uploadFiles.value = [];
      uploadProgress.value = 0;
      await loadModels();
    } catch (e: any) {
      uploadError.value = e?.message || t("lib.uploadFailed");
    } finally {
      uploadBusy.value = false;
    }
  };

  const openRunDialog = (model: ModelInfo) => {
    // numCtx, numParallel, dtype and keepAlive come from this model's saved
    // settings, not from the shared params.
    runParams.value = { ...loadSavedRunParams(), backend: "", numCtx: "", numParallel: "", dtype: "", keepAlive: "" };
    runDialogError.value = "";
    runDialogGGUFQuants.value = [];
    runDialogQuantsLoading.value = model.format === "gguf";
    libraryError.value = "";
    runDialogModelConfig.value = null;
    // Fetched for every model, not only the ones with a context window: the
    // keep-alive applies to the Python runtimes too, and the response is what
    // tells the dialog which runtime actually serves the model.
    runDialogConfigLoading.value = true;
    runDialogModel.value = model;
    getModelConfig(model.name).then((info) => {
      if (runDialogModel.value?.name !== model.name) return;
      runDialogModelConfig.value = info;
      runParams.value = {
        ...runParams.value,
        backend: info.backend || "",
        numCtx: numCtxApplies(model) && info.num_ctx > 0 ? String(info.num_ctx) : "",
        numParallel: info.num_parallel > 0 ? String(info.num_parallel) : "",
        dtype: info.dtype || runParams.value.dtype,
        keepAlive: info.keep_alive || "",
      };
    }).catch(() => {
      /* Leave the fields empty so the load follows the global settings, and
         leave runDialogModelConfig null so nothing is written back. */
    }).finally(() => {
      if (runDialogModel.value?.name === model.name) {
        runDialogConfigLoading.value = false;
      }
    });
    if (model.format === "gguf") {
      getModelManifest(model.name).then((manifest) => {
        if (runDialogModel.value?.name !== model.name) return;
        const quants = collectGGUFQuantOptions(manifest.files || []);
        runDialogGGUFQuants.value = quants;
        if (quants.length > 0 && (!runParams.value.dtype || !quants.includes(runParams.value.dtype.toUpperCase()))) {
          runParams.value = { ...runParams.value, dtype: quants[0] };
        } else if (quants.length === 0 && runParams.value.dtype) {
          // No labeled quants locally: fall back to default (highest precision)
          // instead of carrying over a dtype saved from another model.
          runParams.value = { ...runParams.value, dtype: "" };
        }
      }).catch(() => {
        /* Keep default highest-precision behavior if manifest loading fails. */
      }).finally(() => {
        if (runDialogModel.value?.name === model.name) {
          runDialogQuantsLoading.value = false;
        }
      });
    }
  };

  const closeRunDialog = () => {
    if (loadingRun.value) return;
    runDialogModel.value = null;
    runDialogError.value = "";
    runDialogGGUFQuants.value = [];
    runDialogQuantsLoading.value = false;
    runDialogModelConfig.value = null;
    runDialogConfigLoading.value = false;
  };

  const updateRunParam = (field: keyof RunModelParams, value: string) => {
    runParams.value = { ...runParams.value, [field]: value };
    runDialogError.value = "";
  };

  const submitRunDialog = async () => {
    const model = runDialogModel.value;
    if (!model) return;
    let options: LoadModelOptions;
    try {
      options = buildLoadOptionsForModel(model, runParams.value);
    } catch (e: any) {
      runDialogError.value = e?.message || t("lib.runParamInvalid");
      return;
    }
    saveRunParams(runParams.value);
    const savedBackend = runParams.value.backend as "" | "llama" | "sglang" | "maya";
    const effectiveBackendForSave = savedBackend || runDialogModelConfig.value?.effective_backend || "";
    const effectiveOptions = sanitizeLoadOptionsForBackend(options, effectiveBackendForSave);
    // Only write back settings the dialog actually showed. Its fields start
    // blank and are filled by an async fetch, so saving before that lands -- or
    // after it failed -- would persist empty values over the model's saved ones
    // and send the next load to the repository default.
    if (runDialogModelConfig.value) {
      // Persist them per model so every later load - from this dialog, the CLI,
      // the API, or a plain chat request that names no load options at all -
      // uses the same settings without retyping them. 0 or an empty string
      // clears a setting and returns it to the global default. Fields the
      // dialog does not show for this runtime are left out so they keep their
      // saved values.
      try {
        await setModelConfig(model.name, {
          // The image, ASR and text-to-speech runtimes take none of the
          // llama.cpp options, so the dialog does not show them and the save
          // must leave whatever is stored for them alone.
          ...(numCtxApplies(model)
            ? {
                num_ctx: options.num_ctx ?? 0,
                num_parallel: options.num_parallel ?? 0,
                // SGLang cannot serve a GGUF quantization; selecting it clears
                // the llama.cpp dtype so the saved pair stays compatible.
                dtype: persistedDTypeForBackend(effectiveOptions.dtype, effectiveBackendForSave),
                // Embedding models never use SGLang, so their saved backend is
                // left untouched.
                ...(isEmbeddingModel(model) ? {} : { backend: savedBackend }),
              }
            : {}),
          keep_alive: options.keep_alive ?? "",
        });
      } catch (e: any) {
        runDialogError.value = e?.message || String(e);
        return;
      }
    }
    runDialogModel.value = null;
    runDialogError.value = "";
    runDialogModelConfig.value = null;
    await handleRun(model.name, effectiveOptions);
  };

  const toggleSort = (field: "name" | "size" | "modified_at") => {
    if (sortField.value === field) {
      sortAsc.value = !sortAsc.value;
    } else {
      sortField.value = field;
      sortAsc.value = true;
    }
    currentPage.value = 1;
  };

  const runningStatus = (name: string) => runningModels.value.find((m) => m.name === name)?.status || "";
  const hasActiveFilters = searchQuery.value.trim().length > 0 || formatFilter.value !== "all";
  const uploadDisabled = uploadBusy.value;
  const rows = sortModelRows(mergeDeploymentLibraryRows(modelRows(allModels.value), deploymentLibraryRows(managed.tasks, runningModels.value, searchQuery.value, formatFilter.value, allModels.value)));
  const effectivePage = clampPage(currentPage.value, rows.length, pageSize.value);
  const pagedRows = paginate(rows, effectivePage, pageSize.value);

  return (
    <div class="page-shell">
      <div class="flex items-center justify-between mb-1">
        <div>
          <h1 class="text-2xl font-bold text-gray-900">{t("lib.title")}</h1>
          <p class="text-gray-500 text-sm mt-1">{t("lib.subtitle")}</p>
        </div>
        <button
          onClick={openUploadDialog}
          disabled={uploadDisabled}
          class="inline-flex items-center justify-center px-4 py-2 text-sm rounded-lg bg-indigo-600 text-white hover:bg-indigo-700 disabled:opacity-50 disabled:cursor-not-allowed"
        >
          {t("lib.upload")}
        </button>
      </div>

      {(libraryError.value || managed.error) && (
        <div class="mt-4 flex items-start gap-2 bg-red-50 border border-red-200 text-red-700 text-sm px-4 py-3 rounded-lg">
          <svg class="w-4 h-4 flex-shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
            <path stroke-linecap="round" stroke-linejoin="round" d="M12 8v4m0 4h.01M21 12a9 9 0 11-18 0 9 9 0 0118 0z" />
          </svg>
          <span class="whitespace-pre-line flex-1">{libraryError.value || `${t("cluster.workerTasksError")} ${managed.error}`}</span>
          <button onClick={() => (libraryError.value = "")} class="ml-auto text-red-400 hover:text-red-600 flex-shrink-0">&#x2715;</button>
        </div>
      )}

      <div class="flex items-center gap-4 mt-6 mb-6 flex-wrap">
        <div class="relative flex-1 min-w-[260px]">
          <svg class="absolute left-3 top-1/2 -translate-y-1/2 w-4 h-4 text-gray-400" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
            <path stroke-linecap="round" stroke-linejoin="round" d="M21 21l-4.35-4.35m1.85-5.15a7 7 0 11-14 0 7 7 0 0114 0z" />
          </svg>
          <input
            type="text"
            disabled={uploadDisabled}
            value={searchQuery.value}
            onInput={(e) => (searchQuery.value = (e.currentTarget as HTMLInputElement).value)}
            placeholder={t("lib.search")}
            class="w-full pl-10 pr-24 py-2.5 border border-gray-200 rounded-lg text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent disabled:bg-gray-100 disabled:text-gray-400"
          />
          <span class="absolute right-3 top-1/2 -translate-y-1/2 text-[11px] font-medium text-gray-400 bg-gray-50 px-2 py-0.5 rounded-full">
            {modelsLoading.value ? t("lib.searching") : t("lib.results", rows.length)}
          </span>
        </div>
        <div class="flex bg-gray-100 rounded-lg p-0.5">
          {(["all", "gguf", "safetensors"] as FormatFilter[]).map((f) => (
            <button
              key={f}
              onClick={() => (formatFilter.value = f)}
              disabled={uploadDisabled}
              class={`px-4 py-1.5 text-sm font-medium rounded-md capitalize transition-colors ${
                formatFilter.value === f
                  ? "bg-white text-gray-900 shadow-sm"
                  : "text-gray-500 hover:text-gray-700"
              }`}
            >
              {f === "all" ? t("lib.all") : f === "gguf" ? "GGUF" : "SafeTensors"}
            </button>
          ))}
        </div>
      </div>

      <div class="bg-white rounded-xl border border-gray-200 overflow-hidden">
        <div class="overflow-x-auto">
          <table class="w-full min-w-[980px] table-fixed text-sm">
            <colgroup>
              <col class="w-[25ch]" />
              <col class="w-[10%]" />
              <col class="w-[calc(13ch+2rem)]" />
              <col class="w-[10%]" />
              <col class="w-[12%]" />
              <col class="w-[14%]" />
              <col class="w-[20%]" />
            </colgroup>
            <thead>
              <tr class="border-b border-gray-100 text-left text-gray-500 bg-gray-50 whitespace-nowrap">
                <SortHeader label={t("lib.modelName")} field="name" current={sortField.value} asc={sortAsc.value} onToggle={toggleSort} />
                <th class="px-4 py-3 font-medium">{t("lib.format")}</th>
                <th class="px-4 py-3 font-medium">{t("lib.origin")}</th>
                <SortHeader label={t("lib.fileSize")} field="size" current={sortField.value} asc={sortAsc.value} onToggle={toggleSort} />
                <th class="px-4 py-3 font-medium">{t("downloads.progress")}</th>
                <SortHeader label={t("lib.dateTime")} field="modified_at" current={sortField.value} asc={sortAsc.value} onToggle={toggleSort} />
                <th class="px-4 py-3 font-medium text-right">{t("lib.operation")}</th>
              </tr>
            </thead>
            <tbody>
            {modelsLoading.value ? (
              <tr>
                <td colSpan={7} class="text-center py-12 text-gray-400">
                  {t("lib.searching")}
                </td>
              </tr>
            ) : rows.length === 0 ? (
              <tr>
                <td colSpan={7} class="text-center py-12 text-gray-400">
                  {hasActiveFilters ? t("lib.noSearchResults") : t("lib.noModels")}
                </td>
              </tr>
            ) : (
              pagedRows.map(({ model: m, task, downloadOnly, deployment }) => (
                <tr data-deployment-id={deployment?.id} key={`${m.artifact_source || "opencsg"}:${m.name}`} class="border-b border-gray-50 hover:bg-gray-50/50">
                  <td class="px-4 py-3 min-w-0">
                    <a
                      href={downloadOnly ? undefined : modelDetailHref(m.model)}
                      title={deployment ? `${displayLocalModelID(m)} · ${deployment.name} · ${t("deployments.controllerAction")}` : displayLocalModelID(m)}
                      class={`block max-w-[25ch] truncate font-medium ${downloadOnly ? "text-gray-400 cursor-not-allowed" : "text-indigo-600 hover:text-indigo-800 hover:underline"}`}
                    >
                      {displayLocalModelID(m)}
                    </a>
                  </td>
                  <td class="px-4 py-3 min-w-0">
                    <span
                      title={m.format?.toUpperCase() || (downloadOnly ? t("downloads.downloading") : "—")}
                      class={`inline-flex max-w-full px-2 py-0.5 rounded text-xs font-medium whitespace-nowrap truncate ${
                        m.format === "gguf" ? "bg-blue-50 text-blue-700" : "bg-purple-50 text-purple-700"
                      }`}
                    >
                      {m.format?.toUpperCase() || (downloadOnly ? t("downloads.downloading") : "—")}
                    </span>
                  </td>
                  <td class="px-4 py-3 text-gray-600 whitespace-nowrap">
                    <span class="block max-w-[13ch]" title={downloadOnly ? t(downloadRowOriginKey(task?.artifactSource)) : t(modelOriginKey(m.origin, m.artifact_source))}>
                      {downloadOnly ? t(downloadRowOriginKey(task?.artifactSource)) : t(modelOriginKey(m.origin, m.artifact_source))}
                    </span>
                  </td>
                  <td class="px-4 py-3 whitespace-nowrap">
                    <span class="bg-indigo-50 text-indigo-700 px-2 py-0.5 rounded text-xs font-medium">
                      {fmtSize(m.size)}
                    </span>
                  </td>
                  <td class="px-4 py-3 min-w-0">
                    <div title={deployment ? [task?.currentFile, task?.error].filter(Boolean).join(" · ") : undefined}><DownloadProgressCell task={task} completeWhenMissing={!downloadOnly} /></div>
                  </td>
                  <td class="px-4 py-3 text-gray-500 whitespace-nowrap" title={formatTableDateTime(m.modified_at)}>
                    {formatTableDateTime(m.modified_at)}
                  </td>
                  <td class="px-4 py-3 min-w-0">
                    <div class="flex min-w-0 max-w-full items-center justify-end gap-3 whitespace-nowrap">
                      <button
                        disabled={!!deployment || (!downloadOnly && (task?.status === "downloading" || task?.status === "queued"))}
                        title={deployment ? t("deployments.controllerAction") : undefined}
                        onClick={() => requestDelete(m.name, m.id, displayLocalModelID(m), task, downloadOnly)}
                        class="shrink-0 text-gray-500 hover:text-red-600 text-sm transition-colors disabled:opacity-50 disabled:cursor-not-allowed"
                      >
                        {t("lib.delete")}
                      </button>
                      {deployment ? (
                        <button type="button" disabled title={t("deployments.controllerAction")}
                          class="inline-flex shrink-0 items-center justify-center min-w-16 px-3 py-1 text-xs rounded bg-gray-50 text-gray-400 font-medium cursor-not-allowed">
                          {t(deploymentPhaseKey(deployment.status.phase))}
                        </button>
                      ) : task?.status === "downloading" || task?.status === "queued" ? (
                        <button
                          onClick={() => pauseDownload(task.kind, task.name, { artifactSource: task.artifactSource, revision: task.revision })}
                          class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded bg-indigo-600 text-white hover:bg-indigo-700 transition-colors font-medium"
                        >
                          {t("downloads.pause")}
                        </button>
                      ) : task?.status === "paused" || task?.status === "error" ? (
                        <button
          onClick={() => startDownload(task.kind, task.name, () => void loadModels(), {
            artifactSource: task.artifactSource,
            revision: task.revision,
            quants: task.quants,
          })}
                          class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded bg-indigo-600 text-white hover:bg-indigo-700 disabled:opacity-50 transition-colors font-medium"
                        >
                          {t("downloads.resume")}
                        </button>
                      ) : downloadOnly ? (
                        <span class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded bg-gray-50 text-gray-400 font-medium">
                          —
                        </span>
                      ) : runningStatus(m.name) === "running" ? (
                        <>
                          <button
                            onClick={() => (apiDialogModel.value = m)}
                            class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded border border-indigo-200 bg-white text-indigo-700 hover:bg-indigo-50 transition-colors font-medium"
                          >
                            {t("lib.api")}
                          </button>
                          <button
                            onClick={() => void handleStop(m.name)}
                            disabled={!!stoppingModel.value}
                            title={t("lib.running")}
                            class="inline-flex shrink-0 items-center justify-center min-w-16 px-3 py-1 text-xs rounded border border-red-300 text-red-600 hover:bg-red-50 transition-colors font-medium disabled:opacity-50 disabled:cursor-not-allowed"
                          >
                            {stoppingModel.value === m.name ? t("lib.stopping") : t("lib.stop")}
                          </button>
                        </>
                      ) : runningStatus(m.name) === "loading" ? (
                        <div class="flex min-w-0 max-w-[18rem] items-center gap-2">
                          <span class="block min-w-0 truncate text-xs text-gray-500" title={loadingLabelForModel(m)}>
                            {loadingLabelForModel(m)}
                          </span>
                          <span class="inline-block h-3 w-3 shrink-0 rounded-full border-2 border-indigo-600 border-t-transparent animate-spin" />
                        </div>
                      ) : loadingRun.value === m.name ? (
                        <div class="flex min-w-0 max-w-[18rem] items-center gap-2">
                          <span class="block min-w-0 truncate text-xs text-gray-500" title={loadingLabelForModel(m)}>
                            {loadingLabelForModel(m)}
                          </span>
                          <span class="inline-block h-3 w-3 shrink-0 rounded-full border-2 border-indigo-600 border-t-transparent animate-spin" />
                        </div>
                      ) : m.local_inference && !m.local_inference.supported ? (
                        <button
                          type="button"
                          disabled
                          title={t("lib.runUnsupportedHint")}
                          aria-label={t("lib.runUnsupportedHint")}
                          class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded bg-gray-100 text-gray-400 cursor-not-allowed font-medium"
                        >
                          {t("lib.runUnsupported")}
                        </button>
                      ) : (
                        <button
                          onClick={() => openRunDialog(m)}
                          disabled={!!loadingRun.value}
                          class="inline-flex shrink-0 items-center justify-center w-16 px-3 py-1 text-xs rounded bg-indigo-600 text-white hover:bg-indigo-700 disabled:opacity-50 transition-colors font-medium"
                        >
                          {t("lib.run")}
                        </button>
                      )}
                    </div>
                  </td>
                </tr>
              ))
            )}
            </tbody>
          </table>
        </div>
        {rows.length > 0 && (
          <Pagination
            total={rows.length}
            totalLabel={t("lib.totalCount", rows.length)}
            page={effectivePage}
            pageSize={pageSize.value}
            onPageChange={(page) => (currentPage.value = clampPage(page, rows.length, pageSize.value))}
            onPageSizeChange={(size) => {
              pageSize.value = size;
              currentPage.value = 1;
            }}
          />
        )}
      </div>
      <ConfirmDialog
        open={!!pendingDelete.value}
        title={pendingDelete.value?.downloadOnly ? t("lib.deleteDownloadTitle") : t("lib.deleteTitle")}
        name={pendingDelete.value?.displayName}
        description={pendingDelete.value?.downloadOnly ? t("lib.deleteDownloadMessage") : t("lib.deleteMessage")}
        confirmLabel={pendingDelete.value?.downloadOnly ? t("lib.delete") : t("confirm.delete")}
        busy={deleteBusy.value}
        onConfirm={() => void confirmDelete()}
        onCancel={() => {
          if (!deleteBusy.value) pendingDelete.value = null;
        }}
      />
      {runDialogModel.value && (
        <RunParamsDialog
          model={runDialogModel.value}
          params={runParams.value}
          draftModels={allModels.value
            .filter((candidate) => {
              if (candidate.name === runDialogModel.value?.name) return false;
              if (isEmbeddingModel(candidate) || isImageGenerationModel(candidate) || isASRModel(candidate)) return false;
              // GGUF runs directly; SafeTensors/PyTorch auto-convert to GGUF on load.
              return candidate.format === "gguf" || candidate.format === "safetensors" || candidate.format === "pytorch";
            })
            .map((candidate) => candidate.name)
            .sort()}
          error={runDialogError.value}
          modelConfig={runDialogModelConfig.value}
          ggufQuants={runDialogGGUFQuants.value}
          quantsLoading={runDialogQuantsLoading.value}
          disabled={!!loadingRun.value || runDialogConfigLoading.value}
          onChange={updateRunParam}
          onCancel={closeRunDialog}
          onSubmit={submitRunDialog}
        />
      )}
      {apiDialogModel.value && (
        <ApiInfoDialog
          model={apiDialogModel.value.name}
          pipelineTag={apiDialogModel.value.pipeline_tag}
          isVision={isVisionModel(apiDialogModel.value)}
          isEmbedding={isEmbeddingModel(apiDialogModel.value)}
          isASR={isASRModel(apiDialogModel.value)}
          isDecision={Boolean(apiDialogModel.value.typed_decisions)}
          isDecisionOnly={Boolean(apiDialogModel.value.decision_only)}
          onClose={() => (apiDialogModel.value = null)}
        />
      )}
      {uploadDialogOpen.value && (
        <UploadModelDialog
          modelID={uploadModelID.value}
          files={uploadFiles.value}
          mode={uploadMode.value}
          overwrite={uploadOverwrite.value}
          progress={uploadProgress.value}
          error={uploadError.value}
          busy={uploadBusy.value}
          fileInputRef={fileInputRef}
          folderInputRef={folderInputRef}
          onModelIDChange={(value) => (uploadModelID.value = value)}
          onOverwriteChange={(value) => (uploadOverwrite.value = value)}
          onPickFiles={() => fileInputRef.current?.click()}
          onPickFolder={() => folderInputRef.current?.click()}
          onFilesSelected={selectUploadFiles}
          onDropFiles={(files) => selectUploadFiles(files, "directory")}
          onCancel={closeUploadDialog}
          onSubmit={submitUpload}
        />
      )}
    </div>
  );
}

function UploadModelDialog({
  modelID,
  files,
  mode,
  overwrite,
  progress,
  error,
  busy,
  fileInputRef,
  folderInputRef,
  onModelIDChange,
  onOverwriteChange,
  onPickFiles,
  onPickFolder,
  onFilesSelected,
  onDropFiles,
  onCancel,
  onSubmit,
}: {
  modelID: string;
  files: LocalModelUploadFile[];
  mode: UploadMode;
  overwrite: boolean;
  progress: number;
  error: string;
  busy: boolean;
  fileInputRef: any;
  folderInputRef: any;
  onModelIDChange: (value: string) => void;
  onOverwriteChange: (value: boolean) => void;
  onPickFiles: () => void;
  onPickFolder: () => void;
  onFilesSelected: (files: LocalModelUploadFile[], mode: UploadMode) => void;
  onDropFiles: (files: LocalModelUploadFile[]) => void;
  onCancel: () => void;
  onSubmit: () => void;
}) {
  const totalBytes = files.reduce((sum, item) => sum + item.file.size, 0);
  const modeLabel = mode === "archive" ? t("lib.uploadModeArchive") : mode === "directory" ? t("lib.uploadModeDirectory") : t("lib.uploadModeFiles");
  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-gray-900/40 px-4">
      <form
        class="w-full max-w-2xl bg-white rounded-2xl shadow-xl border border-gray-200 overflow-hidden"
        onSubmit={(e) => {
          e.preventDefault();
          onSubmit();
        }}
      >
        <div class="px-6 py-5 border-b border-gray-100">
          <h2 class="text-lg font-semibold text-gray-900">{t("lib.uploadTitle")}</h2>
          <p class="text-sm text-gray-500 mt-1">{t("lib.uploadDesc")}</p>
        </div>

        <div class="px-6 py-5 space-y-4">
          <div>
            <label class="block text-sm font-medium text-gray-700 mb-1">{t("lib.uploadModelID")}</label>
            <input
              type="text"
              value={modelID}
              disabled={busy}
              onInput={(e) => onModelIDChange((e.currentTarget as HTMLInputElement).value)}
              placeholder="local/my-model"
              class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent disabled:bg-gray-100"
            />
            <p class="text-xs text-gray-400 mt-1">{t("lib.uploadModelIDHint")}</p>
          </div>

          <div
            class="border-2 border-dashed border-gray-200 rounded-xl px-5 py-8 text-center bg-gray-50"
            onDragOver={(e) => {
              e.preventDefault();
              if (e.dataTransfer) e.dataTransfer.dropEffect = "copy";
            }}
            onDrop={(e) => {
              e.preventDefault();
              if (busy) return;
              filesFromDrop(e).then(onDropFiles).catch((err: any) => (uploadError.value = err?.message || t("lib.uploadReadFailed")));
            }}
          >
            <p class="text-sm font-medium text-gray-700">{t("lib.uploadDropTitle")}</p>
            <p class="text-xs text-gray-500 mt-1">{t("lib.uploadDropDesc")}</p>
            <div class="mt-4 flex justify-center gap-3 flex-wrap">
              <button type="button" disabled={busy} onClick={onPickFiles} class="px-4 py-2 text-sm rounded-lg border border-gray-200 bg-white text-gray-700 hover:bg-gray-50 disabled:opacity-50">
                {t("lib.uploadPickFiles")}
              </button>
              <button type="button" disabled={busy} onClick={onPickFolder} class="px-4 py-2 text-sm rounded-lg border border-gray-200 bg-white text-gray-700 hover:bg-gray-50 disabled:opacity-50">
                {t("lib.uploadPickFolder")}
              </button>
            </div>
            <input
              ref={fileInputRef}
              type="file"
              multiple
              class="hidden"
              accept=".zip,.tar,.gz,.tgz,.gguf,.safetensors,.bin"
              onChange={(e) => onFilesSelected(filesFromInput((e.currentTarget as HTMLInputElement).files), "files")}
            />
            <input
              ref={folderInputRef}
              type="file"
              multiple
              class="hidden"
              {...({ webkitdirectory: "true" } as any)}
              onChange={(e) => onFilesSelected(filesFromInput((e.currentTarget as HTMLInputElement).files), "directory")}
            />
          </div>

          <div class="rounded-lg border border-gray-100 bg-white px-4 py-3 text-sm">
            <div class="flex items-center justify-between gap-3">
              <span class="font-medium text-gray-700">{files.length ? t("lib.uploadSelected", files.length, fmtSize(totalBytes)) : t("lib.uploadNoFiles")}</span>
              {files.length > 0 && <span class="text-xs text-gray-400">{modeLabel}</span>}
            </div>
            {files.length > 0 && (
              <div class="mt-2 max-h-24 overflow-auto text-xs text-gray-500 space-y-1">
                {files.slice(0, 8).map((item) => (
                  <div key={item.path} class="truncate">
                    {item.path}
                  </div>
                ))}
                {files.length > 8 && <div>{t("lib.uploadMoreFiles", files.length - 8)}</div>}
              </div>
            )}
          </div>

          <label class="flex items-center gap-2 text-sm text-gray-600">
            <input type="checkbox" checked={overwrite} disabled={busy} onChange={(e) => onOverwriteChange((e.currentTarget as HTMLInputElement).checked)} />
            {t("lib.uploadOverwrite")}
          </label>

          {busy && (
            <div>
              <div class="h-2 rounded-full bg-gray-100 overflow-hidden">
                <div class="h-full bg-indigo-600 transition-all" style={{ width: `${Math.max(2, progress)}%` }} />
              </div>
              <p class="text-xs text-gray-500 mt-1">{t("lib.uploadProgress", progress)}</p>
            </div>
          )}

          {error && <div class="text-sm text-red-700 bg-red-50 border border-red-200 rounded-lg px-3 py-2">{error}</div>}
        </div>

        <div class="px-6 py-4 bg-gray-50 border-t border-gray-100 flex justify-end gap-3">
          <button type="button" onClick={onCancel} disabled={busy} class="px-4 py-2 text-sm rounded-lg border border-gray-200 text-gray-600 hover:bg-white disabled:opacity-50">
            {t("lib.runParamCancel")}
          </button>
          <button type="submit" disabled={busy || files.length === 0 || !modelID.trim()} class="px-4 py-2 text-sm rounded-lg bg-indigo-600 text-white hover:bg-indigo-700 disabled:opacity-50">
            {busy ? t("lib.uploading") : t("lib.uploadSubmit")}
          </button>
        </div>
      </form>
    </div>
  );
}

function RunParamsDialog({
  model,
  params,
  draftModels,
  error,
  modelConfig,
  ggufQuants,
  quantsLoading,
  disabled,
  onChange,
  onCancel,
  onSubmit,
}: {
  model: ModelInfo;
  params: RunModelParams;
  draftModels: string[];
  error: string;
  modelConfig: ModelConfigResponse | null;
  ggufQuants: string[];
  quantsLoading: boolean;
  disabled: boolean;
  onChange: (field: keyof RunModelParams, value: string) => void;
  onCancel: () => void;
  onSubmit: () => void;
}) {
  const imageGenerationModel = isImageGenerationModel(model);
  const embeddingModel = isEmbeddingModel(model);
  const asrModel = isASRModel(model);
  const ttsModel = isTTSModel(model);
  const runtimeManagedModel = imageGenerationModel || asrModel || ttsModel;
  const ggufModel = model.format === "gguf";
  // GGUF models list only the quantizations actually downloaded locally
  // (issue #75); SafeTensors models keep the converter dtype options.
  const dtypeOptions = ggufModel ? ggufQuants : DTYPE_OPTIONS;
  const modelMaxNumCtx = modelConfig?.model_max_num_ctx ?? 0;
  const typedNumCtx = Number(params.numCtx.trim());
  const numCtxAboveModelMax = modelMaxNumCtx > 0 && Number.isInteger(typedNumCtx) && typedNumCtx > modelMaxNumCtx;
  const backendLabel = (value?: string) => value === "maya" ? t("lib.runBackendMaya") : value === "sglang" ? t("lib.runBackendSGLang") : t("lib.runBackendLlama");
  const sglangCapability = modelConfig?.backends?.find((item) => item.backend === "sglang");
  const llamaCapability = modelConfig?.backends?.find((item) => item.backend === "llama");
  const sglangAvailable = Boolean(sglangCapability?.known && sglangCapability?.available);
  const sglangEffective = !embeddingModel && (params.backend === "sglang"
    || (!params.backend && modelConfig?.effective_backend === "sglang"));
  const mayaEffective = !embeddingModel && (params.backend || modelConfig?.effective_backend) === "maya";
  const savedBackend = modelConfig?.backend || "";
  const draftMatchesSaved = params.backend === savedBackend;
  const sglangPlan = sglangEffective && draftMatchesSaved ? modelConfig?.sglang : undefined;
  const planPending = sglangEffective && !draftMatchesSaved;

  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-gray-900/40 px-4">
      <form
        class="flex max-h-[90vh] w-full max-w-2xl flex-col overflow-hidden rounded-2xl border border-gray-200 bg-white shadow-xl"
        onSubmit={(e) => {
          e.preventDefault();
          onSubmit();
        }}
      >
        <div class="px-6 py-5 border-b border-gray-100">
          <h2 class="text-lg font-semibold text-gray-900">{t("lib.runParamsTitle")}</h2>
          <p class="text-sm text-gray-500 mt-1">
            {imageGenerationModel
              ? t("lib.runParamsDescImage", displayLocalModelID(model))
              : asrModel
                ? t("lib.runParamsDescASR", displayLocalModelID(model))
              : ttsModel
                ? t("lib.runParamsDescTTS", displayLocalModelID(model))
              : embeddingModel
                ? t("lib.runParamsDescEmbedding", displayLocalModelID(model))
                : t("lib.runParamsDesc", displayLocalModelID(model))}
          </p>
        </div>

        <div class="grid grid-cols-1 gap-4 overflow-y-auto px-6 py-5 md:grid-cols-2">
          {runtimeManagedModel ? (
            // A text-to-speech model shows no hint: the dialog already says
            // which runtime it uses, and the load options it excludes are not
            // on screen to be explained.
            ttsModel ? null : (
              <div class="md:col-span-2 rounded-lg border border-indigo-100 bg-indigo-50 px-3 py-2 text-sm text-indigo-800">
                {imageGenerationModel
                  ? t("lib.runParamImageRuntimeHint")
                  : t("lib.runParamASRRuntimeHint")}
              </div>
            )
          ) : (
            <>
              {!embeddingModel && modelConfig && (
                <div class="md:col-span-2">
                  <label class="block text-sm font-medium text-gray-700 mb-1">{t("lib.runBackend")}</label>
                  <select
                    value={params.backend}
                    disabled={disabled}
                    onChange={(e) => {
                      const value = (e.currentTarget as HTMLSelectElement).value;
                      onChange("backend", value);
                      if (value === "sglang" && !isSGLangCompatibleDType(params.dtype)) {
                        onChange("dtype", "");
                      }
                    }}
                    class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm bg-white focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
                  >
                    <option value="">{t("lib.runBackendAuto", backendLabel(modelConfig.effective_backend))}</option>
                    <option value="llama" disabled={Boolean(llamaCapability?.known && !llamaCapability.available)}>{t("lib.runBackendLlama")}</option>
                    {(modelConfig.effective_backend === "maya" || modelConfig.backend === "maya") && <option value="maya">{t("lib.runBackendMaya")}</option>}
                    <option value="sglang" disabled={!sglangAvailable || ggufModel}>{t("lib.runBackendSGLang")}</option>
                  </select>
                  <p class="text-xs text-gray-400 mt-1">{draftMatchesSaved
                    ? t("lib.runBackendEffective", backendLabel(modelConfig.effective_backend))
                    : t("lib.runBackendSaved", backendLabel(savedBackend || modelConfig.effective_backend), backendLabel(params.backend || modelConfig.effective_backend))}</p>
                  {!sglangAvailable && (
                    <p class="text-xs text-amber-700 mt-1">{t("lib.runBackendSGLangUnavailable", sglangCapability?.reason || "")}</p>
                  )}
                  {llamaCapability?.known && !llamaCapability.available && (
                    <p class="text-xs text-amber-700 mt-1">{t("lib.runBackendLlamaUnavailable", llamaCapability.reason || "")}</p>
                  )}
                  {ggufModel && <p class="text-xs text-gray-400 mt-1">{t("lib.runBackendGGUFOnly")}</p>}
                </div>
              )}
              {sglangPlan && (
                <div class="md:col-span-2 space-y-1 rounded-lg border border-emerald-100 bg-emerald-50 px-3 py-2 text-xs text-emerald-900">
                  <p class="font-medium">{t("lib.runSGLangPlanTitle")}</p>
                  <p>{t("lib.runSGLangPlanLimits", sglangPlan.context_length, sglangPlan.max_running_requests, sglangPlan.max_total_tokens || t("deployments.enginePlanAuto"), sglangPlan.tensor_parallel)}</p>
                  {sglangPlan.mem_fraction_static ? <p>{t("lib.runSGLangPlanMemory", sglangPlan.mem_fraction_static.toFixed(3))}</p> : null}
                  <p class={sglangPlan.tool_calling_supported ? "" : "text-amber-800"}>
                    {sglangPlan.tool_calling_supported
                      ? t("lib.runSGLangToolsSupported", sglangPlan.tool_call_parser || "")
                      : t("lib.runSGLangToolsUnsupported", sglangPlan.tool_calling_reason || "")}
                  </p>
                  {sglangPlan.reason && <p class="text-red-700">{sglangPlan.reason}</p>}
                </div>
              )}
              {planPending && <div class="md:col-span-2 rounded-lg border border-amber-100 bg-amber-50 px-3 py-2 text-xs text-amber-900">
                {t("lib.runSGLangPlanPending")}
              </div>}
              <div>
                <ContextWindowField
                  disabled={disabled}
                  kind={modelRuntimeKind(model)}
                  label={t("lib.runParamNumCtx")}
                  value={params.numCtx}
                  min={1024}
                  placeholder="131072"
                  hint={t("lib.runParamNumCtxHint")}
                  onInput={(value) => onChange("numCtx", value)}
                />
                {modelConfig && (
                  <p class="text-xs text-gray-400 mt-1">
                    {modelMaxNumCtx > 0
                      ? t("lib.runParamNumCtxModelMax", modelMaxNumCtx)
                      : t("lib.runParamNumCtxModelMaxUnknown")}
                    {" \u00b7 "}
                    {t("lib.runParamNumCtxGlobal", modelConfig.global_num_ctx)}
                  </p>
                )}
                {numCtxAboveModelMax && (
                  <p class="text-xs text-amber-700 mt-1">{t("lib.runParamNumCtxAboveModelMax", modelMaxNumCtx)}</p>
                )}
              </div>
              <div>
                <RunNumberField
                  label={t("lib.runParamNumParallel")}
                  value={params.numParallel}
                  min={1}
                  placeholder={String(modelConfig?.global_num_parallel || 1)}
                  hint={sglangEffective
                    ? t("lib.runParamNumParallelSGLangHint")
                    : embeddingModel ? t("lib.runParamNumParallelEmbeddingHint") : t("lib.runParamNumParallelHint")}
                  onInput={(value) => onChange("numParallel", value)}
                />
                {modelConfig && (
                  <p class="text-xs text-gray-400 mt-1">
                    {t("lib.runParamNumParallelGlobal", modelConfig.global_num_parallel)}
                  </p>
                )}
              </div>
              {!sglangEffective && !mayaEffective && (
                <RunNumberField
                  label={t("lib.runParamNGPULayers")}
                  value={params.nGpuLayers}
                  min={0}
                  placeholder="40"
                  hint={t("lib.runParamNGPULayersHint")}
                  onInput={(value) => onChange("nGpuLayers", value)}
                />
              )}
              {sglangEffective ? (
                <RunSelectField
                  label={t("lib.runParamSGLangDType")}
                  value={params.dtype}
                  options={SGLANG_DTYPE_OPTIONS}
                  defaultLabel={t("lib.runParamSGLangDTypeAuto")}
                  hint={t("lib.runParamSGLangDTypeHint")}
                  onInput={(value) => onChange("dtype", value)}
                />
              ) : (
                <RunSelectField
                  label={ggufModel ? t("lib.runParamGGUFQuant") : t("lib.runParamDType")}
                  value={params.dtype}
                  options={dtypeOptions}
                  defaultLabel={ggufModel ? t("lib.runParamGGUFQuantDefault") : undefined}
                  hint={ggufModel
                    ? (quantsLoading ? t("lib.runParamGGUFQuantLoading") : t("lib.runParamGGUFQuantHint"))
                    : t("lib.runParamDTypeHint")}
                  onInput={(value) => onChange("dtype", value)}
                />
              )}
              {!embeddingModel && !sglangEffective && !mayaEffective && (
                <>
                  <RunSelectField
                    label={t("lib.runParamCacheTypeK")}
                    value={params.cacheTypeK}
                    options={CACHE_TYPE_OPTIONS}
                    hint={t("lib.runParamCacheTypeHint")}
                    onInput={(value) => onChange("cacheTypeK", value)}
                  />
                  <RunSelectField
                    label={t("lib.runParamCacheTypeV")}
                    value={params.cacheTypeV}
                    options={CACHE_TYPE_OPTIONS}
                    hint={t("lib.runParamCacheTypeHint")}
                    onInput={(value) => onChange("cacheTypeV", value)}
                  />
                </>
              )}
            </>
          )}
          {!runtimeManagedModel && !embeddingModel && !sglangEffective && !mayaEffective && (
            <details
              class="group md:col-span-2 border-t border-gray-100 pt-4"
              open={params.specType !== ""}
            >
              <summary class="flex cursor-pointer list-none items-center justify-between gap-4 rounded-lg px-1 py-1 select-none [&::-webkit-details-marker]:hidden">
                <div class="min-w-0">
                  <div class="flex items-center gap-2">
                    <h3 class="text-sm font-medium text-gray-700">{t("lib.runParamSpecTitle")}</h3>
                    <span class="rounded bg-gray-100 px-1.5 py-0.5 text-[10px] font-medium text-gray-500">
                      {t("lib.runParamSpecExperimental")}
                    </span>
                  </div>
                  <p class="mt-1 text-xs text-gray-400">{t("lib.runParamSpecHint")}</p>
                </div>
                <svg
                  viewBox="0 0 20 20"
                  class="h-4 w-4 shrink-0 text-gray-400 transition-transform group-open:rotate-180"
                  fill="none"
                  stroke="currentColor"
                  stroke-width="1.8"
                >
                  <path d="m5 7.5 5 5 5-5" stroke-linecap="round" stroke-linejoin="round" />
                </svg>
              </summary>

              <div class="mt-3 rounded-lg border border-gray-100 bg-gray-50/70 p-4">
                <div class="grid grid-cols-1 gap-4 md:grid-cols-2">
                  <RunSelectField
                    label={t("lib.runParamSpecMode")}
                    value={params.specType}
                    options={["ngram-mod", "ngram-simple", "ngram-map-k", "ngram-map-k4v", "ngram-cache", "draft-mtp", "draft-simple", "draft-eagle3", "draft-dflash", "draft-dspark"]}
                    defaultLabel={t("lib.runParamSpecOff")}
                    hint={t("lib.runParamSpecModeHint")}
                    onInput={(value) => onChange("specType", value)}
                  />
                  {params.specType.startsWith("draft-") && params.specType !== "draft-mtp" && (
                    <div>
                      <label class="block text-sm font-medium text-gray-700 mb-1">{t("lib.runParamSpecDraftModel")}</label>
                      <select
                        value={params.specDraftModel}
                        onInput={(e) => onChange("specDraftModel", (e.currentTarget as HTMLSelectElement).value)}
                        class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm bg-white focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
                      >
                        <option value="">{t("lib.runParamSpecDraftModelSelect")}</option>
                        {draftModels.map((name) => <option key={name} value={name}>{name}</option>)}
                      </select>
                      <p class="text-xs text-gray-400 mt-1">{t("lib.runParamSpecDraftModelHint")}</p>
                    </div>
                  )}
                </div>

                {params.specType.startsWith("draft-") && (
                  <label class="mt-4 flex cursor-pointer items-start gap-2">
                    <input
                      type="checkbox"
                      checked={params.specNgram === "true"}
                      onChange={(e) => onChange("specNgram", (e.currentTarget as HTMLInputElement).checked ? "true" : "")}
                      class="mt-0.5 h-4 w-4 rounded border-gray-300 text-indigo-600 focus:ring-indigo-500"
                    />
                    <span>
                      <span class="block text-sm font-medium text-gray-700">{t("lib.runParamSpecNgramBoost")}</span>
                      <span class="block text-xs text-gray-400">{t("lib.runParamSpecNgramBoostHint")}</span>
                    </span>
                  </label>
                )}

                {params.specType.startsWith("draft-") && (
                  <details class="mt-4 border-t border-gray-200 pt-3">
                    <summary class="cursor-pointer select-none text-xs font-medium text-gray-500">{t("lib.runParamSpecAdvanced")}</summary>
                    <div class="mt-3 grid grid-cols-1 gap-4 md:grid-cols-2">
                      <RunNumberField
                        label={t("lib.runParamSpecDraftNMax")}
                        value={params.specDraftNMax}
                        min={1}
                        placeholder="16"
                        hint={t("lib.runParamSpecDraftNMaxHint")}
                        onInput={(value) => onChange("specDraftNMax", value)}
                      />
                      <div>
                        <label class="block text-sm font-medium text-gray-700 mb-1">{t("lib.runParamSpecDraftPMin")}</label>
                        <input
                          type="number"
                          min={0}
                          max={1}
                          step="0.01"
                          value={params.specDraftPMin}
                          onInput={(e) => onChange("specDraftPMin", (e.currentTarget as HTMLInputElement).value)}
                          placeholder="0.8"
                          class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
                        />
                        <p class="text-xs text-gray-400 mt-1">{t("lib.runParamSpecDraftPMinHint")}</p>
                      </div>
                    </div>
                  </details>
                )}
              </div>
            </details>
          )}
          <div class="md:col-span-2">
            <label class="block text-sm font-medium text-gray-700 mb-1">{t("lib.runParamKeepAlive")}</label>
            <input
              type="text"
              value={params.keepAlive}
              onInput={(e) => onChange("keepAlive", (e.currentTarget as HTMLInputElement).value)}
              placeholder={modelConfig?.global_keep_alive || "5m, 1h, -1"}
              class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
            />
            {modelConfig && (
              <p class="text-xs text-gray-400 mt-1">
                {t("lib.runParamKeepAliveGlobal", modelConfig.global_keep_alive)}
              </p>
            )}
            <p class="text-xs text-gray-400 mt-1">{t("lib.runParamKeepAliveHint")}</p>
          </div>
        </div>

        {error && <div class="mx-6 mb-4 text-sm text-red-700 bg-red-50 border border-red-200 rounded-lg px-3 py-2">{error}</div>}

        <div class="px-6 py-4 bg-gray-50 border-t border-gray-100 flex justify-end gap-3">
          <button
            type="button"
            onClick={onCancel}
            disabled={disabled}
            class="px-4 py-2 text-sm rounded-lg border border-gray-200 text-gray-600 hover:bg-white disabled:opacity-50"
          >
            {t("lib.runParamCancel")}
          </button>
          <button
            type="submit"
            disabled={disabled}
            class="px-4 py-2 text-sm rounded-lg bg-indigo-600 text-white hover:bg-indigo-700 disabled:opacity-50"
          >
            {t("lib.runParamSubmit")}
          </button>
        </div>
      </form>
    </div>
  );
}

function RunNumberField({
  label,
  value,
  min,
  placeholder,
  hint,
  onInput,
}: {
  label: string;
  value: string;
  min: number;
  placeholder: string;
  hint: string;
  onInput: (value: string) => void;
}) {
  return (
    <div>
      <label class="block text-sm font-medium text-gray-700 mb-1">{label}</label>
      <input
        type="number"
        min={min}
        step={1}
        value={value}
        onInput={(e) => onInput((e.currentTarget as HTMLInputElement).value)}
        placeholder={placeholder}
        class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
      />
      <p class="text-xs text-gray-400 mt-1">{hint}</p>
    </div>
  );
}

function RunSelectField({
  label,
  value,
  options,
  defaultLabel,
  hint,
  onInput,
}: {
  label: string;
  value: string;
  options: string[];
  defaultLabel?: string;
  hint: string;
  onInput: (value: string) => void;
}) {
  return (
    <div>
      <label class="block text-sm font-medium text-gray-700 mb-1">{label}</label>
      <select
        value={value}
        onInput={(e) => onInput((e.currentTarget as HTMLSelectElement).value)}
        class="w-full px-3 py-2 border border-gray-200 rounded-lg text-sm bg-white focus:outline-none focus:ring-2 focus:ring-indigo-500 focus:border-transparent"
      >
        <option value="">{defaultLabel || t("lib.runParamDefault")}</option>
        {options.map((option) => (
          <option key={option} value={option}>
            {option}
          </option>
        ))}
      </select>
      <p class="text-xs text-gray-400 mt-1">{hint}</p>
    </div>
  );
}

function SortHeader({
  label,
  field,
  current,
  asc,
  onToggle,
}: {
  label: string;
  field: string;
  current: string;
  asc: boolean;
  onToggle: (f: "name" | "size" | "modified_at") => void;
}) {
  const active = current === field;
  return (
    <th
      class="px-4 py-3 font-medium cursor-pointer select-none hover:text-gray-700"
      onClick={() => onToggle(field as "name" | "size" | "modified_at")}
    >
      <span class="flex items-center gap-1">
        {label}
        <span class={`text-xs ${active ? "text-indigo-600" : "text-gray-300"}`}>
          {active ? (asc ? "\u25B2" : "\u25BC") : "\u21C5"}
        </span>
      </span>
    </th>
  );
}

function fmtSize(bytes: number): string {
  if (bytes === 0) return "0 B";
  const gb = bytes / (1024 * 1024 * 1024);
  if (gb >= 1) return `${gb.toFixed(1)}GB`;
  const mb = bytes / (1024 * 1024);
  return `${mb.toFixed(0)}MB`;
}
