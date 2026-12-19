package updater

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCompareSemVer(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v1.2.1", "v1.2.0", 1},
		{"v1.10.0", "v1.2.0", 1},
		{"v2.0.0", "v1.9.9", 1},
		{"1.2.0", "v1.2.0", 0},
		{"V1.2.0", "1.2.0", 0},
		{"v1.2.0", "v1.2.1", -1},
		{"v1.1.9", "v1.2.0", -1},
		{"v1.2.1-beta.1", "v1.2.0", 1},
		{"robin2api-v1.2.4", "v1.2.3", 1},
		{"robin2api-v1.2.4", "v1.2.4", 0},
		{"release-2.0.1", "v1.9.9", 1},
	}
	for _, tc := range cases {
		if got := CompareSemVer(tc.a, tc.b); got != tc.want {
			t.Fatalf("CompareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestResolveRepoFromEnv(t *testing.T) {
	t.Setenv("ROBIN_UPDATE_REPO", "")
	if got := ResolveRepoFromEnv(); got != "" {
		t.Fatalf("expected empty repo when ROBIN_UPDATE_REPO='', got %q", got)
	}
	t.Setenv("ROBIN_UPDATE_REPO", "custom/repo/")
	if got := ResolveRepoFromEnv(); got != "custom/repo" {
		t.Fatalf("expected trimmed custom/repo, got %q", got)
	}
}

func TestCheckerHasUpdateCacheAndThrottle(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/VVVVVVVILK/Robin2API/releases/latest" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":     "v1.3.0",
			"name":         "Robin2API v1.3.0",
			"body":         "- 新增更新提醒\n- 修复覆盖安装问题",
			"html_url":     "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.3.0",
			"published_at": "2026-12-17T08:00:00Z",
			"draft":        false,
			"prerelease":   false,
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	c := NewChecker("1.2.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.nowFunc = func() time.Time { return now }

	st := c.Check(context.Background(), false)
	if !st.HasUpdate || st.LatestVersion != "v1.3.0" || st.CurrentVersion != "v1.2.0" {
		t.Fatalf("expected HasUpdate=true v1.3.0, got %+v", st)
	}
	if st.ReleaseNotes == "" || st.ReleaseURL != "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.3.0" {
		t.Fatalf("unexpected release metadata: %+v", st)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 network hit, got %d", hits.Load())
	}

	// 6 小时内非强制检查复用缓存
	now = now.Add(time.Hour)
	st2 := c.Check(context.Background(), false)
	if hits.Load() != 1 || !st2.HasUpdate {
		t.Fatalf("expected cached status without network hit, hits=%d st=%+v", hits.Load(), st2)
	}
	if cached := c.CachedStatus(); !cached.HasUpdate || cached.LatestVersion != "v1.3.0" {
		t.Fatalf("unexpected CachedStatus: %+v", cached)
	}

	// 手动强制检查：首次放行，30 秒内二次触发节流
	st3 := c.Check(context.Background(), true)
	if st3.Throttled || hits.Load() != 2 {
		t.Fatalf("first manual check should hit network, hits=%d st=%+v", hits.Load(), st3)
	}
	now = now.Add(10 * time.Second)
	st4 := c.Check(context.Background(), true)
	if !st4.Throttled || hits.Load() != 2 {
		t.Fatalf("second manual check within 30s should be throttled, hits=%d st=%+v", hits.Load(), st4)
	}
}

func TestCheckerNoUpdateAndSkipPrerelease(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":   "v1.2.0",
				"draft":      false,
				"prerelease": false,
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":   "v1.9.0-rc1",
				"draft":      false,
				"prerelease": true,
			})
		}
	}))
	defer srv.Close()

	c := NewChecker("1.2.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.manualThrottle = 0

	if st := c.Check(context.Background(), true); st.HasUpdate {
		t.Fatalf("same version must report HasUpdate=false, got %+v", st)
	}
	mode.Store(1)
	if st := c.Check(context.Background(), true); st.HasUpdate {
		t.Fatalf("prerelease must be skipped, got %+v", st)
	}
}

func TestCheckerTimeoutAndErrorGracefulDegrade(t *testing.T) {
	// 1. 双通道均失败（主通道 HTTP 403 限流 + 备用通道 503）：暴露真实 LastError、HasUpdate=false 且 CheckedAt 为零值
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/VVVVVVVILK/Robin2API/releases/latest" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()

	c := NewChecker("1.2.4", DefaultRepo, errSrv.Client(), nil)
	c.apiBase = errSrv.URL
	c.webBase = errSrv.URL
	st := c.Check(context.Background(), true)
	if st.HasUpdate || st.CurrentVersion != "v1.2.4" || !st.Enabled {
		t.Fatalf("expected failed status without HasUpdate, got %+v", st)
	}
	if st.LastError == "" {
		t.Fatalf("expected non-empty LastError when both channels fail, got %+v", st)
	}
	if !st.CheckedAt.IsZero() {
		t.Fatalf("expected CheckedAt.IsZero()==true when no prior success cache exists, got %v", st.CheckedAt)
	}

	// 2. 超时优雅降级且暴露超时错误，不阻塞调用方
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	c2 := NewChecker("1.2.4", DefaultRepo, slowSrv.Client(), nil)
	c2.apiBase = slowSrv.URL
	c2.webBase = slowSrv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	st2 := c2.Check(ctx, false)
	if time.Since(start) > time.Second {
		t.Fatalf("timeout check blocked too long: %v", time.Since(start))
	}
	if st2.HasUpdate || st2.CurrentVersion != "v1.2.4" || st2.LastError == "" || !st2.CheckedAt.IsZero() {
		t.Fatalf("expected graceful degrade with LastError and zero CheckedAt on timeout, got %+v", st2)
	}
}

func TestCheckerHTTP403FallsBackToRedirect302AndPrimaryFollowsRedirect(t *testing.T) {
	// 1. 主通道返回 HTTP 403 限流 -> 自动降级到 releases/latest 302 跳转并正确解析新版
	var apiHits, webHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/VVVVVVVILK/Robin2API/releases/latest":
			apiHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/VVVVVVVILK/Robin2API/releases/latest":
			webHits.Add(1)
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.3.0")
			w.WriteHeader(http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewChecker("1.2.4", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL

	st := c.Check(context.Background(), true)
	if apiHits.Load() != 1 || webHits.Load() != 1 {
		t.Fatalf("expected 1 api hit and 1 redirect fallback hit, got api=%d web=%d", apiHits.Load(), webHits.Load())
	}
	if !st.HasUpdate || st.LatestVersion != "v1.3.0" || st.Source != "github_redirect" || st.LastError != "" {
		t.Fatalf("expected redirect fallback success v1.3.0, got %+v", st)
	}
	if st.ReleaseURL != "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.3.0" || st.CheckedAt.IsZero() {
		t.Fatalf("unexpected redirect release metadata: %+v", st)
	}

	// 2. 主通道遇到 301 重定向（如仓库改名）必须正常跟随，不被兜底通道的禁用重定向污染
	redirAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/VVVVVVVILK/Robin2API/releases/latest":
			w.Header().Set("Location", "/repos/VVVVVVVILK/Robin2API-New/releases/latest")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/repos/VVVVVVVILK/Robin2API-New/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "robin2api-v1.3.2",
				"name":     "Robin2API v1.3.2",
				"body":     "renamed repo release",
				"html_url": "https://github.com/VVVVVVVILK/Robin2API/releases/tag/robin2api-v1.3.2",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer redirAPI.Close()

	c2 := NewChecker("1.2.4", DefaultRepo, redirAPI.Client(), nil)
	c2.apiBase = redirAPI.URL
	c2.webBase = redirAPI.URL
	st2 := c2.Check(context.Background(), true)
	if !st2.HasUpdate || st2.LatestVersion != "v1.3.2" || st2.Source != "github_api" || st2.LastError != "" {
		t.Fatalf("expected primary API to follow 301 redirect and parse prefixed tag, got %+v", st2)
	}
}

func TestStatusOrRefreshAutoFetchesWhenUncachedOrExpired(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		tag := "v1.2.2"
		if n >= 2 {
			tag = "v1.3.0"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"name":     "Release " + tag,
			"body":     "notes",
			"html_url": "https://github.com/VVVVVVVILK/Robin2API/releases/tag/" + tag,
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 18, 3, 0, 0, 0, time.UTC)
	c := NewChecker("1.2.1", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.nowFunc = func() time.Time { return now }

	// 首次尚未检查过 -> 自动触发检查并返回新版
	st1 := c.StatusOrRefresh(context.Background())
	if !st1.HasUpdate || st1.LatestVersion != "v1.2.2" || hits.Load() != 1 {
		t.Fatalf("expected initial auto refresh to fetch v1.2.2, got hits=%d st=%+v", hits.Load(), st1)
	}

	// 缓存未过期 -> 零网络请求复用缓存
	now = now.Add(2 * time.Hour)
	st2 := c.StatusOrRefresh(context.Background())
	if hits.Load() != 1 || st2.LatestVersion != "v1.2.2" {
		t.Fatalf("expected cached hit without network call, hits=%d st=%+v", hits.Load(), st2)
	}

	// 超过 6 小时缓存过期 -> 自动再次联网拉取新版 v1.3.0
	now = now.Add(5 * time.Hour)
	st3 := c.StatusOrRefresh(context.Background())
	if hits.Load() != 2 || !st3.HasUpdate || st3.LatestVersion != "v1.3.0" {
		t.Fatalf("expected expired cache to refresh v1.3.0, hits=%d st=%+v", hits.Load(), st3)
	}
}

func TestStartBackgroundCheckInitialAndPeriodicTicker(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v1.4.0",
			"html_url": "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.4.0",
		})
	}))
	defer srv.Close()

	c := NewChecker("1.2.1", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.cacheTTL = 60 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.StartBackgroundCheck(ctx, 20*time.Millisecond)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if hits.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if hits.Load() < 2 {
		t.Fatalf("expected initial + periodic ticker checks (>=2 hits), got %d", hits.Load())
	}
	st := c.CachedStatus()
	if !st.HasUpdate || st.LatestVersion != "v1.4.0" {
		t.Fatalf("expected cached v1.4.0 update, got %+v", st)
	}

	cancel()
	time.Sleep(100 * time.Millisecond)
	afterCancel := hits.Load()
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != afterCancel {
		t.Fatalf("background checker must stop after ctx cancel: before=%d after=%d", afterCancel, hits.Load())
	}
}
