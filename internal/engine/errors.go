package engine

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/vilk/robin2api/internal/toolproto"
)

const maxUpstreamErrorPreviewRunes = 240

// ReadableMessage returns a human-readable error description, falling back to a clear
// default explanation for known ROBIN_* error codes when Message is empty.
func (e *TurnError) ReadableMessage() string {
	if e == nil {
		return ""
	}
	if msg := strings.TrimSpace(e.Message); msg != "" {
		return msg
	}
	return defaultTurnErrorMessage(e.Code)
}

func (e *TurnError) Error() string {
	if e == nil {
		return ""
	}
	msg := e.ReadableMessage()
	if msg != "" && e.Code != "" {
		if strings.Contains(msg, e.Code) {
			return msg
		}
		return msg + " [" + e.Code + "]"
	}
	if msg != "" {
		return msg
	}
	return e.Code
}

func defaultTurnErrorMessage(code string) string {
	switch code {
	case "ROBIN_UPSTREAM_REFUSAL":
		return "上游安全拦截拒绝回答"
	case "ROBIN_EMPTY_REPLY":
		return "上游返回空回复"
	case "ROBIN_POOL_BUSY":
		return "账号池并发已满（可在管理台调大「等待超时」自动排队）"
	case "ROBIN_QUEUE_FULL":
		return "请求等待队列已满，请稍后重试"
	case "ROBIN_QUEUE_TIMEOUT":
		return "等待可用账号超时，请稍后重试"
	case "ROBIN_NO_ELIGIBLE_ACCOUNT":
		return "账号池中没有支持该模型的可用账号"
	case "ROBIN_ACCOUNT_MISSING":
		return "未找到可用的 Google 账号"
	case "ROBIN_QUOTA_DEPLETED":
		return "上游账号额度已耗尽或触发限流冷却"
	case "ROBIN_QUOTA_TRANSIENT":
		return "上游触发临时限流，请稍后重试"
	case "ROBIN_AUTH_EXPIRED":
		return "账号登录凭据已失效，请在「账号管理」重新登录授权"
	case "ROBIN_UPSTREAM_FORBIDDEN":
		return "上游拒绝访问（账号凭证失效或无权限，请检查并重新授权）"
	case "ROBIN_UPSTREAM_PRECONDITION":
		return "上游前置条件校验失败（如服务条款未确认，请在账号操作台点击确认服务条款）"
	case "ROBIN_UPSTREAM_DOWN":
		return "Google 上游服务暂时不可用（HTTP 503）"
	case "ROBIN_TURN_TIMEOUT":
		return "上游响应超时（10 分钟内未完成）"
	case "ROBIN_FRAME_CORRUPT", "ROBIN_UPSTREAM_FRAME_BAD":
		return "上游 gRPC 响应帧异常或损坏"
	case "ROBIN_CLIENT_ABORTED":
		return "客户端已中断请求"
	case "ROBIN_CACHE_REPLAY_NEEDED":
		return "续聊缓存游标失效，需要重新回放"
	default:
		return ""
	}
}

func formatUpstreamPreview(text string, maxRunes int) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	if maxRunes <= 0 {
		maxRunes = maxUpstreamErrorPreviewRunes
	}
	var sb strings.Builder
	sb.Grow(min(len(trimmed), maxRunes*3))
	runes := 0
	prevSpace := false
	truncated := false
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			if prevSpace {
				continue
			}
			prevSpace = true
			r = ' '
		} else {
			prevSpace = false
		}
		if runes >= maxRunes {
			truncated = true
			break
		}
		sb.WriteRune(r)
		runes++
	}
	out := strings.TrimSpace(sb.String())
	if truncated {
		out += "…"
	}
	return out
}

var refusalLowerPrefixes = []string{
	"i cannot",
	"i can't",
	"i am unable to",
	"i'm unable to",
	"i'm sorry, i cannot",
	"i'm sorry, i can't",
	"i'm sorry, but i cannot",
	"i'm sorry, but i can't",
	"i apologize, but i cannot",
	"i apologize, but i can't",
	"sorry, i cannot",
	"sorry, i can't",
	"as an ai",
	"as a language model",
	"抱歉，我无法",
	"抱歉，我不能",
	"对不起，我无法",
	"对不起，我不能",
	"很抱歉，我无法",
	"很抱歉，我不能",
	"我无法满足",
	"我无法协助",
	"我无法提供",
	"我无法生成",
	"我无法回答",
	"我无法完成",
	"我不能满足",
	"我不能协助",
	"我不能提供",
	"我不能生成",
	"作为人工智能",
	"作为ai",
}

var refusalLowerContains = []string{
	"cannot fulfill this request",
	"can't fulfill this request",
	"cannot comply with this request",
	"cannot assist with this request",
	"cannot generate sexually explicit",
	"sexually explicit content",
	"safety guidelines",
	"safety policies",
	"content policy",
	"违反安全政策",
	"安全政策",
	"内容政策",
	"不适合生成",
}

// looksLikeUpstreamRefusal reports whether upstream explicitly set the protobuf refusal marker
// or emitted a short refusal response instead of the requested structured output / tool call.
func looksLikeUpstreamRefusal(text string, refusalMarker bool) bool {
	if refusalMarker {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	// Inspect only the opening ~300 runes so normal long narrative prose cannot false-trigger.
	head := strings.ToLower(formatUpstreamPreview(trimmed, 300))
	for _, p := range refusalLowerPrefixes {
		if strings.HasPrefix(head, p) {
			return true
		}
	}
	// Secondary phrase match restricted to short replies (< 600 runes).
	if len([]rune(trimmed)) <= 600 {
		for _, sub := range refusalLowerContains {
			if strings.Contains(head, sub) {
				return true
			}
		}
	}
	return false
}

func conciseProtoReason(err error) string {
	if err == nil {
		return ""
	}
	var pe *toolproto.ProtoError
	if errors.As(err, &pe) {
		if pe.Reason != "" {
			return pe.Reason
		}
		if pe.Message != "" {
			return pe.Message
		}
		return pe.Code
	}
	return err.Error()
}

func buildStructuredFailureError(finalText string, refusalMarker bool, err error, responseStarted bool) *TurnError {
	preview := formatUpstreamPreview(finalText, maxUpstreamErrorPreviewRunes)
	if looksLikeUpstreamRefusal(finalText, refusalMarker) {
		msg := "上游拒绝回答（未输出 JSON）"
		if preview != "" {
			msg = fmt.Sprintf("上游拒绝回答（未输出 JSON）| 上游原话: %q", preview)
		}
		return &TurnError{
			Code:            "ROBIN_UPSTREAM_REFUSAL",
			Status:          400,
			Message:         msg,
			ResponseStarted: responseStarted,
		}
	}
	reason := conciseProtoReason(err)
	msg := fmt.Sprintf("结构化 JSON 校验失败（%s）", reason)
	if preview != "" {
		msg = fmt.Sprintf("结构化 JSON 校验失败（%s）| 上游实际回复: %q", reason, preview)
	}
	return &TurnError{
		Code:            "ROBIN_STRUCTURED_SCHEMA_BAD",
		Status:          502,
		Message:         msg,
		ResponseStarted: responseStarted,
	}
}

func buildToolMissingError(finalText string, refusalMarker bool, err error, responseStarted bool) *TurnError {
	preview := formatUpstreamPreview(finalText, maxUpstreamErrorPreviewRunes)
	if looksLikeUpstreamRefusal(finalText, refusalMarker) {
		msg := "上游拒绝回答（未调用工具）"
		if preview != "" {
			msg = fmt.Sprintf("上游拒绝回答（未调用工具）| 上游原话: %q", preview)
		}
		return &TurnError{
			Code:            "ROBIN_UPSTREAM_REFUSAL",
			Status:          400,
			Message:         msg,
			ResponseStarted: responseStarted,
		}
	}
	reason := conciseProtoReason(err)
	msg := fmt.Sprintf("模型未按要求调用工具（%s）", reason)
	if preview != "" {
		msg = fmt.Sprintf("模型未按要求调用工具（%s）| 上游实际回复: %q", reason, preview)
	}
	return &TurnError{
		Code:            "ROBIN_TOOL_CALL_MISSING",
		Status:          502,
		Message:         msg,
		ResponseStarted: responseStarted,
	}
}

func buildEmptyReplyError(reason string, refusalMarker bool, downgrade *uint64, canRetryEmpty, responseStarted bool) *TurnError {
	if refusalMarker {
		return &TurnError{
			Code:            "ROBIN_UPSTREAM_REFUSAL",
			Status:          400,
			Message:         "上游安全拦截拒绝回答（未返回正文）",
			VerifiedEmpty:   false,
			EmptyReason:     "refusal_marker",
			ResponseStarted: responseStarted,
		}
	}
	var msg string
	switch reason {
	case "thoughts_only":
		msg = "上游仅完成了内部思考但未输出正文（thoughts_only）"
	case "whitespace_only":
		msg = "上游仅返回空白字符（whitespace_only）"
	default:
		if downgrade != nil {
			msg = fmt.Sprintf("上游返回空内容（降级码 downgrade=%d）", *downgrade)
		} else {
			msg = "上游返回空内容（no_text）"
		}
	}
	return &TurnError{
		Code:            "ROBIN_EMPTY_REPLY",
		Status:          502,
		Message:         msg,
		VerifiedEmpty:   canRetryEmpty,
		EmptyReason:     reason,
		ResponseStarted: responseStarted,
	}
}
