package gateway

import (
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
)

type responsesReq struct {
	Model         string           `json:"model"`
	Instructions  string           `json:"instructions,omitempty"`
	Input         any              `json:"input"`
	Tools         []map[string]any `json:"tools,omitempty"`
	ToolChoice    any              `json:"tool_choice,omitempty"`
	Text            map[string]any   `json:"text,omitempty"`
	ReasoningEffort any              `json:"reasoning_effort,omitempty"`
	Reasoning       map[string]any   `json:"reasoning,omitempty"`
	ThinkingLevel   *int             `json:"thinking_level,omitempty"`
	Stream        bool             `json:"stream"`
	Store         *bool            `json:"store,omitempty"`
	User          string           `json:"user,omitempty"`
	NativeSearch  bool             `json:"native_search,omitempty"`
	NativeYoutube bool             `json:"native_youtube,omitempty"`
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

	// Convert Responses flat function tool specs to canonical ToolDeclarations.
	decls := make([]toolproto.ToolDeclaration, 0, len(req.Tools))
	for _, rt := range req.Tools {
		tType, _ := rt["type"].(string)
		if tType != "function" {
			continue
		}
		name, _ := rt["name"].(string)
		desc, _ := rt["description"].(string)
		params, _ := rt["parameters"].(map[string]any)
		decls = append(decls, toolproto.ToolDeclaration{
			Type: "function",
			Function: toolproto.FunctionSchema{
				Name:        name,
				Description: desc,
				Parameters:  params,
			},
		})
	}
	policy, err := toolproto.CompilePolicy(decls, normalizeResponsesToolChoice(req.ToolChoice))
	if err != nil {
		writeProtoError(w, err)
		return
	}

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

	sysPrompt, fullPrompt, err := assembleTurnPrompt(chatMsgs, policy, rf)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	s.logInfo("Responses", "POST /v1/responses model=%s stream=%v tools=%d key=%s", spec.ID, req.Stream, len(decls), keyRec.Name)
	turnReq := engine.TurnRequest{
		OwnerID:        keyRec.ID,
		Partition:      "responses",
		SessionHint:    firstSessionHint(r, req.User),
		Model:          spec.ID,
		ThinkingLevel:  thinkLvl,
		Messages:       chatMsgs,
		SystemPrompt:   sysPrompt,
		FullPrompt:     fullPrompt,
		Images:         imgs,
		Policy:         policy,
		ResponseFormat: rf,
		StoreDisabled:  req.Store != nil && !*req.Store,
		NativeSearch:   req.NativeSearch,
		NativeYoutube:  req.NativeYoutube,
		RawBodyBytes:   int64(len(rawBody)),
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
		s.logInfo("Responses", "non-stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), kw.Committed(), formatAttrLog(res.Attribution))
		writeJSON(kw, http.StatusOK, buildResponsesPayload(respID, msgID, created, res))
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
			"item": map[string]any{
				"id":        fcID,
				"type":      "function_call",
				"status":    "in_progress",
				"call_id":   tc.ID,
				"name":      tc.Function.Name,
				"arguments": "",
			},
		})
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
		_ = emitNamed("response.output_item.done", map[string]any{
			"type":         "response.output_item.done",
			"output_index": outIdx,
			"item": map[string]any{
				"id":        fcID,
				"type":      "function_call",
				"status":    "completed",
			"call_id":   tc.ID,
			"name":      tc.Function.Name,
			"arguments": tc.Function.Arguments,
			},
		})
	}
	_ = emitNamed("response.completed", map[string]any{
		"type":     "response.completed",
		"response": buildResponsesPayloadWithIDs(respID, msgID, fcIDs, includeMsg, created, res),
	})
	s.logInfo("Responses", "stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), sk.KeepaliveFlushed(), formatAttrLog(res.Attribution))
	s.recordTurnUsage("responses", res)
}

func buildResponsesPayload(respID, msgID string, created int64, res *engine.TurnResult) map[string]any {
	includeMsg := res.Text != "" || len(res.ToolCalls) == 0
	return buildResponsesPayloadWithIDs(respID, msgID, nil, includeMsg, created, res)
}

func buildResponsesPayloadWithIDs(respID, msgID string, fcIDs []string, includeMsg bool, created int64, res *engine.TurnResult) map[string]any {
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
		output = append(output, map[string]any{
			"id":        fcID,
			"type":      "function_call",
			"status":    "completed",
			"call_id":   tc.ID,
			"name":      tc.Function.Name,
			"arguments": tc.Function.Arguments,
		})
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
		if t, _ := m["type"].(string); t == "function" {
			if name, _ := m["name"].(string); name != "" {
				return map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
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
			case "function_call":
				callID, _ := obj["call_id"].(string)
				name, _ := obj["name"].(string)
				args, _ := obj["arguments"].(string)
				msgs = append(msgs, cache.ChatMessage{
					Role: "assistant",
					ToolCalls: []toolproto.ParsedToolCall{
						{ID: callID, Type: "function", Function: toolproto.ParsedFunction{Name: name, Arguments: args}},
					},
				})
			case "function_call_output", "custom_tool_call_output":
				callID, _ := obj["call_id"].(string)
				txt, outImgs, err := extractContentParts(obj["output"], true, maxImages-len(imgs))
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
