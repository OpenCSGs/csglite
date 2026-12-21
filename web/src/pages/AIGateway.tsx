import { modelHotIcon } from "../utils/modelOptions";
import { ModelServices } from "../components/ModelServices";
import { Fragment } from "preact";
import { useLocation } from "preact-iso";
import { signal } from "@preact/signals";
import { useEffect } from "preact/hooks";
import { t, locale } from "../i18n";
import { formatNumber, formatDateTime, formatChartDate, chartXAxisLabels } from "../utils/format";
import { useRuntimeAPIOrigin } from "../utils/runtimeAPIOrigin";
import { ProviderModelModalityBadges, providerModelLabel, defaultProviderModelDisplayName } from "../components/ProviderModelBadges";
import { ApiInfoDialog } from "../components/ApiInfoDialog";
import {
  createProvider,
  createLocalAPIKey,
  deleteProvider,
  deleteLocalAPIKey,
  getSettings,
  getLocalAPIKeys,
  getLocalAPIUsage,
  getProviderManageTagsResult,
  getProviderPools,
  getProviderSelectedTags,
  getProviders,
  replaceProviderManageTags,
  saveSettings,
  updateProvider,
  updateProviderManageTag,
  validateProvider,
  updateLocalAPIKeySettings,
} from "../api/client";
import type { LocalAPIKeysResponse, LocalAPIUsageResponse, LocalAPIUsageTotalSummary, ModelInfo, ProviderHeader, ProviderPool, ProviderTagModelSelection, ThirdPartyProvider } from "../api/client";

type GatewayTab = "apiKeys" | "providers" | "pools" | "usage";
type UsagePeriod = "week" | "month" | "year";
type ManagedProvider = ThirdPartyProvider & { builtIn?: boolean; source?: "cloud" | "provider" };
type GatewayAPIInfoTarget = {
  targetID: string;
  model: ModelInfo;
  /** Provider cards expose Decisions for the built-in cloud; services derive their own capabilities. */
  decisionsSupported: boolean;
};

const activeGatewayTab = signal<GatewayTab>("pools");
type ProtocolTab = "openai" | "anthropic" | "responses";
const activeProtocolTab = signal<ProtocolTab>("openai");
const localAPIKeys = signal<LocalAPIKeysResponse | null>(null);
const localAPIKeysLoading = signal(false);
const localAPIKeysError = signal("");
const localAPIKeyName = signal("");
const localAPIKeyCreated = signal("");
const isLocalAPIKeyDialogOpen = signal(false);
const localAPIKeySaving = signal(false);
const localAPIKeyDeleting = signal("");
const localAPIUsage = signal<LocalAPIUsageResponse | null>(null);
const localAPIUsageLoading = signal(false);
const localAPIUsageError = signal("");
const localAPIUsagePeriod = signal<UsagePeriod>("week");
const localAPIUsageProvider = signal("");
const localAPIUsageExpandedKeys = signal<Record<string, boolean>>({});
const providers = signal<ThirdPartyProvider[]>([]);
const providerPools = signal<ProviderPool[]>([]);
const serviceCatalogSource = signal({ source: "local", serial: 0 });
const cloudManagedProvider = signal<ManagedProvider | null>(null);
const providersLoading = signal(false);
const providersError = signal("");
const gatewayAPIInfoTarget = signal<GatewayAPIInfoTarget | null>(null);
const copiedSnippet = signal("");
const isProviderDialogOpen = signal(false);
const editingProvider = signal<ThirdPartyProvider | null>(null);
const providerFormName = signal("");
const providerFormBaseURL = signal("");
const providerFormAPIKey = signal("");
const providerFormHeaders = signal<ProviderHeader[]>([]);
const providerFormType = signal("openai");
const providerFormEnabled = signal(true);
const providerFormError = signal("");
const providerFormSaving = signal(false);
const providerFormTesting = signal(false);
const providerFormTestSuccess = signal("");
const providerDialogStep = signal<"details" | "models">("details");
const providerModelTarget = signal<ManagedProvider | null>(null);
const providerModelCatalog = signal<ModelInfo[]>([]);
const providerModelSearchResults = signal<ModelInfo[] | null>(null);
const providerModelSearch = signal("");
const providerModelRemoteSearch = signal(false);
const providerModelSearching = signal(false);
const providerModelSearchError = signal("");
const providerModelSelected = signal<Record<string, boolean>>({});
const providerModelDisplayNames = signal<Record<string, string>>({});
const providerModelsLoading = signal(false);
const providerModelsSaving = signal(false);
const providerModelsError = signal("");
const providerSelectedModels = signal<Record<string, ModelInfo[]>>({});
const isProviderModelEditOpen = signal(false);
const providerModelEditProvider = signal<ManagedProvider | null>(null);
const providerModelEditCurrentID = signal("");
const providerModelEditID = signal("");
const providerModelEditDisplayName = signal("");
const providerModelEditDescription = signal("");
const providerModelEditInitialDescription = signal("");
const providerModelEditPlaceholder = signal("");
const providerModelEditError = signal("");
const providerModelEditSaving = signal(false);
const providersChangedEvent = "csghub:providers-changed";
let localAPIUsageRequestID = 0;
let providerModelSearchRequestID = 0;
let providerModelSearchTimer: number | undefined;

const providerTypes = [
  { value: "openai", label: "OpenAI Compatible", name: "OpenAI", baseURL: "https://api.openai.com/v1" },
  { value: "deepseek", label: "DeepSeek", name: "DeepSeek", baseURL: "https://api.deepseek.com/v1" },
  { value: "minimax", label: "MiniMax", name: "MiniMax", baseURL: "https://api.minimaxi.com/v1" },
  { value: "mimo", label: "MiMo (Xiaomi)", name: "MiMo", baseURL: "https://api.xiaomimimo.com/v1" },
  { value: "kimi", label: "Kimi (Moonshot)", name: "Kimi", baseURL: "https://api.moonshot.cn/v1" },
  { value: "dashscope", label: "DashScope", name: "DashScope", baseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1" },
  { value: "bigmodel", label: "BigModel (Zhipu)", name: "BigModel", baseURL: "https://open.bigmodel.cn/api/paas/v4" },
  { value: "qianfan", label: "Qianfan (Baidu)", name: "Qianfan", baseURL: "https://qianfan.baidubce.com/v2" },
  { value: "openrouter", label: "OpenRouter", name: "OpenRouter", baseURL: "https://openrouter.ai/api/v1" },
  { value: "other", label: "Other", name: "", baseURL: "" },
];

async function fetchLocalAPIKeys() {
  localAPIKeysLoading.value = true;
  localAPIKeysError.value = "";
  try {
    localAPIKeys.value = await getLocalAPIKeys();
  } catch (err: any) {
    localAPIKeysError.value = err?.message || t("settings.localAPIKeysLoadFailed");
  } finally {
    localAPIKeysLoading.value = false;
  }
}

async function fetchLocalAPIUsage(period: UsagePeriod = localAPIUsagePeriod.value, provider: string = localAPIUsageProvider.value) {
  const requestID = ++localAPIUsageRequestID;
  localAPIUsageLoading.value = true;
  localAPIUsageError.value = "";
  try {
    const usage = await getLocalAPIUsage(period, provider);
    if (requestID !== localAPIUsageRequestID) return;
    localAPIUsage.value = usage;
  } catch (err: any) {
    if (requestID !== localAPIUsageRequestID) return;
    localAPIUsageError.value = err?.message || t("settings.apiUsageLoadFailed");
  } finally {
    if (requestID === localAPIUsageRequestID) {
      localAPIUsageLoading.value = false;
    }
  }
}

function notifyProvidersChanged() {
  window.dispatchEvent(new Event(providersChangedEvent));
}

async function fetchProviderOptions() {
  providersLoading.value = true;
  providersError.value = "";
  try {
		const [list, settings, pools] = await Promise.all([getProviders(), getSettings(), getProviderPools()]);
		const cloudProvider = cloudProviderFromSettings(settings);
		cloudManagedProvider.value = cloudProvider;
    providers.value = list;
    providerPools.value = pools;

		const managedProviders = [cloudProvider, ...list];
    const entries = await Promise.all(
			managedProviders.map(async (provider) => {
        try {
					return [provider.id, await getProviderSelectedTags(provider.id)] as const;
        } catch {
          return [provider.id, []] as const;
        }
      })
    );
    providerSelectedModels.value = Object.fromEntries(entries);
  } catch (err: any) {
    providersError.value = err?.message || t("settings.providersLoadFailed");
  } finally {
    providersLoading.value = false;
  }
}

function cloudProviderFromSettings(settings: Awaited<ReturnType<typeof getSettings>>): ManagedProvider {
	return {
		id: "csghub",
		name: settings.cloud_provider_name || settings.default_cloud_provider_name || "csghub",
		base_url: settings.ai_gateway_url || settings.default_ai_gateway_url || "",
		provider: "csghub",
		enabled: settings.cloud_provider_enabled ?? true,
		builtIn: true,
		source: "cloud",
	};
}

function providerCards(): ManagedProvider[] {
	const cloud = cloudManagedProvider.value;
	return cloud ? [cloud, ...providers.value] : [...providers.value];
}

function openGatewayAPIInfo(targetID: string, model: ModelInfo, decisionsSupported: boolean) {
  gatewayAPIInfoTarget.value = {
    targetID,
    model,
    decisionsSupported,
  };
}

function isGatewayEmbeddingModel(model: ModelInfo): boolean {
  const tag = (model.pipeline_tag || "").toLowerCase();
  return (model.category || "").toLowerCase() === "embedding" ||
    tag === "feature-extraction" || tag === "sentence-similarity" || tag === "text-embedding" || tag === "embedding";
}

function isGatewayVisionModel(model: ModelInfo): boolean {
  return (model.pipeline_tag || "").toLowerCase() === "image-text-to-text" ||
    Boolean(model.input_modalities?.includes("image"));
}

function isGatewayASRModel(model: ModelInfo): boolean {
  return (model.pipeline_tag || "").toLowerCase() === "automatic-speech-recognition" ||
    Boolean(model.input_modalities?.includes("audio")) ||
    Boolean(model.output_modalities?.includes("transcription"));
}

async function toggleLocalAPIAuth(enabled: boolean) {
  localAPIKeySaving.value = true;
  localAPIKeysError.value = "";
  try {
    localAPIKeys.value = await updateLocalAPIKeySettings(enabled);
  } catch (err: any) {
    localAPIKeysError.value = err?.message || t("settings.localAPIAuthSaveFailed");
  } finally {
    localAPIKeySaving.value = false;
  }
}

function openLocalAPIKeyDialog() {
  localAPIKeyName.value = "";
  localAPIKeyCreated.value = "";
  localAPIKeysError.value = "";
  isLocalAPIKeyDialogOpen.value = true;
}

function closeLocalAPIKeyDialog() {
  if (localAPIKeySaving.value) return;
  isLocalAPIKeyDialogOpen.value = false;
  localAPIKeyName.value = "";
  localAPIKeyCreated.value = "";
}

async function createLocalKey() {
  localAPIKeySaving.value = true;
  localAPIKeysError.value = "";
  localAPIKeyCreated.value = "";
  try {
    const resp = await createLocalAPIKey(localAPIKeyName.value.trim());
    localAPIKeyCreated.value = resp.api_key;
    localAPIKeyName.value = "";
    await fetchLocalAPIKeys();
  } catch (err: any) {
    localAPIKeysError.value = err?.message || t("settings.localAPIKeyCreateFailed");
  } finally {
    localAPIKeySaving.value = false;
  }
}

async function removeLocalKey(id: string) {
  if (!confirm(t("settings.localAPIKeyDeleteConfirm"))) return;
  localAPIKeyDeleting.value = id;
  localAPIKeysError.value = "";
  try {
    await deleteLocalAPIKey(id);
    await fetchLocalAPIKeys();
  } catch (err: any) {
    localAPIKeysError.value = err?.message || t("settings.localAPIKeyDeleteFailed");
  } finally {
    localAPIKeyDeleting.value = "";
  }
}

function resetProviderModelSearch() {
  if (providerModelSearchTimer !== undefined) {
    window.clearTimeout(providerModelSearchTimer);
    providerModelSearchTimer = undefined;
  }
  providerModelSearchRequestID++;
  providerModelSearch.value = "";
  providerModelSearchResults.value = null;
  providerModelRemoteSearch.value = false;
  providerModelSearching.value = false;
  providerModelSearchError.value = "";
}

function visibleProviderModels(): ModelInfo[] {
  const query = providerModelSearch.value.trim().toLowerCase();
  if (!query) {
    return providerModelCatalog.value;
  }
  if (providerModelRemoteSearch.value) {
    return providerModelSearchResults.value ?? [];
  }
  return providerModelCatalog.value.filter((model) => {
    const haystack = [model.model, model.display_name, model.label, model.name, model.description]
      .filter(Boolean)
      .join(" ")
      .toLowerCase();
    return haystack.includes(query);
  });
}

function openProviderDialog(provider?: ThirdPartyProvider) {
  editingProvider.value = provider || null;
  providerModelTarget.value = provider || null;
  providerDialogStep.value = "details";
  resetProviderModelSearch();
  providerModelCatalog.value = [];
  providerModelSelected.value = {};
  providerModelDisplayNames.value = {};
  providerModelsError.value = "";
  providerFormName.value = provider?.name || "";
  providerFormBaseURL.value = provider?.base_url || "";
  providerFormAPIKey.value = "";
  providerFormHeaders.value = (provider?.headers || []).map((header) => ({ ...header }));
  providerFormType.value = provider?.provider || "openai";
  providerFormEnabled.value = provider?.enabled ?? true;
  providerFormError.value = "";
  providerFormTestSuccess.value = "";
  isProviderDialogOpen.value = true;
}

function openProviderModelsDialog(provider: ManagedProvider) {
	editingProvider.value = null;
	providerModelTarget.value = provider;
	providerDialogStep.value = "models";
	resetProviderModelSearch();
	providerModelCatalog.value = [];
	providerModelSelected.value = {};
	providerModelDisplayNames.value = {};
	providerModelsError.value = "";
	isProviderDialogOpen.value = true;
	void loadProviderDialogModels(provider);
}

function closeProviderDialog() {
  if (providerFormSaving.value || providerFormTesting.value || providerModelsSaving.value) return;
  isProviderDialogOpen.value = false;
  editingProvider.value = null;
  providerModelTarget.value = null;
  providerDialogStep.value = "details";
  resetProviderModelSearch();
  providerModelCatalog.value = [];
  providerModelSelected.value = {};
  providerModelDisplayNames.value = {};
  providerModelsError.value = "";
  providerFormError.value = "";
  providerFormTestSuccess.value = "";
  providerFormHeaders.value = [];
}

function openProviderModelEditDialog(provider: ManagedProvider, model: ModelInfo) {
  providerModelEditProvider.value = provider;
  providerModelEditCurrentID.value = model.model;
  providerModelEditID.value = model.model;
  providerModelEditDisplayName.value = "";
  providerModelEditDescription.value = model.description || "";
  providerModelEditInitialDescription.value = model.description || "";
  providerModelEditPlaceholder.value = providerModelLabel(model);
  providerModelEditError.value = "";
  isProviderModelEditOpen.value = true;
}

function closeProviderModelEditDialog() {
  if (providerModelEditSaving.value) return;
  isProviderModelEditOpen.value = false;
  providerModelEditProvider.value = null;
  providerModelEditCurrentID.value = "";
  providerModelEditID.value = "";
  providerModelEditDisplayName.value = "";
  providerModelEditDescription.value = "";
  providerModelEditInitialDescription.value = "";
  providerModelEditPlaceholder.value = "";
  providerModelEditError.value = "";
}

async function saveProviderModelEdit() {
  const provider = providerModelEditProvider.value;
  const currentID = providerModelEditCurrentID.value.trim();
  const nextID = providerModelEditID.value.trim();
  if (!provider || !currentID) return;
  if (!nextID) {
    providerModelEditError.value = t("settings.providerModelIDRequired");
    return;
  }

  providerModelEditSaving.value = true;
  providerModelEditError.value = "";
  try {
    const payload: { model?: string; display_name?: string; description?: string } = {};
    if (nextID !== currentID) {
      payload.model = nextID;
    }
    const displayName = providerModelEditDisplayName.value.trim();
    const description = providerModelEditDescription.value.trim();
    if (displayName) {
      payload.display_name = displayName;
    }
    if (description !== providerModelEditInitialDescription.value) {
      payload.description = description;
    }
    if (Object.keys(payload).length === 0) {
      closeProviderModelEditDialog();
      return;
    }
    const updated = await updateProviderManageTag(provider.id, currentID, payload);
    const currentModels = providerSelectedModels.value[provider.id] || [];
    let replaced = false;
    const nextModels = currentModels.map((model) => {
      if (model.model !== currentID) {
        return model;
      }
      replaced = true;
      return updated;
    });
    providerSelectedModels.value = {
      ...providerSelectedModels.value,
      [provider.id]: replaced ? nextModels : [...nextModels, updated],
    };
    notifyProvidersChanged();
    providerModelEditSaving.value = false;
    closeProviderModelEditDialog();
  } catch (err: any) {
    providerModelEditError.value = err?.message || t("settings.providerModelUpdateFailed");
  } finally {
    if (providerModelEditSaving.value) {
      providerModelEditSaving.value = false;
    }
  }
}

async function loadProviderDialogModels(provider: ManagedProvider, defaultModelID = "") {
  providerModelsLoading.value = true;
  providerModelsError.value = "";
  try {
    const [catalogResp, selected] = await Promise.all([
      getProviderManageTagsResult(provider.id),
      getProviderSelectedTags(provider.id),
    ]);
    const catalog = catalogResp.models;
    const selectedIDs = new Set(selected.map((model) => model.origin || model.model));
    const defaultNames = Object.fromEntries(catalog.map((model) => [model.model, defaultProviderModelDisplayName(model)] as const));
    const selectedDisplayNames = Object.fromEntries(selected.flatMap((model) => {
      const displayName = defaultProviderModelDisplayName(model).trim();
      const defaultName = (defaultNames[model.model] || model.model).trim();
      return displayName && displayName !== defaultName ? [[model.model, displayName] as const] : [];
    }));
    providerModelCatalog.value = catalog;
    providerModelRemoteSearch.value = catalogResp.remoteSearch;
    providerModelSearchResults.value = null;
    providerModelSelected.value = Object.fromEntries(
      catalog.map((model) => [model.model, selectedIDs.has(model.model) || model.model === defaultModelID]),
    );
    providerModelDisplayNames.value = selectedDisplayNames;
  } catch (err: any) {
    providerModelCatalog.value = [];
    providerModelRemoteSearch.value = false;
    providerModelSearchResults.value = null;
    providerModelSelected.value = {};
    providerModelDisplayNames.value = {};
    providerModelsError.value = err?.message || t("settings.providerModelsLoadFailed");
  } finally {
    providerModelsLoading.value = false;
  }
}

function changeProviderModelSearch(value: string) {
  providerModelSearch.value = value;
  providerModelSearchError.value = "";
  if (providerModelSearchTimer !== undefined) {
    window.clearTimeout(providerModelSearchTimer);
    providerModelSearchTimer = undefined;
  }
  const requestID = ++providerModelSearchRequestID;
  const query = value.trim();
  if (!query || !providerModelRemoteSearch.value) {
    providerModelSearchResults.value = null;
    providerModelSearching.value = false;
    return;
  }
  const target = providerModelTarget.value;
  if (!target) {
    providerModelSearching.value = false;
    return;
  }
  providerModelSearching.value = true;
  providerModelSearchTimer = window.setTimeout(async () => {
    providerModelSearchTimer = undefined;
    try {
      const resp = await getProviderManageTagsResult(target.id, { q: query });
      if (requestID !== providerModelSearchRequestID) return;
      providerModelSearchResults.value = resp.models;
    } catch (err: any) {
      if (requestID !== providerModelSearchRequestID) return;
      providerModelSearchResults.value = [];
      providerModelSearchError.value = err?.message || t("settings.providerModelsSearchFailed");
    } finally {
      if (requestID === providerModelSearchRequestID) {
        providerModelSearching.value = false;
      }
    }
  }, 250);
}

async function testProviderForm() {
  const name = providerFormName.value.trim();
  const baseURL = providerFormBaseURL.value.trim();
  const apiKey = providerFormAPIKey.value.trim();
  const headers = providerFormHeaders.value
    .map((header) => ({ name: header.name.trim(), value: header.value.trim() }))
    .filter((header) => header.name && header.value);
  if (!name || !baseURL) {
    providerFormError.value = t("settings.providerNameURLRequired");
    return;
  }

  providerFormTesting.value = true;
  providerFormError.value = "";
  providerFormTestSuccess.value = "";
  try {
    await validateProvider({
      id: editingProvider.value?.id,
      name,
      base_url: baseURL,
      api_key: apiKey || undefined,
      provider: providerFormType.value.trim() || "openai",
      enabled: providerFormEnabled.value,
      headers,
      probe: true,
    });
    providerFormTestSuccess.value = t("settings.providerTestSucceeded");
  } catch (err: any) {
    providerFormError.value = err?.message || t("settings.providerTestFailed");
  } finally {
    providerFormTesting.value = false;
  }
}

async function saveProviderForm() {
  const name = providerFormName.value.trim();
  const baseURL = providerFormBaseURL.value.trim();
  const apiKey = providerFormAPIKey.value.trim();
  const providerType = providerFormType.value.trim() || "openai";
  const enabled = providerFormEnabled.value;
  const headers = providerFormHeaders.value
    .map((header) => ({ name: header.name.trim(), value: header.value.trim() }))
    .filter((header) => header.name && header.value);

  if (!name || !baseURL) {
    providerFormError.value = t("settings.providerNameURLRequired");
    return;
  }

  providerFormSaving.value = true;
  providerFormError.value = "";
  providerFormTestSuccess.value = "";
  try {
    await validateProvider({
      id: editingProvider.value?.id,
      name,
      base_url: baseURL,
      api_key: apiKey || undefined,
      provider: providerType,
      enabled,
      headers,
    });
    let savedProvider: ThirdPartyProvider;
    if (editingProvider.value) {
      savedProvider = await updateProvider(editingProvider.value.id, {
        name,
        base_url: baseURL,
        api_key: apiKey || undefined,
        provider: providerType,
        enabled,
        headers,
      });
    } else {
      savedProvider = await createProvider({
        name,
        base_url: baseURL,
        api_key: apiKey,
        provider: providerType,
        enabled,
        headers,
      });
    }
    await fetchProviderOptions();
    notifyProvidersChanged();
    isProviderDialogOpen.value = false;
    openServiceCatalog(savedProvider);
  } catch (err: any) {
    providerFormError.value = err?.message || t("settings.providerSaveFailed");
  } finally {
    providerFormSaving.value = false;
  }
}

async function saveProviderModels() {
  const provider = providerModelTarget.value;
  if (!provider) return;
  providerModelsSaving.value = true;
  providerModelsError.value = "";
  try {
    const seen = new Set<string>();
    const selectedIDs: string[] = [];
    for (const model of providerModelCatalog.value) {
      if (providerModelSelected.value[model.model] && !seen.has(model.model)) {
        seen.add(model.model);
        selectedIDs.push(model.model);
      }
    }
    for (const modelID of Object.keys(providerModelSelected.value)) {
      if (providerModelSelected.value[modelID] && !seen.has(modelID)) {
        seen.add(modelID);
        selectedIDs.push(modelID);
      }
    }
    const selected: ProviderTagModelSelection[] = selectedIDs.map((modelID) => ({
      model: modelID,
      display_name: (providerModelDisplayNames.value[modelID] || "").trim() || undefined,
    }));
    await replaceProviderManageTags(provider.id, selected);
    await fetchProviderOptions();
    notifyProvidersChanged();
    isProviderDialogOpen.value = false;
    editingProvider.value = null;
    providerModelTarget.value = null;
    providerDialogStep.value = "details";
    resetProviderModelSearch();
  } catch (err: any) {
    providerModelsError.value = err?.message || t("settings.providerModelsSaveFailed");
  } finally {
    providerModelsSaving.value = false;
  }
}

function toggleProviderModel(modelID: string, checked: boolean) {
  providerModelSelected.value = {
    ...providerModelSelected.value,
    [modelID]: checked,
  };
}

function selectAllProviderModels() {
  const models = visibleProviderModels();
  providerModelSelected.value = {
    ...providerModelSelected.value,
    ...Object.fromEntries(models.map((model) => [model.model, true])),
  };
}

function invertProviderModels() {
  const models = visibleProviderModels();
  providerModelSelected.value = {
    ...providerModelSelected.value,
    ...Object.fromEntries(models.map((model) => [model.model, !providerModelSelected.value[model.model]])),
  };
}

function changeProviderModelDisplayName(modelID: string, value: string) {
  providerModelDisplayNames.value = {
    ...providerModelDisplayNames.value,
    [modelID]: value,
  };
}

const providerTogglePending = signal<Record<string, boolean>>({});

async function toggleProviderEnabled(provider: ManagedProvider) {
  if (providerTogglePending.value[provider.id]) return;
  providerTogglePending.value = { ...providerTogglePending.value, [provider.id]: true };
  providersError.value = "";
  try {
    if (provider.builtIn) {
      const settings = await saveSettings({ cloud_provider_enabled: !provider.enabled });
      cloudManagedProvider.value = cloudProviderFromSettings(settings);
    } else {
      await updateProvider(provider.id, { enabled: !provider.enabled });
      providers.value = providers.value.map((p) =>
        p.id === provider.id ? { ...p, enabled: !p.enabled } : p
      );
    }
    notifyProvidersChanged();
  } catch (err: any) {
    providersError.value = err?.message || t("settings.providerSaveFailed");
  } finally {
    providerTogglePending.value = { ...providerTogglePending.value, [provider.id]: false };
  }
}

async function removeProvider(provider: ThirdPartyProvider) {
  if (!confirm(t("settings.providerDeleteConfirm", provider.name))) return;
  providersError.value = "";
  try {
    await deleteProvider(provider.id);
    providers.value = providers.value.filter((item) => item.id !== provider.id);
    notifyProvidersChanged();
  } catch (err: any) {
    providersError.value = err?.message || t("settings.providerDeleteFailed");
  }
}



function toggleLocalAPIUsageKey(keyID: string) {
  const expanded = localAPIUsageExpandedKeys.value;
  localAPIUsageExpandedKeys.value = { ...expanded, [keyID]: !expanded[keyID] };
}

function selectLocalAPIUsagePeriod(period: UsagePeriod) {
  localAPIUsagePeriod.value = period;
  void fetchLocalAPIUsage(period);
}

function selectLocalAPIUsageProvider(provider: string) {
  localAPIUsageProvider.value = provider;
  void fetchLocalAPIUsage(localAPIUsagePeriod.value, provider);
}

function copySnippet(value: string) {
  void navigator.clipboard?.writeText(value);
  copiedSnippet.value = value;
  window.setTimeout(() => {
    if (copiedSnippet.value === value) {
      copiedSnippet.value = "";
    }
  }, 1500);
}

export function AIGateway() {
  void locale.value;

  useEffect(() => {
    void fetchLocalAPIKeys();
    void fetchLocalAPIUsage();
    void fetchProviderOptions();
  }, []);

  return (
    <div class="page-shell">
      <div class="mb-6 overflow-hidden rounded-3xl border border-indigo-100 bg-gradient-to-br from-indigo-50 via-white to-sky-50 p-7">
        <div class="flex flex-col gap-5 lg:flex-row lg:items-end lg:justify-between">
          <div>
            <p class="text-xs font-semibold uppercase tracking-[0.28em] text-indigo-500">{t("gateway.eyebrow")}</p>
            <h1 class="mt-3 text-3xl font-bold tracking-tight text-gray-950">{t("gateway.title")}</h1>
            <p class="mt-2 max-w-2xl text-sm leading-6 text-gray-600">{t("gateway.subtitle")}</p>
          </div>
          <GatewaySnapshot />
        </div>
      </div>

      <div class="mb-6 inline-flex rounded-2xl border border-gray-200 bg-white p-1 shadow-sm">
        <GatewayTabButton tab="pools" label={t("services.title")} />
        <GatewayTabButton tab="providers" label={t("gateway.tabProviders")} />
        <GatewayTabButton tab="apiKeys" label={t("settings.tabAPIKeys")} />
        <GatewayTabButton tab="usage" label={t("settings.tabUsage")} />
      </div>

      {activeGatewayTab.value === "apiKeys" && <LocalAPIKeysSection />}
      {activeGatewayTab.value === "providers" && <ProvidersSection />}
      {activeGatewayTab.value === "pools" && <ModelServices providers={providerCards()} catalogRequest={serviceCatalogSource.value} onCatalogOpened={() => { serviceCatalogSource.value = { ...serviceCatalogSource.value, serial: 0 }; }} onChanged={async () => { await fetchProviderOptions(); notifyProvidersChanged(); }} />}
      {activeGatewayTab.value === "usage" && <UsageStatisticsSection />}
      <LocalAPIKeyDialog
        open={isLocalAPIKeyDialogOpen.value}
        name={localAPIKeyName.value}
        createdKey={localAPIKeyCreated.value}
        error={localAPIKeysError.value}
        saving={localAPIKeySaving.value}
        onClose={closeLocalAPIKeyDialog}
        onSave={() => void createLocalKey()}
        onChangeName={(value) => (localAPIKeyName.value = value)}
      />
      <ProviderDialog
        open={isProviderDialogOpen.value}
        editing={!!editingProvider.value}
        step={providerDialogStep.value}
        name={providerFormName.value}
        baseURL={providerFormBaseURL.value}
        apiKey={providerFormAPIKey.value}
        headers={providerFormHeaders.value}
        providerType={providerFormType.value}
        enabled={providerFormEnabled.value}
        error={providerFormError.value}
        saving={providerFormSaving.value}
        testing={providerFormTesting.value}
        testSuccess={providerFormTestSuccess.value}
        modelTarget={providerModelTarget.value}
        modelCatalog={providerModelCatalog.value}
        visibleModels={visibleProviderModels()}
        modelSearch={providerModelSearch.value}
        modelRemoteSearch={providerModelRemoteSearch.value}
        modelsSearching={providerModelSearching.value}
        modelsSearchError={providerModelSearchError.value}
        modelSelected={providerModelSelected.value}
        modelDisplayNames={providerModelDisplayNames.value}
        modelsLoading={providerModelsLoading.value}
        modelsSaving={providerModelsSaving.value}
        modelsError={providerModelsError.value}
        onClose={closeProviderDialog}
        onTest={() => void testProviderForm()}
        onSave={() => void saveProviderForm()}
        onSaveModels={() => void saveProviderModels()}
        onChangeModelSearch={changeProviderModelSearch}
        onToggleModel={toggleProviderModel}
        onSelectAllModels={selectAllProviderModels}
        onInvertModels={invertProviderModels}
        onChangeModelDisplayName={changeProviderModelDisplayName}
        onChangeName={(value) => (providerFormName.value = value)}
        onChangeBaseURL={(value) => (providerFormBaseURL.value = value)}
        onChangeAPIKey={(value) => (providerFormAPIKey.value = value)}
        onChangeHeaders={(headers) => (providerFormHeaders.value = headers)}
        onChangeProviderType={(value) => {
          providerFormType.value = value;
          const option = providerTypes.find((item) => item.value === value);
          if (option) {
            if (option.name) providerFormName.value = option.name;
            if (option.baseURL) providerFormBaseURL.value = option.baseURL;
          }
        }}
        onChangeEnabled={(value) => (providerFormEnabled.value = value)}
      />
      <ProviderModelEditDialog
        open={isProviderModelEditOpen.value}
        modelID={providerModelEditID.value}
        displayName={providerModelEditDisplayName.value}
        description={providerModelEditDescription.value}
        displayNamePlaceholder={providerModelEditPlaceholder.value}
        error={providerModelEditError.value}
        saving={providerModelEditSaving.value}
        onClose={closeProviderModelEditDialog}
        onSave={() => void saveProviderModelEdit()}
        onChangeModelID={(value) => (providerModelEditID.value = value)}
        onChangeDisplayName={(value) => (providerModelEditDisplayName.value = value)}
        onChangeDescription={(value) => (providerModelEditDescription.value = value)}
      />
      {gatewayAPIInfoTarget.value && (
        <ApiInfoDialog
          source={gatewayAPIInfoTarget.value.targetID === "csghub" ? "cloud" : gatewayAPIInfoTarget.value.targetID === "local" ? "local" : `provider:${gatewayAPIInfoTarget.value.targetID}`}
          model={gatewayAPIInfoTarget.value.model.model}
          pipelineTag={gatewayAPIInfoTarget.value.model.pipeline_tag}
          isVision={isGatewayVisionModel(gatewayAPIInfoTarget.value.model)}
          isEmbedding={isGatewayEmbeddingModel(gatewayAPIInfoTarget.value.model)}
          isASR={isGatewayASRModel(gatewayAPIInfoTarget.value.model)}
          isDecision={Boolean(gatewayAPIInfoTarget.value.decisionsSupported && gatewayAPIInfoTarget.value.model.typed_decisions)}
          isDecisionOnly={Boolean(gatewayAPIInfoTarget.value.decisionsSupported && gatewayAPIInfoTarget.value.model.decision_only)}
          onClose={() => (gatewayAPIInfoTarget.value = null)}
        />
      )}
    </div>
  );
}

function GatewaySnapshot() {
  const authEnabled = localAPIKeys.value?.auth_enabled || false;
  const keyCount = localAPIKeys.value?.keys.length || 0;
  return (
    <div class="grid min-w-[18rem] grid-cols-3 gap-3 rounded-2xl border border-white/80 bg-white/80 p-3 shadow-sm backdrop-blur">
      <SnapshotItem label={t("gateway.snapshotAuth")} value={authEnabled ? t("settings.localAPIAuthOn") : t("settings.localAPIAuthOff")} />
      <SnapshotItem label={t("gateway.snapshotKeys")} value={formatNumber(keyCount)} />
      <SnapshotItem label={t("gateway.snapshotProtocols")} value="3" />
    </div>
  );
}

function SnapshotItem({ label, value }: { label: string; value: string }) {
  return (
    <div class="rounded-xl bg-gray-50 px-3 py-2">
      <p class="text-[11px] font-medium text-gray-400">{label}</p>
      <p class="mt-1 truncate text-sm font-semibold text-gray-900">{value}</p>
    </div>
  );
}

function GatewayTabButton({ tab, label }: { tab: GatewayTab; label: string }) {
  const active = activeGatewayTab.value === tab;
  return (
    <button
      type="button"
      onClick={() => { activeGatewayTab.value = tab; serviceCatalogSource.value = { ...serviceCatalogSource.value, serial: 0 }; }}
      class={`rounded-xl px-5 py-2 text-sm font-medium transition-colors ${
        active
          ? "bg-indigo-600 text-white shadow-sm"
          : "text-gray-600 hover:bg-gray-50 hover:text-gray-900"
      }`}
    >
      {label}
    </button>
  );
}

function ProtocolTabButton({ tab, label }: { tab: ProtocolTab; label: string }) {
  const active = activeProtocolTab.value === tab;
  return (
    <button
      type="button"
      onClick={() => (activeProtocolTab.value = tab)}
      class={`rounded-xl px-5 py-2 text-sm font-medium transition-colors ${
        active
          ? "bg-indigo-600 text-white shadow-sm"
          : "text-gray-600 hover:bg-gray-50 hover:text-gray-900"
      }`}
    >
      {label}
    </button>
  );
}

function LocalAPIKeysSection() {
  const keys = localAPIKeys.value?.keys || [];
  const authEnabled = localAPIKeys.value?.auth_enabled || false;
  const origin = useRuntimeAPIOrigin();
  const openAIBaseURL = `${origin}/ai-gateway/v1`;
  const anthropicBaseURL = `${origin}/ai-gateway`;
  const openAICurl = `curl ${openAIBaseURL}/chat/completions \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer <API_KEY>" \\
  -d '{"model":"<SERVICE_ID>","messages":[{"role":"user","content":"Hello"}]}'`;
  const anthropicCurl = `curl ${anthropicBaseURL}/v1/messages \\
  -H "Content-Type: application/json" \\
  -H "x-api-key: <API_KEY>" \\
  -d '{"model":"<SERVICE_ID>","max_tokens":1024,"messages":[{"role":"user","content":"Hello"}]}'`;
  const responsesBaseURL = `${origin}/ai-gateway/v1`;
  const responsesCurl = `curl ${responsesBaseURL}/responses \\
  -H "Content-Type: application/json" \\
  -H "Authorization: Bearer <API_KEY>" \\
  -d '{"model":"<SERVICE_ID>","input":"Hello"}'`;

  return (
    <div class="space-y-6">
      <div>
        <section class="rounded-2xl border border-gray-200 bg-white p-5 shadow-sm">
          <div class="flex items-start justify-between gap-4">
            <div>
              <p class="text-sm font-semibold text-gray-900">{t("settings.localAPIAuth")}</p>
              <p class="mt-1 text-sm leading-6 text-gray-500">{t("settings.localAPIAuthDesc")}</p>
            </div>
            <label class="relative inline-flex cursor-pointer items-center">
              <input
                type="checkbox"
                checked={authEnabled}
                disabled={localAPIKeySaving.value}
                onChange={(e) => void toggleLocalAPIAuth((e.target as HTMLInputElement).checked)}
                class="peer sr-only"
              />
              <div class="h-6 w-11 rounded-full bg-gray-200 transition-all after:absolute after:left-[2px] after:top-[2px] after:h-5 after:w-5 after:rounded-full after:border after:border-gray-300 after:bg-white after:shadow-sm after:transition-all after:content-[''] peer-checked:bg-indigo-600 peer-checked:after:translate-x-full peer-checked:after:border-white peer-focus:outline-none peer-focus:ring-2 peer-focus:ring-indigo-300 peer-disabled:cursor-not-allowed peer-disabled:opacity-60" />
            </label>
          </div>
          <div class="mt-5 rounded-xl border border-gray-100 bg-gray-50 px-4 py-3">
            <p class="text-xs font-medium uppercase tracking-wide text-gray-400">{t("gateway.authStatus")}</p>
            <p class={`mt-1 text-sm font-semibold ${authEnabled ? "text-indigo-700" : "text-gray-700"}`}>
              {authEnabled ? t("settings.localAPIAuthOn") : t("settings.localAPIAuthOff")}
            </p>
          </div>
        </section>
      </div>

      <section class="rounded-2xl border border-gray-200 bg-white shadow-sm">
        <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-100 px-5 py-4">
          <div>
            <h2 class="text-sm font-semibold text-gray-900">{t("gateway.keyListTitle")}</h2>
            <p class="mt-1 text-sm text-gray-500">{t("gateway.keyListDesc")}</p>
          </div>
          <div class="flex items-center gap-2">
            <span class="rounded-full bg-indigo-50 px-3 py-1 text-xs font-medium text-indigo-700">
              {t("gateway.keyCount", formatNumber(keys.length))}
            </span>
            <button
              type="button"
              onClick={openLocalAPIKeyDialog}
              class="rounded-lg bg-indigo-600 px-3 py-1.5 text-xs font-medium text-white transition-colors hover:bg-indigo-700"
            >
              {t("settings.localAPIKeyAdd")}
            </button>
          </div>
        </div>
        {localAPIKeysError.value && !isLocalAPIKeyDialogOpen.value && <p class="px-5 pt-4 text-sm text-red-600">{localAPIKeysError.value}</p>}
        {localAPIKeysLoading.value ? (
          <p class="p-5 text-sm text-gray-500">...</p>
        ) : keys.length === 0 ? (
          <p class="p-5 text-sm text-gray-400">{t("settings.localAPIKeysEmpty")}</p>
        ) : (
          <div class="divide-y divide-gray-100">
            {keys.map((key) => (
              <div key={key.id} class="flex flex-col gap-4 px-5 py-4 sm:flex-row sm:items-center sm:justify-between">
                <div class="min-w-0">
                  <p class="truncate text-sm font-semibold text-gray-900">{key.name}</p>
                  <div class="mt-2 flex flex-wrap gap-2 text-xs">
                    <span class="rounded-full bg-gray-100 px-2.5 py-1 font-mono text-gray-600">{key.prefix}</span>
                    <span class="rounded-full bg-gray-50 px-2.5 py-1 text-gray-500">{t("settings.localAPIKeyLastUsed", formatDateTime(key.last_used_at))}</span>
                  </div>
                </div>
                <button
                  type="button"
                  onClick={() => void removeLocalKey(key.id)}
                  disabled={localAPIKeyDeleting.value === key.id}
                  class="self-start rounded-lg border border-red-200 px-3 py-1.5 text-xs font-medium text-red-600 transition-colors hover:bg-red-50 disabled:cursor-not-allowed disabled:opacity-60 sm:self-center"
                >
                  {localAPIKeyDeleting.value === key.id ? "..." : t("settings.localAPIKeyDelete")}
                </button>
              </div>
            ))}
          </div>
        )}
      </section>

      <section class="rounded-2xl border border-gray-200 bg-white p-5 shadow-sm">
        <div class="flex flex-col gap-1">
          <h2 class="text-sm font-semibold text-gray-900">{t("settings.localAPIBaseURL")}</h2>
          <p class="text-sm text-gray-500">{t("settings.localAPIBaseURLDesc")}</p>
        </div>
        <div class="mt-5 inline-flex rounded-2xl border border-gray-200 bg-white p-1 shadow-sm">
          <ProtocolTabButton tab="openai" label={t("settings.localAPIBaseURLOpenAI")} />
          <ProtocolTabButton tab="anthropic" label={t("settings.localAPIBaseURLAnthropic")} />
          <ProtocolTabButton tab="responses" label={t("settings.localAPIBaseURLResponses")} />
        </div>
        <div class="mt-4">
          {activeProtocolTab.value === "openai" && <EndpointCard label={t("settings.localAPIBaseURLOpenAI")} value={openAIBaseURL} example={openAICurl} />}
          {activeProtocolTab.value === "anthropic" && <EndpointCard label={t("settings.localAPIBaseURLAnthropic")} value={anthropicBaseURL} example={anthropicCurl} />}
          {activeProtocolTab.value === "responses" && <EndpointCard label={t("settings.localAPIBaseURLResponses")} value={responsesBaseURL} example={responsesCurl} />}
        </div>
      </section>
    </div>
  );
}

function LocalAPIKeyDialog({
  open,
  name,
  createdKey,
  error,
  saving,
  onClose,
  onSave,
  onChangeName,
}: {
  open: boolean;
  name: string;
  createdKey: string;
  error: string;
  saving: boolean;
  onClose: () => void;
  onSave: () => void;
  onChangeName: (value: string) => void;
}) {
  if (!open) return null;
  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-gray-900/40 px-4" onClick={onClose}>
      <div class="w-full max-w-md rounded-2xl bg-white shadow-2xl" onClick={(e) => e.stopPropagation()}>
        <div class="border-b border-gray-100 px-6 py-5">
          <h2 class="text-lg font-semibold text-gray-900">{t("gateway.createKeyTitle")}</h2>
          <p class="mt-1 text-sm text-gray-500">{t("settings.localAPIKeysDesc")}</p>
        </div>
        <div class="space-y-4 px-6 py-5">
          <div>
            <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.localAPIKeyName")}</label>
            <input
              class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
              value={name}
              onInput={(e) => onChangeName((e.target as HTMLInputElement).value)}
              placeholder={t("settings.localAPIKeyNamePlaceholder")}
              disabled={saving || !!createdKey}
            />
          </div>
          {createdKey && (
            <div class="rounded-xl border border-amber-200 bg-amber-50 p-4">
              <p class="text-sm font-semibold text-amber-900">{t("settings.localAPIKeyCreated")}</p>
              <div class="mt-2 flex gap-2">
                <input
                  readOnly
                  class="min-w-0 flex-1 rounded-lg border border-amber-200 bg-white px-3 py-2 text-sm font-mono text-amber-900"
                  value={createdKey}
                  onFocus={(e) => (e.target as HTMLInputElement).select()}
                />
                <button
                  type="button"
                  onClick={() => copySnippet(createdKey)}
                  class="rounded-lg border border-amber-200 bg-white px-3 py-2 text-sm text-amber-900 hover:bg-amber-100"
                >
                  {copiedSnippet.value === createdKey ? t("settings.copied") : t("settings.copy")}
                </button>
              </div>
              <p class="mt-2 text-xs text-amber-800">{t("settings.localAPIKeyCreatedHint")}</p>
            </div>
          )}
          {error && <p class="text-sm text-red-600">{error}</p>}
        </div>
        <div class="flex justify-end gap-3 border-t border-gray-100 px-6 py-4">
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            class="rounded-lg border border-gray-200 px-4 py-2 text-sm text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-60"
          >
            {createdKey ? t("dash.close") : t("upgrade.cancel")}
          </button>
          {!createdKey && (
            <button
              type="button"
              onClick={onSave}
              disabled={saving}
              class="rounded-lg bg-indigo-600 px-4 py-2 text-sm text-white transition-colors hover:bg-indigo-700 disabled:opacity-60"
            >
              {saving ? "..." : t("settings.localAPIKeyCreate")}
            </button>
          )}
        </div>
      </div>
    </div>
  );
}

function EndpointCard({ label, value, example }: { label: string; value: string; example: string }) {
  return (
    <div class="rounded-xl border border-gray-100 bg-gray-50 p-4">
      <div class="mb-2 flex items-center justify-between gap-3">
        <span class="text-xs font-semibold uppercase tracking-wide text-gray-400">{label}</span>
        <button
          type="button"
          onClick={() => copySnippet(value)}
          class="rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50"
        >
          {copiedSnippet.value === value ? t("settings.copied") : t("settings.copy")}
        </button>
      </div>
      <input
        readOnly
        class="w-full rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm font-mono text-gray-800"
        value={value}
        onFocus={(e) => (e.target as HTMLInputElement).select()}
      />
      <div class="mt-4 rounded-lg border border-gray-200 bg-white p-3">
        <div class="mb-2 flex items-center justify-between gap-3">
          <span class="text-xs font-medium text-gray-400">{t("settings.localAPIAccessMethod")}</span>
          <button
            type="button"
            onClick={() => copySnippet(example)}
            class="rounded-lg border border-gray-200 px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50"
          >
            {copiedSnippet.value === example ? t("settings.copied") : t("settings.copy")}
          </button>
        </div>
        <pre class="overflow-x-auto whitespace-pre-wrap break-words text-xs leading-5 text-gray-700"><code>{example}</code></pre>
      </div>
    </div>
  );
}

function ProvidersSection() {
	const { route } = useLocation();
	const cards = providerCards();
  return (
    <section class="rounded-2xl border border-gray-200 bg-white shadow-sm">
      <div class="flex flex-col gap-4 border-b border-gray-100 px-5 py-5 lg:flex-row lg:items-center lg:justify-between">
        <div>
          <h2 class="text-base font-semibold text-gray-900">{t("settings.providers")}</h2>
          <p class="mt-1 text-sm text-gray-500">{t("settings.providersDesc")}</p>
        </div>
        <div class="flex flex-wrap items-center gap-3">
          <span class="rounded-full bg-indigo-50 px-3 py-1 text-xs font-medium text-indigo-700">
            {t("settings.providersConfigured", providers.value.length)}
          </span>
          <button
            type="button"
            onClick={() => openProviderDialog()}
            class="rounded-xl bg-indigo-600 px-4 py-2.5 text-sm font-medium text-white shadow-sm transition-colors hover:bg-indigo-700"
          >
            {t("settings.providerAdd")}
          </button>
        </div>
      </div>
      {providersError.value && <p class="px-5 pt-4 text-sm text-red-600">{providersError.value}</p>}
      <div class="grid gap-4 p-5 lg:grid-cols-2">
        {providersLoading.value ? (
          <p class="text-sm text-gray-500">...</p>
				) : cards.length === 0 ? (
          <div class="rounded-2xl border border-dashed border-gray-200 p-6 text-center lg:col-span-2">
            <p class="text-sm font-medium text-gray-700">{t("settings.providersEmpty")}</p>
            <p class="mt-1 text-sm text-gray-500">{t("settings.providersHint")}</p>
          </div>
        ) : (
					cards.map((provider) => {
            const selectedModels = providerSelectedModels.value[provider.id] || [];
            const actionsDisabled = !provider.enabled || !!providerTogglePending.value[provider.id];
            return (
              <div key={provider.id} class="rounded-2xl border border-gray-100 bg-gray-50 p-4">
                <div class="flex items-start justify-between gap-3">
                  <div class="min-w-0">
                    <div class="flex min-w-0 flex-wrap items-center gap-2">
                      <h3 class="truncate text-sm font-semibold text-gray-900">{provider.name}</h3>
                      <span class={`rounded-full px-2 py-0.5 text-[11px] font-medium ${provider.enabled ? "bg-emerald-50 text-emerald-700" : "bg-gray-100 text-gray-500"}`}>
                        {provider.enabled ? t("settings.providerEnabled") : t("settings.providerDisabled")}
                      </span>
										{provider.builtIn && (
											<span class="rounded-full bg-sky-50 px-2 py-0.5 text-[11px] font-medium text-sky-700">
												{t("settings.providerBuiltIn")}
											</span>
										)}
										{provider.id === "csghub" && (
											<a
												href="/pricing"
												onClick={(event) => {
													event.preventDefault();
													route("/pricing");
												}}
												class="text-xs font-medium text-indigo-600 hover:underline"
											>
												{t("nav.pricing")}
											</a>
										)}
                    </div>
                    <p class="mt-1 truncate text-xs text-gray-500">{provider.base_url}</p>
                    <p class="mt-1 text-[11px] uppercase tracking-wide text-gray-400">{provider.provider || "openai"}</p>
                  </div>
									<label class="relative inline-flex shrink-0 cursor-pointer items-center">
										<input
											type="checkbox"
											checked={provider.enabled}
                      disabled={providerTogglePending.value[provider.id]}
                      aria-label={t("settings.providerToggle", provider.name)}
											onChange={() => void toggleProviderEnabled(provider)}
											class="peer sr-only"
										/>
										<div class="h-5 w-9 rounded-full bg-gray-200 transition-all after:absolute after:left-[2px] after:top-[2px] after:h-4 after:w-4 after:rounded-full after:border after:border-gray-300 after:bg-white after:transition-all after:content-[''] peer-checked:bg-indigo-600 peer-checked:after:translate-x-full peer-checked:after:border-white peer-focus:outline-none peer-focus:ring-2 peer-focus:ring-indigo-300" />
									</label>
                </div>
                <fieldset disabled={actionsDisabled} title={actionsDisabled ? t("settings.providerEnableFirst") : undefined} class="min-w-0 [&_button:disabled]:cursor-not-allowed [&_button:disabled]:opacity-40">
                <div class="mt-4 rounded-xl bg-white p-3">
                  <p class="mb-3 text-xs text-gray-500">{t("services.providerUsage", providerPools.value.filter(pool => pool.members.some(member => member.source === (provider.builtIn ? "cloud" : `provider:${provider.id}`))).length)}</p>
                  <details><summary class="cursor-pointer text-xs text-gray-500">{t("services.legacyModels", selectedModels.length)}</summary>
                  <div class="mb-2 flex items-center justify-between gap-2">
                    <span class="text-xs font-medium text-gray-400">{t("gateway.providerModels")}</span>
                    <span class="text-xs text-gray-400">{selectedModels.length}</span>
                  </div>
                  {selectedModels.length === 0 ? (
                    <span class="text-xs text-gray-400">{t("settings.providerModelsNoneSelected")}</span>
                  ) : (
                    <div class="grid max-h-40 gap-1.5 overflow-y-auto pr-1">
                      {selectedModels.map((model) => (
                        <div key={model.model} class="min-w-0 rounded-lg bg-indigo-50 px-2 py-1.5">
                          <div class="flex min-w-0 items-start justify-between gap-2">
                            <div class="min-w-0">
                              <p class="truncate text-xs font-medium text-indigo-700">{providerModelLabel(model)}</p>
                              <p class="truncate text-[11px] text-indigo-500">{model.model}</p>
                            </div>
                            <div class="flex shrink-0 items-center gap-1">
                              <button
                                type="button"
                                onClick={() => openGatewayAPIInfo(provider.id, model, provider.source === "cloud")}
                                title={t("settings.providerCallMethod")}
                                class="rounded border border-indigo-100 bg-white/70 px-2 py-1 text-[11px] text-indigo-700 transition-colors hover:bg-white"
                              >
                                {t("settings.providerCallMethod")}
                              </button>
                              <button
                                type="button"
                                onClick={() => openProviderModelEditDialog(provider, model)}
                                title={t("settings.providerModelEdit")}
                                aria-label={t("settings.providerModelEdit")}
                                class="rounded border border-indigo-100 bg-white/70 p-1 text-indigo-700 transition-colors hover:bg-white"
                              >
                                <svg class="h-3.5 w-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
                                  <path stroke-linecap="round" stroke-linejoin="round" d="M16.862 4.487l1.687-1.688a1.875 1.875 0 112.652 2.652L10.582 16.07a4.5 4.5 0 01-1.897 1.13L6 18l.8-2.685a4.5 4.5 0 011.13-1.897l8.932-8.931z" />
                                  <path stroke-linecap="round" stroke-linejoin="round" d="M19.5 7.125L16.875 4.5" />
                                </svg>
                              </button>
                            </div>
                          </div>
                          <div class="mt-1">
                            <ProviderModelModalityBadges model={model} showOutputs compact />
                          </div>
                        </div>
                      ))}
                    </div>
                  )}
                  </details>
                </div>
                <div class="mt-4 flex flex-wrap justify-end gap-2">
                  <button type="button" onClick={() => openServiceCatalog(provider)} class="rounded-lg bg-indigo-600 px-3 py-1.5 text-xs text-white">{t("services.publishModels")}</button>
                  <button
                    type="button"
									onClick={() => openProviderModelsDialog(provider)}
                    class="rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50"
                  >
									{t("services.legacyManage")}
                  </button>
								{!provider.builtIn && (
									<>
										<button
											type="button"
											onClick={() => openProviderDialog(provider)}
											class="rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50"
										>
											{t("settings.providerEdit")}
										</button>
										<button
											type="button"
											onClick={() => void removeProvider(provider)}
											class="rounded-lg border border-red-200 bg-white px-3 py-1.5 text-xs text-red-600 transition-colors hover:bg-red-50"
										>
											{t("settings.providerDelete")}
										</button>
									</>
								)}
                </div>
                </fieldset>
              </div>
            );
          })
        )}
      </div>
    </section>
  );
}

function UsageStatisticsSection() {
  const usage = localAPIUsage.value;
  const rows = usage?.rows || [];
  const summary = usage?.total_summary;
  const providerOptions = [
    { value: "local", label: t("settings.apiUsageSourceLocal") },
    { value: "cloud", label: t("settings.apiUsageSourceCloud") },
    ...providers.value.map((provider) => ({
      value: provider.name.trim(),
      label: provider.name.trim(),
    })),
  ].filter((option, index, options) =>
    option.value
    && options.findIndex((candidate) => candidate.value.toLowerCase() === option.value.toLowerCase()) === index
  );

  return (
    <div>
      <div class="mb-4 flex flex-wrap items-start justify-between gap-3">
        <div>
          <h2 class="font-semibold text-gray-900">{t("settings.apiUsage")}</h2>
          <p class="mt-1 text-sm text-gray-500">{t("settings.apiUsageDesc")}</p>
        </div>
        <div class="flex flex-wrap items-center justify-end gap-3">
          <label class="flex items-center gap-2 text-xs text-gray-500">
            <span>{t("settings.apiUsageProviderFilter")}</span>
            <select
              value={localAPIUsageProvider.value}
              onChange={(event) => selectLocalAPIUsageProvider((event.currentTarget as HTMLSelectElement).value)}
              disabled={localAPIUsageLoading.value}
              class="rounded-lg border border-gray-200 bg-white px-3 py-2 text-sm text-gray-700 outline-none transition-colors focus:border-indigo-300 focus:ring-2 focus:ring-indigo-100 disabled:opacity-60"
            >
              <option value="">{t("settings.apiUsageProviderAll")}</option>
              {providerOptions.map((option) => (
                <option key={option.value} value={option.value}>{option.label}</option>
              ))}
            </select>
          </label>
          <button
            type="button"
            onClick={() => void fetchLocalAPIUsage()}
            disabled={localAPIUsageLoading.value}
            class="rounded-lg border border-gray-200 px-4 py-2 text-sm text-gray-700 transition-colors hover:bg-gray-50 disabled:cursor-not-allowed disabled:opacity-60"
          >
            {localAPIUsageLoading.value ? "..." : t("settings.apiUsageRefresh")}
          </button>
        </div>
      </div>
      <div class="mb-5 flex flex-wrap gap-2">
        <UsagePeriodButton period="week" label={t("settings.apiUsagePeriodWeek")} />
        <UsagePeriodButton period="month" label={t("settings.apiUsagePeriodMonth")} />
        <UsagePeriodButton period="year" label={t("settings.apiUsagePeriodYear")} />
      </div>
      <div class="grid gap-4 md:grid-cols-4">
        <UsageCard label={t("settings.apiUsageCumulative")} value={formatNumber(lastSummaryValue(summary, 0, usage?.totals.total_tokens || 0))} tone="orange" />
        <UsageCard label={t("settings.apiUsageLocalModels")} value={formatNumber(lastSummaryValue(summary, 1, usage?.totals.local_tokens || 0))} tone="green" />
        <UsageCard label={t("settings.apiUsageCloudModels")} value={formatNumber(lastSummaryValue(summary, 2, usage?.totals.cloud_tokens || 0))} tone="purple" />
        <UsageCard label={t("settings.apiUsageTotalHistory")} value={formatNumber(usage?.total_history || 0)} tone="blue" />
      </div>
      <UsageSummaryChart summary={summary} />
      {localAPIUsageError.value && <p class="mt-3 text-sm text-red-600">{localAPIUsageError.value}</p>}
      <div class="mb-3 mt-6 flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 class="text-sm font-semibold text-gray-900">{t("settings.apiUsageBreakdown")}</h3>
          <span class="text-xs text-gray-400">
            {t("settings.apiUsageRequests")}: {formatNumber(usage?.totals.requests || 0)}
            {(usage?.totals.pool_requests || 0) > 0 && (
              <> · {t("settings.apiUsagePoolRequests")}: {formatNumber(usage?.totals.pool_requests || 0)}
                {" · "}{t("settings.apiUsageFallbacks")}: {formatNumber(usage?.totals.fallback_count || 0)}
                {" · "}{t("settings.apiUsageLimited")}: {formatNumber(usage?.totals.limited_count || 0)}</>
            )}
          </span>
        </div>
      </div>
      <div class="overflow-hidden rounded-xl border border-gray-200 bg-white">
        {rows.length === 0 ? (
          <p class="p-4 text-sm text-gray-400">{localAPIUsageLoading.value ? "..." : t("settings.apiUsageEmpty")}</p>
        ) : (
          <div>
            <table class="w-full table-fixed divide-y divide-gray-100 text-sm">
              <thead class="bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-400">
                <tr>
                  <th class="w-[14%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageSource")}</th>
                  <th class="w-[28%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageModel")}</th>
                  <th class="w-[10%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageRequests")}</th>
                  <th class="w-[13%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageInput")}</th>
                  <th class="w-[13%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageOutput")}</th>
                  <th class="w-[13%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageTotal")}</th>
                  <th class="w-[15%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageLastUsed")}</th>
                </tr>
              </thead>
              <tbody class="divide-y divide-gray-100">
                {rows.map((row) => (
                  <tr key={`${row.api_key_id}:${row.source}:${row.model}`}>
                    <td class="truncate whitespace-nowrap px-4 py-3 text-gray-600" title={apiUsageSourceRowLabel(row.source_type, row.source_name, row.pool_name)}>
                      {apiUsageSourceRowLabel(row.source_type, row.source_name, row.pool_name)}
                    </td>
                    <td class="truncate whitespace-nowrap px-4 py-3 text-gray-600" title={row.member_model ? `${row.model} → ${row.member_model}` : row.model}>
                      {row.member_model ? `${row.model} → ${row.member_model}` : row.model}
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">
                      {formatNumber(row.requests)}
                    </td>
                    <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(row.input_tokens)}</td>
                    <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(row.output_tokens)}</td>
                    <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(row.total_tokens)}</td>
                    <td class="truncate whitespace-nowrap px-4 py-3 text-gray-500" title={formatDateTime(row.last_used_at)}>
                      {formatDateTime(row.last_used_at)}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
      <UsageKeyBreakdown usage={usage} />
    </div>
  );
}

function UsageKeyBreakdown({ usage }: { usage: LocalAPIUsageResponse | null }) {
  const keyTotals = usage?.key_totals || [];
  const rows = usage?.rows || [];
  const expanded = localAPIUsageExpandedKeys.value;
  return (
    <div>
      <div class="mb-3 mt-6 flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 class="text-sm font-semibold text-gray-900">{t("settings.apiUsageKeyBreakdown")}</h3>
          <span class="text-xs text-gray-400">{t("settings.apiUsageKeyBreakdownDesc")}</span>
        </div>
      </div>
      <div class="overflow-hidden rounded-xl border border-gray-200 bg-white">
        {keyTotals.length === 0 ? (
          <p class="p-4 text-sm text-gray-400">{localAPIUsageLoading.value ? "..." : t("settings.apiUsageKeyEmpty")}</p>
        ) : (
          <table class="w-full table-fixed divide-y divide-gray-100 text-sm">
            <thead class="bg-gray-50 text-left text-xs uppercase tracking-wide text-gray-400">
              <tr>
                <th class="w-[27%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageKey")}</th>
                <th class="w-[10%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageRequests")}</th>
                <th class="w-[10%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageKeyModels")}</th>
                <th class="w-[13%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageInput")}</th>
                <th class="w-[13%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageOutput")}</th>
                <th class="w-[12%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageTotal")}</th>
                <th class="w-[15%] whitespace-nowrap px-4 py-3">{t("settings.apiUsageLastUsed")}</th>
              </tr>
            </thead>
            <tbody class="divide-y divide-gray-100">
              {keyTotals.map((total) => {
                const open = Boolean(expanded[total.api_key_id]);
                const keyRows = rows.filter((row) => row.api_key_id === total.api_key_id);
                return (
                  <Fragment key={total.api_key_id}>
                    <tr class="cursor-pointer hover:bg-gray-50" onClick={() => toggleLocalAPIUsageKey(total.api_key_id)}>
                      <td class="truncate whitespace-nowrap px-4 py-3 text-gray-700" title={total.api_key_name || total.api_key_id}>
                        <span class="mr-2 inline-block w-3 text-gray-400">{open ? "−" : "+"}</span>
                        {total.api_key_name || total.api_key_id}
                      </td>
                      <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(total.requests)}</td>
                      <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(total.models)}</td>
                      <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(total.input_tokens)}</td>
                      <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-600">{formatNumber(total.output_tokens)}</td>
                      <td class="whitespace-nowrap px-4 py-3 tabular-nums text-gray-700">{formatNumber(total.total_tokens)}</td>
                      <td class="truncate whitespace-nowrap px-4 py-3 text-gray-500" title={formatDateTime(total.last_used_at)}>
                        {formatDateTime(total.last_used_at)}
                      </td>
                    </tr>
                    {open && keyRows.map((row) => (
                      <tr key={`${total.api_key_id}:${row.source}:${row.model}`} class="bg-gray-50/60">
                        <td class="truncate whitespace-nowrap px-4 py-2 pl-11 text-xs text-gray-500" title={`${row.member_model ? `${row.model} → ${row.member_model}` : row.model} · ${apiUsageSourceRowLabel(row.source_type, row.source_name, row.pool_name)}`}>
                          {row.member_model ? `${row.model} → ${row.member_model}` : row.model}
                          <span class="ml-2 text-gray-400">{apiUsageSourceRowLabel(row.source_type, row.source_name, row.pool_name)}</span>
                        </td>
                        <td class="whitespace-nowrap px-4 py-2 text-xs tabular-nums text-gray-500">
                          {formatNumber(row.requests)}
                        </td>
                        <td class="whitespace-nowrap px-4 py-2 text-xs text-gray-300">—</td>
                        <td class="whitespace-nowrap px-4 py-2 text-xs tabular-nums text-gray-500">{formatNumber(row.input_tokens)}</td>
                        <td class="whitespace-nowrap px-4 py-2 text-xs tabular-nums text-gray-500">{formatNumber(row.output_tokens)}</td>
                        <td class="whitespace-nowrap px-4 py-2 text-xs tabular-nums text-gray-500">{formatNumber(row.total_tokens)}</td>
                        <td class="truncate whitespace-nowrap px-4 py-2 text-xs text-gray-400" title={formatDateTime(row.last_used_at)}>
                          {formatDateTime(row.last_used_at)}
                        </td>
                      </tr>
                    ))}
                  </Fragment>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </div>
  );
}

function UsagePeriodButton({ period, label }: { period: UsagePeriod; label: string }) {
  const active = localAPIUsagePeriod.value === period;
  return (
    <button
      type="button"
      onClick={() => selectLocalAPIUsagePeriod(period)}
      class={`rounded-lg border px-3 py-1.5 text-sm transition-colors ${
        active
          ? "border-indigo-200 bg-indigo-50 text-indigo-700"
          : "border-gray-200 text-gray-600 hover:bg-gray-50"
      }`}
    >
      {label}
    </button>
  );
}

function UsageCard({ label, value, tone }: { label: string; value: string; tone: "orange" | "green" | "purple" | "blue" }) {
  const toneClasses = {
    orange: "text-orange-500 bg-orange-50 border-orange-100",
    green: "text-emerald-500 bg-emerald-50 border-emerald-100",
    purple: "text-violet-500 bg-violet-50 border-violet-100",
    blue: "text-sky-500 bg-sky-50 border-sky-100",
  }[tone];
  return (
    <div class="rounded-2xl border border-gray-100 bg-white p-5 shadow-sm">
      <div class="flex items-start justify-between gap-3">
        <div>
          <p class="text-sm font-medium text-gray-500">{label}</p>
          <p class="mt-4 text-3xl font-semibold tracking-tight text-gray-900">{value}</p>
        </div>
        <span class={`inline-flex h-8 w-8 items-center justify-center rounded-lg border text-xs ${toneClasses}`}>
          {label.slice(0, 1)}
        </span>
      </div>
    </div>
  );
}

function UsageSummaryChart({ summary }: { summary?: LocalAPIUsageTotalSummary }) {
  const xAxis = summary?.xAxis || [];
  const labels = [t("settings.apiUsageCumulative"), t("settings.apiUsageLocalModels"), t("settings.apiUsageCloudModels")];
  const colors = ["#f97316", "#10b981", "#8b5cf6"];
  const fills = ["#ffedd5", "#d1fae5", "#ede9fe"];
  const series = (summary?.series || []).slice(0, 3).map((item, index) => ({
    ...item,
    label: labels[index] || item.name,
    color: colors[index] || "#6366f1",
    fill: fills[index] || "#e0e7ff",
  }));
  const values = series.flatMap((item) => item.data);
  const maxValue = Math.max(1, ...values);
  const width = 760;
  const height = 300;
  const padding = { top: 24, right: 24, bottom: 42, left: 52 };
  const innerWidth = width - padding.left - padding.right;
  const innerHeight = height - padding.top - padding.bottom;
  const xFor = (index: number) => padding.left + (xAxis.length <= 1 ? innerWidth : (index / (xAxis.length - 1)) * innerWidth);
  const yFor = (value: number) => padding.top + innerHeight - (value / maxValue) * innerHeight;
  const xLabels = chartXAxisLabels(xAxis);

  return (
    <div class="mt-5 rounded-2xl border border-gray-100 bg-white p-5 shadow-sm">
      <div class="mb-3 flex flex-wrap items-center justify-end gap-4">
        {series.map((item) => (
          <span key={item.label} class="inline-flex items-center gap-2 text-sm font-medium text-gray-600">
            <span class="h-2.5 w-2.5 rounded-full" style={{ backgroundColor: item.color }} />
            {item.label}
          </span>
        ))}
      </div>
      {xAxis.length === 0 || series.length === 0 ? (
        <p class="flex h-64 items-center justify-center text-sm text-gray-400">{t("settings.apiUsageEmpty")}</p>
      ) : (
        <svg class="h-72 w-full overflow-visible" viewBox={`0 0 ${width} ${height}`} role="img" aria-label={t("settings.apiUsage")}>
          {[0, 0.25, 0.5, 0.75, 1].map((ratio) => {
            const y = padding.top + innerHeight - ratio * innerHeight;
            return (
              <g key={ratio}>
                <line x1={padding.left} x2={width - padding.right} y1={y} y2={y} stroke="#e5e7eb" strokeDasharray="4 4" />
                <text x={padding.left - 12} y={y + 4} textAnchor="end" class="fill-gray-400 text-xs">
                  {formatNumber(Math.round(maxValue * ratio))}
                </text>
              </g>
            );
          })}
          {series.map((item) => {
            const points = item.data.map((value, index) => `${xFor(index)},${yFor(value)}`);
            const areaPoints = [`${xFor(0)},${padding.top + innerHeight}`, ...points, `${xFor(item.data.length - 1)},${padding.top + innerHeight}`].join(" ");
            return (
              <g key={item.label}>
                <polygon points={areaPoints} fill={item.fill} opacity="0.55" />
                <polyline points={points.join(" ")} fill="none" stroke={item.color} stroke-width="3" stroke-linecap="round" stroke-linejoin="round" />
              </g>
            );
          })}
          {xLabels.map((item) => (
            <text key={`${item.index}:${item.label}`} x={xFor(item.index)} y={height - 10} textAnchor="middle" class="fill-gray-400 text-xs">
              {formatChartDate(item.label)}
            </text>
          ))}
        </svg>
      )}
    </div>
  );
}

function lastSummaryValue(summary: LocalAPIUsageTotalSummary | undefined, seriesIndex: number, fallback: number): number {
  const data = summary?.series[seriesIndex]?.data || [];
  return data.length > 0 ? data[data.length - 1] : fallback;
}

function apiUsageSourceSummaryLabel(sourceType: string, sourceName?: string): string {
  switch (sourceType) {
    case "cluster":
      return sourceName ? `${t("settings.apiUsageSourceCluster")} · ${sourceName}` : t("settings.apiUsageSourceCluster");
    case "local":
      return t("settings.apiUsageSourceLocal");
    case "cloud":
      return cloudManagedProvider.value?.name || t("settings.apiUsageSourceCloud");
    case "provider":
      return sourceName
        ? `${t("settings.apiUsageSourceProvider")} · ${sourceName}`
        : t("settings.apiUsageSourceProvider");
    default:
      return t("settings.apiUsageSourceUnknown");
  }
}

function apiUsageSourceRowLabel(sourceType: string, sourceName?: string, poolName?: string): string {
  if (poolName) {
    const member = sourceName || apiUsageSourceSummaryLabel(sourceType);
    return `${poolName} → ${member}`;
  }
  if ((sourceType === "provider" || sourceType === "cluster") && sourceName) {
    return sourceName;
  }
  return apiUsageSourceSummaryLabel(sourceType);
}

function ProviderDialog({
  open,
  editing,
  step,
  name,
  baseURL,
  apiKey,
  headers,
  providerType,
  enabled,
  error,
  saving,
  testing,
  testSuccess,
  modelTarget,
  modelCatalog,
  visibleModels,
  modelSearch,
  modelRemoteSearch,
  modelsSearching,
  modelsSearchError,
  modelSelected,
  modelDisplayNames,
  modelsLoading,
  modelsSaving,
  modelsError,
  onClose,
  onTest,
  onSave,
  onSaveModels,
  onChangeModelSearch,
  onToggleModel,
  onSelectAllModels,
  onInvertModels,
  onChangeModelDisplayName,
  onChangeName,
  onChangeBaseURL,
  onChangeAPIKey,
  onChangeHeaders,
  onChangeProviderType,
  onChangeEnabled,
}: {
  open: boolean;
  editing: boolean;
  step: "details" | "models";
  name: string;
  baseURL: string;
  apiKey: string;
  headers: ProviderHeader[];
  providerType: string;
  enabled: boolean;
  error: string;
  saving: boolean;
  testing: boolean;
  testSuccess: string;
  modelTarget: ManagedProvider | null;
  modelCatalog: ModelInfo[];
  visibleModels: ModelInfo[];
  modelSearch: string;
  modelRemoteSearch: boolean;
  modelsSearching: boolean;
  modelsSearchError: string;
  modelSelected: Record<string, boolean>;
  modelDisplayNames: Record<string, string>;
  modelsLoading: boolean;
  modelsSaving: boolean;
  modelsError: string;
  onClose: () => void;
  onTest: () => void;
  onSave: () => void;
  onSaveModels: () => void;
  onChangeModelSearch: (value: string) => void;
  onToggleModel: (modelID: string, checked: boolean) => void;
  onSelectAllModels: () => void;
  onInvertModels: () => void;
  onChangeModelDisplayName: (modelID: string, value: string) => void;
  onChangeName: (value: string) => void;
  onChangeBaseURL: (value: string) => void;
  onChangeAPIKey: (value: string) => void;
  onChangeHeaders: (headers: ProviderHeader[]) => void;
  onChangeProviderType: (value: string) => void;
  onChangeEnabled: (value: boolean) => void;
}) {
  if (!open) return null;
  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-gray-900/40 px-4" onClick={onClose}>
      <div role="dialog" aria-modal="true" class="w-full max-w-lg rounded-2xl bg-white shadow-2xl" onClick={(e) => e.stopPropagation()}>
        <div class="border-b border-gray-100 px-6 py-5">
          <h2 class="text-lg font-semibold text-gray-900">
            {step === "models" ? t("settings.providerModelsTitle") : editing ? t("settings.providerEditTitle") : t("settings.providerAddTitle")}
          </h2>
          <p class="mt-1 text-sm text-gray-500">
            {step === "models" ? t("settings.providerModelsDesc", modelTarget?.name || name) : t("settings.providerDialogDesc")}
          </p>
        </div>
        {step === "details" ? (
          <div class="space-y-4 px-6 py-5">
            <div>
              <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerType")}</label>
              <select
                class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                value={providerType}
                onChange={(e) => onChangeProviderType((e.target as HTMLSelectElement).value)}
              >
                {providerTypes.map((item) => (
                  <option key={item.value} value={item.value}>{item.label}</option>
                ))}
              </select>
            </div>
            <div>
              <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerName")}</label>
              <input
                class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                value={name}
                onInput={(e) => onChangeName((e.target as HTMLInputElement).value)}
                placeholder="OpenAI"
              />
            </div>
            <div>
              <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerBaseURL")}</label>
              <input
                class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                value={baseURL}
                onInput={(e) => onChangeBaseURL((e.target as HTMLInputElement).value)}
                placeholder="https://api.openai.com/v1"
              />
            </div>
            <div>
              <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerAPIKeyOptional")}</label>
              <input
                type="password"
                autoComplete="off"
                spellcheck={false}
                class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                value={apiKey}
                onInput={(e) => onChangeAPIKey((e.target as HTMLInputElement).value)}
                placeholder={editing ? t("settings.providerAPIKeyUnchanged") : "sk-..."}
              />
            </div>
            <div>
              <div class="mb-1 flex items-center justify-between">
                <label class="block text-sm font-medium text-gray-700">{t("settings.providerHeaders")}</label>
                <button
                  type="button"
                  class="text-xs font-medium text-indigo-600 hover:text-indigo-700"
                  onClick={() => onChangeHeaders([...headers, { name: "", value: "" }])}
                >
                  {t("settings.providerHeaderAdd")}
                </button>
              </div>
              <p class="mb-2 text-xs text-gray-500">{t("settings.providerHeadersHint")}</p>
              <div class="space-y-2">
                {headers.map((header, index) => (
                  <div class="flex items-center gap-2" key={index}>
                    <input
                      class="min-w-0 flex-1 rounded-lg border border-gray-200 px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                      value={header.name}
                      placeholder={t("settings.providerHeaderName")}
                      onInput={(e) => {
                        const next = [...headers];
                        next[index] = { ...next[index], name: (e.target as HTMLInputElement).value };
                        onChangeHeaders(next);
                      }}
                    />
                    <input
                      autoComplete="off"
                      class="min-w-0 flex-1 rounded-lg border border-gray-200 px-3 py-2 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                      value={header.value}
                      placeholder={t("settings.providerHeaderValue")}
                      onInput={(e) => {
                        const next = [...headers];
                        next[index] = { ...next[index], value: (e.target as HTMLInputElement).value };
                        onChangeHeaders(next);
                      }}
                    />
                    <button
                      type="button"
                      class="rounded-md px-2 py-1 text-sm text-gray-400 hover:bg-gray-100 hover:text-red-600"
                      aria-label={t("settings.providerHeaderRemove")}
                      onClick={() => onChangeHeaders(headers.filter((_, itemIndex) => itemIndex !== index))}
                    >
                      ×
                    </button>
                  </div>
                ))}
              </div>
            </div>
            <div class="flex items-center gap-3">
              <label class="relative inline-flex cursor-pointer items-center">
                <input
                  type="checkbox"
                  checked={enabled}
                  onChange={(e) => onChangeEnabled((e.target as HTMLInputElement).checked)}
                  class="peer sr-only"
                />
                <div class="h-6 w-11 rounded-full bg-gray-200 transition-all after:absolute after:left-[2px] after:top-[2px] after:h-5 after:w-5 after:rounded-full after:border after:border-gray-300 after:bg-white after:transition-all after:content-[''] peer-checked:bg-indigo-600 peer-checked:after:translate-x-full peer-checked:after:border-white peer-focus:outline-none peer-focus:ring-2 peer-focus:ring-indigo-300" />
              </label>
              <span class="text-sm text-gray-700">{enabled ? t("settings.providerEnabled") : t("settings.providerDisabled")}</span>
            </div>
            {error && <p class="text-sm text-red-600">{error}</p>}
            {testSuccess && <p class="text-sm text-green-600">{testSuccess}</p>}
          </div>
        ) : (
          <div class="px-6 py-5">
            {modelsLoading ? (
              <p class="text-sm text-gray-500">...</p>
            ) : modelCatalog.length === 0 ? (
              <p class="text-sm text-gray-500">{modelsError || t("settings.providerModelsEmpty")}</p>
            ) : (
              <div class="space-y-3">
                <div class="flex items-center gap-2">
                  <div class="relative flex-1">
                    <input
                      type="text"
                      class="w-full rounded-lg border border-gray-200 px-3 py-2 pr-8 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
                      value={modelSearch}
                      onInput={(e) => onChangeModelSearch((e.target as HTMLInputElement).value)}
                      placeholder={t("settings.providerModelsSearchPlaceholder")}
                      aria-label={t("settings.providerModelsSearchPlaceholder")}
                    />
                    {modelSearch && (
                      <button
                        type="button"
                        onClick={() => onChangeModelSearch("")}
                        aria-label={t("settings.providerModelsSearchClear")}
                        class="absolute right-2 top-1/2 -translate-y-1/2 rounded px-1 text-sm text-gray-400 hover:bg-gray-100 hover:text-gray-700"
                      >
                        ×
                      </button>
                    )}
                  </div>
                </div>
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <div class="flex flex-wrap items-center gap-2">
                    <button
                      type="button"
                      onClick={onSelectAllModels}
                      disabled={modelsSearching || visibleModels.length === 0}
                      class="rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-50"
                    >
                      {t("settings.providerModelsSelectAll")}
                    </button>
                    <button
                      type="button"
                      onClick={onInvertModels}
                      disabled={modelsSearching || visibleModels.length === 0}
                      class="rounded-lg border border-gray-200 bg-white px-3 py-1.5 text-xs text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-50"
                    >
                      {t("settings.providerModelsInvert")}
                    </button>
                  </div>
                  <span class="text-xs text-gray-400">
                    {modelsSearching
                      ? t("settings.providerModelsSearching")
                      : modelRemoteSearch
                        ? t("settings.providerModelsSearchRemote")
                        : t("settings.providerModelsSearchLocal")}
                  </span>
                </div>
                <div class="max-h-80 space-y-2 overflow-y-auto pr-1">
                  {modelsSearching ? (
                    <p class="py-6 text-center text-sm text-gray-500">{t("settings.providerModelsSearching")}</p>
                  ) : modelsSearchError ? (
                    <p class="py-6 text-center text-sm text-red-600">{modelsSearchError}</p>
                  ) : visibleModels.length === 0 ? (
                    <p class="py-6 text-center text-sm text-gray-500">{t("settings.providerModelsSearchNoMatches")}</p>
                  ) : (
                    visibleModels.map((model) => (
                      <div key={model.model} class="flex items-start gap-3 rounded-lg border border-gray-100 px-3 py-2 hover:bg-gray-50">
                        <input
                          type="checkbox"
                          checked={!!modelSelected[model.model]}
                          onChange={(e) => onToggleModel(model.model, (e.target as HTMLInputElement).checked)}
                          class="mt-1 h-4 w-4 rounded border-gray-300 text-indigo-600 focus:ring-indigo-500"
                        />
                        <span class="min-w-0 flex-1">
                          <span class="flex min-w-0 flex-wrap items-center gap-1.5">
                            <span class="truncate text-sm font-medium text-gray-900">{modelHotIcon(model)}{providerModelLabel(model)}</span>
                            <ProviderModelModalityBadges model={model} showPipelineTag showInputs showOutputs />
                          </span>
                          <span class="block truncate text-xs text-gray-500">{model.model}</span>
                          <input
                            class="mt-2 w-full rounded-md border border-gray-200 px-2 py-1.5 text-xs focus:outline-none focus:ring-2 focus:ring-indigo-500 disabled:bg-gray-50 disabled:text-gray-400"
                            value={modelDisplayNames[model.model] || ""}
                            disabled={!modelSelected[model.model]}
                            onInput={(e) => onChangeModelDisplayName(model.model, (e.target as HTMLInputElement).value)}
                            placeholder={t("settings.providerModelDisplayNamePlaceholder")}
                          />
                        </span>
                      </div>
                    ))
                  )}
                </div>
              </div>
            )}
            {modelsError && modelCatalog.length > 0 && <p class="mt-3 text-sm text-red-600">{modelsError}</p>}
          </div>
        )}
        <div class="flex justify-end gap-3 border-t border-gray-100 px-6 py-4">
          <button
            type="button"
            onClick={onClose}
            disabled={saving || testing || modelsSaving}
            class="rounded-lg border border-gray-200 px-4 py-2 text-sm text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-60"
          >
            {t("upgrade.cancel")}
          </button>
          {step === "details" && (
            <button
              type="button"
              onClick={onTest}
              disabled={saving || testing}
              class="rounded-lg border border-indigo-200 px-4 py-2 text-sm text-indigo-700 transition-colors hover:bg-indigo-50 disabled:opacity-60"
            >
              {testing ? "..." : t("settings.providerTest")}
            </button>
          )}
          <button
            type="button"
            onClick={step === "models" ? onSaveModels : onSave}
            disabled={saving || testing || modelsSaving || (step === "models" && modelsLoading)}
            class="rounded-lg bg-indigo-600 px-4 py-2 text-sm text-white transition-colors hover:bg-indigo-700 disabled:opacity-60"
          >
            {saving || modelsSaving ? "..." : step === "models" ? t("settings.providerModelsSave") : t("settings.providerSaveNext")}
          </button>
        </div>
      </div>
    </div>
  );
}

function ProviderModelEditDialog({
  open,
  modelID,
  displayName,
  description,
  displayNamePlaceholder,
  error,
  saving,
  onClose,
  onSave,
  onChangeModelID,
  onChangeDisplayName,
  onChangeDescription,
}: {
  open: boolean;
  modelID: string;
  displayName: string;
  description: string;
  displayNamePlaceholder: string;
  error: string;
  saving: boolean;
  onClose: () => void;
  onSave: () => void;
  onChangeModelID: (value: string) => void;
  onChangeDisplayName: (value: string) => void;
  onChangeDescription: (value: string) => void;
}) {
  if (!open) return null;
  return (
    <div class="fixed inset-0 z-50 flex items-center justify-center bg-gray-900/40 px-4" onClick={onClose}>
      <div class="w-full max-w-md rounded-2xl bg-white shadow-2xl" onClick={(e) => e.stopPropagation()}>
        <div class="border-b border-gray-100 px-6 py-5">
          <h2 class="text-lg font-semibold text-gray-900">{t("settings.providerModelEditTitle")}</h2>
          <p class="mt-1 text-sm text-gray-500">{t("settings.providerModelEditDesc")}</p>
        </div>
        <div class="space-y-4 px-6 py-5">
          <div>
            <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerModelID")}</label>
            <input
              class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm font-mono focus:outline-none focus:ring-2 focus:ring-indigo-500"
              value={modelID}
              onInput={(e) => onChangeModelID((e.target as HTMLInputElement).value)}
              placeholder="my-model"
              disabled={saving}
            />
          </div>
          <div>
            <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerModelDisplayName")}</label>
            <input
              class="w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
              value={displayName}
              onInput={(e) => onChangeDisplayName((e.target as HTMLInputElement).value)}
              placeholder={displayNamePlaceholder || t("settings.providerModelDisplayNamePlaceholder")}
              disabled={saving}
            />
            <p class="mt-1 text-xs text-gray-400">{t("settings.providerModelOptionalFieldHint")}</p>
          </div>
          <div>
            <label class="mb-1 block text-sm font-medium text-gray-700">{t("settings.providerModelDescription")}</label>
            <textarea
              class="min-h-20 w-full rounded-lg border border-gray-200 px-3 py-2.5 text-sm focus:outline-none focus:ring-2 focus:ring-indigo-500"
              value={description}
              onInput={(e) => onChangeDescription((e.target as HTMLTextAreaElement).value)}
              placeholder={t("settings.providerModelDescriptionPlaceholder")}
              disabled={saving}
            />
          </div>
          {error && <p class="text-sm text-red-600">{error}</p>}
        </div>
        <div class="flex justify-end gap-3 border-t border-gray-100 px-6 py-4">
          <button
            type="button"
            onClick={onClose}
            disabled={saving}
            class="rounded-lg border border-gray-200 px-4 py-2 text-sm text-gray-700 transition-colors hover:bg-gray-50 disabled:opacity-60"
          >
            {t("upgrade.cancel")}
          </button>
          <button
            type="button"
            onClick={onSave}
            disabled={saving}
            class="rounded-lg bg-indigo-600 px-4 py-2 text-sm text-white transition-colors hover:bg-indigo-700 disabled:opacity-60"
          >
            {saving ? "..." : t("settings.providerModelSave")}
          </button>
        </div>
      </div>
    </div>
  );
}

function openServiceCatalog(provider: ManagedProvider) {
 activeGatewayTab.value = "pools";
 serviceCatalogSource.value = { source: provider.builtIn ? "cloud" : `provider:${provider.id}`, serial: serviceCatalogSource.value.serial + 1 };
}
