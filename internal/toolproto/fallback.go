package toolproto

import (
	"encoding/json"
	"regexp"
	"strings"
)

var xmlToolCallRE = regexp.MustCompile(`(?is)<tool_call>\s*([\s\S]*?)\s*</tool_call>`)

// ExtractFallbackToolCalls 在主切分器未提取到 ```tool_call 时尝试从常见兼容格式中兜底恢复工具调用：
// 1. 所有工具启用模式下：识别显式 <tool_call>...</tool_call> 标签；
// 2. 在强制工具调用模式（required / function）下：扫描 ```json / 普通代码块以及顶层平衡 JSON，
//    支持单对象、调用数组，以及唯一目标工具的直接参数对象，均须通过 Schema 校验。
func ExtractFallbackToolCalls(text string, policy *Policy, idGen func() string) ([]ParsedToolCall, string) {
	if policy == nil || !policy.Enabled || strings.TrimSpace(text) == "" {
		return nil, text
	}
	if idGen == nil {
		idGen = generateCallID
	}

	// 1. 显式 <tool_call>...</tool_call> 标签提取
	if calls, cleaned := extractByRegex(text, xmlToolCallRE, 1, policy, idGen, policy.RequiresToolCall()); len(calls) > 0 {
		return calls, cleaned
	}

	if !policy.RequiresToolCall() {
		return nil, text
	}

	// 2. 强制模式下：扫描 Markdown 代码围栏（如 ```json / ``` / 缩进的 ```tool_call）
	if calls, cleaned := extractFromFencedBlocks(text, policy, idGen); len(calls) > 0 {
		return calls, cleaned
	}

	// 3. 强制模式下：扫描正文中的顶层平衡 JSON 对象或数组
	if calls, cleaned := extractFromBalancedJSON(text, policy, idGen); len(calls) > 0 {
		return calls, cleaned
	}

	return nil, text
}

func extractByRegex(text string, re *regexp.Regexp, payloadGroup int, policy *Policy, idGen func() string, allowDirect bool) ([]ParsedToolCall, string) {
	matches := re.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil, text
	}
	var allCalls []ParsedToolCall
	var sb strings.Builder
	lastEnd := 0
	matchedAny := false

	for _, loc := range matches {
		fullStart, fullEnd := loc[0], loc[1]
		pStart, pEnd := loc[payloadGroup*2], loc[payloadGroup*2+1]
		if pStart < 0 || pEnd < 0 {
			continue
		}
		calls := tryParseCandidateJSON(text[pStart:pEnd], policy, idGen, allowDirect)
		if len(calls) == 0 {
			continue
		}
		matchedAny = true
		sb.WriteString(text[lastEnd:fullStart])
		lastEnd = fullEnd
		allCalls = append(allCalls, calls...)
		if len(allCalls) >= MaxToolCalls {
			allCalls = allCalls[:MaxToolCalls]
			break
		}
	}
	if !matchedAny {
		return nil, text
	}
	sb.WriteString(text[lastEnd:])
	return allCalls, strings.TrimSpace(sb.String())
}

func extractFromFencedBlocks(text string, policy *Policy, idGen func() string) ([]ParsedToolCall, string) {
	type blockSpan struct {
		start int
		end   int
		info  string
		body  string
	}
	var blocks []blockSpan
	pos := 0
	for pos < len(text) {
		lineStart := pos
		nl := strings.IndexByte(text[pos:], '\n')
		var line string
		if nl < 0 {
			line = text[pos:]
			pos = len(text)
		} else {
			line = text[pos : pos+nl+1]
			pos += nl + 1
		}
		trimmed := strings.TrimLeft(strings.TrimRight(line, "\r\n"), " \t")
		if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
			continue
		}
		marker := trimmed[0]
		width := 0
		for width < len(trimmed) && trimmed[width] == marker {
			width++
		}
		if width < 3 {
			continue
		}
		info := strings.ToLower(strings.TrimSpace(trimmed[width:]))
		bodyStart := pos
		bodyEnd := -1
		blockEnd := pos
		for pos < len(text) {
			curStart := pos
			cnl := strings.IndexByte(text[pos:], '\n')
			var cline string
			if cnl < 0 {
				cline = text[pos:]
				pos = len(text)
			} else {
				cline = text[pos : pos+cnl+1]
				pos += cnl + 1
			}
			ct := strings.TrimSpace(cline)
			if len(ct) >= width {
				allMarker := true
				for k := 0; k < len(ct); k++ {
					if ct[k] != marker {
						allMarker = false
						break
					}
				}
				if allMarker {
					bodyEnd = curStart
					blockEnd = pos
					break
				}
			}
		}
		if bodyEnd < 0 {
			// 未闭合围栏也检查一次到末尾的内容，兼容末尾漏写闭合反引号的情况
			bodyEnd = len(text)
			blockEnd = len(text)
		}
		blocks = append(blocks, blockSpan{
			start: lineStart,
			end:   blockEnd,
			info:  info,
			body:  text[bodyStart:bodyEnd],
		})
	}

	if len(blocks) == 0 {
		return nil, text
	}
	var allCalls []ParsedToolCall
	var sb strings.Builder
	lastEnd := 0
	matchedAny := false

	for _, blk := range blocks {
		if blk.info != "" && blk.info != "json" && blk.info != "jsonc" && !isToolFenceInfo(blk.info) {
			continue
		}
		calls := tryParseCandidateJSON(blk.body, policy, idGen, true)
		if len(calls) == 0 {
			continue
		}
		matchedAny = true
		sb.WriteString(text[lastEnd:blk.start])
		lastEnd = blk.end
		allCalls = append(allCalls, calls...)
		if len(allCalls) >= MaxToolCalls {
			allCalls = allCalls[:MaxToolCalls]
			break
		}
	}
	if !matchedAny {
		return nil, text
	}
	sb.WriteString(text[lastEnd:])
	return allCalls, strings.TrimSpace(sb.String())
}

func extractFromBalancedJSON(text string, policy *Policy, idGen func() string) ([]ParsedToolCall, string) {
	type span struct {
		start int
		end   int
		calls []ParsedToolCall
	}
	var found []span
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch != '{' && ch != '[' {
			continue
		}
		end := findBalancedJSONEnd(text, i)
		if end <= i {
			continue
		}
		calls := tryParseCandidateJSON(text[i:end], policy, idGen, true)
		if len(calls) > 0 {
			found = append(found, span{start: i, end: end, calls: calls})
			i = end - 1
			continue
		}
	}
	if len(found) == 0 {
		return nil, text
	}
	var allCalls []ParsedToolCall
	var sb strings.Builder
	lastEnd := 0
	for _, sp := range found {
		sb.WriteString(text[lastEnd:sp.start])
		lastEnd = sp.end
		allCalls = append(allCalls, sp.calls...)
		if len(allCalls) >= MaxToolCalls {
			allCalls = allCalls[:MaxToolCalls]
			break
		}
	}
	sb.WriteString(text[lastEnd:])
	return allCalls, strings.TrimSpace(sb.String())
}

func findBalancedJSONEnd(s string, start int) int {
	if start >= len(s) || (s[start] != '{' && s[start] != '[') {
		return -1
	}
	depth := 0
	inString := false
	escaped := false
	limit := start + MaxToolBytes
	if limit > len(s) {
		limit = len(s)
	}
	for i := start; i < limit; i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
			if depth > MaxToolDepth+4 {
				return -1
			}
		case '}', ']':
			depth--
			if depth == 0 {
				return i + 1
			}
			if depth < 0 {
				return -1
			}
		}
	}
	return -1
}

func tryParseCandidateJSON(raw string, policy *Policy, idGen func() string, allowDirect bool) []ParsedToolCall {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxToolBytes {
		return nil
	}
	val, err := ParseBoundedJSONLenient(trimmed, 502)
	if err != nil {
		return nil
	}

	var objs []map[string]any
	switch v := val.(type) {
	case map[string]any:
		objs = []map[string]any{v}
	case []any:
		if len(v) == 0 || len(v) > MaxToolCalls {
			return nil
		}
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				return nil
			}
			objs = append(objs, m)
		}
	default:
		return nil
	}

	out := make([]ParsedToolCall, 0, len(objs))
	for _, obj := range objs {
		allowObjDirect := allowDirect && len(objs) == 1 && objectMatchesDeclaredProps(obj, policy)
		name, args, err := decodeToolCallObject(obj, policy, allowObjDirect)
		if err != nil {
			return nil
		}
		argBytes, _ := json.Marshal(args)
		out = append(out, ParsedToolCall{
			ID:   idGen(),
			Type: "function",
			Function: ParsedFunction{
				Name:      name,
				Arguments: string(argBytes),
			},
		})
	}
	return out
}

func objectMatchesDeclaredProps(obj map[string]any, policy *Policy) bool {
	target := policy.SingleTargetName()
	if target == "" {
		return false
	}
	fn, ok := policy.Registry[target]
	if !ok {
		return false
	}
	props, _ := fn.Parameters["properties"].(map[string]any)
	if len(props) == 0 {
		return len(obj) == 0
	}
	for k := range obj {
		if _, exists := props[k]; exists {
			return true
		}
	}
	return false
}
