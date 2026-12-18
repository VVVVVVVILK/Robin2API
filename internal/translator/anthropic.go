package translator

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
)

// AnthropicRequest is the parsed, Robin2API-normalized form of POST /v1/messages.
type AnthropicRequest struct {
	Model                 string
	Stream                bool
	ThinkingLevel         int
	ThinkingExplicit      bool
	ExplicitThinkingLevel *int
	ReasoningEffort       string
	Messages              []cache.ChatMessage
	Images                []*media.ImageInput
	Tools                 []toolproto.ToolDeclaration
	ToolChoice            any
	ResponseFormat        map[string]any
	SessionUser           string
}

// ParseAnthropicRequest decodes an Anthropic Messages API request body and converts
// system blocks, multimodal images, thinking config, tools, tool_use, and tool_result
// into Robin2API canonical structures.
func ParseAnthropicRequest(raw []byte, maxImages int) (*AnthropicRequest, error) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("failed to parse Anthropic request JSON: %w", err)
	}

	rawModel, _ := body["model"].(string)
	model := resolveAnthropicModel(strings.TrimSpace(rawModel))
	stream, _ := body["stream"].(bool)

	thinkLevel := 2
	thinkingExplicit := false
	var explicitThinkPtr *int
	reasoningEffort := ""
	if rawTL, ok := body["thinking_level"].(float64); ok {
		iv := int(rawTL)
		explicitThinkPtr = &iv
		thinkingExplicit = true
		thinkLevel = iv
	}
	if re, ok := body["reasoning_effort"].(string); ok && strings.TrimSpace(re) != "" {
		reasoningEffort = strings.TrimSpace(re)
	} else if rObj, ok := body["reasoning"].(map[string]any); ok {
		if re, ok := rObj["effort"].(string); ok && strings.TrimSpace(re) != "" {
			reasoningEffort = strings.TrimSpace(re)
		}
	}
	if thinkObj, ok := body["thinking"].(map[string]any); ok {
		typ, _ := thinkObj["type"].(string)
		switch strings.ToLower(strings.TrimSpace(typ)) {
		case "disabled":
			thinkLevel = 0
			thinkingExplicit = true
			if explicitThinkPtr == nil {
				v := 0
				explicitThinkPtr = &v
			}
		case "enabled", "adaptive":
			thinkLevel = 2
			if bt, ok := thinkObj["budget_tokens"].(float64); ok && bt > 0 && bt <= 2048 {
				thinkLevel = 1
			}
			thinkingExplicit = true
			if explicitThinkPtr == nil {
				v := thinkLevel
				explicitThinkPtr = &v
			}
		}
	}

	var msgs []cache.ChatMessage
	var imgs []*media.ImageInput

	if sysRaw, exists := body["system"]; exists && sysRaw != nil {
		if sysText := extractSystemText(sysRaw); sysText != "" {
			msgs = append(msgs, cache.ChatMessage{Role: "system", Content: sysText})
		}
	}

	if rawMsgs, ok := body["messages"].([]any); ok {
		for _, item := range rawMsgs {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			role = strings.ToLower(strings.TrimSpace(role))
			if role == "" {
				role = "user"
			}
			converted, msgImgs, err := convertMessage(role, m["content"], maxImages-len(imgs))
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, converted...)
			imgs = append(imgs, msgImgs...)
		}
	}

	var tools []toolproto.ToolDeclaration
	if rawTools, ok := body["tools"].([]any); ok {
		for _, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := tm["name"].(string)
			if strings.TrimSpace(name) == "" {
				continue
			}
			desc, _ := tm["description"].(string)
			params, _ := tm["input_schema"].(map[string]any)
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, toolproto.ToolDeclaration{
				Type: "function",
				Function: toolproto.FunctionSchema{
					Name:        name,
					Description: desc,
					Parameters:  params,
				},
			})
		}
	}

	var toolChoice any = "auto"
	if tc, ok := body["tool_choice"].(map[string]any); ok {
		tcType, _ := tc["type"].(string)
		switch strings.ToLower(strings.TrimSpace(tcType)) {
		case "auto":
			toolChoice = "auto"
		case "any":
			toolChoice = "required"
		case "none":
			toolChoice = "none"
		case "tool":
			if name, _ := tc["name"].(string); strings.TrimSpace(name) != "" {
				toolChoice = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			}
		}
	}

	var respFormat map[string]any
	if oc, ok := body["output_config"].(map[string]any); ok {
		if fmtMap, ok := oc["format"].(map[string]any); ok {
			respFormat = normalizeAnthropicOutputFormat(fmtMap)
		}
	}
	if respFormat == nil {
		if fmtMap, ok := body["output_format"].(map[string]any); ok {
			respFormat = normalizeAnthropicOutputFormat(fmtMap)
		}
	}

	sessionUser := ""
	if meta, ok := body["metadata"].(map[string]any); ok {
		sessionUser, _ = meta["user_id"].(string)
	}

	return &AnthropicRequest{
		Model:                 model,
		Stream:                stream,
		ThinkingLevel:         thinkLevel,
		ThinkingExplicit:      thinkingExplicit,
		ExplicitThinkingLevel: explicitThinkPtr,
		ReasoningEffort:       reasoningEffort,
		Messages:              msgs,
		Images:                imgs,
		Tools:                 tools,
		ToolChoice:            toolChoice,
		ResponseFormat:        respFormat,
		SessionUser:           strings.TrimSpace(sessionUser),
	}, nil
}

func normalizeAnthropicOutputFormat(raw map[string]any) map[string]any {
	if raw == nil {
		return nil
	}
	out := make(map[string]any, len(raw)+1)
	for k, v := range raw {
		out[k] = v
	}
	if tStr, _ := out["type"].(string); tStr == "json_schema" {
		if _, hasNested := out["json_schema"]; !hasNested {
			if name, _ := out["name"].(string); strings.TrimSpace(name) == "" {
				out["name"] = "anthropic_output"
			}
		}
	}
	return out
}

// resolveAnthropicModel 保留本网关模型名（含 @<effort> 后缀），并将 Claude 系列默认模型名映射至对应档位。
func resolveAnthropicModel(raw string) string {
	if raw == "" {
		return "gemini-neon"
	}
	base := raw
	suffix := ""
	if idx := strings.LastIndexByte(raw, '@'); idx > 0 && idx < len(raw)-1 {
		base = strings.TrimSpace(raw[:idx])
		suffix = raw[idx:]
	}
	low := strings.ToLower(base)
	if strings.HasPrefix(low, "claude-") {
		if strings.Contains(low, "haiku") {
			return "gemini-hydrogen" + suffix
		}
		if strings.Contains(low, "opus") {
			return "gemini-carbon" + suffix
		}
		return "gemini-neon" + suffix
	}
	return raw
}

func extractSystemText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && t != "" {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

func convertMessage(role string, content any, remImages int) ([]cache.ChatMessage, []*media.ImageInput, error) {
	switch c := content.(type) {
	case string:
		return []cache.ChatMessage{{Role: role, Content: c}}, nil, nil
	case []any:
		if role == "assistant" {
			return convertAssistantBlocks(c), nil, nil
		}
		return convertUserBlocks(role, c, remImages)
	default:
		return []cache.ChatMessage{{Role: role, Content: ""}}, nil, nil
	}
}

func convertAssistantBlocks(blocks []any) []cache.ChatMessage {
	var textParts []string
	var calls []toolproto.ParsedToolCall
	for _, item := range blocks {
		blk, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch blk["type"] {
		case "text":
			if t, ok := blk["text"].(string); ok && t != "" {
				textParts = append(textParts, t)
			}
		case "tool_use":
			id, _ := blk["id"].(string)
			name, _ := blk["name"].(string)
			if id == "" {
				id = "call_" + randHex(12)
			}
			argsBytes, _ := json.Marshal(blk["input"])
			if len(argsBytes) == 0 || string(argsBytes) == "null" {
				argsBytes = []byte("{}")
			}
			calls = append(calls, toolproto.ParsedToolCall{
				ID:   id,
				Type: "function",
				Function: toolproto.ParsedFunction{
					Name:      name,
					Arguments: string(argsBytes),
				},
			})
		}
	}
	return []cache.ChatMessage{{
		Role:      "assistant",
		Content:   strings.Join(textParts, ""),
		ToolCalls: calls,
	}}
}

func convertUserBlocks(role string, blocks []any, remImages int) ([]cache.ChatMessage, []*media.ImageInput, error) {
	var out []cache.ChatMessage
	var imgs []*media.ImageInput
	var textBuf []string

	flushUser := func() {
		if len(textBuf) == 0 {
			return
		}
		out = append(out, cache.ChatMessage{Role: role, Content: strings.Join(textBuf, "\n")})
		textBuf = nil
	}

	for _, item := range blocks {
		blk, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch blk["type"] {
		case "tool_result":
			flushUser()
			callID, _ := blk["tool_use_id"].(string)
			out = append(out, cache.ChatMessage{
				Role:       "tool",
				ToolCallID: callID,
				Content:    flattenToolResult(blk["content"]),
			})
		case "text":
			if t, ok := blk["text"].(string); ok {
				textBuf = append(textBuf, t)
			}
		case "image":
			if len(imgs) >= remImages {
				return nil, nil, &toolproto.ProtoError{Code: "IMAGE_COUNT_EXCEEDED", Status: 413, Message: "image count exceeds budget"}
			}
			if src, ok := blk["source"].(map[string]any); ok {
				srcType, _ := src["type"].(string)
				var rawRef string
				if srcType == "base64" {
					mt, _ := src["media_type"].(string)
					if mt == "" {
						mt = "image/png"
					}
					data, _ := src["data"].(string)
					rawRef = fmt.Sprintf("data:%s;base64,%s", mt, data)
				} else if srcType == "url" {
					rawRef, _ = src["url"].(string)
				}
				if rawRef != "" {
					parsed, err := media.ParseImageReference(rawRef)
					if err != nil {
						return nil, nil, &toolproto.ProtoError{Code: "INVALID_IMAGE_INPUT", Status: 400, Message: err.Error()}
					}
					imgs = append(imgs, parsed)
				}
			}
		}
	}
	flushUser()
	if len(out) == 0 {
		out = append(out, cache.ChatMessage{Role: role, Content: ""})
	}
	return out, imgs, nil
}

func flattenToolResult(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var parts []string
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	case nil:
		return ""
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// BuildAnthropicMessage builds a complete non-streaming Anthropic Messages JSON object.
func BuildAnthropicMessage(msgID, model, text string, toolCalls []toolproto.ParsedToolCall, inputTokens, outputTokens, cachedTokens int) map[string]any {
	if msgID == "" {
		msgID = "msg_" + randHex(12)
	}
	content := make([]map[string]any, 0, 1+len(toolCalls))
	if text != "" || len(toolCalls) == 0 {
		content = append(content, map[string]any{
			"type": "text",
			"text": text,
		})
	}
	for _, tc := range toolCalls {
		var inputObj any = map[string]any{}
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			var parsed any
			if json.Unmarshal([]byte(tc.Function.Arguments), &parsed) == nil && parsed != nil {
				inputObj = parsed
			}
		}
		content = append(content, map[string]any{
			"type":  "tool_use",
			"id":    tc.ID,
			"name":  tc.Function.Name,
			"input": inputObj,
		})
	}

	stopReason := "end_turn"
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}

	usage := map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
	}
	if cachedTokens > 0 {
		usage["cache_read_input_tokens"] = cachedTokens
	}

	return map[string]any{
		"id":            msgID,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         usage,
	}
}

// AnthropicStreamWriter emits spec-compliant Anthropic Messages SSE frames.
type AnthropicStreamWriter struct {
	msgID        string
	model        string
	started      bool
	textOpen     bool
	nextBlockIdx int
	textBlockIdx int
}

// NewAnthropicStreamWriter constructs a streaming Anthropic SSE event emitter.
func NewAnthropicStreamWriter(msgID, model string) *AnthropicStreamWriter {
	if msgID == "" {
		msgID = "msg_" + randHex(12)
	}
	return &AnthropicStreamWriter{
		msgID:        msgID,
		model:        model,
		textBlockIdx: -1,
	}
}

// EmitStart returns message_start SSE frame if not yet emitted.
func (w *AnthropicStreamWriter) EmitStart(inputTokens int) [][]byte {
	if w.started {
		return nil
	}
	w.started = true
	return [][]byte{formatAnthropicSSE("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":            w.msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         w.model,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]any{
				"input_tokens":  inputTokens,
				"output_tokens": 0,
			},
		},
	})}
}

// EmitTextDelta returns content_block_start (if needed) + text_delta SSE frames.
func (w *AnthropicStreamWriter) EmitTextDelta(delta string, inputTokens int) [][]byte {
	if delta == "" {
		return nil
	}
	var frames [][]byte
	if !w.started {
		frames = append(frames, w.EmitStart(inputTokens)...)
	}
	if !w.textOpen {
		w.textOpen = true
		w.textBlockIdx = w.nextBlockIdx
		w.nextBlockIdx++
		frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
			"type":          "content_block_start",
			"index":         w.textBlockIdx,
			"content_block": map[string]any{"type": "text", "text": ""},
		}))
	}
	frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
		"type":  "content_block_delta",
		"index": w.textBlockIdx,
		"delta": map[string]any{"type": "text_delta", "text": delta},
	}))
	return frames
}

// EmitFinish closes any open text block, emits tool_use blocks, message_delta, and message_stop.
func (w *AnthropicStreamWriter) EmitFinish(toolCalls []toolproto.ParsedToolCall, inputTokens, outputTokens, cachedTokens int) [][]byte {
	var frames [][]byte
	if !w.started {
		frames = append(frames, w.EmitStart(inputTokens)...)
	}
	if w.textOpen {
		w.textOpen = false
		frames = append(frames, formatAnthropicSSE("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": w.textBlockIdx,
		}))
	}
	for _, tc := range toolCalls {
		idx := w.nextBlockIdx
		w.nextBlockIdx++
		frames = append(frames, formatAnthropicSSE("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": idx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    tc.ID,
				"name":  tc.Function.Name,
				"input": map[string]any{},
			},
		}))
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		frames = append(frames, formatAnthropicSSE("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": idx,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": args},
		}))
		frames = append(frames, formatAnthropicSSE("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": idx,
		}))
	}

	stopReason := "end_turn"
	if len(toolCalls) > 0 {
		stopReason = "tool_use"
	}
	usage := map[string]any{
		"input_tokens":  inputTokens,
		"output_tokens": outputTokens,
	}
	if cachedTokens > 0 {
		usage["cache_read_input_tokens"] = cachedTokens
	}
	frames = append(frames, formatAnthropicSSE("message_delta", map[string]any{
		"type": "message_delta",
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": usage,
	}))
	frames = append(frames, formatAnthropicSSE("message_stop", map[string]any{"type": "message_stop"}))
	return frames
}

func formatAnthropicSSE(event string, payload any) []byte {
	b, _ := json.Marshal(payload)
	return []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, string(b)))
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
