package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/translator"
	"github.com/vilk/robin2api/internal/usage"
)

// handleAnthropicMessages implements POST /v1/messages (Anthropic Messages API),
// supporting Claude Code and Anthropic SDK clients with streaming SSE, non-streaming JSON,
// thinking config, multimodal images, and bidirectional tool_use / tool_result translation.
func (s *Server) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "POST required")
		return
	}
	keyRec, ok := s.authenticateBearer(r)
	if !ok {
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
		return
	}
	if keyRec.IsReadOnly() {
		writeAnthropicError(w, http.StatusUnauthorized, "authentication_error", "missing or invalid API key")
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, maxRawRequestBody+1))
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "failed to read request body")
		return
	}
	if len(rawBody) > maxRawRequestBody {
		writeAnthropicError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request exceeds context window limit")
		return
	}

	maxImages := s.Engine.Store.Settings().MaxRequestImages
	if maxImages == 0 {
		maxImages = media.MaxImagesHardLimit
	}
	parsed, err := translator.ParseAnthropicRequest(rawBody, maxImages)
	if err != nil {
		writeAnthropicProtoError(w, err)
		return
	}
	spec, suffixEffort, validModel, disabledModel := s.resolveRequestedModel(parsed.Model)
	if disabledModel {
		writeAnthropicError(w, http.StatusForbidden, "invalid_request_error", "model is disabled in gateway rules: "+parsed.Model)
		return
	}
	if !validModel {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "unsupported model: "+parsed.Model)
		return
	}
	if eligErr := s.Engine.CheckModelEligibility(spec.ID); eligErr != nil {
		writeAnthropicTurnError(w, eligErr)
		return
	}
	thinkLvl, err := s.resolveEffectiveThinking(spec, suffixEffort, parsed.ExplicitThinkingLevel, parsed.ReasoningEffort)
	if err != nil {
		writeAnthropicTurnError(w, err)
		return
	}
	policy, err := toolproto.CompilePolicy(parsed.Tools, parsed.ToolChoice)
	if err != nil {
		writeAnthropicProtoError(w, err)
		return
	}
	policy.SingleCall = parsed.DisableParallelToolUse
	rf, err := toolproto.NormalizeResponseFormat(parsed.ResponseFormat)
	if err != nil {
		writeAnthropicProtoError(w, err)
		return
	}
	if err := validateToolHistory(parsed.Messages); err != nil {
		writeAnthropicProtoError(w, err)
		return
	}
	sysPrompt, fullPrompt, err := assembleScopedPrompt(parsed.Messages, policy, rf, len(parsed.Images) == 0 && rf == nil && s.Engine.Store.Settings().PrefixCacheEnabled)
	if err != nil {
		writeAnthropicProtoError(w, err)
		return
	}
	warnLongHistory(w, fullPrompt)

	s.logInfo("Anthropic", "POST /v1/messages model=%s stream=%v tools=%d key=%s", spec.ID, parsed.Stream, len(parsed.Tools), keyRec.Name)

	usageStarted := s.nowFunc()
	usageLogicalID := newLogicalRequestID()
	partition := "anthropic"
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Robin-Prefix-Reuse")), "session") {
		scope := strings.TrimSpace(firstSessionHint(r, parsed.SessionUser))
		if scope != "" && len(scope) <= 256 {
			partition = fmt.Sprintf("anthropic-cursor-%x", sha256.Sum256([]byte(scope)))
		}
	}
	turnReq := engine.TurnRequest{
		OwnerID:                keyRec.ID,
		Partition:              partition,
		SessionHint:            firstSessionHint(r, parsed.SessionUser),
		MarkGenerating:         s.markGenerating,
		OnConversationObserved: s.conversationObserver(),
		Model:                  spec.ID,
		ThinkingLevel:          thinkLvl,
		Messages:               parsed.Messages,
		SystemPrompt:           sysPrompt,
		FullPrompt:             fullPrompt,
		Images:                 parsed.Images,
		Policy:                 policy,
		ResponseFormat:         rf,
		RawBodyBytes:           int64(len(rawBody)),
		StreamSingleCallProse:  allowOptimisticSingleCallStream(r.Header),
	}

	msgID := "msg_" + randHex(12)
	reqStart := time.Now()

	if !parsed.Stream {
		kw, stopKA := newNonstreamKeepalive(w)
		defer stopKA()

		res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
		if err != nil {
			stopKA()
			s.logWarn("Anthropic", "non-stream failed model=%s dur=%dms keepalive=%v err=%v", spec.ID, time.Since(reqStart).Milliseconds(), kw.Committed(), err)
			writeAnthropicTurnError(kw, err)
			return
		}
		stopKA()
		if !kw.Committed() {
			kw.Header().Set("X-Robin-Prefix-Cache", res.PrefixCacheState)
			kw.Header().Set("X-Robin-Queue-Wait-Ms", strconv.FormatInt(res.QueueWaitMs, 10))
		}
		s.recordTurnUsage("anthropic", res)
		s.recordTurnUsageV2(usage.OperationMessagesCreate, turnReq, res, usageStarted, usageLogicalID)
		s.logInfo("Anthropic", "non-stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), kw.Committed(), formatAttrLog(res.Attribution))
		payload := translator.BuildAnthropicMessage(msgID, res.Model, res.Text, res.ToolCalls, res.PromptTokens, res.CompletionTokens, res.CachedTokens)
		writeJSON(kw, http.StatusOK, payload)
		return
	}

	// Streaming SSE path with Anthropic ping keepalive
	sk := newStreamKeepalive(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
	defer sk.Stop()
	sw := translator.NewAnthropicStreamWriter(msgID, spec.ID)
	started := false
	estInput := (len(fullPrompt) + 3) / 4

	ensureStart := func() error {
		if started {
			return nil
		}
		started = true
		for _, frame := range sw.EmitStart(estInput) {
			if err := sk.WriteChunk(frame); err != nil {
				return err
			}
		}
		return nil
	}

	turnReq.OnTextDelta = func(delta string) error {
		if delta == "" {
			return nil
		}
		if err := ensureStart(); err != nil {
			return err
		}
		for _, frame := range sw.EmitTextDelta(delta, estInput) {
			if err := sk.WriteChunk(frame); err != nil {
				return err
			}
		}
		return nil
	}

	res, err := s.Engine.ExecuteTurn(r.Context(), turnReq)
	if err != nil {
		sk.Stop()
		s.logWarn("Anthropic", "stream turn failed model=%s err=%v", spec.ID, err)
		if !sk.HeadersSent() {
			writeAnthropicTurnError(w, err)
			return
		}
		for _, frame := range sw.EmitCloseOpenText() {
			_ = sk.WriteChunk(frame)
		}
		errPayload, _ := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    anthropicErrorType(err),
				"message": err.Error(),
			},
		})
		_ = sk.WriteChunk([]byte("event: error\ndata: " + string(errPayload) + "\n\n"))
		return
	}

	sk.Stop()
	_ = ensureStart()
	for _, frame := range sw.EmitFinish(res.ToolCalls, res.PromptTokens, res.CompletionTokens, res.CachedTokens) {
		_ = sk.WriteChunk(frame)
	}
	s.logInfo("Anthropic", "stream ok model=%s think=%d thoughts=%dB dur=%dms finish=%s calls=%d keepalive=%v%s", res.Model, res.EffectiveThinkingLevel, res.ThoughtBytes, time.Since(reqStart).Milliseconds(), res.FinishReason, len(res.ToolCalls), sk.KeepaliveFlushed(), formatAttrLog(res.Attribution))
	s.recordTurnUsage("anthropic", res)
	s.recordTurnUsageV2(usage.OperationMessagesCreate, turnReq, res, usageStarted, usageLogicalID)
}

func writeAnthropicError(w http.ResponseWriter, status int, errType, message string) {
	writeJSON(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
}

func writeAnthropicProtoError(w http.ResponseWriter, err error) {
	var pe *toolproto.ProtoError
	if errors.As(err, &pe) {
		status := pe.Status
		if status <= 0 {
			status = http.StatusBadRequest
		}
		errType := "invalid_request_error"
		if status >= 500 {
			errType = "api_error"
		}
		msg := pe.Message
		if pe.Code != "" {
			msg = "[" + pe.Code + "] " + pe.Message
		}
		writeAnthropicError(w, status, errType, msg)
		return
	}
	writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
}

func anthropicErrorType(err error) string {
	var te *engine.TurnError
	if errors.As(err, &te) {
		switch {
		case te.Status == 429:
			return "rate_limit_error"
		case te.Status == 401 || te.Status == 403:
			return "authentication_error"
		case te.Status >= 400 && te.Status < 500:
			return "invalid_request_error"
		}
	}
	return "api_error"
}

func writeAnthropicTurnError(w http.ResponseWriter, err error) {
	var te *engine.TurnError
	if errors.As(err, &te) {
		if te.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(te.RetryAfter))
		}
		writeAnthropicError(w, te.Status, anthropicErrorType(te), te.Error())
		return
	}
	writeAnthropicError(w, http.StatusBadGateway, "api_error", err.Error())
}
