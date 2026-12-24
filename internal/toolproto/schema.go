package toolproto

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strings"
)

var toolNameRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// ToolDeclaration represents a function tool definition supplied by the caller.
type ToolDeclaration struct {
	Type     string         `json:"type"`
	Function FunctionSchema `json:"function"`
}

// FunctionSchema describes an executable tool's name, summary, and JSON Schema inputs.
type FunctionSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// Policy holds compiled tool schemas and selection rules for a single request turn.
type Policy struct {
	SingleCall      bool
	Registry        map[string]FunctionSchema
	ChoiceMode      string // "auto" | "none" | "required" | "function"
	ForcedName      string
	Enabled         bool
	SerializedTools string
}

// CompilePolicy checks tool declarations and selection mode, returning an immutable Policy.
func CompilePolicy(tools []ToolDeclaration, rawChoice any) (*Policy, error) {
	if len(tools) > MaxTools {
		return nil, newProtoErr("ROBIN_TOOL_LIMIT", 400, "too_many_tools")
	}
	reg := make(map[string]FunctionSchema, len(tools))
	for _, t := range tools {
		if t.Type != "function" {
			return nil, newProtoErr("ROBIN_TOOL_TYPE_UNSUPPORTED", 400, "only function tools are supported")
		}
		fn := t.Function
		if !toolNameRE.MatchString(fn.Name) {
			return nil, newProtoErr("ROBIN_TOOL_DECL_INVALID", 400, "invalid tool name")
		}
		if _, dup := reg[fn.Name]; dup {
			return nil, newProtoErr("ROBIN_TOOL_DECL_INVALID", 400, "duplicate tool name")
		}
		if fn.Parameters == nil {
			fn.Parameters = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		reg[fn.Name] = fn
	}

	mode := "auto"
	forced := ""
	switch c := rawChoice.(type) {
	case nil:
		mode = "auto"
	case string:
		switch c {
		case "auto", "none", "required":
			mode = c
		default:
			return nil, newProtoErr("ROBIN_TOOL_CHOICE_UNSUPPORTED", 400, "invalid tool_choice")
		}
	case map[string]any:
		tStr, _ := c["type"].(string)
		fnObj, _ := c["function"].(map[string]any)
		nameStr, _ := fnObj["name"].(string)
		if tStr != "function" || nameStr == "" {
			return nil, newProtoErr("ROBIN_TOOL_CHOICE_UNSUPPORTED", 400, "invalid forced tool_choice")
		}
		if _, ok := reg[nameStr]; !ok {
			return nil, newProtoErr("ROBIN_TOOL_UNKNOWN", 400, "forced tool not declared")
		}
		mode = "function"
		forced = nameStr
	default:
		return nil, newProtoErr("ROBIN_TOOL_CHOICE_UNSUPPORTED", 400, "unsupported tool_choice type")
	}

	if (mode == "required" || forced != "") && len(reg) == 0 {
		return nil, newProtoErr("ROBIN_TOOLS_MISSING", 400, "tool_choice requires declared tools")
	}

	serialized := "[]"
	if len(tools) > 0 {
		if b, err := json.Marshal(tools); err == nil {
			serialized = string(b)
		}
	}
	return &Policy{
		Registry:        reg,
		ChoiceMode:      mode,
		ForcedName:      forced,
		Enabled:         mode != "none" && len(reg) > 0,
		SerializedTools: serialized,
	}, nil
}

// ValidateCall verifies that a decoded invocation satisfies Policy and parameter schema rules.
func (p *Policy) ValidateCall(name string, args map[string]any) error {
	if p == nil || !p.Enabled {
		return newProtoErr("ROBIN_TOOL_FORBIDDEN", 502, "tools disabled")
	}
	fn, ok := p.Registry[name]
	if !ok {
		return newProtoErr("ROBIN_TOOL_UNKNOWN", 502, "tool not declared")
	}
	if p.ForcedName != "" && name != p.ForcedName {
		return newProtoErr("ROBIN_TOOL_CHOICE_MISMATCH", 502, "forced tool mismatch")
	}
	if args == nil {
		return newProtoErr("ROBIN_TOOL_ARGS_INVALID", 502, "arguments must be an object")
	}
	if err := ValidateValueAgainstSchema(args, fn.Parameters, 0); err != nil {
		return newProtoErr("ROBIN_TOOL_SCHEMA_INVALID", 502, err.Error())
	}
	return nil
}

// RequiresToolCall 判断本轮策略是否强制要求至少调用一个工具。
func (p *Policy) RequiresToolCall() bool {
	return p != nil && p.Enabled && (p.ChoiceMode == "required" || p.ForcedName != "")
}

// SingleTargetName 在策略仅指向唯一目标工具时返回其名称，否则返回空串。
func (p *Policy) SingleTargetName() string {
	if p == nil || !p.Enabled {
		return ""
	}
	if p.ForcedName != "" {
		return p.ForcedName
	}
	if len(p.Registry) == 1 {
		for name := range p.Registry {
			return name
		}
	}
	return ""
}

// DeclaredNames 返回已声明工具的有序名称列表。
func (p *Policy) DeclaredNames() []string {
	if p == nil || len(p.Registry) == 0 {
		return nil
	}
	names := make([]string, 0, len(p.Registry))
	for name := range p.Registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ValidateCompletion checks whether mandatory tool selection requirements were met.
func (p *Policy) ValidateCompletion(callCount int) error {
	if p != nil && (p.ChoiceMode == "required" || p.ForcedName != "") && callCount == 0 {
		return newProtoErr("ROBIN_TOOL_CALL_MISSING", 502, "expected at least one tool call")
	}
	return nil
}

// ValidateValueAgainstSchema validates a decoded JSON value against a JSON Schema subset.
func ValidateValueAgainstSchema(val any, schema map[string]any, depth int) error {
	if depth > MaxToolDepth {
		return newProtoErr("ROBIN_TOOL_LIMIT", 502, "schema depth exceeded")
	}
	if len(schema) == 0 {
		return nil
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		for _, branch := range anyOf {
			if bm, ok := branch.(map[string]any); ok {
				if ValidateValueAgainstSchema(val, bm, depth+1) == nil {
					return nil
				}
			}
		}
		return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "value matches none of anyOf branches")
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		matched := 0
		for _, branch := range oneOf {
			if bm, ok := branch.(map[string]any); ok {
				if ValidateValueAgainstSchema(val, bm, depth+1) == nil {
					matched++
				}
			}
		}
		if matched == 0 {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "value matches none of oneOf branches")
		}
		return nil
	}

	nullable, _ := schema["nullable"].(bool)
	if val == nil {
		if nullable {
			return nil
		}
		if tStr, ok := schema["type"].(string); ok && tStr == "null" {
			return nil
		}
		if tArr, ok := schema["type"].([]any); ok {
			for _, item := range tArr {
				if s, _ := item.(string); s == "null" {
					return nil
				}
			}
		}
		if schema["type"] != nil {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "unexpected null")
		}
		return nil
	}

	if constVal, hasConst := schema["const"]; hasConst {
		if CanonicalJSON(val) != CanonicalJSON(constVal) {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "const mismatch")
		}
	}
	if enumList, ok := schema["enum"].([]any); ok && len(enumList) > 0 {
		got := CanonicalJSON(val)
		found := false
		for _, item := range enumList {
			if got == CanonicalJSON(item) {
				found = true
				break
			}
		}
		if !found {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "enum mismatch")
		}
	}

	if rawType, hasType := schema["type"]; hasType {
		if !matchesType(val, rawType) {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "type mismatch")
		}
	}

	switch typed := val.(type) {
	case float64:
		if minV, ok := schema["minimum"].(float64); ok && typed < minV {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "below minimum")
		}
		if maxV, ok := schema["maximum"].(float64); ok && typed > maxV {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "above maximum")
		}
	case string:
		if minL, ok := schema["minLength"].(float64); ok && len([]rune(typed)) < int(minL) {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "string too short")
		}
		if maxL, ok := schema["maxLength"].(float64); ok && len([]rune(typed)) > int(maxL) {
			return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "string too long")
		}
	case []any:
		if itemSchema, ok := schema["items"].(map[string]any); ok {
			for _, elem := range typed {
				if err := ValidateValueAgainstSchema(elem, itemSchema, depth+1); err != nil {
					return err
				}
			}
		}
	case map[string]any:
		props, _ := schema["properties"].(map[string]any)
		if reqList, ok := schema["required"].([]any); ok {
			for _, rk := range reqList {
				if key, ok := rk.(string); ok {
					if _, exists := typed[key]; !exists {
						return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "missing required property: "+key)
					}
				}
			}
		}
		if reqStrs, ok := schema["required"].([]string); ok {
			for _, key := range reqStrs {
				if _, exists := typed[key]; !exists {
					return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "missing required property: "+key)
				}
			}
		}
		addProps, hasAdd := schema["additionalProperties"].(bool)
		for k, v := range typed {
			if pSchema, ok := props[k].(map[string]any); ok {
				if err := ValidateValueAgainstSchema(v, pSchema, depth+1); err != nil {
					return err
				}
			} else if hasAdd && !addProps {
				return newProtoErr("ROBIN_SCHEMA_VIOLATION", 502, "unexpected property: "+k)
			}
		}
	}
	return nil
}

func matchesType(val any, rawType any) bool {
	if s, ok := rawType.(string); ok {
		return checkSingleType(val, s)
	}
	if arr, ok := rawType.([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && checkSingleType(val, s) {
				return true
			}
		}
		return false
	}
	return true
}

func checkSingleType(val any, t string) bool {
	switch t {
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "number":
		f, ok := val.(float64)
		return ok && !math.IsNaN(f) && !math.IsInf(f, 0)
	case "integer":
		f, ok := val.(float64)
		return ok && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "null":
		return val == nil
	default:
		return true
	}
}

// BuildToolInstruction composes the Robin2API text-protocol guidance for external tools.
func BuildToolInstruction(policy *Policy) string {
	if policy == nil || !policy.Enabled {
		return strings.Join([]string{
			"Respond directly to the latest user message using any provided tool outputs.",
			"External tool execution is disabled for this turn: do not output ```tool_call fences, do not fabricate tool results, and do not write conversation speaker tags such as [Caller tool result], ### User, or ### Assistant.",
			"For illustrative JSON snippets, use ordinary ```json blocks.",
		}, " ")
	}
	rule := "Invoke a declared function only when required to answer accurately."
	if policy.ForcedName != "" {
		rule = "Mandatory rule: invoke only the function named \"" + policy.ForcedName + "\" on this turn."
	} else if policy.ChoiceMode == "required" {
		rule = "Mandatory rule: invoke at least one function from the catalog below on this turn."
	}
	parallel := "Use separate blocks for parallel invocations."
	if policy.SingleCall {
		parallel = "Emit at most ONE tool call and wait for the result before any next call."
	}
	return strings.Join([]string{
		"## External Function Catalog (Text-Fence Dispatch, NOT Native Function Calling)",
		policy.SerializedTools,
		"CRITICAL: Upstream native/internal function-calling channels are DISABLED on this backend and will return `function does not exist` internally. Ignore any internal tool channel errors and NEVER call tools internally.",
		"Always invoke declared functions exclusively through visible UTF-8 Markdown text using a dedicated top-level fenced block on separate lines:",
		"```tool_call",
		`{"name":"function_name","arguments":{}}`,
		"```",
		"Formatting rules:",
		"- Place one strict UTF-8 JSON object inside each ```tool_call block, matching ALL required schema properties and parameter types (escape all string newlines as \\n; no trailing commas). " + parallel,
		"- Only the host client runs functions. Never fabricate outputs or call undeclared names.",
		"- End your message immediately once your ```tool_call block(s) are written; do not output [Caller tool result], ### User, or ### Assistant tags.",
		"- Reserve top-level ```tool_call blocks solely for real invocations; use ```json blocks when displaying sample payloads.",
		rule,
	}, "\n")
}

// BuildToolTailReminder 在对话末尾追加简洁的工具调用格式提醒。
func BuildToolTailReminder(policy *Policy) string {
	if policy == nil || !policy.Enabled {
		return ""
	}
	if policy.ForcedName != "" {
		return "\n\n[Dispatch Note]\nBuilt-in native function hooks are disabled. You MUST invoke \"" + policy.ForcedName + "\" by outputting a top-level ```tool_call fenced JSON block (`{\"name\":\"" + policy.ForcedName + "\",\"arguments\":{...}}`) with properly escaped JSON string newlines, then end the turn immediately without writing [Caller tool result]."
	}
	if policy.SingleCall {
		if policy.ChoiceMode == "required" {
			return "\n\n[Dispatch Note] Emit exactly one declared function in a tool_call fence and wait for its result."
		}
		return "\n\n[Dispatch Note] Emit at most one tool_call block. Wait for its result before calling another tool."
	}
	if policy.ChoiceMode == "required" {
		names := strings.Join(policy.DeclaredNames(), ", ")
		return "\n\n[Dispatch Note]\nBuilt-in native function hooks are disabled. You MUST invoke at least one declared function (" + names + ") on this turn by outputting one or more top-level ```tool_call fenced JSON blocks (`{\"name\":\"...\",\"arguments\":{...}}`) with properly escaped JSON string newlines, then end the turn immediately without writing [Caller tool result]."
	}
	return "\n\n[Dispatch Note]\nBuilt-in native function hooks are disabled. To run a declared function, output a top-level ```tool_call JSON block (`{\"name\":\"...\",\"arguments\":{...}}`) with properly escaped JSON string newlines and end the turn immediately without writing [Caller tool result]."
}

// BuildToolRecoveryInstruction 在自动纠偏重试时追加明确格式与缺失字段要求。
func BuildToolRecoveryInstruction(policy *Policy, errCode, detail string) string {
	if policy == nil || !policy.Enabled {
		return ""
	}
	if errCode == "ROBIN_PARALLEL_TOOL_CALLS_DISABLED" {
		return "\n\n[Format Recovery Notice] No calls ran. Emit exactly one tool_call block for the first necessary operation and wait for its result."
	}
	target := "a declared function"
	if policy.ForcedName != "" {
		target = `"` + policy.ForcedName + `"`
	} else if names := policy.DeclaredNames(); len(names) > 0 {
		target = "one of [" + strings.Join(names, ", ") + "]"
	}
	reason := errCode
	if strings.TrimSpace(detail) != "" {
		reason = errCode + ": " + strings.TrimSpace(detail)
	}
	return "\n\n[Format Recovery Notice]\nYour previous attempt failed validation (" + reason + "). Do NOT write ordinary prose alone. Output a valid top-level ```tool_call fenced block containing strict JSON invoking " + target + ` ({"name":...,"arguments":{...}}). Include EVERY required schema property, escape all newlines inside JSON strings as \n, and stop immediately after closing the fence.`
}

// FormatCallerToolResult encodes a host-executed tool output with tool_call_id first.
func FormatCallerToolResult(toolCallID, content string, callIndex *int, name string) string {
	type payload struct {
		ToolCallID string `json:"tool_call_id"`
		CallIndex  *int   `json:"call_index,omitempty"`
		Name       string `json:"name,omitempty"`
		Content    string `json:"content"`
	}
	b, _ := json.Marshal(payload{
		ToolCallID: toolCallID,
		CallIndex:  callIndex,
		Name:       name,
		Content:    content,
	})
	return "[Caller tool result]\n" + string(b)
}
