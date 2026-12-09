package translator

import (
	"strings"
	"testing"

	"github.com/vilk/robin2api/internal/toolproto"
)

func TestParseAnthropicRequestToolsThinkingAndResults(t *testing.T) {
	raw := `{
		"model": "claude-sonnet-4-5",
		"stream": true,
		"system": [{"type": "text", "text": "You are helpful."}],
		"thinking": {"type": "enabled", "budget_tokens": 1024},
		"tools": [
			{
				"name": "read_file",
				"description": "Read a file",
				"input_schema": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}
			}
		],
		"tool_choice": {"type": "any"},
		"messages": [
			{"role": "user", "content": "Inspect go.mod"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "Let me read go.mod"},
				{"type": "tool_use", "id": "toolu_01", "name": "read_file", "input": {"path": "go.mod"}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_01", "content": "module robin2api"}
			]}
		]
	}`

	req, err := ParseAnthropicRequest([]byte(raw), 24)
	if err != nil {
		t.Fatalf("ParseAnthropicRequest failed: %v", err)
	}
	if req.Model != "gemini-neon" {
		t.Fatalf("expected claude-sonnet mapped to gemini-neon, got %q", req.Model)
	}
	if !req.Stream || req.ThinkingLevel != 1 {
		t.Fatalf("expected stream=true thinkingLevel=1, got stream=%v level=%d", req.Stream, req.ThinkingLevel)
	}
	if req.ToolChoice != "required" || len(req.Tools) != 1 || req.Tools[0].Function.Name != "read_file" {
		t.Fatalf("unexpected tools/choice: %+v / %v", req.Tools, req.ToolChoice)
	}
	if len(req.Messages) != 4 || req.Messages[0].Role != "system" || req.Messages[3].Role != "tool" || req.Messages[3].ToolCallID != "toolu_01" {
		t.Fatalf("unexpected translated messages: %+v", req.Messages)
	}
}

func TestAnthropicStreamWriterFrames(t *testing.T) {
	sw := NewAnthropicStreamWriter("msg_test1", "gemini-neon")
	var out strings.Builder
	for _, f := range sw.EmitTextDelta("Hello ", 10) {
		out.Write(f)
	}
	for _, f := range sw.EmitFinish([]toolproto.ParsedToolCall{
		{ID: "call_1", Type: "function", Function: toolproto.ParsedFunction{Name: "ls", Arguments: `{"dir":"."}`}},
	}, 10, 5, 4) {
		out.Write(f)
	}
	s := out.String()
	for _, want := range []string{
		"event: message_start",
		"event: content_block_start",
		"event: content_block_delta",
		`"type":"text_delta"`,
		`"type":"tool_use"`,
		`"type":"input_json_delta"`,
		`"stop_reason":"tool_use"`,
		`"cache_read_input_tokens":4`,
		"event: message_stop",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("Anthropic SSE stream missing %q:\n%s", want, s)
		}
	}
}
