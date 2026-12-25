package gateway

import (
	"bytes"
	"compress/flate"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/toolproto"
)

// Opt-in only. Serialized snapshots avoid both slice aliasing across branches
// and retaining the original request buffers. Never persist prompts on disk.
const (
	responseTTL              = 15 * time.Minute
	historyBudget            = 8 << 20
	historyMaxEntries        = 128
	historyCompressThreshold = 2048
	historyPoolMaxCap        = 256 << 10
)

var (
	errHistoryTooLarge = errors.New("response history exceeds budget")
	historyBufPool     = sync.Pool{
		New: func() any { return bytes.NewBuffer(make([]byte, 0, 4096)) },
	}
	historyFlateWriterPool = sync.Pool{
		New: func() any {
			w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
			return w
		},
	}
	historyFlateReaderPool = sync.Pool{
		New: func() any {
			return flate.NewReader(bytes.NewReader(nil))
		},
	}
)

type responseKey struct{ owner, id string }

type responseSnapshot struct {
	data       []byte
	rawBytes   int
	compressed bool
	expires    time.Time
}

type responseHistory struct {
	mu          sync.Mutex
	items       map[responseKey]responseSnapshot
	bytes       int
	storedBytes int
	timer       *time.Timer
	closed      bool
}

func putHistoryBuf(b *bytes.Buffer) {
	if b == nil {
		return
	}
	if b.Cap() > historyPoolMaxCap {
		return
	}
	b.Reset()
	historyBufPool.Put(b)
}

type historyEncodeWriter struct {
	limit      int
	rawBytes   int
	compressed bool
	rawBuf     *bytes.Buffer
	compBuf    *bytes.Buffer
	zw         *flate.Writer
}

func (w *historyEncodeWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.rawBytes+len(p) > w.limit {
		return 0, errHistoryTooLarge
	}
	w.rawBytes += len(p)
	if !w.compressed {
		if w.rawBuf.Len()+len(p) <= historyCompressThreshold {
			_, _ = w.rawBuf.Write(p)
			return len(p), nil
		}
		w.compBuf = historyBufPool.Get().(*bytes.Buffer)
		w.compBuf.Reset()
		w.zw = historyFlateWriterPool.Get().(*flate.Writer)
		w.zw.Reset(w.compBuf)
		if w.rawBuf.Len() > 0 {
			if _, err := w.zw.Write(w.rawBuf.Bytes()); err != nil {
				return 0, err
			}
			w.rawBuf.Reset()
		}
		w.compressed = true
	}
	n, err := w.zw.Write(p)
	return n, err
}

func encodeHistorySnapshot(history []cache.ChatMessage, limit int) ([]byte, int, bool, bool) {
	rawBuf := historyBufPool.Get().(*bytes.Buffer)
	rawBuf.Reset()
	w := &historyEncodeWriter{
		limit:  limit,
		rawBuf: rawBuf,
	}
	defer func() {
		if w.zw != nil {
			_ = w.zw.Close()
			w.zw.Reset(io.Discard)
			historyFlateWriterPool.Put(w.zw)
		}
		putHistoryBuf(w.compBuf)
		putHistoryBuf(w.rawBuf)
	}()
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(history); err != nil {
		return nil, 0, false, false
	}
	if w.compressed {
		if err := w.zw.Close(); err != nil {
			return nil, 0, false, false
		}
		w.zw.Reset(io.Discard)
		historyFlateWriterPool.Put(w.zw)
		w.zw = nil
		out := make([]byte, w.compBuf.Len())
		copy(out, w.compBuf.Bytes())
		return out, w.rawBytes, true, true
	}
	out := make([]byte, w.rawBuf.Len())
	copy(out, w.rawBuf.Bytes())
	return out, w.rawBytes, false, true
}

func (h *responseHistory) drop(k responseKey) {
	if v, ok := h.items[k]; ok {
		h.bytes -= v.rawBytes
		h.storedBytes -= len(v.data)
	}
	delete(h.items, k)
}

func (h *responseHistory) close() {
	h.mu.Lock()
	h.closed = true
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	h.items = nil
	h.bytes = 0
	h.storedBytes = 0
	h.mu.Unlock()
}

func (h *responseHistory) expire() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	now := time.Now()
	var next time.Time
	for k, v := range h.items {
		if !v.expires.After(now) {
			h.drop(k)
		} else if next.IsZero() || v.expires.Before(next) {
			next = v.expires
		}
	}
	h.timer = nil
	if !next.IsZero() {
		h.timer = time.AfterFunc(time.Until(next), h.expire)
	}
}

func (h *responseHistory) put(key responseKey, history []cache.ChatMessage) bool {
	data, rawBytes, compressed, ok := encodeHistorySnapshot(history, historyBudget)
	if !ok {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.items == nil {
		h.items = make(map[responseKey]responseSnapshot)
	}
	h.drop(key)
	for len(h.items) >= historyMaxEntries || h.bytes+rawBytes > historyBudget {
		var oldest responseKey
		var when time.Time
		for k, v := range h.items {
			if when.IsZero() || v.expires.Before(when) {
				oldest, when = k, v.expires
			}
		}
		h.drop(oldest)
	}
	h.items[key] = responseSnapshot{
		data:       data,
		rawBytes:   rawBytes,
		compressed: compressed,
		expires:    time.Now().Add(responseTTL),
	}
	h.bytes += rawBytes
	h.storedBytes += len(data)
	if h.timer == nil {
		h.timer = time.AfterFunc(responseTTL, h.expire)
	}
	return true
}

func (h *responseHistory) get(key responseKey) ([]cache.ChatMessage, bool) {
	h.mu.Lock()
	v, ok := h.items[key]
	if ok && !v.expires.After(time.Now()) {
		h.drop(key)
		ok = false
	}
	h.mu.Unlock()
	if !ok {
		return nil, false
	}
	var msgs []cache.ChatMessage
	if !v.compressed {
		if json.Unmarshal(v.data, &msgs) != nil {
			return nil, false
		}
		return msgs, true
	}
	rc := historyFlateReaderPool.Get().(io.ReadCloser)
	var err error
	if resetter, ok := rc.(flate.Resetter); ok {
		err = resetter.Reset(bytes.NewReader(v.data), nil)
	} else {
		_ = rc.Close()
		rc = flate.NewReader(bytes.NewReader(v.data))
	}
	if err == nil {
		if v.rawBytes <= 0 || v.rawBytes > historyBudget {
			err = errHistoryTooLarge
		} else {
			raw := make([]byte, v.rawBytes+1)
			n, readErr := io.ReadFull(rc, raw)
			if n != v.rawBytes || readErr != io.ErrUnexpectedEOF {
				err = errors.New("history length mismatch")
			} else {
				err = json.Unmarshal(raw[:n], &msgs)
			}
		}
	}
	_ = rc.Close()
	if resetter, ok := rc.(flate.Resetter); ok {
		_ = resetter.Reset(bytes.NewReader(nil), nil)
		historyFlateReaderPool.Put(rc)
	}
	if err != nil {
		return nil, false
	}
	return msgs, true
}

func (s *Server) responseMessages(owner string, req responsesReq, input []cache.ChatMessage) ([]cache.ChatMessage, error) {
	offset := 0
	if strings.TrimSpace(req.Instructions) != "" {
		offset = 1
	}
	if len(input) <= offset {
		return nil, &toolproto.ProtoError{Status: 400, Code: "ROBIN_INPUT_EMPTY", Message: "input items required"}
	}
	if req.PreviousResponseID != "" {
		prior, ok := s.responses.get(responseKey{owner, req.PreviousResponseID})
		if !ok {
			return nil, &toolproto.ProtoError{Status: 404, Code: "previous_response_not_found", Message: "Previous response unavailable. Send complete history or use store:true on prior text turns."}
		}
		msgs := make([]cache.ChatMessage, 0, len(input)+len(prior))
		msgs = append(msgs, input[:offset]...)
		msgs = append(msgs, prior...)
		input = append(msgs, input[offset:]...)
	}
	if err := validateToolHistoryLenient(input); err != nil {
		return nil, err
	}
	return input, nil
}

// validateToolHistoryLenient 对工具历史做宽容校验：
// 仅拦截明显损坏的结构（非 assistant 携带 tool_calls、工具名为空、同一轮内重复 call_id），
// 对 SillyTavern / 截断上下文 / 未应答尾部 tool_call / 工具与结果间穿插系统提示或作者注保持完全宽容。
func validateToolHistoryLenient(input []cache.ChatMessage) error {
	bad := &toolproto.ProtoError{
		Status:  400,
		Code:    "ROBIN_TOOL_HISTORY_INVALID",
		Message: "Malformed tool call in conversation history: assistant role and non-empty tool function name required.",
	}
	for _, m := range input {
		if len(m.ToolCalls) == 0 {
			continue
		}
		if m.Role != "assistant" {
			return bad
		}
		seenTurnIDs := make(map[string]bool, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			if strings.TrimSpace(tc.Function.Name) == "" {
				return bad
			}
			if id := cache.NormalizeToolCallID(tc.ID); id != "" {
				if seenTurnIDs[id] {
					return bad
				}
				seenTurnIDs[id] = true
			}
		}
	}
	return nil
}

// Instructions belong to the current request only. Embedded system/developer
// messages in the input are part of the conversation and remain in history.
func (s *Server) saveResponse(key responseKey, req responsesReq, turn engine.TurnRequest, res *engine.TurnResult) bool {
	if req.Store == nil || !*req.Store || len(turn.Images) > 0 {
		return false
	}
	msgs := turn.Messages
	if strings.TrimSpace(req.Instructions) != "" {
		msgs = msgs[1:]
	}
	history := append(msgs[:len(msgs):len(msgs)], cache.ChatMessage{Role: "assistant", Content: res.Text, ToolCalls: res.ToolCalls})
	return s.responses.put(key, history)
}
