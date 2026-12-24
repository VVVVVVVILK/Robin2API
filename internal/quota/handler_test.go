package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeUsageReader struct {
	mu             sync.Mutex
	report         UsageReport
	history        UsageHistory
	reportErr      error
	historyErr     error
	reportQueries  []UsageQuery
	historyQueries []UsageQuery
}

func (r *fakeUsageReader) Report(_ context.Context, q UsageQuery) (UsageReport, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reportQueries = append(r.reportQueries, q)
	return r.report, r.reportErr
}

func (r *fakeUsageReader) History(_ context.Context, q UsageQuery) (UsageHistory, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.historyQueries = append(r.historyQueries, q)
	return r.history, r.historyErr
}

func (r *fakeUsageReader) counts() (int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.reportQueries), len(r.historyQueries)
}

type limiterFunc func(context.Context, string) (bool, time.Duration)

func (f limiterFunc) AllowQuery(ctx context.Context, keyID string) (bool, time.Duration) {
	return f(ctx, keyID)
}

func syntheticBusinessAuth(_ context.Context, r *http.Request) (Scope, error) {
	switch r.Header.Get("Authorization") {
	case "Bearer synthetic":
		return Scope{KeyID: "key_demo_alpha", SharedVisible: true}, nil
	case "Bearer beta":
		return Scope{KeyID: "key_demo_beta", SharedVisible: true}, nil
	case "Bearer readonly":
		return Scope{KeyID: "key_demo_read", ReadOnly: true, UsageRead: true, SharedVisible: true}, nil
	default:
		return Scope{}, ErrAPIKeyInvalid
	}
}

func syntheticAdminAuth(_ context.Context, r *http.Request, write bool) error {
	if r.Header.Get("X-Admin") != "yes" {
		return ErrConsoleAuthRequired
	}
	if write && r.Header.Get("X-CSRF-Token") != "yes" {
		return ErrCSRFMismatch
	}
	return nil
}

func allowAdmin(context.Context, *http.Request, bool) error { return nil }

func responseErrorCode(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var body errorEnvelope
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error response: %v; body=%s", err, recorder.Body.String())
	}
	return body.Error.Code
}

func assertTransportSecurity(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", recorder.Header().Get("Cache-Control"))
	}
	if recorder.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", recorder.Header().Get("Content-Type"))
	}
}

func TestUsageHistoryScopeAndNoMetering(t *testing.T) {
	tracking := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)
	reader := &fakeUsageReader{
		report: UsageReport{
			Scope: ScopeSharedPool, Days: 99, Timezone: "UTC", Estimated: true, TrackingSince: &tracking,
			Totals:      UsageCounts{Requests: 2, InputTokens: 108, OutputTokens: 22, CachedTokens: 40, TotalTokens: 130},
			ByModel:     []ModelUsage{{Model: "gemini-neon", Requests: 2, InputTokens: 108, OutputTokens: 22, CachedTokens: 40, TotalTokens: 130, SharePercent: 100}},
			Persistence: UsagePersistence{State: "ok"},
		},
		history: UsageHistory{Daily: []UsageDay{
			{Date: "2026-12-19", Status: "before_tracking", Requests: i64(99), InputTokens: i64(99), OutputTokens: i64(99), CachedTokens: i64(99), TotalTokens: i64(99)},
			{Date: "2026-12-22", Status: "zero", Requests: i64(0), InputTokens: i64(0), OutputTokens: i64(0), CachedTokens: i64(0), TotalTokens: i64(0)},
			{Date: "2026-12-23", Status: "observed", Requests: i64(1), InputTokens: i64(8), OutputTokens: i64(2), CachedTokens: i64(0), TotalTokens: i64(10)},
		}},
	}
	cfg := testConfig()
	cfg.BusinessSharedPoolVisible = false
	svc := NewService(NewMemoryStore(), nil, cfg, newTestClock(tracking))
	h := NewHandler(svc, WithUsageReader(reader), WithBusinessAuthenticator(BusinessAuthenticatorFunc(syntheticBusinessAuth)))

	req := httptest.NewRequest(http.MethodGet, "/v1/usage?days=7", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder := httptest.NewRecorder()
	h.Usage(recorder, req)
	assertTransportSecurity(t, recorder)
	if recorder.Code != 200 {
		t.Fatalf("Usage status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var report UsageReport
	if err := json.Unmarshal(recorder.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Scope != ScopeCurrentKey || report.Days != 7 || report.Timezone != UsageTimezone || report.Totals.TotalTokens != 130 {
		t.Fatalf("Usage response mismatch: %+v", report)
	}
	if containsAny(recorder.Body.String(), "key_demo_alpha", "acc_demo", "email", "raw_upstream") {
		t.Fatalf("Usage leaked private fields: %s", recorder.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage/history?days=14", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder = httptest.NewRecorder()
	h.History(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("History status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var history UsageHistory
	if err := json.Unmarshal(recorder.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if history.Scope != ScopeCurrentKey || history.Days != 14 || history.Timezone != UsageTimezone || len(history.Daily) != 3 {
		t.Fatalf("History response mismatch: %+v", history)
	}
	if history.Daily[0].Requests != nil || history.Daily[0].TotalTokens != nil {
		t.Fatalf("before_tracking counts must be null: %+v", history.Daily[0])
	}
	if history.Daily[1].Requests == nil || *history.Daily[1].Requests != 0 || *history.Daily[2].TotalTokens != 10 {
		t.Fatalf("zero/observed semantics changed: %+v", history.Daily)
	}

	reportCalls, historyCalls := reader.counts()
	if reportCalls != 1 || historyCalls != 1 {
		t.Fatalf("query fanout = report %d history %d", reportCalls, historyCalls)
	}
	if reader.reportQueries[0].KeyID != "key_demo_alpha" || reader.historyQueries[0].KeyID != "key_demo_alpha" {
		t.Fatalf("reader received client-unbound key: %+v %+v", reader.reportQueries, reader.historyQueries)
	}

	for _, days := range []string{"0", "8", "7.0", "", "7&days=14"} {
		req = httptest.NewRequest(http.MethodGet, "/v1/usage?days="+days, nil)
		req.Header.Set("Authorization", "Bearer synthetic")
		recorder = httptest.NewRecorder()
		h.Usage(recorder, req)
		if recorder.Code != 400 || responseErrorCode(t, recorder) != "ROBIN_USAGE_DAYS_INVALID" {
			t.Fatalf("days %q: status=%d body=%s", days, recorder.Code, recorder.Body.String())
		}
		assertTransportSecurity(t, recorder)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/usage?account_id=acc_demo_b", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 400 || responseErrorCode(t, recorder) != "ROBIN_PARAM_INVALID" {
		t.Fatalf("client scope was accepted: %s", recorder.Body.String())
	}
	if reports, histories := reader.counts(); reports != reportCalls || histories != historyCalls {
		t.Fatal("rejected query reached usage Reader")
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.AddCookie(&http.Cookie{Name: "robin2api_console_sid", Value: "synthetic-admin-session"})
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 401 || responseErrorCode(t, recorder) != "ROBIN_APIKEY_INVALID" {
		t.Fatalf("admin cookie accessed /v1: %s", recorder.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer beta")
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 200 || reader.reportQueries[len(reader.reportQueries)-1].KeyID != "key_demo_beta" {
		t.Fatalf("second key scope not server-bound")
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 405 || recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("method handling: %d Allow=%q", recorder.Code, recorder.Header().Get("Allow"))
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage/quota", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder = httptest.NewRecorder()
	h.Quota(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("disabled shared pool status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var disabled View
	_ = json.Unmarshal(recorder.Body.Bytes(), &disabled)
	if disabled.Scope != ScopeNone || disabled.State != StateDisabled || disabled.Windows == nil || len(disabled.Windows) != 0 {
		t.Fatalf("disabled shared pool response: %+v", disabled)
	}
}

func TestReadOnlyScopeAndQueryRateLimit(t *testing.T) {
	reader := &fakeUsageReader{report: UsageReport{ByModel: []ModelUsage{}}}
	cfg := testConfig()
	svc := NewService(NewMemoryStore(), nil, cfg, nil)
	h := NewHandler(svc, WithUsageReader(reader), WithBusinessAuthenticator(BusinessAuthenticatorFunc(syntheticBusinessAuth)))
	req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer readonly")
	recorder := httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 401 {
		t.Fatalf("disabled read-only credential accepted: %s", recorder.Body.String())
	}

	cfg.ReadOnlyCredentialsEnabled = true
	svc = NewService(NewMemoryStore(), nil, cfg, nil)
	h = NewHandler(svc, WithUsageReader(reader), WithBusinessAuthenticator(BusinessAuthenticatorFunc(
		func(context.Context, *http.Request) (Scope, error) {
			return Scope{KeyID: "key_read", ReadOnly: true, UsageRead: false}, nil
		},
	)))
	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 403 || responseErrorCode(t, recorder) != "ROBIN_SCOPE_FORBIDDEN" {
		t.Fatalf("missing usage:read scope: %s", recorder.Body.String())
	}

	h = NewHandler(svc, WithUsageReader(reader), WithBusinessAuthenticator(BusinessAuthenticatorFunc(syntheticBusinessAuth)),
		WithQueryRateLimiter(limiterFunc(func(context.Context, string) (bool, time.Duration) {
			return false, 120 * time.Second
		})))
	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer synthetic")
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 429 || recorder.Header().Get("Retry-After") != "120" || responseErrorCode(t, recorder) != "ROBIN_QUERY_RATE_LIMITED" {
		t.Fatalf("rate limit response: %d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	assertTransportSecurity(t, recorder)
}

func TestBusinessQuotaFreshStaleMissingAndRedaction(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	clock := newTestClock(now)
	provider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		window := syntheticWindow()
		window.WindowID = "acc_demo_a:win_demo_5h"
		window.Label = "alice@example.invalid acc_demo_a"
		return Snapshot{Windows: []Window{window}}, nil
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_demo_a")
	svc := NewService(NewMemoryStore(), provider, cfg, clock)
	h := NewHandler(svc)
	scope := Scope{KeyID: "key_demo_alpha", SharedVisible: true}

	req := httptest.NewRequest(http.MethodGet, "/v1/usage/quota", nil)
	recorder := httptest.NewRecorder()
	h.Quota(recorder, req, scope)
	if recorder.Code != 200 {
		t.Fatalf("fresh quota status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var fresh View
	_ = json.Unmarshal(recorder.Body.Bytes(), &fresh)
	if fresh.State != StateFresh || fresh.Stale || fresh.Windows[0].RemainingPercent == nil || *fresh.Windows[0].RemainingPercent != 62.5 {
		t.Fatalf("fresh quota mismatch: %+v", fresh)
	}
	if containsAny(recorder.Body.String(), "acc_demo_a", "alice@example.invalid", "key_demo_alpha", "last_attempt_at", "last_error") {
		t.Fatalf("business quota leaked internal data: %s", recorder.Body.String())
	}

	clock.Advance(6 * time.Minute)
	provider.setFunc(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, errors.New("raw upstream secret and internal stack")
	})
	req = httptest.NewRequest(http.MethodGet, "/v1/usage/quota", nil)
	recorder = httptest.NewRecorder()
	h.Quota(recorder, req, scope)
	if recorder.Code != 200 {
		t.Fatalf("stale quota must remain 200: %d %s", recorder.Code, recorder.Body.String())
	}
	var stale View
	_ = json.Unmarshal(recorder.Body.Bytes(), &stale)
	if stale.State != StateStale || !stale.Stale || stale.AsOf == nil || !stale.AsOf.Equal(now) || *stale.Windows[0].RemainingPercent != 62.5 {
		t.Fatalf("stale last-good changed: %+v", stale)
	}
	if containsAny(recorder.Body.String(), "raw upstream", "internal stack", "acc_demo_a") {
		t.Fatalf("stale response leaked failure: %s", recorder.Body.String())
	}

	missingProvider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, errors.New("synthetic upstream unavailable")
	})
	missingSvc := NewService(NewMemoryStore(), missingProvider, cfg, newTestClock(now))
	missingHandler := NewHandler(missingSvc)
	req = httptest.NewRequest(http.MethodGet, "/v1/usage/quota", nil)
	recorder = httptest.NewRecorder()
	missingHandler.Quota(recorder, req, scope)
	if recorder.Code != 503 || responseErrorCode(t, recorder) != "ROBIN_QUOTA_UNAVAILABLE" {
		t.Fatalf("missing snapshot response: %d %s", recorder.Code, recorder.Body.String())
	}
	if containsAny(recorder.Body.String(), "acc_demo_a", "synthetic upstream") {
		t.Fatalf("missing error leaked details: %s", recorder.Body.String())
	}
}

func TestAdminRefreshValidationResultsAndQueueError(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	provider := newFakeProvider(func(_ context.Context, account AccountRef, _ int) (Snapshot, error) {
		if account.ID == "acc_demo_b" {
			return Snapshot{}, errors.New("sensitive upstream body")
		}
		return Snapshot{Windows: []Window{syntheticWindow()}}, nil
	})
	cfg := testConfig()
	cfg.Catalog = staticCatalog("acc_demo_a", "acc_demo_b")
	svc := NewService(NewMemoryStore(), provider, cfg, newTestClock(now))
	h := NewHandler(svc, WithAdminAuthenticator(AdminAuthenticatorFunc(syntheticAdminAuth)))

	req := httptest.NewRequest(http.MethodGet, "/api/admin/usage/quota", nil)
	recorder := httptest.NewRecorder()
	h.AdminQuota(recorder, req)
	if recorder.Code != 401 || responseErrorCode(t, recorder) != "ROBIN_CONSOLE_AUTH_REQUIRED" {
		t.Fatalf("admin auth missing: %s", recorder.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/admin/usage/quota", nil)
	req.Header.Set("X-Admin", "yes")
	recorder = httptest.NewRecorder()
	h.AdminQuota(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("admin quota status=%d body=%s", recorder.Code, recorder.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.AddCookie(&http.Cookie{Name: "robin2api_console_sid", Value: "synthetic-admin-session"})
	req.Header.Set("X-Admin", "yes")
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req)
	if recorder.Code != 401 || responseErrorCode(t, recorder) != "ROBIN_APIKEY_INVALID" {
		t.Fatalf("admin session/cookie accessed /v1: %s", recorder.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(`{"account_ids":[],"all_enabled":true}`))
	recorder = httptest.NewRecorder()
	h.Refresh(recorder, req)
	if recorder.Code != 401 || responseErrorCode(t, recorder) != "ROBIN_CONSOLE_AUTH_REQUIRED" {
		t.Fatalf("unauthenticated refresh: %s", recorder.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(`{"account_ids":[],"all_enabled":true}`))
	req.Header.Set("X-Admin", "yes")
	recorder = httptest.NewRecorder()
	h.Refresh(recorder, req)
	if recorder.Code != 403 || responseErrorCode(t, recorder) != "ROBIN_CSRF_MISMATCH" {
		t.Fatalf("CSRF mismatch: %s", recorder.Body.String())
	}

	invalidBodies := []struct {
		body   string
		code   string
		status int
	}{
		{"", "ROBIN_PAYLOAD_NOT_JSON", 400},
		{"{", "ROBIN_PAYLOAD_NOT_JSON", 400},
		{`{"account_ids":[],"all_enabled":false}`, "ROBIN_PARAM_INVALID", 400},
		{`{"account_ids":["acc_demo_a"],"all_enabled":true}`, "ROBIN_PARAM_INVALID", 400},
		{`{"account_ids":["acc_demo_a","acc_demo_a"],"all_enabled":false}`, "ROBIN_PARAM_INVALID", 400},
		{`{"account_ids":["../acc"],"all_enabled":false}`, "ROBIN_PARAM_INVALID", 400},
		{`{"account_ids":["acc_demo_a"],"all_enabled":false,"key_id":"other"}`, "ROBIN_PARAM_INVALID", 400},
		{strings.Repeat(" ", maxRefreshBody+1), "ROBIN_PAYLOAD_OVERFLOW", 413},
	}
	for _, tc := range invalidBodies {
		req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(tc.body))
		req.Header.Set("X-Admin", "yes")
		req.Header.Set("X-CSRF-Token", "yes")
		recorder = httptest.NewRecorder()
		h.Refresh(recorder, req)
		if recorder.Code != tc.status || responseErrorCode(t, recorder) != tc.code {
			t.Fatalf("body %.40q: status=%d body=%s", tc.body, recorder.Code, recorder.Body.String())
		}
		assertTransportSecurity(t, recorder)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(`{"account_ids":[],"all_enabled":true}`))
	req.Header.Set("X-Admin", "yes")
	req.Header.Set("X-CSRF-Token", "yes")
	recorder = httptest.NewRecorder()
	h.Refresh(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("partial refresh status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var report RefreshReport
	if err := json.Unmarshal(recorder.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Total != 2 || report.Success != 1 || !report.Partial || len(report.Results) != 2 || report.Results[1].Error == nil {
		t.Fatalf("partial refresh report: %+v", report)
	}
	if containsAny(recorder.Body.String(), "sensitive upstream body") {
		t.Fatalf("admin refresh leaked raw upstream error: %s", recorder.Body.String())
	}

	allFailProvider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, errors.New("synthetic all failed")
	})
	allFailSvc := NewService(NewMemoryStore(), allFailProvider, cfg, newTestClock(now))
	allFailHandler := NewHandler(allFailSvc, WithAdminAuthenticator(AdminAuthenticatorFunc(allowAdmin)))
	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(`{"account_ids":[],"all_enabled":true}`))
	recorder = httptest.NewRecorder()
	allFailHandler.Refresh(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("all account failures must retain per-item 200: %s", recorder.Body.String())
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &report)
	if report.Total != 2 || report.Success != 0 || !report.Partial || len(report.Results) != 2 {
		t.Fatalf("all failure report: %+v", report)
	}

	queueSvc := NewService(NewMemoryStore(), provider, cfg, newTestClock(now))
	queueSvc.cfg.QueueLimit = 0
	queueSvc.cfg.QueueRetryAfter = 7 * time.Second
	queueSvc.sem <- struct{}{}
	queueSvc.sem <- struct{}{}
	defer func() { <-queueSvc.sem; <-queueSvc.sem }()
	queueHandler := NewHandler(queueSvc, WithAdminAuthenticator(AdminAuthenticatorFunc(allowAdmin)))
	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", strings.NewReader(`{"account_ids":["acc_demo_a"],"all_enabled":false}`))
	recorder = httptest.NewRecorder()
	queueHandler.Refresh(recorder, req)
	if recorder.Code != 429 || recorder.Header().Get("Retry-After") != "7" || responseErrorCode(t, recorder) != "ROBIN_QUOTA_REFRESH_QUEUE_FULL" {
		t.Fatalf("refresh queue response: %d headers=%v body=%s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
}

func TestFeatureDisabledAndUsagePersistenceError(t *testing.T) {
	now := time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)
	provider := newFakeProvider(func(context.Context, AccountRef, int) (Snapshot, error) {
		return Snapshot{}, fmt.Errorf("should not be called")
	})
	cfg := testConfig()
	cfg.DCEnabled = false
	cfg.Catalog = staticCatalog("acc_demo_a")
	svc := NewService(NewMemoryStore(), provider, cfg, newTestClock(now))
	h := NewHandler(svc, WithUsageReader(&fakeUsageReader{}), WithAdminAuthenticator(AdminAuthenticatorFunc(allowAdmin)))
	scope := Scope{KeyID: "key_demo_alpha", SharedVisible: true}

	req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	recorder := httptest.NewRecorder()
	h.Usage(recorder, req, scope)
	if recorder.Code != 503 || responseErrorCode(t, recorder) != "ROBIN_FEATURE_DISABLED" {
		t.Fatalf("disabled Usage: %s", recorder.Body.String())
	}
	req = httptest.NewRequest(http.MethodPost, "/api/admin/usage/quota/refresh", bytes.NewReader([]byte(`{"account_ids":[],"all_enabled":true}`)))
	recorder = httptest.NewRecorder()
	h.Refresh(recorder, req)
	if recorder.Code != 503 || responseErrorCode(t, recorder) != "ROBIN_FEATURE_DISABLED" || provider.callCount("acc_demo_a") != 0 {
		t.Fatalf("disabled Refresh: %s", recorder.Body.String())
	}

	cfg.DCEnabled = true
	cfg.UsageQueryEnabled = false
	svc = NewService(NewMemoryStore(), provider, cfg, newTestClock(now))
	h = NewHandler(svc, WithUsageReader(&fakeUsageReader{}), WithAdminAuthenticator(AdminAuthenticatorFunc(allowAdmin)))
	req = httptest.NewRequest(http.MethodGet, "/v1/usage/history", nil)
	recorder = httptest.NewRecorder()
	h.History(recorder, req, scope)
	if recorder.Code != 503 || responseErrorCode(t, recorder) != "ROBIN_FEATURE_DISABLED" {
		t.Fatalf("usage_query_enabled=false: %s", recorder.Body.String())
	}

	cfg.UsageQueryEnabled = true
	svc = NewService(NewMemoryStore(), provider, cfg, newTestClock(now))
	h = NewHandler(svc, WithUsageReader(&fakeUsageReader{reportErr: errors.New("private storage path")}), WithAdminAuthenticator(AdminAuthenticatorFunc(allowAdmin)))
	req = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	recorder = httptest.NewRecorder()
	h.Usage(recorder, req, scope)
	if recorder.Code != 503 || responseErrorCode(t, recorder) != "ROBIN_USAGE_PERSISTENCE_UNHEALTHY" || containsAny(recorder.Body.String(), "private storage path") {
		t.Fatalf("reader failure response: %s", recorder.Body.String())
	}
}
