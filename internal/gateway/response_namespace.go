package gateway

import (
	"encoding/json"

	"github.com/vilk/robin2api/internal/toolproto"
)

// Only names in the current catalogue can be expanded back into a namespace.
// Never split a plain function merely because its name contains underscores.
type responseName struct {
	namespace, name string
	custom          bool
}
type responseNames map[string]responseName

func responseToolName(item map[string]any) string {
	name, _ := item["name"].(string)
	if ns, _ := item["namespace"].(string); ns != "" {
		return ns + "__" + name
	}
	return name
}

func responseDeclarations(tools []map[string]any) ([]toolproto.ToolDeclaration, responseNames, error) {
	names := make(responseNames)
	var decls []toolproto.ToolDeclaration
	invalid := &toolproto.ProtoError{Status: 400, Code: "ROBIN_TOOL_DECL_INVALID", Message: "Invalid or conflicting tool declaration. Custom tools support text format only."}
	add := func(ns string, fn map[string]any) bool {
		name, _ := fn["name"].(string)
		custom := fn["type"] == "custom"
		if custom && fn["format"] != nil {
			format, _ := fn["format"].(map[string]any)
			if format["type"] != "text" {
				return false
			}
		}
		if name == "" || (!custom && fn["type"] != "function") {
			return false
		}
		key := name
		if ns != "" {
			key = ns + "__" + name
		}
		if _, exists := names[key]; exists {
			return false
		}
		names[key] = responseName{ns, name, custom}
		desc, _ := fn["description"].(string)
		params, _ := fn["parameters"].(map[string]any)
		if custom {
			desc += "\nPut the complete raw text in the input field."
			params = map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"input": map[string]any{"type": "string"}},
				"required":             []string{"input"},
				"additionalProperties": false,
			}
		}
		decls = append(decls, toolproto.ToolDeclaration{
			Type: "function",
			Function: toolproto.FunctionSchema{
				Name:        key,
				Description: desc,
				Parameters:  params,
			},
		})
		return true
	}
	for _, tool := range tools {
		switch tool["type"] {
		case "custom", "function":
			if !add("", tool) {
				return nil, nil, invalid
			}
		case "namespace":
			ns, _ := tool["name"].(string)
			nested, _ := tool["tools"].([]any)
			if ns == "" || len(nested) == 0 {
				return nil, nil, invalid
			}
			for _, raw := range nested {
				fn, _ := raw.(map[string]any)
				if !add(ns, fn) {
					return nil, nil, invalid
				}
			}
		}
	}
	return decls, names, nil
}

func (names responseNames) item(id string, tc toolproto.ParsedToolCall, status string) map[string]any {
	name := tc.Function.Name
	args := tc.Function.Arguments
	if status == "in_progress" {
		args = ""
	}
	out := map[string]any{
		"id":        id,
		"type":      "function_call",
		"status":    status,
		"call_id":   tc.ID,
		"name":      name,
		"arguments": args,
	}
	if names[name].custom {
		var payload struct {
			Input string `json:"input"`
		}
		if status != "in_progress" {
			_ = json.Unmarshal([]byte(args), &payload)
		}
		delete(out, "arguments")
		out["type"] = "custom_tool_call"
		out["input"] = payload.Input
	}
	if ref, ok := names[name]; ok && ref.namespace != "" {
		out["name"] = ref.name
		out["namespace"] = ref.namespace
	}
	return out
}
