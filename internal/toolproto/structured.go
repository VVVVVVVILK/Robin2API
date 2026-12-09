package toolproto

import (
	"encoding/json"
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
	hdr := strings.TrimSuffix(trimmed[3:nl], "\r")
	if hdr != "" && hdr != "json" {
		return trimmed
	}
	inner := trimmed[nl+1 : len(trimmed)-3]
	if !strings.HasSuffix(inner, "\n") {
		return trimmed
	}
	return strings.TrimSpace(inner)
}

// ValidateStructuredOutput verifies assistant output against rf and returns clean canonical JSON text.
func ValidateStructuredOutput(content string, rf *ResponseFormat) (string, error) {
	if rf == nil {
		return content, nil
	}
	candidate := unwrapSingleJSONCodeBlock(content)
	parsed, err := ParseBoundedJSON(candidate, 502)
	if err != nil {
		return "", newProtoErr("ROBIN_STRUCTURED_JSON_BAD", 502, err.Error())
	}
	if rf.Type == "json_object" {
		if _, ok := parsed.(map[string]any); !ok {
			return "", newProtoErr("ROBIN_STRUCTURED_SCHEMA_BAD", 502, "expected JSON object")
		}
		return candidate, nil
	}
	if rf.Type == "json_schema" && rf.JSONSchema != nil {
		if err := ValidateValueAgainstSchema(parsed, rf.JSONSchema.Schema, 0); err != nil {
			return "", newProtoErr("ROBIN_STRUCTURED_SCHEMA_BAD", 502, err.Error())
		}
		return candidate, nil
	}
	return candidate, nil
}
