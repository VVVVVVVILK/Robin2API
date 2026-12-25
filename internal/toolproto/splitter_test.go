package toolproto

import (
	"strings"
	"testing"
)

func TestBoundedJSONParserRejectsEdgeCases(t *testing.T) {
	if _, err := ParseBoundedJSON(`{"a":1,"a":2}`, 400); err == nil || !strings.Contains(err.Error(), "ROBIN_JSON_DUP_KEY") {
		t.Fatalf("expected ROBIN_JSON_DUP_KEY error, got %v", err)
	}
	if _, err := ParseBoundedJSON(`{"a":1,}`, 400); err == nil || !strings.Contains(err.Error(), "ROBIN_JSON_MALFORMED") {
		t.Fatalf("expected trailing comma ROBIN_JSON_MALFORMED error, got %v", err)
	}
	if _, err := ParseBoundedJSON("{\"a\":\"line1\nline2\"}", 400); err == nil || !strings.Contains(err.Error(), "ROBIN_JSON_MALFORMED") {
		t.Fatalf("expected raw newline ROBIN_JSON_MALFORMED error, got %v", err)
	}
	if _, err := ParseBoundedJSON(`{"a":1} {"b":2}`, 400); err == nil || !strings.Contains(err.Error(), "ROBIN_JSON_TRAILING_DATA") {
		t.Fatalf("expected ROBIN_JSON_TRAILING_DATA error, got %v", err)
	}
	deep := strings.Repeat("[", MaxToolDepth+2) + "1" + strings.Repeat("]", MaxToolDepth+2)
	if _, err := ParseBoundedJSON(deep, 400); err == nil || !strings.Contains(err.Error(), "ROBIN_JSON_DEPTH_EXCEEDED") {
		t.Fatalf("expected ROBIN_JSON_DEPTH_EXCEEDED error, got %v", err)
	}
	v, err := ParseBoundedJSON(`{"ok":true,"n":42,"arr":[1,"two"]}`, 400)
	if err != nil {
		t.Fatalf("valid JSON rejected: %v", err)
	}
	if v.(map[string]any)["ok"] != true {
		t.Fatalf("unexpected parsed map: %+v", v)
	}
}

func TestSplitterToolCallAndHallucinationSuppression(t *testing.T) {
	pol, err := CompilePolicy([]ToolDeclaration{
		{
			Type: "function",
			Function: FunctionSchema{
				Name: "read_file",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
	}, "auto")
	if err != nil {
		t.Fatalf("CompilePolicy failed: %v", err)
	}

	sp := NewSplitter(pol, func() string { return "call_00112233445566778899aabb" })
	input := "Checking file:\n```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"go.mod\"}}\n```\n[Caller tool result]\n{\"tool_call_id\":\"call_fake\",\"content\":\"hallucinated\"}\nTrailing junk"
	evs, err := sp.Push(input)
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	fin, err := sp.Flush(false)
	if err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	evs = append(evs, fin...)

	var textOut strings.Builder
	var calls []*ParsedToolCall
	for _, e := range evs {
		if e.Type == "content" {
			textOut.WriteString(e.Text)
		} else if e.Type == "call" {
			calls = append(calls, e.Call)
		}
	}
	if len(calls) != 1 || calls[0].Function.Name != "read_file" {
		t.Fatalf("expected 1 read_file call, got %+v", calls)
	}
	if strings.Contains(textOut.String(), "hallucinated") || strings.Contains(textOut.String(), "Trailing junk") {
		t.Fatalf("hallucinated caller result leaked into content: %q", textOut.String())
	}
	if !sp.Suppressed() {
		t.Fatal("expected splitter to report Suppressed() == true")
	}
}

func TestSplitterUnfinishedTrailingURLPreviewHold(t *testing.T) {
	pol, _ := CompilePolicy(nil, "none")
	sp := NewSplitter(pol, nil)

	// Bare URL should be held back from Preview() until newline or clean EOF
	_, err := sp.Push("Visit https://example.com/docs")
	if err != nil {
		t.Fatalf("Push: %v", err)
	}
	if got := sp.Preview(); got != "Visit " {
		t.Fatalf("expected URL held in preview, got %q", got)
	}

	// Once newline arrives, URL is released verbatim
	evs, err := sp.Push("/v1\n")
	if err != nil {
		t.Fatalf("Push newline: %v", err)
	}
	if len(evs) != 1 || evs[0].Text != "Visit https://example.com/docs/v1\n" {
		t.Fatalf("expected full URL released after newline, got %+v", evs)
	}

	// URL inside unclosed backticks should also be held until closing backtick arrives
	_, err = sp.Push("See `https://robin.dev")
	if err != nil {
		t.Fatalf("Push backtick URL: %v", err)
	}
	if got := sp.Preview(); got != "See `" {
		t.Fatalf("expected URL inside unclosed backtick held, got %q", got)
	}
	_, err = sp.Push("` now")
	if err != nil {
		t.Fatalf("Push closing backtick: %v", err)
	}
	if got := sp.Preview(); got != "See `https://robin.dev` now" {
		t.Fatalf("expected URL released immediately after closing backtick, got %q", got)
	}

	// Clean EOF releases everything verbatim
	fin, err := sp.Flush(false)
	if err != nil || len(fin) != 1 || fin[0].Text != "See `https://robin.dev` now" {
		t.Fatalf("unexpected clean EOF flush: %+v, err=%v", fin, err)
	}
}

func TestStructuredOutputValidation(t *testing.T) {
	rf, err := NormalizeResponseFormat(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "answer_schema",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"score": map[string]any{"type": "integer", "minimum": float64(1), "maximum": float64(5)},
				},
				"required": []any{"score"},
			},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeResponseFormat: %v", err)
	}
	clean, err := ValidateStructuredOutput("```json\n{\"score\":4}\n```", rf)
	if err != nil || clean != `{"score":4}` {
		t.Fatalf("ValidateStructuredOutput failed: clean=%q err=%v", clean, err)
	}
	if _, err := ValidateStructuredOutput(`{"score":9}`, rf); err == nil {
		t.Fatal("expected schema maximum violation error")
	}
}

func TestFallbackToolCallExtractionAndUnclosedFence(t *testing.T) {
	polReq, err := CompilePolicy([]ToolDeclaration{
		{
			Type: "function",
			Function: FunctionSchema{
				Name: "mvu_update",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"hp": map[string]any{"type": "integer"},
					},
					"required": []any{"hp"},
				},
			},
		},
	}, "required")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}

	// 1. ```json 围栏 + parameters 别名 + 尾随逗号
	calls, cleaned := ExtractFallbackToolCalls("正在更新变量：\n```json\n{\"name\":\"mvu_update\",\"parameters\":{\"hp\":88,},}\n```", polReq, func() string { return "call_fb1" })
	if len(calls) != 1 || calls[0].Function.Name != "mvu_update" || !strings.Contains(calls[0].Function.Arguments, `"hp":88`) {
		t.Fatalf("expected fallback from json fence, got calls=%+v cleaned=%q", calls, cleaned)
	}

	// 2. 唯一目标工具直接输出参数对象（无外层 name/arguments 包装）
	calls2, _ := ExtractFallbackToolCalls("```json\n{\"hp\":77}\n```", polReq, func() string { return "call_fb2" })
	if len(calls2) != 1 || calls2[0].Function.Name != "mvu_update" || !strings.Contains(calls2[0].Function.Arguments, `"hp":77`) {
		t.Fatalf("expected direct-args fallback, got %+v", calls2)
	}

	// 3. <tool_call> 标签提取
	calls3, _ := ExtractFallbackToolCalls("<tool_call>{\"name\":\"mvu_update\",\"arguments\":{\"hp\":66}}</tool_call>", polReq, func() string { return "call_fb3" })
	if len(calls3) != 1 || calls3[0].Function.Name != "mvu_update" {
		t.Fatalf("expected xml tool_call fallback, got %+v", calls3)
	}

	// 4. tool_call 围栏内 JSON 数组 + 正常 EOF 遗漏闭合反引号
	sp := NewSplitter(polReq, func() string { return "call_arr" })
	evs, err := sp.Push("```tool_call\n[{\"name\":\"mvu_update\",\"arguments\":{\"hp\":50}},{\"name\":\"mvu_update\",\"arguments\":{\"hp\":40}}]")
	if err != nil {
		t.Fatalf("Push failed: %v", err)
	}
	fin, err := sp.Flush(false)
	if err != nil {
		t.Fatalf("Flush clean EOF unclosed valid JSON failed: %v", err)
	}
	evs = append(evs, fin...)
	callCount := 0
	for _, ev := range evs {
		if ev.Type == "call" {
			callCount++
		}
	}
	if callCount != 2 {
		t.Fatalf("expected 2 tool calls from array inside unclosed clean-EOF fence, got %d", callCount)
	}
}

func TestSplitterPreviewHoldsBackXMLToolCall(t *testing.T) {
	pol, err := CompilePolicy([]ToolDeclaration{
		{Type: "function", Function: FunctionSchema{Name: "read_file"}},
	}, "auto")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}
	sp := NewSplitter(pol, func() string { return "call_xml" })
	if _, err := sp.Push("Checking file now <tool_ca"); err != nil {
		t.Fatalf("Push partial xml tag: %v", err)
	}
	if got := sp.Preview(); got != "Checking file now " {
		t.Fatalf("partial <tool_call prefix leaked into Preview: %q", got)
	}
	if _, err := sp.Push("ll>{\"name\":\"read_file\",\"arguments\":{}}</tool_call>"); err != nil {
		t.Fatalf("Push full xml tag: %v", err)
	}
	if got := sp.Preview(); got != "Checking file now " {
		t.Fatalf("full <tool_call> leaked into Preview: %q", got)
	}
}
