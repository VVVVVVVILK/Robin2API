package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/usage"
)

type responsesReq struct {
	ParallelToolCalls  *bool            `json:"parallel_tool_calls,omitempty"`
	PromptCacheKey     string           `json:"prompt_cache_key,omitempty"`
	PreviousResponseID string           `json:"previous_response_id,omitempty"`
	Model              string           `json:"model"`
	Instructions       string           `json:"instructions,omitempty"`
	Input              any              `json:"input"`
	Tools              []map[string]any `json:"tools,omitempty"`
	ToolChoice         any              `json:"tool_choice,omitempty"`
	Text               map[string]any   `json:"text,omitempty"`
	ReasoningEffort    any              `json:"reasoning_effort,omitempty"`
	Reasoning          map[string]any   `json:"reasoning,omitempty"`
	ThinkingLevel      *int             `json:"thinking_level,omitempty"`
	Stream             bool             `json:"stream"`
	Store              *bool            `json:"store,omitempty"`
	User               string           `json:"user,omitempty"`
	NativeSearch       bool             `json:"native_search,omitempty"`
	NativeYoutube      bool             `json:"native_youtube,omitempty"`
}

// Explicit opt-in to retaining an opaque upstream cursor, never a response
// snapshot. A missing or changing scope must not reuse another session.
func responsePrefixScope(req responsesReq, headers http.Header) (partition string, disabled bool) {
	if req.Store == nil || *req.Store {
		return "responses", false
	}
	if headers.Get("X-Robin-Prefix-Reuse") != "session" {
		return "responses", true
	}
	scope := strings.TrimSpace(req.PromptCacheKey)
	if scope == "" {
		scope = strings.TrimSpace(headers.Get("X-Session-Id"))
	}
	if scope == "" || len(scope) > 256 {
		return "responses", true
	}
	return fmt.Sprintf("responses-cursor-%x", sha256.Sum256([]byte(scope))), false
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "ROBIN_METHOD_FORBIDDEN", "POST required")
		return
	}
	keyRec, ok := s.authenticateBearer(r)
	if !ok {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "ROBIN_APIKEY_INVALID", "missing or invalid API key")
		return
	}
	if keyRec.IsReadOnly() {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "ROBIN_APIKEY_INVALID", "missing or invalid API key")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxRawRequestBody+1))
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "ROBIN_BODY_INVALID", "failed to read request body")
		return
	}
	if len(rawBody) > maxRawRequestBody {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "ROBIN_PAYLOAD_OVERFLOW", "request exceeds the context window limit")
		return
	}

	var req responsesReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "ROBIN_PAYLOAD_NOT_JSON", "malformed JSON request")
		return
	}
	spec, suffixEffort, validModel, disabledModel := s.resolveRequestedModel(req.Model)
	if disabledModel {
		writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "ROBIN_MODEL_BLOCKED", "model is disabled in gateway rules: "+req.Model)
		return
	}
	if !validModel {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "ROBIN_MODEL_UNSUPPORTED", "unsupported model: "+req.Model)
		return
	}
	if eligErr := s.Engine.CheckModelEligibility(spec.ID); eligErr != nil {
		writeTurnError(w, eligErr)
		return
	}
	if req.NativeYoutube && !s.Engine.Store.Settings().NativeYoutubeEnabled {
		writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "ROBIN_YOUTUBE_DISABLED", "native_youtube is disabled in gateway settings")
		return
	}

	effort := extractReasoningEffort(req.ReasoningEffort, req.Reasoning)
	thinkLvl, err := s.resolveEffectiveThinking(spec, suffixEffort, req.ThinkingLevel, effort)
	if err != nil {
		writeTurnError(w, err)
		return
	}

	decls, names, err := responseDeclarations(req.Tools)
	if err != nil {
		writeProtoError(w, err)
		return
	}
	policy, err := toolproto.CompilePolicy(decls, normalizeResponsesToolChoice(req.ToolChoice))
	if err != nil {
		writeProtoError(w, err)
		return
	}
	policy.SingleCall = req.ParallelToolCalls != nil && !*req.ParallelToolCalls

	var rf *toolproto.ResponseFormat
	if req.Text != nil {
		if fmtMap, ok := req.Text["format"].(map[string]any); ok {
			rf, err = toolproto.NormalizeResponseFormat(fmtMap)
			if err != nil {
				writeProtoError(w, err)
				return
			}
		}
	}

	maxImages := s.Engine.Store.Settings().MaxRequestImages
	if maxImages == 0 {
		maxImages = media.MaxImagesHardLimit
	}
	chatMsgs, imgs, err := normalizeResponsesInput(req.Instructions, req.Input, maxImages)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	chatMsgs, err = s.responseMessages(keyRec.ID, req, chatMsgs)
	if err != nil {
		writeProtoError(w, err)
		return
	}
	sysPrompt, fullPrompt, err := assembleScopedPrompt(chatMsgs, policy, rf, len(imgs) == 0 && rf == nil && !req.NativeSearch && !req.NativeYoutube && s.Engine.Store.Settings().PrefixCacheEnabled)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	warnLongHistory(w, fullPrompt)
	s.logInfo("Responses", "POST /v1/responses model=%s stream=%v tools=%d key=%s", spec.ID, req.Stream, len(decls), keyRec.Name)
	usageStarted := s.nowFunc()
	usageLogicalID := newLogicalRequestID()
	partition, disablePrefix := responsePrefixScope(req, r.Header)
	turnReq := engine.TurnRequest{
		OwnerID:                keyRec.ID,
		Partition:              partition,
		SessionHint:            firstSessionHint(r, req.User),
		MarkGenerating:         s.markGenerating,
		OnConversationObserved: s.conversationObserver(),
		Model:                  spec.ID,
		ThinkingLevel:          thinkLvl,
		Messages:               chatMsgs,
		SystemPrompt:           sysPrompt,
		FullPrompt:             fullPrompt,
		Images:                 imgs,
		Policy:                 policy,
		ResponseFormat:         rf,
		StoreDisabled:          disablePrefix,
		NativeSearch:           req.NativeSearch,
		NativeYoutube:          req.NativeYoutube,
		RawBodyBytes:           int64(len(rawBody)),
		StreamSingleCallProse:  allowOptimisticSingleCallStream(r.Header),
	}

	respID := "resp_" + randHex(12)
	msgID := "msg_" + randHex(10)
	created := time.Now().Unix()
	reqStart := time.Now()

	if !req.Stream {
		kw, stopKA := newNonstreamKeepalive(w)
		defer stopKA()

		res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
		if err != nil {
			stopKA()
			s.logWarn("Responses", "non-stream failed model=%s dur=%dms keepalive=%v err=%v", spec.ID, time.Since(reqStart).Milliseconds(), kw.Committed(), err)
			writeTurnError(kw, err)
			return
		}
		stopKA()
		if !kw.Committed() {
			kw.Header().Set("X-Robin-Prefix-Cache", res.PrefixCacheState)
			kw.Header().Set("X-Robin-Queue-Wait-Ms", strconv.FormatInt(res.QueueWaitMs, 10))
		}
		s.recordTurnUsage("responses", res)
		s.recordTurnUsageV2(usage.OperationResponsesCreate, turnReq, res, usageStarted, usageLogicalID)
		s.logInfo("Responses", "non-stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), kw.Committed(), formatAttrLog(res.Attribution))
		payload := buildResponsesPayloadWithIDs(respID, msgID, nil, res.Text != "" || len(res.ToolCalls) == 0, created, res, names)
		payload["store"] = s.saveResponse(responseKey{keyRec.ID, respID}, req, turnReq, res)
		writeJSON(kw, http.StatusOK, payload)
		return
	}

	// Responses API SSE streaming with heartbeat keepalive
	sk := newStreamKeepalive(w, ": keepalive\n\n")
	defer sk.Stop()
	seq := 0
	createdEmitted := false
	msgItemAdded := false
	textDeltaEmitted := false
	emitNamed := func(event string, v any) error {
		if m, ok := v.(map[string]any); ok {
			m["sequence_number"] = seq
			seq++
		}
		b, _ := json.Marshal(v)
		return sk.WriteChunk([]byte(fmt.Sprintf("event: %s\ndata: %s\n\n", event, b)))
	}
	ensureCreated := func() error {
		if createdEmitted {
			return nil
		}
		createdEmitted = true
		return emitNamed("response.created", map[string]any{
			"type": "response.created",
			"response": map[string]any{
				"id":         respID,
				"object":     "response",
				"created_at": created,
				"status":     "in_progress",
				"model":      spec.ID,
				"output":     []any{},
			},
		})
	}
	ensureMessageItem := func() error {
		if err := ensureCreated(); err != nil {
			return err
		}
		if msgItemAdded {
			return nil
		}
		msgItemAdded = true
		if err := emitNamed("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": 0,
			"item": map[string]any{
				"id":      msgID,
				"type":    "message",
				"status":  "in_progress",
				"role":    "assistant",
				"content": []any{},
			},
		}); err != nil {
			return err
		}
		return emitNamed("response.content_part.added", map[string]any{
			"type":          "response.content_part.added",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        "",
				"annotations": []any{},
			},
		})
	}

	turnReq.OnTextDelta = func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureMessageItem(); err != nil {
			return err
		}
		textDeltaEmitted = true
		return emitNamed("response.output_text.delta", map[string]any{
			"type":          "response.output_text.delta",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"delta":         delta,
		})
	}

	res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
	if err != nil {
		sk.Stop()
		if !sk.HeadersSent() {
			writeTurnError(w, err)
			return
		}
		_ = emitNamed("response.failed", map[string]any{
			"type": "response.failed",
			"error": map[string]any{
				"code":    turnErrorCode(err),
				"type":    openAIErrorType(err),
				"message": err.Error(),
			},
		})
		return
	}

	sk.Stop()
	_ = ensureCreated()
	fcIDs := make([]string, len(res.ToolCalls))
	for i := range res.ToolCalls {
		fcIDs[i] = "fc_" + randHex(8)
	}
	includeMsg := msgItemAdded || res.Text != "" || len(res.ToolCalls) == 0
	nextOutputIdx := 0
	if includeMsg {
		_ = ensureMessageItem()
		if !textDeltaEmitted && res.Text != "" {
			_ = emitNamed("response.output_text.delta", map[string]any{
				"type":          "response.output_text.delta",
				"item_id":       msgID,
				"output_index":  0,
				"content_index": 0,
				"delta":         res.Text,
			})
		}
		_ = emitNamed("response.output_text.done", map[string]any{
			"type":          "response.output_text.done",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"text":          res.Text,
		})
		_ = emitNamed("response.content_part.done", map[string]any{
			"type":          "response.content_part.done",
			"item_id":       msgID,
			"output_index":  0,
			"content_index": 0,
			"part": map[string]any{
				"type":        "output_text",
				"text":        res.Text,
				"annotations": []any{},
			},
		})
		_ = emitNamed("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": 0,
			"item": map[string]any{
				"id":     msgID,
				"type":   "message",
				"status": "completed",
				"role":   "assistant",
				"content": []map[string]any{
					{
						"type":        "output_text",
						"text":        res.Text,
						"annotations": []any{},
					},
				},
			},
		})
		nextOutputIdx = 1
	}
	for i, tc := range res.ToolCalls {
		outIdx := nextOutputIdx + i
		fcID := fcIDs[i]
		_ = emitNamed("response.output_item.added", map[string]any{
			"type":         "response.output_item.added",
			"output_index": outIdx,
			"item":         names.item(fcID, tc, "in_progress"),
		})
		item := names.item(fcID, tc, "completed")
		if names[tc.Function.Name].custom {
			_ = emitNamed("response.custom_tool_call_input.delta", map[string]any{"type": "response.custom_tool_call_input.delta", "item_id": fcID, "output_index": outIdx, "delta": item["input"]})
			_ = emitNamed("response.custom_tool_call_input.done", map[string]any{"type": "response.custom_tool_call_input.done", "item_id": fcID, "output_index": outIdx, "input": item["input"]})
		} else {
			if tc.Function.Arguments != "" {
				_ = emitNamed("response.function_call_arguments.delta", map[string]any{
					"type":         "response.function_call_arguments.delta",
					"item_id":      fcID,
					"output_index": outIdx,
					"delta":        tc.Function.Arguments,
				})
			}
			_ = emitNamed("response.function_call_arguments.done", map[string]any{
				"type":         "response.function_call_arguments.done",
				"item_id":      fcID,
				"output_index": outIdx,
				"name":         tc.Function.Name,
				"arguments":    tc.Function.Arguments,
			})
		}
		_ = emitNamed("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item":         item,
		})
	}
	completed := buildResponsesPayloadWithIDs(respID, msgID, fcIDs, includeMsg, created, res, names)
	completed["store"] = s.saveResponse(responseKey{keyRec.ID, respID}, req, turnReq, res)
	_ = emitNamed("response.completed", map[string]any{
		"type":     "response.completed",
		"response": completed,
	})
	s.logInfo("Responses", "stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), sk.KeepaliveFlushed(), formatAttrLog(res.Attribution))
	s.recordTurnUsage("responses", res)
	s.recordTurnUsageV2(usage.OperationResponsesCreate, turnReq, res, usageStarted, usageLogicalID)
}

func buildResponsesPayload(respID, msgID string, created int64, res *engine.TurnResult) map[string]any {
	includeMsg := res.Text != "" || len(res.ToolCalls) == 0
	return buildResponsesPayloadWithIDs(respID, msgID, nil, includeMsg, created, res)
}

func buildResponsesPayloadWithIDs(respID, msgID string, fcIDs []string, includeMsg bool, created int64, res *engine.TurnResult, mappings ...responseNames) map[string]any {
	output := []map[string]any{}
	if includeMsg {
		output = append(output, map[string]any{
			"id":     msgID,
			"type":   "message",
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{
					"type":        "output_text",
					"text":        res.Text,
					"annotations": []any{},
				},
			},
		})
	}
	for i, tc := range res.ToolCalls {
		fcID := ""
		if i < len(fcIDs) && fcIDs[i] != "" {
			fcID = fcIDs[i]
		} else {
			fcID = "fc_" + randHex(8)
		}
		var names responseNames
		if len(mappings) > 0 {
			names = mappings[0]
		}
		output = append(output, names.item(fcID, tc, "completed"))
	}
	return map[string]any{
		"id":          respID,
		"object":      "response",
		"created_at":  created,
		"status":      "completed",
		"model":       res.Model,
		"output":      output,
		"output_text": res.Text,
		"usage": map[string]any{
			"input_tokens":  res.PromptTokens,
			"output_tokens": res.CompletionTokens,
			"total_tokens":  res.PromptTokens + res.CompletionTokens,
			"input_tokens_details": map[string]any{
				"cached_tokens": res.CachedTokens,
			},
		},
	}
}

func normalizeResponsesToolChoice(raw any) any {
	if m, ok := raw.(map[string]any); ok {
		if t, _ := m["type"].(string); t == "function" || t == "custom" {
			if name, _ := m["name"].(string); name != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": responseToolName(m)},
				}
			}
		}
	}
	return raw
}

func normalizeResponsesInput(instructions string, rawInput any, maxImages int) ([]cache.ChatMessage, []*media.ImageInput, error) {
	var msgs []cache.ChatMessage
	var imgs []*media.ImageInput
	if strings.TrimSpace(instructions) != "" {
		msgs = append(msgs, cache.ChatMessage{Role: "system", Content: instructions})
	}
	switch v := rawInput.(type) {
	case string:
		msgs = append(msgs, cache.ChatMessage{Role: "user", Content: v})
		return msgs, nil, nil
	case []any:
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := obj["type"].(string)
			switch itemType {
			case "function_call", "custom_tool_call":
				callID, _ := obj["call_id"].(string)
				name := responseToolName(obj)
				args, _ := obj["arguments"].(string)
				if itemType == "custom_tool_call" {
					text, ok := obj["input"].(string)
					if !ok {
						return nil, nil, &toolproto.ProtoError{Code: "ROBIN_TOOL_HISTORY_INVALID", Status: 400, Message: "Expected text input for custom_tool_call"}
					}
					raw, _ := json.Marshal(map[string]string{"input": text})
					args = string(raw)
				}
				// Responses serializes one assistant turn as a message followed by
				// zero or more function_call items. Rebuild the engine's original shape.
				if len(msgs) == 0 || msgs[len(msgs)-1].Role != "assistant" {
					msgs = append(msgs, cache.ChatMessage{Role: "assistant"})
				}
				last := &msgs[len(msgs)-1]
				last.ToolCalls = append(last.ToolCalls, toolproto.ParsedToolCall{ID: callID, Type: "function", Function: toolproto.ParsedFunction{Name: name, Arguments: args}})
			case "function_call_output", "custom_tool_call_output":
				callID, _ := obj["call_id"].(string)
				txt, outImgs, err := extractToolOutput(obj["output"], maxImages-len(imgs))
				if err != nil {
					return nil, nil, err
				}
				imgs = append(imgs, outImgs...)
				msgs = append(msgs, cache.ChatMessage{Role: "tool", ToolCallID: callID, Content: txt})
			case "reasoning":
				// Safely strip encrypted reasoning items from canonical prompt
				continue
			default:
				role, _ := obj["role"].(string)
				if role == "" {
					role = "user"
				}
				txt, partImgs, err := extractContentParts(obj["content"], role == "user", maxImages-len(imgs))
				if err != nil {
					return nil, nil, err
				}
				imgs = append(imgs, partImgs...)
				msgs = append(msgs, cache.ChatMessage{Role: role, Content: txt})
			}
		}
		if len(msgs) == 0 {
			return nil, nil, &toolproto.ProtoError{Code: "ROBIN_INPUT_EMPTY", Status: 400, Message: "input items required"}
		}
		return msgs, imgs, nil
	default:
		return nil, nil, &toolproto.ProtoError{Code: "ROBIN_PARAM_INVALID", Status: 400, Message: "input must be a string or array"}
	}
}

func writeNamedSSE(w http.ResponseWriter, event string, data any) {
	b, _ := json.Marshal(data)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
}
