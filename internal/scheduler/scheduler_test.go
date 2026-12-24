package scheduler

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/store"
)

func TestModelTierRoutingAndDeepProEligibility(t *testing.T) {
	mkAcc := func(id, status, tier string) *store.AccountRecord {
		return &store.AccountRecord{
			ID: id, Enabled: true, AccessToken: "tok",
			Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: status, Tier: tier},
		}
	}
	freeAcc := mkAcc("a_free", "ok", "free")
	plusAcc := mkAcc("a_plus", "ok", "plus")
	unknownAcc := mkAcc("a_unknown", "unqueried", "unknown")
	proAcc := mkAcc("a_pro", "ok", "pro")
	ultraAcc := mkAcc("a_ultra", "ok", "ultra")
	ultraProAcc := mkAcc("a_ultra_pro", "ok", "ultra_pro")

	cases := []struct {
		name  string
		acc   *store.AccountRecord
		allow map[string]bool
	}{
		{
			name: "free", acc: freeAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": false, "gemini-carbon": false,
			},
		},
		{
			name: "plus", acc: plusAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": false, "gemini-carbon": false,
			},
		},
		{
			name: "unknown", acc: unknownAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": false, "gemini-carbon": false,
			},
		},
		{
			name: "pro", acc: proAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": true, "gemini-carbon": false,
			},
		},
		{
			name: "ultra", acc: ultraAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": true, "gemini-carbon": true,
			},
		},
		{
			name: "ultra_pro", acc: ultraProAcc,
			allow: map[string]bool{
				"gemini-auto": true, "gemini-flash-lite": true, "gemini-hydrogen": true,
				"gemini-neon": true, "gemini-carbon": true,
			},
		},
	}

	for _, tc := range cases {
		for model, want := range tc.allow {
			if got := ModelRoutingAllowed(tc.acc, model); got != want {
				t.Fatalf("tier=%s model=%s: got %v, want %v", tc.name, model, got, want)
			}
		}
	}

	// 历史残留的 rejected 状态绝不能再拦截或隐藏模型，路由严格以 ConfirmedTier() 为唯一真相源
	proWithStaleRejected := mkAcc("a_pro_stale", "ok", "pro")
	proWithStaleRejected.ModelStates = map[string]store.ModelVerification{
		"gemini-neon": {State: "rejected"},
	}
	if !ModelRoutingAllowed(proWithStaleRejected, "gemini-neon") {
		t.Fatal("stale rejected state must NOT block pro account from gemini-neon")
	}
	if ModelRoutingAllowed(proWithStaleRejected, "gemini-carbon") {
		t.Fatal("pro account must still be excluded from Ultra-only gemini-carbon")
	}
}

func TestAdmissionQueueFIFOAndNonHoLDispatch(t *testing.T) {
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	// Pro 账号允许承接 gemini-neon 与 gemini-carbon
	_, _ = st.UpsertAccount(&store.AccountRecord{
		Email: "pro@example.com", Subject: "sub_pro", Enabled: true, AccessToken: "t1",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	})
	// 免费账号仅承接 gemini-hydrogen
	_, _ = st.UpsertAccount(&store.AccountRecord{
		Email: "free@example.com", Subject: "sub_free", Enabled: true, AccessToken: "t2",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "free"},
	})

	pool := NewAccountPool(st)
	q := NewAdmissionQueue(pool, func() (int, int, int) {
		return 3, 2000, 8
	})

	// 使用 gemini-neon 占满 Pro 账号的两个并发槽位
	g1, err := q.Acquire(context.Background(), "gemini-neon", "", 100)
	if err != nil {
		t.Fatalf("g1 failed: %v", err)
	}
	g2, err := q.Acquire(context.Background(), "gemini-neon", "", 100)
	if err != nil {
		t.Fatalf("g2 failed: %v", err)
	}

	// 第 3 个 gemini-neon 请求应进入等待队列
	proDone := make(chan *Grant, 1)
	go func() {
		g3, err := q.Acquire(context.Background(), "gemini-neon", "", 100)
		if err == nil {
			proDone <- g3
		}
	}()
	time.Sleep(40 * time.Millisecond)

	// 此时 gemini-hydrogen 请求不应被排队的 gemini-neon 阻塞，应立即调度到免费账号
	gFlash, err := q.Acquire(context.Background(), "gemini-hydrogen", "", 100)
	if err != nil {
		t.Fatalf("non-HoL gemini-hydrogen should dispatch immediately on free account: %v", err)
	}
	gFlash.Release()

	// 释放 g1 后，排队中的 gemini-neon 请求应被唤醒并获取槽位
	g1.Release()
	select {
	case g3 := <-proDone:
		if g3 == nil {
			t.Fatal("expected non-nil grant for queued waiter")
		}
		g3.Release()
	case <-time.After(time.Second):
		t.Fatal("queued gemini-neon waiter did not wake after slot release")
	}
	g2.Release()
}

func TestReason8DowngradeCodeAndBackoffBounds(t *testing.T) {
	if code, ok := QuotaDowngradeCode(8); !ok || code != "ROBIN_QUOTA_TRANSIENT" {
		t.Fatalf("expected ROBIN_QUOTA_TRANSIENT for code 8, got %q (%v)", code, ok)
	}
	if code, ok := QuotaDowngradeCode(6); !ok || code != "ROBIN_QUOTA_DEPLETED" {
		t.Fatalf("expected ROBIN_QUOTA_DEPLETED for code 6, got %q (%v)", code, ok)
	}
	d0 := ComputeDowngradeBackoffDelay(0)
	if d0 < 3400*time.Millisecond || d0 > 4600*time.Millisecond {
		t.Fatalf("attempt 0 backoff out of 4000ms±15%% range: %v", d0)
	}
	d1 := ComputeDowngradeBackoffDelay(1)
	if d1 < 7650*time.Millisecond || d1 > 10350*time.Millisecond {
		t.Fatalf("attempt 1 backoff out of 9000ms±15%% range: %v", d1)
	}
}

func TestAdmissionQueueDistinctErrorCodes(t *testing.T) {
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_single", Email: "pro@example.com", Subject: "sub_single", Enabled: true, AccessToken: "t1",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	})
	pool := NewAccountPool(st)

	// 1. waitMs == 0 -> ROBIN_POOL_BUSY
	qBusy := NewAdmissionQueue(pool, func() (int, int, int) { return 1, 0, 1 })
	g, err := qBusy.Acquire(context.Background(), "gemini-neon", "", 100)
	if err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}
	if _, err := qBusy.Acquire(context.Background(), "gemini-neon", "", 100); err == nil {
		t.Fatal("expected ROBIN_POOL_BUSY when waitMs=0")
	} else if qe, ok := IsQueueError(err); !ok || qe.Code != "ROBIN_POOL_BUSY" {
		t.Fatalf("expected ROBIN_POOL_BUSY, got %v", err)
	}
	g.Release()

	// 2. Wait timeout -> ROBIN_QUEUE_TIMEOUT
	qTimeout := NewAdmissionQueue(pool, func() (int, int, int) { return 1, 40, 2 })
	g, err = qTimeout.Acquire(context.Background(), "gemini-neon", "", 100)
	if err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}
	if _, err := qTimeout.Acquire(context.Background(), "gemini-neon", "", 100); err == nil {
		t.Fatal("expected ROBIN_QUEUE_TIMEOUT")
	} else if qe, ok := IsQueueError(err); !ok || qe.Code != "ROBIN_QUEUE_TIMEOUT" {
		t.Fatalf("expected ROBIN_QUEUE_TIMEOUT, got %v", err)
	}
	g.Release()

	// 3. Queue full -> ROBIN_QUEUE_FULL
	qFull := NewAdmissionQueue(pool, func() (int, int, int) { return 1, 500, 1 })
	g, err = qFull.Acquire(context.Background(), "gemini-neon", "", 100)
	if err != nil {
		t.Fatalf("initial acquire failed: %v", err)
	}
	waitErrCh := make(chan error, 1)
	go func() {
		_, wErr := qFull.Acquire(context.Background(), "gemini-neon", "", 100)
		waitErrCh <- wErr
	}()
	time.Sleep(25 * time.Millisecond)
	if _, err := qFull.Acquire(context.Background(), "gemini-neon", "", 100); err == nil {
		t.Fatal("expected ROBIN_QUEUE_FULL")
	} else if qe, ok := IsQueueError(err); !ok || qe.Code != "ROBIN_QUEUE_FULL" {
		t.Fatalf("expected ROBIN_QUEUE_FULL, got %v", err)
	}
	g.Release()
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("first waiter should succeed after release, got %v", wErr)
	}
}

func TestTryReserveQuotaAndWeightAwareSelection(t *testing.T) {
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	futureReset := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	usedHigh := 90.0
	usedLow := 10.0
	gt := 1
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_low_rem", Email: "low@example.com", Subject: "sub_low", Enabled: true, AccessToken: "t1",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Quota: oauth.QuotaInfo{
			Source: "official", Status: "ok",
			UsageRows: []oauth.UsageRow{{GroupType: &gt, RatioMode: "consumed_ratio", ProviderPercent: &usedHigh, ProviderTimestamp: futureReset}},
		},
	})
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_high_rem", Email: "high@example.com", Subject: "sub_high", Enabled: true, AccessToken: "t2",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Quota: oauth.QuotaInfo{
			Source: "official", Status: "ok",
			UsageRows: []oauth.UsageRow{{GroupType: &gt, RatioMode: "consumed_ratio", ProviderPercent: &usedLow, ProviderTimestamp: futureReset}},
		},
	})
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_ultra20", Email: "ultra@example.com", Subject: "sub_u", Enabled: true, AccessToken: "t3",
		UltraMultiplier: 20,
		Subscription:    oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "ultra"},
	})

	pool := NewAccountPool(st)
	// 1. 无 hint 时，ultra(20x, 默认50% => 40) > pro high_rem(90% => 3.6) > pro low_rem(10% => 0.4)。
	r1 := pool.TryReserve("gemini-neon", "", nil)
	if r1 == nil || r1.Account.ID != "acc_ultra20" {
		t.Fatalf("expected ultra20 first, got %+v", r1)
	}
	// 2. 排除 ultra20 后应优先选剩余额度更高的 acc_high_rem。
	r2 := pool.TryReserve("gemini-neon", "", map[string]bool{"acc_ultra20": true})
	if r2 == nil || r2.Account.ID != "acc_high_rem" {
		t.Fatalf("expected acc_high_rem over acc_low_rem, got %+v", r2)
	}
	// 3. 注入内存 hint 反转余额后，应按最新内存快照选号。
	rem5 := 5.0
	rem95 := 95.0
	pool.SetQuotaHintFunc(func(accountID string) AccountQuotaHint {
		switch accountID {
		case "acc_low_rem":
			return AccountQuotaHint{HasData: true, FiveHourRemaining: &rem95}
		case "acc_high_rem":
			return AccountQuotaHint{HasData: true, FiveHourRemaining: &rem5}
		default:
			return AccountQuotaHint{}
		}
	})
	r2.Release()
	r3 := pool.TryReserve("gemini-neon", "", map[string]bool{"acc_ultra20": true})
	if r3 == nil || r3.Account.ID != "acc_low_rem" {
		t.Fatalf("expected hint-boosted acc_low_rem, got %+v", r3)
	}
	r3.Release()
	r1.Release()
}

func TestSubscriptionScheduleWeightMatchesOfficialRatios(t *testing.T) {
	mk := func(tier string, mult int) *store.AccountRecord {
		return &store.AccountRecord{
			UltraMultiplier: mult,
			Subscription:    oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: tier},
		}
	}
	cases := []struct {
		name string
		acc  *store.AccountRecord
		want float64
	}{
		{"free", mk("free", 0), 1},
		{"plus", mk("plus", 0), 2},
		{"pro", mk("pro", 0), 4},
		{"ultra_unset_defaults_to_5x_lower_bound", mk("ultra", 0), 20},
		{"ultra_5x", mk("ultra", 5), 20},
		{"ultra_20x", mk("ultra", 20), 80},
	}
	for _, tc := range cases {
		if got := subscriptionScheduleWeight(tc.acc); got != tc.want {
			t.Fatalf("%s: got weight %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestComputeQuotaCooldownAndQueueWakeup(t *testing.T) {
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	// 1. 无重置时间回退默认 2m。
	if got := ComputeQuotaCooldown(&store.AccountRecord{}, AccountQuotaHint{}, base); got != DefaultQuotaCooldown {
		t.Fatalf("missing reset cooldown=%v, want %v", got, DefaultQuotaCooldown)
	}
	// 2. 重置时间过近钳制到 MinDynamicCooldown (15s)。
	if got := ComputeQuotaCooldown(&store.AccountRecord{}, AccountQuotaHint{HasData: true, NextResetAt: base.Add(3 * time.Second)}, base); got != MinDynamicCooldown {
		t.Fatalf("near reset cooldown=%v, want %v", got, MinDynamicCooldown)
	}
	// 3. 重置时间过远钳制到 MaxDynamicCooldown (30m)。
	if got := ComputeQuotaCooldown(&store.AccountRecord{}, AccountQuotaHint{HasData: true, NextResetAt: base.Add(4 * time.Hour)}, base); got != MaxDynamicCooldown {
		t.Fatalf("far reset cooldown=%v, want %v", got, MaxDynamicCooldown)
	}
	// 4. 在区间内取最早未来时间（忽略过去时间）。
	acc := &store.AccountRecord{
		Quota: oauth.QuotaInfo{
			Refills: []oauth.QuotaRefill{
				{RefillAt: base.Add(-5 * time.Minute).Format(time.RFC3339)},
				{RefillAt: base.Add(7 * time.Minute).Format(time.RFC3339)},
			},
		},
	}
	if got := ComputeQuotaCooldown(acc, AccountQuotaHint{HasData: true, NextResetAt: base.Add(12 * time.Minute)}, base); got != 7*time.Minute {
		t.Fatalf("earliest future reset cooldown=%v, want 7m", got)
	}

	// 5. MarkQuotaCooldown 到期后应主动触发 onCapChange 唤醒 AdmissionQueue。
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_cool", Email: "cool@example.com", Subject: "sub_cool", Enabled: true, AccessToken: "t1",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	})
	pool := NewAccountPool(st)
	q := NewAdmissionQueue(pool, func() (int, int, int) { return 2, 1000, 4 })
	pool.MarkQuotaCooldown("acc_cool", "gemini-neon", 80*time.Millisecond)
	start := time.Now()
	grant, err := q.Acquire(context.Background(), "gemini-neon", "", 64)
	if err != nil {
		t.Fatalf("expected waiter woken after cooldown expiry, got err=%v", err)
	}
	grant.Release()
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("acquired before cooldown elapsed: %v", elapsed)
	}
}

func TestAccountPoolPacingTimerDedupAndClose(t *testing.T) {
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	pool := NewAccountPool(st)
	called := make(chan struct{}, 8)
	pool.SetCapacityCallback(func() {
		select {
		case called <- struct{}{}:
		default:
		}
	})
	// Repeated SetModelPacing on the same key should replace the prior timer rather than firing twice.
	pool.SetModelPacing("acc_p", "gemini-neon", 40*time.Millisecond)
	pool.SetModelPacing("acc_p", "gemini-neon", 80*time.Millisecond)
	select {
	case <-called:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected pacing timer callback")
	}
	select {
	case <-called:
		t.Fatal("expected replaced pacing timer not to fire a second callback")
	case <-time.After(120 * time.Millisecond):
	}

	// Close must stop pending pacing and cooldown timers before they fire.
	pool.SetModelPacing("acc_c", "gemini-neon", 80*time.Millisecond)
	pool.MarkQuotaCooldown("acc_c", "gemini-neon", 80*time.Millisecond)
	pool.Close()
	pool.mu.Lock()
	pacingTimers := len(pool.pacingTimers)
	cooldownTimers := len(pool.cooldownTimers)
	pool.mu.Unlock()
	if pacingTimers != 0 || cooldownTimers != 0 {
		t.Fatalf("expected timers cleared after Close, got pacing=%d cooldown=%d", pacingTimers, cooldownTimers)
	}
	select {
	case <-called:
		t.Fatal("expected no callbacks after Close")
	case <-time.After(140 * time.Millisecond):
	}
}

func TestSmoothWeightedQuotaDistribution(t *testing.T) {
	st, err := store.Open(t.TempDir(), "admin123")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pro", "five", "twenty"} {
		tier, mult := "ultra", 5
		if id == "pro" {
			tier, mult = "pro", 0
		} else if id == "twenty" {
			mult = 20
		}
		_, err = st.UpsertAccount(&store.AccountRecord{ID: id, Email: id + "@example.com", Subject: id, Enabled: true, AccessToken: "token", UltraMultiplier: mult, Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: tier}})
		if err != nil {
			t.Fatal(err)
		}
	}
	p := NewAccountPool(st)
	defer p.Close()
	const m = "gemini-neon"
	p.SetQuotaHintFunc(func(string) AccountQuotaHint {
		if !p.mu.TryLock() {
			t.Fatal("quota callback under lock")
		}
		p.mu.Unlock()
		return AccountQuotaHint{}
	})
	p.SetMinTierFunc(func(string) string {
		if !p.mu.TryLock() {
			t.Fatal("tier callback under lock")
		}
		p.mu.Unlock()
		return "free"
	})
	count := map[string]int{}
	for i := 0; i < 2600; i++ {
		r := p.TryReserve(m, "", nil)
		if r == nil {
			t.Fatal("unexpected wait")
		}
		count[r.Account.ID]++
		r.Release()
	}
	t.Log(count)
	for id, want := range map[string]int{"pro": 100, "five": 500, "twenty": 2000} {
		if count[id] != want {
			t.Fatal(count)
		}
	}
	r := p.TryReserve(m, "pro", nil)
	if r == nil || r.Account.ID != "pro" {
		t.Fatal("lost affinity")
	}
	r.Release()
	p.MarkQuotaCooldown("pro", m, time.Minute)
	r = p.TryReserve(m, "pro", nil)
	if r == nil || r.Account.ID == "pro" {
		t.Fatal("affinity bypassed cooldown")
	}
	r.Release()
	zero := 0.0
	p.SetQuotaHintFunc(func(id string) AccountQuotaHint {
		if id == "twenty" {
			return AccountQuotaHint{HasData: true, WeeklyRemaining: &zero}
		}
		return AccountQuotaHint{}
	})
	for i := 0; i < 30; i++ {
		r = p.TryReserve(m, "", nil)
		if r == nil || r.Account.ID != "five" {
			t.Fatal("exhausted account chosen")
		}
		r.Release()
	}
	now := time.Now()
	h := AccountQuotaHint{HasData: true, FiveHourRemaining: &zero, NextResetAt: now.Add(-time.Second)}
	if _, ok := extractAccountRemainingPercent(nil, h, now); ok {
		t.Fatal("expired hint")
	}
	if scoreAccountCandidate(nil, AccountQuotaHint{HasData: true, NextResetAt: now.Add(time.Minute)}, 0, now) <= scoreAccountCandidate(nil, AccountQuotaHint{}, 0, now) {
		t.Fatal("missing reset boost")
	}
}

func TestV61StickyAndTimerBoundaries(t *testing.T) {
	p := NewAccountPool(nil)
	defer p.Close()
	if stickyKey("a:b", "c") == stickyKey("a", "b:c") {
		t.Fatal("ambiguous session binding")
	}
	for i := 0; i < MaxStickySessions; i++ {
		p.BindSticky("owner", fmt.Sprint(i), "one")
	}
	for i := 0; i < MaxStickySessions; i++ {
		p.BindSticky("owner", fmt.Sprint(i), "two")
	}
	if len(p.sessions) != MaxStickySessions {
		t.Fatal("renewal evicted peer")
	}
	for i := 0; i < MaxStickySessions; i++ {
		if p.StickyAccount("owner", fmt.Sprint(i)) != "two" {
			t.Fatal(i)
		}
	}
	ch := make(chan bool, 2)
	p.SetCapacityCallback(func() { ch <- true })
	p.SetModelPacing("a", "m", 50*time.Millisecond)
	p.mu.Lock()
	p.isBusyOrPacedLocked("a", "m", time.Now().Add(time.Hour))
	p.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("lost wakeup")
	}
	p.Close()
	p.SetModelPacing("a", "m", time.Minute)
	p.MarkQuotaCooldown("a", "m", time.Minute)
	if len(p.pacingTimers)+len(p.cooldownTimers) != 0 {
		t.Fatal("timer after close")
	}
}
