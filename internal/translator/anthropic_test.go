package translator

import (
	"encoding/base64"
	"errors"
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

func TestParseAnthropicDisableParallelAndTextDocuments(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString([]byte("col1,col2\n1,2"))
	raw := `{
		"model": "claude-sonnet-4-5",
		"tools": [{"name": "inspect", "input_schema": {"type": "object"}}],
		"tool_choice": {"type": "auto", "disable_parallel_tool_use": true},
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "check files"},
				{"type": "document", "title": "notes.txt", "source": {"type": "text", "media_type": "text/plain", "data": "USER_DOC_MARKER"}}
			]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "toolu_doc1", "name": "inspect", "input": {}}
			]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "toolu_doc1", "content": [
					{"type": "document", "source": {"type": "base64", "media_type": "text/csv", "data": "` + b64 + `"}}
				]}
			]}
		]
	}`
	req, err := ParseAnthropicRequest([]byte(raw), 4)
	if err != nil {
		t.Fatalf("ParseAnthropicRequest failed: %v", err)
	}
	if !req.DisableParallelToolUse {
		t.Fatal("expected DisableParallelToolUse=true")
	}
	if len(req.Messages) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(req.Messages))
	}
	if !strings.Contains(req.Messages[0].Content, "USER_DOC_MARKER") || !strings.Contains(req.Messages[0].Content, "notes.txt") {
		t.Fatalf("user document missing: %q", req.Messages[0].Content)
	}
	if req.Messages[2].Role != "tool" || !strings.Contains(req.Messages[2].Content, "col1,col2") {
		t.Fatalf("tool_result document missing: %+v", req.Messages[2])
	}

	// 不支持的二进制/PDF 与超限文档应明确返回 400 / 413。
	badPDF := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0x"}}]}]}`
	if _, err := ParseAnthropicRequest([]byte(badPDF), 4); err == nil {
		t.Fatal("expected PDF document rejected")
	} else {
		var pe *toolproto.ProtoError
		if !errors.As(err, &pe) || pe.Status != 400 || pe.Code != "ROBIN_TOOL_OUTPUT_INVALID" {
			t.Fatalf("unexpected PDF error: %#v", err)
		}
	}
	overflow := `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + strings.Repeat("a", maxAnthropicTextDocBytes+1) + `"}}]}]}`
	if _, err := ParseAnthropicRequest([]byte(overflow), 4); err == nil {
		t.Fatal("expected oversize document rejected")
	} else {
		var pe *toolproto.ProtoError
		if !errors.As(err, &pe) || pe.Status != 413 || pe.Code != "ROBIN_TOOL_FILE_OVERFLOW" {
			t.Fatalf("unexpected overflow error: %#v", err)
		}
	}
}
