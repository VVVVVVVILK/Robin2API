package quota

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(now time.Time) *testClock { return &testClock{now: now} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type catalogFunc func(context.Context) ([]AccountRef, error)

func (f catalogFunc) EnabledAccounts(ctx context.Context) ([]AccountRef, error) {
	return f(ctx)
}

type fakeProvider struct {
	mu        sync.Mutex
	fn        func(context.Context, AccountRef, int) (Snapshot, error)
	calls     map[string]int
	active    int
	maxActive int
}

func newFakeProvider(fn func(context.Context, AccountRef, int) (Snapshot, error)) *fakeProvider {
	return &fakeProvider{fn: fn, calls: make(map[string]int)}
}

func (p *fakeProvider) Refresh(ctx context.Context, account AccountRef) (Snapshot, error) {
	p.mu.Lock()
	p.calls[account.ID]++
	call := p.calls[account.ID]
	p.active++
	if p.active > p.maxActive {
		p.maxActive = p.active
	}
	fn := p.fn
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()
	return fn(ctx, account, call)
}

func (p *fakeProvider) setFunc(fn func(context.Context, AccountRef, int) (Snapshot, error)) {
	p.mu.Lock()
	p.fn = fn
	p.mu.Unlock()
}

func (p *fakeProvider) callCount(accountID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[accountID]
}

func (p *fakeProvider) peak() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.maxActive
}

func testConfig() Config {
	return Config{
		DCEnabled: true, UsageQueryEnabled: true, BusinessSharedPoolVisible: true,
		CacheTTL: 5 * time.Minute, RefreshTimeout: time.Second, QueueLimit: 8,
		Jitter: func(base time.Duration) time.Duration { return base / 2 },
	}
}

func f64(value float64) *float64 { return &value }
func i64(value int64) *int64     { return &value }

func syntheticWindow() Window {
	return Window{
		WindowID: "win_demo_5h", Label: "合成 5 小时窗口", Kind: "unknown", Unit: "percent",
		RemainingPercent: f64(62.5), Source: SourceProvider, Semantics: "confirmed",
	}
}

func syntheticSnapshot(accountID string, at time.Time) Snapshot {
	return Snapshot{
		SchemaVersion: SchemaVersion, Scope: ScopeAccount, AccountID: accountID,
		State: StateFresh, Source: SourceProvider, AsOf: timePtr(at), ObservedAt: timePtr(at),
		LastAttemptAt: timePtr(at), LastSuccessAt: timePtr(at), Windows: []Window{syntheticWindow()},
	}
}

func staticCatalog(ids ...string) Catalog {
	return catalogFunc(func(context.Context) ([]AccountRef, error) {
		refs := make([]AccountRef, len(ids))
		for i, id := range ids {
			refs[i] = AccountRef{ID: id}
		}
		return refs, nil
	})
}

func TestRefreshNormalizesUnknownAndConfirmedSemantics(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 8, 1, 0, time.UTC)
	clock := newTestClock(now)
	reset := now.Add(5 * time.Hour)
	provider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{
			AccountID: "acc_other", Source: "official",
			Windows: []Window{{
				WindowID: "win_raw", Label: "合成未知窗口", DurationSeconds: i64(300),
				UsedPercent: f64(37.5), RemainingPercent: f64(62.5), ResetAt: &reset,
			}},
		}, nil
	})
	svc := NewService(NewMemoryStore(), provider, testConfig(), clock)
	report, err := svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if report.Success != 1 || !report.Partial {
		t.Fatalf("unexpected report: %+v", report)
	}
	snap := report.Results[0].Snapshot
	if snap == nil || snap.AccountID != "acc_demo_a" || snap.Source != SourceProvider {
		t.Fatalf("account identity/source not enforced: %+v", snap)
	}
	window := snap.Windows[0]
	if window.RemainingPercent != nil || window.UsedPercent != nil || window.ResetAt != nil || window.DurationSeconds != nil {
		t.Fatalf("unconfirmed semantics leaked numeric values: %+v", window)
	}
	if window.Unit != "unknown" || window.Kind != "unknown" || window.Semantics != "unknown" {
		t.Fatalf("unknown fields were guessed: %+v", window)
	}
	if snap.AsOf == nil || !snap.AsOf.Equal(now) || snap.LastAttemptAt == nil || snap.LastSuccessAt == nil {
		t.Fatalf("local snapshot times not recorded: %+v", snap)
	}

	clock.Advance(6 * time.Minute)
	confirmedAt := clock.Now()
	provider.setFunc(func(context.Context, AccountRef, int) (Snapshot, error) {
		window := syntheticWindow()
		window.ResetAt = &reset
		return Snapshot{Windows: []Window{window}}, nil
	})
	report, err = svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_demo_a"}})
	if err != nil {
		t.Fatalf("second Refresh: %v", err)
	}
	window = report.Results[0].Snapshot.Windows[0]
	if window.RemainingPercent == nil || *window.RemainingPercent != 62.5 || window.UsedPercent != nil {
		t.Fatalf("remaining ratio was inverted or lost: %+v", window)
	}
	if window.ResetAt == nil || !window.ResetAt.Equal(reset) {
		t.Fatalf("confirmed reset lost: %+v", window)
	}
	if !report.Results[0].Snapshot.AsOf.Equal(confirmedAt) {
		t.Fatalf("as_of not refreshed locally: %+v", report.Results[0].Snapshot.AsOf)
	}
	_, err = svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_demo_a"}})
	if err != nil || provider.callCount("acc_demo_a") != 2 {
		t.Fatalf("fresh cache caused RPC amplification: calls=%d err=%v", provider.callCount("acc_demo_a"), err)
	}
}

func TestPartialFailuresPreserveFixtureLastGood(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 10, 0, 0, time.UTC)
	clock := newTestClock(now)
	store := NewMemoryStore()
	a := syntheticSnapshot("acc_demo_a", time.Date(2026, 12, 22, 4, 8, 0, 0, time.UTC))
	a.ObservedAt = timePtr(time.Date(2026, 12, 22, 4, 8, 1, 0, time.UTC))
	a.LastAttemptAt = timePtr(time.Date(2026, 12, 22, 4, 8, 1, 0, time.UTC))
	a.LastSuccessAt = timePtr(time.Date(2026, 12, 22, 4, 8, 1, 0, time.UTC))
	cAt := time.Date(2026, 12, 22, 3, 55, 0, 0, time.UTC)
	c := Snapshot{
		SchemaVersion: 1, Scope: ScopeAccount, AccountID: "acc_demo_c", State: StateStale,
		Source: SourcePassive, AsOf: &cAt, LastSuccessAt: &cAt,
		ObservedAt: timePtr(time.Date(2026, 12, 22, 4, 9, 30, 0, time.UTC)),
		Stale:      true, Partial: true,
		Windows: []Window{{
			WindowID: "win_demo_unknown", Label: "合成未知窗口", Kind: "unknown", Unit: "unknown",
			Source: SourcePassive, Semantics: "unknown",
		}},
	}
	if err := store.PutCandidate(a.AccountID, a); err != nil {
		t.Fatal(err)
	}
	if err := store.PutCandidate(c.AccountID, c); err != nil {
		t.Fatal(err)
	}
	provider := newFakeProvider(func(_ context.Context, account AccountRef, _ int) (Snapshot, error) {
		return Snapshot{}, errors.New("raw upstream alice@example.invalid must not escape")
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_demo_a", "acc_demo_b", "acc_demo_c")
	svc := NewService(store, provider, cfg, clock)
	report, err := svc.Refresh(context.Background(), RefreshRequest{AllEnabled: true})
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if report.Total != 3 || report.Success != 1 || !report.Partial || len(report.Results) != 3 {
		t.Fatalf("unexpected partial report: %+v", report)
	}
	if report.Results[1].Snapshot != nil || report.Results[1].Error == nil {
		t.Fatalf("missing account fabricated a snapshot: %+v", report.Results[1])
	}
	if report.Results[2].Snapshot == nil || !report.Results[2].Snapshot.AsOf.Equal(cAt) || !report.Results[2].Snapshot.Stale {
		t.Fatalf("stale last-good not preserved: %+v", report.Results[2])
	}
	if provider.callCount("acc_demo_a") != 0 || provider.callCount("acc_demo_b") != 1 || provider.callCount("acc_demo_c") != 1 {
		t.Fatalf("unexpected account RPC calls: %+v", provider.calls)
	}

	admin, err := svc.AdminSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !admin.Partial || admin.AccountsTotal != 3 || admin.FreshAccounts != 1 || admin.StaleAccounts != 1 || admin.MissingAccounts != 1 {
		t.Fatalf("fixture admin counts mismatch: %+v", admin)
	}
	view, err := svc.Snapshot(context.Background(), Scope{KeyID: "key_demo_alpha", SharedVisible: true})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if view.Scope != ScopeSharedPool || view.State != StateStale || view.Source != SourceMixed || !view.Stale || !view.Partial {
		t.Fatalf("fixture business state mismatch: %+v", view)
	}
	if view.AsOf == nil || !view.AsOf.Equal(cAt) || len(view.Windows) != 0 {
		t.Fatalf("unsafe shared aggregation: %+v", view)
	}
	encoded, _ := json.Marshal(view)
	if string(encoded) == "" || containsAny(string(encoded), "acc_demo_a", "acc_demo_b", "acc_demo_c", "alice@example.invalid") {
		t.Fatalf("business response leaked internal values: %s", encoded)
	}
	if provider.callCount("acc_demo_b") != 1 || provider.callCount("acc_demo_c") != 1 {
		t.Fatalf("polling bypassed failure backoff")
	}
}

func TestPersonalScopeIsolationAndSharedRedaction(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	clock := newTestClock(now)
	provider := newFakeProvider(func(_ context.Context, account AccountRef, _ int) (Snapshot, error) {
		return Snapshot{Windows: []Window{syntheticWindow()}}, nil
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_demo_a", "acc_demo_b")
	cfg.BusinessSharedPoolVisible = false
	cfg.Scopes = scopeResolverFunc(func(_ context.Context, keyID string) ([]AccountRef, error) {
		switch keyID {
		case "key_alpha":
			return []AccountRef{{ID: "acc_demo_a"}}, nil
		case "key_beta":
			return []AccountRef{{ID: "acc_demo_b"}}, nil
		default:
			return nil, nil
		}
	})
	svc := NewService(NewMemoryStore(), provider, cfg, clock)
	alpha, err := svc.Snapshot(context.Background(), Scope{KeyID: "key_alpha", Kind: ScopeCurrentKey, SharedVisible: false})
	if err != nil {
		t.Fatalf("alpha Snapshot: %v", err)
	}
	if alpha.Scope != ScopeCurrentKey || alpha.State != StateFresh || len(alpha.Windows) != 1 {
		t.Fatalf("alpha personal view: %+v", alpha)
	}
	beta, err := svc.Snapshot(context.Background(), Scope{KeyID: "key_beta", Kind: ScopeCurrentKey, SharedVisible: false})
	if err != nil {
		t.Fatalf("beta Snapshot: %v", err)
	}
	if beta.Scope != ScopeCurrentKey || beta.State != StateFresh || len(beta.Windows) != 1 {
		t.Fatalf("beta personal view: %+v", beta)
	}
	if provider.callCount("acc_demo_a") != 1 || provider.callCount("acc_demo_b") != 1 {
		t.Fatalf("personal scopes shared refresh calls: %+v", provider.calls)
	}
	none, err := svc.Snapshot(context.Background(), Scope{KeyID: "key_none", Kind: ScopeCurrentKey})
	if err != nil || none.State != StateMissing || len(none.Windows) != 0 {
		t.Fatalf("unbound key saw another account: %+v err=%v", none, err)
	}
	if provider.callCount("acc_demo_a") != 1 || provider.callCount("acc_demo_b") != 1 {
		t.Fatal("unbound key triggered upstream refresh")
	}

	cfg.BusinessSharedPoolVisible = true
	cfg.Scopes = nil
	sharedSvc := NewService(NewMemoryStore(), provider, cfg, clock)
	view, err := sharedSvc.Snapshot(context.Background(), Scope{KeyID: "key_alpha", SharedVisible: true})
	if err != nil || view.Scope != ScopeSharedPool {
		t.Fatalf("shared Snapshot: %+v err=%v", view, err)
	}
	encoded, _ := json.Marshal(view)
	if containsAny(string(encoded), "acc_demo_a", "acc_demo_b", "key_alpha", "key_beta") {
		t.Fatalf("shared view leaked account/key: %s", encoded)
	}
}

type scopeResolverFunc func(context.Context, string) ([]AccountRef, error)

func (f scopeResolverFunc) ResolveAccounts(ctx context.Context, keyID string) ([]AccountRef, error) {
	return f(ctx, keyID)
}

func TestPassiveObservationKeepsProviderFreshnessAndIsolatesWindow(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	clock := newTestClock(now)
	store := NewMemoryStore()
	providerSnap := syntheticSnapshot("acc_demo_a", now)
	providerSnap.Windows = []Window{
		syntheticWindow(),
		{
			WindowID: "win_demo_daily", Label: "合成每日窗口", Kind: "unknown", Unit: "unknown",
			Source: SourceProvider, Semantics: "unknown",
		},
	}
	if err := store.PutCandidate("acc_demo_a", providerSnap); err != nil {
		t.Fatal(err)
	}
	provider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, errors.New("must not refresh")
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_demo_a")
	svc := NewService(store, provider, cfg, clock)

	observedAt := now.Add(8 * time.Second)
	weekly := Window{
		WindowID: "win_demo_5h", Label: "合成 5 小时窗口", Kind: "unknown", Unit: "percent",
		RemainingPercent: f64(80), Source: SourcePassive, Semantics: "confirmed",
	}
	updated, err := svc.RecordPassive(context.Background(), "acc_demo_a", observedAt, []Window{weekly})
	if err != nil {
		t.Fatalf("RecordPassive: %v", err)
	}
	if updated.Source != SourceMixed || updated.State != StateFresh || updated.Stale || updated.AsOf == nil || !updated.AsOf.Equal(now) {
		t.Fatalf("passive changed provider freshness: %+v", updated)
	}
	if updated.ObservedAt == nil || !updated.ObservedAt.Equal(observedAt) || updated.LastSuccessAt == nil || !updated.LastSuccessAt.Equal(now) {
		t.Fatalf("passive did not update observed_at only: %+v", updated)
	}
	if len(updated.Windows) != 2 {
		t.Fatalf("passive window fusion changed cardinality: %+v", updated.Windows)
	}
	if updated.Windows[0].Source != SourcePassive || updated.Windows[0].RemainingPercent == nil || *updated.Windows[0].RemainingPercent != 80 {
		t.Fatalf("matching passive window not merged: %+v", updated.Windows[0])
	}
	if updated.Windows[1].Semantics != "unknown" || updated.Windows[1].RemainingPercent != nil {
		t.Fatalf("other provider window was modified: %+v", updated.Windows[1])
	}
	if provider.callCount("acc_demo_a") != 0 {
		t.Fatal("passive observation triggered provider RPC")
	}

	view, err := svc.Snapshot(context.Background(), Scope{KeyID: "key_demo_alpha", SharedVisible: true})
	if err != nil || view.State != StateFresh || provider.callCount("acc_demo_a") != 0 {
		t.Fatalf("fresh provider cache was refreshed: %+v err=%v calls=%d", view, err, provider.callCount("acc_demo_a"))
	}

	// Confirm an expired provider snapshot stays stale after passive observation.
	clock.Advance(6 * time.Minute)
	updated, err = svc.RecordPassive(context.Background(), "acc_demo_a", clock.Now(), []Window{weekly})
	if err != nil {
		t.Fatalf("expired RecordPassive: %v", err)
	}
	if !updated.Stale || updated.State != StateStale {
		t.Fatalf("expired provider was re-labeled fresh by passive: %+v", updated)
	}
}

func TestAggregationRejectsMixedDimensions(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	resetA := now.Add(5 * time.Hour)
	resetB := now.AddDate(0, 0, 1)
	makeResult := func(id, unit string, remaining, total float64, reset *time.Time) accountResult {
		snap := syntheticSnapshot(id, now)
		snap.Windows = []Window{{
			WindowID: "win_shared", Label: "同一合成窗口", Kind: "5h", Unit: unit,
			Remaining: f64(remaining), Total: f64(total), RemainingPercent: f64(remaining * 100 / total),
			ResetAt: reset, Source: SourceProvider, Semantics: "confirmed",
		}}
		return accountResult{ref: AccountRef{ID: id}, snap: snap, hasGood: true}
	}
	mixed := buildView(ScopeSharedPool, []accountResult{
		makeResult("acc_a", "tokens", 40, 100, &resetA),
		makeResult("acc_b", "requests", 60, 200, &resetA),
	})
	if len(mixed.Windows) != 0 || !mixed.Partial {
		t.Fatalf("cross-unit sum was performed: %+v", mixed)
	}
	mismatchedID := makeResult("acc_b", "tokens", 60, 200, &resetA)
	mismatchedID.snap.Windows[0].WindowID = "win_other"
	mismatched := buildView(ScopeSharedPool, []accountResult{
		makeResult("acc_a", "tokens", 40, 100, &resetA), mismatchedID,
	})
	if len(mismatched.Windows) != 0 {
		t.Fatalf("cross-window sum was performed: %+v", mismatched)
	}
	aggregated := buildView(ScopeSharedPool, []accountResult{
		makeResult("acc_a", "tokens", 40, 100, &resetA),
		makeResult("acc_b", "tokens", 60, 200, &resetB),
	})
	if len(aggregated.Windows) != 1 || aggregated.Windows[0].Remaining == nil || *aggregated.Windows[0].Remaining != 100 || *aggregated.Windows[0].Total != 300 {
		t.Fatalf("same-window absolute aggregation failed: %+v", aggregated)
	}
	if aggregated.Windows[0].RemainingPercent == nil || math.Abs(*aggregated.Windows[0].RemainingPercent-100.0/3) > 0.0001 {
		t.Fatalf("aggregate percent invalid: %+v", aggregated.Windows[0])
	}
	if aggregated.Windows[0].ResetAt != nil {
		t.Fatalf("cross-day reset was guessed: %+v", aggregated.Windows[0])
	}
}

func TestSingleflightAndGlobalConcurrency(t *testing.T) {
	clock := newTestClock(time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC))
	started := make(chan string, 3)
	release := make(chan struct{})
	provider := newFakeProvider(func(ctx context.Context, account AccountRef, _ int) (Snapshot, error) {
		started <- account.ID
		select {
		case <-release:
			return Snapshot{Windows: []Window{syntheticWindow()}}, nil
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		}
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_a", "acc_b", "acc_c")
	svc := NewService(NewMemoryStore(), provider, cfg, clock)
	type outcome struct {
		report RefreshReport
		err    error
	}
	allDone := make(chan outcome, 1)
	duplicateDone := make(chan outcome, 1)
	go func() {
		report, err := svc.Refresh(context.Background(), RefreshRequest{AllEnabled: true})
		allDone <- outcome{report: report, err: err}
	}()
	go func() {
		report, err := svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_a"}})
		duplicateDone <- outcome{report: report, err: err}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("two refreshes did not start")
		}
	}
	select {
	case id := <-started:
		t.Fatalf("third account %s exceeded global concurrency", id)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	all := <-allDone
	duplicate := <-duplicateDone
	if all.err != nil || duplicate.err != nil || all.report.Success != 3 || duplicate.report.Success != 1 {
		t.Fatalf("refresh failures: all=%+v/%v duplicate=%+v/%v", all.report, all.err, duplicate.report, duplicate.err)
	}
	for _, id := range []string{"acc_a", "acc_b", "acc_c"} {
		if provider.callCount(id) != 1 {
			t.Fatalf("singleflight did not merge %s: calls=%d", id, provider.callCount(id))
		}
	}
	if provider.peak() != 2 {
		t.Fatalf("global concurrency = %d, want 2", provider.peak())
	}
}

func TestRefreshQueueFull(t *testing.T) {
	clock := newTestClock(time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC))
	release := make(chan struct{})
	started := make(chan string, 3)
	provider := newFakeProvider(func(ctx context.Context, account AccountRef, _ int) (Snapshot, error) {
		started <- account.ID
		select {
		case <-release:
			return Snapshot{Windows: []Window{syntheticWindow()}}, nil
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		}
	})
	cfg := testConfig()
	cfg.QueueLimit = 1
	svc := NewService(NewMemoryStore(), provider, cfg, clock)
	var wg sync.WaitGroup
	for _, id := range []string{"acc_a", "acc_b", "acc_c"} {
		id := id
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{id}})
		}()
	}
	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("refresh workers did not start")
		}
	}
	deadline := time.Now().Add(time.Second)
	for {
		svc.queueMu.Lock()
		queued := svc.queued
		svc.queueMu.Unlock()
		if queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("third refresh did not enter bounded queue")
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	_, err := svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_d"}})
	apiErr, ok := asAPIError(err)
	if !ok || apiErr.Code != "ROBIN_QUOTA_REFRESH_QUEUE_FULL" || apiErr.HTTPStatus != 429 {
		t.Fatalf("queue overflow error = %v", err)
	}
	close(release)
	wg.Wait()
	if provider.callCount("acc_d") != 0 || provider.peak() != 2 {
		t.Fatalf("overflow request reached provider or exceeded cap")
	}
}

func TestTimeoutBackoffJitterAndSuccessReset(t *testing.T) {
	clock := newTestClock(time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC))
	provider := newFakeProvider(func(ctx context.Context, _ AccountRef, call int) (Snapshot, error) {
		if call == 1 {
			<-ctx.Done()
			return Snapshot{}, ctx.Err()
		}
		return Snapshot{Windows: []Window{syntheticWindow()}}, nil
	})
	cfg := testConfig()
	cfg.RefreshTimeout = 20 * time.Millisecond
	cfg.BackoffBase = time.Second
	cfg.BackoffMax = 30 * time.Second
	svc := NewService(NewMemoryStore(), provider, cfg, clock)
	req := RefreshRequest{AccountIDs: []string{"acc_a"}}
	report, err := svc.Refresh(context.Background(), req)
	if err != nil || report.Success != 0 || provider.callCount("acc_a") != 1 {
		t.Fatalf("timeout result: %+v err=%v", report, err)
	}
	_, _ = svc.Refresh(context.Background(), req)
	clock.Advance(499 * time.Millisecond)
	_, _ = svc.Refresh(context.Background(), req)
	if provider.callCount("acc_a") != 1 {
		t.Fatalf("timeout caused immediate blind retry")
	}
	clock.Advance(time.Millisecond)
	report, err = svc.Refresh(context.Background(), req)
	if err != nil || report.Success != 1 || provider.callCount("acc_a") != 2 {
		t.Fatalf("retry after jitter failed: %+v err=%v", report, err)
	}
	clock.Advance(6 * time.Minute)
	report, err = svc.Refresh(context.Background(), req)
	if err != nil || report.Success != 1 || provider.callCount("acc_a") != 3 {
		t.Fatalf("success did not reset backoff: %+v err=%v", report, err)
	}
}

func TestCandidateFailureKeepsStoredLastGood(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	clock := newTestClock(now)
	base := NewMemoryStore()
	old := syntheticSnapshot("acc_a", now.Add(-10*time.Minute))
	if err := base.PutCandidate("acc_a", old); err != nil {
		t.Fatal(err)
	}
	store := &failPutStore{MemoryStore: base}
	store.fail.Store(true)
	provider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		window := syntheticWindow()
		window.RemainingPercent = f64(1)
		return Snapshot{Windows: []Window{window}}, nil
	})
	svc := NewService(store, provider, testConfig(), clock)
	report, err := svc.Refresh(context.Background(), RefreshRequest{AccountIDs: []string{"acc_a"}})
	if err != nil || report.Success != 0 || report.Results[0].Snapshot == nil {
		t.Fatalf("candidate failure result: %+v err=%v", report, err)
	}
	if got := *report.Results[0].Snapshot.Windows[0].RemainingPercent; got != 62.5 {
		t.Fatalf("last-good overwritten: %v", got)
	}
	stored, found, getErr := base.Get("acc_a")
	if getErr != nil || !found || *stored.Windows[0].RemainingPercent != 62.5 || stored.LastError != nil {
		t.Fatalf("failed candidate changed active store: %+v found=%v err=%v", stored, found, getErr)
	}
}

type failPutStore struct {
	*MemoryStore
	fail atomicBool
}

type atomicBool struct {
	mu    sync.Mutex
	value bool
}

func (b *atomicBool) Store(value bool) {
	b.mu.Lock()
	b.value = value
	b.mu.Unlock()
}

func (b *atomicBool) Load() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.value
}

func (s *failPutStore) PutCandidate(accountID string, snap Snapshot) error {
	if s.fail.Load() {
		return errors.New("synthetic disk failure")
	}
	return s.MemoryStore.PutCandidate(accountID, snap)
}

func TestFileStoreAccountIsolationAndRestart(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	for _, id := range []string{"acc_a", "acc_b"} {
		if err := store.PutCandidate(id, syntheticSnapshot(id, now)); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reopened.path("acc_a"), []byte("{synthetic-corruption"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reopened.Get("acc_a"); err == nil {
		t.Fatal("corrupt account snapshot was accepted")
	}
	b, found, err := reopened.Get("acc_b")
	if err != nil || !found || b.AccountID != "acc_b" || *b.Windows[0].RemainingPercent != 62.5 {
		t.Fatalf("account A corruption affected B: %+v found=%v err=%v", b, found, err)
	}
}

func TestFileStorePerAccountCorruptionPersistsAcrossHealthyWrites(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	if err := st.PutCandidate("acc_a", syntheticSnapshot("acc_a", now)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(st.path("acc_a"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Get("acc_a"); err == nil {
		t.Fatal("expected corrupt acc_a error")
	}
	if st.Health().State != "degraded" {
		t.Fatalf("expected degraded after corrupt read, got %+v", st.Health())
	}
	// Writing healthy acc_b must not mask acc_a corruption.
	if err := st.PutCandidate("acc_b", syntheticSnapshot("acc_b", now)); err != nil {
		t.Fatal(err)
	}
	if st.Health().State != "degraded" {
		t.Fatalf("healthy write to acc_b cleared degraded state from acc_a: %+v", st.Health())
	}
	// Repairing acc_a restores ok state.
	if err := st.PutCandidate("acc_a", syntheticSnapshot("acc_a", now)); err != nil {
		t.Fatal(err)
	}
	if st.Health().State != "ok" {
		t.Fatalf("expected ok after repairing acc_a, got %+v", st.Health())
	}
}

func TestWarmCacheAndExpiredResetAtPreservedInCachedSnapshot(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenFileStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	expiredReset := base.Add(-15 * time.Minute)
	rem := 0.0
	used := 100.0
	snap := Snapshot{
		SchemaVersion: SchemaVersion,
		Scope:         ScopeAccount,
		AccountID:     "acc_exp",
		State:         StateFresh,
		ObservedAt:    &base,
		AsOf:          &base,
		Windows: []Window{{
			WindowID:         "gxu_1",
			Label:            "5h额度",
			Kind:             "gxu_usage",
			Unit:             "percent",
			Source:           SourceProvider,
			Semantics:        "confirmed",
			RemainingPercent: &rem,
			UsedPercent:      &used,
			ResetAt:          &expiredReset,
		}},
	}
	if err := st.PutCandidate("acc_exp", snap); err != nil {
		t.Fatal(err)
	}
	clk := newTestClock(base)
	prov := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, errors.New("must not refresh")
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_exp")
	svc := NewService(st, prov, cfg, clk)
	svc.WarmCache(context.Background())

	cached, ok := svc.CachedAccountSnapshot("acc_exp")
	if !ok || len(cached.Windows) != 1 || cached.Windows[0].ResetAt == nil || !cached.Windows[0].ResetAt.Equal(expiredReset) {
		t.Fatalf("WarmCache should retain original expired ResetAt, got ok=%v snap=%+v", ok, cached)
	}
	view, err := svc.AdminSnapshot(context.Background())
	if err != nil {
		t.Fatalf("AdminSnapshot: %v", err)
	}
	if len(view.Accounts) != 1 || len(view.Accounts[0].Windows) != 1 || view.Accounts[0].Windows[0].ResetAt != nil {
		t.Fatalf("materialized AdminSnapshot should strip expired gxu_usage ResetAt, got %+v", view.Accounts)
	}
	cachedAfter, ok := svc.CachedAccountSnapshot("acc_exp")
	if !ok || len(cachedAfter.Windows) != 1 || cachedAfter.Windows[0].ResetAt == nil || !cachedAfter.Windows[0].ResetAt.Equal(expiredReset) {
		t.Fatalf("AdminSnapshot must keep unstripped ResetAt in memCache, got %+v", cachedAfter)
	}
}

func containsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if needle != "" && len(value) >= len(needle) {
			for i := 0; i+len(needle) <= len(value); i++ {
				if value[i:i+len(needle)] == needle {
					return true
				}
			}
		}
	}
	return false
}
