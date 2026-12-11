package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
)

const (
	adminCookieName = "robin2api_console_sid"
	sessionTTL      = 24 * time.Hour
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
	Proxy           string // outbound proxy the new account will use; empty = global egress
	// Mode says where the operator signs in: "manual" (the default, in their own browser, then they paste
	// the callback address) or "browser" (in the server's browser shown in the console window).
	// browser records the progress of a "browser" authorisation.
	Mode    string
	browser *browserRun

	mu        sync.Mutex
	Status    string // "pending" | "completed" | "failed"
	Account   *store.PublicAccountView
	ErrorCode string
	ErrorMsg  string
	// LoginReused 说明服务器浏览器启动时带上了 AIStudio2API 里同一个账号的登录状态（授权开始后不再变化）
	LoginReused bool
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
	mux.HandleFunc("/api/console/egress/nodes", s.requireAdmin(s.handleEgressNodes))
	mux.HandleFunc("/api/console/fingerprints", s.requireAdmin(s.handleFingerprints))
	mux.HandleFunc("/api/console/logs", s.requireAdmin(s.handleAdminLogs))
	mux.HandleFunc("/api/console/keys", s.requireAdmin(s.handleAdminKeys))
	mux.HandleFunc("/api/console/keys/", s.requireAdmin(s.handleAdminKeyByID))

	mux.HandleFunc("/api/console/accounts/refresh-all", s.requireAdmin(s.handleAdminRefreshAll))
	mux.HandleFunc("/api/console/accounts/oauth/begin", s.requireAdmin(s.handleOAuthStart))
	mux.HandleFunc("/api/console/accounts/oauth/browser/begin", s.requireAdmin(s.handleOAuthBrowserBegin))
	mux.HandleFunc("/api/console/accounts/oauth/browser/", s.requireAdmin(s.handleOAuthBrowserFlow))
	mux.HandleFunc("/api/console/accounts/oauth/", s.requireAdmin(s.handleOAuthFlowByID))
	mux.HandleFunc("/api/console/accounts/", s.requireAdmin(s.handleAdminAccountByID))
	mux.HandleFunc("/api/console/weblogin/begin", s.requireAdmin(s.handleWebLoginBegin))
	mux.HandleFunc("/api/console/weblogin/", s.requireAdmin(s.handleWebLogin))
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
	sess := &adminSession{ID: sid, CSRFToken: csrf, ExpiresAt: time.Now().Add(sessionTTL)}
	s.sessionMu.Lock()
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

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	if s.Engine.Store.NeedsSetup() {
		writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{"code": "ROBIN_INIT_REQUIRED", "message": "请先设置初始管理员密码"}})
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
		s.logWarn("Admin", "管理台登录失败：密码错误 (remote=%s)", r.RemoteAddr)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "ROBIN_SECRET_MISMATCH", "message": "管理员密码错误"}})
		return
	}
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
	s.logInfo("Admin", "管理员登录密码已更新")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	cfg := s.Engine.Store.Settings()
	pubAccs := s.Engine.Store.PublicAccounts()
	for i := range pubAccs {
		pubAccs[i].HasFingerprint = s.fingerprints.hasAccount(pubAccs[i].ID)
	}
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
		"settings":         cfg,
		"accounts":         pubAccs,
		"api_keys":         s.Engine.Store.ListAPIKeys(),
		"queue":            s.Engine.Queue.Snapshot(),
		"prefix_cache":     s.Engine.PrefixCache.Snapshot(cfg.PrefixCacheEnabled),
		"runtime":          s.Engine.Pool.RuntimeSnapshot(),
		"models":           models,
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
		"ok":        true,
		"refreshed": refreshed,
		"models":    models,
	})
}

// handleAdminModelsRules updates disabled_models and custom model_aliases.
func (s *Server) handleAdminModelsRules(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var body struct {
		DisabledModels *[]string          `json:"disabled_models"`
		ModelAliases   *map[string]string `json:"model_aliases"`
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
					if _, ok := engine.CanonicalModel(v); ok {
						clean[k] = v
					}
				}
			}
			cfg.ModelAliases = clean
		}
		return nil
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_MODEL_RULE_ERR", "message": err.Error()}})
		return
	}
	s.logInfo("Models", "已更新模型规则 (禁用=%d, 别名=%d)", len(updated.DisabledModels), len(updated.ModelAliases))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"disabled_models": updated.DisabledModels,
		"model_aliases":   updated.ModelAliases,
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
		s.logWarn("Proxy", "出站代理测活失败 (%s): %v", proxy.MaskURL(targetProxy), err)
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

// probeEgress asks a public IP information service which network the client leaves through.
// Only the fields useful to an operator are kept: address, location and owning network.
// handleEgressNodes lists the exits offered by the host's node bridge, so the console can offer them for
// selection instead of making the operator type proxy addresses. The list file is written by the operator and
// holds names, loopback ports and probe results only: the proxy address is built here from the port, so the
// file can never point an account at an arbitrary host.
func (s *Server) handleEgressNodes(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": map[string]string{
			"code": "METHOD_NOT_ALLOWED", "message": "只支持 GET",
		}})
		return
	}
	// Bounds keep a broken or bloated list file from costing the gateway memory or time.
	const maxListBytes, maxNodes = 1 << 20, 200
	type bridgeNode struct {
		Name     string `json:"name"`
		Port     int    `json:"port"`
		Place    string `json:"place"`
		Country  string `json:"country"`
		GoogleOK bool   `json:"google_ok"`
		Source   string `json:"source"`
	}
	nodes := make([]map[string]any, 0, 16)
	available, updatedAt := false, ""
	if s.EgressNodesFile != "" {
		data, rerr := readSmallFile(s.EgressNodesFile, maxListBytes)
		switch {
		case rerr == nil:
		case os.IsNotExist(rerr):
			// The bridge has not written the list yet: the state before its first sync, not an error.
		default:
			s.logWarn("Egress", "出口节点清单读取失败: %v", rerr)
		}
		if rerr == nil {
			// Entries are decoded one by one, so a single entry of the wrong shape cannot hide the whole list.
			var doc struct {
				UpdatedAt string            `json:"updated_at"`
				Nodes     []json.RawMessage `json:"nodes"`
			}
			if jerr := json.Unmarshal(data, &doc); jerr != nil {
				s.logWarn("Egress", "出口节点清单不是完整的 JSON（可能正在写入），本次按没有清单处理")
			} else {
				available, updatedAt = true, clipRunes(doc.UpdatedAt, 40)
				dropped := 0
				for _, raw := range doc.Nodes {
					var n bridgeNode
					if json.Unmarshal(raw, &n) != nil {
						dropped++
						continue
					}
					name := strings.TrimSpace(n.Name)
					if n.Port < 1 || n.Port > 65535 || name == "" || strings.ContainsAny(name, "\r\n\t") {
						dropped++
						continue
					}
					if len(nodes) == maxNodes {
						s.logWarn("Egress", "出口节点清单超过 %d 条，只把前 %d 条提供选择", maxNodes, maxNodes)
						break
					}
					nodes = append(nodes, map[string]any{
						"name":      clipRunes(name, 120),
						"port":      n.Port,
						"proxy":     fmt.Sprintf("http://127.0.0.1:%d", n.Port),
						"place":     clipRunes(n.Place, 120),
						"country":   clipRunes(n.Country, 8),
						"google_ok": n.GoogleOK,
						"source":    clipRunes(n.Source, 40),
					})
				}
				if dropped > 0 {
					s.logWarn("Egress", "出口节点清单里有 %d 条无法识别，已跳过", dropped)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "available": available, "updated_at": updatedAt, "nodes": nodes,
	})
}

// readSmallFile reads a file that is expected to be small and refuses one larger than limit bytes.
func readSmallFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file is larger than %d bytes", limit)
	}
	return data, nil
}

// clipRunes shortens text coming from an operator-written file before it is echoed to the console.
func clipRunes(text string, limit int) string {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > limit {
		return string(r[:limit])
	}
	return text
}

func (s *Server) probeEgress(ctx context.Context, client *http.Client) (map[string]any, int64, error) {
	infoURL := s.EgressInfoURL
	if infoURL == "" {
		infoURL = "https://ipinfo.io/json"
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, infoURL, nil)
	if err != nil {
		return nil, 0, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return nil, latencyMs, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, latencyMs, fmt.Errorf("exit lookup returned HTTP %d", resp.StatusCode)
	}
	var raw map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&raw); err != nil {
		return nil, latencyMs, err
	}
	info := make(map[string]any, 8)
	for _, k := range []string{"ip", "city", "region", "country", "country_name", "org", "timezone"} {
		if v, ok := raw[k]; ok && v != nil && v != "" {
			info[k] = v
		}
	}
	return info, latencyMs, nil
}

func (s *Server) handleAdminSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, s.Engine.Store.Settings())
		return
	}
	if r.Method != http.MethodPatch && r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": map[string]any{"code": "ROBIN_METHOD_FORBIDDEN"}})
		return
	}
	var patch struct {
		LogLevel                *string `json:"log_level"`
		MaxConcurrent           *int    `json:"max_concurrent"`
		MaxRequestImages        *int    `json:"max_request_images"`
		QueueWaitMs             *int    `json:"queue_wait_ms"`
		QueueMaxPending         *int    `json:"queue_max_pending"`
		DowngradeBackoffRetries *int    `json:"downgrade_backoff_retries"`
		PrefixCacheEnabled      *bool   `json:"prefix_cache_enabled"`
		NativeYoutubeEnabled    *bool   `json:"native_youtube_enabled"`
		OutboundProxy           *string `json:"outbound_proxy"`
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
	writeJSON(w, http.StatusOK, updated)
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
	// Quota and tier are queried through the account's own proxy, like every other request of this account.
	acc, ok := s.Engine.Store.GetAccount(accID)
	if !ok {
		return oauth.SubscriptionInfo{}, oauth.QuotaInfo{}, errors.New("store: account not found")
	}
	_, rpc, egErr := s.Engine.EgressFor(acc.Proxy)
	if egErr != nil {
		s.Engine.Store.RecordQuotaEvent(store.QuotaEvent{
			AccountID: accID, Email: email, Tier: "unknown", Summary: "账号代理地址无效", Abnormal: true,
		})
		s.logWarn("Accounts", "账号 %s 测活失败: 账号代理地址无效", email)
		return oauth.SubscriptionInfo{}, oauth.QuotaInfo{}, egErr
	}
	sub, subErr := rpc.FetchSubscription(ctx, tok)
	quota, quotaErr := rpc.FetchUsageInfo(ctx, tok)
	_, _ = s.Engine.Store.UpdateAccount(accID, func(a *store.AccountRecord) error {
		if sub.Status != "" {
			a.Subscription = sub
		}
		if quota.Status != "" {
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

// startManagedFlow 创建一个手动粘贴回调的 PKCE 授权流程（不监听本地端口）；授权链接对应的凭据交换经 oauthClient
func (s *Server) startManagedFlow(oauthClient *http.Client, forceConsent bool) (*oauth.LoopbackFlow, error) {
	stCfg := s.Engine.Store.Settings()
	flow, err := oauth.StartManualFlow(context.Background(), oauth.Config{
		ClientID:     stCfg.OAuthClientID,
		ClientSecret: stCfg.OAuthClientSecret,
		ForceConsent: forceConsent,
		Timeout:      15 * time.Minute,
		TokenURL:     s.Engine.TokenURL,
		UserInfoURL:  s.UserInfoURL,
		HTTPClient:   oauthClient,
	})
	if err != nil {
		s.logError("OAuth", "生成 Google PKCE 授权链接失败: %v", err)
		return nil, err
	}
	return flow, nil
}

// writeOAuthStartError 写出创建授权流程失败的原因
func (s *Server) writeOAuthStartError(w http.ResponseWriter, err error) {
	code := "ROBIN_OAUTH_START_FAIL"
	var fe *oauth.FlowError
	if errors.As(err, &fe) {
		code = fe.Code
	}
	writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{"code": code, "message": err.Error()}})
}

// registerFlow 登记一个授权会话，并清理超过 20 分钟的旧会话（它们的授权链接早已失效）
func (s *Server) registerFlow(flow *oauth.LoopbackFlow, targetID string, acceptTerms bool, accountProxy string) *managedOAuthFlow {
	mf := &managedOAuthFlow{
		ID:              "flow_" + randHex(8),
		TargetAccountID: targetID,
		AcceptTerms:     acceptTerms,
		Flow:            flow,
		CreatedAt:       time.Now(),
		Status:          "pending",
		Proxy:           accountProxy,
	}
	s.flowMu.Lock()
	// Evict stale flows older than 20 minutes
	cutoff := time.Now().Add(-20 * time.Minute)
	for k, existing := range s.flows {
		if existing.CreatedAt.Before(cutoff) {
			s.stopBrowserFlow(existing)
			existing.Flow.Close("ROBIN_OAUTH_EXPIRED")
			delete(s.flows, k)
		}
	}
	s.flows[mf.ID] = mf
	s.flowMu.Unlock()
	return mf
}

// dropFlow 删除一个授权会话
func (s *Server) dropFlow(mf *managedOAuthFlow) {
	s.flowMu.Lock()
	delete(s.flows, mf.ID)
	s.flowMu.Unlock()
}

// stopBrowserFlow 结束服务器浏览器授权的浏览器会话（如果有）；远程窗口随后显示连接已断开
func (s *Server) stopBrowserFlow(mf *managedOAuthFlow) {
	mf.mu.Lock()
	run := mf.browser
	mf.mu.Unlock()
	if run != nil {
		run.stop()
	}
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
		Proxy           string `json:"proxy"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)

	// The account's own proxy is checked before the operator starts the Google consent screen, so a wrong
	// address is reported here instead of after the authorization.
	accountProxy, perr := proxy.NormalizeURL(body.Proxy)
	if perr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_PROXY_INVALID", "message": "账号代理地址无效：" + perr.Error()}})
		return
	}
	targetID := strings.TrimSpace(body.TargetAccountID)
	// When an existing account is re-authorised, the form shows the stored address with its password hidden.
	// Sending that masked text back means "keep this account's exit" (same rule as the account edit form), so
	// the stored address is used: the masked text must neither be used to connect nor be stored.
	if targetID != "" && accountProxy != "" {
		if existing, ok := s.Engine.Store.GetAccount(targetID); ok && accountProxy == proxy.MaskURL(existing.Proxy) {
			accountProxy = existing.Proxy
		}
	}
	oauthClient, _, err := s.Engine.EgressFor(accountProxy)
	if err != nil {
		writeTurnError(w, err)
		return
	}
	if accountProxy != "" {
		probeURL := s.ProxyTestURL
		if probeURL == "" {
			probeURL = "https://www.googleapis.com/generate_204"
		}
		probeCtx, cancelProbe := context.WithTimeout(r.Context(), 10*time.Second)
		probeReq, _ := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
		var probeResp *http.Response
		if probeReq != nil {
			probeResp, err = oauthClient.Do(probeReq)
		}
		cancelProbe()
		if probeResp != nil {
			_ = probeResp.Body.Close()
		}
		if err != nil {
			s.logWarn("Accounts", "账号代理不通 (%s): %v", proxy.MaskURL(accountProxy), err)
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
				"code":    "ROBIN_ACCOUNT_PROXY_UNREACHABLE",
				"message": "账号代理连不上 Google，请先检查代理地址：" + err.Error(),
			}})
			return
		}
	}

	// 纯手动粘贴回调的 PKCE 授权流程，不监听本地端口。
	flow, err := s.startManagedFlow(oauthClient, body.ForceConsent || body.TargetAccountID != "")
	if err != nil {
		s.writeOAuthStartError(w, err)
		return
	}

	mf := s.registerFlow(flow, targetID, body.AcceptTerms, accountProxy)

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
	// The whole onboarding of this account leaves through its own proxy, from the identity lookup onwards.
	client, rpc, egErr := s.Engine.EgressFor(mf.Proxy)
	if egErr != nil {
		s.logError("OAuth", "账号代理地址无效 (flow=%s)", mf.ID)
		return nil, engine.AccountProxyInvalidCode, errors.New("账号代理地址无效，请改正后重试")
	}
	ident, err := oauth.FetchAccountIdentity(ctx, oauth.Config{
		UserInfoURL: s.UserInfoURL,
		HTTPClient:  client,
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
		ti, _ := rpc.AcceptMainTerms(ctx, toks.AccessToken, "en")
		termsInfo = ti
	}
	subInfo, _ := rpc.FetchSubscription(ctx, toks.AccessToken)
	quotaInfo, _ := rpc.FetchUsageInfo(ctx, toks.AccessToken)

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
		Proxy:        mf.Proxy,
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
		s.stopBrowserFlow(mf)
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
			Proxy   *string `json:"proxy"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&patch); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_PAYLOAD_NOT_JSON"}})
			return
		}
		var proxyErr error
		updated, err := s.Engine.Store.UpdateAccount(accID, func(a *store.AccountRecord) error {
			if patch.Label != nil {
				a.Label = strings.TrimSpace(*patch.Label)
			}
			if patch.Enabled != nil {
				a.Enabled = *patch.Enabled
			}
			if patch.Proxy != nil {
				norm, nerr := proxy.NormalizeURL(*patch.Proxy)
				if nerr != nil {
					proxyErr = nerr
					return nerr
				}
				// The edit form echoes the masked value when the operator left the address untouched.
				if norm != proxy.MaskURL(a.Proxy) {
					a.Proxy = norm
				}
			}
			return nil
		})
		if err != nil {
			if proxyErr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_PROXY_INVALID", "message": "账号代理地址无效：" + proxyErr.Error()}})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		if patch.Proxy != nil {
			// A changed exit invalidates conversation state that was created through the previous one.
			s.Engine.PrefixCache.EvictByAccount(accID)
		}
		if patch.Enabled != nil && !*patch.Enabled {
			s.Engine.PrefixCache.EvictByAccount(accID)
		}
		s.logInfo("Accounts", "更新账号 %s (label=%s, enabled=%v, proxy=%s)", updated.Email, updated.Label, updated.Enabled, proxy.MaskURL(updated.Proxy))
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
		s.fingerprints.removeAccount(accID)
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
		acc, ok := s.Engine.Store.GetAccount(accID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		_, rpc, err := s.Engine.EgressFor(acc.Proxy)
		if err != nil {
			writeTurnError(w, err)
			return
		}
		tok, err := s.Engine.EnsureValidAccessToken(r.Context(), accID)
		if err != nil {
			writeTurnError(w, err)
			return
		}
		ti, err := rpc.AcceptMainTerms(r.Context(), tok, "en")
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

	case action == "egress" && r.Method == http.MethodPost:
		// Reports where this account's traffic leaves the network (the account proxy, or the global egress).
		acc, ok := s.Engine.Store.GetAccount(accID)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]any{"code": "ROBIN_ACCOUNT_MISSING"}})
			return
		}
		client, _, err := s.Engine.EgressFor(acc.Proxy)
		if err != nil {
			writeTurnError(w, err)
			return
		}
		info, latencyMs, err := s.probeEgress(r.Context(), client)
		if err != nil {
			s.logWarn("Accounts", "账号 %s 出口探测失败 (proxy=%s): %v", accID, proxy.MaskURL(acc.Proxy), err)
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "proxy": proxy.MaskURL(acc.Proxy), "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"proxy":      proxy.MaskURL(acc.Proxy),
			"has_proxy":  strings.TrimSpace(acc.Proxy) != "",
			"latency_ms": latencyMs,
			"exit":       info,
		})

	case action == "test" && r.Method == http.MethodPost:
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
			OwnerID:       "admin_test",
			Partition:     "admin",
			SessionHint:   accID,
			Model:         body.Model,
			ThinkingLevel: 1,
			Messages:      msgs,
			SystemPrompt:  sysPrompt,
			FullPrompt:    fullPrompt,
			Policy:        pol,
			StoreDisabled: true,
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
