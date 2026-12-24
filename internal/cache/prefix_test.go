package cache

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func cleanupPlan(convID string) ContinuationPlan {
	return BuildPlan(PlanInput{
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []ChatMessage{{Role: "user", Content: "hello " + convID}},
		FullPromptLen: 1200,
	})
}

func seedCleanupCursor(t *testing.T, pc *PrefixCache, owner, partition, accountID, convID string) string {
	t.Helper()
	p := cleanupPlan(convID)
	nextHash := p.ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "ok " + convID})
	g := pc.CaptureGuard(owner, accountID)
	if !pc.SaveTurnCursor(owner, partition, accountID, nextHash, convID, []byte("cont-"+convID), g) {
		t.Fatalf("seed failed for account=%s conv=%s", accountID, convID)
	}
	return nextHash
}

func cleanupPermit(accountID, convID string) CleanupPermit {
	return CleanupPermit{AccountID: accountID, ConversationID: convID, ListingVersion: "sha256:list-v1"}
}

func TestCleanupActiveLeaseBlocksAcquire(t *testing.T) {
	pc := NewPrefixCache()
	hash := seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_same")
	lease := pc.AcquireLease("key_a", "chat", hash, map[string]bool{"acc_a": true})
	if lease == nil {
		t.Fatal("expected active lease")
	}
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_same")); ok {
		t.Fatal("active lease must block AcquireCleanup")
	}
	prot := pc.InspectCleanupProtection("acc_a", "conv_same")
	if !prot.Leased || !prot.Protected() {
		t.Fatalf("active lease not reported protected: %+v", prot)
	}
	lease.Invalidate()
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_same")); !ok {
		t.Fatal("invalidated lease must allow cleanup")
	}
}

func TestCleanupExpiredCursorWithoutTraffic(t *testing.T) {
	pc := NewPrefixCache()
	now := time.Now()
	pc.now = func() time.Time { return now }
	seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_use")
	now = now.Add(pc.idleTTL + time.Second)
	if pc.InspectCleanupProtection("acc_a", "conv_use").Protected() {
		t.Fatal("expired cursor still protected")
	}
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_use")); !ok {
		t.Fatal("expired cursor blocked cleanup")
	}
}

func TestCleanupUsableCursorBlocksAcquire(t *testing.T) {
	pc := NewPrefixCache()
	seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_use")
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_use")); ok {
		t.Fatal("usable cursor must block AcquireCleanup")
	}
	prot := pc.InspectCleanupProtection("acc_a", "conv_use")
	if !prot.UsableCursor || !prot.Protected() {
		t.Fatalf("usable cursor not reported protected: %+v", prot)
	}
}

func TestCleanupPendingBlocksLeaseSeedAndCommit(t *testing.T) {
	pc := NewPrefixCache()
	hash := seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_pending")
	permit, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_pending"))
	if ok {
		t.Fatal("usable cursor must block AcquireCleanup")
	}
	pc.AllowCleanupForTest("acc_a", "conv_pending")
	pc.mu.Lock()
	delete(pc.byAccountConv, "acc_a")
	delete(pc.byConvID, "conv_pending")
	delete(pc.byKey, pc.hmacKey("key_a", "chat", hash))
	pc.mu.Unlock()
	permit, ok = pc.AcquireCleanup(cleanupPermit("acc_a", "conv_pending"))
	if !ok {
		t.Fatal("cleanup permit must be acquired when no cursor is present")
	}
	prot := pc.InspectCleanupProtection("acc_a", "conv_pending")
	if !prot.CleanupPending || prot.Generation != permit.Generation {
		t.Fatalf("cleanup_pending not visible: %+v", prot)
	}
	if lease := pc.AcquireLease("key_a", "chat", hash, map[string]bool{"acc_a": true}); lease != nil {
		t.Fatal("AcquireLease must fail while cleanup_pending")
	}
	if lease := pc.AcquireLeaseForKey("key_a", "chat", "acc_a", hash); lease != nil {
		t.Fatal("AcquireLeaseForKey must fail while cleanup_pending")
	}
	nextHash := cleanupPlan("conv_pending").ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "late"})
	g := pc.CaptureGuard("key_a", "acc_a")
	if pc.SaveTurnCursor("key_a", "chat", "acc_a", nextHash, "conv_pending", []byte("late-cont"), g) {
		t.Fatal("SaveTurnCursor must fail while cleanup_pending")
	}
	if pc.SaveTurnCursorForAccount("key_a", "chat", "acc_a", "conv_pending", nextHash, []byte("late-cont"), g) {
		t.Fatal("SaveTurnCursorForAccount must fail while cleanup_pending")
	}
}

func TestCleanupConfirmInvalidatesCursorAndLateCommitCannotResurrect(t *testing.T) {
	pc := NewPrefixCache()
	hash := seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_confirm")
	pc.AllowCleanupForTest("acc_a", "conv_confirm")
	pc.mu.Lock()
	delete(pc.byAccountConv, "acc_a")
	delete(pc.byConvID, "conv_confirm")
	delete(pc.byKey, pc.hmacKey("key_a", "chat", hash))
	pc.mu.Unlock()
	permit, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_confirm"))
	if !ok {
		t.Fatal("AcquireCleanup failed after cursor removal")
	}
	if !pc.ConfirmCleanup(permit) {
		t.Fatal("ConfirmCleanup failed")
	}
	if prot := pc.InspectCleanupProtection("acc_a", "conv_confirm"); prot.UsableCursor || !prot.CleanupPending {
		t.Fatalf("confirmed cleanup must invalidate cursor and stay protected: %+v", prot)
	}
	nextHash := cleanupPlan("conv_confirm").ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "late reply"})
	g := pc.CaptureGuard("key_a", "acc_a")
	if pc.SaveTurnCursor("key_a", "chat", "acc_a", nextHash, "conv_confirm", []byte("late-cont"), g) {
		t.Fatal("SaveTurnCursor must not resurrect confirmed conversation")
	}
	if pc.SaveTurnCursorForAccount("key_a", "chat", "acc_a", "conv_confirm", nextHash, []byte("late-cont"), g) {
		t.Fatal("SaveTurnCursorForAccount must not resurrect confirmed conversation")
	}
	if lease := pc.AcquireLease("key_a", "chat", hash, map[string]bool{"acc_a": true}); lease != nil {
		t.Fatal("late AcquireLease must not resurrect cursor")
	}
}

func TestCleanupCrossAccountSameConversationIsolated(t *testing.T) {
	pc := NewPrefixCache()
	hashA := seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_shared")
	hashB := seedCleanupCursor(t, pc, "key_b", "chat", "acc_b", "conv_shared")
	if hashA != hashB {
		t.Fatalf("test precondition: expected same prefix hash, got %q vs %q", hashA, hashB)
	}
	permit, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_shared"))
	if !ok {
		t.Fatal("account A should be cleanable")
	}
	if !pc.ConfirmCleanup(permit) {
		t.Fatal("confirm A failed")
	}
	protB := pc.InspectCleanupProtection("acc_b", "conv_shared")
	if !protB.UsableCursor || protB.CleanupPending {
		t.Fatalf("account B must remain usable and not cleanup_pending: %+v", protB)
	}
	leaseB := pc.AcquireLeaseForKey("key_b", "chat", "acc_b", hashB)
	if leaseB == nil || leaseB.AccountID != "acc_b" {
		t.Fatal("account B cursor must remain usable after account A cleanup")
	}
	leaseB.Invalidate()
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_shared")); ok {
		t.Fatal("confirmed account A conversation must remain protected against re-acquire")
	}
}

func TestCleanupReleaseKeepProtectedStillBlocks(t *testing.T) {
	pc := NewPrefixCache()
	pc.AllowCleanupForTest("acc_k", "conv_keep")
	permit, ok := pc.AcquireCleanup(cleanupPermit("acc_k", "conv_keep"))
	if !ok {
		t.Fatal("AcquireCleanup failed")
	}
	if !pc.ReleaseCleanup(permit, true) {
		t.Fatal("ReleaseCleanup keepProtected failed")
	}
	prot := pc.InspectCleanupProtection("acc_k", "conv_keep")
	if !prot.CleanupPending || !prot.Protected() {
		t.Fatalf("keepProtected release must remain protected: %+v", prot)
	}
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_k", "conv_keep")); ok {
		t.Fatal("new cleanup must be rejected while keepProtected")
	}
	nextHash := cleanupPlan("conv_keep").ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "late"})
	g := pc.CaptureGuard("key_k", "acc_k")
	if pc.SaveTurnCursor("key_k", "chat", "acc_k", nextHash, "conv_keep", []byte("late-cont"), g) {
		t.Fatal("SaveTurnCursor must fail after keepProtected release")
	}
}

func TestCleanupConcurrentAcquireAtMostOneWins(t *testing.T) {
	pc := NewPrefixCache()
	pc.AllowCleanupForTest("acc_race", "conv_race")
	var wins atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, ok := pc.AcquireCleanup(cleanupPermit("acc_race", "conv_race")); ok {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent AcquireCleanup winners = %d, want 1", got)
	}
}

func TestCleanupConcurrentLifecycleDeadlockFree(t *testing.T) {
	pc := NewPrefixCache()
	pc.AllowCleanupForTest("acc_life", "conv_life")
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 50; j++ {
				pc.InspectCleanupProtection("acc_life", "conv_life")
				if permit, ok := pc.AcquireCleanup(cleanupPermit("acc_life", "conv_life")); ok {
					if j%2 == 0 {
						pc.ConfirmCleanup(permit)
					} else {
						pc.ReleaseCleanup(permit, false)
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}

func TestCleanupInspectDoesNotMutateActiveLease(t *testing.T) {
	pc := NewPrefixCache()
	hash := seedCleanupCursor(t, pc, "key_a", "chat", "acc_a", "conv_inspect")
	lease := pc.AcquireLease("key_a", "chat", hash, map[string]bool{"acc_a": true})
	if lease == nil {
		t.Fatal("expected lease")
	}
	for i := 0; i < 3; i++ {
		prot := pc.InspectCleanupProtection("acc_a", "conv_inspect")
		if !prot.Leased {
			t.Fatal("inspect must keep reporting leased while lease active")
		}
	}
	if !lease.Commit(cleanupPlan("conv_inspect").ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "x"}), "conv_inspect", []byte("cont-next"), 0) {
		t.Fatal("inspect must not invalidate an active lease")
	}
}

func TestCleanupSeedIsAllowedForAnotherConversation(t *testing.T) {
	pc := NewPrefixCache()
	pc.AllowCleanupForTest("acc_a", "conv_one")
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_a", "conv_one")); !ok {
		t.Fatal("AcquireCleanup failed")
	}
	hash := cleanupPlan("conv_two").ComputeNextPrefixHash(ChatMessage{Role: "assistant", Content: "ok"})
	g := pc.CaptureGuard("key_a", "acc_a")
	if !pc.SaveTurnCursor("key_a", "chat", "acc_a", hash, "conv_two", []byte("cont-two"), g) {
		t.Fatal("cleanup_pending on one conversation must not block another conversation in same account")
	}
}

func TestCleanupBlockedBoundedByTTLAndMaxEntries(t *testing.T) {
	pc := NewPrefixCache()
	now := time.Now()
	pc.now = func() time.Time { return now }
	pc.cleanupBlockTTL = 10 * time.Minute
	pc.maxCleanupBlocked = 3

	// 连续确认 5 条清理记录，cleanupBlocked 与配套元数据应受容量上限约束。
	for i := 0; i < 5; i++ {
		cid := "conv_" + string(rune('a'+i))
		permit, ok := pc.AcquireCleanup(cleanupPermit("acc_b", cid))
		if !ok {
			t.Fatalf("AcquireCleanup %s failed", cid)
		}
		if !pc.ConfirmCleanup(permit) {
			t.Fatalf("ConfirmCleanup %s failed", cid)
		}
		now = now.Add(time.Second)
	}
	pc.mu.Lock()
	blockedCount := len(pc.cleanupBlocked)
	listLen := pc.cleanupBlockedList.Len()
	pc.mu.Unlock()
	if blockedCount != 3 || listLen != 3 {
		t.Fatalf("cleanupBlocked size=%d list=%d, want 3", blockedCount, listLen)
	}
	// 最早的 conv_a/conv_b 已被淘汰，最新的 conv_e 仍受保护。
	if pc.InspectCleanupProtection("acc_b", "conv_a").CleanupPending {
		t.Fatal("oldest blocked entry conv_a should have been evicted")
	}
	if !pc.InspectCleanupProtection("acc_b", "conv_e").CleanupPending {
		t.Fatal("newest blocked entry conv_e must remain protected")
	}

	// 超过 TTL 后剩余阻塞条目应自动过期并清理对应代数元数据。
	now = now.Add(11 * time.Minute)
	if pc.InspectCleanupProtection("acc_b", "conv_e").CleanupPending {
		t.Fatal("expired blocked entry conv_e should no longer be protected")
	}
	if _, ok := pc.AcquireCleanup(cleanupPermit("acc_b", "conv_e")); !ok {
		t.Fatal("expired blocked entry should allow re-acquire")
	}
}

func TestPrefixCacheAccountScopedLeaseIsolation(t *testing.T) {
	pc := NewPrefixCache()
	cont := []byte("opaque-continuation-payload")
	if !pc.SaveTurnCursorForAccount("owner_a", "part_a", "acc_1", "conv_1", "hash_1", cont, Guard{}) {
		t.Fatal("SaveTurnCursorForAccount failed")
	}

	// Different owner, partition, or prefixHash on the same account must be rejected.
	if l := pc.AcquireLeaseForKey("owner_b", "part_a", "acc_1", "hash_1"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForKey leaked lease across owners")
	}
	if l := pc.AcquireLeaseForKey("owner_a", "part_b", "acc_1", "hash_1"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForKey leaked lease across partitions")
	}
	if l := pc.AcquireLeaseForKey("owner_a", "part_a", "acc_1", "hash_other"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForKey leaked lease across prefix hashes")
	}
	if l := pc.AcquireLeaseForAccount("owner_b", "part_a", "acc_1", "conv_1", "hash_1"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForAccount leaked lease across owners")
	}
	if l := pc.AcquireLeaseForAccount("owner_a", "part_b", "acc_1", "conv_1", "hash_1"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForAccount leaked lease across partitions")
	}
	if l := pc.AcquireLeaseForAccount("owner_a", "part_a", "acc_1", "conv_1", "hash_other"); l != nil {
		l.Invalidate()
		t.Fatal("AcquireLeaseForAccount leaked lease across prefix hashes")
	}

	// Matching owner, partition, account, and prefixHash succeeds.
	l := pc.AcquireLeaseForKey("owner_a", "part_a", "acc_1", "hash_1")
	if l == nil || l.ConvID != "conv_1" {
		t.Fatalf("expected matching AcquireLeaseForKey to succeed, got %+v", l)
	}
	if !l.Commit("hash_2", "conv_1", cont, 0) {
		t.Fatal("Commit on scoped lease failed")
	}

	l2 := pc.AcquireLeaseForAccount("owner_a", "part_a", "acc_1", "conv_1", "hash_2")
	if l2 == nil || l2.ConvID != "conv_1" {
		t.Fatalf("expected matching AcquireLeaseForAccount to succeed, got %+v", l2)
	}
	l2.Invalidate()
}
