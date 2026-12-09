package cache

import (
	"testing"

	"github.com/vilk/robin2api/internal/toolproto"
)

func TestPrefixCacheSeedHitAndStrictToolCallIDNormalization(t *testing.T) {
	pc := NewPrefixCache()
	pol, _ := toolproto.CompilePolicy([]toolproto.ToolDeclaration{
		{Type: "function", Function: toolproto.FunctionSchema{Name: "get_time"}},
	}, "auto")

	// 第 1 轮：写入初始会话游标
	p1 := BuildPlan(PlanInput{
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []ChatMessage{{Role: "user", Content: "What time is it?"}},
		Policy:        pol,
		FullPromptLen: 2000,
	})
	if !p1.Eligible || !p1.CanSeed || p1.CanHit {
		t.Fatalf("unexpected turn-1 plan: %+v", p1)
	}
	nextHash1 := p1.ComputeNextPrefixHash(ChatMessage{
		Role: "assistant",
		ToolCalls: []toolproto.ParsedToolCall{
			{ID: "call_0123456789abcdef01234567", Type: "function", Function: toolproto.ParsedFunction{Name: "get_time", Arguments: `{"tz":"UTC"}`}},
		},
	})
	g := pc.CaptureGuard("key_1", "acc_1")
	if !pc.SaveTurnCursor("key_1", "chat", "acc_1", nextHash1, "conv-abc", []byte("cont-v1"), g) {
		t.Fatal("SaveTurnCursor failed")
	}

	// 第 2 轮：客户端以无下划线的纯字母数字调用 ID（call<24hex>）回传历史，应正确归一化并命中缓存
	p2 := BuildPlan(PlanInput{
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages: []ChatMessage{
			{Role: "user", Content: "What time is it?"},
			{
				Role: "assistant",
				ToolCalls: []toolproto.ParsedToolCall{
					{ID: "call0123456789abcdef01234567", Type: "function", Function: toolproto.ParsedFunction{Name: "get_time", Arguments: `{ "tz" : "UTC" }`}},
				},
			},
			{Role: "tool", ToolCallID: "call0123456789abcdef01234567", Content: "12:00Z"},
		},
		Policy:        pol,
		FullPromptLen: 4500,
	})
	if !p2.CanHit || p2.PrefixHash != nextHash1 {
		t.Fatalf("expected prefix hash match with normalized strict ID: got %q, want %q", p2.PrefixHash, nextHash1)
	}

	lease := pc.AcquireLease("key_1", "chat", p2.PrefixHash, map[string]bool{"acc_1": true})
	if lease == nil || lease.ConvID != "conv-abc" {
		t.Fatalf("expected lease hit, got %+v", lease)
	}

	// 同一前缀并发分叉请求必须立即未命中，避免并发写游标冲突
	if fork := pc.AcquireLease("key_1", "chat", p2.PrefixHash, map[string]bool{"acc_1": true}); fork != nil {
		t.Fatal("concurrent fork must miss while cursor is leased")
	}

	nextHash2 := p2.ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "It is 12:00 UTC."})
	if !lease.Commit(nextHash2, "conv-abc", []byte("cont-v2"), 3200) {
		t.Fatal("lease.Commit failed")
	}
	snap := pc.Snapshot(true)
	if snap.Hits != 1 || snap.Seeds != 1 || snap.SavedWireBytes != 3200 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
}

func TestPrefixCacheAliasCollisionFailClosed(t *testing.T) {
	// 同一历史中若同时出现 `call_<24hex>` 与 `call<24hex>`，必须主动禁用前缀缓存
	p := BuildPlan(PlanInput{
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages: []ChatMessage{
			{Role: "user", Content: "hi"},
			{
				Role: "assistant",
				ToolCalls: []toolproto.ParsedToolCall{
					{ID: "call_0123456789abcdef01234567", Type: "function", Function: toolproto.ParsedFunction{Name: "a", Arguments: "{}"}},
					{ID: "call0123456789abcdef01234567", Type: "function", Function: toolproto.ParsedFunction{Name: "b", Arguments: "{}"}},
				},
			},
			{Role: "user", Content: "next"},
		},
	})
	if p.Eligible {
		t.Fatal("alias collision in same history must make plan ineligible")
	}
}
