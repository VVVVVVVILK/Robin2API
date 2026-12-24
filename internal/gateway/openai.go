package gateway

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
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

const maxRawRequestBody = 32 * 1024 * 1024

// ActiveModelDetail describes a model currently available given enabled accounts and rules.
type ActiveModelDetail struct {
	ID                             string   `json:"id"`
	Name                           string   `json:"name"`
	ModeCategory                   int      `json:"mode_category"`
	MinTier                        string   `json:"min_tier,omitempty"`
	ContextWindow                  int      `json:"context_window"`
	MaxTokens                      int      `json:"max_tokens"`
	Reasoning                      bool     `json:"reasoning"`
	TierRequirement                string   `json:"tier_requirement"`
	EligibleAccounts               int      `json:"eligible_accounts"`
	Disabled                       bool     `json:"disabled"`
	AliasOf                        string   `json:"alias_of,omitempty"`
	Aliases                        []string `json:"aliases,omitempty"`
	DefaultReasoningEffort         string   `json:"default_reasoning_effort,omitempty"`
	UpstreamDefaultReasoningEffort string   `json:"upstream_default_reasoning_effort,omitempty"`
	ConfiguredReasoningEffort      string   `json:"configured_reasoning_effort,omitempty"`
}

func tierRequirementLabel(minTier string) string {
	switch strings.ToLower(strings.TrimSpace(minTier)) {
	case "ultra":
		return "仅 Ultra"
	case "pro":
		return "Pro / Ultra"
	case "plus":
		return "Plus / Pro / Ultra"
	default:
		return "全部订阅 (Free / Plus / Pro / Ultra)"
	}
}

func formatAttrLog(attr string) string {
	if s := strings.TrimSpace(attr); s != "" {
		return fmt.Sprintf(" attr=%q", s)
	}
	return ""
}

func (s *Server) computeActiveModels(includeDisabled bool) []ActiveModelDetail {
	allAccs := s.Engine.Store.ListAccounts()
	cfg := s.Engine.Store.Settings()
	catalog := s.Engine.ActiveCatalog()
	disabledSet := make(map[string]bool, len(cfg.DisabledModels))
	for _, dm := range cfg.DisabledModels {
		disabledSet[strings.TrimSpace(dm)] = true
	}

	out := make([]ActiveModelDetail, 0, len(catalog)+len(cfg.ModelAliases))
	activeByID := make(map[string]ActiveModelDetail, len(catalog))
	for _, m := range catalog {
		elig := 0
		for _, a := range allAccs {
			if s.Engine.Pool.ModelRoutingAllowed(a, m.ID) {
				elig++
			}
		}
		if elig == 0 {
			continue
		}
		isDisabled := disabledSet[m.ID]
		reqTier := tierRequirementLabel(m.MinTier)
		var defEffort, upEffort, cfgEffort string
		if m.Reasoning {
			upEffort = engine.DefaultUpstreamEffort
			cfgEffort = engine.ConfiguredEffortForModel(m, cfg.ModelEfforts)
			defEffort = cfgEffort
			if defEffort == "" {
				defEffort = upEffort
			}
		}
		d := ActiveModelDetail{
			ID:                             m.ID,
			Name:                           m.Name,
			ModeCategory:                   m.ModeCategory,
			MinTier:                        m.MinTier,
			ContextWindow:                  m.ContextWindow,
			MaxTokens:                      m.MaxTokens,
			Reasoning:                      m.Reasoning,
			TierRequirement:                reqTier,
			EligibleAccounts:               elig,
			Disabled:                       isDisabled,
			Aliases:                        m.Aliases,
			DefaultReasoningEffort:         defEffort,
			UpstreamDefaultReasoningEffort: upEffort,
			ConfiguredReasoningEffort:      cfgEffort,
		}
		if !isDisabled {
			activeByID[m.ID] = d
		}
		if includeDisabled || !isDisabled {
			out = append(out, d)
		}
	}

	// Include user-defined aliases pointing to active non-disabled models (supports target@effort)
	for alias, target := range cfg.ModelAliases {
		alias = strings.TrimSpace(alias)
		target = strings.TrimSpace(target)
		if alias == "" || target == "" || disabledSet[alias] {
			continue
		}
		targetBase, targetEffort := engine.SplitModelEffortSuffix(target)
		if spec, ok := s.Engine.CanonicalModel(targetBase); ok {
			targetBase = spec.ID
		}
		base, ok := activeByID[targetBase]
		if !ok {
			continue
		}
		if !base.Reasoning && targetEffort != "" {
			continue
		}
		defEffort := base.DefaultReasoningEffort
		if targetEffort != "" {
			defEffort = targetEffort
		}
		out = append(out, ActiveModelDetail{
			ID:                             alias,
			Name:                           alias + " → " + base.Name,
			ModeCategory:                   base.ModeCategory,
			MinTier:                        base.MinTier,
			ContextWindow:                  base.ContextWindow,
			MaxTokens:                      base.MaxTokens,
			Reasoning:                      base.Reasoning,
			TierRequirement:                base.TierRequirement,
			EligibleAccounts:               base.EligibleAccounts,
			AliasOf:                        target,
			DefaultReasoningEffort:         defEffort,
			UpstreamDefaultReasoningEffort: base.UpstreamDefaultReasoningEffort,
		})
	}
	return out
}

func isModelDisabled(disabled []string, name string) bool {
	if name == "" {
		return false
	}
	for _, dm := range disabled {
		if strings.EqualFold(strings.TrimSpace(dm), name) {
			return true
		}
	}
	return false
}

// resolveRequestedModel applies custom user aliases, @<effort> / -<effort> suffix parsing,
// gemini-auto suffix rejection, and disabled-model checks before canonical lookup.
func (s *Server) resolveRequestedModel(raw string) (engine.ModelSpec, string, bool, bool) {
	cfg := s.Engine.Store.Settings()
	name := strings.TrimSpace(raw)
	if name == "" {
		name = "gemini-neon"
	}
	if isModelDisabled(cfg.DisabledModels, name) {
		return engine.ModelSpec{}, "", false, true
	}

	var clientEffort string
	// 先尝试完整名命中别名（支持客户端自定义别名直配 target@effort）
	if mapped, ok := cfg.ModelAliases[name]; ok && strings.TrimSpace(mapped) != "" {
		name = strings.TrimSpace(mapped)
		if isModelDisabled(cfg.DisabledModels, name) {
			return engine.ModelSpec{}, "", false, true
		}
	} else {
		base, eff := engine.SplitModelEffortSuffix(name)
		if eff != "" {
			clientEffort = eff
			name = base
			if isModelDisabled(cfg.DisabledModels, name) {
				return engine.ModelSpec{}, "", false, true
			}
			if mapped, ok := cfg.ModelAliases[name]; ok && strings.TrimSpace(mapped) != "" {
				name = strings.TrimSpace(mapped)
				if isModelDisabled(cfg.DisabledModels, name) {
					return engine.ModelSpec{}, "", false, true
				}
			}
		}
	}

	targetBase, aliasEffort := engine.SplitModelEffortSuffix(name)
	eff := clientEffort
	if eff == "" {
		eff = aliasEffort
	}

	spec, valid := s.Engine.CanonicalModel(targetBase)
	if !valid {
		return engine.ModelSpec{}, "", false, false
	}
	// gemini-auto（Reasoning=false）不接受任何思考后缀
	if !spec.Reasoning && eff != "" {
		return engine.ModelSpec{}, "", false, false
	}
	if isModelDisabled(cfg.DisabledModels, spec.ID) {
		return engine.ModelSpec{}, "", false, true
	}
	return spec, eff, true, false
}

func (s *Server) resolveEffectiveThinking(spec engine.ModelSpec, suffixEffort string, explicit *int, reqEffort string) (int, error) {
	configured := engine.ConfiguredEffortForModel(spec, s.Engine.Store.Settings().ModelEfforts)
	return engine.ResolveEffectiveThinkingLevel(spec, suffixEffort, explicit, reqEffort, configured)
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "ROBIN_METHOD_FORBIDDEN", "GET required")
		return
	}
	if keyRec, ok := s.authenticateBearer(r); !ok || keyRec.IsReadOnly() {
		writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "ROBIN_APIKEY_INVALID", "missing or invalid API key")
		return
	}

	now := time.Now().Unix()
	active := s.computeActiveModels(false)
	type modelObj struct {
		ID                             string `json:"id"`
		Object                         string `json:"object"`
		Created                        int64  `json:"created"`
		OwnedBy                        string `json:"owned_by"`
		Name                           string `json:"name"`
		ContextWindow                  int    `json:"context_window"`
		MaxTokens                      int    `json:"max_tokens"`
		Reasoning                      bool   `json:"reasoning"`
		AliasOf                        string `json:"alias_of,omitempty"`
		DefaultReasoningEffort         string `json:"default_reasoning_effort,omitempty"`
		UpstreamDefaultReasoningEffort string `json:"upstream_default_reasoning_effort,omitempty"`
	}
	data := make([]modelObj, 0, len(active))
	for _, m := range active {
		data = append(data, modelObj{
			ID:                             m.ID,
			Object:                         "model",
			Created:                        now,
			OwnedBy:                        "robin2api",
			Name:                           m.Name,
			ContextWindow:                  m.ContextWindow,
			MaxTokens:                      m.MaxTokens,
			Reasoning:                      m.Reasoning,
			AliasOf:                        m.AliasOf,
			DefaultReasoningEffort:         m.DefaultReasoningEffort,
			UpstreamDefaultReasoningEffort: m.UpstreamDefaultReasoningEffort,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

type chatCompletionReq struct {
	ParallelToolCalls *bool                       `json:"parallel_tool_calls,omitempty"`
	Model             string                      `json:"model"`
	Messages          []rawChatMessage            `json:"messages"`
	Stream            bool                        `json:"stream"`
	StreamOptions     *streamOptions              `json:"stream_options,omitempty"`
	Tools             []toolproto.ToolDeclaration `json:"tools,omitempty"`
	ToolChoice        any                         `json:"tool_choice,omitempty"`
	ToolConfig        map[string]any              `json:"toolConfig,omitempty"`
	ResponseFormat    map[string]any              `json:"response_format,omitempty"`
	ReasoningEffort   any                         `json:"reasoning_effort,omitempty"`
	Reasoning         map[string]any              `json:"reasoning,omitempty"`
	ThinkingLevel     *int                        `json:"thinking_level,omitempty"`
	Store             *bool                       `json:"store,omitempty"`
	User              string                      `json:"user,omitempty"`
	NativeSearch      bool                        `json:"native_search,omitempty"`
	NativeYoutube     bool                        `json:"native_youtube,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type rawChatMessage struct {
	Role       string        `json:"role"`
	Name       string        `json:"name,omitempty"`
	Content    any           `json:"content"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	ToolCalls  []rawToolCall `json:"tool_calls,omitempty"`
}

type rawToolCall struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Function rawToolFunction `json:"function"`
}

type rawToolFunction struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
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
		// 专用只读查询凭据不得执行推理。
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

	var req chatCompletionReq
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

	effortStr := extractReasoningEffort(req.ReasoningEffort, req.Reasoning)
	thinkLvl, err := s.resolveEffectiveThinking(spec, suffixEffort, req.ThinkingLevel, effortStr)
	if err != nil {
		writeTurnError(w, err)
		return
	}
	effectiveChoice := applyToolConfigChoice(req.Tools, req.ToolChoice, req.ToolConfig)
	policy, err := toolproto.CompilePolicy(req.Tools, effectiveChoice)
	if err != nil {
		writeProtoError(w, err)
		return
	}
	policy.SingleCall = req.ParallelToolCalls != nil && !*req.ParallelToolCalls

	rf, err := toolproto.NormalizeResponseFormat(req.ResponseFormat)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	maxImages := s.Engine.Store.Settings().MaxRequestImages
	if maxImages == 0 {
		maxImages = media.MaxImagesHardLimit
	}
	chatMsgs, imgs, err := normalizeChatMessages(req.Messages, maxImages)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	if err := validateToolHistory(chatMsgs); err != nil {
		writeProtoError(w, err)
		return
	}
	sysPrompt, fullPrompt, err := assembleScopedPrompt(chatMsgs, policy, rf, len(imgs) == 0 && rf == nil && !req.NativeSearch && !req.NativeYoutube && s.Engine.Store.Settings().PrefixCacheEnabled)
	if err != nil {
		writeProtoError(w, err)
		return
	}

	warnLongHistory(w, fullPrompt)
	storeDisabled := req.Store != nil && !*req.Store
	s.logInfo("OpenAI", "POST /v1/chat/completions model=%s stream=%v tools=%d key=%s", spec.ID, req.Stream, len(req.Tools), keyRec.Name)
	usageStarted := s.nowFunc()
	usageLogicalID := newLogicalRequestID()
	turnReq := engine.TurnRequest{
		OwnerID:                keyRec.ID,
		Partition:              "chat",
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
		StoreDisabled:          storeDisabled,
		NativeSearch:           req.NativeSearch,
		NativeYoutube:          req.NativeYoutube,
		RawBodyBytes:           int64(len(rawBody)),
		StreamSingleCallProse:  allowOptimisticSingleCallStream(r.Header),
	}

	chatID := "chatcmpl-" + randHex(12)
	created := time.Now().Unix()
	reqStart := time.Now()

	if !req.Stream {
		kw, stopKA := newNonstreamKeepalive(w)
		defer stopKA()

		res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
		if err != nil {
			stopKA()
			s.logWarn("OpenAI", "chat non-stream failed model=%s dur=%dms keepalive=%v err=%v", spec.ID, time.Since(reqStart).Milliseconds(), kw.Committed(), err)
			writeTurnError(kw, err)
			return
		}
		stopKA()
		if !kw.Committed() {
			kw.Header().Set("X-Robin-Prefix-Cache", res.PrefixCacheState)
			kw.Header().Set("X-Robin-Queue-Wait-Ms", strconv.FormatInt(res.QueueWaitMs, 10))
		}
		msg := map[string]any{
			"role":    "assistant",
			"content": nullableString(res.Text, len(res.ToolCalls) > 0),
		}
		if len(res.ToolCalls) > 0 {
			msg["tool_calls"] = res.ToolCalls
		}
		s.recordTurnUsage("openai", res)
		s.recordTurnUsageV2(usage.OperationChatCompletions, turnReq, res, usageStarted, usageLogicalID)
		s.logInfo("OpenAI", "chat non-stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), kw.Committed(), formatAttrLog(res.Attribution))
		writeJSON(kw, http.StatusOK, map[string]any{
			"id":      chatID,
			"object":  "chat.completion",
			"created": created,
			"model":   res.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       msg,
					"finish_reason": res.FinishReason,
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     res.PromptTokens,
				"completion_tokens": res.CompletionTokens,
				"total_tokens":      res.PromptTokens + res.CompletionTokens,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": res.CachedTokens,
				},
			},
		})
		return
	}

	// SSE Streaming path with heartbeat keepalive (protects long thinking / tool_call buffering against CF 524).
	sk := newStreamKeepalive(w, ": keepalive\n\n")
	defer sk.Stop()
	roleEmitted := false
	emitSSE := func(v any) error {
		b, _ := json.Marshal(v)
		return sk.WriteChunk([]byte("data: " + string(b) + "\n\n"))
	}
	ensureRoleChunk := func() error {
		if roleEmitted {
			return nil
		}
		roleEmitted = true
		return emitSSE(map[string]any{
			"id":      chatID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   spec.ID,
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{"role": "assistant"},
				},
			},
		})
	}

	turnReq.OnTextDelta = func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureRoleChunk(); err != nil {
			return err
		}
		return emitSSE(map[string]any{
			"id":      chatID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   spec.ID,
			"choices": []map[string]any{
				{
					"index": 0,
					"delta": map[string]any{"content": delta},
				},
			},
		})
	}

	res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
	if err != nil {
		sk.Stop()
		s.logWarn("OpenAI", "chat stream failed model=%s dur=%dms keepalive=%v err=%v", spec.ID, time.Since(reqStart).Milliseconds(), sk.KeepaliveFlushed(), err)
		if !sk.HeadersSent() {
			writeTurnError(w, err)
			return
		}
		_ = emitSSE(map[string]any{
			"error": map[string]any{
				"message": err.Error(),
				"type":    openAIErrorType(err),
				"code":    turnErrorCode(err),
			},
		})
		_ = sk.WriteChunk([]byte("data: [DONE]\n\n"))
		return
	}

	sk.Stop()
	_ = ensureRoleChunk()
	if len(res.ToolCalls) > 0 {
		for idx, tc := range res.ToolCalls {
			_ = emitSSE(map[string]any{
				"id":      chatID,
				"object":  "chat.completion.chunk",
				"created": created,
				"model":   res.Model,
				"choices": []map[string]any{
					{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []map[string]any{
								{
									"index": idx,
									"id":    tc.ID,
									"type":  "function",
									"function": map[string]any{
										"name":      tc.Function.Name,
										"arguments": tc.Function.Arguments,
									},
								},
							},
						},
					},
				},
			})
		}
	}
	_ = emitSSE(map[string]any{
		"id":      chatID,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   res.Model,
		"choices": []map[string]any{
			{
				"index":         0,
				"delta":         map[string]any{},
				"finish_reason": res.FinishReason,
			},
		},
	})
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		_ = emitSSE(map[string]any{
			"id":      chatID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   res.Model,
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     res.PromptTokens,
				"completion_tokens": res.CompletionTokens,
				"total_tokens":      res.PromptTokens + res.CompletionTokens,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": res.CachedTokens,
				},
			},
		})
	}
	_ = sk.WriteChunk([]byte("data: [DONE]\n\n"))
	s.recordTurnUsage("openai", res)
	s.recordTurnUsageV2(usage.OperationChatCompletions, turnReq, res, usageStarted, usageLogicalID)
	s.logInfo("OpenAI", "chat stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), sk.KeepaliveFlushed(), formatAttrLog(res.Attribution))
}

func normalizeChatMessages(raw []rawChatMessage, maxImages int) ([]cache.ChatMessage, []*media.ImageInput, error) {
	if len(raw) == 0 {
		return nil, nil, &toolproto.ProtoError{Code: "ROBIN_MESSAGES_EMPTY", Status: 400, Message: "messages array cannot be empty"}
	}
	out := make([]cache.ChatMessage, 0, len(raw))
	var images []*media.ImageInput

	for _, rm := range raw {
		role := strings.TrimSpace(rm.Role)
		switch role {
		case "system", "developer", "user", "assistant", "tool":
		default:
			return nil, nil, &toolproto.ProtoError{Code: "ROBIN_ROLE_UNSUPPORTED", Status: 400, Message: "unsupported role: " + role}
		}
		var text string
		var msgImgs []*media.ImageInput
		var err error
		if role == "tool" {
			text, msgImgs, err = extractToolOutput(rm.Content, maxImages-len(images))
		} else {
			text, msgImgs, err = extractContentParts(rm.Content, role == "user", maxImages-len(images))
		}
		if err != nil {
			return nil, nil, err
		}
		images = append(images, msgImgs...)
		var normCalls []toolproto.ParsedToolCall
		if len(rm.ToolCalls) > 0 {
			normCalls = make([]toolproto.ParsedToolCall, 0, len(rm.ToolCalls))
			for _, tc := range rm.ToolCalls {
				tType := tc.Type
				if tType == "" {
					tType = "function"
				}
				normCalls = append(normCalls, toolproto.ParsedToolCall{
					ID:   tc.ID,
					Type: tType,
					Function: toolproto.ParsedFunction{
						Name:      tc.Function.Name,
						Arguments: normalizeRawToolArguments(tc.Function.Arguments),
					},
				})
			}
		}
		out = append(out, cache.ChatMessage{
			Role:       role,
			Name:       strings.TrimSpace(rm.Name),
			Content:    text,
			ToolCallID: rm.ToolCallID,
			ToolCalls:  normCalls,
		})
	}
	return out, images, nil
}

func warnLongHistory(w http.ResponseWriter, prompt string) {
	if len(prompt) >= cache.CompactThreshold {
		w.Header().Set("X-Robin-Context-Advice", "compact-completed-turns")
	}
}

func allowOptimisticSingleCallStream(headers http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(headers.Get("X-Robin-Stream-Single-Call")), "optimistic")
}

func extractContentParts(raw any, allowImages bool, remainingImageQuota int) (string, []*media.ImageInput, error) {
	if parts, ok := raw.([]any); ok {
		for _, part := range parts {
			m, _ := part.(map[string]any)
			if m["type"] == "input_file" || m["type"] == "file" {
				if !allowImages {
					return "", nil, &toolproto.ProtoError{Status: 400, Code: "ROBIN_FILE_ROLE_INVALID", Message: "files require user or tool messages"}
				}
				return extractToolOutput(raw, remainingImageQuota)
			}
		}
	}
	return extractBasicParts(raw, allowImages, remainingImageQuota)
}

func extractBasicParts(raw any, allowImages bool, remainingImageQuota int) (string, []*media.ImageInput, error) {
	switch v := raw.(type) {
	case nil:
		return "", nil, nil
	case string:
		return v, nil, nil
	case []any:
		var sb strings.Builder
		var imgs []*media.ImageInput
		for _, item := range v {
			part, ok := item.(map[string]any)
			if !ok {
				continue
			}
			pt, _ := part["type"].(string)
			switch pt {
			case "text", "input_text", "output_text":
				if txt, ok := part["text"].(string); ok {
					if sb.Len() > 0 {
						sb.WriteByte('\n')
					}
					sb.WriteString(txt)
				}
			case "image_url", "input_image":
				if !allowImages {
					return "", nil, &toolproto.ProtoError{Code: "ROBIN_MEDIA_ROLE_INVALID", Status: 400, Message: "images are only supported in user messages"}
				}
				if len(imgs) >= remainingImageQuota {
					return "", nil, &toolproto.ProtoError{Code: "ROBIN_MEDIA_COUNT_LIMIT", Status: 413, Message: "image count exceeds context window budget"}
				}
				var rawURL string
				if pt == "input_image" {
					rawURL, _ = part["image_url"].(string)
				} else if iu, ok := part["image_url"].(map[string]any); ok {
					rawURL, _ = iu["url"].(string)
				} else if iuStr, ok := part["image_url"].(string); ok {
					rawURL = iuStr
				}
				img, err := media.ParseImageReference(rawURL)
				if err != nil {
					return "", nil, &toolproto.ProtoError{Code: "ROBIN_MEDIA_INVALID", Status: 400, Message: err.Error()}
				}
				imgs = append(imgs, img)
			}
		}
		return sb.String(), imgs, nil
	default:
		return "", nil, &toolproto.ProtoError{Code: "ROBIN_MSG_CONTENT_INVALID", Status: 400, Message: "unsupported content type"}
	}
}

func assembleTurnPrompt(history []cache.ChatMessage, rules *toolproto.Policy, fmtSpec *toolproto.ResponseFormat) (string, string, error) {
	return assembleScopedPrompt(history, rules, fmtSpec, false)
}
func assembleScopedPrompt(history []cache.ChatMessage, rules *toolproto.Policy, fmtSpec *toolproto.ResponseFormat, allowCursor bool) (string, string, error) {
	var directives []string
	var dialogue []string
	for _, item := range history {
		switch item.Role {
		case "system", "developer":
			if item.Content != "" {
				directives = append(directives, item.Content)
			}
		case "user":
			dialogue = append(dialogue, "### User\n"+item.Content)
		case "assistant":
			segment := "### Assistant\n" + item.Content
			if len(item.ToolCalls) > 0 {
				encoded, _ := json.Marshal(item.ToolCalls)
				segment += "\n[Recorded tool_call requests from earlier assistant turn; awaiting client output]\n" + string(encoded)
			}
			dialogue = append(dialogue, segment)
		case "tool":
			dialogue = append(dialogue, toolproto.FormatCallerToolResult(item.ToolCallID, item.Content, nil, item.Name))
		}
	}
	if len(dialogue) == 0 {
		if len(directives) == 0 {
			return "", "", &toolproto.ProtoError{Code: "ROBIN_USER_MSG_REQUIRED", Status: 400, Message: "at least one non-system message is required"}
		}
		dialogue = append(dialogue, "### User\nContinue.")
	}

	if fnGuide := toolproto.BuildToolInstruction(rules); fnGuide != "" {
		directives = append(directives, fnGuide)
	}
	if jsonGuide := toolproto.BuildStructuredInstruction(fmtSpec); jsonGuide != "" {
		directives = append(directives, jsonGuide)
	}

	sysBlock := strings.Join(directives, "\n\n")
	bodyBlock := "<dialogue>\n" + strings.Join(dialogue, "\n\n") + "\n</dialogue>" + toolproto.BuildToolTailReminder(rules)
	fullPrompt := bodyBlock
	if sysBlock != "" {
		fullPrompt = "[System Instructions]\n" + sysBlock + "\n\n" + bodyBlock
	}
	if len(fullPrompt) > cache.MaxPromptBytes && (!allowCursor || len(fullPrompt) > 2*cache.MaxPromptBytes) {
		return "", "", &toolproto.ProtoError{Code: "ROBIN_PROMPT_OVERFLOW", Status: 413, Message: "prompt exceeds the context window limit"}
	}
	// 上游 Robin 的字段 29 对超长系统指令易截断或弱化，统一拼入主请求文本（字段 1）以确保完整可见。
	return "", fullPrompt, nil
}

func extractReasoningEffort(raw any, reasoning map[string]any) string {
	if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	if reasoning != nil {
		if s, ok := reasoning["effort"].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func applyToolConfigChoice(tools []toolproto.ToolDeclaration, choice any, toolConfig map[string]any) any {
	if len(tools) == 0 || toolConfig == nil {
		return choice
	}
	fcc, ok := toolConfig["functionCallingConfig"].(map[string]any)
	if !ok {
		return choice
	}
	rawAllowed, ok := fcc["allowedFunctionNames"].([]any)
	if !ok || len(rawAllowed) != 1 {
		return choice
	}
	target, _ := rawAllowed[0].(string)
	if target == "" {
		return choice
	}
	declared := false
	for _, t := range tools {
		if t.Function.Name == target {
			declared = true
			break
		}
	}
	if !declared {
		return choice
	}
	modeStr, _ := fcc["mode"].(string)
	choiceStr, isStr := choice.(string)
	if choice == nil || (isStr && (choiceStr == "required" || (choiceStr == "auto" && strings.EqualFold(modeStr, "ANY")))) {
		return map[string]any{
			"type":     "function",
			"function": map[string]any{"name": target},
		}
	}
	return choice
}

func normalizeRawToolArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	var asStr string
	if err := json.Unmarshal(raw, &asStr); err == nil {
		if strings.TrimSpace(asStr) == "" {
			return "{}"
		}
		return asStr
	}
	return trimmed
}

func nullableString(s string, allowNull bool) any {
	if allowNull && s == "" {
		return nil
	}
	return s
}

func firstSessionHint(r *http.Request, bodyUser string) string {
	for _, h := range []string{"X-Session-Id", "X-Conversation-Id", "X-Client-Session"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(bodyUser)
}

func writeSSEJSON(w http.ResponseWriter, v any) {
	b, _ := json.Marshal(v)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    code,
		},
	})
}

func writeProtoError(w http.ResponseWriter, err error) {
	var pe *toolproto.ProtoError
	if errors.As(err, &pe) {
		et := "invalid_request_error"
		if pe.Status >= 500 {
			et = "api_error"
		}
		writeOpenAIError(w, pe.Status, et, pe.Code, pe.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "ROBIN_REQUEST_INVALID", err.Error())
}

func openAIErrorType(err error) string {
	var te *engine.TurnError
	if errors.As(err, &te) {
		if te.Status == 429 {
			return "rate_limit_error"
		}
		if te.Status == 401 || te.Status == 403 {
			return "authentication_error"
		}
		if te.Status >= 400 && te.Status < 500 {
			return "invalid_request_error"
		}
	}
	return "api_error"
}

func turnErrorCode(err error) string {
	var te *engine.TurnError
	if errors.As(err, &te) && te.Code != "" {
		return te.Code
	}
	return "ROBIN_RPC_ERROR"
}

func writeTurnError(w http.ResponseWriter, err error) {
	var te *engine.TurnError
	if errors.As(err, &te) {
		if te.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(te.RetryAfter))
		}
		writeOpenAIError(w, te.Status, openAIErrorType(te), te.Code, te.Error())
		return
	}
	writeOpenAIError(w, http.StatusBadGateway, "api_error", "ROBIN_RPC_ERROR", err.Error())
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
