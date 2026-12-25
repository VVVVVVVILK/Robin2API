package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/proxy"
)

const (
	// DefaultModelsCatalogURL 为 GitHub 远程模型目录默认地址（可通过 ROBIN_MODELS_URL 覆写）。
	DefaultModelsCatalogURL = "https://raw.githubusercontent.com/VVVVVVVILK/Robin2API/main/models.json"
	modelsCacheFileName     = "models_cache.json"
	maxModelsCatalogBytes   = 256 * 1024
	modelsSyncInterval      = 6 * time.Hour
	modelsSyncTimeout       = 15 * time.Second
)

var validModelIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,79}$`)

// ModelCatalogFile 表示 models.json 与 models_cache.json 的持久化结构。
type ModelCatalogFile struct {
	Version   int         `json:"version,omitempty"`
	UpdatedAt string      `json:"updated_at,omitempty"`
	Models    []ModelSpec `json:"models"`
}

// CatalogStatus 描述当前活动模型目录的来源与最近同步状态。
type CatalogStatus struct {
	Source     string `json:"source"` // "remote" | "cache" | "builtin"
	URL        string `json:"url"`
	ModelCount int    `json:"model_count"`
	UpdatedAt  string `json:"updated_at,omitempty"`
	LastSyncAt string `json:"last_sync_at,omitempty"`
	LastError  string `json:"last_error,omitempty"`
}

// ModelCatalogSyncer 管理可热更新的活动模型目录，支持启动加载本地缓存、定时远程拉取与优雅回退。
type ModelCatalogSyncer struct {
	mu         sync.RWMutex
	models     []ModelSpec
	byID       map[string]ModelSpec
	source     string
	updatedAt  string
	lastSyncAt string
	lastError  string

	url        string
	cachePath  string
	dialer     *proxy.Dialer
	httpCli    *http.Client // 可选注入（测试用）
	defaultCli *http.Client // 惰性创建的复用 HTTP 客户端，避免每次同步泄露 Transport
	syncMu     sync.Mutex
	bgOnce     sync.Once
}

// DefaultModelsURL 返回生效的远程 models.json 地址（环境变量 ROBIN_MODELS_URL 优先）。
func DefaultModelsURL() string {
	if v := strings.TrimSpace(os.Getenv("ROBIN_MODELS_URL")); v != "" {
		return v
	}
	return DefaultModelsCatalogURL
}

// NewModelCatalogSyncer 创建模型目录管理器；若 dataDir 中存在合法 models_cache.json 则优先加载，否则使用内置默认目录。
func NewModelCatalogSyncer(dataDir string, dialer *proxy.Dialer, remoteURL string) *ModelCatalogSyncer {
	if strings.TrimSpace(remoteURL) == "" {
		remoteURL = DefaultModelsURL()
	}
	cachePath := ""
	if strings.TrimSpace(dataDir) != "" {
		cachePath = filepath.Join(dataDir, modelsCacheFileName)
	}
	c := &ModelCatalogSyncer{
		url:       remoteURL,
		cachePath: cachePath,
		dialer:    dialer,
	}
	c.setCatalogLocked(cloneModelSpecs(ModelCatalog), "builtin", "")
	if cachePath != "" {
		if raw, err := os.ReadFile(cachePath); err == nil && len(raw) > 0 {
			if specs, updatedAt, err := ParseModelsCatalogJSON(raw); err == nil {
				c.setCatalogLocked(specs, "cache", updatedAt)
			}
		}
	}
	return c
}

// SetHTTPClient 允许测试注入自定义 HTTP 客户端。
func (c *ModelCatalogSyncer) SetHTTPClient(cli *http.Client) {
	c.mu.Lock()
	c.httpCli = cli
	c.mu.Unlock()
}

// SetURL 允许测试或运行时覆写远程 models.json 地址。
func (c *ModelCatalogSyncer) SetURL(u string) {
	c.mu.Lock()
	c.url = strings.TrimSpace(u)
	c.mu.Unlock()
}

// List 返回当前活动模型目录的副本。
func (c *ModelCatalogSyncer) List() []ModelSpec {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneModelSpecs(c.models)
}

// Lookup 按模型 ID 或内置兼容别名查找活动目录中的模型定义（自动去除可选 models/ 前缀）。
func (c *ModelCatalogSyncer) Lookup(raw string) (ModelSpec, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "models/")
	c.mu.RLock()
	spec, ok := c.byID[s]
	c.mu.RUnlock()
	return spec, ok
}

// MinTierFor 返回指定模型（或别名）所需的最低订阅等级；未在目录中登记时按内置兜底返回 "free"。
func (c *ModelCatalogSyncer) MinTierFor(model string) string {
	if spec, ok := c.Lookup(model); ok {
		if t := normalizeMinTier(spec.MinTier); t != "" {
			return t
		}
	}
	switch strings.TrimSpace(model) {
	case "gemini-carbon":
		return "ultra"
	case "gemini-neon":
		return "pro"
	default:
		return "free"
	}
}

// Status 返回当前模型目录的来源与同步状态快照。
func (c *ModelCatalogSyncer) Status() CatalogStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return CatalogStatus{
		Source:     c.source,
		URL:        c.url,
		ModelCount: len(c.models),
		UpdatedAt:  c.updatedAt,
		LastSyncAt: c.lastSyncAt,
		LastError:  c.lastError,
	}
}

// StartBackgroundSync 在后台启动延迟数秒后自动拉取一次，之后每 6 小时定时同步一次远程 models.json。
func (c *ModelCatalogSyncer) StartBackgroundSync(ctx context.Context, initialDelay time.Duration) {
	if c == nil {
		return
	}
	c.bgOnce.Do(func() {
		if initialDelay <= 0 {
			initialDelay = 4 * time.Second
		}
		go func() {
			timer := time.NewTimer(initialDelay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				_, _ = c.SyncNow(ctx)
			}

			ticker := time.NewTicker(modelsSyncInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_, _ = c.SyncNow(ctx)
				}
			}
		}()
	})
}

// SyncNow 立即从远程 URL 拉取并校验 models.json；成功时原子切换内存目录并落盘缓存，失败时保留现有目录不中断服务。
func (c *ModelCatalogSyncer) SyncNow(ctx context.Context) (CatalogStatus, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	c.mu.RLock()
	remoteURL := c.url
	injectedCli := c.httpCli
	c.mu.RUnlock()

	if remoteURL == "" {
		err := errors.New("未配置远程 models.json 地址")
		c.recordSyncError(err)
		return c.Status(), err
	}

	cli := injectedCli
	if cli == nil {
		if c.defaultCli == nil {
			if c.dialer != nil {
				c.defaultCli = c.dialer.NewHTTPClient(modelsSyncTimeout, nil)
			} else {
				c.defaultCli = &http.Client{Timeout: modelsSyncTimeout}
			}
		}
		cli = c.defaultCli
	}

	reqCtx, cancel := context.WithTimeout(ctx, modelsSyncTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, remoteURL, nil)
	if err != nil {
		c.recordSyncError(err)
		return c.Status(), err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Robin2API-CatalogSync")

	resp, err := cli.Do(req)
	if err != nil {
		c.recordSyncError(err)
		return c.Status(), err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("远程目录返回 HTTP %d", resp.StatusCode)
		c.recordSyncError(err)
		return c.Status(), err
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsCatalogBytes+1))
	if err != nil {
		c.recordSyncError(err)
		return c.Status(), err
	}
	if len(raw) > maxModelsCatalogBytes {
		err := errors.New("远程 models.json 文件过大")
		c.recordSyncError(err)
		return c.Status(), err
	}

	specs, updatedAt, err := ParseModelsCatalogJSON(raw)
	if err != nil {
		c.recordSyncError(err)
		return c.Status(), err
	}

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	c.mu.Lock()
	c.setCatalogLocked(specs, "remote", updatedAt)
	c.lastSyncAt = nowStr
	c.lastError = ""
	c.mu.Unlock()

	if c.cachePath != "" {
		_ = writeCatalogCacheAtomic(c.cachePath, ModelCatalogFile{
			Version:   1,
			UpdatedAt: updatedAt,
			Models:    specs,
		})
	}
	return c.Status(), nil
}

func (c *ModelCatalogSyncer) recordSyncError(err error) {
	c.mu.Lock()
	c.lastSyncAt = time.Now().Format("2006-01-02 15:04:05")
	if err != nil {
		c.lastError = err.Error()
	}
	c.mu.Unlock()
}

func (c *ModelCatalogSyncer) setCatalogLocked(specs []ModelSpec, source, updatedAt string) {
	byID := make(map[string]ModelSpec, len(specs)*2)
	for _, s := range specs {
		byID[s.ID] = s
		for _, a := range s.Aliases {
			if _, exists := byID[a]; !exists {
				byID[a] = s
			}
		}
	}
	c.models = specs
	c.byID = byID
	c.source = source
	c.updatedAt = updatedAt
}

// ParseModelsCatalogJSON 校验并解析远程或缓存的 models.json，确保非空、ID 唯一且字段合法。
func ParseModelsCatalogJSON(raw []byte) ([]ModelSpec, string, error) {
	var file ModelCatalogFile
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, "", fmt.Errorf("解析 models.json 失败: %w", err)
	}
	if len(file.Models) == 0 {
		return nil, "", errors.New("models.json 中的 models 列表不能为空")
	}
	if len(file.Models) > 128 {
		return nil, "", errors.New("models.json 模型数量超过上限 (128)")
	}

	seenIDs := make(map[string]bool, len(file.Models))
	seenAliases := make(map[string]bool, len(file.Models))
	out := make([]ModelSpec, 0, len(file.Models))
	for i, m := range file.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" || !validModelIDRE.MatchString(id) {
			return nil, "", fmt.Errorf("models[%d] 包含非法模型 ID: %q", i, m.ID)
		}
		if seenIDs[id] {
			return nil, "", fmt.Errorf("models.json 存在重复模型 ID: %q", id)
		}
		if m.ModeCategory < -1 || m.ModeCategory > 1000 {
			return nil, "", fmt.Errorf("模型 %q 的 mode_category 非法: %d", id, m.ModeCategory)
		}
		minTier := normalizeMinTier(m.MinTier)
		if minTier == "" {
			return nil, "", fmt.Errorf("模型 %q 的 min_tier 非法: %q", id, m.MinTier)
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = id
		}
		ctxWin := m.ContextWindow
		if ctxWin <= 0 {
			ctxWin = 128000
		}
		maxTok := m.MaxTokens
		if maxTok <= 0 {
			maxTok = 16384
		}
		var cleanAliases []string
		for _, a := range m.Aliases {
			a = strings.TrimSpace(a)
			if a == "" || a == id {
				continue
			}
			if !validModelIDRE.MatchString(a) {
				return nil, "", fmt.Errorf("模型 %q 包含非法别名: %q", id, a)
			}
			if seenAliases[a] {
				return nil, "", fmt.Errorf("models.json 存在重复别名: %q", a)
			}
			seenAliases[a] = true
			cleanAliases = append(cleanAliases, a)
		}
		seenIDs[id] = true
		out = append(out, ModelSpec{
			ID:            id,
			Name:          name,
			ModeCategory:  m.ModeCategory,
			MinTier:       minTier,
			ContextWindow: ctxWin,
			MaxTokens:     maxTok,
			Reasoning:     m.Reasoning,
			Aliases:       cleanAliases,
		})
	}
	// 防止别名与主模型 ID 冲突
	for _, m := range out {
		for _, a := range m.Aliases {
			if seenIDs[a] {
				return nil, "", fmt.Errorf("别名 %q 与主模型 ID 冲突", a)
			}
		}
	}
	return out, strings.TrimSpace(file.UpdatedAt), nil
}

func normalizeMinTier(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "free":
		return "free"
	case "plus":
		return "plus"
	case "pro":
		return "pro"
	case "ultra":
		return "ultra"
	default:
		return ""
	}
}

func cloneModelSpecs(src []ModelSpec) []ModelSpec {
	out := make([]ModelSpec, len(src))
	for i, s := range src {
		cp := s
		if len(s.Aliases) > 0 {
			cp.Aliases = append([]string(nil), s.Aliases...)
		}
		out[i] = cp
	}
	return out
}

func writeCatalogCacheAtomic(path string, file ModelCatalogFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
