package updater

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/logging"
)

const (
	// DefaultRepo 为 Robin2API 官方 GitHub Release 仓库。
	DefaultRepo = "VVVVVVVILK/Robin2API"
	// DefaultAPIBase 为 GitHub REST API 基址。
	DefaultAPIBase = "https://api.github.com"

	DefaultCacheTTL       = 6 * time.Hour
	DefaultManualThrottle = 30 * time.Second
	DefaultRequestTimeout = 6 * time.Second
	DefaultSyncWait       = 1800 * time.Millisecond
)

// Status 描述一次 GitHub Release 更新检查的对外结果。
type Status struct {
	CurrentVersion string    `json:"current_version"`
	LatestVersion  string    `json:"latest_version"`
	HasUpdate      bool      `json:"has_update"`
	ReleaseName    string    `json:"release_name,omitempty"`
	ReleaseURL     string    `json:"release_url"`
	ReleaseNotes   string    `json:"release_notes"`
	PublishedAt    string    `json:"published_at,omitempty"`
	CheckedAt      time.Time `json:"checked_at,omitempty"`
	Repo           string    `json:"repo"`
	RepoURL        string    `json:"repo_url,omitempty"`
	Enabled        bool      `json:"enabled"`
	Throttled      bool      `json:"throttled,omitempty"`
}

type githubReleasePayload struct {
	TagName     string `json:"tag_name"`
	Name        string `json:"name"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	PublishedAt string `json:"published_at"`
	Draft       bool   `json:"draft"`
	Prerelease  bool   `json:"prerelease"`
}

// Checker 负责静默检查 GitHub 正式公开发布的 Release 并提供内存缓存与手动节流。
type Checker struct {
	currentVersion string
	repo           string
	apiBase        string
	client         *http.Client
	logger         *logging.Logger
	cacheTTL       time.Duration
	manualThrottle time.Duration
	syncWait       time.Duration
	nowFunc        func() time.Time

	mu           sync.Mutex
	cached       Status
	hasCache     bool
	checking     bool
	waitCh       chan struct{}
	lastChecked  time.Time
	lastManualAt time.Time
}

// ResolveRepoFromEnv 读取 ROBIN_UPDATE_REPO；未设置时返回默认官方仓库，显式设为空串时禁用检查。
func ResolveRepoFromEnv() string {
	if v, ok := os.LookupEnv("ROBIN_UPDATE_REPO"); ok {
		return strings.Trim(strings.TrimSpace(v), "/")
	}
	return DefaultRepo
}

// NewChecker 构造 GitHub Release 更新检查器；支持复用网关出站 proxy HTTP 客户端（nil 时自动回退系统代理）。
func NewChecker(currentVersion, repo string, httpClient *http.Client, logger *logging.Logger) *Checker {
	cur := formatVersionTag(currentVersion)
	cleanedRepo := strings.Trim(strings.TrimSpace(repo), "/")
	cli := httpClient
	if cli == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = http.ProxyFromEnvironment
		cli = &http.Client{
			Transport: tr,
			Timeout:   DefaultRequestTimeout,
		}
	}
	c := &Checker{
		currentVersion: cur,
		repo:           cleanedRepo,
		apiBase:        DefaultAPIBase,
		client:         cli,
		logger:         logger,
		cacheTTL:       DefaultCacheTTL,
		manualThrottle: DefaultManualThrottle,
		syncWait:       DefaultSyncWait,
		nowFunc:        time.Now,
	}
	c.cached = c.baseStatus()
	return c
}

func (c *Checker) baseStatus() Status {
	repoURL := ""
	if c.repo != "" {
		repoURL = "https://github.com/" + c.repo
	}
	return Status{
		CurrentVersion: c.currentVersion,
		LatestVersion:  c.currentVersion,
		HasUpdate:      false,
		ReleaseURL:     repoURL,
		Repo:           c.repo,
		RepoURL:        repoURL,
		Enabled:        c.repo != "",
	}
}

// StartBackgroundCheck 在启动后延迟指定时长（如 3~5 秒）先静默检查一次更新，
// 随后每隔 cacheTTL（默认 6 小时）自动循环复查，尊重 ctx.Done() 优雅退出。
func (c *Checker) StartBackgroundCheck(ctx context.Context, delay time.Duration) {
	if c == nil || c.repo == "" {
		return
	}
	go func() {
		runOnce := func() {
			checkCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout+2*time.Second)
			defer cancel()
			st := c.Check(checkCtx, false)
			if st.HasUpdate && c.logger != nil {
				c.logger.Info("Update", "发现新版本 %s（当前 %s），前往下载：%s", st.LatestVersion, st.CurrentVersion, st.ReleaseURL)
			}
		}

		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		runOnce()

		interval := c.cacheTTL
		if interval <= 0 {
			interval = DefaultCacheTTL
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnce()
			}
		}
	}()
}

// CachedStatus 返回当前内存缓存的更新状态（不触发网络请求）。
func (c *Checker) CachedStatus() Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.cached
	st.Throttled = false
	return st
}

// StatusOrRefresh 供 GET /api/admin/update 调用：
// 缓存有效时零延迟返回；尚未检查过或缓存已过期时，以单飞方式自动触发一次检查（最多同步等待 syncWait，超时则转后台继续完成），避免一直返回空缓存。
func (c *Checker) StatusOrRefresh(ctx context.Context) Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	if c.repo == "" {
		st := c.baseStatus()
		c.cached = st
		c.mu.Unlock()
		return st
	}
	now := c.nowFunc()
	if c.hasCache && now.Sub(c.lastChecked) < c.cacheTTL {
		st := c.cached
		st.Throttled = false
		c.mu.Unlock()
		return st
	}
	waitCh := c.waitCh
	if !c.checking {
		c.checking = true
		waitCh = make(chan struct{})
		c.waitCh = waitCh
		go func(done chan struct{}) {
			defer func() {
				c.mu.Lock()
				c.checking = false
				if c.waitCh == done {
					c.waitCh = nil
				}
				c.mu.Unlock()
				close(done)
			}()
			bgCtx, cancel := context.WithTimeout(context.Background(), DefaultRequestTimeout+time.Second)
			defer cancel()
			st := c.Check(bgCtx, false)
			if st.HasUpdate && c.logger != nil {
				c.logger.Info("Update", "自动检查更新：发现新版本 %s（当前 %s），前往下载：%s", st.LatestVersion, st.CurrentVersion, st.ReleaseURL)
			}
		}(waitCh)
	}
	waitBudget := c.syncWait
	c.mu.Unlock()

	if waitBudget > 0 && waitCh != nil {
		timer := time.NewTimer(waitBudget)
		select {
		case <-waitCh:
			timer.Stop()
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	return c.CachedStatus()
}

// Check 执行更新检查；force=false 时复用 6 小时缓存，force=true 时执行强制刷新并应用 30 秒节流。
// 任意网络错误、超时、404 或 403 限流均静默降级，不向调用方抛出报错。
func (c *Checker) Check(ctx context.Context, force bool) Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	if c.repo == "" {
		st := c.baseStatus()
		c.cached = st
		c.mu.Unlock()
		return st
	}
	now := c.nowFunc()
	if !force && c.hasCache && now.Sub(c.lastChecked) < c.cacheTTL {
		st := c.cached
		st.Throttled = false
		c.mu.Unlock()
		return st
	}
	if force && !c.lastManualAt.IsZero() && now.Sub(c.lastManualAt) < c.manualThrottle {
		st := c.cached
		st.Throttled = true
		c.mu.Unlock()
		return st
	}
	if force {
		c.lastManualAt = now
	}
	apiBase := c.apiBase
	repo := c.repo
	curVer := c.currentVersion
	cli := c.client
	c.mu.Unlock()

	fetched, ok := c.fetchLatest(ctx, cli, apiBase, repo, curVer, now)

	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.cached = fetched
		c.hasCache = true
		c.lastChecked = now
		return fetched
	}
	// 网络不可达、超时或限流时保留最近一次缓存结果并优雅降级
	st := c.cached
	st.Throttled = false
	return st
}

func (c *Checker) fetchLatest(ctx context.Context, cli *http.Client, apiBase, repo, curVer string, now time.Time) (Status, bool) {
	endpoint := strings.TrimRight(apiBase, "/") + "/repos/" + repo + "/releases/latest"
	reqCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Status{}, false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Robin2API/"+strings.TrimPrefix(curVer, "v"))

	resp, err := cli.Do(req)
	if err != nil {
		return Status{}, false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Status{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return Status{}, false
	}

	var rel githubReleasePayload
	if err := json.Unmarshal(raw, &rel); err != nil {
		return Status{}, false
	}
	// 自动跳过草稿与预发布版
	if rel.Draft || rel.Prerelease {
		st := c.baseStatus()
		st.CheckedAt = now
		return st, true
	}

	tag := strings.TrimSpace(rel.TagName)
	if tag == "" {
		st := c.baseStatus()
		st.CheckedAt = now
		return st, true
	}
	latestVer := formatVersionTag(tag)
	hasUpdate := CompareSemVer(latestVer, curVer) > 0

	relURL := strings.TrimSpace(rel.HTMLURL)
	if relURL == "" {
		relURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, tag)
	}
	notes := strings.TrimSpace(rel.Body)
	if runes := []rune(notes); len(runes) > 4000 {
		notes = string(runes[:4000]) + "\n..."
	}

	return Status{
		CurrentVersion: curVer,
		LatestVersion:  latestVer,
		HasUpdate:      hasUpdate,
		ReleaseName:    strings.TrimSpace(rel.Name),
		ReleaseURL:     relURL,
		ReleaseNotes:   notes,
		PublishedAt:    strings.TrimSpace(rel.PublishedAt),
		CheckedAt:      now,
		Repo:           repo,
		RepoURL:        "https://github.com/" + repo,
		Enabled:        true,
	}, true
}

func formatVersionTag(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return "v0.0.0"
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return "v" + strings.TrimSpace(s[1:])
	}
	return "v" + s
}

// CompareSemVer 按标准 SemVer（去掉前缀 v 后比较 major.minor.patch 数值）比较版本大小：
// 返回 1 表示 a > b，-1 表示 a < b，0 表示相等。
func CompareSemVer(a, b string) int {
	pa := parseSemVer(a)
	pb := parseSemVer(b)
	for i := 0; i < 3; i++ {
		if pa[i] > pb[i] {
			return 1
		}
		if pa[i] < pb[i] {
			return -1
		}
	}
	return 0
}

func parseSemVer(v string) [3]int {
	s := strings.TrimSpace(v)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "v"), "V")
	if idx := strings.IndexAny(s, "-+"); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	var out [3]int
	for i := 0; i < 3 && i < len(parts); i++ {
		n, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err == nil && n >= 0 {
			out[i] = n
		}
	}
	return out
}
