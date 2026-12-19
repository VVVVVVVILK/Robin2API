package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

func TestRootModelsJSONValidAndMatchesHeliumDefaults(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "models.json"))
	if err != nil {
		t.Fatalf("read root models.json: %v", err)
	}
	specs, updatedAt, err := ParseModelsCatalogJSON(raw)
	if err != nil {
		t.Fatalf("ParseModelsCatalogJSON(root models.json): %v", err)
	}
	if updatedAt == "" || len(specs) != 5 {
		t.Fatalf("expected 5 models with updated_at, got len=%d updated_at=%q", len(specs), updatedAt)
	}

	cat := NewModelCatalogSyncer(t.TempDir(), nil, "")
	helium, ok := cat.Lookup("gemini-helium")
	if !ok || helium.ModeCategory != 1 || helium.MinTier != "free" || helium.ContextWindow != 512000 || !helium.Reasoning {
		t.Fatalf("unexpected gemini-helium spec: ok=%v spec=%+v", ok, helium)
	}
	// 历史别名 gemini-hydrogen 必须透明指向 gemini-helium (mode 1)
	aliasSpec, ok := cat.Lookup("gemini-hydrogen")
	if !ok || aliasSpec.ID != "gemini-helium" || aliasSpec.ModeCategory != 1 {
		t.Fatalf("expected gemini-hydrogen alias -> gemini-helium (mode 1), got ok=%v spec=%+v", ok, aliasSpec)
	}
	if spec2, ok := CanonicalModel("models/gemini-hydrogen"); !ok || spec2.ID != "gemini-helium" || spec2.ModeCategory != 1 {
		t.Fatalf("package CanonicalModel alias failed: ok=%v spec=%+v", ok, spec2)
	}
}

func TestRemoteCatalogSyncUpdatesCacheAndGracefullyFallsBack(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"version": 1,
				"updated_at": "2026-12-19",
				"models": [
					{"id": "gemini-auto", "name": "Gemini Auto", "mode_category": -1, "min_tier": "free", "context_window": 128000, "max_tokens": 8192, "reasoning": false},
					{"id": "gemini-lithium", "name": "Gemini Lithium", "mode_category": 1, "min_tier": "free", "context_window": 512000, "max_tokens": 16384, "reasoning": true, "aliases": ["gemini-helium", "gemini-hydrogen"]},
					{"id": "gemini-argon", "name": "Gemini Argon", "mode_category": 9, "min_tier": "plus", "context_window": 512000, "max_tokens": 16384, "reasoning": true},
					{"id": "gemini-neon", "name": "Gemini Neon", "mode_category": 3, "min_tier": "pro", "context_window": 512000, "max_tokens": 16384, "reasoning": true},
					{"id": "gemini-carbon", "name": "Gemini Carbon", "mode_category": 8, "min_tier": "ultra", "context_window": 512000, "max_tokens": 16384, "reasoning": true}
				]
			}`))
		case 1:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"models": [{"id": "bad id with spaces", "mode_category": 1}]}`))
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	dataDir := t.TempDir()
	cat := NewModelCatalogSyncer(dataDir, nil, srv.URL)
	cat.SetHTTPClient(srv.Client())

	if st := cat.Status(); st.Source != "builtin" || st.ModelCount != 5 {
		t.Fatalf("expected builtin initial catalog, got %+v", st)
	}

	// 1. 远程同步成功：新增/改名模型实时生效并落盘缓存
	st, err := cat.SyncNow(context.Background())
	if err != nil {
		t.Fatalf("SyncNow expected success, got %v", err)
	}
	if st.Source != "remote" || st.UpdatedAt != "2026-12-19" || st.ModelCount != 5 || st.LastError != "" {
		t.Fatalf("unexpected synced status: %+v", st)
	}
	if spec, ok := cat.Lookup("gemini-hydrogen"); !ok || spec.ID != "gemini-lithium" || spec.ModeCategory != 1 {
		t.Fatalf("expected renamed alias gemini-hydrogen -> gemini-lithium, got ok=%v spec=%+v", ok, spec)
	}
	if cat.MinTierFor("gemini-argon") != "plus" {
		t.Fatalf("expected gemini-argon min_tier=plus, got %q", cat.MinTierFor("gemini-argon"))
	}
	if _, ok := cat.Lookup("gemini-flash-lite"); ok {
		t.Fatal("removed model gemini-flash-lite should no longer exist after remote sync")
	}

	// 2. 重启加载本地 models_cache.json（无网络时直接恢复上次同步目录）
	reloaded := NewModelCatalogSyncer(dataDir, nil, "http://127.0.0.1:1/unreachable")
	if rs := reloaded.Status(); rs.Source != "cache" || rs.UpdatedAt != "2026-12-19" {
		t.Fatalf("expected cache reload, got %+v", rs)
	}
	if spec, ok := reloaded.Lookup("gemini-lithium"); !ok || spec.ModeCategory != 1 {
		t.Fatalf("reloaded cache missing gemini-lithium: ok=%v spec=%+v", ok, spec)
	}

	// 3. 远程返回非法 JSON 时保留现有目录，不崩溃不清空
	mode.Store(1)
	stBad, err := cat.SyncNow(context.Background())
	if err == nil || stBad.LastError == "" {
		t.Fatalf("expected error for malformed remote models.json, got st=%+v err=%v", stBad, err)
	}
	if _, ok := cat.Lookup("gemini-lithium"); !ok {
		t.Fatal("existing active catalog should remain intact after invalid JSON sync")
	}

	// 4. 远程返回 HTTP 500 时同样优雅回退
	mode.Store(2)
	if _, err := cat.SyncNow(context.Background()); err == nil {
		t.Fatal("expected error for HTTP 500")
	}
	if _, ok := cat.Lookup("gemini-lithium"); !ok {
		t.Fatal("existing active catalog should remain intact after HTTP 500")
	}

	// 5. 全新目录断网时优雅回退内置默认目录
	fresh := NewModelCatalogSyncer(t.TempDir(), nil, "http://127.0.0.1:1/unreachable")
	if _, err := fresh.SyncNow(context.Background()); err == nil {
		t.Fatal("expected dial error on unreachable URL")
	}
	if fs := fresh.Status(); fs.Source != "builtin" {
		t.Fatalf("expected builtin fallback on unreachable sync, got %+v", fs)
	}
	if spec, ok := fresh.Lookup("gemini-helium"); !ok || spec.ModeCategory != 1 {
		t.Fatalf("builtin fallback missing gemini-helium: ok=%v spec=%+v", ok, spec)
	}
}

func TestDynamicMinTierEnforcedByPoolAndEngine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"version": 1,
			"updated_at": "2026-12-20",
			"models": [
				{"id": "gemini-helium", "name": "Gemini Helium", "mode_category": 1, "min_tier": "free", "context_window": 512000, "max_tokens": 16384, "reasoning": true, "aliases": ["gemini-hydrogen"]},
				{"id": "gemini-plus-only", "name": "Gemini Plus", "mode_category": 4, "min_tier": "plus", "context_window": 256000, "max_tokens": 16384, "reasoning": true},
				{"id": "gemini-pro-only", "name": "Gemini Pro", "mode_category": 3, "min_tier": "pro", "context_window": 512000, "max_tokens": 16384, "reasoning": true},
				{"id": "gemini-ultra-only", "name": "Gemini Ultra", "mode_category": 8, "min_tier": "ultra", "context_window": 512000, "max_tokens": 16384, "reasoning": true}
			]
		}`))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_plus",
		Email:        "plus@example.test",
		Enabled:      true,
		AccessToken:  "tok",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "plus"},
	})

	eng := New(st, proxy.NewDialer(""))
	eng.Catalog.SetURL(srv.URL)
	eng.Catalog.SetHTTPClient(srv.Client())
	if _, err := eng.Catalog.SyncNow(context.Background()); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}

	if err := eng.CheckModelEligibility("gemini-helium"); err != nil {
		t.Fatalf("plus account should allow free model gemini-helium, got %v", err)
	}
	if err := eng.CheckModelEligibility("gemini-plus-only"); err != nil {
		t.Fatalf("plus account should allow plus model gemini-plus-only, got %v", err)
	}
	if err := eng.CheckModelEligibility("gemini-pro-only"); err == nil || err.Status != 403 {
		t.Fatalf("plus account must reject pro model gemini-pro-only with 403, got %v", err)
	}
	if err := eng.CheckModelEligibility("gemini-ultra-only"); err == nil || err.Status != 403 {
		t.Fatalf("plus account must reject ultra model gemini-ultra-only with 403, got %v", err)
	}
}
