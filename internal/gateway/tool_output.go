package gateway

import (
	"encoding/base64"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
)

const maxToolTextBytes = 256 << 10

// extractToolOutput 解析工具输出与内联纯文本附件（仅允许 UTF-8 text/plain、text/markdown、text/csv、application/json，
// 上限 256 KiB，拒绝二进制数据与任意外部文件引用/URL/本地路径）。
func extractToolOutput(raw any, remaining int) (string, []*media.ImageInput, error) {
	invalid := func(i int, msg string) *toolproto.ProtoError {
		return &toolproto.ProtoError{Code: "ROBIN_TOOL_OUTPUT_INVALID", Status: 400, Message: fmt.Sprintf("content part %d: %s", i, msg)}
	}
	if raw == nil {
		return "", nil, nil
	}
	if _, ok := raw.(string); ok {
		return extractBasicParts(raw, true, remaining)
	}
	parts, ok := raw.([]any)
	if !ok {
		return extractBasicParts(raw, true, remaining)
	}
	if len(parts) == 0 {
		return "", nil, nil
	}
	normalized := make([]any, 0, len(parts))
	budget := maxToolTextBytes
	for i, part := range parts {
		m, _ := part.(map[string]any)
		switch m["type"] {
		case "text", "input_text", "output_text":
			if _, ok := m["text"].(string); !ok {
				return "", nil, invalid(i, "missing text")
			}
		case "image_url", "input_image":
			// Standard image count, MIME and URL checks run below.
		case "input_file", "file":
			if m["type"] == "file" {
				m, _ = m["file"].(map[string]any)
			}
			data, _ := m["file_data"].(string)
			header, encoded, found := strings.Cut(data, ",")
			if !found || !supportedTextFile(header) {
				return "", nil, invalid(i, "expected inline base64 UTF-8 text/plain, text/csv, text/markdown or application/json; file references and binary files are unsupported")
			}
			if len(encoded) > base64.StdEncoding.EncodedLen(budget) {
				return "", nil, &toolproto.ProtoError{Status: 413, Code: "ROBIN_TOOL_FILE_OVERFLOW", Message: "page text files into chunks of at most 256 KiB per result"}
			}
			decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
			if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) || strings.ContainsRune(string(decoded), 0) {
				return "", nil, invalid(i, "invalid base64 or UTF-8 file content")
			}
			budget -= len(decoded)
			if budget < 0 {
				return "", nil, &toolproto.ProtoError{Status: 413, Code: "ROBIN_TOOL_FILE_OVERFLOW", Message: "inline text exceeds 256 KiB per result"}
			}
			part = map[string]any{"type": "input_text", "text": fmt.Sprintf("[Attached text file at part %d]\n%s", i, decoded)}
		default:
			return "", nil, invalid(i, "unsupported content block")
		}
		normalized = append(normalized, part)
	}
	return extractBasicParts(normalized, true, remaining)
}

func supportedTextFile(header string) bool {
	mime, ok := strings.CutSuffix(strings.ToLower(strings.TrimSpace(header)), ";base64")
	if !ok {
		return false
	}
	// 兼容带 charset=utf-8 参数的 MIME 头
	mime = strings.TrimSpace(strings.Split(mime, ";")[0])
	switch mime {
	case "data:text/plain", "data:text/markdown", "data:text/csv", "data:application/json":
		return true
	}
	return false
}
