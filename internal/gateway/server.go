package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/quota"
	"github.com/vilk/robin2api/internal/scheduler"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/updater"
	"github.com/vilk/robin2api/internal/usage"
	"github.com/vilk/robin2api/internal/webui"
)

// Version 为 Robin2API 当前发布版本号。
const Version = "1.2.4"

// BuildCommit 与 BuildTime 可通过构建参数 -ldflags -X 注入，用于线上版本溯源。
var (
	BuildCommit = ""
	BuildTime   = ""
)

// Server 统一提供 OpenAI、Responses、Anthropic Messages、MCP、管理台 API 与内嵌网页端。
type Server struct {
	responses    responseHistory
	Engine       *engine.Engine
	Logger       *logging.Logger
	Updater      *updater.Checker
	Usage        *usage.Tracker
	StartedAt    time.Time
	UserInfoURL  string // optional override for tests
	ProxyTestURL string // optional override for tests

	handler       http.Handler
	sessionMu     sync.Mutex
	sessions      map[string]*adminSession
	flowMu        sync.Mutex
	flows         map[string]*managedOAuthFlow
	reqMu         sync.Mutex
	reqDay        string
	todayRequests int64
	totalRequests int64
	loginMu       sync.Mutex
	loginFails    map[string][]time.Time

	// dc 承载 D+C 可选集成状态；nil 表示新功能全部关闭（旧测试与默认构造保持行为不变）。
	dc *dCState
}

// NewServer 创建并装配默认日志配置的 HTTP 网关服务。
func NewServer(eng *engine.Engine) *Server {
	l := logging.New(eng.Store.Settings().LogLevel, 600)
	l.SetOutput(io.Discard) // 主程序入口按需挂载 stdout，单元测试默认保持静默。
	return NewServerWithLogger(eng, l)
}

// NewServerWithLogger 使用指定日志器创建 HTTP 网关服务。
// 未显式提供依赖时自动装配安全的默认关闭实现：v2 用量存储（可能降级只读）、对话台账等均不启用对外功能。
func NewServerWithLogger(eng *engine.Engine, logger *logging.Logger) *Server {
	return newServer(eng, logger, nil)
}

// NewServerWithDependencies 使用显式 D+C 依赖创建网关服务；未提供的依赖按默认关闭策略自动装配。
func NewServerWithDependencies(eng *engine.Engine, logger *logging.Logger, deps DCDependencies) *Server {
	return newServer(eng, logger, &deps)
}

func newServer(eng *engine.Engine, logger *logging.Logger, deps *DCDependencies) *Server {
	if logger == nil {
		logger = logging.New("info", 600)
	}
	var updClient *http.Client
	if eng != nil && eng.Dialer != nil {
		updClient = eng.Dialer.NewHTTPClient(updater.DefaultRequestTimeout, nil)
	}
	var usageTracker *usage.Tracker
	var legacyUsageInitErr error
	if eng != nil && eng.Store != nil {
		if ut, err := usage.Open(eng.Store.DataDir()); err == nil {
			usageTracker = ut
		} else {
			legacyUsageInitErr = err
			logger.Warn("Usage", "旧用量文件初始化失败，按降级运行: %v", err)
		}
	}
	_ = legacyUsageInitErr
	s := &Server{
		Engine:     eng,
		Logger:     logger,
		Updater:    updater.NewChecker(Version, updater.ResolveRepoFromEnv(), updClient, logger),
		Usage:      usageTracker,
		StartedAt:  time.Now(),
		sessions:   make(map[string]*adminSession),
		flows:      make(map[string]*managedOAuthFlow),
		loginFails: make(map[string][]time.Time),
	}
	s.attachDC(eng, deps, logger)
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/responses", s.handleResponses)
	mux.HandleFunc("/v1/messages", s.handleAnthropicMessages)
	mux.HandleFunc("/mcp", s.handleMCP)

	s.registerAdminRoutes(mux)
	s.registerDCRoutes(mux)

	// 挂载内嵌单页 Web 管理台静态资源（禁用浏览器缓存避免旧版脚本残留）
	staticFS, err := fs.Sub(webui.StaticFiles, "static")
	if err == nil {
		fileSrv := http.FileServer(http.FS(staticFS))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/api/console/") || strings.HasPrefix(r.URL.Path, "/api/admin/") || r.URL.Path == "/mcp" {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ROUTE_MISSING"}})
				return
			}
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Header().Set("Pragma", "no-cache")
			fileSrv.ServeHTTP(w, r)
		})
	}

	s.handler = securityMiddleware(mux)
	return s
}

// attachDC 装配 D+C 集成状态。显式 deps 优先；否则按 dataDir 自动推导默认关闭实现。
// 生产入口（main.go）通过 NewServerWithDependencies 注入允许数据目录自定义的依赖。
func (s *Server) attachDC(eng *engine.Engine, deps *DCDependencies, logger *logging.Logger) {
	dataDir := ""
	if eng != nil && eng.Store != nil {
		dataDir = eng.Store.DataDir()
	}
	var resolved DCDependencies
	if deps != nil {
		resolved = *deps
	}
	if resolved.UsageRecorder == nil && resolved.UsageInitErr == nil && dataDir != "" {
		if st, err := OpenDCUsageStore(dataDir); err == nil {
			resolved.UsageRecorder = st
		} else {
			resolved.UsageInitErr = err
			if logger != nil {
				logger.Warn("Usage", "v2 用量存储初始化失败，按不可用降级: %v", err)
			}
		}
	}
	if resolved.UsageReader == nil && resolved.UsageRecorder != nil {
		resolved.UsageReader = resolved.UsageRecorder
	}
	if resolved.QuotaStore == nil && resolved.QuotaInitErr == nil && dataDir != "" {
		if fs, err := quota.OpenFileStore(filepath.Join(dataDir, "quota_snapshots")); err == nil {
			resolved.QuotaStore = fs
		} else {
			resolved.QuotaInitErr = err
			if logger != nil {
				logger.Warn("Quota", "额度快照存储初始化失败，按内存降级: %v", err)
			}
		}
	}
	if resolved.Conversations == nil && resolved.ConvRepo == nil && resolved.ConvInitErr == nil && dataDir != "" {
		if repo, err := conversations.NewFileRepository(filepath.Join(dataDir, "conversations.json")); err == nil {
			resolved.ConvRepo = repo
		} else {
			resolved.ConvInitErr = err
			if logger != nil {
				logger.Warn("Cleanup", "对话台账存储初始化失败，按不可用降级: %v", err)
			}
		}
	}
	if resolved.Protector == nil {
		resolved.Protector = cacheCleanupProtector{s: s}
	}
	st := newDCState(resolved, eng, nil)
	s.dc = st
	s.configureConversationService(resolved)
	s.configureQuotaService(resolved)
}

func (s *Server) configureConversationService(resolved DCDependencies) {
	if s == nil || s.dc == nil || s.dc.conv != nil {
		return
	}
	repo := resolved.ConvRepo
	if repo == nil {
		return
	}
	protector := resolved.Protector
	if protector == nil {
		protector = cacheCleanupProtector{s: s}
	}
	upstream := newKnownConversationGateway(s)
	cfg := conversations.Config{
		Limits: func() (int, time.Duration) {
			cfg, ok := s.dcSchedulerSettings()
			if !ok {
				return 0, 0
			}
			return cfg.ConversationQueueLimit, time.Duration(cfg.ConversationAuditRetentionDays) * 24 * time.Hour
		},
		EnabledFunc:       s.conversationServiceEnabled,
		SettingsVersionFn: s.conversationSettingsVersion,
	}
	now := s.nowFunc
	s.dc.convRepo = repo
	s.dc.protector = protector
	s.dc.conv = conversations.NewService(repo, protector, upstream, cfg, conversations.NewClock(now))
}

// triggerImmediateCleanup 后台触发旧即时清理：异步、短超时、受并发信号量约束，复用前缀缓存许可去重。
func (s *Server) triggerImmediateCleanup(accountID, subject, conversationID string) {
	if s == nil || s.Engine == nil || s.dc == nil || s.dc.conv == nil {
		return
	}
	sem := s.Engine.ImmediateCleanupSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return
		}
	}
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.tryImmediateCleanup(ctx, ImmediateRequest{
			AccountID:       accountID,
			ConversationID:  conversationID,
			ExpectedSubject: subject,
		})
	}()
}

func (s *Server) dcQuotaSettings() quota.Settings {
	if s == nil || s.Engine == nil || s.Engine.Store == nil {
		return quota.Settings{}
	}
	cfg := s.Engine.Store.Settings()
	return quota.Settings{
		DCEnabled:                  cfg.DCEnabled,
		UsageQueryEnabled:          cfg.UsageQueryEnabled,
		ReadOnlyCredentialsEnabled: cfg.UsageReadOnlyCredentialsEnabled,
		BackgroundRefreshEnabled:   cfg.QuotaBackgroundRefreshEnabled,
		BusinessSharedPoolVisible:  cfg.BusinessSharedPoolVisible,
		CacheTTL:                   time.Duration(cfg.QuotaCacheTTLSeconds) * time.Second,
		RefreshInterval:            time.Duration(cfg.QuotaRefreshIntervalSeconds) * time.Second,
	}
}

func (s *Server) configureQuotaService(resolved DCDependencies) {
	if s == nil || s.dc == nil || s.dc.quota != nil {
		return
	}
	store := resolved.QuotaStore
	if store == nil {
		store = quota.NewMemoryStore()
	}
	provider := func() quota.Settings {
		return s.dcQuotaSettings()
	}
	cfg := quota.Config{
		Catalog:          dcQuotaCatalog{s: s},
		Scopes:           dcScopeResolverAdapter{},
		SettingsProvider: provider,
	}
	s.dc.quota = quota.NewService(store, dcQuotaProvider{s: s, now: s.nowFunc}, cfg, quota.ClockFunc(s.nowFunc))
	if s.Engine != nil && s.Engine.Pool != nil {
		s.Engine.Pool.SetQuotaHintFunc(s.schedulerQuotaHint)
	}
	if s.Engine != nil {
		s.Engine.OnPassiveQuota = s.recordPassiveQuotaToService
	}
	s.dc.quotaAdminViewOverride = func(ctx context.Context, svc *quota.Service) (quota.AdminView, error) {
		view, err := svc.AdminSnapshot(ctx)
		if err != nil {
			return view, err
		}
		return s.enrichAdminQuotaView(view), nil
	}
}

// enrichAdminQuotaView 在管理额度视图上补充脱敏 shared 摘要与账号标签（仅管理端，不含凭据）。
func (s *Server) enrichAdminQuotaView(view quota.AdminView) quota.AdminView {
	cfg := s.Engine.Store.Settings()
	view.Shared = nil
	if cfg.BusinessSharedPoolVisible && len(view.Accounts) > 0 {
		snapshots := make([]quota.Snapshot, len(view.Accounts))
		copy(snapshots, view.Accounts)
		shared := quota.AdminSharedViewFromSnapshots(snapshots)
		view.Shared = &shared
	}
	return view
}

// schedulerQuotaHint 将 quota.Service 内存快照映射为调度器只读额度提示（零网络、零磁盘 I/O）。
func (s *Server) schedulerQuotaHint(accountID string) scheduler.AccountQuotaHint {
	if s == nil || s.dc == nil || s.dc.quota == nil {
		return scheduler.AccountQuotaHint{}
	}
	snap, ok := s.dc.quota.CachedAccountSnapshot(accountID)
	if !ok || len(snap.Windows) == 0 {
		return scheduler.AccountQuotaHint{}
	}
	now := s.nowFunc()
	var hint scheduler.AccountQuotaHint
	for _, w := range snap.Windows {
		if w.ResetAt != nil && w.ResetAt.After(now) {
			if hint.NextResetAt.IsZero() || w.ResetAt.Before(hint.NextResetAt) {
				hint.NextResetAt = w.ResetAt.UTC()
			}
		}
		// 重置时间已过的窗口不再当作当前耗尽状态。
		if w.ResetAt != nil && !w.ResetAt.After(now) {
			continue
		}
		if w.Semantics != "confirmed" || w.RemainingPercent == nil {
			continue
		}
		rem := *w.RemainingPercent
		if w.WindowID == "gxu_1" || w.Label == "5h额度" {
			hint.FiveHourRemaining = &rem
			hint.HasData = true
		} else if w.WindowID == "gxu_2" || w.Label == "周额度" {
			hint.WeeklyRemaining = &rem
			hint.HasData = true
		} else if hint.RemainingPercent == nil || rem < *hint.RemainingPercent {
			hint.RemainingPercent = &rem
			hint.HasData = true
		}
	}
	if !hint.NextResetAt.IsZero() {
		hint.HasData = true
	}
	return hint
}

// recordPassiveQuotaToService 将引擎节流后的被动额度观测同步给 quota.Service 及其内存缓存。
func (s *Server) recordPassiveQuotaToService(accountID string, pq *oauth.QuotaInfo) {
	if s == nil || s.dc == nil || s.dc.quota == nil || pq == nil || accountID == "" {
		return
	}
	var windows []quota.Window
	for i, b := range pq.Budgets {
		if b.RemainingPercent == nil {
			continue
		}
		rem := *b.RemainingPercent
		used := 100 - rem
		w := quota.Window{
			WindowID:         fmt.Sprintf("passive_budget_%d", i+1),
			Label:            "被动预算观测",
			Kind:             "passive_budget",
			Unit:             "percent",
			Source:           quota.SourcePassive,
			Semantics:        "confirmed",
			RemainingPercent: &rem,
			UsedPercent:      &used,
		}
		if ts := strings.TrimSpace(b.RefillAt); ts != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				utc := parsed.UTC()
				w.ResetAt = &utc
			}
		}
		windows = append(windows, w)
	}
	if len(windows) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = s.dc.quota.RecordPassive(ctx, accountID, s.nowFunc(), windows)
}

// StartDCBackground 仅在显式启用对应设置后启动后台任务；默认关闭时不产生任何上游请求或批量删除。
func (s *Server) StartDCBackground(ctx context.Context) {
	if s == nil || s.dc == nil || s.Engine == nil || s.Engine.Store == nil {
		return
	}
	if s.dc.quota != nil {
		s.dc.quota.WarmCache(ctx)
	}
	cfg := s.Engine.Store.Settings()
	s.dc.bgMu.Lock()
	if s.dc.bgCancel != nil {
		s.dc.bgCancel()
		s.dc.bgCancel = nil
		s.dc.bgRunning = false
	}
	if cfg.DCEnabled && cfg.QuotaBackgroundRefreshEnabled && s.dc.quota != nil {
		bgCtx, cancel := context.WithCancel(ctx)
		s.dc.bgCancel = cancel
		s.dc.bgRunning = true
		s.dc.schedQuotaSig = fmt.Sprintf("%v|%d|%d", true, cfg.QuotaRefreshIntervalSeconds, cfg.QuotaCacheTTLSeconds)
		go func() { _ = s.dc.quota.RunBackground(bgCtx) }()
	}
	s.dc.bgMu.Unlock()
	s.syncConversationSchedulerFromCurrent(ctx)
}

// syncConversationSchedulerFromCurrent 在服务启动时按当前设置恢复定时清理（默认关闭）。
func (s *Server) syncConversationSchedulerFromCurrent(ctx context.Context) {
	if s == nil || s.dc == nil || s.dc.conv == nil || s.Engine == nil || s.Engine.Store == nil {
		return
	}
	cfg := s.Engine.Store.Settings()
	if !cfg.DCEnabled || !cfg.ConversationCleanupEnabled || !cfg.ConversationScheduleEnabled || cfg.ConversationQueuePaused {
		return
	}
	s.syncConversationSchedulerWithContext(ctx, cfg)
}

func (s *Server) syncConversationSchedulerWithContext(ctx context.Context, next store.Settings) {
	sig := fmt.Sprintf("%v|%d|%d", true, next.ConversationScheduleIntervalMins, next.ConversationMinIdleSeconds)
	s.dc.bgMu.Lock()
	defer s.dc.bgMu.Unlock()
	if s.dc.schedRunning && sig == s.dc.schedConvSig {
		return
	}
	if s.dc.schedCancel != nil {
		s.dc.schedCancel()
		s.dc.schedCancel = nil
		s.dc.schedRunning = false
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.dc.schedCancel = cancel
	s.dc.schedRunning = true
	s.dc.schedConvSig = sig
	go s.runConversationScheduler(runCtx, time.Duration(next.ConversationScheduleIntervalMins)*time.Minute, time.Duration(next.ConversationMinIdleSeconds)*time.Second)
}

// StopDCBackground 在服务关闭时停止所有 D+C 后台任务。
func (s *Server) StopDCBackground() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s.StopDCBackgroundWithContext(ctx)
}

// StopDCBackgroundWithContext 停止 D+C 后台调度，并在有界超时内等待或取消在途会话清理任务。
func (s *Server) StopDCBackgroundWithContext(ctx context.Context) {
	if s == nil || s.dc == nil {
		return
	}
	s.dc.bgMu.Lock()
	if s.dc.bgCancel != nil {
		s.dc.bgCancel()
		s.dc.bgCancel = nil
		s.dc.bgRunning = false
	}
	if s.dc.schedCancel != nil {
		s.dc.schedCancel()
		s.dc.schedCancel = nil
		s.dc.schedRunning = false
	}
	conv := s.dc.conv
	s.dc.bgMu.Unlock()
	if conv != nil {
		if err := conv.Shutdown(ctx); err != nil && s.Logger != nil {
			s.Logger.Warn("Shutdown", "cleanup shutdown %v", err)
		}
	}
}

func (s *Server) logDebug(mod, format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Debug(mod, format, args...)
	}
}

func (s *Server) logInfo(mod, format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Info(mod, format, args...)
	}
}

func (s *Server) logWarn(mod, format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Warn(mod, format, args...)
	}
}

func (s *Server) logError(mod, format string, args ...any) {
	if s.Logger != nil {
		s.Logger.Error(mod, format, args...)
	}
}

// Handler 返回根 HTTP 路由处理器。
func (s *Server) Handler() http.Handler {
	return s.handler
}

// CloseFlows 在服务优雅停机时取消所有进行中的 OAuth 授权会话。
func (s *Server) CloseFlows() {
	s.flowMu.Lock()
	flows := make([]*managedOAuthFlow, 0, len(s.flows))
	for _, f := range s.flows {
		flows = append(flows, f)
	}
	s.flows = make(map[string]*managedOAuthFlow)
	s.flowMu.Unlock()
	for _, f := range flows {
		f.Flow.Close("ROBIN_SHUTDOWN")
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{
		"status":     "ok",
		"service":    "robin2api",
		"version":    Version,
		"uptime_sec": int64(time.Since(s.StartedAt).Seconds()),
	}
	if c := strings.TrimSpace(BuildCommit); c != "" {
		payload["build_commit"] = c
	}
	if bt := strings.TrimSpace(BuildTime); bt != "" {
		payload["build_time"] = bt
	}
	unhealthy := false
	if s != nil && s.Usage != nil {
		lh := s.Usage.Health()
		if lh.State != "" && lh.State != usage.HealthOK {
			payload["legacy_usage"] = map[string]any{
				"state":           lh.State,
				"last_error_code": lh.LastErrorCode,
			}
			unhealthy = true
		}
	}
	if s != nil && s.dc != nil {
		// 脱敏健康摘要：仅枚举状态与错误码，不含路径、账号、凭据或上游正文。
		if s.dc.usageInitFailed {
			payload["usage"] = map[string]any{
				"state":           usage.HealthUnhealthy,
				"last_error_code": "ROBIN_USAGE_INIT_FAILED",
			}
			unhealthy = true
		} else if s.dc.usage != nil {
			health := s.dc.usage.Health()
			used, limit := s.dc.usage.Capacity()
			payload["usage"] = map[string]any{
				"file_bytes": used, "limit_bytes": limit, "capacity_warning": used*5 >= limit*4,
				"state":           health.State,
				"last_error_code": health.LastErrorCode,
			}
			if health.State == usage.HealthUnhealthy || health.State == usage.HealthDegraded {
				unhealthy = true
			}
		}
		if s.dc.convInitFailed {
			payload["conversations"] = map[string]any{"state": "unhealthy", "last_error_code": "ROBIN_CONVERSATION_INIT_FAILED"}
			unhealthy = true
		} else if s.dc.conv != nil {
			state := "healthy"
			if !s.dc.conv.Healthy() {
				state = "unhealthy"
				unhealthy = true
			}
			payload["conversations"] = map[string]any{"state": state}
		}
		if s.dc.quotaInitFailed {
			payload["quota"] = map[string]any{"state": "unhealthy", "last_error_code": "ROBIN_QUOTA_INIT_FAILED"}
			unhealthy = true
		} else if s.dc.quota != nil {
			qState := s.dc.quota.StoreHealth().State
			payload["quota"] = map[string]any{"state": qState}
			if qState == "unhealthy" || qState == "degraded" {
				unhealthy = true
			}
		}
	}
	status := http.StatusOK
	if unhealthy {
		payload["status"] = "degraded"
		if strictParam := strings.TrimSpace(r.URL.Query().Get("strict")); strictParam == "1" || strings.EqualFold(strictParam, "true") {
			status = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, status, payload)
}

func (s *Server) recordTurnUsage(protocol string, res *engine.TurnResult) {
	if s == nil || s.Usage == nil || res == nil {
		return
	}
	accLabel := res.AccountID
	if s.Engine != nil && s.Engine.Store != nil && res.AccountID != "" {
		if acc, ok := s.Engine.Store.GetAccount(res.AccountID); ok && acc != nil {
			accLabel = usage.MaskAccountLabel(acc.Label, acc.Email, acc.ID)
		}
	}
	inTok := int64(res.PromptTokens)
	outTok := int64(res.CompletionTokens)
	cachedTok := int64(res.CachedTokens)
	s.Usage.Record(usage.Record{
		Model:        res.Model,
		AccountLabel: accLabel,
		Protocol:     protocol,
		InputTokens:  inTok,
		OutputTokens: outTok,
		CachedTokens: cachedTok,
		TotalTokens:  inTok + outTok,
	})
}

func (s *Server) recordGatewayRequest() {
	day := time.Now().Format("2006-01-02")
	s.reqMu.Lock()
	if s.reqDay != day {
		s.reqDay = day
		s.todayRequests = 0
	}
	s.todayRequests++
	s.totalRequests++
	s.reqMu.Unlock()
}

func (s *Server) requestStats() (today, total int64) {
	day := time.Now().Format("2006-01-02")
	s.reqMu.Lock()
	if s.reqDay != day {
		s.reqDay = day
		s.todayRequests = 0
	}
	today = s.todayRequests
	total = s.totalRequests
	s.reqMu.Unlock()
	return today, total
}

func (s *Server) authenticateBearer(r *http.Request) (*store.APIKeyRecord, bool) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	token := ""
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		token = strings.TrimSpace(auth[7:])
	} else if xKey := strings.TrimSpace(r.Header.Get("x-api-key")); xKey != "" {
		token = xKey
	}
	if token == "" {
		return nil, false
	}
	rec, ok := s.Engine.Store.AuthenticateAPIKey(token)
	if ok && r.Method == http.MethodPost {
		s.recordGatewayRequest()
	}
	return rec, ok
}

func securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
