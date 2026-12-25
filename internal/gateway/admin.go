package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/cftunnel"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
)

const (
	adminCookieName      = "robin2api_console_sid"
	sessionTTL           = 24 * time.Hour
	maxAdminSessions     = 64
	adminLoginWindow     = 5 * time.Minute
	adminLoginMaxFails   = 10
	adminLoginMaxTracked = 256
)

type adminSession struct {
	ID        string
	CSRFToken string
	ExpiresAt time.Time
}

type managedOAuthFlow struct {
	ID              string
	TargetAccountID string
	AcceptTerms     bool
	Flow            *oauth.LoopbackFlow
	CreatedAt       time.Time

	mu        sync.Mutex
	Status    string // "pending" | "completed" | "failed"
	Account   *store.PublicAccountView
	ErrorCode string
	ErrorMsg  string
}

func (s *Server) registerAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/api/console/auth/status", s.handleAdminAuthStatus)
	mux.HandleFunc("/api/console/auth/setup", s.handleAdminSetup)
	mux.HandleFunc("/api/console/auth/login", s.handleAdminLogin)
	mux.HandleFunc("/api/console/auth/logout", s.handleAdminLogout)
	mux.HandleFunc("/api/console/auth/password", s.requireAdmin(s.handleAdminPassword))

	mux.HandleFunc("/api/console/overview", s.requireAdmin(s.handleAdminOverview))
	mux.HandleFunc("/api/console/models/refresh", s.requireAdmin(s.handleAdminModelsRefresh))
	mux.HandleFunc("/api/console/models/rules", s.requireAdmin(s.handleAdminModelsRules))
	mux.HandleFunc("/api/console/settings", s.requireAdmin(s.handleAdminSettings))
	mux.HandleFunc("/api/console/proxy/test", s.requireAdmin(s.handleAdminProxyTest))
	mux.HandleFunc("/api/console/logs", s.requireAdmin(s.handleAdminLogs))
	mux.HandleFunc("/api/console/keys", s.requireAdmin(s.handleAdminKeys))
	mux.HandleFunc("/api/console/keys/", s.requireAdmin(s.handleAdminKeyByID))

	mux.HandleFunc("/api/console/accounts/refresh-all", s.requireAdmin(s.handleAdminRefreshAll))
	mux.HandleFunc("/api/console/accounts/oauth/begin", s.requireAdmin(s.handleOAuthStart))
	mux.HandleFunc("/api/console/accounts/oauth/", s.requireAdmin(s.handleOAuthFlowByID))
	mux.HandleFunc("/api/console/accounts/", s.requireAdmin(s.handleAdminAccountByID))

	mux.HandleFunc("/api/admin/update", s.requireAdmin(s.handleAdminUpdateStatus))
	mux.HandleFunc("/api/admin/update/check", s.requireAdmin(s.handleAdminUpdateCheck))
	mux.HandleFunc("/api/admin/usage", s.requireAdmin(s.handleAdminUsage))
	mux.HandleFunc("/api/admin/usage/clear", s.requireAdmin(s.handleAdminUsageClear))
	mux.HandleFunc("/api/admin/models/sync", s.requireAdmin(s.handleAdminModelsSync))
	mux.HandleFunc("/api/admin/tunnel", s.requireAdmin(s.handleAdminTunnelStatus))
	mux.HandleFunc("/api/admin/tunnel/start", s.requireAdmin(s.handleAdminTunnelStart))
	mux.HandleFunc("/api/admin/tunnel/stop", s.requireAdmin(s.handleAdminTunnelStop))
	mux.HandleFunc("/api/admin/tunnel/regenerate", s.requireAdmin(s.handleAdminTunnelRegenerate))
	mux.HandleFunc("/api/admin/tunnel/config", s.requireAdmin(s.handleAdminTunnelConfig))
}

func (s *Server) getSession(r *http.Request) (*adminSession, bool) {
	cookie, err := r.Cookie(adminCookieName)
	if err != nil || cookie.Value == "" {
		return nil, false
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	sess, ok := s.sessions[cookie.Value]
	if !ok || time.Now().After(sess.ExpiresAt) {
		delete(s.sessions, cookie.Value)
		return nil, false
	}
	return sess, true
}

func (s *Server) issueSession(w http.ResponseWriter) *adminSession {
	sid := randHex(24)
	csrf := randHex(16)
	now := time.Now()
	sess := &adminSession{ID: sid, CSRFToken: csrf, ExpiresAt: now.Add(sessionTTL)}
	s.sessionMu.Lock()
	if s.sessions == nil {
		s.sessions = make(map[string]*adminSession)
	}
	for k, existing := range s.sessions {
		if existing == nil || now.After(existing.ExpiresAt) {
			delete(s.sessions, k)
		}
	}
	for len(s.sessions) >= maxAdminSessions {
		var oldestKey string
		var oldestExp time.Time
		for k, existing := range s.sessions {
			if oldestKey == "" || existing.ExpiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = existing.ExpiresAt
			}
		}
		delete(s.sessions, oldestKey)
	}
	s.sessions[sid] = sess
	s.sessionMu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    sid,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(sessionTTL.Seconds()),
	})
	return sess
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.getSession(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"code": "ROBIN_CONSOLE_AUTH_REQUIRED", "message": "please sign in to the admin console"},
			})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
			if len(csrf) != len(sess.CSRFToken) || subtle.ConstantTimeCompare([]byte(csrf), []byte(sess.CSRFToken)) != 1 {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error": map[string]any{"code": "ROBIN_CSRF_MISMATCH", "message": "CSRF verification failed"},
				})
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleAdminAuthStatus(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.getSession(r)
	resp := map[string]any{
		"authenticated": ok,
		"needs_setup":   s.Engine.Store.NeedsSetup(),
		"version":       Version,
	}
	if ok {
		resp["csrf_token"] = sess.CSRFToken
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAdminSetup handles first-run Web Admin Console password initialization.
func (s *Server) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if !s.Engine.Store.NeedsSetup() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_CONSOLE_ALREADY_INIT", "message": "管理员密码已初始化，请直接登录"}})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	if err := s.Engine.Store.SetupAdminPassword(body.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_SECRET_MISMATCH", "message": "密码长度至少需要 6 位"}})
		return
	}
	sess := s.issueSession(w)
	s.logInfo("Admin", "首次启动管理员密码已通过 Web 控制台初始化")
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"needs_setup":   false,
		"csrf_token":    sess.CSRFToken,
	})
}

func peerIPFromRemoteAddr(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return strings.TrimSpace(remoteAddr)
}

func isTrustedProxyPeer(rawIP string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(rawIP))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

func parseHeaderClientIP(raw string) (string, bool) {
	for _, part := range strings.Split(raw, ",") {
		cand := strings.TrimSpace(part)
		if cand == "" {
			continue
		}
		if host, _, err := net.SplitHostPort(cand); err == nil && host != "" {
			cand = host
		}
		if addr, err := netip.ParseAddr(cand); err == nil {
			return addr.Unmap().String(), true
		}
	}
	return "", false
}

// clientIPForRateLimit 提取用于管理台登录限流的客户端 IP：
// 默认严格使用 RemoteAddr；仅当显式开启 TrustProxyHeaders 且直连对端为回环/私网反代时，
// 才按 CF-Connecting-IP -> X-Forwarded-For -> X-Real-IP 顺序读取真实客户端 IP。
func (s *Server) clientIPForRateLimit(r *http.Request) string {
	peerIP := peerIPFromRemoteAddr(r.RemoteAddr)
	if !s.TrustProxyHeaders || !isTrustedProxyPeer(peerIP) {
		return peerIP
	}
	for _, headerName := range []string{"CF-Connecting-IP", "X-Forwarded-For", "X-Real-IP"} {
		if ip, ok := parseHeaderClientIP(r.Header.Get(headerName)); ok {
			return ip
		}
	}
	return peerIP
}

func (s *Server) pruneLoginFailsLocked(ip string, now time.Time) []time.Time {
	cutoff := now.Add(-adminLoginWindow)
	entries := s.loginFails[ip]
	kept := entries[:0]
	for _, ts := range entries {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(s.loginFails, ip)
		return nil
	}
	s.loginFails[ip] = kept
	return kept
}

func (s *Server) checkLoginRateLimit(ip string, now time.Time) int {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFails == nil {
		return 0
	}
	kept := s.pruneLoginFailsLocked(ip, now)
	if len(kept) < adminLoginMaxFails {
		return 0
	}
	wait := kept[0].Add(adminLoginWindow).Sub(now)
	if wait <= 0 {
		return 1
	}
	secs := int(wait.Seconds())
	if wait%time.Second != 0 {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	return secs
}

func (s *Server) recordLoginFailure(ip string, now time.Time) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	if s.loginFails == nil {
		s.loginFails = make(map[string][]time.Time)
	}
	if len(s.loginFails) >= adminLoginMaxTracked {
		cutoff := now.Add(-adminLoginWindow)
		for k, list := range s.loginFails {
			if len(list) == 0 || !list[len(list)-1].After(cutoff) {
				delete(s.loginFails, k)
			}
		}
		if len(s.loginFails) >= adminLoginMaxTracked {
			for k := range s.loginFails {
				if k != ip {
					delete(s.loginFails, k)
					break
				}
			}
		}
	}
	kept := s.pruneLoginFailsLocked(ip, now)
	s.loginFails[ip] = append(kept, now)
}

func (s *Server) clearLoginFailures(ip string) {
	s.loginMu.Lock()
	delete(s.loginFails, ip)
	s.loginMu.Unlock()
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Engine.Store.NeedsSetup() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_INIT_REQUIRED", "message": "请先设置初始管理员密码"}})
		return
	}
	ip := s.clientIPForRateLimit(r)
	now := time.Now()
	if retrySec := s.checkLoginRateLimit(ip, now); retrySec > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"code": "ROBIN_LOGIN_RATE_LIMITED", "message": "登录失败次数过多，请稍后重试"}})
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	if !s.Engine.Store.VerifyAdminPassword(body.Password) {
		s.recordLoginFailure(ip, now)
		s.logWarn("Admin", "管理台登录失败：密码错误 (remote=%s)", r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "ROBIN_SECRET_MISMATCH", "message": "管理员密码错误"}})
		return
	}
	s.clearLoginFailures(ip)
	sess := s.issueSession(w)
	s.logInfo("Admin", "管理员登录控制台成功")
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"csrf_token":    sess.CSRFToken,
	})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(adminCookieName); err == nil && cookie.Value != "" {
		s.sessionMu.Lock()
		delete(s.sessions, cookie.Value)
		s.sessionMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		CurrentPassword string `json:"current_password"`
		NewPassword     string `json:"new_password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	if !s.Engine.Store.VerifyAdminPassword(body.CurrentPassword) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "ROBIN_SECRET_MISMATCH", "message": "当前密码不正确"}})
		return
	}
	if err := s.Engine.Store.ChangeAdminPassword(body.NewPassword); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_NEW_SECRET_INVALID", "message": err.Error()}})
		return
	}
	// 改密后清空全部旧会话并立即轮换签发新会话，踢出潜在已泄露会话。
	s.sessionMu.Lock()
	s.sessions = make(map[string]*adminSession)
	s.sessionMu.Unlock()
	sess := s.issueSession(w)
	s.logInfo("Admin", "管理员登录密码已更新")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "csrf_token": sess.CSRFToken})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	cfg := s.Engine.Store.Settings()
	pubAccs := s.Engine.Store.PublicAccounts()
	quotaEvents, abnormalCount := s.Engine.Store.QuotaEvents()

	models := s.computeActiveModels(true)
	activeModels := 0
	for _, m := range models {
		if !m.Disabled && m.AliasOf == "" {
			activeModels++
		}
	}

	var logStats any
	if s.Logger != nil {
		logStats = s.Logger.Stats()
	}

	csrfTok := ""
	if sess, ok := s.getSession(r); ok {
		csrfTok = sess.CSRFToken
	}

	todayReqs, totalReqs := s.requestStats()

	writeJSON(w, http.StatusOK, map[string]any{
		"version":          Version,
		"csrf_token":       csrfTok,
		"uptime_sec":       int64(time.Since(s.StartedAt).Seconds()),
		"started_at":       s.StartedAt.Format("2006-01-02 15:04:05"),
		"listen_addr":      fmt.Sprintf("%s:%d", cfg.Host, cfg.Port),
		"effective_proxy":  s.Engine.Dialer.ActiveProxySummary(),
		"today_requests":   todayReqs,
		"total_requests":   totalReqs,
		"settings":         sanitizedSettings(cfg),
		"tunnel":           s.tunnelStatus(),
		"accounts":         pubAccs,
		"api_keys":         s.Engine.Store.ListAPIKeys(),
		"queue":            s.Engine.Queue.Snapshot(),
		"prefix_cache":     s.Engine.PrefixCache.Snapshot(cfg.PrefixCacheEnabled),
		"runtime":          s.Engine.Pool.RuntimeSnapshot(),
		"models":           models,
		"catalog_status":   s.catalogStatus(),
		"active_model_cnt": activeModels,
		"quota_history":    quotaEvents,
		"abnormal_count":   abnormalCount,
		"log_stats":        logStats,
		"audit_log":        s.Engine.Store.AuditEvents(),
	})
}

// handleAdminModelsRefresh refreshes enabled accounts' tier/quota and returns the live active model catalog.
func (s *Server) handleAdminModelsRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	accs := s.Engine.Store.ListAccounts()
	refreshed := 0
	for _, acc := range accs {
		if !acc.Enabled {
			continue
		}
		_, _, err := s.refreshSingleAccount(r.Context(), acc.ID, acc.Email)
		if err == nil {
			refreshed++
		}
	}
	models := s.computeActiveModels(true)
	s.logInfo("Models", "已刷新模型目录: 探测 %d 个账号，当前可用模型 %d 个", refreshed, len(models))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"refreshed":      refreshed,
		"models":         models,
		"catalog_status": s.catalogStatus(),
	})
}

func (s *Server) catalogStatus() engine.CatalogStatus {
	if s.Engine != nil && s.Engine.Catalog != nil {
		return s.Engine.Catalog.Status()
	}
	return engine.CatalogStatus{Source: "builtin", ModelCount: len(engine.ModelCatalog)}
}

// handleAdminModelsSync 立即从远程 GitHub models.json 拉取并热更新活动模型目录。
func (s *Server) handleAdminModelsSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Engine == nil || s.Engine.Catalog == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "ROBIN_CATALOG_UNAVAILABLE", "message": "模型目录同步器未初始化"}})
		return
	}
	st, err := s.Engine.Catalog.SyncNow(r.Context())
	models := s.computeActiveModels(true)
	if err != nil {
		s.logWarn("Models", "远程同步 models.json 失败（保留当前目录 source=%s）: %v", st.Source, err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             false,
			"error":          err.Error(),
			"catalog_status": st,
			"models":         models,
		})
		return
	}
	s.logInfo("Models", "远程同步 models.json 成功: 共 %d 个模型，当前可用 %d 个", st.ModelCount, len(models))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"catalog_status": st,
		"models":         models,
	})
}

// handleAdminModelsRules updates disabled_models, custom model_aliases, and per-model model_efforts.
func (s *Server) handleAdminModelsRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		DisabledModels *[]string          `json:"disabled_models"`
		ModelAliases   *map[string]string `json:"model_aliases"`
		ModelEfforts   *map[string]string `json:"model_efforts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	updated, err := s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		if body.DisabledModels != nil {
			clean := make([]string, 0, len(*body.DisabledModels))
			seen := make(map[string]bool)
			for _, id := range *body.DisabledModels {
				id = strings.TrimSpace(id)
				if id != "" && !seen[id] {
					seen[id] = true
					clean = append(clean, id)
				}
			}
			cfg.DisabledModels = clean
		}
		if body.ModelAliases != nil {
			clean := make(map[string]string, len(*body.ModelAliases))
			for k, v := range *body.ModelAliases {
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				if k != "" && v != "" && len(k) <= 64 {
					targetBase, targetEffort := engine.SplitModelEffortSuffix(v)
					if spec, ok := s.Engine.CanonicalModel(targetBase); ok {
						if !spec.Reasoning && targetEffort != "" {
							continue
						}
						if targetEffort != "" {
							clean[k] = spec.ID + "@" + targetEffort
						} else {
							clean[k] = spec.ID
						}
					}
				}
			}
			cfg.ModelAliases = clean
		}
		if body.ModelEfforts != nil {
			clean := make(map[string]string, len(*body.ModelEfforts))
			for k, v := range *body.ModelEfforts {
				spec, ok := s.Engine.CanonicalModel(k)
				if !ok || !spec.Reasoning {
					continue
				}
				tv := strings.TrimSpace(v)
				if tv == "" {
					continue
				}
				if norm, ok := engine.NormalizeEffortValue(tv); ok {
					clean[spec.ID] = norm
				}
			}
			if len(clean) == 0 {
				cfg.ModelEfforts = nil
			} else {
				cfg.ModelEfforts = clean
			}
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_MODEL_RULE_ERR", "message": err.Error()}})
		return
	}
	s.logInfo("Models", "已更新模型规则 (禁用=%d, 别名=%d, 思考配置=%d)", len(updated.DisabledModels), len(updated.ModelAliases), len(updated.ModelEfforts))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"disabled_models": updated.DisabledModels,
		"model_aliases":   updated.ModelAliases,
		"model_efforts":   updated.ModelEfforts,
		"models":          s.computeActiveModels(true),
	})
}

func (s *Server) handleAdminLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		if s.Logger != nil {
			s.Logger.Clear()
			s.Logger.Info("Admin", "已清空内存运行日志")
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	level := r.URL.Query().Get("level")
	keyword := r.URL.Query().Get("q")
	limit := 200
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 600 {
			limit = n
		}
	}
	var entries any = []any{}
	var stats any
	if s.Logger != nil {
		entries = s.Logger.Query(limit, level, keyword)
		stats = s.Logger.Stats()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": entries,
		"stats":   stats,
	})
}

// handleAdminProxyTest probes outbound proxy connectivity and measures round-trip latency.
func (s *Server) handleAdminProxyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		ProxyURL string `json:"proxy_url"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	targetProxy := strings.TrimSpace(body.ProxyURL)
	if targetProxy == "" {
		targetProxy = s.Engine.Store.Settings().OutboundProxy
	}
	probeURL := s.ProxyTestURL
	if probeURL == "" {
		probeURL = "https://www.googleapis.com/generate_204"
	}

	d := proxy.NewDialer(targetProxy)
	defer d.CloseAll()
	client := d.NewHTTPClient(8*time.Second, nil)

	start := time.Now()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, probeURL, nil)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		s.logWarn("Proxy", "出站代理测活失败 (%s): %v", proxy.RedactProxyURL(targetProxy), err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         false,
			"latency_ms": latencyMs,
			"target":     probeURL,
			"error":      err.Error(),
		})
		return
	}
	_ = resp.Body.Close()
	s.logInfo("Proxy", "出站代理测活成功 HTTP %d (%dms)", resp.StatusCode, latencyMs)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"http_status": resp.StatusCode,
		"latency_ms":  latencyMs,
		"target":      probeURL,
	})
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, sanitizedSettings(s.Engine.Store.Settings()))
		return
	}
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var patch struct {
		LogLevel                *string            `json:"log_level"`
		MaxConcurrent           *int               `json:"max_concurrent"`
		MaxRequestImages        *int               `json:"max_request_images"`
		QueueWaitMs             *int               `json:"queue_wait_ms"`
		QueueMaxPending         *int               `json:"queue_max_pending"`
		PostTextIdleGraceMs     *int               `json:"post_text_idle_grace_ms"`
		DowngradeBackoffRetries *int               `json:"downgrade_backoff_retries"`
		PrefixCacheEnabled      *bool              `json:"prefix_cache_enabled"`
		NativeYoutubeEnabled    *bool              `json:"native_youtube_enabled"`
		OutboundProxy           *string            `json:"outbound_proxy"`
		ModelEfforts            *map[string]string `json:"model_efforts"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	prevPrefix := s.Engine.Store.Settings().PrefixCacheEnabled
	updated, err := s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		if patch.LogLevel != nil {
			cfg.LogLevel = strings.TrimSpace(*patch.LogLevel)
		}
		if patch.MaxConcurrent != nil {
			cfg.MaxConcurrent = *patch.MaxConcurrent
		}
		if patch.MaxRequestImages != nil {
			cfg.MaxRequestImages = *patch.MaxRequestImages
		}
		if patch.QueueWaitMs != nil {
			cfg.QueueWaitMs = *patch.QueueWaitMs
		}
		if patch.QueueMaxPending != nil {
			cfg.QueueMaxPending = *patch.QueueMaxPending
		}
		if patch.PostTextIdleGraceMs != nil {
			cfg.PostTextIdleGraceMs = *patch.PostTextIdleGraceMs
		}
		if patch.DowngradeBackoffRetries != nil {
			cfg.DowngradeBackoffRetries = *patch.DowngradeBackoffRetries
		}
		if patch.PrefixCacheEnabled != nil {
			cfg.PrefixCacheEnabled = *patch.PrefixCacheEnabled
		}
		if patch.NativeYoutubeEnabled != nil {
			cfg.NativeYoutubeEnabled = *patch.NativeYoutubeEnabled
		}
		if patch.OutboundProxy != nil {
			cfg.OutboundProxy = strings.TrimSpace(*patch.OutboundProxy)
		}
		if patch.ModelEfforts != nil {
			clean := make(map[string]string, len(*patch.ModelEfforts))
			for k, v := range *patch.ModelEfforts {
				spec, ok := s.Engine.CanonicalModel(k)
				if !ok || !spec.Reasoning {
					continue
				}
				if norm, ok := engine.NormalizeEffortValue(v); ok {
					clean[spec.ID] = norm
				}
			}
			if len(clean) == 0 {
				cfg.ModelEfforts = nil
			} else {
				cfg.ModelEfforts = clean
			}
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_CONFIG_SAVE_FAIL", "message": err.Error()}})
		return
	}
	if prevPrefix && !updated.PrefixCacheEnabled {
		s.Engine.PrefixCache.Clear()
	}
	if patch.OutboundProxy != nil {
		s.Engine.Dialer.SetExplicitProxy(updated.OutboundProxy)
	}
	if s.Logger != nil {
		s.Logger.SetLevel(updated.LogLevel)
	}
	s.Engine.Queue.Pump()
	s.logInfo("Settings", "系统配置已更新 (prefix_cache=%v, queue_wait=%dms, backoff=%d, log_level=%s)",
		updated.PrefixCacheEnabled, updated.QueueWaitMs, updated.DowngradeBackoffRetries, updated.LogLevel)
	writeJSON(w, http.StatusOK, sanitizedSettings(updated))
}

func (s *Server) handleAdminKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{"api_keys": s.Engine.Store.ListAPIKeys()})
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
	rec, plain, err := s.Engine.Store.CreateAPIKey(body.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_KEY_MINT_FAIL", "message": err.Error()}})
		return
	}
	rec.Hash = ""
	s.logInfo("APIKey", "已签发新 API 密钥 %s (%s)", rec.Name, rec.Prefix)
	writeJSON(w, http.StatusCreated, map[string]any{
		"key":       rec,
		"plaintext": plain,
	})
}

func (s *Server) handleAdminKeyByID(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/console/keys/")
	if id == "" || strings.Contains(id, "/") {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ROUTE_MISSING"}})
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var patch struct {
			Name    *string `json:"name"`
			Enabled *bool   `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
			return
		}
		var revoked *bool
		if patch.Enabled != nil {
			rVal := !*patch.Enabled
			revoked = &rVal
		}
		if err := s.Engine.Store.UpdateAPIKey(id, patch.Name, revoked); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_KEY_MISSING"}})
			return
		}
		if revoked != nil && *revoked {
			s.Engine.PrefixCache.EvictByOwner(id)
			s.logInfo("APIKey", "已停用 API 密钥 %s", id)
		} else if revoked != nil {
			s.logInfo("APIKey", "已启用 API 密钥 %s", id)
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case http.MethodDelete:
		if err := s.Engine.Store.DeleteAPIKey(id); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_KEY_MISSING"}})
			return
		}
		s.Engine.PrefixCache.EvictByOwner(id)
		s.logInfo("APIKey", "已删除 API 密钥 %s", id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
	}
}

func (s *Server) handleAdminUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Updater == nil {
		writeJSON(w, http.StatusOK, map[string]any{"current_version": "v" + Version, "latest_version": "v" + Version, "has_update": false, "enabled": false})
		return
	}
	writeJSON(w, http.StatusOK, s.Updater.StatusOrRefresh(r.Context()))
}

func (s *Server) handleAdminUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Updater == nil {
		writeJSON(w, http.StatusOK, map[string]any{"current_version": "v" + Version, "latest_version": "v" + Version, "has_update": false, "enabled": false})
		return
	}
	st := s.Updater.Check(r.Context(), true)
	if st.HasUpdate {
		s.logInfo("Update", "手动检查更新：发现新版本 %s（当前 %s）", st.LatestVersion, st.CurrentVersion)
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	days := 7
	if rawDays := strings.TrimSpace(r.URL.Query().Get("days")); rawDays != "" {
		if n, err := strconv.Atoi(rawDays); err == nil && (n == 7 || n == 14 || n == 30) {
			days = n
		}
	}
	writeJSON(w, http.StatusOK, s.Usage.Report(days))
}

func (s *Server) handleAdminUsageClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Usage != nil {
		if err := s.Usage.Clear(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": "ROBIN_USAGE_CLEAR_FAIL", "message": err.Error()}})
			return
		}
	}
	s.logInfo("Usage", "已清空 Token 消耗统计记录")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// StartUpgradeReprobeIfNeeded 在检测到版本覆盖升级（ROBIN_UPGRADE_REPROBE=1 或 state.json 版本变更）
// 或存在未确认套餐等级的启用账号时，延迟 1.5 秒于后台静默重新探活订阅/配额并清理旧版 rejected 缓存。
func (s *Server) StartUpgradeReprobeIfNeeded(ctx context.Context) {
	if s == nil || s.Engine == nil || s.Engine.Store == nil {
		return
	}
	prevVer := s.Engine.Store.LastRunVersion()
	forceEnv := strings.TrimSpace(os.Getenv("ROBIN_UPGRADE_REPROBE")) == "1"
	versionChanged := prevVer != "" && prevVer != Version
	isUpgrade := forceEnv || versionChanged

	accs := s.Engine.Store.ListAccounts()
	targets := make([]*store.AccountRecord, 0, len(accs))
	for _, acc := range accs {
		if acc == nil || !acc.Enabled || (acc.AccessToken == "" && acc.RefreshToken == "") {
			continue
		}
		if isUpgrade || acc.Subscription.Status != "ok" || acc.Subscription.ConfirmedTier() == "unknown" {
			targets = append(targets, acc)
		}
	}
	_ = s.Engine.Store.SetLastRunVersion(Version)
	if len(targets) == 0 {
		return
	}

	// 版本升级时先清理旧版残留的 rejected 模型拦截标记（保留 verified），防止升级后误判无资格。
	if isUpgrade {
		for _, acc := range targets {
			_, _ = s.Engine.Store.UpdateAccount(acc.ID, func(a *store.AccountRecord) error {
				for k, ms := range a.ModelStates {
					if ms.State == "rejected" {
						delete(a.ModelStates, k)
					}
				}
				return nil
			})
		}
	}

	go func() {
		timer := time.NewTimer(1500 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		s.logInfo("Upgrade", "检测到版本升级或未确认套餐账号（prev=%s -> cur=%s），后台静默重新探活 %d 个账号...", prevVer, Version, len(targets))
		var wg sync.WaitGroup
		sem := make(chan struct{}, 3)
		for _, acc := range targets {
			wg.Add(1)
			go func(a *store.AccountRecord) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-sem }()
				probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				_, _, _ = s.refreshSingleAccount(probeCtx, a.ID, a.Email)
			}(acc)
		}
		wg.Wait()
	}()
}

func (s *Server) handleAdminRefreshAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	accs := s.Engine.Store.ListAccounts()
	enabledAccs := make([]*store.AccountRecord, 0, len(accs))
	for _, acc := range accs {
		if acc.Enabled {
			enabledAccs = append(enabledAccs, acc)
		}
	}
	type itemRes struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		OK    bool   `json:"ok"`
		Tier  string `json:"tier,omitempty"`
		Error string `json:"error,omitempty"`
	}
	results := make([]itemRes, len(enabledAccs))
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		okCount int
		sem     = make(chan struct{}, 5)
	)
	for i, acc := range enabledAccs {
		wg.Add(1)
		go func(idx int, a *store.AccountRecord) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			sub, _, err := s.refreshSingleAccount(r.Context(), a.ID, a.Email)
			if err != nil {
				results[idx] = itemRes{ID: a.ID, Email: a.Email, OK: false, Error: err.Error()}
				return
			}
			results[idx] = itemRes{ID: a.ID, Email: a.Email, OK: true, Tier: sub.Tier}
			mu.Lock()
			okCount++
			mu.Unlock()
		}(i, acc)
	}
	wg.Wait()
	s.logInfo("Accounts", "并发刷新全部额度完成: 成功 %d / %d", okCount, len(results))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"total":   len(results),
		"success": okCount,
		"results": results,
	})
}

func (s *Server) refreshSingleAccount(ctx context.Context, accID, email string) (oauth.SubscriptionInfo, oauth.QuotaInfo, error) {
	tok, err := s.Engine.EnsureValidAccessToken(ctx, accID)
	if err != nil {
		s.Engine.Store.RecordQuotaEvent(store.QuotaEvent{
			AccountID: accID, Email: email, Tier: "unknown", Summary: "凭据续期失败: " + err.Error(), Abnormal: true,
		})
		s.logWarn("Accounts", "账号 %s 测活失败: %v", email, err)
		return oauth.SubscriptionInfo{}, oauth.QuotaInfo{}, err
	}
	sub, subErr := s.Engine.RPC.FetchSubscription(ctx, tok)
	quota, quotaErr := s.Engine.RPC.FetchUsageInfo(ctx, tok)
	_, _ = s.Engine.Store.UpdateAccount(accID, func(a *store.AccountRecord) error {
		if sub.Status == "ok" {
			a.Subscription = sub
			// 探测确认套餐后清理历史遗留的 rejected 模型拦截标记（保留 verified），避免覆盖升级卡死。
			for k, ms := range a.ModelStates {
				if ms.State == "rejected" {
					delete(a.ModelStates, k)
				}
			}
		} else if sub.Status != "" {
			// 若此前已有确认有效的套餐等级，网络抖动导致的探测失败绝不将其降级覆盖为 unknown/free。
			if a.Subscription.Status != "ok" {
				a.Subscription = sub
			} else {
				a.Subscription.LastAttemptAt = sub.LastAttemptAt
				a.Subscription.ErrorCode = sub.ErrorCode
			}
		}
		if quota.Status == "ok" || (quota.Status != "" && a.Quota.Status != "ok") {
			a.Quota = quota
		}
		return nil
	})
	summary := fmt.Sprintf("Tier=%s · Quota=%s", strings.ToUpper(sub.Tier), quota.Status)
	if len(quota.UsageRows) > 0 && quota.UsageRows[0].ProviderPercent != nil {
		summary = fmt.Sprintf("Tier=%s · %s %.1f%% 已用", strings.ToUpper(sub.Tier), quota.UsageRows[0].Label, *quota.UsageRows[0].ProviderPercent)
	}
	abnormal := subErr != nil || quotaErr != nil
	s.Engine.Store.RecordQuotaEvent(store.QuotaEvent{
		AccountID: accID, Email: email, Tier: sub.Tier, Summary: summary, Abnormal: abnormal,
	})
	if abnormal {
		s.logWarn("Accounts", "账号 %s 配额/等级探测异常 (%s)", email, summary)
	} else {
		s.logInfo("Accounts", "账号 %s 配额/等级探测成功 (%s)", email, summary)
	}
	if subErr != nil {
		return sub, quota, subErr
	}
	return sub, quota, quotaErr
}

func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		TargetAccountID string `json:"target_account_id"`
		AcceptTerms     bool   `json:"accept_terms"`
		ForceConsent    bool   `json:"force_consent"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)

	// 纯手动粘贴回调的 PKCE 授权流程，不监听本地端口。
	stCfg := s.Engine.Store.Settings()
	flow, err := oauth.StartManualFlow(context.Background(), oauth.Config{
		ClientID:     stCfg.OAuthClientID,
		ClientSecret: stCfg.OAuthClientSecret,
		ForceConsent: body.ForceConsent || body.TargetAccountID != "",
		Timeout:      15 * time.Minute,
		TokenURL:     s.Engine.TokenURL,
		UserInfoURL:  s.UserInfoURL,
		HTTPClient:   s.Engine.HTTPClient,
	})
	if err != nil {
		code := "ROBIN_OAUTH_START_FAIL"
		var fe *oauth.FlowError
		if errors.As(err, &fe) {
			code = fe.Code
		}
		s.logError("OAuth", "生成 Google PKCE 授权链接失败: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": code, "message": err.Error()}})
		return
	}

	mf := &managedOAuthFlow{
		ID:              "flow_" + randHex(8),
		TargetAccountID: strings.TrimSpace(body.TargetAccountID),
		AcceptTerms:     body.AcceptTerms,
		Flow:            flow,
		CreatedAt:       time.Now(),
		Status:          "pending",
	}
	s.flowMu.Lock()
	// Evict stale flows older than 20 minutes
	cutoff := time.Now().Add(-20 * time.Minute)
	for k, existing := range s.flows {
		if existing.CreatedAt.Before(cutoff) {
			existing.Flow.Close("ROBIN_OAUTH_EXPIRED")
			delete(s.flows, k)
		}
	}
	s.flows[mf.ID] = mf
	s.flowMu.Unlock()

	s.logInfo("OAuth", "已生成手动粘贴 Google PKCE 授权链接 (flow=%s, redirect=%s)", mf.ID, flow.RedirectURI)

	writeJSON(w, http.StatusOK, map[string]any{
		"flow_id":           mf.ID,
		"authorization_url": flow.AuthorizationURL,
		"redirect_uri":      flow.RedirectURI,
		"mode":              "manual",
		"expires_in_sec":    900,
	})
}

func (s *Server) finalizeOAuthTokens(ctx context.Context, mf *managedOAuthFlow, toks *oauth.TokenSet) (*store.PublicAccountView, string, error) {
	ident, err := oauth.FetchAccountIdentity(ctx, oauth.Config{
		UserInfoURL: s.UserInfoURL,
		HTTPClient:  s.Engine.HTTPClient,
	}, toks.AccessToken)
	if err != nil {
		code := "ROBIN_IDENTITY_FETCH_FAIL"
		var fe *oauth.FlowError
		if errors.As(err, &fe) {
			code = fe.Code
		}
		s.logError("OAuth", "获取 Google 账号身份失败 (%s): %v", code, err)
		return nil, code, err
	}

	if mf.TargetAccountID != "" {
		if existing, ok := s.Engine.Store.GetAccount(mf.TargetAccountID); ok && existing.Subject != "" && existing.Subject != ident.Subject {
			s.logWarn("OAuth", "目标账号重连不匹配 (flow=%s)", mf.ID)
			return nil, "ROBIN_OAUTH_SUBJECT_DIFF", errors.New("登录的 Google 账号与目标重连账号不一致")
		}
	}

	var termsInfo oauth.TermsInfo
	if mf.AcceptTerms {
		ti, _ := s.Engine.RPC.AcceptMainTerms(ctx, toks.AccessToken, "en")
		termsInfo = ti
	}
	subInfo, _ := s.Engine.RPC.FetchSubscription(ctx, toks.AccessToken)
	quotaInfo, _ := s.Engine.RPC.FetchUsageInfo(ctx, toks.AccessToken)

	saved, err := s.Engine.Store.UpsertAccount(&store.AccountRecord{
		ID:           mf.TargetAccountID,
		Email:        ident.Email,
		Subject:      ident.Subject,
		Label:        ident.Name,
		Enabled:      true,
		AccessToken:  toks.AccessToken,
		RefreshToken: toks.RefreshToken,
		ExpiresAt:    toks.ExpiresAt,
		Subscription: subInfo,
		Terms:        termsInfo,
		Quota:        quotaInfo,
	})
	if err != nil {
		s.logError("OAuth", "保存账号凭据失败: %v", err)
		return nil, "ROBIN_STORAGE_FAIL", err
	}

	s.Engine.Store.RecordQuotaEvent(store.QuotaEvent{
		AccountID: saved.ID,
		Email:     saved.Email,
		Tier:      saved.Subscription.Tier,
		Summary:   fmt.Sprintf("新授权入池 (Tier=%s)", strings.ToUpper(saved.Subscription.Tier)),
		Abnormal:  false,
	})
	s.logInfo("OAuth", "Google 账号 %s (%s) 手动回调授权成功并入池, Tier=%s", saved.Email, saved.ID, saved.Subscription.Tier)

	var pub *store.PublicAccountView
	for _, v := range s.Engine.Store.PublicAccounts() {
		if v.ID == saved.ID {
			cp := v
			pub = &cp
			break
		}
	}
	return pub, "", nil
}

func (s *Server) handleOAuthFlowByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/console/accounts/oauth/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_OAUTH_NOT_FOUND"}})
		return
	}
	flowID := parts[0]
	s.flowMu.Lock()
	mf, ok := s.flows[flowID]
	s.flowMu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_OAUTH_EXPIRED", "message": "授权会话不存在或已过期，请重新打开授权弹窗"}})
		return
	}

	if len(parts) == 2 && parts[1] == "callback" {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
			return
		}
		var body struct {
			CallbackURL string `json:"callback_url"`
			AcceptTerms *bool  `json:"accept_terms,omitempty"`
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8192+1))
		if err != nil || len(raw) > 8192 {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_OVERFLOW", "message": "回调 URL 超过 8 KiB 上限"}})
			return
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_CALLBACK_INVALID", "message": "请求 JSON 格式错误"}})
			return
		}
		mf.mu.Lock()
		curStatus := mf.Status
		if body.AcceptTerms != nil {
			mf.AcceptTerms = *body.AcceptTerms
		}
		mf.mu.Unlock()
		if curStatus != "pending" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_OAUTH_NOT_PENDING", "message": "该授权会话已结束，请重新生成链接"}})
			return
		}

		toks, err := mf.Flow.CompleteCallbackURL(body.CallbackURL)
		if err != nil {
			code := "ROBIN_OAUTH_EXCHANGE_FAIL"
			status := http.StatusBadRequest
			msg := err.Error()
			var fe *oauth.FlowError
			if errors.As(err, &fe) {
				code = fe.Code
				status = fe.Status
				if fe.Message != "" {
					msg = fe.Message
				}
			}
			s.logWarn("OAuth", "手动粘贴回调失败 (flow=%s, code=%s): %s", flowID, code, msg)
			writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": msg}})
			return
		}

		finCtx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		pub, errCode, finErr := s.finalizeOAuthTokens(finCtx, mf, toks)
		if finErr != nil {
			mf.mu.Lock()
			mf.Status = "failed"
			mf.ErrorCode = errCode
			mf.ErrorMsg = finErr.Error()
			mf.mu.Unlock()
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "failed", "error": map[string]any{"code": errCode, "message": finErr.Error()}})
			return
		}
		mf.mu.Lock()
		mf.Status = "completed"
		mf.Account = pub
		mf.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"status": "completed", "account": pub})
		return
	}

	if r.Method == http.MethodDelete {
		mf.Flow.Close("ROBIN_OAUTH_CANCELLED")
		s.flowMu.Lock()
		delete(s.flows, flowID)
		s.flowMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	if r.Method == http.MethodGet {
		mf.mu.Lock()
		resp := map[string]any{
			"flow_id":    mf.ID,
			"status":     mf.Status,
			"account":    mf.Account,
			"error_code": mf.ErrorCode,
			"error_msg":  mf.ErrorMsg,
		}
		mf.mu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}
	writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
}

func (s *Server) handleAdminAccountByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/console/accounts/")
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ROUTE_MISSING"}})
		return
	}
	accID := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	switch {
	case action == "" && r.Method == http.MethodPatch:
		var patch struct {
			Label   *string `json:"label"`
			Enabled *bool   `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
			return
		}
		updated, err := s.Engine.Store.UpdateAccount(accID, func(a *store.AccountRecord) error {
			if patch.Label != nil {
				a.Label = strings.TrimSpace(*patch.Label)
			}
			if patch.Enabled != nil {
				a.Enabled = *patch.Enabled
			}
			return nil
		})
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		if patch.Enabled != nil && !*patch.Enabled {
			s.Engine.PrefixCache.EvictByAccount(accID)
		}
		s.logInfo("Accounts", "更新账号 %s (label=%s, enabled=%v)", updated.Email, updated.Label, updated.Enabled)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case action == "" && r.Method == http.MethodDelete:
		if err := s.Engine.Store.DeleteAccount(accID); err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		s.Engine.PrefixCache.EvictByAccount(accID)
		if s.Engine.Uploader != nil && s.Engine.Uploader.Cache != nil {
			s.Engine.Uploader.Cache.DeleteScope(accID)
		}
		s.logInfo("Accounts", "已移除账号 %s", accID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case action == "refresh" && r.Method == http.MethodPost:
		acc, ok := s.Engine.Store.GetAccount(accID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		sub, quota, err := s.refreshSingleAccount(r.Context(), accID, acc.Email)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           err == nil,
			"subscription": sub,
			"quota":        quota,
		})

	case action == "terms" && r.Method == http.MethodPost:
		tok, err := s.Engine.EnsureValidAccessToken(r.Context(), accID)
		if err != nil {
			writeTurnError(w, err)
			return
		}
		ti, err := s.Engine.RPC.AcceptMainTerms(r.Context(), tok, "en")
		_, _ = s.Engine.Store.UpdateAccount(accID, func(a *store.AccountRecord) error {
			a.Terms = ti
			return nil
		})
		if err != nil {
			s.logWarn("Terms", "账号 %s 确认条款失败: %v", accID, err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"terms": ti, "error": map[string]any{"code": ti.ErrorCode, "message": err.Error()}})
			return
		}
		s.logInfo("Terms", "账号 %s 已确认 Gemini 主服务条款 (v%d)", accID, ti.Version)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "terms": ti})

	case action == "test" && r.Method == http.MethodPost:
		if _, ok := s.Engine.Store.GetAccount(accID); !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		var body struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		if body.Model == "" {
			body.Model = "gemini-neon"
		}
		if strings.TrimSpace(body.Prompt) == "" {
			body.Prompt = "Reply with OK."
		}
		pol, _ := toolproto.CompilePolicy(nil, "none")
		msgs := []cache.ChatMessage{{Role: "user", Content: body.Prompt}}
		sysPrompt, fullPrompt, _ := assembleTurnPrompt(msgs, pol, nil)
		res, err := s.Engine.ExecuteTurn(r.Context(), engine.TurnRequest{
			OwnerID:        "admin_test",
			Partition:      "admin",
			ForceAccountID: accID,
			Model:          body.Model,
			ThinkingLevel:  1,
			Messages:       msgs,
			SystemPrompt:   sysPrompt,
			FullPrompt:     fullPrompt,
			Policy:         pol,
			StoreDisabled:  true,
		})
		if err != nil {
			s.logWarn("Test", "账号 %s 冒烟测试失败 (%s): %v", accID, body.Model, err)
			writeTurnError(w, err)
			return
		}
		s.logInfo("Test", "账号 %s 模型 %s 冒烟测试成功", accID, res.Model)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"model":      res.Model,
			"account_id": res.AccountID,
			"text":       res.Text,
		})

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ROUTE_MISSING"}})
	}
}

func sanitizedSettings(cfg store.Settings) store.Settings {
	cfg.TunnelToken = ""
	return cfg
}

func (s *Server) hasActiveAPIKey() bool {
	if s.Engine == nil || s.Engine.Store == nil {
		return false
	}
	for _, k := range s.Engine.Store.ListAPIKeys() {
		if !k.Revoked {
			return true
		}
	}
	return false
}

func (s *Server) tunnelStatus() cftunnel.Status {
	if s.Tunnel == nil {
		return cftunnel.Status{State: "stopped", Mode: cftunnel.ModeQuick}
	}
	return s.Tunnel.Status()
}

// StartTunnelIfConfigured 在服务启动后按持久化配置自动拉起内置 Cloudflare Tunnel。
func (s *Server) StartTunnelIfConfigured() {
	if s.Tunnel == nil || s.Engine == nil || s.Engine.Store == nil {
		return
	}
	cfg := s.Engine.Store.Settings()
	tcfg := cftunnel.Config{
		Enabled:    cfg.TunnelEnabled,
		Mode:       cfg.TunnelMode,
		Token:      cfg.TunnelToken,
		AllowAdmin: cfg.TunnelAllowAdmin,
	}
	s.Tunnel.SyncConfig(tcfg)
	if !cfg.TunnelEnabled {
		return
	}
	if !s.hasActiveAPIKey() {
		s.logWarn("Tunnel", "已跳过自动开启公网穿透：尚未创建任何未吊销的 API 密钥，请先签发密钥后再手动开启")
		return
	}
	if err := s.Tunnel.Start(tcfg); err != nil {
		s.logWarn("Tunnel", "自动启动 Cloudflare Tunnel 失败: %v", err)
	}
}

func (s *Server) handleAdminTunnelStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	writeJSON(w, http.StatusOK, s.tunnelStatus())
}

func (s *Server) handleAdminTunnelConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		Mode       *string `json:"mode"`
		Token      *string `json:"token"`
		ClearToken bool    `json:"clear_token"`
		AllowAdmin *bool   `json:"allow_admin"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
		return
	}
	if body.Token != nil {
		trimmed := strings.TrimSpace(*body.Token)
		if trimmed != "" {
			if _, err := cftunnel.ParseToken(trimmed); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": map[string]any{
						"code":    "ROBIN_TUNNEL_TOKEN_INVALID",
						"message": "Cloudflare Tunnel Token 格式无效，请粘贴完整的 eyJ... Base64 令牌或 cloudflared service install 命令",
					},
				})
				return
			}
		}
	}
	updated, err := s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		if body.Mode != nil {
			cfg.TunnelMode = cftunnel.NormalizeMode(*body.Mode)
		}
		if body.ClearToken {
			cfg.TunnelToken = ""
		} else if body.Token != nil && strings.TrimSpace(*body.Token) != "" {
			cfg.TunnelToken = cftunnel.ExtractToken(*body.Token)
		}
		if body.AllowAdmin != nil {
			cfg.TunnelAllowAdmin = *body.AllowAdmin
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_CONFIG_SAVE_FAIL", "message": err.Error()}})
		return
	}
	if s.Tunnel != nil {
		s.Tunnel.SyncConfig(cftunnel.Config{
			Enabled:    updated.TunnelEnabled,
			Mode:       updated.TunnelMode,
			Token:      updated.TunnelToken,
			AllowAdmin: updated.TunnelAllowAdmin,
		})
	}
	s.logInfo("Tunnel", "已保存公网穿透配置 (mode=%s, allow_admin=%v, token=%s)",
		updated.TunnelMode, updated.TunnelAllowAdmin, cftunnel.RedactToken(updated.TunnelToken))
	writeJSON(w, http.StatusOK, s.tunnelStatus())
}

func (s *Server) handleAdminTunnelStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if !s.hasActiveAPIKey() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"code":    "ROBIN_TUNNEL_API_KEY_REQUIRED",
				"message": "开启公网穿透前，请先在「API 密钥」页面创建至少 1 把未停用的密钥（API Key）",
			},
		})
		return
	}
	var body struct {
		Mode       *string `json:"mode"`
		Token      *string `json:"token"`
		AllowAdmin *bool   `json:"allow_admin"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&body)
	}

	cur := s.Engine.Store.Settings()
	mode := cur.TunnelMode
	if body.Mode != nil {
		mode = cftunnel.NormalizeMode(*body.Mode)
	}
	token := cur.TunnelToken
	if body.Token != nil && strings.TrimSpace(*body.Token) != "" {
		token = cftunnel.ExtractToken(*body.Token)
	}
	allowAdmin := cur.TunnelAllowAdmin
	if body.AllowAdmin != nil {
		allowAdmin = *body.AllowAdmin
	}

	if mode == cftunnel.ModeNamed {
		if _, err := cftunnel.ParseToken(token); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{
					"code":    "ROBIN_TUNNEL_TOKEN_INVALID",
					"message": "请先输入有效的 Cloudflare Named Tunnel Token（支持粘贴 eyJ... 或 cloudflared service install 命令）",
				},
			})
			return
		}
	}

	updated, err := s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		cfg.TunnelEnabled = true
		cfg.TunnelMode = mode
		cfg.TunnelToken = token
		cfg.TunnelAllowAdmin = allowAdmin
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": "ROBIN_CONFIG_SAVE_FAIL", "message": err.Error()}})
		return
	}

	if err := s.Tunnel.Start(cftunnel.Config{
		Enabled:    true,
		Mode:       updated.TunnelMode,
		Token:      updated.TunnelToken,
		AllowAdmin: updated.TunnelAllowAdmin,
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_TUNNEL_START_FAIL", "message": err.Error()}})
		return
	}
	s.logInfo("Tunnel", "已启动 Cloudflare Tunnel (mode=%s, allow_admin=%v, token=%s)",
		updated.TunnelMode, updated.TunnelAllowAdmin, cftunnel.RedactToken(updated.TunnelToken))
	writeJSON(w, http.StatusOK, s.tunnelStatus())
}

func (s *Server) handleAdminTunnelStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Tunnel != nil {
		s.Tunnel.Stop()
	}
	_, _ = s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		cfg.TunnelEnabled = false
		return nil
	})
	s.logInfo("Tunnel", "已停止 Cloudflare Tunnel 公网穿透")
	writeJSON(w, http.StatusOK, s.tunnelStatus())
}

func (s *Server) handleAdminTunnelRegenerate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if !s.hasActiveAPIKey() {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"code":    "ROBIN_TUNNEL_API_KEY_REQUIRED",
				"message": "开启公网穿透前，请先在「API 密钥」页面创建至少 1 把未停用的密钥（API Key）",
			},
		})
		return
	}
	updated, err := s.Engine.Store.UpdateSettings(func(cfg *store.Settings) error {
		cfg.TunnelEnabled = true
		cfg.TunnelMode = cftunnel.ModeQuick
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": "ROBIN_CONFIG_SAVE_FAIL", "message": err.Error()}})
		return
	}
	if err := s.Tunnel.Start(cftunnel.Config{
		Enabled:    true,
		Mode:       cftunnel.ModeQuick,
		Token:      updated.TunnelToken,
		AllowAdmin: updated.TunnelAllowAdmin,
	}); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_TUNNEL_START_FAIL", "message": err.Error()}})
		return
	}
	s.logInfo("Tunnel", "正在重新生成临时公网域名 (Quick Tunnel)...")
	writeJSON(w, http.StatusOK, s.tunnelStatus())
}
