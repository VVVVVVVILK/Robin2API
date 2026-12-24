package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/toolproto"
)

func TestResponsesRoundTripPrefix(t *testing.T) {
	for _, text := range []string{"", "working"} {
		for n := 1; n <= 2; n++ {
			user := cache.ChatMessage{Role: "user", Content: "task"}
			assistant := cache.ChatMessage{Role: "assistant", Content: text}
			for _, id := range []string{"a", "b"}[:n] {
				assistant.ToolCalls = append(assistant.ToolCalls, toolproto.ParsedToolCall{ID: id, Type: "function", Function: toolproto.ParsedFunction{Name: "read", Arguments: "{}"}})
			}
			plan := cache.BuildPlan(cache.PlanInput{Model: "gemini-neon", Messages: []cache.ChatMessage{user}})
			out := buildResponsesPayload("resp", "msg", 1, &engine.TurnResult{Text: text, ToolCalls: assistant.ToolCalls})
			input := []any{map[string]any{"role": "user", "content": "task"}}
			for _, v := range out["output"].([]map[string]any) {
				input = append(input, v)
			}
			for i := n - 1; i >= 0; i-- {
				input = append(input, map[string]any{"type": "function_call_output", "call_id": assistant.ToolCalls[i].ID, "output": "42"})
			}
			data, _ := json.Marshal(input)
			var raw any
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			msgs, _, err := normalizeResponsesInput("", raw, 4)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := new(Server).responseMessages("key", responsesReq{}, msgs); err != nil {
				t.Fatal(err)
			}
			next := cache.BuildPlan(cache.PlanInput{Model: "gemini-neon", Messages: msgs})
			if !next.CanHit || plan.ComputeNextPrefixHash(assistant) != next.PrefixHash {
				t.Fatalf("text=%q calls=%d", text, n)
			}
		}
	}
}
func TestResponsesHistoryIsolation(t *testing.T) {
	s := new(Server)
	key := responseKey{"alpha", "id"}
	v := []cache.ChatMessage{{Role: "user", Content: "first"}}
	s.responses.put(key, v)
	v[0].Content = "second"
	if _, ok := s.responses.get(responseKey{"beta", "id"}); ok {
		t.Fatal("cross key")
	}
	branch, _ := s.responses.get(key)
	branch[0].Content = "other"
	original, _ := s.responses.get(key)
	if original[0].Content != "first" {
		t.Fatal("shared data")
	}
	s.responses.mu.Lock()
	entry := s.responses.items[key]
	entry.expires = time.Now().Add(-time.Minute)
	s.responses.items[key] = entry
	s.responses.mu.Unlock()
	if _, ok := s.responses.get(key); ok {
		t.Fatal("expired")
	}
	for i := 0; i <= historyMaxEntries; i++ {
		s.responses.put(responseKey{"alpha", fmt.Sprint(i)}, v)
	}
	if len(s.responses.items) != historyMaxEntries {
		t.Fatal("entry limit")
	}
	for i := 0; i < 4; i++ {
		s.responses.put(responseKey{"alpha", fmt.Sprint(i)}, []cache.ChatMessage{{Content: strings.Repeat("x", 3<<20)}})
	}
	if s.responses.bytes > historyBudget || len(s.responses.items) != 2 {
		t.Fatal("byte limit")
	}
}
func TestResponsesHistoryInvalidOutput(t *testing.T) {
	call := cache.ChatMessage{Role: "assistant", ToolCalls: []toolproto.ParsedToolCall{{ID: "a", Function: toolproto.ParsedFunction{Name: "read"}}}}
	output := cache.ChatMessage{Role: "tool", ToolCallID: "a"}
	for _, msgs := range [][]cache.ChatMessage{{output}, {call}, {call, output, output}, {call, {Role: "tool", ToolCallID: "b"}}} {
		if _, err := new(Server).responseMessages("key", responsesReq{}, msgs); err == nil {
			t.Fatal("accepted broken history")
		}
	}
}

func TestResponsesHundredToolTurns(t *testing.T) {
	env := newDCTestEnv(t)
	env.replyText = "review\n```tool_call\n{\"name\":\"read\",\"arguments\":{}}\n```\n```tool_call\n{\"name\":\"read\",\"arguments\":{}}\n```"
	post := func(key string, body map[string]any, status int) map[string]any {
		t.Helper()
		resp := env.request("POST", "/v1/responses", body, key, false, false)
		raw := readBody(t, resp)
		if resp.StatusCode != status {
			t.Fatalf("want=%d got=%d %s", status, resp.StatusCode, raw)
		}
		if status != 200 {
			return nil
		}
		var result map[string]any
		if body["stream"] == true {
			for _, line := range strings.Split(string(raw), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var event map[string]any
				if json.Unmarshal([]byte(line[6:]), &event) == nil && event["type"] == "response.completed" {
					result = event["response"].(map[string]any)
				}
			}
		} else if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		if result == nil {
			t.Fatalf("no response: %s", raw)
		}
		return result
	}
	body := map[string]any{"model": "gemini-neon", "instructions": "old", "input": "original task", "store": true, "tools": []any{map[string]any{"type": "function", "name": "read", "parameters": map[string]any{"type": "object"}}}}
	for i := 0; i < 100; i++ {
		body["stream"] = i%2 == 1
		res := post(env.keyAlpha, body, 200)
		if res["store"] != true {
			t.Fatal("not saved")
		}
		id := res["id"].(string)
		saved, ok := env.srv.responses.get(responseKey{env.keyAlphaID, id})
		if !ok || len(saved) != 2+3*i || saved[0].Content != "original task" || len(saved[len(saved)-1].ToolCalls) != 2 {
			t.Fatalf("turn %d malformed history: %d", i, len(saved))
		}
		var outputs []any
		for _, raw := range res["output"].([]any) {
			item := raw.(map[string]any)
			if item["type"] == "function_call" {
				outputs = append(outputs, map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": fmt.Sprint(i)})
			}
		}
		if len(outputs) != 2 {
			t.Fatal("calls missing")
		}
		body["previous_response_id"] = id
		body["instructions"] = "new"
		body["input"] = []any{outputs[1], outputs[0]}
		if i == 0 {
			post(env.keyBeta, body, 404)
		}
	}
	body["store"] = false
	last := post(env.keyAlpha, body, 200)
	if last["store"] != false {
		t.Fatal("unexpected storage")
	}
	body["previous_response_id"] = last["id"]
	post(env.keyAlpha, body, 404)
	delete(body, "previous_response_id")
	post(env.keyAlpha, body, 400)
}

func TestResponseStorageOptInAndInstructions(t *testing.T) {
	s := new(Server)
	key := responseKey{"owner", "resp"}
	turn := engine.TurnRequest{Messages: []cache.ChatMessage{{Role: "system", Content: "old"}, {Role: "user", Content: "original"}}}
	req := responsesReq{Instructions: "old"}
	res := &engine.TurnResult{Text: "answer"}
	if s.saveResponse(key, req, turn, res) {
		t.Fatal("unexpected opt-in")
	}
	yes := true
	req.Store = &yes
	if !s.saveResponse(key, req, turn, res) {
		t.Fatal("expected storage")
	}
	msgs, err := s.responseMessages("owner", responsesReq{PreviousResponseID: "resp", Instructions: "new"}, []cache.ChatMessage{{Role: "system", Content: "new"}, {Role: "user", Content: "next"}})
	if err != nil || len(msgs) != 4 || msgs[0].Content != "new" || msgs[1].Content != "original" || msgs[2].Content != "answer" || msgs[3].Content != "next" {
		t.Fatalf("unexpected instructions or context: %+v %v", msgs, err)
	}
	turn.Images = []*media.ImageInput{{RemoteURL: "https://example.invalid/only.png"}}
	if s.saveResponse(responseKey{"owner", "image"}, req, turn, res) {
		t.Fatal("image history must not be truncated")
	}
}

func TestResponseHistoryConcurrentBranches(t *testing.T) {
	var h responseHistory
	parent := responseKey{"owner", "parent"}
	h.put(parent, []cache.ChatMessage{{Role: "user", Content: "parent"}})
	var group sync.WaitGroup
	for i := 0; i < 32; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			id := fmt.Sprint(i)
			branch, ok := h.get(parent)
			if !ok || branch[0].Content != "parent" {
				t.Error("parent changed")
				return
			}
			branch[0].Content = id
			key := responseKey{"owner", id}
			h.put(key, branch)
			got, ok := h.get(key)
			if !ok || got[0].Content != id {
				t.Error("branch changed")
			}
		}()
	}
	group.Wait()
}

func TestNamespaceRoundTrip(t *testing.T) {
	tools := []map[string]any{{"type": "namespace", "name": "mcp__audit", "tools": []any{map[string]any{"type": "function", "name": "read_sample"}}}}
	decls, names, err := responseDeclarations(tools)
	if err != nil || len(decls) != 1 || decls[0].Function.Name != "mcp__audit__read_sample" {
		t.Fatal("missing nested tool")
	}
	call := toolproto.ParsedToolCall{ID: "c", Type: "function", Function: toolproto.ParsedFunction{Name: decls[0].Function.Name, Arguments: "{}"}}
	for _, status := range []string{"in_progress", "completed"} {
		item := names.item("f", call, status)
		if item["namespace"] != "mcp__audit" || item["name"] != "read_sample" {
			t.Fatal(item)
		}
		msgs, _, err := normalizeResponsesInput("", []any{item}, 1)
		if err != nil || msgs[0].ToolCalls[0].Function.Name != call.Function.Name {
			t.Fatal("history mapping")
		}
	}
	if _, _, err := responseDeclarations(append(tools, map[string]any{"type": "function", "name": call.Function.Name})); err == nil {
		t.Fatal("ambiguous names")
	}
}

func TestCursorOnlySession(t *testing.T) {
	no := false
	req := responsesReq{Store: &no, PromptCacheKey: "alpha"}
	headers := http.Header{}
	if _, disabled := responsePrefixScope(req, headers); !disabled {
		t.Fatal("default must bypass")
	}
	headers.Set("X-Robin-Prefix-Reuse", "session")
	p, disabled := responsePrefixScope(req, headers)
	if disabled || p == "responses" || strings.Contains(p, "alpha") {
		t.Fatal("missing isolated partition")
	}
	req.PromptCacheKey = "beta"
	if other, _ := responsePrefixScope(req, headers); other == p {
		t.Fatal("session collision")
	}
	req.PromptCacheKey = ""
	if _, disabled := responsePrefixScope(req, headers); !disabled {
		t.Fatal("unscoped reuse")
	}
	headers.Set("X-Session-Id", "alpha")
	if alt, disabled := responsePrefixScope(req, headers); disabled || alt != p {
		t.Fatal("session fallback")
	}
	if new(Server).saveResponse(responseKey{"key", "id"}, req, engine.TurnRequest{}, &engine.TurnResult{}) {
		t.Fatal("snapshot retained")
	}
}

func TestResponseHistoryCompressionAndBudget(t *testing.T) {
	var h responseHistory
	defer func() {
		h.mu.Lock()
		if h.timer != nil {
			h.timer.Stop()
		}
		h.mu.Unlock()
	}()

	smallKey := responseKey{"owner", "small"}
	if !h.put(smallKey, []cache.ChatMessage{{Role: "user", Content: "hello"}}) {
		t.Fatal("small put failed")
	}
	h.mu.Lock()
	smallSnap := h.items[smallKey]
	h.mu.Unlock()
	if smallSnap.compressed {
		t.Fatal("small snapshot should stay uncompressed")
	}

	bigContent := strings.Repeat("tool-output-line-with-repeated-context\n", 4000)
	bigKey := responseKey{"owner", "big"}
	if !h.put(bigKey, []cache.ChatMessage{{Role: "user", Content: bigContent}}) {
		t.Fatal("big put failed")
	}
	h.mu.Lock()
	bigSnap := h.items[bigKey]
	storedBytes := h.storedBytes
	rawBytes := h.bytes
	h.mu.Unlock()
	if !bigSnap.compressed || len(bigSnap.data) >= bigSnap.rawBytes/4 {
		t.Fatalf("expected strong compression: compressed=%v stored=%d raw=%d", bigSnap.compressed, len(bigSnap.data), bigSnap.rawBytes)
	}
	if storedBytes >= rawBytes {
		t.Fatalf("expected storedBytes < rawBytes: stored=%d raw=%d", storedBytes, rawBytes)
	}
	got, ok := h.get(bigKey)
	if !ok || len(got) != 1 || got[0].Content != bigContent {
		t.Fatalf("compressed round-trip mismatch: ok=%v len=%d", ok, len(got))
	}

	// 超出 8 MiB 原文上限时应流式提前拒绝且不破坏已有条目。
	if h.put(responseKey{"owner", "oversize"}, []cache.ChatMessage{{Role: "user", Content: strings.Repeat("z", historyBudget+64)}}) {
		t.Fatal("oversize snapshot must be rejected")
	}
	if _, ok := h.get(bigKey); !ok {
		t.Fatal("existing snapshot lost after rejected oversize put")
	}
}
