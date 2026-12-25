package updater

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/logging"
)

const (
	// DefaultRepo 为 Robin2API 官方 GitHub Release 仓库。
	DefaultRepo = "VVVVVVVILK/Robin2API"
	// DefaultAPIBase 为 GitHub REST API 基址（仅在免限流通道不可用时作为兜底）。
	DefaultAPIBase = "https://api.github.com"
	// DefaultWebBase 为 GitHub 网页基址（免 API 限流的 302 跳转与 releases.atom 主通道）。
	DefaultWebBase = "https://github.com"

	DefaultCacheTTL       = 6 * time.Hour
	DefaultManualThrottle = 30 * time.Second
	DefaultRequestTimeout = 15 * time.Second
	DefaultSyncWait       = 2 * time.Second

	maxReleaseNotesRunes = 4000
	maxAtomFeedBytes     = 1 << 20 // 1 MiB
)

var (
	semVerExtractRE = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)
	prefixedTagRE   = regexp.MustCompile(`(?i)(?:^|[-_/])v(\d+\.\d+(?:\.\d+)?(?:[-+][0-9A-Za-z.-]+)?)$`)

	htmlHeadingOpenRE  = regexp.MustCompile(`(?i)<h[1-6][^>]*>`)
	htmlHeadingCloseRE = regexp.MustCompile(`(?i)</h[1-6]>`)
	htmlLIOpenRE       = regexp.MustCompile(`(?i)<li[^>]*>`)
	htmlLICloseRE      = regexp.MustCompile(`(?i)</li>`)
	htmlBRRE           = regexp.MustCompile(`(?i)<br\s*/?>`)
	htmlBlockOpenRE    = regexp.MustCompile(`(?i)<(?:p|pre|blockquote|ul|ol|div|hr)[^>]*>`)
	htmlBlockCloseRE   = regexp.MustCompile(`(?i)</(?:p|pre|blockquote|ul|ol|div|tr)>`)
	htmlCodeOpenRE     = regexp.MustCompile(`(?i)<code[^>]*>`)
	htmlCodeCloseRE    = regexp.MustCompile(`(?i)</code>`)
	htmlAnyTagRE       = regexp.MustCompile(`<[^>]+>`)
	multiBlankLinesRE  = regexp.MustCompile(`\n{3,}`)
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
	LastError      string    `json:"last_error,omitempty"`
	Source         string    `json:"source,omitempty"`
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

type atomFeed struct {
	Entries []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID      string     `xml:"id"`
	Title   string     `xml:"title"`
	Updated string     `xml:"updated"`
	Links   []atomLink `xml:"link"`
	Content string     `xml:"content"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
}

// Checker 负责静默检查 GitHub 正式公开发布的 Release：
// 主通道使用免 API 限流的网页 302 跳转 + releases.atom 补全更新说明，仅当主通道失败时静默降级至 REST API。
type Checker struct {
	currentVersion string
	repo           string
	apiBase        string
	webBase        string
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
		webBase:        DefaultWebBase,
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
			checkCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout*2+2*time.Second)
			defer cancel()
			st := c.Check(checkCtx, false)
			if st.HasUpdate && c.logger != nil {
				c.logger.Info("Update", "发现新版本 %s（当前 %s，来源 %s），前往下载：%s", st.LatestVersion, st.CurrentVersion, st.Source, st.ReleaseURL)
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
			bgCtx, cancel := context.WithTimeout(context.Background(), DefaultRequestTimeout*2+time.Second)
			defer cancel()
			st := c.Check(bgCtx, false)
			if st.HasUpdate && c.logger != nil {
				c.logger.Info("Update", "自动检查更新：发现新版本 %s（当前 %s，来源 %s），前往下载：%s", st.LatestVersion, st.CurrentVersion, st.Source, st.ReleaseURL)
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
// 优先走免限流的网页 302 跳转通道（发现新版时通过 releases.atom 补全更新说明），主通道失败时静默降级至 REST API；
// 双通道均失败时将真实错误写入 LastError 并记录 Warn 日志。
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
	apiBase := c.apiBase
	webBase := c.webBase
	repo := c.repo
	curVer := c.currentVersion
	cli := c.client
	c.mu.Unlock()

	fetched, errMsg := c.fetchLatestWithFallback(ctx, cli, apiBase, webBase, repo, curVer, now)

	c.mu.Lock()
	defer c.mu.Unlock()
	if errMsg == "" {
		if force {
			c.lastManualAt = now
		}
		c.cached = fetched
		c.hasCache = true
		c.lastChecked = now
		return fetched
	}

	// 双通道均失败：写入真实错误并记录告警；若此前无成功缓存则保持 CheckedAt 为零值，禁止伪装成已是最新版本。
	if c.logger != nil {
		c.logger.Warn("Update", "检查更新失败：%s", errMsg)
	}
	if c.hasCache {
		st := c.cached
		st.LastError = errMsg
		st.Throttled = false
		c.cached = st
		return st
	}
	st := c.baseStatus()
	st.LastError = errMsg
	st.CheckedAt = time.Time{}
	c.cached = st
	return st
}

func (c *Checker) fetchLatestWithFallback(ctx context.Context, cli *http.Client, apiBase, webBase, repo, curVer string, now time.Time) (Status, string) {
	// 1. 主通道：免 GitHub API 限流的 releases/latest 302 跳转通道
	st, rawTag, webErr := c.fetchLatestFromRedirect(ctx, cli, webBase, repo, curVer, now)
	if webErr == "" {
		// 仅当确实存在新版本时，才按需静默补拉更新说明（已是最新版时零额外请求）
		if st.HasUpdate && ctx.Err() == nil {
			c.enrichReleaseNotes(ctx, cli, apiBase, webBase, repo, rawTag, curVer, &st)
		}
		return st, ""
	}

	// 2. 备用通道：仅当 302 通道本身失败且上游 context 未结束时，静默降级至 REST API
	if ctx.Err() != nil {
		return Status{}, webErr
	}
	st2, apiErr := c.fetchLatestFromAPI(ctx, cli, apiBase, repo, curVer, now)
	if apiErr == "" {
		return st2, ""
	}
	if apiErr == webErr {
		return Status{}, webErr
	}
	return Status{}, fmt.Sprintf("%s；备用通道：%s", webErr, apiErr)
}

// enrichReleaseNotes 在 302 通道确认存在新版本后静默补全 ReleaseNotes / ReleaseName / PublishedAt：
// 首选免限流的 releases.atom，其次静默尝试 REST API releases/tags/<tag>，失败均不影响已获取的新版本号与下载链接。
func (c *Checker) enrichReleaseNotes(ctx context.Context, cli *http.Client, apiBase, webBase, repo, tag, curVer string, st *Status) {
	if st == nil || strings.TrimSpace(tag) == "" {
		return
	}
	if title, published, notes, ok := c.fetchReleaseFromAtom(ctx, cli, webBase, repo, tag, curVer); ok {
		if title != "" {
			st.ReleaseName = title
		}
		if published != "" {
			st.PublishedAt = published
		}
		if notes != "" {
			st.ReleaseNotes = notes
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	// Atom 失败或无正文时，静默尝试一次 REST API 按 tag 查询（遇 403 等错误静默忽略，不打 WARN）
	if title, published, notes, htmlURL, ok := c.fetchReleaseByTagFromAPI(ctx, cli, apiBase, repo, tag, curVer); ok {
		if title != "" {
			st.ReleaseName = title
		}
		if published != "" {
			st.PublishedAt = published
		}
		if notes != "" {
			st.ReleaseNotes = notes
		}
		if htmlURL != "" {
			st.ReleaseURL = htmlURL
		}
	}
}

func (c *Checker) fetchReleaseFromAtom(ctx context.Context, cli *http.Client, webBase, repo, tag, curVer string) (title, published, notes string, ok bool) {
	if strings.TrimSpace(webBase) == "" {
		webBase = DefaultWebBase
	}
	endpoint := strings.TrimRight(webBase, "/") + "/" + repo + "/releases.atom"
	reqCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", "", false
	}
	req.Header.Set("Accept", "application/atom+xml,application/xml,text/xml")
	req.Header.Set("User-Agent", "Robin2API/"+strings.TrimPrefix(curVer, "v"))

	atomCli := *cli
	if atomCli.Timeout > 0 && atomCli.Timeout < DefaultRequestTimeout {
		atomCli.Timeout = DefaultRequestTimeout
	}

	resp, err := atomCli.Do(req)
	if err != nil {
		return "", "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", "", "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAtomFeedBytes))
	if err != nil {
		return "", "", "", false
	}

	var feed atomFeed
	if err := xml.Unmarshal(raw, &feed); err != nil {
		return "", "", "", false
	}
	wantTag := strings.TrimSpace(tag)
	wantVer := formatVersionTag(wantTag)
	for _, entry := range feed.Entries {
		if !atomEntryMatchesTag(entry, wantTag, wantVer) {
			continue
		}
		return strings.TrimSpace(entry.Title),
			strings.TrimSpace(entry.Updated),
			cleanAtomHTML(entry.Content),
			true
	}
	return "", "", "", false
}

func atomEntryMatchesTag(entry atomEntry, wantTag, wantVer string) bool {
	for _, lnk := range entry.Links {
		if t, ok := extractTagFromRedirectLocation(lnk.Href); ok {
			if strings.EqualFold(t, wantTag) || formatVersionTag(t) == wantVer {
				return true
			}
		}
	}
	if id := strings.TrimSpace(entry.ID); id != "" {
		if idx := strings.LastIndexByte(id, '/'); idx >= 0 && idx+1 < len(id) {
			idTag := strings.TrimSpace(id[idx+1:])
			if strings.EqualFold(idTag, wantTag) || formatVersionTag(idTag) == wantVer {
				return true
			}
		}
	}
	if t := strings.TrimSpace(entry.Title); t != "" {
		if strings.EqualFold(t, wantTag) || formatVersionTag(t) == wantVer {
			return true
		}
	}
	return false
}

// cleanAtomHTML 将 GitHub releases.atom 中的 HTML 正文清洗为整洁可读的纯文本：
// 保留标题/段落换行与 "• " 列表项、反引号包裹行内 code、解码 HTML 实体、折叠多余空行并限制上限 4000 runes。
func cleanAtomHTML(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")

	s = htmlHeadingOpenRE.ReplaceAllString(s, "\n\n")
	s = htmlHeadingCloseRE.ReplaceAllString(s, "\n")
	s = htmlLIOpenRE.ReplaceAllString(s, "\n• ")
	s = htmlLICloseRE.ReplaceAllString(s, "\n")
	s = htmlBRRE.ReplaceAllString(s, "\n")
	s = htmlCodeOpenRE.ReplaceAllString(s, "`")
	s = htmlCodeCloseRE.ReplaceAllString(s, "`")
	s = htmlBlockOpenRE.ReplaceAllString(s, "\n")
	s = htmlBlockCloseRE.ReplaceAllString(s, "\n")
	s = htmlAnyTagRE.ReplaceAllString(s, "")
	s = html.UnescapeString(s)

	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if trimmed == "•" {
			continue
		}
		if strings.HasPrefix(trimmed, "• ") {
			trimmed = "• " + strings.TrimSpace(strings.TrimPrefix(trimmed, "• "))
		}
		cleaned = append(cleaned, trimmed)
	}
	s = strings.Join(cleaned, "\n")
	s = multiBlankLinesRE.ReplaceAllString(s, "\n\n")
	s = strings.TrimSpace(s)
	return truncateReleaseNotes(s)
}

func truncateReleaseNotes(notes string) string {
	notes = strings.TrimSpace(notes)
	if runes := []rune(notes); len(runes) > maxReleaseNotesRunes {
		return string(runes[:maxReleaseNotesRunes]) + "\n..."
	}
	return notes
}

func (c *Checker) fetchReleaseByTagFromAPI(ctx context.Context, cli *http.Client, apiBase, repo, tag, curVer string) (title, published, notes, htmlURL string, ok bool) {
	if strings.TrimSpace(apiBase) == "" {
		apiBase = DefaultAPIBase
	}
	endpoint := strings.TrimRight(apiBase, "/") + "/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	reqCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", "", "", "", false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Robin2API/"+strings.TrimPrefix(curVer, "v"))

	apiCli := *cli
	if apiCli.Timeout > 0 && apiCli.Timeout < DefaultRequestTimeout {
		apiCli.Timeout = DefaultRequestTimeout
	}

	resp, err := apiCli.Do(req)
	if err != nil {
		return "", "", "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", "", "", "", false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return "", "", "", "", false
	}
	var rel githubReleasePayload
	if err := json.Unmarshal(raw, &rel); err != nil {
		return "", "", "", "", false
	}
	return strings.TrimSpace(rel.Name),
		strings.TrimSpace(rel.PublishedAt),
		truncateReleaseNotes(rel.Body),
		strings.TrimSpace(rel.HTMLURL),
		true
}

func (c *Checker) fetchLatestFromAPI(ctx context.Context, cli *http.Client, apiBase, repo, curVer string, now time.Time) (Status, string) {
	endpoint := strings.TrimRight(apiBase, "/") + "/repos/" + repo + "/releases/latest"
	reqCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Status{}, "构造请求失败: " + err.Error()
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Robin2API/"+strings.TrimPrefix(curVer, "v"))

	// REST API 通道保持正常跟随 301/302 重定向，不修改共享 cli 的 CheckRedirect。
	apiCli := *cli
	if apiCli.Timeout > 0 && apiCli.Timeout < DefaultRequestTimeout {
		apiCli.Timeout = DefaultRequestTimeout
	}

	resp, err := apiCli.Do(req)
	if err != nil {
		return Status{}, describeRequestError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Status{}, describeHTTPStatus(resp.StatusCode, true)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if err != nil {
		return Status{}, "读取响应失败: " + describeRequestError(err)
	}

	var rel githubReleasePayload
	if err := json.Unmarshal(raw, &rel); err != nil {
		return Status{}, "解析 GitHub API 响应失败"
	}
	// 自动跳过草稿与预发布版
	if rel.Draft || rel.Prerelease {
		st := c.baseStatus()
		st.CheckedAt = now
		st.Source = "github_api"
		return st, ""
	}

	tag := strings.TrimSpace(rel.TagName)
	if tag == "" {
		st := c.baseStatus()
		st.CheckedAt = now
		st.Source = "github_api"
		return st, ""
	}
	latestVer := formatVersionTag(tag)
	hasUpdate := CompareSemVer(latestVer, curVer) > 0

	relURL := strings.TrimSpace(rel.HTMLURL)
	if relURL == "" {
		relURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, tag)
	}

	return Status{
		CurrentVersion: curVer,
		LatestVersion:  latestVer,
		HasUpdate:      hasUpdate,
		ReleaseName:    strings.TrimSpace(rel.Name),
		ReleaseURL:     relURL,
		ReleaseNotes:   truncateReleaseNotes(rel.Body),
		PublishedAt:    strings.TrimSpace(rel.PublishedAt),
		CheckedAt:      now,
		Repo:           repo,
		RepoURL:        "https://github.com/" + repo,
		Enabled:        true,
		Source:         "github_api",
	}, ""
}

func (c *Checker) fetchLatestFromRedirect(ctx context.Context, cli *http.Client, webBase, repo, curVer string, now time.Time) (Status, string, string) {
	if strings.TrimSpace(webBase) == "" {
		webBase = DefaultWebBase
	}
	endpoint := strings.TrimRight(webBase, "/") + "/" + repo + "/releases/latest"
	reqCtx, cancel := context.WithTimeout(ctx, DefaultRequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Status{}, "", "构造请求失败: " + err.Error()
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("User-Agent", "Robin2API/"+strings.TrimPrefix(curVer, "v"))

	// 仅对网页跳转请求禁用自动重定向，直接读取 Location 头提取最新 Release Tag。
	noRedirectCli := *cli
	if noRedirectCli.Timeout > 0 && noRedirectCli.Timeout < DefaultRequestTimeout {
		noRedirectCli.Timeout = DefaultRequestTimeout
	}
	noRedirectCli.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := noRedirectCli.Do(req)
	if err != nil {
		return Status{}, "", describeRequestError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < 300 || resp.StatusCode >= 400 {
		return Status{}, "", describeHTTPStatus(resp.StatusCode, false)
	}
	loc := strings.TrimSpace(resp.Header.Get("Location"))
	tag, ok := extractTagFromRedirectLocation(loc)
	if !ok {
		return Status{}, "", "跳转地址未包含有效 Release 标签"
	}

	latestVer := formatVersionTag(tag)
	hasUpdate := CompareSemVer(latestVer, curVer) > 0
	relURL := fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, tag)
	if strings.HasPrefix(loc, "https://github.com/") {
		relURL = loc
	}

	return Status{
		CurrentVersion: curVer,
		LatestVersion:  latestVer,
		HasUpdate:      hasUpdate,
		ReleaseName:    latestVer,
		ReleaseURL:     relURL,
		ReleaseNotes:   "",
		CheckedAt:      now,
		Repo:           repo,
		RepoURL:        "https://github.com/" + repo,
		Enabled:        true,
		Source:         "github_redirect",
	}, tag, ""
}

func extractTagFromRedirectLocation(loc string) (string, bool) {
	if loc == "" {
		return "", false
	}
	pathPart := loc
	if u, err := url.Parse(loc); err == nil && u.Path != "" {
		pathPart = u.Path
	} else {
		if idx := strings.IndexAny(pathPart, "?#"); idx >= 0 {
			pathPart = pathPart[:idx]
		}
	}
	const marker = "/releases/tag/"
	idx := strings.Index(pathPart, marker)
	if idx < 0 {
		return "", false
	}
	tag := strings.Trim(pathPart[idx+len(marker):], "/")
	if slash := strings.IndexByte(tag, '/'); slash >= 0 {
		tag = tag[:slash]
	}
	if decoded, err := url.PathUnescape(tag); err == nil && strings.TrimSpace(decoded) != "" {
		tag = decoded
	}
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return "", false
	}
	return tag, true
}

func describeHTTPStatus(code int, isAPI bool) string {
	switch code {
	case http.StatusForbidden:
		if isAPI {
			return "GitHub API 限流 (HTTP 403)"
		}
		return "访问受限 (HTTP 403)"
	case http.StatusTooManyRequests:
		if isAPI {
			return "GitHub API 限流 (HTTP 429)"
		}
		return "请求过于频繁 (HTTP 429)"
	case http.StatusNotFound:
		return "HTTP 404"
	default:
		return fmt.Sprintf("HTTP %d", code)
	}
}

func describeRequestError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return "请求超时"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "请求超时"
	}
	if errors.Is(err, context.Canceled) {
		return "请求已取消"
	}
	return "网络异常: " + err.Error()
}

func formatVersionTag(v string) string {
	s := strings.TrimSpace(v)
	if s == "" {
		return "v0.0.0"
	}
	if m := prefixedTagRE.FindStringSubmatch(s); len(m) == 2 {
		return "v" + m[1]
	}
	if strings.HasPrefix(s, "v") || strings.HasPrefix(s, "V") {
		return "v" + strings.TrimSpace(s[1:])
	}
	return "v" + s
}

// CompareSemVer 按标准 SemVer（兼容 v1.2.4 / robin2api-v1.2.4 等前缀，比较 major.minor.patch 数值）比较版本大小：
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
	var out [3]int
	s := strings.TrimSpace(v)
	if s == "" {
		return out
	}
	m := semVerExtractRE.FindStringSubmatch(s)
	if len(m) < 3 {
		return out
	}
	for i := 0; i < 3 && i+1 < len(m); i++ {
		if m[i+1] == "" {
			continue
		}
		n, err := strconv.Atoi(m[i+1])
		if err == nil && n >= 0 {
			out[i] = n
		}
	}
	return out
}
