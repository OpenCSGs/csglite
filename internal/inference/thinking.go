package inference

import (
	"fmt"
	"strings"
)

// normalizeTemplateThinkingRequestBody adapts model-family thinking controls
// (top-level enable_thinking, thinking.type, reasoning_effort="none") into
// chat_template_kwargs.enable_thinking for local Jinja-template runtimes such
// as llama.cpp and SGLang when the caller did not already set
// chat_template_kwargs.enable_thinking explicitly. Original fields are kept
// intact so runtimes that interpret them natively continue to receive them.
func normalizeTemplateThinkingRequestBody(reqBody map[string]interface{}) map[string]interface{} {
	if len(reqBody) == 0 {
		return reqBody
	}
	enableThinking, ok := inferTemplateEnableThinking(reqBody)
	if !ok {
		return reqBody
	}
	existingKwargs, _ := reqBody["chat_template_kwargs"].(map[string]interface{})
	if existingKwargs != nil {
		if _, explicit := existingKwargs["enable_thinking"]; explicit {
			return reqBody
		}
	}

	out := cloneOpenAIRequestBody(reqBody)
	kwargs := make(map[string]interface{}, len(existingKwargs)+1)
	for k, v := range existingKwargs {
		kwargs[k] = v
	}
	kwargs["enable_thinking"] = enableThinking
	out["chat_template_kwargs"] = kwargs
	return out
}

func inferTemplateEnableThinking(reqBody map[string]interface{}) (bool, bool) {
	if raw, exists := reqBody["enable_thinking"]; exists {
		if enabled, ok := raw.(bool); ok {
			return enabled, true
		}
	}
	if raw, exists := reqBody["thinking"]; exists && raw != nil {
		switch v := raw.(type) {
		case bool:
			return v, true
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "disabled", "false", "off", "none":
				return false, true
			case "enabled", "true", "on":
				return true, true
			}
		case map[string]interface{}:
			switch strings.ToLower(strings.TrimSpace(fmt.Sprint(v["type"]))) {
			case "disabled", "false", "off", "none":
				return false, true
			case "enabled", "true", "on":
				return true, true
			}
		}
	}
	if raw, exists := reqBody["reasoning_effort"]; exists {
		if effort, ok := raw.(string); ok {
			switch strings.ToLower(strings.TrimSpace(effort)) {
			case "none", "disabled", "off":
				return false, true
			}
		}
	}
	return false, false
}
