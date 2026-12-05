package kimiagent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/opencsgs/csglite/internal/safefile"
	"github.com/opencsgs/csglite/pkg/api"
)

const (
	ProviderID = "csghub_lite"

	// providerIDSeparator joins the managed provider prefix and a source slug.
	// Every provider block owned by csghub-lite starts with ProviderID.
	providerIDSeparator = "__"

	// defaultMaxContextSize is used when the server does not report a
	// context window for a model. kimi-code requires a positive value.
	defaultMaxContextSize = 262144
)

// ModelSource is one provider block written to config.toml: the scoped base URL
// of a model source plus the models that source serves.
type ModelSource struct {
	Source  string
	BaseURL string
	Models  []api.ModelInfo
}

type modelSourceGroup struct {
	ModelSource
	providerID string
}

// SyncConfig writes Kimi Code CLI configuration to ~/.kimi-code/config.toml so
// subsequent launches use csghub-lite as the model provider. Kimi Code reads
// config.toml for providers and models; the KIMI_MODEL_* environment variables
// are an alternative, but config.toml is the durable source of truth.
//
// One provider block is written per model source. Each block keeps the scoped
// base URL of its source, so widening the model list does not change where a
// request is routed.
func SyncConfig(sources []ModelSource, apiKey, selectedModelID string) error {
	selectedModelID = strings.TrimSpace(selectedModelID)
	groups := normalizeModelSources(sources, selectedModelID)
	if len(groups) == 0 {
		return fmt.Errorf("syncing Kimi Code config: no models available")
	}
	if selectedModelID == "" {
		selectedModelID = groups[0].Models[0].Model
	}

	configPath, err := ConfigPath()
	if err != nil {
		return err
	}

	// Read existing config to preserve user settings.
	existing := make(map[string]tomlValue)
	if data, err := os.ReadFile(configPath); err == nil {
		parseTomlFile(string(data), existing)
	}

	providerIDs := make([]string, len(groups))
	for i, group := range groups {
		providerIDs[i] = group.providerID
	}

	// Replace the managed model entries, preserving any user-defined models.
	removeManagedModelEntries(existing)
	// Drop managed provider blocks that no longer serve a source, so a removed
	// pool or provider cannot linger in Kimi's list.
	removeStaleManagedProviders(existing, providerIDs)

	existing["default_model"] = stringVal(modelAlias(selectedModelID))
	for _, group := range groups {
		existing["providers."+group.providerID+".type"] = stringVal("openai")
		existing["providers."+group.providerID+".base_url"] = stringVal(strings.TrimRight(group.BaseURL, "/") + "/v1")
		existing["providers."+group.providerID+".api_key"] = stringVal(strings.TrimSpace(apiKey))
		for _, item := range group.Models {
			modelID := strings.TrimSpace(item.Model)
			alias := modelAlias(modelID)
			existing["models."+alias+".provider"] = stringVal(group.providerID)
			existing["models."+alias+".model"] = stringVal(modelID)
			// kimi-code requires a positive max_context_size for every model;
			// fall back to a sane default when the server doesn't report one.
			ctxSize := item.ContextWindow
			if ctxSize <= 0 {
				ctxSize = defaultMaxContextSize
			}
			existing["models."+alias+".max_context_size"] = rawVal(fmt.Sprintf("%d", ctxSize))
		}
	}

	return writeConfigValues(configPath, existing)
}

// normalizeModelSources drops unusable groups, puts the selected model's source
// first, deduplicates model IDs across sources, and assigns one provider ID per
// group. The selected source keeps the ProviderID name so existing configs and
// the default model entry stay valid.
func normalizeModelSources(sources []ModelSource, selectedModelID string) []modelSourceGroup {
	groups := make([]modelSourceGroup, 0, len(sources))
	for _, source := range sources {
		baseURL := strings.TrimRight(strings.TrimSpace(source.BaseURL), "/")
		if baseURL == "" {
			continue
		}
		models := make([]api.ModelInfo, 0, len(source.Models))
		for _, item := range source.Models {
			if strings.TrimSpace(item.Model) == "" {
				continue
			}
			models = append(models, item)
		}
		if len(models) == 0 {
			continue
		}
		groups = append(groups, modelSourceGroup{
			ModelSource: ModelSource{
				Source:  strings.TrimSpace(source.Source),
				BaseURL: baseURL,
				Models:  models,
			},
		})
	}
	if len(groups) == 0 {
		return nil
	}

	selected := 0
	if selectedModelID != "" {
		for i, group := range groups {
			if groupHasModel(group, selectedModelID) {
				selected = i
				break
			}
		}
	}

	ordered := make([]modelSourceGroup, 0, len(groups))
	ordered = append(ordered, groups[selected])
	rest := make([]modelSourceGroup, 0, len(groups)-1)
	for i, group := range groups {
		if i == selected {
			continue
		}
		rest = append(rest, group)
	}
	sort.SliceStable(rest, func(i, j int) bool {
		return sourceRank(rest[i].Source) < sourceRank(rest[j].Source)
	})
	ordered = append(ordered, rest...)

	// A model ID can exist in more than one source (for example a pool alias
	// that shadows a direct provider model). Kimi keys models by ID, so keep the
	// first occurrence in priority order.
	seen := make(map[string]struct{})
	usedProviderIDs := make(map[string]struct{}, len(ordered))
	for i := range ordered {
		kept := make([]api.ModelInfo, 0, len(ordered[i].Models))
		for _, item := range ordered[i].Models {
			modelID := strings.TrimSpace(item.Model)
			if _, ok := seen[modelID]; ok {
				continue
			}
			seen[modelID] = struct{}{}
			kept = append(kept, item)
		}
		ordered[i].Models = kept
		ordered[i].providerID = uniqueProviderID(ordered[i].Source, i == 0, usedProviderIDs)
	}

	normalized := ordered[:0]
	for _, group := range ordered {
		if len(group.Models) == 0 {
			continue
		}
		normalized = append(normalized, group)
	}
	return normalized
}

func groupHasModel(group modelSourceGroup, modelID string) bool {
	for _, item := range group.Models {
		if strings.TrimSpace(item.Model) == modelID {
			return true
		}
	}
	return false
}

// uniqueProviderID names the selected source's block ProviderID and every other
// block ProviderID+"__"+source slug, adding a numeric suffix on collision.
func uniqueProviderID(source string, primary bool, used map[string]struct{}) string {
	base := ProviderID
	if !primary {
		base = ProviderID + providerIDSeparator + sourceSlug(source)
	}
	candidate := base
	for suffix := 2; ; suffix++ {
		if _, ok := used[candidate]; !ok {
			used[candidate] = struct{}{}
			return candidate
		}
		candidate = fmt.Sprintf("%s_%d", base, suffix)
	}
}

func sourceSlug(source string) string {
	source = strings.TrimSpace(source)
	if source == "" {
		return "local"
	}
	var b strings.Builder
	b.Grow(len(source))
	for _, r := range source {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// sourceRank orders the non-selected blocks so output stays stable across
// launches: cloud, local, third-party providers, pools, then anything else.
func sourceRank(source string) int {
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case "cloud":
		return 0
	case "local", "":
		return 1
	}
	switch {
	case strings.HasPrefix(source, "provider:"):
		return 2
	case strings.HasPrefix(source, "pool:"):
		return 3
	default:
		return 4
	}
}

func isManagedProviderID(providerID string) bool {
	providerID = strings.TrimSpace(providerID)
	return providerID == ProviderID || strings.HasPrefix(providerID, ProviderID+providerIDSeparator)
}

func removeManagedModelEntries(existing map[string]tomlValue) {
	for key := range existing {
		if !strings.HasPrefix(key, "models.") || !strings.HasSuffix(key, ".provider") {
			continue
		}
		if !isManagedProviderID(tomlString(existing[key])) {
			continue
		}
		modelKey := strings.TrimSuffix(key, ".provider")
		delete(existing, modelKey)
		// Leaving the provider behind keeps a provider-only entry that
		// kimi-code lists but cannot resolve to a wire model name.
		delete(existing, modelKey+".provider")
		delete(existing, modelKey+".model")
		delete(existing, modelKey+".max_context_size")
		delete(existing, modelKey+".max_output_size")
	}
}

func removeStaleManagedProviders(existing map[string]tomlValue, keep []string) {
	desired := make(map[string]struct{}, len(keep))
	for _, providerID := range keep {
		desired[providerID] = struct{}{}
	}
	for key := range existing {
		rest, ok := strings.CutPrefix(key, "providers.")
		if !ok {
			continue
		}
		providerID, _, ok := strings.Cut(rest, ".")
		if !ok || !isManagedProviderID(providerID) {
			continue
		}
		if _, ok := desired[providerID]; !ok {
			delete(existing, key)
		}
	}
}

// ModelAlias sanitizes a model ID into a valid TOML table key for kimi-code's
// [models.*] entries. kimi-code looks up models by this alias, so default_model
// and the --model flag must use the alias, not the raw model ID.
func ModelAlias(modelID string) string {
	alias := strings.NewReplacer("/", "_", ".", "_", ":", "_", " ", "_").Replace(modelID)
	return alias
}

// modelAlias is an alias for ModelAlias for internal use.
func modelAlias(modelID string) string {
	return ModelAlias(modelID)
}

// ConfigPath returns the path to Kimi Code config.toml.
func ConfigPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".kimi-code", "config.toml"), nil
}

// ConfigDir returns the Kimi Code data directory.
func ConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".kimi-code"), nil
}

func tomlString(value tomlValue) string {
	if value.isBool || value.isRaw {
		return ""
	}
	return strings.TrimSpace(value.strVal)
}

func writeConfigValues(configPath string, existing map[string]tomlValue) error {
	// Build TOML content, grouping dotted keys into sections.
	var buf strings.Builder
	topLevel := make(map[string]tomlValue)
	sections := make(map[string]map[string]tomlValue)

	for key, value := range existing {
		parts := strings.Split(key, ".")
		if len(parts) >= 2 && (parts[0] == "providers" || parts[0] == "models") {
			sectionName := parts[0] + "." + parts[1]
			if sections[sectionName] == nil {
				sections[sectionName] = make(map[string]tomlValue)
			}
			sectionKey := strings.Join(parts[2:], ".")
			if sectionKey == "" {
				sectionKey = parts[1]
			}
			sections[sectionName][sectionKey] = value
		} else {
			topLevel[key] = value
		}
	}

	for key, value := range topLevel {
		buf.WriteString(formatTomlKV(key, value))
	}

	for sectionName, section := range sections {
		buf.WriteString(fmt.Sprintf("[%s]\n", sectionName))
		for key, value := range section {
			buf.WriteString(formatTomlKV(key, value))
		}
		buf.WriteString("\n")
	}

	data := []byte(buf.String())
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return err
	}
	return safefile.Write(configPath, data, 0o644)
}

type tomlValue struct {
	isBool  bool
	boolVal bool
	isRaw   bool
	rawVal  string
	strVal  string
}

func stringVal(s string) tomlValue {
	return tomlValue{strVal: s}
}

func boolVal(b bool) tomlValue {
	return tomlValue{isBool: true, boolVal: b}
}

func rawVal(s string) tomlValue {
	return tomlValue{isRaw: true, rawVal: s}
}

func formatTomlKV(key string, value tomlValue) string {
	if value.isBool {
		return fmt.Sprintf("%s = %v\n", key, value.boolVal)
	}
	if value.isRaw {
		return fmt.Sprintf("%s = %s\n", key, value.rawVal)
	}
	return fmt.Sprintf("%s = %q\n", key, value.strVal)
}

// parseTomlFile is a simple TOML parser that extracts key=value pairs.
// Dotted keys like providers.csghub_lite.base_url are stored with their full
// path. This mirrors the lightweight parser used by codexagent.
func parseTomlFile(content string, kv map[string]tomlValue) {
	var currentSection string
	lines := strings.Split(content, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = strings.Trim(line, "[]")
			continue
		}
		if idx := strings.Index(line, "="); idx > 0 {
			key := strings.TrimSpace(line[:idx])
			value := strings.TrimSpace(line[idx+1:])
			for needsMoreTomlValueLines(value) && i+1 < len(lines) {
				i++
				value += "\n" + strings.TrimSpace(lines[i])
			}
			fullKey := key
			if currentSection != "" {
				fullKey = currentSection + "." + key
			}
			if value == "true" {
				kv[fullKey] = boolVal(true)
			} else if value == "false" {
				kv[fullKey] = boolVal(false)
			} else {
				kv[fullKey] = parseTomlValue(value)
			}
		}
	}
}

func parseTomlValue(value string) tomlValue {
	trimmed := strings.TrimSpace(value)
	if isRawTomlValue(trimmed) {
		return rawVal(trimmed)
	}
	if strings.HasPrefix(trimmed, "\"") && strings.HasSuffix(trimmed, "\"") {
		return stringVal(strings.Trim(trimmed, "\""))
	}
	if strings.HasPrefix(trimmed, "'") && strings.HasSuffix(trimmed, "'") {
		return stringVal(strings.Trim(trimmed, "'"))
	}
	return rawVal(trimmed)
}

func isRawTomlValue(value string) bool {
	return strings.HasPrefix(value, "[") ||
		strings.HasPrefix(value, "{") ||
		strings.HasPrefix(value, `"""`) ||
		strings.HasPrefix(value, `'''`) ||
		strings.Contains(value, "\n") ||
		hasInlineTomlComment(value) ||
		isNumericTomlValue(value)
}

func isNumericTomlValue(value string) bool {
	if value == "" {
		return false
	}
	for _, ch := range value {
		if (ch < '0' || ch > '9') && ch != '_' && ch != '.' && ch != '-' && ch != '+' {
			return false
		}
	}
	return true
}

func hasInlineTomlComment(value string) bool {
	inBasicString := false
	inLiteralString := false
	escaped := false
	for _, ch := range value {
		if escaped {
			escaped = false
			continue
		}
		if inBasicString && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' && !inLiteralString {
			inBasicString = !inBasicString
			continue
		}
		if ch == '\'' && !inBasicString {
			inLiteralString = !inLiteralString
			continue
		}
		if ch == '#' && !inBasicString && !inLiteralString {
			return true
		}
	}
	return false
}

func needsMoreTomlValueLines(value string) bool {
	trimmed := strings.TrimSpace(value)
	if strings.HasPrefix(trimmed, `"""`) && strings.Count(trimmed, `"""`) < 2 {
		return true
	}
	if strings.HasPrefix(trimmed, `'''`) && strings.Count(trimmed, `'''`) < 2 {
		return true
	}
	return tomlDelimiterBalance(trimmed) > 0
}

func tomlDelimiterBalance(value string) int {
	balance := 0
	inBasicString := false
	inLiteralString := false
	escaped := false
	for _, ch := range value {
		if escaped {
			escaped = false
			continue
		}
		if inBasicString && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' && !inLiteralString {
			inBasicString = !inBasicString
			continue
		}
		if ch == '\'' && !inBasicString {
			inLiteralString = !inLiteralString
			continue
		}
		if ch == '#' && !inBasicString && !inLiteralString {
			break
		}
		if inBasicString || inLiteralString {
			continue
		}
		switch ch {
		case '[', '{':
			balance++
		case ']', '}':
			if balance > 0 {
				balance--
			}
		}
	}
	return balance
}
