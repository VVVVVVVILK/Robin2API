package toolproto

import (
	"testing"
)

func TestParseAndRepairInvalidBackslashes(t *testing.T) {
	t.Run("valid JSON zero mutation", func(t *testing.T) {
		valid := `{"a":"\\v","b":"\n\t\"\/","c":"\u0041","d":"end\\"}`
		val, repaired, err := ParseAndRepairBoundedJSON(valid, 400)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repaired != valid {
			t.Fatalf("expected zero mutation, got %q vs %q", repaired, valid)
		}
		m := val.(map[string]any)
		if m["a"] != `\v` || m["c"] != "A" || m["d"] != `end\` {
			t.Fatalf("unexpected parsed map: %+v", m)
		}
	})

	t.Run("windows path invalid escapes", func(t *testing.T) {
		raw := `{"path":"C:\Users\demo\v1\app.go"}`
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		got := val.(map[string]any)["path"].(string)
		want := `C:\Users\demo\v1\app.go`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("invalid unicode escapes", func(t *testing.T) {
		raw := `{"p":"C:\users\demo","bad":"\u123g"}`
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		m := val.(map[string]any)
		if m["p"] != `C:\users\demo` || m["bad"] != `\u123g` {
			t.Fatalf("unexpected map: %+v", m)
		}
	})

	t.Run("regex and shell escapes", func(t *testing.T) {
		raw := `{"cmd":"grep '\s+\d+\$' a\.txt"}`
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		got := val.(map[string]any)["cmd"].(string)
		want := `grep '\s+\d+\$' a\.txt`
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("stray backslash before raw newline", func(t *testing.T) {
		raw := "{\"s\":\"line1\\\nline2\"}"
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		got := val.(map[string]any)["s"].(string)
		want := "line1\\\nline2"
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("combined invalid backslash raw newline and trailing comma", func(t *testing.T) {
		raw := "{\"path\":\"C:\\Users\\demo\\v1\",\"note\":\"a\nb\",}"
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		m := val.(map[string]any)
		if m["path"] != `C:\Users\demo\v1` || m["note"] != "a\nb" {
			t.Fatalf("unexpected map: %+v", m)
		}
	})

	t.Run("escaped backslash before closing quote", func(t *testing.T) {
		raw := `{"a":"foo\\","b":"C:\v1"}`
		val, _, err := ParseAndRepairBoundedJSON(raw, 400)
		if err != nil {
			t.Fatalf("expected repair success, got %v", err)
		}
		m := val.(map[string]any)
		if m["a"] != `foo\` || m["b"] != `C:\v1` {
			t.Fatalf("unexpected map: %+v", m)
		}
	})

	t.Run("splitter handles windows path in tool_call fence", func(t *testing.T) {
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
		sp := NewSplitter(pol, func() string { return "call_winpath_test" })
		input := "```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"C:\\Users\\demo\\v1\\app.go\"}}\n```\n"
		evs, err := sp.Push(input)
		if err != nil {
			t.Fatalf("Push failed: %v", err)
		}
		fin, err := sp.Flush(false)
		if err != nil {
			t.Fatalf("Flush failed: %v", err)
		}
		evs = append(evs, fin...)
		var found *ParsedToolCall
		for _, e := range evs {
			if e.Type == "call" && e.Call != nil {
				found = e.Call
			}
		}
		if found == nil {
			t.Fatalf("expected call event, got %+v", evs)
		}
		argsVal, err := ParseBoundedJSON(found.Function.Arguments, 400)
		if err != nil {
			t.Fatalf("re-serialized args invalid: %v", err)
		}
		if got := argsVal.(map[string]any)["path"].(string); got != `C:\Users\demo\v1\app.go` {
			t.Fatalf("got path %q", got)
		}
	})
}
