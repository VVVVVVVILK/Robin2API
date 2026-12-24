package gateway

import (
	"encoding/json"
	"fmt"
	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/translator"
	"strings"
	"testing"
)

func TestHundredTurnParallelProtocolHistory(t *testing.T) {
	type M = map[string]any
	chat := []any{M{"role": "user", "content": "start"}}
	resp := append([]any{}, chat...)
	anth := append([]any{}, chat...)
	for turn := 0; turn < 100; turn++ {
		var calls, blocks, results []any
		for j := 0; j < 2; j++ {
			id := fmt.Sprintf("call_%03d_%d", turn, j)
			args := fmt.Sprintf("{\"turn\":%d}", turn)
			calls = append(calls, M{"type": "function", "id": id, "function": M{"name": "read", "arguments": args}})
			resp = append(resp, M{"type": "function_call", "call_id": id, "name": "read", "arguments": args})
			blocks = append(blocks, M{"type": "tool_use", "id": id, "name": "read", "input": M{"turn": turn}})
		}
		chat = append(chat, M{"role": "assistant", "tool_calls": calls})
		anth = append(anth, M{"role": "assistant", "content": blocks})
		for j := 1; j >= 0; j-- {
			id := fmt.Sprintf("call_%03d_%d", turn, j)
			text := "ok-" + id
			if turn == 36 && j == 1 {
				text = "timeout-retry-" + id
			}
			chat = append(chat, M{"role": "tool", "tool_call_id": id, "content": text})
			resp = append(resp, M{"type": "function_call_output", "call_id": id, "output": text})
			results = append(results, M{"type": "tool_result", "tool_use_id": id, "content": text})
		}
		anth = append(anth, M{"role": "user", "content": results})
	}
	raw, _ := json.Marshal(chat)
	var input []rawChatMessage
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	c, _, err := normalizeChatMessages(input, 4)
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := normalizeResponsesInput("", resp, 4)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(M{"model": "gemini-neon", "max_tokens": 2048, "messages": anth})
	a, err := translator.ParseAnthropicRequest(raw, 4)
	if err != nil {
		t.Fatal(err)
	}
	for name, msgs := range map[string][]cache.ChatMessage{"chat": c, "responses": r, "messages": a.Messages} {
		t.Run(name, func(t *testing.T) {
			if err := validateToolHistory(msgs); err != nil {
				t.Fatal(err)
			}
			if len(msgs) != 301 {
				t.Fatalf("length %d", len(msgs))
			}
			for i := 0; i < 100; i++ {
				for j := 0; j < 2; j++ {
					id := fmt.Sprintf("call_%03d_%d", i, j)
					call := msgs[3*i+1].ToolCalls[j]
					out := msgs[3*i+3-j]
					if call.ID != id || out.ToolCallID != id || !strings.Contains(fmt.Sprint(out.Content), id) {
						t.Fatalf("turn %d mismatch %s %s %s", i, id, call.ID, out.ToolCallID)
					}
				}
			}
			var h responseHistory
			key := responseKey{name, "chain"}
			if !h.put(key, msgs) {
				t.Fatal("put")
			}
			saved, ok := h.get(key)
			if !ok || len(saved) != 301 || validateToolHistory(saved) != nil {
				t.Fatal("restore")
			}
			if validateToolHistory(saved[:300]) == nil {
				t.Fatal("missing output accepted")
			}
			saved[300] = saved[299]
			if validateToolHistory(saved) == nil {
				t.Fatal("duplicate output accepted")
			}
		})
	}
}
func BenchmarkV61HistoryRoundTrip(b *testing.B) {
	var h responseHistory
	key := responseKey{"owner", "id"}
	msgs := make([]cache.ChatMessage, 100)
	for i := range msgs {
		msgs[i] = cache.ChatMessage{Role: "user", Content: strings.Repeat("abcd", 1024)}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !h.put(key, msgs) {
			b.Fatal("put")
		}
		if _, ok := h.get(key); !ok {
			b.Fatal("get")
		}
	}
}

func TestV61HistoryLengthMismatch(t *testing.T) {
	var h responseHistory
	k := responseKey{"owner", "corrupt"}
	if !h.put(k, []cache.ChatMessage{{Role: "user", Content: strings.Repeat("a", 10000)}}) {
		t.Fatal("put")
	}
	h.mu.Lock()
	v := h.items[k]
	v.rawBytes--
	h.items[k] = v
	h.mu.Unlock()
	if _, ok := h.get(k); ok {
		t.Fatal("accepted inconsistent snapshot")
	}
}
