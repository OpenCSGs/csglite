package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/opencsgs/csglite/pkg/api"
)

const maxOpenAIToolNameLen = 64

type responsesToolIdentity struct {
	Namespace string
	Name      string
}

// responsesToolRegistry maps flattened OpenAI Chat Completions tool names back
// to their original Responses API (namespace, name) identities and resolves
// incoming tool_choice and replayed function_call items to the same wire alias.
type responsesToolRegistry struct {
	byAlias      map[string]responsesToolIdentity
	byIdentity   map[responsesToolIdentity]string
	byUniqueName map[string]string
	ambiguous    map[string]struct{}
	usedAliases  map[string]struct{}
}

func newResponsesToolRegistry() *responsesToolRegistry {
	return &responsesToolRegistry{
		byAlias:      make(map[string]responsesToolIdentity),
		byIdentity:   make(map[responsesToolIdentity]string),
		byUniqueName: make(map[string]string),
		ambiguous:    make(map[string]struct{}),
		usedAliases:  make(map[string]struct{}),
	}
}

func (r *responsesToolRegistry) record(alias string, id responsesToolIdentity) {
	r.byAlias[alias] = id
	r.byIdentity[id] = alias
	r.usedAliases[alias] = struct{}{}

	if _, dup := r.ambiguous[id.Name]; dup {
		return
	}
	if prev, exists := r.byUniqueName[id.Name]; exists && prev != alias {
		delete(r.byUniqueName, id.Name)
		r.ambiguous[id.Name] = struct{}{}
		return
	}
	r.byUniqueName[id.Name] = alias
}

func (r *responsesToolRegistry) registerTopLevel(name string) (string, bool) {
	id := responsesToolIdentity{Name: name}
	if _, exists := r.byIdentity[id]; exists {
		return "", false
	}
	alias := name
	if _, taken := r.usedAliases[alias]; taken {
		alias = r.allocateAlias("", name)
	}
	r.record(alias, id)
	return alias, true
}

func (r *responsesToolRegistry) registerNamespaced(namespace, name string) (string, bool) {
	id := responsesToolIdentity{Namespace: namespace, Name: name}
	if _, exists := r.byIdentity[id]; exists {
		return "", false
	}
	alias := r.allocateAlias(namespace, name)
	r.record(alias, id)
	return alias, true
}

func (r *responsesToolRegistry) allocateAlias(namespace, name string) string {
	raw := name
	if namespace != "" {
		raw = namespace + "__" + name
	}
	if isValidOpenAIToolName(raw) {
		if _, taken := r.usedAliases[raw]; !taken {
			return raw
		}
	}

	base := sanitizeOpenAIToolNameSegment(raw)
	if base == "" {
		base = "tool"
	}
	sum := sha256.Sum256([]byte(namespace + "\x00" + name))
	hash := hex.EncodeToString(sum[:4])
	candidate := joinAliasWithSuffix(base, "_"+hash)
	if _, taken := r.usedAliases[candidate]; !taken {
		return candidate
	}
	for suffix := 2; ; suffix++ {
		candidate = joinAliasWithSuffix(base, fmt.Sprintf("_%s_%d", hash, suffix))
		if _, taken := r.usedAliases[candidate]; !taken {
			return candidate
		}
	}
}

func joinAliasWithSuffix(base, suffix string) string {
	maxBase := maxOpenAIToolNameLen - len(suffix)
	if maxBase < 1 {
		return suffix[:maxOpenAIToolNameLen]
	}
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "_-")
		if base == "" {
			base = "t"
		}
	}
	return base + suffix
}

func isValidOpenAIToolName(name string) bool {
	if name == "" || len(name) > maxOpenAIToolNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isOpenAIToolNameChar(name[i]) {
			return false
		}
	}
	return true
}

func isOpenAIToolNameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func sanitizeOpenAIToolNameSegment(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		if isOpenAIToolNameChar(value[i]) {
			b.WriteByte(value[i])
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// resolve restores the original Responses API (namespace, name) identity from
// an OpenAI Chat Completions wire tool name.
func (r *responsesToolRegistry) resolve(wireName string) (namespace, name string) {
	if r == nil {
		return "", wireName
	}
	if id, ok := r.byAlias[wireName]; ok {
		return id.Namespace, id.Name
	}
	return "", wireName
}

// wireNameForInput maps a Responses API (namespace, name) pair from tool_choice
// or replayed function_call items to the flattened OpenAI wire tool name.
func (r *responsesToolRegistry) wireNameForInput(namespace, name string) string {
	if r == nil || name == "" {
		return name
	}
	if alias, ok := r.byIdentity[responsesToolIdentity{Namespace: namespace, Name: name}]; ok {
		return alias
	}
	if namespace == "" {
		if _, knownAlias := r.byAlias[name]; knownAlias {
			return name
		}
		if alias, ok := r.byUniqueName[name]; ok {
			return alias
		}
	}
	return name
}

type parsedResponsesTool struct {
	namespace   string
	name        string
	description string
	parameters  interface{}
	strict      *bool
}

func responsesToolsToOpenAITools(rawTools []map[string]interface{}) []api.Tool {
	tools, _ := responsesToolsToOpenAIToolsWithRegistry(rawTools)
	return tools
}

func responsesToolsToOpenAIToolsWithRegistry(rawTools []map[string]interface{}) ([]api.Tool, *responsesToolRegistry) {
	var parsed []parsedResponsesTool
	for _, raw := range rawTools {
		collectResponsesFunctionTools(raw, "", "", &parsed)
	}

	reg := newResponsesToolRegistry()
	tools := make([]api.Tool, 0, len(parsed))

	// Two-pass registration guarantees top-level tool names keep their exact
	// wire name and can never be shadowed by a flattened namespace alias.
	aliases := make([]string, len(parsed))
	keep := make([]bool, len(parsed))
	for i, item := range parsed {
		if item.namespace != "" {
			continue
		}
		alias, ok := reg.registerTopLevel(item.name)
		aliases[i] = alias
		keep[i] = ok
	}
	for i, item := range parsed {
		if item.namespace == "" {
			continue
		}
		alias, ok := reg.registerNamespaced(item.namespace, item.name)
		aliases[i] = alias
		keep[i] = ok
	}

	for i, item := range parsed {
		if !keep[i] {
			continue
		}
		tools = append(tools, api.Tool{
			Type: "function",
			Function: api.ToolFunction{
				Name:        aliases[i],
				Description: item.description,
				Parameters:  item.parameters,
				Strict:      item.strict,
			},
		})
	}
	return tools, reg
}

func collectResponsesFunctionTools(raw map[string]interface{}, parentNamespace, parentDescription string, out *[]parsedResponsesTool) {
	if raw == nil {
		return
	}
	switch stringValue(raw["type"]) {
	case "namespace":
		ns := stringValue(raw["name"])
		if parentNamespace != "" && ns != "" {
			ns = parentNamespace + "__" + ns
		} else if ns == "" {
			ns = parentNamespace
		}
		nsDesc := stringValue(raw["description"])
		if nsDesc == "" {
			nsDesc = parentDescription
		}
		for _, child := range responsesRawToolSlice(raw["tools"]) {
			collectResponsesFunctionTools(child, ns, nsDesc, out)
		}
	case "function":
		item, ok := parseResponsesFunctionTool(raw, parentNamespace, parentDescription)
		if ok {
			*out = append(*out, item)
		}
	}
}

func responsesRawToolSlice(raw interface{}) []map[string]interface{} {
	switch list := raw.(type) {
	case []map[string]interface{}:
		return list
	case []interface{}:
		out := make([]map[string]interface{}, 0, len(list))
		for _, elem := range list {
			if m, ok := elem.(map[string]interface{}); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func parseResponsesFunctionTool(raw map[string]interface{}, parentNamespace, parentDescription string) (parsedResponsesTool, bool) {
	ns := stringValue(raw["namespace"])
	if ns == "" {
		ns = parentNamespace
	}
	name := stringValue(raw["name"])
	description := stringValue(raw["description"])
	parameters := raw["parameters"]
	strict := boolPtrValue(raw["strict"])

	if nested, ok := raw["function"].(map[string]interface{}); ok {
		if nestedNS := stringValue(nested["namespace"]); nestedNS != "" {
			ns = nestedNS
		}
		if nestedName := stringValue(nested["name"]); nestedName != "" {
			name = nestedName
		}
		if nestedDescription := stringValue(nested["description"]); nestedDescription != "" {
			description = nestedDescription
		}
		if nestedParameters, ok := nested["parameters"]; ok {
			parameters = nestedParameters
		}
		if nestedStrict := boolPtrValue(nested["strict"]); nestedStrict != nil {
			strict = nestedStrict
		}
	}
	if name == "" {
		return parsedResponsesTool{}, false
	}
	if description == "" && parentDescription != "" {
		description = parentDescription
	}
	return parsedResponsesTool{
		namespace:   ns,
		name:        name,
		description: description,
		parameters:  parameters,
		strict:      strict,
	}, true
}

func boolPtrValue(raw interface{}) *bool {
	b, ok := raw.(bool)
	if !ok {
		return nil
	}
	return &b
}

func responsesToolChoiceToOpenAI(choice interface{}) interface{} {
	return responsesToolChoiceToOpenAIWithRegistry(choice, nil)
}

func responsesToolChoiceToOpenAIWithRegistry(choice interface{}, reg *responsesToolRegistry) interface{} {
	switch value := choice.(type) {
	case nil:
		return nil
	case string:
		return strings.TrimSpace(value)
	case map[string]interface{}:
		if toolType := stringValue(value["type"]); toolType == "function" {
			name := stringValue(value["name"])
			namespace := stringValue(value["namespace"])
			if fn, ok := value["function"].(map[string]interface{}); ok {
				if nestedName := stringValue(fn["name"]); nestedName != "" {
					name = nestedName
				}
				if nestedNS := stringValue(fn["namespace"]); nestedNS != "" {
					namespace = nestedNS
				}
			}
			if name != "" {
				return map[string]interface{}{
					"type": "function",
					"function": map[string]interface{}{
						"name": reg.wireNameForInput(namespace, name),
					},
				}
			}
		}
		return value
	default:
		return choice
	}
}
