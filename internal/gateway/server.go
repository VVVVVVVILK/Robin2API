package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/cftunnel"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/updater"
	"github.com/vilk/robin2api/internal/usage"
	"github.com/vilk/robin2api/internal/webui"
)

// Version 为 Robin2API 当前发布版本号。
const Version = "1.4.0"

// BuildCommit 与 BuildTime 可通过 -ldflags -X 注入，便于版本溯源。
var (
	BuildCommit = ""
	BuildTime   = ""
)

// Server 统一提供 OpenAI、Responses、Anthropic Messages、MCP、管理台 API 与内嵌网页端。
type Server struct {
	responses         responseHistory
	Engine            *engine.Engine
	Logger            *logging.Logger
	Updater           *updater.Checker
	Usage             *usage.Tracker
	Tunnel            *cftunnel.Manager
	StartedAt         time.Time
	UserInfoURL       string // optional override for tests
	ProxyTestURL      string // optional override for tests
	TrustProxyHeaders bool   // 仅在显式开启（ROBIN_TRUST_PROXY_HEADERS=1）且来源为回环/私网地址时信任反代头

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
}

// NewServer 创建并装配默认日志配置的 HTTP 网关服务。
func NewServer(eng *engine.Engine) *Server {
	l := logging.New(eng.Store.Settings().LogLevel, 600)
	l.SetOutput(io.Discard) // 主程序入口按需挂载 stdout，单元测试默认保持静默。
	return NewServerWithLogger(eng, l)
}

// NewServerWithLogger 使用指定日志器创建 HTTP 网关服务。
func NewServerWithLogger(eng *engine.Engine, logger *logging.Logger) *Server {
	if logger == nil {
		logger = logging.New("info", 600)
	}
	var updClient *http.Client
	if eng != nil && eng.Dialer != nil {
		updClient = eng.Dialer.NewHTTPClient(updater.DefaultRequestTimeout, nil)
	}
	var usageTracker *usage.Tracker
	if eng != nil && eng.Store != nil {
		if ut, err := usage.Open(eng.Store.DataDir()); err == nil {
			usageTracker = ut
		}
	}
	if eng != nil {
		eng.DebugLog = logger.Debug
	}
	var localOrigin string
	var tunnelMgr *cftunnel.Manager
	if eng != nil && eng.Store != nil {
		scfg := eng.Store.Settings()
		localOrigin = fmt.Sprintf("http://%s:%d", scfg.Host, scfg.Port)
		tunnelMgr = cftunnel.NewManager(cftunnel.ManagerOptions{
			Dialer:      eng.Dialer,
			Logger:      logger,
			Version:     Version,
			LocalOrigin: localOrigin,
		})
		tunnelMgr.SyncConfig(cftunnel.Config{
			Enabled:    scfg.TunnelEnabled,
			Mode:       scfg.TunnelMode,
			Token:      scfg.TunnelToken,
			AllowAdmin: scfg.TunnelAllowAdmin,
		})
	} else {
		tunnelMgr = cftunnel.NewManager(cftunnel.ManagerOptions{
			Logger:  logger,
			Version: Version,
		})
	}
	trustProxyEnv := strings.TrimSpace(os.Getenv("ROBIN_TRUST_PROXY_HEADERS"))
	s := &Server{
		Engine:            eng,
		Logger:            logger,
		Updater:           updater.NewChecker(Version, updater.ResolveRepoFromEnv(), updClient, logger),
		Usage:             usageTracker,
		Tunnel:            tunnelMgr,
		StartedAt:         time.Now(),
		TrustProxyHeaders: trustProxyEnv == "1" || strings.EqualFold(trustProxyEnv, "true"),
		sessions:          make(map[string]*adminSession),
		flows:             make(map[string]*managedOAuthFlow),
		loginFails:        make(map[string][]time.Time),
	}
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("/v1/responses", s.handleResponses)
	mux.HandleFunc("/v1/messages", s.handleAnthropicMessages)
	mux.HandleFunc("/mcp", s.handleMCP)

	s.registerAdminRoutes(mux)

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

	s.handler = cftunnel.WrapHandler(securityMiddleware(mux), s.Tunnel.AllowAdmin)
	s.Tunnel.SetHandler(s.handler)
	return s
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

// CloseFlows 在服务优雅停机时取消所有进行中的 OAuth 授权会话、关闭内置隧道并清理内存响应历史定时器。
func (s *Server) CloseFlows() {
	if s.Tunnel != nil {
		s.Tunnel.Shutdown()
	}
	s.responses.close()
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
	statusCode := http.StatusOK
	payload := map[string]any{
		"status":     "ok",
		"service":    "robin2api",
		"version":    Version,
		"uptime_sec": int64(time.Since(s.StartedAt).Seconds()),
	}
	if BuildCommit != "" {
		payload["commit"] = BuildCommit
	}
	if BuildTime != "" {
		payload["build_time"] = BuildTime
	}

	readyAccounts := 0
	storeHealthy := s.Engine != nil && s.Engine.Store != nil
	if storeHealthy {
		for _, acc := range s.Engine.Store.ListAccounts() {
			if acc != nil && acc.Enabled && (acc.AccessToken != "" || acc.RefreshToken != "") {
				readyAccounts++
			}
		}
	}
	payload["store_ok"] = storeHealthy
	payload["ready_accounts"] = readyAccounts

	if strictParam := strings.TrimSpace(r.URL.Query().Get("strict")); strictParam == "1" || strings.EqualFold(strictParam, "true") {
		if !storeHealthy || readyAccounts == 0 {
			payload["status"] = "degraded"
			statusCode = http.StatusServiceUnavailable
		}
	}
	writeJSON(w, statusCode, payload)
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
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com data:; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
