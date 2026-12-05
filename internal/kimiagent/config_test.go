package kimiagent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencsgs/csglite/pkg/api"
)

func testSource(source, baseURL string, modelIDs ...string) ModelSource {
	models := make([]api.ModelInfo, 0, len(modelIDs))
	for _, modelID := range modelIDs {
		models = append(models, api.ModelInfo{Model: modelID})
	}
	return ModelSource{Source: source, BaseURL: baseURL, Models: models}
}

func readConfigValues(t *testing.T, home string) map[string]tomlValue {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(home, ".kimi-code", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]tomlValue)
	parseTomlFile(string(data), values)
	return values
}

func TestSyncConfigRemovesStaleModelEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	baseURL := "http://127.0.0.1:11435/ai-gateway/providers/csghub"
	if err := SyncConfig([]ModelSource{testSource("cloud", baseURL, "glm-5", "glm-5-flash")}, "test-token", "glm-5"); err != nil {
		t.Fatalf("first SyncConfig() error: %v", err)
	}

	// glm-5 disappears from the server model list; its entry must be removed
	// entirely instead of being left as a provider-only stub.
	if err := SyncConfig([]ModelSource{testSource("cloud", baseURL, "glm-5-flash")}, "test-token", "glm-5-flash"); err != nil {
		t.Fatalf("second SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	if _, ok := values["models.glm-5.provider"]; ok {
		t.Fatalf("stale model entry was kept: %#v", values)
	}
	if got := tomlString(values["default_model"]); got != "glm-5-flash" {
		t.Fatalf("default_model = %q, want glm-5-flash", got)
	}
	if got := tomlString(values["models.glm-5-flash.model"]); got != "glm-5-flash" {
		t.Fatalf("current model entry is missing: %#v", values)
	}
}

func TestSyncConfigPreservesUserDefinedModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	configPath := filepath.Join(home, ".kimi-code", "config.toml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	userConfig := `[models.custom]
provider = "other"
model = "custom-model"

[providers.other]
type = "openai"
base_url = "https://example.invalid/v1"
`
	if err := os.WriteFile(configPath, []byte(userConfig), 0o644); err != nil {
		t.Fatal(err)
	}

	sources := []ModelSource{testSource("cloud", "http://127.0.0.1:11435/ai-gateway/providers/csghub", "glm-5")}
	if err := SyncConfig(sources, "test-token", "glm-5"); err != nil {
		t.Fatalf("SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	if got := tomlString(values["models.custom.provider"]); got != "other" {
		t.Fatalf("user-defined model entry was removed: %#v", values)
	}
	if got := tomlString(values["models.custom.model"]); got != "custom-model" {
		t.Fatalf("user-defined model entry was removed: %#v", values)
	}
	if got := tomlString(values["providers.other.base_url"]); got != "https://example.invalid/v1" {
		t.Fatalf("user-defined provider block was removed: %#v", values)
	}
}

func TestSyncConfigWritesOneProviderPerSource(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	sources := []ModelSource{
		testSource("cloud", "http://127.0.0.1:11435/ai-gateway/providers/csghub", "glm-5"),
		testSource("local", "http://127.0.0.1:11435/ai-gateway/providers/local", "Qwen3-0.6B"),
		testSource("pool:ca1058e6a892d14e", "http://127.0.0.1:11435/ai-gateway", "deepseek-flash"),
	}
	if err := SyncConfig(sources, "test-token", "glm-5"); err != nil {
		t.Fatalf("SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	wantBaseURLs := map[string]string{
		"csghub_lite":                        "http://127.0.0.1:11435/ai-gateway/providers/csghub/v1",
		"csghub_lite__local":                 "http://127.0.0.1:11435/ai-gateway/providers/local/v1",
		"csghub_lite__pool_ca1058e6a892d14e": "http://127.0.0.1:11435/ai-gateway/v1",
	}
	for providerID, want := range wantBaseURLs {
		if got := tomlString(values["providers."+providerID+".base_url"]); got != want {
			t.Fatalf("providers.%s.base_url = %q, want %q", providerID, got, want)
		}
		if got := tomlString(values["providers."+providerID+".api_key"]); got != "test-token" {
			t.Fatalf("providers.%s.api_key = %q, want test-token", providerID, got)
		}
	}
	wantProviders := map[string]string{
		"glm-5":          "csghub_lite",
		"Qwen3-0.6B":     "csghub_lite__local",
		"deepseek-flash": "csghub_lite__pool_ca1058e6a892d14e",
	}
	for modelID, want := range wantProviders {
		if got := tomlString(values["models."+modelAlias(modelID)+".provider"]); got != want {
			t.Fatalf("models.%s.provider = %q, want %q", modelAlias(modelID), got, want)
		}
	}
}

func TestSyncConfigKeepsSelectedSourceAsPrimary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	sources := []ModelSource{
		testSource("cloud", "http://127.0.0.1:11435/ai-gateway/providers/csghub", "glm-5"),
		testSource("local", "http://127.0.0.1:11435/ai-gateway/providers/local", "Qwen3-0.6B"),
	}
	if err := SyncConfig(sources, "test-token", "Qwen3-0.6B"); err != nil {
		t.Fatalf("SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	if got := tomlString(values["default_model"]); got != modelAlias("Qwen3-0.6B") {
		t.Fatalf("default_model = %q, want %q", got, modelAlias("Qwen3-0.6B"))
	}
	if got := tomlString(values["models."+modelAlias("Qwen3-0.6B")+".provider"]); got != "csghub_lite" {
		t.Fatalf("selected model provider = %q, want csghub_lite", got)
	}
	if got := tomlString(values["providers.csghub_lite.base_url"]); got != "http://127.0.0.1:11435/ai-gateway/providers/local/v1" {
		t.Fatalf("primary provider base_url = %q", got)
	}
	if got := tomlString(values["models.glm-5.provider"]); got != "csghub_lite__cloud" {
		t.Fatalf("cloud model provider = %q, want csghub_lite__cloud", got)
	}
}

func TestSyncConfigDeduplicatesModelsAcrossSources(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	sources := []ModelSource{
		testSource("cloud", "http://127.0.0.1:11435/ai-gateway/providers/csghub", "glm-5"),
		testSource("provider:54e860342a510a15", "http://127.0.0.1:11435/ai-gateway/providers/54e860342a510a15", "deepseek-flash"),
		testSource("pool:ca1058e6a892d14e", "http://127.0.0.1:11435/ai-gateway", "deepseek-flash"),
	}
	if err := SyncConfig(sources, "test-token", "glm-5"); err != nil {
		t.Fatalf("SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	// A provider model is routed directly, so it wins over the pool alias that
	// shadows it.
	if got := tomlString(values["models.deepseek-flash.provider"]); got != "csghub_lite__provider_54e860342a510a15" {
		t.Fatalf("models.deepseek-flash.provider = %q", got)
	}
	// The pool block is dropped once every model it served was deduped, so a
	// shadowed alias cannot leave an empty provider behind.
	if _, ok := values["providers.csghub_lite__pool_ca1058e6a892d14e.base_url"]; ok {
		t.Fatalf("empty pool provider block was written: %#v", values)
	}
}

func TestSyncConfigSingleSourceKeepsLegacyShape(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	baseURL := "http://127.0.0.1:11435/ai-gateway/providers/csghub"
	if err := SyncConfig([]ModelSource{testSource("cloud", baseURL, "glm-5", "kimi-k3")}, "test-token", "glm-5"); err != nil {
		t.Fatalf("SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	for key := range values {
		if strings.HasPrefix(key, "providers.") && !strings.HasPrefix(key, "providers.csghub_lite.") {
			t.Fatalf("unexpected provider key %q in single-source config: %#v", key, values)
		}
		if strings.HasPrefix(key, "models.") && strings.HasSuffix(key, ".provider") {
			if got := tomlString(values[key]); got != "csghub_lite" {
				t.Fatalf("%s = %q, want csghub_lite", key, got)
			}
		}
	}
	if got := tomlString(values["providers.csghub_lite.base_url"]); got != baseURL+"/v1" {
		t.Fatalf("providers.csghub_lite.base_url = %q", got)
	}
	if got := tomlString(values["default_model"]); got != "glm-5" {
		t.Fatalf("default_model = %q, want glm-5", got)
	}
	if _, ok := values["models.kimi-k3.provider"]; !ok {
		t.Fatalf("expected kimi-k3 entry: %#v", values)
	}
}

func TestSyncConfigRemovesStaleManagedProviders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	cloud := testSource("cloud", "http://127.0.0.1:11435/ai-gateway/providers/csghub", "glm-5")
	local := testSource("local", "http://127.0.0.1:11435/ai-gateway/providers/local", "Qwen3-0.6B")
	if err := SyncConfig([]ModelSource{cloud, local}, "test-token", "glm-5"); err != nil {
		t.Fatalf("first SyncConfig() error: %v", err)
	}

	if err := SyncConfig([]ModelSource{cloud}, "test-token", "glm-5"); err != nil {
		t.Fatalf("second SyncConfig() error: %v", err)
	}

	values := readConfigValues(t, home)
	if _, ok := values["providers.csghub_lite__local.base_url"]; ok {
		t.Fatalf("stale managed provider block was kept: %#v", values)
	}
	if _, ok := values["models."+modelAlias("Qwen3-0.6B")+".provider"]; ok {
		t.Fatalf("stale model entry was kept: %#v", values)
	}
	if got := tomlString(values["providers.csghub_lite.base_url"]); got != "http://127.0.0.1:11435/ai-gateway/providers/csghub/v1" {
		t.Fatalf("primary provider base_url = %q", got)
	}
}
