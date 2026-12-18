package toolproto

import (
	"encoding/json"
	"strings"
	"testing"
)

func makeStagedManuscriptRF(t *testing.T) *ResponseFormat {
	t.Helper()
	rf, err := NormalizeResponseFormat(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "staged_manuscript_6",
			"strict": true,
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"seg_1":         map[string]any{"type": "string"},
					"seg_2":         map[string]any{"type": "string"},
					"tw_postscript": map[string]any{"type": "string"},
				},
				"required":             []any{"seg_1", "seg_2", "tw_postscript"},
				"additionalProperties": false,
			},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeResponseFormat: %v", err)
	}
	return rf
}

func TestValidateStructuredOutputZeroTouchPreservesKeyOrderAndHTML(t *testing.T) {
	rf := makeStagedManuscriptRF(t)
	// Deliberately non-alphabetical key order + literal XML/HTML tags inside string values.
	raw := `{"tw_postscript":"<summary>完</summary>","seg_1":"<p>第一段</p>","seg_2":"第二段"}`
	got, err := ValidateStructuredOutput(raw, rf)
	if err != nil {
		t.Fatalf("ValidateStructuredOutput failed: %v", err)
	}
	if got != raw {
		t.Fatalf("expected byte-for-byte preservation:\n got: %s\nwant: %s", got, raw)
	}
}

func TestValidateStructuredOutputInPlaceLexicalRepairPreservesStructure(t *testing.T) {
	rf := makeStagedManuscriptRF(t)
	// Raw unescaped newlines + tab inside strings + trailing comma + non-alphabetical key order + HTML tags.
	raw := "{\n  \"seg_1\": \"<scene>第一段第一行\n第一段第二行\t带制表符</scene>\",\n  \"seg_2\": \"第二段\",\n  \"tw_postscript\": \"附言\",\n}"
	got, err := ValidateStructuredOutput(raw, rf)
	if err != nil {
		t.Fatalf("ValidateStructuredOutput lenient repair failed: %v", err)
	}
	if !json.Valid([]byte(got)) {
		t.Fatalf("repaired output is not strict RFC 8259 JSON: %s", got)
	}
	// Key order must remain seg_1 -> seg_2 -> tw_postscript, and <scene> must NOT be escaped to \u003c.
	i1 := strings.Index(got, `"seg_1"`)
	i2 := strings.Index(got, `"seg_2"`)
	i3 := strings.Index(got, `"tw_postscript"`)
	if !(i1 >= 0 && i1 < i2 && i2 < i3) {
		t.Fatalf("key order not preserved: %s", got)
	}
	if !strings.Contains(got, "<scene>") || strings.Contains(got, `\u003c`) {
		t.Fatalf("HTML/XML tags were unnecessarily escaped: %s", got)
	}
	var decoded map[string]string
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if decoded["seg_1"] != "<scene>第一段第一行\n第一段第二行\t带制表符</scene>" {
		t.Fatalf("unexpected decoded seg_1: %q", decoded["seg_1"])
	}
}

func TestValidateStructuredOutputExtractsOutsideThinkAndProse(t *testing.T) {
	rf := makeStagedManuscriptRF(t)

	t.Run("think block with draft json plus final fenced block", func(t *testing.T) {
		raw := "<think>\n草稿：{\"seg_1\":\"草稿\",\"seg_2\":\"草稿\",\"tw_postscript\":\"草稿\"}\n</think>\n好的，按要求输出：\n```json\n{\"seg_1\":\"正式第一段\n换行\",\"seg_2\":\"正式第二段\",\"tw_postscript\":\"正式附言\"}\n```\n以上。"
		got, err := ValidateStructuredOutput(raw, rf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(got), &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["seg_1"] != "正式第一段\n换行" || m["tw_postscript"] != "正式附言" {
			t.Fatalf("picked wrong candidate: %+v", m)
		}
	})

	t.Run("prose with stray braces before balanced json", func(t *testing.T) {
		raw := "先说明 {占位}，正文如下：\n{\"seg_1\":\"A\",\"seg_2\":\"B\",\"tw_postscript\":\"C\"}\n完成。"
		got, err := ValidateStructuredOutput(raw, rf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != `{"seg_1":"A","seg_2":"B","tw_postscript":"C"}` {
			t.Fatalf("unexpected extracted json: %q", got)
		}
	})

	t.Run("stray outer brace wrapping valid inner json", func(t *testing.T) {
		raw := "{外层说明 {\"seg_1\":\"A\",\"seg_2\":\"B\",\"tw_postscript\":\"C\"} 结尾}"
		got, err := ValidateStructuredOutput(raw, rf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != `{"seg_1":"A","seg_2":"B","tw_postscript":"C"}` {
			t.Fatalf("unexpected extracted json: %q", got)
		}
	})

	t.Run("unclosed think tag fallback still extracts json", func(t *testing.T) {
		raw := "<think>忘了闭合思考标签\n{\"seg_1\":\"X\",\"seg_2\":\"Y\",\"tw_postscript\":\"Z\"}"
		got, err := ValidateStructuredOutput(raw, rf)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != `{"seg_1":"X","seg_2":"Y","tw_postscript":"Z"}` {
			t.Fatalf("unexpected extracted json: %q", got)
		}
	})

	t.Run("schema violation reports schema bad not json bad", func(t *testing.T) {
		raw := "说明：\n{\"seg_1\":\"缺字段\"}"
		_, err := ValidateStructuredOutput(raw, rf)
		if err == nil {
			t.Fatal("expected schema error")
		}
		pe, ok := err.(*ProtoError)
		if !ok || pe.Code != "ROBIN_STRUCTURED_SCHEMA_BAD" {
			t.Fatalf("expected ROBIN_STRUCTURED_SCHEMA_BAD, got %v", err)
		}
	})

	t.Run("pure chinese prose without json still errors cleanly", func(t *testing.T) {
		_, err := ValidateStructuredOutput("抱歉，我无法按要求输出内容。", rf)
		if err == nil {
			t.Fatal("expected error on pure prose")
		}
	})
}

func TestUpstreamBuiltInPromptInstructionsPreserved(t *testing.T) {
	rf := makeStagedManuscriptRF(t)
	if got := BuildStructuredInstruction(rf); !strings.Contains(got, "## Required JSON Schema Output (staged_manuscript_6)") {
		t.Fatalf("expected original BuildStructuredInstruction preserved, got %q", got)
	}
	if got := BuildToolInstruction(nil); !strings.Contains(got, "External tool execution is disabled for this turn") {
		t.Fatalf("expected original BuildToolInstruction(nil) preserved, got %q", got)
	}
}
