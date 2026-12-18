package toolproto

import (
	"encoding/json"
	"regexp"
	"strings"
)

// ResponseFormat defines structured JSON output requirements for a turn.
type ResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *JSONSchemaSpec `json:"json_schema,omitempty"`
}

// JSONSchemaSpec describes a named JSON Schema target for structured output validation.
type JSONSchemaSpec struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema"`
	Strict      *bool          `json:"strict,omitempty"`
}

// NormalizeResponseFormat parses Chat response_format or Responses text.format into ResponseFormat.
func NormalizeResponseFormat(raw map[string]any) (*ResponseFormat, error) {
	if raw == nil {
		return nil, nil
	}
	tStr, _ := raw["type"].(string)
	switch tStr {
	case "text":
		return nil, nil
	case "json_object":
		return &ResponseFormat{Type: "json_object"}, nil
	case "json_schema":
		specMap := raw
		if nested, ok := raw["json_schema"].(map[string]any); ok {
			specMap = nested
		}
		name, _ := specMap["name"].(string)
		if !toolNameRE.MatchString(name) {
			return nil, newProtoErr("ROBIN_FORMAT_INVALID", 400, "invalid json_schema name")
		}
		schema, ok := specMap["schema"].(map[string]any)
		if !ok {
			return nil, newProtoErr("ROBIN_FORMAT_INVALID", 400, "json_schema.schema must be an object")
		}
		desc, _ := specMap["description"].(string)
		var strictPtr *bool
		if s, ok := specMap["strict"].(bool); ok {
			strictPtr = &s
		}
		return &ResponseFormat{
			Type: "json_schema",
			JSONSchema: &JSONSchemaSpec{
				Name:        name,
				Description: desc,
				Schema:      schema,
				Strict:      strictPtr,
			},
		}, nil
	default:
		return nil, newProtoErr("ROBIN_FORMAT_INVALID", 400, "unsupported response_format type")
	}
}

// BuildStructuredInstruction builds JSON-only response instructions for structured output turns.
func BuildStructuredInstruction(rf *ResponseFormat) string {
	if rf == nil {
		return ""
	}
	if rf.Type == "json_object" {
		return strings.Join([]string{
			"## Required JSON Output (json_object)",
			"Return a single raw UTF-8 JSON object as your final response whenever you are not invoking a ```tool_call block.",
			"Omit commentary, prefixes, suffixes, and Markdown code fences.",
		}, "\n")
	}
	if rf.Type == "json_schema" && rf.JSONSchema != nil {
		schemaBytes, _ := json.Marshal(rf.JSONSchema.Schema)
		lines := []string{
			"## Required JSON Schema Output (" + rf.JSONSchema.Name + ")",
		}
		if rf.JSONSchema.Description != "" {
			lines = append(lines, "Purpose: "+rf.JSONSchema.Description)
		}
		lines = append(lines,
			"Return solely one raw UTF-8 JSON value satisfying the schema below whenever you are not invoking a ```tool_call block (no extra prose or Markdown fences):",
			string(schemaBytes),
		)
		return strings.Join(lines, "\n")
	}
	return ""
}

func unwrapSingleJSONCodeBlock(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") || !strings.HasSuffix(trimmed, "```") {
		return trimmed
	}
	nl := strings.IndexByte(trimmed, '\n')
	if nl < 0 {
		return trimmed
	}
	hdr := strings.ToLower(strings.TrimSpace(strings.TrimSuffix(trimmed[3:nl], "\r")))
	if hdr != "" && hdr != "json" && hdr != "jsonc" {
		return trimmed
	}
	inner := trimmed[nl+1 : len(trimmed)-3]
	return strings.TrimSpace(inner)
}

var reasoningBlockRE = regexp.MustCompile(`(?is)<(think|thought|thinking|reasoning|antthinking)(?:\s[^>]*)?>[\s\S]*?</(?:think|thought|thinking|reasoning|antthinking)>`)

// ValidateStructuredOutput verifies assistant output against rf and returns valid RFC 8259 JSON
// while preserving original key ordering, formatting, and content inside fields (no json.Marshal re-encoding).
//
// Resolution order (zero retries):
//  1. Exact unwrapped output (strict parse -> minimal in-place lexical repair for raw string newlines/trailing commas).
//  2. Fenced code blocks outside <think>/reasoning tags (last schema-valid match wins).
//  3. Balanced top-level JSON spans outside <think>/reasoning tags (last schema-valid match wins).
//  4. Fallback to fenced/balanced extraction over full text if reasoning tags were unclosed.
func ValidateStructuredOutput(content string, rf *ResponseFormat) (string, error) {
	if rf == nil {
		return content, nil
	}

	// Pass 1: Direct whole-output / single-fence fast path (untouched if already valid, minimal lexical repair otherwise).
	direct := unwrapSingleJSONCodeBlock(content)
	if clean, err := validateStructuredCandidate(direct, rf); err == nil {
		return clean, nil
	} else {
		bestErr := err

		// Pass 2: Extract from text outside closed reasoning blocks first so draft JSON inside <think> is ignored.
		outsideThink := reasoningBlockRE.ReplaceAllString(content, "\n")
		if clean, schemaErr, ok := extractStructuredFromText(outsideThink, rf); ok {
			return clean, nil
		} else if schemaErr != nil {
			bestErr = schemaErr
		}

		// Pass 3: Fallback across full text when reasoning tags were present (e.g. unclosed <think>).
		if outsideThink != content {
			if clean, schemaErr, ok := extractStructuredFromText(content, rf); ok {
				return clean, nil
			} else if schemaErr != nil {
				bestErr = schemaErr
			}
		}

		return "", bestErr
	}
}

func validateStructuredCandidate(raw string, rf *ResponseFormat) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", newProtoErr("ROBIN_STRUCTURED_JSON_BAD", 502, "empty structured output")
	}
	parsed, cleanJSON, err := ParseAndRepairBoundedJSON(trimmed, 502)
	if err != nil {
		return "", newProtoErr("ROBIN_STRUCTURED_JSON_BAD", 502, err.Error())
	}
	if rf.Type == "json_object" {
		if _, ok := parsed.(map[string]any); !ok {
			return "", newProtoErr("ROBIN_STRUCTURED_SCHEMA_BAD", 502, "expected JSON object")
		}
		return cleanJSON, nil
	}
	if rf.Type == "json_schema" && rf.JSONSchema != nil {
		if err := ValidateValueAgainstSchema(parsed, rf.JSONSchema.Schema, 0); err != nil {
			return "", newProtoErr("ROBIN_STRUCTURED_SCHEMA_BAD", 502, err.Error())
		}
		return cleanJSON, nil
	}
	return cleanJSON, nil
}

func extractStructuredFromText(text string, rf *ResponseFormat) (string, error, bool) {
	var bestSchemaErr error

	// 1. Scan Markdown fenced code blocks (json/jsonc/unlabeled), preferring the last valid block.
	fenced := collectStructuredFencedBlocks(text)
	for i := len(fenced) - 1; i >= 0; i-- {
		clean, err := validateStructuredCandidate(fenced[i], rf)
		if err == nil {
			return clean, nil, true
		}
		if pe, ok := err.(*ProtoError); ok && pe.Code == "ROBIN_STRUCTURED_SCHEMA_BAD" && bestSchemaErr == nil {
			bestSchemaErr = err
		}
	}

	// 2. Scan balanced JSON spans ({...}, and [...] if schema allows non-object root), preferring the last valid match.
	allowArray := structuredAllowsArray(rf)
	spans := collectBalancedJSONSpans(text, allowArray)
	for i := len(spans) - 1; i >= 0; i-- {
		clean, err := validateStructuredCandidate(spans[i], rf)
		if err == nil {
			return clean, nil, true
		}
		if pe, ok := err.(*ProtoError); ok && pe.Code == "ROBIN_STRUCTURED_SCHEMA_BAD" && bestSchemaErr == nil {
			bestSchemaErr = err
		}
	}

	return "", bestSchemaErr, false
}

func structuredAllowsArray(rf *ResponseFormat) bool {
	if rf == nil || rf.Type == "json_object" {
		return false
	}
	if rf.JSONSchema == nil || rf.JSONSchema.Schema == nil {
		return true
	}
	rawType, hasType := rf.JSONSchema.Schema["type"]
	if !hasType {
		return true
	}
	switch t := rawType.(type) {
	case string:
		return t == "array"
	case []any:
		for _, item := range t {
			if s, _ := item.(string); s == "array" {
				return true
			}
		}
		return false
	default:
		return true
	}
}

func collectStructuredFencedBlocks(text string) []string {
	var blocks []string
	pos := 0
	for pos < len(text) {
		nl := strings.IndexByte(text[pos:], '\n')
		var line string
		if nl < 0 {
			line = text[pos:]
			pos = len(text)
		} else {
			line = text[pos : pos+nl+1]
			pos += nl + 1
		}
		trimmed := strings.TrimLeft(strings.TrimRight(line, "\r\n"), " \t")
		if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
			continue
		}
		marker := trimmed[0]
		width := 0
		for width < len(trimmed) && trimmed[width] == marker {
			width++
		}
		if width < 3 {
			continue
		}
		info := strings.ToLower(strings.TrimSpace(trimmed[width:]))
		if marker == '`' && strings.IndexByte(trimmed[width:], '`') >= 0 {
			continue
		}
		bodyStart := pos
		bodyEnd := -1
		for pos < len(text) {
			curStart := pos
			cnl := strings.IndexByte(text[pos:], '\n')
			var cline string
			if cnl < 0 {
				cline = text[pos:]
				pos = len(text)
			} else {
				cline = text[pos : pos+cnl+1]
				pos += cnl + 1
			}
			ct := strings.TrimSpace(cline)
			if len(ct) >= width {
				allMarker := true
				for k := 0; k < len(ct); k++ {
					if ct[k] != marker {
						allMarker = false
						break
					}
				}
				if allMarker {
					bodyEnd = curStart
					break
				}
			}
		}
		if bodyEnd < 0 {
			bodyEnd = len(text)
		}
		if info == "" || info == "json" || info == "jsonc" {
			if body := strings.TrimSpace(text[bodyStart:bodyEnd]); body != "" {
				blocks = append(blocks, body)
			}
		}
	}
	return blocks
}

func collectBalancedJSONSpans(text string, allowArray bool) []string {
	var spans []string
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if ch != '{' && (!allowArray || ch != '[') {
			continue
		}
		end := findBalancedJSONEnd(text, i)
		if end <= i {
			continue
		}
		cand := text[i:end]
		// Only skip over the interior when this span itself is valid (or repairable) JSON;
		// otherwise keep scanning inside in case stray braces in prose wrapped a real JSON block.
		if _, _, err := ParseAndRepairBoundedJSON(cand, 502); err == nil {
			spans = append(spans, cand)
			i = end - 1
		}
	}
	return spans
}
