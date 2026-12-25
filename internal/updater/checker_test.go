package updater

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/logging"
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

func TestCleanAtomHTML(t *testing.T) {
	raw := `
<h2>v1.4.0 新特性</h2>
<p>新增内置 <code>Cloudflare Tunnel</code> 支持 &amp; 修复 &lt;dialog&gt; 样式。</p>
<h3>详细变更</h3>
<ul>
  <li>支持 <code>Quick Tunnel</code> &quot;一键穿透&quot;</li>
  <li>修复代理下 &#39;EOF&#39; 问题<br/>并回收 H2 窗口</li>
</ul>
<p>更多说明请见文档。</p>
`
	got := cleanAtomHTML(raw)
	for _, want := range []string{
		"v1.4.0 新特性",
		"新增内置 `Cloudflare Tunnel` 支持 & 修复 <dialog> 样式。",
		"详细变更",
		"• 支持 `Quick Tunnel` \"一键穿透\"",
		"• 修复代理下 'EOF' 问题\n并回收 H2 窗口",
		"更多说明请见文档。",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("cleanAtomHTML missing %q:\n---\n%s\n---", want, got)
		}
	}
	if strings.Contains(got, "\n\n\n") || strings.Contains(got, "<li>") || strings.Contains(got, "&amp;") {
		t.Fatalf("cleanAtomHTML left dirty markup or excess blank lines:\n%s", got)
	}

	// 验证超过 4000 runes 截断
	longRaw := "<p>" + strings.Repeat("测", 4500) + "</p>"
	trunc := cleanAtomHTML(longRaw)
	if !strings.HasSuffix(trunc, "\n...") || len([]rune(trunc)) > maxReleaseNotesRunes+5 {
		t.Fatalf("expected 4000 rune truncation, got rune len=%d", len([]rune(trunc)))
	}
}

func TestCheckerRedirectPrimaryWithAtomNotesAndZeroAPIWarnings(t *testing.T) {
	var redirectHits, atomHits, apiHits atomic.Int32
	atomXML := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>tag:github.com,2008:Repository/12345/v1.4.0</id>
    <updated>2026-12-26T04:00:00Z</updated>
    <link rel="alternate" type="text/html" href="https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.4.0"/>
    <title>Robin2API v1.4.0</title>
    <content type="html">&lt;h2&gt;核心升级&lt;/h2&gt;&lt;ul&gt;&lt;li&gt;内置 &lt;code&gt;Cloudflare Tunnel&lt;/code&gt; 穿透&lt;/li&gt;&lt;li&gt;更新提醒免 403 限流&lt;/li&gt;&lt;/ul&gt;</content>
  </entry>
</feed>`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/VVVVVVVILK/Robin2API/releases/latest":
			redirectHits.Add(1)
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.4.0")
			w.WriteHeader(http.StatusFound)
		case "/VVVVVVVILK/Robin2API/releases.atom":
			atomHits.Add(1)
			w.Header().Set("Content-Type", "application/atom+xml")
			_, _ = w.Write([]byte(atomXML))
		default:
			// 模拟 api.github.com 全部返回 403 限流
			apiHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	logger := logging.New("info", 100)
	logger.SetOutput(io.Discard)
	now := time.Date(2026, 12, 26, 4, 5, 0, 0, time.UTC)

	c := NewChecker("1.3.0", DefaultRepo, srv.Client(), logger)
	c.apiBase = srv.URL
	c.webBase = srv.URL
	c.nowFunc = func() time.Time { return now }

	st := c.Check(context.Background(), false)
	if !st.HasUpdate || st.LatestVersion != "v1.4.0" || st.Source != "github_redirect" || st.LastError != "" {
		t.Fatalf("expected redirect+atom success v1.4.0, got %+v", st)
	}
	if st.ReleaseName != "Robin2API v1.4.0" || st.PublishedAt != "2026-12-26T04:00:00Z" {
		t.Fatalf("unexpected atom release metadata: %+v", st)
	}
	if !strings.Contains(st.ReleaseNotes, "• 内置 `Cloudflare Tunnel` 穿透") || !strings.Contains(st.ReleaseNotes, "• 更新提醒免 403 限流") {
		t.Fatalf("expected cleaned Atom ReleaseNotes, got %q", st.ReleaseNotes)
	}
	if redirectHits.Load() != 1 || atomHits.Load() != 1 || apiHits.Load() != 0 {
		t.Fatalf("expected redirect=1 atom=1 api=0, got redirect=%d atom=%d api=%d", redirectHits.Load(), atomHits.Load(), apiHits.Load())
	}
	if stats := logger.Stats(); stats.WarnCount != 0 {
		t.Fatalf("expected zero WARN logs on rate-limit-free path, got %+v", stats)
	}

	// 6 小时内非强制检查复用缓存
	now = now.Add(time.Hour)
	st2 := c.Check(context.Background(), false)
	if redirectHits.Load() != 1 || !st2.HasUpdate {
		t.Fatalf("expected cached hit, redirectHits=%d st=%+v", redirectHits.Load(), st2)
	}

	// 手动强制检查：首次放行，30 秒内二次触发节流
	st3 := c.Check(context.Background(), true)
	if st3.Throttled || redirectHits.Load() != 2 {
		t.Fatalf("first manual check should hit network, redirectHits=%d st=%+v", redirectHits.Load(), st3)
	}
	now = now.Add(10 * time.Second)
	st4 := c.Check(context.Background(), true)
	if !st4.Throttled || redirectHits.Load() != 2 {
		t.Fatalf("second manual check within 30s should be throttled, redirectHits=%d st=%+v", redirectHits.Load(), st4)
	}
}

func TestCheckerUpToDateSkipsAtomAndAPI(t *testing.T) {
	var redirectHits, atomHits, apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/VVVVVVVILK/Robin2API/releases/latest":
			redirectHits.Add(1)
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.4.0")
			w.WriteHeader(http.StatusFound)
		case "/VVVVVVVILK/Robin2API/releases.atom":
			atomHits.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			apiHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL

	st := c.Check(context.Background(), true)
	if st.HasUpdate || st.LatestVersion != "v1.4.0" || st.LastError != "" || st.CheckedAt.IsZero() {
		t.Fatalf("expected clean up-to-date status, got %+v", st)
	}
	if redirectHits.Load() != 1 || atomHits.Load() != 0 || apiHits.Load() != 0 {
		t.Fatalf("up-to-date check must not call atom or API: redirect=%d atom=%d api=%d", redirectHits.Load(), atomHits.Load(), apiHits.Load())
	}
}

func TestCheckerRedirectAtomFailFallsBackSilentlyToTagAPI(t *testing.T) {
	var atomHits, tagAPIHits atomic.Int32
	var apiReturn403 atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/VVVVVVVILK/Robin2API/releases/latest":
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.5.0")
			w.WriteHeader(http.StatusFound)
		case "/VVVVVVVILK/Robin2API/releases.atom":
			atomHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "/repos/VVVVVVVILK/Robin2API/releases/tags/v1.5.0":
			tagAPIHits.Add(1)
			if apiReturn403.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name":     "v1.5.0",
				"name":         "Robin2API v1.5.0",
				"body":         "- Tag API 补拉的正文",
				"published_at": "2026-12-27T01:00:00Z",
				"html_url":     "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.5.0",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	logger := logging.New("info", 100)
	logger.SetOutput(io.Discard)
	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), logger)
	c.apiBase = srv.URL
	c.webBase = srv.URL
	c.manualThrottle = 0

	// 1. Atom 失败 -> 静默回退 tag API 成功补齐正文
	st := c.Check(context.Background(), true)
	if !st.HasUpdate || st.LatestVersion != "v1.5.0" || !strings.Contains(st.ReleaseNotes, "Tag API 补拉的正文") {
		t.Fatalf("expected tag API fallback notes, got %+v", st)
	}
	if atomHits.Load() != 1 || tagAPIHits.Load() != 1 {
		t.Fatalf("expected atom=1 tagAPI=1, got atom=%d tagAPI=%d", atomHits.Load(), tagAPIHits.Load())
	}

	// 2. Atom 失败且 tag API 返回 403 -> 静默忽略，仍返回 HasUpdate=true 且 ReleaseNotes==""，不打 WARN
	apiReturn403.Store(true)
	st2 := c.Check(context.Background(), true)
	if !st2.HasUpdate || st2.LatestVersion != "v1.5.0" || st2.ReleaseNotes != "" || st2.LastError != "" {
		t.Fatalf("expected silent degrade with empty notes when both note sources fail, got %+v", st2)
	}
	if stats := logger.Stats(); stats.WarnCount != 0 {
		t.Fatalf("expected zero WARN logs on silent note fallback 403, got %+v", stats)
	}
}

func TestCheckerRedirectFailureFallsBackToAPIAndFollows301(t *testing.T) {
	var webHits, apiHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/VVVVVVVILK/Robin2API/releases/latest":
			webHits.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "/repos/VVVVVVVILK/Robin2API/releases/latest":
			apiHits.Add(1)
			w.Header().Set("Location", "/repos/VVVVVVVILK/Robin2API-New/releases/latest")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/repos/VVVVVVVILK/Robin2API-New/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "robin2api-v1.4.2",
				"name":     "Robin2API v1.4.2",
				"body":     "API fallback release notes",
				"html_url": "https://github.com/VVVVVVVILK/Robin2API/releases/tag/robin2api-v1.4.2",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL

	st := c.Check(context.Background(), true)
	if webHits.Load() != 1 || apiHits.Load() != 1 {
		t.Fatalf("expected redirect=1 api=1 fallback, got web=%d api=%d", webHits.Load(), apiHits.Load())
	}
	if !st.HasUpdate || st.LatestVersion != "v1.4.2" || st.Source != "github_api" || st.ReleaseNotes != "API fallback release notes" {
		t.Fatalf("expected API fallback success, got %+v", st)
	}
}

func TestCheckerSkipPrereleaseOnAPIFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/VVVVVVVILK/Robin2API/releases/latest" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name":   "v1.9.0-rc1",
			"draft":      false,
			"prerelease": true,
		})
	}))
	defer srv.Close()

	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL
	if st := c.Check(context.Background(), true); st.HasUpdate {
		t.Fatalf("prerelease must be skipped, got %+v", st)
	}
}

func TestCheckerTimeoutAndErrorGracefulDegrade(t *testing.T) {
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/VVVVVVVILK/Robin2API/releases/latest" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()

	c := NewChecker("1.4.0", DefaultRepo, errSrv.Client(), nil)
	c.apiBase = errSrv.URL
	c.webBase = errSrv.URL
	st := c.Check(context.Background(), true)
	if st.HasUpdate || st.CurrentVersion != "v1.4.0" || !st.Enabled {
		t.Fatalf("expected failed status without HasUpdate, got %+v", st)
	}
	if st.LastError == "" || !st.CheckedAt.IsZero() {
		t.Fatalf("expected non-empty LastError and zero CheckedAt, got %+v", st)
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer slowSrv.Close()

	c2 := NewChecker("1.4.0", DefaultRepo, slowSrv.Client(), nil)
	c2.apiBase = slowSrv.URL
	c2.webBase = slowSrv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	st2 := c2.Check(ctx, false)
	if time.Since(start) > time.Second {
		t.Fatalf("timeout check blocked too long: %v", time.Since(start))
	}
	if st2.HasUpdate || st2.CurrentVersion != "v1.4.0" || st2.LastError == "" || !st2.CheckedAt.IsZero() {
		t.Fatalf("expected graceful degrade on timeout, got %+v", st2)
	}
}

func TestStatusOrRefreshAutoFetchesWhenUncachedOrExpired(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/VVVVVVVILK/Robin2API/releases/latest" {
			n := hits.Add(1)
			tag := "v1.4.1"
			if n >= 2 {
				tag = "v1.5.0"
			}
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/"+tag)
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL
	c.nowFunc = func() time.Time { return now }

	st1 := c.StatusOrRefresh(context.Background())
	if !st1.HasUpdate || st1.LatestVersion != "v1.4.1" || hits.Load() != 1 {
		t.Fatalf("expected initial auto refresh v1.4.1, got hits=%d st=%+v", hits.Load(), st1)
	}

	now = now.Add(2 * time.Hour)
	st2 := c.StatusOrRefresh(context.Background())
	if hits.Load() != 1 || st2.LatestVersion != "v1.4.1" {
		t.Fatalf("expected cached hit without network call, hits=%d st=%+v", hits.Load(), st2)
	}

	now = now.Add(5 * time.Hour)
	st3 := c.StatusOrRefresh(context.Background())
	if hits.Load() != 2 || !st3.HasUpdate || st3.LatestVersion != "v1.5.0" {
		t.Fatalf("expected expired cache to refresh v1.5.0, hits=%d st=%+v", hits.Load(), st3)
	}
}

func TestStartBackgroundCheckInitialAndPeriodicTicker(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/VVVVVVVILK/Robin2API/releases/latest" {
			hits.Add(1)
			w.Header().Set("Location", "https://github.com/VVVVVVVILK/Robin2API/releases/tag/v1.5.0")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := NewChecker("1.4.0", DefaultRepo, srv.Client(), nil)
	c.apiBase = srv.URL
	c.webBase = srv.URL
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
	if !st.HasUpdate || st.LatestVersion != "v1.5.0" {
		t.Fatalf("expected cached v1.5.0 update, got %+v", st)
	}

	cancel()
	time.Sleep(100 * time.Millisecond)
	afterCancel := hits.Load()
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != afterCancel {
		t.Fatalf("background checker must stop after ctx cancel: before=%d after=%d", afterCancel, hits.Load())
	}
}
