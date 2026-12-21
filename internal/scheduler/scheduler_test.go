package scheduler

import (
	"context"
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
