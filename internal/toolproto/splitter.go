package toolproto

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
)

const (
	resultEnvelopeTag = "[Caller tool result]"
	xmlToolCallTag    = "<tool_call>"
	maxStreamBytes    = 8 * 1024 * 1024
)

var urlHoldPrefixes = []string{
	"https://", "http://", "www.",
	"[https://", "[http://", "[www.",
}

// ParsedToolCall represents a validated tool invocation extracted from streamed text.
type ParsedToolCall struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function ParsedFunction `json:"function"`
}

// ParsedFunction carries the declared tool name and serialized JSON arguments.
type ParsedFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// SplitEvent is a discrete text chunk or validated tool call yielded by Splitter.
type SplitEvent struct {
	Type string // "content" | "call"
	Text string
	Call *ParsedToolCall
}

type parserPhase int

const (
	phaseProse parserPhase = iota
	phaseCodeBlock
	phaseToolFence
)

type fenceCapture struct {
	markerChar  byte
	markerWidth int
	openLen     int
	payload     strings.Builder
	payloadLen  int
}

type previewCursor struct {
	baseOffset   int
	index        int
	activeTicks  int
	holdPos      int
	tickURLPos   int
	tickRunStart int
	inEscTicks   bool
}

func (pc *previewCursor) reset(base int, inheritedTicks int) {
	pc.baseOffset = base
	pc.index = 0
	pc.activeTicks = inheritedTicks
	pc.holdPos = -1
	pc.tickURLPos = -1
	pc.tickRunStart = -1
	pc.inEscTicks = false
}

// Splitter incrementally separates ordinary assistant prose from top-level ```tool_call blocks,
// suppresses hallucinated post-call caller results, and holds trailing unfinished URLs during streaming.
type Splitter struct {
	rules       *Policy
	nextCallID  func() string
	phase       parserPhase
	fence       fenceCapture
	preview     previewCursor
	buf         string
	scanOffset  int
	streamBytes int
	totalOffset int
	callTotal   int
	done        bool
	muted       bool
	hasOutput   bool
	openTicks   int
	stashedTag  string
	hasStashed  bool
	leadingGap  string
}

// NewSplitter initializes a streaming fence splitter governed by policy.
func NewSplitter(policy *Policy, idGen func() string) *Splitter {
	if idGen == nil {
		idGen = generateCallID
	}
	sp := &Splitter{
		rules:      policy,
		nextCallID: idGen,
		phase:      phaseProse,
	}
	sp.preview.baseOffset = -1
	sp.preview.holdPos = -1
	sp.preview.tickURLPos = -1
	sp.preview.tickRunStart = -1
	return sp
}

func generateCallID() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return "call_" + hex.EncodeToString(raw[:])
}

// Suppressed reports whether hallucinated trailing caller-result text was discarded.
func (sp *Splitter) Suppressed() bool {
	return sp.muted
}

// InToolFence reports whether the splitter is currently buffering an unclosed tool_call fence.
func (sp *Splitter) InToolFence() bool {
	return sp.phase == phaseToolFence
}

// HasPendingClosingFence reports whether the splitter is inside a tool_call fence
// whose trailing line buffer (without a terminating '\n' yet) already forms a valid closing fence.
func (sp *Splitter) HasPendingClosingFence() bool {
	return sp.phase == phaseToolFence && sp.buf != "" && isFenceEnd(sp.buf, sp.fence.markerChar, sp.fence.markerWidth)
}

func isAlnumASCII(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

type scanMatch int

const (
	matchMiss scanMatch = iota
	matchPrefix
	matchExact
)

func checkURLTrigger(s string, pos int) scanMatch {
	if pos > 0 && isAlnumASCII(s[pos-1]) {
		return matchMiss
	}
	avail := len(s) - pos
	sawPrefix := false
	for _, pref := range urlHoldPrefixes {
		limit := avail
		if len(pref) < limit {
			limit = len(pref)
		}
		k := 0
		for ; k < limit; k++ {
			ch := s[pos+k]
			if ch >= 'A' && ch <= 'Z' {
				ch += 32
			}
			if ch != pref[k] {
				break
			}
		}
		if k == len(pref) {
			return matchExact
		}
		if k == avail {
			sawPrefix = true
		}
	}
	if sawPrefix {
		return matchPrefix
	}
	return matchMiss
}

// checkEnvelopePrefix detects an unquoted synthetic `[Caller tool result]` + `{"tool_call_id":` echo.
func checkEnvelopePrefix(text string, bodyOnly bool) scanMatch {
	i := 0
	eatIndent := func() {
		for n := 0; n < 3 && i < len(text) && text[i] == ' '; n++ {
			i++
		}
	}
	expectLit := func(lit string) scanMatch {
		rem := len(text) - i
		if rem <= 0 {
			return matchPrefix
		}
		if rem < len(lit) {
			if strings.HasPrefix(lit, text[i:]) {
				return matchPrefix
			}
			return matchMiss
		}
		if !strings.HasPrefix(text[i:], lit) {
			return matchMiss
		}
		i += len(lit)
		return matchExact
	}

	if !bodyOnly {
		eatIndent()
		if i >= len(text) {
			return matchPrefix
		}
		if st := expectLit(resultEnvelopeTag); st != matchExact {
			return st
		}
		hadGap := false
		for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
			i++
			hadGap = true
		}
		if i < len(text) && text[i] == '\r' {
			i++
			if i == len(text) {
				return matchPrefix
			}
			if text[i] != '\n' {
				return matchMiss
			}
			i++
			hadGap = true
			eatIndent()
		} else if i < len(text) && text[i] == '\n' {
			i++
			hadGap = true
			eatIndent()
		}
		if i == len(text) {
			return matchPrefix
		}
		if !hadGap {
			return matchMiss
		}
	} else {
		eatIndent()
		if i >= len(text) {
			return matchPrefix
		}
	}

	if st := expectLit(`{"tool_call_id"`); st != matchExact {
		return st
	}
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	if i == len(text) {
		return matchPrefix
	}
	if text[i] == ':' {
		return matchExact
	}
	return matchMiss
}

func trimEnvelopePreview(s string) int {
	if idx := strings.Index(s, resultEnvelopeTag); idx >= 0 {
		return idx
	}
	if lb := strings.LastIndexByte(s, '['); lb >= 0 && strings.HasPrefix(resultEnvelopeTag, s[lb:]) {
		return lb
	}
	return -1
}

// trimXMLToolCallPreview holds back <tool_call> tags (and partial trailing prefixes)
// when tools are enabled so fallback XML tool calls do not leak into streamed prose.
func trimXMLToolCallPreview(s string) int {
	low := strings.ToLower(s)
	if idx := strings.Index(low, xmlToolCallTag); idx >= 0 {
		return idx
	}
	for i := len(low) - 1; i >= 0; i-- {
		if low[i] != '<' {
			continue
		}
		suffix := low[i:]
		if len(suffix) < len(xmlToolCallTag) && strings.HasPrefix(xmlToolCallTag, suffix) {
			return i
		}
		break
	}
	return -1
}

// Push appends incoming text and returns any finalized content or tool call events.
func (sp *Splitter) Push(delta string) ([]SplitEvent, error) {
	if sp.done {
		return nil, newProtoErr("ROBIN_PARSER_SEALED", 502, "splitter already finalized")
	}
	sp.streamBytes += len(delta)
	if sp.streamBytes > maxStreamBytes {
		return nil, newProtoErr("ROBIN_RESPONSE_OVERFLOW", 502, "stream exceeded 8 MiB ceiling")
	}
	if sp.muted {
		return nil, nil
	}
	sp.buf += delta
	return sp.advance(false, false)
}

// Flush closes the splitter at stream end. When interrupted is false (clean EOF), held URLs are emitted verbatim.
func (sp *Splitter) Flush(interrupted bool) ([]SplitEvent, error) {
	if sp.done {
		return nil, newProtoErr("ROBIN_PARSER_SEALED", 502, "splitter already finalized")
	}
	sp.done = true
	if sp.muted {
		return nil, nil
	}
	return sp.advance(true, interrupted)
}

// Preview returns safe-to-stream pending prose while holding back incomplete fences,
// hallucinated result tags, and trailing unfinished URLs.
func (sp *Splitter) Preview() string {
	if sp.muted || sp.phase == phaseToolFence {
		return ""
	}
	if sp.phase == phaseCodeBlock {
		return sp.buf
	}
	if sp.hasStashed {
		if checkEnvelopePrefix(sp.buf, true) != matchMiss {
			return ""
		}
		tail := ""
		if sp.openTicks != 0 || checkEnvelopePrefix(sp.buf, false) == matchMiss {
			tail = sp.scanPreviewSlice(sp.buf)
		}
		if !sp.hasOutput && sp.callTotal == 0 {
			return sp.leadingGap + sp.stashedTag + tail
		}
		return sp.stashedTag + tail
	}
	if strings.TrimSpace(sp.buf) == "" && len(sp.buf) <= 3 {
		return ""
	}
	if !sp.hasOutput && sp.callTotal == 0 && strings.TrimSpace(sp.buf) == "" {
		return ""
	}
	safe := sp.scanPreviewSlice(sp.buf)
	if sp.rules != nil && sp.rules.Enabled && sp.openTicks == 0 {
		if cut := trimXMLToolCallPreview(safe); cut >= 0 {
			safe = safe[:cut]
		}
	}
	if sp.callTotal > 0 {
		if cut := trimEnvelopePreview(safe); cut >= 0 {
			safe = safe[:cut]
		}
	} else if sp.openTicks == 0 && checkEnvelopePrefix(sp.buf, false) != matchMiss {
		return ""
	}
	if !sp.hasOutput && sp.callTotal == 0 {
		if safe == "" {
			return ""
		}
		return sp.leadingGap + safe
	}
	return safe
}

func (sp *Splitter) appendContent(out *[]SplitEvent, chunk string) {
	if chunk == "" {
		return
	}
	if !sp.hasOutput && sp.callTotal == 0 {
		if strings.TrimSpace(chunk) == "" {
			sp.leadingGap += chunk
			return
		}
		if sp.leadingGap != "" {
			chunk = sp.leadingGap + chunk
			sp.leadingGap = ""
		}
		sp.hasOutput = true
	}
	*out = append(*out, SplitEvent{Type: "content", Text: chunk})
}

func (sp *Splitter) muteStream() {
	sp.muted = true
	sp.buf = ""
	sp.scanOffset = 0
	sp.stashedTag = ""
	sp.hasStashed = false
	sp.leadingGap = ""
}

func isBlankSpaceRun(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' {
			return false
		}
	}
	return true
}

func detectFenceStart(line string) (char byte, width int, info string, ok bool) {
	trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	indent := 0
	for indent < len(trimmed) && indent < 3 && trimmed[indent] == ' ' {
		indent++
	}
	if indent >= len(trimmed) {
		return 0, 0, "", false
	}
	ch := trimmed[indent]
	if ch != '`' && ch != '~' {
		return 0, 0, "", false
	}
	end := indent
	for end < len(trimmed) && trimmed[end] == ch {
		end++
	}
	w := end - indent
	if w < 3 {
		return 0, 0, "", false
	}
	rest := trimmed[end:]
	if ch == '`' && strings.ContainsRune(rest, '`') {
		return 0, 0, "", false
	}
	return ch, w, strings.TrimSpace(rest), true
}

func isFenceEnd(line string, ch byte, minWidth int) bool {
	trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	indent := 0
	for indent < len(trimmed) && indent < 3 && trimmed[indent] == ' ' {
		indent++
	}
	if indent >= len(trimmed) || trimmed[indent] != ch {
		return false
	}
	end := indent
	for end < len(trimmed) && trimmed[end] == ch {
		end++
	}
	if end-indent < minWidth {
		return false
	}
	return strings.TrimSpace(trimmed[end:]) == ""
}

func isToolFenceInfo(info string) bool {
	switch strings.ToLower(strings.TrimSpace(info)) {
	case "tool_call", "tool-call", "toolcall":
		return true
	default:
		return false
	}
}

func decodeToolCallObject(obj map[string]any, rules *Policy, allowDirectTarget bool) (string, map[string]any, error) {
	name, _ := obj["name"].(string)
	if name == "" {
		name, _ = obj["function"].(string)
	}
	if name == "" {
		name, _ = obj["tool"].(string)
	}
	if name == "" {
		if allowDirectTarget && rules != nil {
			if target := rules.SingleTargetName(); target != "" {
				if err := rules.ValidateCall(target, obj); err == nil {
					return target, obj, nil
				}
			}
		}
		return "", nil, newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "tool_call missing name")
	}

	var argsRaw any
	var exists bool
	for _, k := range []string{"arguments", "parameters", "args"} {
		if v, ok := obj[k]; ok {
			argsRaw = v
			exists = true
			break
		}
	}
	var args map[string]any
	if !exists || argsRaw == nil {
		args = map[string]any{}
	} else if m, ok := argsRaw.(map[string]any); ok {
		args = m
	} else if s, ok := argsRaw.(string); ok {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			args = map[string]any{}
		} else {
			decoded, dErr := ParseBoundedJSONLenient(trimmed, 502)
			if dErr != nil {
				return "", nil, newProtoErr("ROBIN_TOOL_ARGS_INVALID", 502, dErr.Error())
			}
			m, ok := decoded.(map[string]any)
			if !ok {
				return "", nil, newProtoErr("ROBIN_TOOL_ARGS_INVALID", 502, "arguments string must decode to an object")
			}
			args = m
		}
	} else {
		return "", nil, newProtoErr("ROBIN_TOOL_ARGS_INVALID", 502, "arguments must be an object")
	}
	if err := rules.ValidateCall(name, args); err != nil {
		return "", nil, err
	}
	return name, args, nil
}

func (sp *Splitter) finalizeToolFence(out *[]SplitEvent) error {
	raw := strings.TrimSpace(sp.fence.payload.String())
	if raw == "" {
		return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "empty tool_call block")
	}
	val, err := ParseBoundedJSONLenient(raw, 502)
	if err != nil {
		return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, err.Error())
	}

	var items []map[string]any
	switch v := val.(type) {
	case map[string]any:
		items = []map[string]any{v}
	case []any:
		if len(v) == 0 {
			return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "empty tool_call array")
		}
		for _, elem := range v {
			m, ok := elem.(map[string]any)
			if !ok {
				return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "tool_call array item must be a JSON object")
			}
			items = append(items, m)
		}
	default:
		return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "tool_call must be a JSON object")
	}

	for _, obj := range items {
		name, args, err := decodeToolCallObject(obj, sp.rules, true)
		if err != nil {
			return err
		}
		sp.callTotal++
		if sp.callTotal > MaxToolCalls {
			return newProtoErr("ROBIN_TOOL_LIMIT", 502, "too_many_tool_calls")
		}
		argBytes, _ := json.Marshal(args)
		call := &ParsedToolCall{
			ID:   sp.nextCallID(),
			Type: "function",
			Function: ParsedFunction{
				Name:      name,
				Arguments: string(argBytes),
			},
		}
		*out = append(*out, SplitEvent{Type: "call", Call: call})
	}
	return nil
}

func (sp *Splitter) processInlineProse(body, rawLine, eol string, out *[]SplitEvent, interrupted bool) error {
	ticks := sp.openTicks
	for i := 0; i < len(body); {
		if sp.callTotal > 0 && ticks == 0 {
			if strings.HasPrefix(body[i:], resultEnvelopeTag) {
				if i > 0 {
					sp.appendContent(out, body[:i])
				}
				sp.muteStream()
				return nil
			}
			if interrupted && body[i] == '[' && strings.HasPrefix(resultEnvelopeTag, body[i:]) {
				if i > 0 {
					sp.appendContent(out, body[:i])
				}
				sp.openTicks = 0
				return nil
			}
		}
		if body[i] == '\\' && ticks == 0 {
			if i+1 < len(body) && body[i+1] == '`' {
				i += 2
				for i < len(body) && body[i] == '`' {
					i++
				}
				continue
			}
			i += 2
			continue
		}
		if interrupted && ticks == 0 && checkURLTrigger(body, i) != matchMiss {
			if i > 0 {
				sp.appendContent(out, body[:i])
			}
			sp.openTicks = 0
			return nil
		}
		if body[i] != '`' {
			i++
			continue
		}
		end := i
		for end < len(body) && body[end] == '`' {
			end++
		}
		run := end - i
		if ticks == 0 {
			if run >= 3 {
				rest := body[end:]
				infoEnd := strings.IndexAny(rest, " \t")
				infoWord := rest
				if infoEnd >= 0 {
					infoWord = rest[:infoEnd]
				}
				if isToolFenceInfo(infoWord) && (infoEnd < 0 || strings.TrimSpace(rest[infoEnd:]) == "") {
					if i > 0 {
						sp.appendContent(out, body[:i])
					}
					sp.phase = phaseToolFence
					sp.fence = fenceCapture{markerChar: '`', markerWidth: run, openLen: len(rawLine) - i}
					sp.openTicks = 0
					return nil
				}
			}
			ticks = run
		} else if ticks == run {
			ticks = 0
		}
		i = end
	}
	sp.openTicks = ticks
	sp.appendContent(out, rawLine)
	_ = eol
	return nil
}

func (sp *Splitter) consumeLine(rawLine string, isFinal, interrupted bool, out *[]SplitEvent) error {
	eol := ""
	body := rawLine
	if strings.HasSuffix(body, "\r\n") {
		eol = "\r\n"
		body = body[:len(body)-2]
	} else if strings.HasSuffix(body, "\n") {
		eol = "\n"
		body = body[:len(body)-1]
	}

	switch sp.phase {
	case phaseToolFence:
		if isFenceEnd(rawLine, sp.fence.markerChar, sp.fence.markerWidth) {
			if err := sp.finalizeToolFence(out); err != nil {
				return err
			}
			sp.phase = phaseProse
			sp.fence = fenceCapture{}
			return nil
		}
		sp.fence.payload.WriteString(rawLine)
		sp.fence.payloadLen += len(rawLine)
		if sp.fence.openLen+sp.fence.payloadLen > MaxToolBytes {
			return newProtoErr("ROBIN_TOOL_LIMIT", 502, "tool_call exceeded byte limit")
		}
		return nil

	case phaseCodeBlock:
		sp.appendContent(out, rawLine)
		if isFenceEnd(rawLine, sp.fence.markerChar, sp.fence.markerWidth) {
			sp.phase = phaseProse
			sp.fence = fenceCapture{}
		}
		return nil
	}

	// Phase: prose
	if sp.hasStashed {
		stashed := sp.stashedTag
		sp.stashedTag = ""
		sp.hasStashed = false
		if sp.openTicks == 0 && checkEnvelopePrefix(body, true) == matchExact {
			if sp.callTotal > 0 || sp.hasOutput {
				sp.muteStream()
				return nil
			}
			return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "unexpected leading caller tool result")
		}
		if interrupted && sp.openTicks == 0 && checkEnvelopePrefix(body, true) != matchMiss {
			return nil
		}
		sp.appendContent(out, stashed)
	}

	if sp.openTicks == 0 {
		if ch, w, info, ok := detectFenceStart(rawLine); ok {
			if isToolFenceInfo(info) {
				if sp.rules == nil || !sp.rules.Enabled {
					return newProtoErr("ROBIN_TOOL_FORBIDDEN", 502, "tool_call emitted while tools disabled")
				}
				sp.phase = phaseToolFence
				sp.fence = fenceCapture{markerChar: ch, markerWidth: w, openLen: len(rawLine)}
				return nil
			}
			sp.phase = phaseCodeBlock
			sp.fence = fenceCapture{markerChar: ch, markerWidth: w}
			sp.appendContent(out, rawLine)
			return nil
		}

		trimmedLine := strings.TrimSpace(body)
		if trimmedLine == resultEnvelopeTag {
			if sp.callTotal > 0 {
				sp.muteStream()
				return nil
			}
			if isFinal {
				if !interrupted {
					sp.appendContent(out, rawLine)
				}
				return nil
			}
			sp.stashedTag = rawLine
			sp.hasStashed = true
			return nil
		}
		if checkEnvelopePrefix(body, false) == matchExact {
			if sp.callTotal > 0 || sp.hasOutput {
				sp.muteStream()
				return nil
			}
			return newProtoErr("ROBIN_TOOL_SYNTAX_BAD", 502, "unexpected leading caller tool result")
		}
	}

	return sp.processInlineProse(body, rawLine, eol, out, interrupted)
}

func (sp *Splitter) advance(isFinal, interrupted bool) ([]SplitEvent, error) {
	var out []SplitEvent
	for {
		nl := strings.IndexByte(sp.buf[sp.scanOffset:], '\n')
		if nl < 0 {
			break
		}
		cut := sp.scanOffset + nl + 1
		line := sp.buf[:cut]
		sp.buf = sp.buf[cut:]
		sp.scanOffset = 0
		sp.totalOffset += len(line)
		if err := sp.consumeLine(line, false, false, &out); err != nil {
			return nil, err
		}
		if sp.muted {
			return out, nil
		}
	}
	sp.scanOffset = len(sp.buf)

	if isFinal && sp.buf != "" {
		if interrupted && sp.phase == phaseProse && sp.openTicks == 0 && sp.callTotal == 0 {
			if sp.hasStashed {
				if checkEnvelopePrefix(sp.buf, true) != matchMiss {
					sp.stashedTag = ""
					sp.hasStashed = false
					sp.buf = ""
					sp.scanOffset = 0
					return out, nil
				}
			} else if checkEnvelopePrefix(sp.buf, false) != matchMiss {
				sp.buf = ""
				sp.scanOffset = 0
				return out, nil
			}
		}
		if err := sp.consumeLine(sp.buf, true, interrupted, &out); err != nil {
			return nil, err
		}
		sp.totalOffset += len(sp.buf)
		sp.buf = ""
		sp.scanOffset = 0
		if sp.muted {
			return out, nil
		}
	}

	if isFinal && sp.hasStashed {
		if !interrupted {
			sp.appendContent(&out, sp.stashedTag)
		}
		sp.stashedTag = ""
		sp.hasStashed = false
	}
	if isFinal && sp.leadingGap != "" {
		if !interrupted {
			out = append(out, SplitEvent{Type: "content", Text: sp.leadingGap})
		}
		sp.leadingGap = ""
	}
	if sp.phase == phaseToolFence {
		if sp.fence.openLen+sp.fence.payloadLen+len(sp.buf) > MaxToolBytes {
			return nil, newProtoErr("ROBIN_TOOL_LIMIT", 502, "tool_call exceeded byte limit")
		}
		if isFinal {
			// 若流正常结束且围栏内 JSON 已经完整合法（仅遗漏末尾闭合反引号），直接放行解析。
			if !interrupted && sp.finalizeToolFence(&out) == nil {
				sp.phase = phaseProse
				sp.fence = fenceCapture{}
				return out, nil
			}
			return nil, newProtoErr("ROBIN_TOOL_TRUNCATED", 502, "unclosed tool_call block at EOF")
		}
	}
	return out, nil
}

// scanPreviewSlice scans the active trailing incomplete line in amortized O(n) time,
// guarding unfinished bare URLs, URLs inside unclosed inline backtick spans, and opening fences.
func (sp *Splitter) scanPreviewSlice(s string) string {
	pc := &sp.preview
	if pc.baseOffset != sp.totalOffset {
		pc.reset(sp.totalOffset, sp.openTicks)
	}
	if pc.holdPos >= 0 {
		return s[:pc.holdPos]
	}
	if pc.inEscTicks {
		for pc.index < len(s) && s[pc.index] == '`' {
			pc.index++
		}
		if pc.index == len(s) {
			return s
		}
		pc.inEscTicks = false
	}
	if pc.tickRunStart >= 0 {
		for pc.index < len(s) && s[pc.index] == '`' {
			pc.index++
		}
		run := pc.index - pc.tickRunStart
		atStart := pc.tickRunStart <= 3 && isBlankSpaceRun(s[:pc.tickRunStart])
		if run >= 3 && (atStart || pc.activeTicks == 0) {
			if atStart {
				pc.holdPos = 0
			} else {
				pc.holdPos = pc.tickRunStart
			}
			pc.tickRunStart = -1
			return s[:pc.holdPos]
		}
		if pc.index == len(s) {
			if pc.tickURLPos >= 0 {
				return s[:pc.tickURLPos]
			}
			if atStart {
				return ""
			}
			if pc.activeTicks == 0 {
				return s[:pc.tickRunStart]
			}
			return s
		}
		if pc.activeTicks == 0 {
			pc.activeTicks = run
		} else if pc.activeTicks == run {
			pc.activeTicks = 0
			pc.tickURLPos = -1
		}
		pc.tickRunStart = -1
	}

	i := pc.index
	for i < len(s) {
		if s[i] == '\\' && pc.activeTicks == 0 {
			if i+1 >= len(s) {
				pc.index = i
				return s
			}
			nxt := i + 2
			if s[i+1] == '`' {
				for nxt < len(s) && s[nxt] == '`' {
					nxt++
				}
				pc.index = nxt
				if nxt == len(s) {
					pc.inEscTicks = true
					return s
				}
				i = nxt
				continue
			}
			i = nxt
			pc.index = i
			continue
		}
		if s[i] != '`' {
			if pc.activeTicks == 0 {
				st := checkURLTrigger(s, i)
				if st == matchExact {
					pc.holdPos = i
					pc.index = i
					return s[:pc.holdPos]
				}
				if st == matchPrefix {
					pc.index = i
					return s[:i]
				}
			} else if pc.tickURLPos < 0 {
				st := checkURLTrigger(s, i)
				if st == matchExact {
					pc.tickURLPos = i
				} else if st == matchPrefix {
					pc.index = i
					return s[:i]
				}
			}
			i++
			pc.index = i
			continue
		}
		end := i
		for end < len(s) && s[end] == '`' {
			end++
		}
		run := end - i
		atStart := i <= 3 && isBlankSpaceRun(s[:i])
		if run >= 3 && (atStart || pc.activeTicks == 0) {
			if atStart {
				pc.holdPos = 0
			} else {
				pc.holdPos = i
			}
			pc.index = end
			return s[:pc.holdPos]
		}
		if end == len(s) {
			pc.tickRunStart = i
			pc.index = end
			if pc.tickURLPos >= 0 {
				return s[:pc.tickURLPos]
			}
			if atStart {
				return ""
			}
			if pc.activeTicks == 0 {
				return s[:i]
			}
			return s
		}
		if pc.activeTicks == 0 {
			pc.activeTicks = run
		} else if pc.activeTicks == run {
			pc.activeTicks = 0
			pc.tickURLPos = -1
		}
		i = end
		pc.index = i
	}
	if pc.tickURLPos >= 0 {
		return s[:pc.tickURLPos]
	}
	return s
}
