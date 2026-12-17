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
	// 1. HTTP 403 限流优雅降级
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer errSrv.Close()

	c := NewChecker("1.2.0", DefaultRepo, errSrv.Client(), nil)
	c.apiBase = errSrv.URL
	st := c.Check(context.Background(), false)
	if st.HasUpdate || st.CurrentVersion != "v1.2.0" || !st.Enabled {
		t.Fatalf("expected graceful fallback on 403, got %+v", st)
	}

	// 2. 超时优雅降级且不阻塞调用方
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	c2 := NewChecker("1.2.0", DefaultRepo, slowSrv.Client(), nil)
	c2.apiBase = slowSrv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	st2 := c2.Check(ctx, false)
	if time.Since(start) > time.Second {
		t.Fatalf("timeout check blocked too long: %v", time.Since(start))
	}
	if st2.HasUpdate || st2.CurrentVersion != "v1.2.0" {
		t.Fatalf("expected graceful degrade on timeout, got %+v", st2)
	}
}
