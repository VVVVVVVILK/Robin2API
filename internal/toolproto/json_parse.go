package toolproto

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"unicode/utf8"
)

const (
	MaxToolBytes = 320 * 1024
	MaxToolNodes = 5000
	MaxToolDepth = 20
	MaxToolCalls = 40
	MaxTools     = 256
)

// ProtoError represents a structured protocol validation error with HTTP status and reason.
type ProtoError struct {
	Code    string
	Status  int
	Param   string
	Reason  string
	Message string
}

func (e *ProtoError) Error() string {
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	if e.Reason != "" {
		return e.Code + " (" + e.Reason + ")"
	}
	return e.Code
}

func newProtoErr(code string, status int, reason string) *ProtoError {
	return &ProtoError{Code: code, Status: status, Reason: reason}
}

// ParseBoundedJSON decodes a single RFC 8259 JSON value using Go's stdlib json.Decoder
// token stream, enforcing UTF-8 validity, byte/depth/node limits, unique object keys,
// finite numbers, and absence of trailing tokens.
func ParseBoundedJSON(input string, errStatus int) (any, error) {
	if errStatus == 0 {
		errStatus = 400
	}
	if len(input) > MaxToolBytes {
		return nil, newProtoErr("ROBIN_JSON_TOO_LARGE", errStatus, "byte_cap_exceeded")
	}
	if !utf8.ValidString(input) {
		return nil, newProtoErr("ROBIN_JSON_BAD_UTF8", errStatus, "invalid_utf8")
	}

	dec := json.NewDecoder(strings.NewReader(input))
	walker := &tokenWalker{
		dec:    dec,
		status: errStatus,
	}
	val, err := walker.decodeNext(0)
	if err != nil {
		return nil, err
	}
	// Reject any trailing tokens or second root value.
	if _, trailingErr := dec.Token(); trailingErr != io.EOF {
		return nil, newProtoErr("ROBIN_JSON_TRAILING_DATA", errStatus, "unexpected_trailing_tokens")
	}
	return val, nil
}

// ParseBoundedJSONLenient 先按严格 RFC 8259 解析 JSON；若因字符串内未转义控制字符或对象/数组尾随逗号失败，
// 自动就地修复后再用 ParseBoundedJSON 严格校验边界与结构。
func ParseBoundedJSONLenient(input string, errStatus int) (any, error) {
	val, _, err := ParseAndRepairBoundedJSON(input, errStatus)
	return val, err
}

// ParseAndRepairBoundedJSON 按严格 RFC 8259 解析 JSON；若本身合法则原样返回 input（零改写），
// 若仅因字符串内非法反斜杠转义、未转义控制字符或尾随逗号失败，则做最小化就地词法修复并返回保留原始键序与文本结构的合法 JSON。
func ParseAndRepairBoundedJSON(input string, errStatus int) (any, string, error) {
	val, err := ParseBoundedJSON(input, errStatus)
	if err == nil {
		return val, input, nil
	}
	// Escape invalid backslashes BEFORE raw controls so a stray '\' before a raw
	// newline byte (0x0a) does not prevent escapeRawControlsInJSONStrings from escaping it.
	repaired0, changed0 := escapeInvalidBackslashesInJSONStrings(input)
	repaired1, changed1 := escapeRawControlsInJSONStrings(repaired0)
	repaired2, changed2 := stripTrailingCommasInJSON(repaired1)
	if !changed0 && !changed1 && !changed2 {
		return nil, "", err
	}
	val2, err2 := ParseBoundedJSON(repaired2, errStatus)
	if err2 != nil {
		return nil, "", err2
	}
	return val2, repaired2, nil
}

func isHexByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func escapeInvalidBackslashesInJSONStrings(s string) (string, bool) {
	if len(s) > MaxToolBytes {
		return s, false
	}
	var sb strings.Builder
	sb.Grow(len(s) + 32)
	inString := false
	changed := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			sb.WriteByte(ch)
			if ch == '"' {
				inString = true
			}
			continue
		}
		if ch == '"' {
			inString = false
			sb.WriteByte(ch)
			continue
		}
		if ch == '\\' {
			if i+1 >= len(s) {
				sb.WriteString(`\\`)
				changed = true
				continue
			}
			next := s[i+1]
			switch next {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				sb.WriteByte('\\')
				sb.WriteByte(next)
				i++
			case 'u':
				if i+5 < len(s) && isHexByte(s[i+2]) && isHexByte(s[i+3]) && isHexByte(s[i+4]) && isHexByte(s[i+5]) {
					sb.WriteString(s[i : i+6])
					i += 5
				} else {
					sb.WriteString(`\\`)
					changed = true
				}
			default:
				sb.WriteString(`\\`)
				changed = true
			}
			continue
		}
		sb.WriteByte(ch)
	}
	if !changed {
		return s, false
	}
	return sb.String(), true
}

func stripTrailingCommasInJSON(s string) (string, bool) {
	if len(s) > MaxToolBytes {
		return s, false
	}
	var sb strings.Builder
	sb.Grow(len(s))
	inString := false
	escaped := false
	changed := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			sb.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		if ch == '"' {
			inString = true
			sb.WriteByte(ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\r' || s[j] == '\n') {
				j++
			}
			if j < len(s) && (s[j] == '}' || s[j] == ']') {
				changed = true
				continue
			}
		}
		sb.WriteByte(ch)
	}
	if !changed {
		return s, false
	}
	return sb.String(), true
}

func escapeRawControlsInJSONStrings(s string) (string, bool) {
	if len(s) > MaxToolBytes {
		return s, false
	}
	var sb strings.Builder
	sb.Grow(len(s) + 32)
	inString := false
	escaped := false
	changed := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !inString {
			if ch == '"' {
				inString = true
			}
			sb.WriteByte(ch)
			continue
		}
		if escaped {
			escaped = false
			sb.WriteByte(ch)
			continue
		}
		if ch == '\\' {
			escaped = true
			sb.WriteByte(ch)
			continue
		}
		if ch == '"' {
			inString = false
			sb.WriteByte(ch)
			continue
		}
		switch ch {
		case '\n':
			sb.WriteString(`\n`)
			changed = true
		case '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			sb.WriteString(`\n`)
			changed = true
		case '\t':
			sb.WriteString(`\t`)
			changed = true
		default:
			if ch < 0x20 {
				fmt.Fprintf(&sb, `\u%04x`, ch)
				changed = true
			} else {
				sb.WriteByte(ch)
			}
		}
	}
	if !changed {
		return s, false
	}
	return sb.String(), true
}

type tokenWalker struct {
	dec       *json.Decoder
	status    int
	nodeCount int
}

func (w *tokenWalker) bumpNode(depth int) error {
	w.nodeCount++
	if w.nodeCount > MaxToolNodes {
		return newProtoErr("ROBIN_JSON_NODE_LIMIT", w.status, "node_cap_exceeded")
	}
	if depth > MaxToolDepth {
		return newProtoErr("ROBIN_JSON_DEPTH_EXCEEDED", w.status, "depth_cap_exceeded")
	}
	return nil
}

func (w *tokenWalker) decodeNext(depth int) (any, error) {
	if err := w.bumpNode(depth); err != nil {
		return nil, err
	}
	tok, err := w.dec.Token()
	if err != nil {
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, err.Error())
	}
	return w.expandToken(tok, depth)
}

func (w *tokenWalker) expandToken(tok json.Token, depth int) (any, error) {
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			return w.decodeObject(depth)
		case '[':
			return w.decodeArray(depth)
		default:
			return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, "unexpected_closing_delimiter")
		}
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return nil, newProtoErr("ROBIN_JSON_BAD_NUMBER", w.status, "nonfinite_float")
		}
		return t, nil
	case string:
		if !utf8.ValidString(t) {
			return nil, newProtoErr("ROBIN_JSON_BAD_UTF8", w.status, "invalid_string_utf8")
		}
		return t, nil
	case bool, nil:
		return t, nil
	default:
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, "unsupported_token")
	}
}

func (w *tokenWalker) decodeObject(depth int) (map[string]any, error) {
	obj := make(map[string]any)
	for w.dec.More() {
		keyTok, err := w.dec.Token()
		if err != nil {
			return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, err.Error())
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, "object_key_not_string")
		}
		if _, exists := obj[key]; exists {
			return nil, newProtoErr("ROBIN_JSON_DUP_KEY", w.status, "duplicate_object_key")
		}
		val, err := w.decodeNext(depth + 1)
		if err != nil {
			return nil, err
		}
		obj[key] = val
	}
	closeTok, err := w.dec.Token()
	if err != nil {
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, err.Error())
	}
	if d, ok := closeTok.(json.Delim); !ok || d != '}' {
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, "unclosed_object")
	}
	return obj, nil
}

func (w *tokenWalker) decodeArray(depth int) ([]any, error) {
	items := []any{}
	for w.dec.More() {
		val, err := w.decodeNext(depth + 1)
		if err != nil {
			return nil, err
		}
		items = append(items, val)
	}
	closeTok, err := w.dec.Token()
	if err != nil {
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, err.Error())
	}
	if d, ok := closeTok.(json.Delim); !ok || d != ']' {
		return nil, newProtoErr("ROBIN_JSON_MALFORMED", w.status, "unclosed_array")
	}
	return items, nil
}

// CanonicalJSON serializes an arbitrary decoded JSON value with sorted object keys.
func CanonicalJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}
