package engine

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vilk/robin2api/internal/toolproto"
)

type textIdleTier int

const (
	idleTierNatural textIdleTier = iota
	idleTierMidSentence
	idleTierUnclosed
)

var trackedBlockTags = map[string]struct{}{
	// 思考与工具调用标签
	"think":       {},
	"thought":     {},
	"thinking":    {},
	"reasoning":   {},
	"antthinking": {},
	"tool_call":   {},
	// SillyTavern / 预设 / 状态栏常见结构化块标签
	"game":           {},
	"game_content":   {},
	"content":        {},
	"status":         {},
	"status_bar":     {},
	"statusbar":      {},
	"updatevariable": {},
	"variables":      {},
	"mvu":            {},
	"summary":        {},
	"memory":         {},
	"plot":           {},
	"narrative":      {},
	"story":          {},
	"options":        {},
	"choices":        {},
	"scene":          {},
	"state":          {},
	"details":        {},
	"div":            {},
	"section":        {},
	"table":          {},
	"style":          {},
	"script":         {},
}

var voidHTMLTags = map[string]struct{}{
	"area": {}, "base": {}, "br": {}, "col": {}, "embed": {},
	"hr": {}, "img": {}, "input": {}, "link": {}, "meta": {},
	"param": {}, "source": {}, "track": {}, "wbr": {},
}

// classifyTextIdleTier inspects streamed text so idle termination cuts stalled
// completed responses quickly while preserving longer grace windows when the
// model is mid-sentence or inside an unclosed block/tag/JSON structure.
func classifyTextIdleTier(text string, rf *toolproto.ResponseFormat, mustEmitToolCall bool, hasToolCall bool) textIdleTier {
	if mustEmitToolCall && !hasToolCall {
		return idleTierUnclosed
	}
	if rf != nil {
		if _, err := toolproto.ValidateStructuredOutput(text, rf); err != nil {
			return idleTierUnclosed
		}
		return idleTierNatural
	}
	inFence, outsideFences := scanFencedBlocks(text)
	if inFence {
		return idleTierUnclosed
	}
	if hasUnclosedTrackedTag(outsideFences) {
		return idleTierUnclosed
	}
	if endsNaturally(text) {
		return idleTierNatural
	}
	return idleTierMidSentence
}

func textIdleDurationForTier(base time.Duration, tier textIdleTier, capForProd bool) time.Duration {
	if base <= 0 {
		return 0
	}
	switch tier {
	case idleTierUnclosed:
		d := base * 10 / 3
		if capForProd && base < 90*time.Second && d > 90*time.Second {
			d = 90 * time.Second
		}
		if d < base {
			d = base
		}
		return d
	case idleTierMidSentence:
		d := base * 5 / 3
		if capForProd && base < 60*time.Second && d > 60*time.Second {
			d = 60 * time.Second
		}
		if d < base {
			d = base
		}
		return d
	default:
		return base
	}
}

// scanFencedBlocks checks CommonMark-style fenced code blocks (``` or ~~~) and
// returns whether a fence remains open at EOF plus all text outside code fences.
func scanFencedBlocks(text string) (inFence bool, outside string) {
	var out strings.Builder
	out.Grow(len(text))

	var fenceChar byte
	fenceLen := 0

	lines := strings.Split(text, "\n")
	for i, rawLine := range lines {
		line := strings.TrimSuffix(rawLine, "\r")
		trimmed := trimLeadingSpacesUpTo3(line)
		if !inFence {
			if ch, n, ok := parseFenceOpener(trimmed); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			out.WriteString(line)
			if i+1 < len(lines) {
				out.WriteByte('\n')
			}
		} else {
			if isFenceCloser(trimmed, fenceChar, fenceLen) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
		}
	}
	return inFence, out.String()
}

func trimLeadingSpacesUpTo3(s string) string {
	n := 0
	for n < 3 && n < len(s) && s[n] == ' ' {
		n++
	}
	return s[n:]
}

func parseFenceOpener(s string) (byte, int, bool) {
	if len(s) < 3 {
		return 0, 0, false
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	rest := s[n:]
	// CommonMark: backtick info strings cannot contain backticks (prevents inline ```code``` false positives).
	if ch == '`' && strings.IndexByte(rest, '`') >= 0 {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceCloser(s string, fenceChar byte, fenceLen int) bool {
	if len(s) < fenceLen || s[0] != fenceChar {
		return false
	}
	n := 0
	for n < len(s) && s[n] == fenceChar {
		n++
	}
	if n < fenceLen {
		return false
	}
	return strings.Trim(s[n:], " \t") == ""
}

func hasUnclosedTrackedTag(s string) bool {
	depths := make(map[string]int, len(trackedBlockTags))
	for i := 0; i < len(s); i++ {
		// Skip single-line inline backtick spans like `<think>` so documentation references don't false-trigger.
		if s[i] == '`' {
			runLen := 0
			for i+runLen < len(s) && s[i+runLen] == '`' {
				runLen++
			}
			delim := s[i : i+runLen]
			rest := s[i+runLen:]
			lineEnd := strings.IndexByte(rest, '\n')
			searchSpan := rest
			if lineEnd >= 0 {
				searchSpan = rest[:lineEnd]
			}
			if closeIdx := strings.Index(searchSpan, delim); closeIdx >= 0 {
				i += runLen + closeIdx + runLen - 1
				continue
			}
			i += runLen - 1
			continue
		}
		if s[i] != '<' {
			continue
		}
		tagStart := i
		end := strings.IndexByte(s[i+1:], '>')
		if end < 0 {
			// Check for a partial opening tag at the very tail like "<think"
			tail := strings.ToLower(strings.TrimSpace(s[i+1:]))
			for tag := range trackedBlockTags {
				if tail == tag || strings.HasPrefix(tail, tag+" ") {
					return true
				}
			}
			break
		}
		raw := strings.TrimSpace(s[i+1 : i+1+end])
		tagEnd := i + end + 1
		i = tagEnd
		if raw == "" || raw[0] == '!' || raw[0] == '?' {
			continue
		}
		closing := false
		if raw[0] == '/' {
			closing = true
			raw = strings.TrimSpace(raw[1:])
		}
		selfClosing := false
		if strings.HasSuffix(raw, "/") {
			selfClosing = true
			raw = strings.TrimSpace(raw[:len(raw)-1])
		}
		nameEnd := 0
		for nameEnd < len(raw) && !unicode.IsSpace(rune(raw[nameEnd])) {
			nameEnd++
		}
		name := strings.ToLower(raw[:nameEnd])
		if !isValidBlockTagName(name) || isVoidHTMLTag(name) {
			continue
		}
		if selfClosing {
			continue
		}
		if closing {
			if strings.TrimSpace(raw[nameEnd:]) != "" {
				continue
			}
			if depths[name] > 0 {
				depths[name]--
			}
			continue
		}
		// 已知块标签无论行内/独立成行均追踪；未知自定义标签仅在独立成行作为块起始时追踪（避免误伤行内占位符如 <url>）。
		if isTrackedBlockTag(name) || isStandaloneLineSpan(s, tagStart, tagEnd+1) {
			depths[name]++
		}
	}
	for _, d := range depths {
		if d > 0 {
			return true
		}
	}
	return false
}

func isTrackedBlockTag(name string) bool {
	_, ok := trackedBlockTags[name]
	return ok
}

func isVoidHTMLTag(name string) bool {
	_, ok := voidHTMLTags[name]
	return ok
}

func isValidBlockTagName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit && c != '_' && c != '-' && c != ':' {
			return false
		}
	}
	return true
}

func isStandaloneLineSpan(s string, start, end int) bool {
	lineStart := strings.LastIndexByte(s[:start], '\n')
	if lineStart < 0 {
		lineStart = 0
	} else {
		lineStart++
	}
	if strings.TrimSpace(s[lineStart:start]) != "" {
		return false
	}
	lineEnd := strings.IndexByte(s[end:], '\n')
	if lineEnd < 0 {
		return strings.TrimSpace(s[end:]) == ""
	}
	return strings.TrimSpace(s[end:end+lineEnd]) == ""
}

func endsNaturally(text string) bool {
	trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
	if trimmed == "" {
		return false
	}
	lastLine := trimmed
	if nl := strings.LastIndexByte(trimmed, '\n'); nl >= 0 {
		lastLine = strings.TrimSpace(trimmed[nl+1:])
	} else {
		lastLine = strings.TrimSpace(trimmed)
	}
	if isBareListMarker(lastLine) {
		return false
	}

	r, _ := utf8.DecodeLastRuneInString(trimmed)
	switch r {
	case '。', '！', '？', '!', '?', '.', '…', '”', '’', '"', '\'',
		'」', '』', '】', '）', ')', ']', '}', '>', '`', '~', '*', '—', ';', '；':
		return true
	default:
		return false
	}
}

func isBareListMarker(line string) bool {
	if line == "" {
		return false
	}
	if line == "-" || line == "*" || line == "+" || line == "•" || line == "**" {
		return true
	}
	// Bare ordered list marker like "1." or "12)" with no item text yet.
	last := line[len(line)-1]
	if (last == '.' || last == ')') && len(line) >= 2 {
		allDigits := true
		for i := 0; i < len(line)-1; i++ {
			if line[i] < '0' || line[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}
