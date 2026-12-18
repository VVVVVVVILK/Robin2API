package engine

import (
	"errors"
	"strings"
	"testing"
)

func TestTurnErrorReadableDefaultsAndPreviews(t *testing.T) {
	// Default explanations for bare codes
	for _, code := range []string{"ROBIN_POOL_BUSY", "ROBIN_QUOTA_DEPLETED", "ROBIN_UPSTREAM_FORBIDDEN", "ROBIN_UPSTREAM_REFUSAL", "ROBIN_EMPTY_REPLY"} {
		te := &TurnError{Code: code, Status: 429}
		got := te.Error()
		if got == code || !strings.Contains(got, "["+code+"]") {
			t.Fatalf("expected readable Chinese explanation + [%s], got %q", code, got)
		}
	}

	// English refusal during structured output -> ROBIN_UPSTREAM_REFUSAL with original quote
	teEN := buildStructuredFailureError("I cannot fulfill this request due to policy.", false, errors.New("bad json"), false)
	if teEN.Code != "ROBIN_UPSTREAM_REFUSAL" || teEN.Status != 400 {
		t.Fatalf("expected ROBIN_UPSTREAM_REFUSAL/400, got %+v", teEN)
	}
	if !strings.Contains(teEN.Error(), "I cannot fulfill this request due to policy.") || !strings.Contains(teEN.Error(), "上游拒绝回答") {
		t.Fatalf("missing refusal preview: %q", teEN.Error())
	}

	// Chinese refusal during structured output -> ROBIN_UPSTREAM_REFUSAL with original quote
	teZH := buildStructuredFailureError("抱歉，我无法满足该请求。", false, errors.New("bad json"), false)
	if teZH.Code != "ROBIN_UPSTREAM_REFUSAL" || teZH.Status != 400 {
		t.Fatalf("expected ROBIN_UPSTREAM_REFUSAL/400 for zh refusal, got %+v", teZH)
	}
	if !strings.Contains(teZH.Error(), "抱歉，我无法满足该请求。") {
		t.Fatalf("missing zh refusal preview: %q", teZH.Error())
	}

	// Non-refusal structured failure -> ROBIN_STRUCTURED_SCHEMA_BAD with reason and actual preview
	teSchema := buildStructuredFailureError("这是一段普通正文，没有输出 JSON 格式。", false, errors.New("invalid character"), false)
	if teSchema.Code != "ROBIN_STRUCTURED_SCHEMA_BAD" || teSchema.Status != 502 {
		t.Fatalf("expected ROBIN_STRUCTURED_SCHEMA_BAD/502, got %+v", teSchema)
	}
	if !strings.Contains(teSchema.Error(), "这是一段普通正文") || !strings.Contains(teSchema.Error(), "结构化 JSON 校验失败") {
		t.Fatalf("missing schema failure preview: %q", teSchema.Error())
	}

	// Protobuf RefusalPresent with empty reply -> ROBIN_UPSTREAM_REFUSAL (not retryable VerifiedEmpty)
	teEmptyRefusal := buildEmptyReplyError("no_text", true, nil, false, false)
	if teEmptyRefusal.Code != "ROBIN_UPSTREAM_REFUSAL" || teEmptyRefusal.Status != 400 || teEmptyRefusal.VerifiedEmpty {
		t.Fatalf("expected non-retryable ROBIN_UPSTREAM_REFUSAL, got %+v", teEmptyRefusal)
	}

	// Empty thoughts_only -> readable explanation preserved
	teThoughts := buildEmptyReplyError("thoughts_only", false, nil, true, false)
	if teThoughts.Code != "ROBIN_EMPTY_REPLY" || !strings.Contains(teThoughts.Error(), "thoughts_only") || !strings.Contains(teThoughts.Error(), "内部思考") {
		t.Fatalf("unexpected thoughts_only error: %q", teThoughts.Error())
	}

	// Preview truncates cleanly on multi-byte UTF-8 rune boundaries
	longZH := strings.Repeat("汉字", 200)
	prev := formatUpstreamPreview(longZH, 50)
	if len([]rune(prev)) != 51 || !strings.HasSuffix(prev, "…") {
		t.Fatalf("expected 50 runes + ellipsis, got len=%d %q", len([]rune(prev)), prev)
	}
}
