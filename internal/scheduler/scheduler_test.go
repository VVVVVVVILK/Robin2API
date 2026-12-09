package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/store"
)

func TestModelTierRoutingAndDeepProEligibility(t *testing.T) {
	freeAcc := &store.AccountRecord{
		ID: "a_free", Enabled: true, AccessToken: "tok",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "free"},
	}
	plusAcc := &store.AccountRecord{
		ID: "a_plus", Enabled: true, AccessToken: "tok",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "plus"},
	}
	proAcc := &store.AccountRecord{
		ID: "a_pro", Enabled: true, AccessToken: "tok",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	}
	ultraAcc := &store.AccountRecord{
		ID: "a_ultra", Enabled: true, AccessToken: "tok",
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "ultra"},
	}

	if ModelRoutingAllowed(freeAcc, "gemini-neon") {
		t.Fatal("free account must be excluded from gemini-neon")
	}
	if ModelRoutingAllowed(freeAcc, "gemini-carbon") {
		t.Fatal("free account must be excluded from gemini-carbon")
	}
	if ModelRoutingAllowed(plusAcc, "gemini-carbon") {
		t.Fatal("plus account must be excluded from gemini-carbon")
	}
	if !ModelRoutingAllowed(proAcc, "gemini-carbon") {
		t.Fatal("pro account must be eligible for gemini-carbon")
	}
	if !ModelRoutingAllowed(ultraAcc, "gemini-carbon") {
		t.Fatal("ultra account must be eligible for gemini-carbon")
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
