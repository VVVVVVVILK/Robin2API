package translator

import (
	"strings"
	"testing"
)

func TestToolResultStatusAndImages(t *testing.T) {
	const payload = `{"model":"claude-sonnet-4","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":[{"type":"text","text":"failed step"},{"type":"image","source":{"type":"url","url":"https://example.invalid/frame.png"}}]}]}]}`
	for _, failed := range []bool{true, false} {
		raw := payload
		if !failed {
			raw = strings.Replace(raw, "true", "false", 1)
		}
		a, err := ParseAnthropicRequest([]byte(raw), 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Images) != 1 || len(a.Messages) != 1 || a.Messages[0].ToolCallID != "a" || !strings.Contains(a.Messages[0].Content, "failed step") || strings.Contains(a.Messages[0].Content, "is_error=true") != failed {
			t.Fatal("lost tool data")
		}
	}
	twice := strings.Replace(payload, `"content":[{"type":"tool_result"`, `"content":[{"type":"image","source":{"type":"url","url":"https://example.invalid/first.png"}},{"type":"tool_result"`, 1)
	if _, err := ParseAnthropicRequest([]byte(twice), 1); err == nil {
		t.Fatal("exceeded budget")
	}
	if _, err := ParseAnthropicRequest([]byte(strings.Replace(payload, "https://example.invalid/frame.png", "invalid", 1)), 1); err == nil {
		t.Fatal("invalid image accepted")
	}
}
