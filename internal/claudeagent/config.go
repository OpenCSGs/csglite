package claudeagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencsgs/csglite/internal/safefile"
)

const (
	ProviderID    = "csghub-lite"
	ManagedAPIKey = "csghub-lite"
)

var managedEnvKeys = []string{
	"ANTHROPIC_BASE_URL",
	"ANTHROPIC_API_KEY",
	"ANTHROPIC_AUTH_TOKEN",
	"CLAUDE_API_BASE_URL",
	"CLAUDE_API_KEY",
	"CLAUDE_CODE_ATTRIBUTION_HEADER",
	"CLAUDE_CODE_AUTO_MODE_SERVER",
}

// SyncConfig persists Claude Code settings to ~/.claude/settings.json
// so that subsequent launches without csghub-lite will still use the
// configured API endpoint.
func SyncConfig(serverURL, apiKey, modelID string) error {
	settingsPath, err := SettingsPath()
	if err != nil {
		return err
	}

	if err := syncJSONFile(settingsPath, func(doc map[string]interface{}) {
		if modelID = strings.TrimSpace(modelID); modelID != "" {
			doc["model"] = modelID
		}
		env := ensureObject(doc, "env")
		for key, value := range GatewayEnv(serverURL, apiKey) {
			env[key] = value
		}
		delete(env, "ANTHROPIC_API_KEY")
	}); err != nil {
		return err
	}

	// Claude Code 2.0.65+ can ignore ANTHROPIC_BASE_URL from settings until
	// onboarding completes, and instead calls api.anthropic.com (breaking
	// gateway-only setups). Mark onboarding complete in ~/.claude.json.
	// See anthropics/claude-code#13827 and #26935.
	return syncClaudeDotJSONOnboardingComplete()
}

// GatewayEnv configures Claude Code to authenticate to Lite with a Bearer token.
func GatewayEnv(serverURL, token string) map[string]string {
	baseURL := strings.TrimRight(serverURL, "/")
	token = strings.TrimSpace(token)
	return map[string]string{
		"ANTHROPIC_BASE_URL":             baseURL,
		"ANTHROPIC_AUTH_TOKEN":           token,
		"CLAUDE_API_BASE_URL":            baseURL,
		"CLAUDE_API_KEY":                 token,
		"CLAUDE_CODE_ATTRIBUTION_HEADER": "0",
		// Keep the auto mode client-side checks for gateways without the hosted classifier.
		"CLAUDE_CODE_AUTO_MODE_SERVER": "0",
	}
}

// LaunchSettingsJSON also clears any API key inherited from a settings file.
func LaunchSettingsJSON(serverURL string) string {
	env := GatewayEnv(serverURL, ManagedAPIKey)
	env["ANTHROPIC_API_KEY"] = ""
	payload, _ := json.Marshal(map[string]map[string]string{
		"env":         env,
		"permissions": {"defaultMode": "acceptEdits"},
	})
	return string(payload)
}

func IsManagedConfigData(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	env, _ := doc["env"].(map[string]interface{})
	return envString(env, "ANTHROPIC_AUTH_TOKEN") == ManagedAPIKey ||
		envString(env, "ANTHROPIC_API_KEY") == ManagedAPIKey ||
		envString(env, "CLAUDE_API_KEY") == ManagedAPIKey
}

// MatchesManagedProviderConfigData reports whether the Claude Code fields
// owned by csghub-lite still point at the expected local provider. Unrelated
// settings are intentionally ignored because Claude Code and users update them
// independently.
func MatchesManagedProviderConfigData(data []byte, serverURL, apiKey string) bool {
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return false
	}
	env, _ := doc["env"].(map[string]interface{})
	baseURL := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	apiKey = strings.TrimSpace(apiKey)
	bearer := envString(env, "ANTHROPIC_AUTH_TOKEN")
	legacyKey := envString(env, "ANTHROPIC_API_KEY")
	matchesCredential := (bearer == apiKey && legacyKey == "") || (bearer == "" && legacyKey == apiKey)
	return envString(env, "ANTHROPIC_BASE_URL") == baseURL &&
		envString(env, "CLAUDE_API_BASE_URL") == baseURL &&
		envString(env, "CLAUDE_API_KEY") == apiKey &&
		envString(env, "CLAUDE_CODE_ATTRIBUTION_HEADER") == "0" &&
		matchesCredential
}

// RestoreNativeConfigData restores only the Claude Code fields managed by
// csghub-lite. Settings that Claude Code or the user changed after enabling
// OpenCSG remain untouched.
func RestoreNativeConfigData(currentData, originalData []byte, originalExisted bool) error {
	path, err := SettingsPath()
	if err != nil {
		return err
	}

	current := make(map[string]interface{})
	if len(currentData) > 0 {
		if err := json.Unmarshal(currentData, &current); err != nil {
			return err
		}
	}
	original := make(map[string]interface{})
	if originalExisted && len(originalData) > 0 {
		if err := json.Unmarshal(originalData, &original); err != nil {
			// Preserve the exact pre-switch file when it was malformed.
			return safefile.Write(path, originalData, 0o644)
		}
	}

	restoreJSONValue(current, original, "model")
	currentEnv, _ := current["env"].(map[string]interface{})
	originalEnv, _ := original["env"].(map[string]interface{})
	for _, key := range managedEnvKeys {
		restoreJSONValue(currentEnv, originalEnv, key)
	}
	if len(currentEnv) == 0 {
		delete(current, "env")
	} else {
		current["env"] = currentEnv
	}

	if len(current) == 0 {
		if !originalExisted {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		return safefile.Write(path, originalData, 0o644)
	}

	out, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return safefile.Write(path, out, 0o644)
}

// RemoveManagedConfig removes settings written by legacy csghub-lite launches
// when no exact pre-switch snapshot is available.
func RemoveManagedConfig() error {
	path, err := SettingsPath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	if !IsManagedConfigData(data) {
		return nil
	}

	delete(doc, "model")
	if env, ok := doc["env"].(map[string]interface{}); ok {
		for _, key := range managedEnvKeys {
			delete(env, key)
		}
		if len(env) == 0 {
			delete(doc, "env")
		}
	}

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return safefile.Write(path, out, 0o644)
}

func envString(env map[string]interface{}, key string) string {
	if env == nil {
		return ""
	}
	value, _ := env[key].(string)
	return strings.TrimSpace(value)
}

func restoreJSONValue(current, original map[string]interface{}, key string) {
	if current == nil {
		return
	}
	if value, ok := original[key]; ok {
		current[key] = value
		return
	}
	delete(current, key)
}

// SettingsPath returns the path to Claude Code's settings.json.
func SettingsPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".claude", "settings.json"), nil
}

func syncJSONFile(path string, mutate func(map[string]interface{})) error {
	doc := map[string]interface{}{}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			// If the file is malformed, start fresh
			doc = map[string]interface{}{}
		}
	}

	mutate(doc)

	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return safefile.Write(path, data, 0o644)
}

func ensureObject(parent map[string]interface{}, key string) map[string]interface{} {
	if child, ok := parent[key].(map[string]interface{}); ok {
		return child
	}
	child := map[string]interface{}{}
	parent[key] = child
	return child
}

func syncClaudeDotJSONOnboardingComplete() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(home, ".claude.json")

	data, readErr := os.ReadFile(path)
	doc := map[string]interface{}{}
	if readErr == nil && len(data) > 0 {
		if err := json.Unmarshal(data, &doc); err != nil {
			// Avoid overwriting a malformed file; settings + launch env still apply.
			return nil
		}
	} else if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}

	if v, ok := doc["hasCompletedOnboarding"].(bool); ok && v {
		return nil
	}
	doc["hasCompletedOnboarding"] = true

	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return safefile.Write(path, out, 0o644)
}
