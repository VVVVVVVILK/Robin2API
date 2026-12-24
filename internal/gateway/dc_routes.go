package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/geminihistory"
	"github.com/vilk/robin2api/internal/quota"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/usage"
)

// ---------- 统一错误信封 ----------

type dcErrorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func writeDCError(w http.ResponseWriter, status int, code, message string, retryable bool, details map[string]any) {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": dcErrorBody{
		Code: code, Message: message, Retryable: retryable, Details: details,
	}})
}

func writeDCMethodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeDCError(w, http.StatusMethodNotAllowed, "ROBIN_METHOD_FORBIDDEN", "method not allowed", false, nil)
}

func writeDCFeatureDisabled(w http.ResponseWriter) {
	writeDCError(w, http.StatusServiceUnavailable, "ROBIN_FEATURE_DISABLED", "feature disabled", false, nil)
}

// ---------- 路由注册（独立函数，不改变旧路径） ----------

func (s *Server) registerDCRoutes(mux *http.ServeMux) {
	// D：业务只读查询（服务端绑定 Scope，限流 + no-store）。
	mux.HandleFunc("/v1/usage", s.requireDCUsageQuery(s.handleDCUsage))
	mux.HandleFunc("/v1/usage/history", s.requireDCUsageQuery(s.handleDCUsageHistory))
	mux.HandleFunc("/v1/usage/quota", s.requireDCUsageQuery(s.handleDCUsageQuota))

	// D：管理额度查询与刷新（requireAdmin 统一校验会话与写 CSRF）。
	mux.HandleFunc("/api/admin/usage/quota", s.requireAdmin(s.handleDCAdminUsageQuota))
	mux.HandleFunc("/api/admin/usage/quota/refresh", s.requireAdmin(s.handleDCAdminUsageQuotaRefresh))

	// F：对话清理能力与任务路由（仅管理员 mux；不挂 /v1 或 /mcp）。
	mux.HandleFunc("/api/admin/conversations/capabilities", s.requireAdmin(s.handleDCConvCapabilities))
	mux.HandleFunc("/api/admin/conversations/preview", s.requireAdmin(s.handleDCConvPreview))
	mux.HandleFunc("/api/admin/conversations/jobs", s.requireAdmin(s.handleDCConvListOrCreateJobs))
	mux.HandleFunc("/api/admin/conversations/jobs/", s.requireAdmin(s.handleDCConvJobByID))
}

// ---------- D 业务查询 ----------

func (s *Server) quotaHandler() *quota.Handler {
	if s == nil || s.dc == nil || s.dc.quota == nil {
		return nil
	}
	h := quota.NewHandler(s.dc.quota,
		quota.WithUsageReader(dcUsageReader{reader: s.dc.reader}),
		quota.WithBusinessAuthenticator(dcBusinessAuth{s: s}),
		quota.WithAdminAuthenticator(dcAdminAuth{s: s}),
		quota.WithQueryRateLimiter(s.queryLimiter()),
	)
	if s.dc.quotaAdminViewOverride != nil {
		h.SetAdminViewFunc(s.dc.quotaAdminViewOverride)
	}
	return h
}

func (s *Server) queryLimiter() *queryWindowLimiter {
	if s == nil || s.dc == nil {
		return nil
	}
	s.dc.limiterOnce.Do(func() {
		if s.dc.queryLimiterOverride != nil {
			s.dc.limiter = s.dc.queryLimiterOverride
			return
		}
		s.dc.limiter = newQueryWindowLimiter(120, time.Minute, s.dc.now)
	})
	lim, _ := s.dc.limiter.(*queryWindowLimiter)
	return lim
}

func (s *Server) requireDCUsageQuery(next func(w http.ResponseWriter, r *http.Request, h *quota.Handler)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		h := s.quotaHandler()
		if h == nil {
			writeDCFeatureDisabled(w)
			return
		}
		next(w, r, h)
	}
}

func (s *Server) handleDCUsage(w http.ResponseWriter, r *http.Request, h *quota.Handler) {
	h.Usage(w, r)
}

func (s *Server) handleDCUsageHistory(w http.ResponseWriter, r *http.Request, h *quota.Handler) {
	h.History(w, r)
}

func (s *Server) handleDCUsageQuota(w http.ResponseWriter, r *http.Request, h *quota.Handler) {
	h.Quota(w, r)
}

// ---------- D 管理额度 ----------

func (s *Server) handleDCAdminUsageQuota(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDCMethodNotAllowed(w, http.MethodGet)
		return
	}
	h := s.quotaHandler()
	if h == nil {
		writeDCFeatureDisabled(w)
		return
	}
	h.AdminQuota(w, r)
}

func (s *Server) handleDCAdminUsageQuotaRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDCMethodNotAllowed(w, http.MethodPost)
		return
	}
	h := s.quotaHandler()
	if h == nil {
		writeDCFeatureDisabled(w)
		return
	}
	// 写操作由 requireAdmin 统一校验会话与 CSRF；此处仅执行额度刷新语义。
	h.Refresh(w, r)
}

// ---------- 管理端 GET /api/admin/usage ----------

var adminUsageNewFilters = []string{"key_id", "account_id", "model", "key", "account"}

// handleAdminUsageDCAware 保留旧字段和旧 days 回退行为；携带任一新筛选参数时改用严格 400 校验。
func (s *Server) handleAdminUsageDCAware(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDCMethodNotAllowed(w, http.MethodGet)
		return
	}
	q := r.URL.Query()
	hasNewFilter := false
	for _, name := range adminUsageNewFilters {
		if _, ok := q[name]; ok {
			hasNewFilter = true
			break
		}
	}
	if !hasNewFilter {
		// 旧行为：days 非法或缺失回退为 7；没有 v2 存储时仍返回旧 Tracker 报告。
		days := 7
		if rawDays := strings.TrimSpace(q.Get("days")); rawDays != "" {
			if n, err := strconv.Atoi(rawDays); err == nil && (n == 7 || n == 14 || n == 30) {
				days = n
			}
		}
		if s.dc == nil || s.dc.reader == nil {
			writeJSON(w, http.StatusOK, s.Usage.Report(days))
			return
		}
		rep, err := s.dc.reader.Report(r.Context(), usage.Query{Admin: true, Days: days})
		if err != nil {
			s.writeLegacyUsageFallback(w, days)
			return
		}
		s.writeAdminUsageReport(w, rep)
		return
	}
	// 严格校验路径。
	days, err := parseAdminUsageDaysStrict(q)
	if err != nil {
		writeDCError(w, http.StatusBadRequest, "ROBIN_USAGE_DAYS_INVALID", "days must be 7, 14 or 30", false, nil)
		return
	}
	keyID, ok := singleFilterValue(q, "key_id", "key")
	if !ok {
		writeDCError(w, http.StatusBadRequest, "ROBIN_PARAM_INVALID", "invalid key filter", false, nil)
		return
	}
	accountID, ok := singleFilterValue(q, "account_id", "account")
	if !ok {
		writeDCError(w, http.StatusBadRequest, "ROBIN_PARAM_INVALID", "invalid account filter", false, nil)
		return
	}
	model := strings.TrimSpace(q.Get("model"))
	if len(q["model"]) > 1 {
		writeDCError(w, http.StatusBadRequest, "ROBIN_PARAM_INVALID", "invalid model filter", false, nil)
		return
	}
	if s.dc == nil || s.dc.reader == nil {
		writeDCError(w, http.StatusServiceUnavailable, "ROBIN_USAGE_PERSISTENCE_UNHEALTHY", "usage persistence unavailable", true, nil)
		return
	}
	rep, err := s.dc.reader.Report(r.Context(), usage.Query{
		Admin: true, Days: days, KeyID: keyID, AccountID: accountID, Model: model,
	})
	if err != nil {
		if isUsageScopeError(err) {
			writeDCError(w, http.StatusBadRequest, "ROBIN_PARAM_INVALID", "invalid usage filter", false, nil)
			return
		}
		writeDCError(w, http.StatusServiceUnavailable, "ROBIN_USAGE_PERSISTENCE_UNHEALTHY", "usage persistence unavailable", true, nil)
		return
	}
	s.writeAdminUsageReport(w, rep)
}

// adminUsageResponse 在 v2 Report 基础上补齐管理台（G）展示用的脱敏标签与清空标记。
// by_key/by_account/legacy_unassigned/timezone/estimated/tracking_since/persistence 均由 C 输出；
// 这里只额外附加 label（Key 名称或匿名 ID；账号脱敏标签）和 cleared，不改变任何计数或归属。
type adminUsageResponse struct {
	usage.Report
	Cleared bool `json:"cleared"`
}

func (s *Server) writeAdminUsageReport(w http.ResponseWriter, rep usage.Report) {
	keyLabels := map[string]string{}
	accountLabels := map[string]string{}
	if s != nil && s.Engine != nil && s.Engine.Store != nil {
		for _, key := range s.Engine.Store.ListAPIKeys() {
			name := strings.TrimSpace(key.Name)
			if name == "" {
				name = key.ID
			}
			keyLabels[key.ID] = name
		}
		for _, acc := range s.Engine.Store.ListAccounts() {
			if acc == nil {
				continue
			}
			accountLabels[acc.ID] = usage.MaskAccountLabel(acc.Label, acc.Email, acc.ID)
		}
	}
	for i := range rep.ByKey {
		if label, ok := keyLabels[rep.ByKey[i].KeyID]; ok && label != "" {
			rep.ByKey[i].Label = label
		}
	}
	for i := range rep.ByAccount {
		if label, ok := accountLabels[rep.ByAccount[i].AccountID]; ok && label != "" {
			rep.ByAccount[i].Label = label
		}
	}
	for i := range rep.Recent {
		if accID := rep.Recent[i].AccountLabel; accID != "" {
			if label, ok := accountLabels[accID]; ok && label != "" {
				rep.Recent[i].AccountLabel = label
			} else if strings.Contains(accID, "@") {
				rep.Recent[i].AccountLabel = usage.MaskAccountLabel("", accID, accID)
			}
		}
	}
	cleared := false
	if s != nil && s.dc != nil && s.dc.usage != nil {
		if s.dc.usage.ClearedAt() != nil {
			cleared = true
		}
	}
	writeJSON(w, http.StatusOK, adminUsageResponse{Report: rep, Cleared: cleared})
}

func (s *Server) writeLegacyUsageFallback(w http.ResponseWriter, days int) {
	if s.Usage != nil {
		rep := s.Usage.Report(days)
		degraded := usage.Health{State: usage.HealthDegraded, LastErrorCode: usage.HealthCodePersistence}
		if s.dc != nil && s.dc.usage != nil {
			h := s.dc.usage.Health()
			if h.State != "" {
				degraded = h
			}
			if degraded.State == usage.HealthOK {
				degraded.State = usage.HealthDegraded
			}
		}
		rep.Persistence = &degraded
		writeJSON(w, http.StatusOK, rep)
		return
	}
	writeDCError(w, http.StatusServiceUnavailable, "ROBIN_USAGE_PERSISTENCE_UNHEALTHY", "usage persistence unavailable", true, nil)
}

func parseAdminUsageDaysStrict(q map[string][]string) (int, error) {
	values, ok := q["days"]
	if !ok {
		return 7, nil
	}
	if len(values) != 1 {
		return 0, errors.New("invalid days")
	}
	switch values[0] {
	case "7":
		return 7, nil
	case "14":
		return 14, nil
	case "30":
		return 30, nil
	default:
		return 0, errors.New("invalid days")
	}
}

// singleFilterValue 读取主/别名筛选参数，两者都出现且不同则视为非法。
func singleFilterValue(q map[string][]string, primary, alias string) (string, bool) {
	pValues, pHas := q[primary]
	aValues, aHas := q[alias]
	if pHas && len(pValues) != 1 {
		return "", false
	}
	if aHas && len(aValues) != 1 {
		return "", false
	}
	value := ""
	if pHas {
		value = strings.TrimSpace(pValues[0])
	}
	if aHas {
		aliasValue := strings.TrimSpace(aValues[0])
		if value != "" && aliasValue != "" && value != aliasValue {
			return "", false
		}
		value = aliasValue
	}
	return value, true
}

func isUsageScopeError(err error) bool {
	return errors.Is(err, usage.ErrScopeForbidden) || errors.Is(err, usage.ErrInvalidDays)
}

// ---------- 管理清空（同步 v2 + 旧用量，不动额度/对话/审计） ----------

func (s *Server) handleAdminUsageClearDCAware(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDCMethodNotAllowed(w, http.MethodPost)
		return
	}
	if s.dc != nil && s.dc.usage != nil {
		if err := s.dc.usage.Clear(); err != nil {
			writeDCError(w, http.StatusInternalServerError, "ROBIN_USAGE_CLEAR_FAIL", "failed to clear usage", false, nil)
			return
		}
		// v2 Clear 已原子覆写 usage.json；旧 Tracker 只需同步清空内存状态，避免二次写盘引发不一致。
		if s.Usage != nil {
			s.Usage.ResetMemory()
		}
	} else if s.Usage != nil {
		if err := s.Usage.Clear(); err != nil {
			writeDCError(w, http.StatusInternalServerError, "ROBIN_USAGE_CLEAR_FAIL", "failed to clear usage", false, nil)
			return
		}
	}
	s.logInfo("Usage", "已清空 Token 消耗统计记录")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- F 对话清理路由 ----------

func (s *Server) conversationsHandler() *conversations.Handler {
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return nil
	}
	s.dc.convMu.Lock()
	defer s.dc.convMu.Unlock()
	if s.dc.convHandler == nil {
		s.dc.convHandler = conversations.NewHandler(s.dc.conv)
	}
	return s.dc.convHandler
}

// adminPrincipalForRequest 返回跨登录、跨重启稳定的管理员主体标识，不接受表单或业务 Key。
func (s *Server) adminPrincipalForRequest(r *http.Request) conversations.Principal {
	if r != nil && s != nil {
		if sess, ok := s.getSession(r); ok && sess != nil {
			return conversations.Principal{AdminID: "admin_console"}
		}
	}
	return conversations.Principal{}
}

func (s *Server) handleDCConvCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeDCMethodNotAllowed(w, http.MethodGet)
		return
	}
	if s.dc == nil || s.dc.conv == nil {
		writeDCFeatureDisabled(w)
		return
	}
	// 总开关关闭时 capabilities 仍返回 200，由 F 返回固定禁用能力与 C2 原因。
	report, err := s.dc.conv.Capabilities(r.Context())
	if err != nil {
		writeDCFError(w, err)
		return
	}
	raw, err := json.Marshal(report)
	if err != nil {
		writeDCFError(w, err)
		return
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		writeDCFError(w, err)
		return
	}
	out["schedule"] = s.dcScheduleStatusSnapshot()
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDCConvPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDCMethodNotAllowed(w, http.MethodPost)
		return
	}
	if s.dc == nil || s.dc.conv == nil {
		writeDCFeatureDisabled(w)
		return
	}
	// 任何 mode=all 请求在进入 F 之前统一返回 C2 禁用（同一错误信封、状态和官方链接）。
	if all, err := rejectCreateJobAllMode(w, r); err != nil {
		writeDCFError(w, err)
		return
	} else if all {
		writeDCAllModeUnavailable(w)
		return
	}
	p := s.adminPrincipalForRequest(r)
	s.conversationsHandler().Preview(w, r, p)
}

func (s *Server) handleDCConvCreateJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeDCMethodNotAllowed(w, http.MethodPost)
		return
	}
	if s.dc == nil || s.dc.conv == nil {
		writeDCFeatureDisabled(w)
		return
	}
	if all, err := rejectCreateJobAllMode(w, r); err != nil {
		writeDCFError(w, err)
		return
	} else if all {
		writeDCAllModeUnavailable(w)
		return
	}
	p := s.adminPrincipalForRequest(r)
	s.conversationsHandler().CreateJob(w, r, p)
}

// handleDCConvListOrCreateJobs 同时承载 GET（任务列表恢复）与 POST（创建任务）；方法不匹配返回 405 + Allow。
func (s *Server) handleDCConvListOrCreateJobs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleDCConvListJobs(w, r)
	case http.MethodPost:
		s.handleDCConvCreateJob(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeDCError(w, http.StatusMethodNotAllowed, "ROBIN_METHOD_FORBIDDEN", "method not allowed", false, nil)
	}
}

// handleDCConvListJobs 实现 GET /api/admin/conversations/jobs：关闭总开关时仍可读历史任务用于刷新恢复。
func (s *Server) handleDCConvListJobs(w http.ResponseWriter, r *http.Request) {
	if s.dc == nil || s.dc.conv == nil {
		writeDCFeatureDisabled(w)
		return
	}
	p := s.adminPrincipalForRequest(r)
	writeDCJobsListJSON(w, s.conversationsHandler(), r, p)
}

func (s *Server) handleDCConvJobByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/admin/conversations/jobs/"), "/")
	if rest == "" {
		writeDCError(w, http.StatusNotFound, "ROBIN_CONVERSATION_JOB_NOT_FOUND", "job not found", false, nil)
		return
	}
	parts := strings.Split(rest, "/")
	jobID := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}
	if len(parts) > 2 || jobID == "" {
		writeDCError(w, http.StatusNotFound, "ROBIN_ROUTE_MISSING", "route not found", false, nil)
		return
	}
	if s.dc == nil || s.dc.conv == nil {
		writeDCFeatureDisabled(w)
		return
	}
	p := s.adminPrincipalForRequest(r)
	h := s.conversationsHandler()
	switch action {
	case "":
		if r.Method != http.MethodGet {
			writeDCMethodNotAllowed(w, http.MethodGet)
			return
		}
		r = withJobPathID(r, jobID)
		writeDCJobJSON(w, h, r, p)
	case "cancel":
		if r.Method != http.MethodPost {
			writeDCMethodNotAllowed(w, http.MethodPost)
			return
		}
		r = withJobPathID(r, jobID)
		h.Cancel(w, r, p)
	case "audit":
		if r.Method != http.MethodGet {
			writeDCMethodNotAllowed(w, http.MethodGet)
			return
		}
		r = withJobPathID(r, jobID)
		s.conversationsHandler().ListAudits(w, r, p)
	case "retry":
		if r.Method != http.MethodPost {
			writeDCMethodNotAllowed(w, http.MethodPost)
			return
		}
		// retry 只为范围不扩大的新预览生成入口；请求体显式声明 mode=all 时必须在服务端统一拒绝。
		if all, err := rejectCreateJobAllMode(w, r); err != nil {
			writeDCFError(w, err)
			return
		} else if all {
			writeDCAllModeUnavailable(w)
			return
		}
		r = withJobPathID(r, jobID)
		h.Retry(w, r, p)
	default:
		writeDCError(w, http.StatusNotFound, "ROBIN_ROUTE_MISSING", "route not found", false, nil)
	}
}

// dcJobWire 是返回给管理台的 Job JSON：保留 F 原有 job_id 字段并追加 G 任务页使用的 id 别名，
// 不改变计数、状态或任何存储语义。
func dcJobWithAlias(job conversations.Job) map[string]any {
	raw, err := json.Marshal(job)
	if err != nil {
		return map[string]any{"job_id": job.JobID, "id": job.JobID}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"job_id": job.JobID, "id": job.JobID}
	}
	out["id"] = job.JobID
	return out
}

func writeDCJobJSON(w http.ResponseWriter, h *conversations.Handler, r *http.Request, p conversations.Principal) {
	// 通过 F Service 取得已经按管理员/状态校验后的任务；为保持 F Handler 的错误语义与状态码，
	// 使用一个捕获 ResponseWriter 调用 handler，再在其 JSON 上补 id 别名。
	rec := &dcJobSniffer{header: make(http.Header)}
	h.Job(rec, r, p)
	if rec.status == 0 {
		rec.status = http.StatusOK
	}
	copyHeader(w.Header(), rec.header)
	w.WriteHeader(rec.status)
	if rec.status != http.StatusOK {
		_, _ = w.Write(rec.body.Bytes())
		return
	}
	var job conversations.Job
	if err := json.Unmarshal(rec.body.Bytes(), &job); err == nil && job.JobID != "" {
		_ = json.NewEncoder(w).Encode(dcJobWithAlias(job))
		return
	}
	_, _ = w.Write(rec.body.Bytes())
}

func writeDCJobsListJSON(w http.ResponseWriter, h *conversations.Handler, r *http.Request, p conversations.Principal) {
	jobs, err := h.Service.ListJobs(r.Context(), p)
	if err != nil {
		writeDCFError(w, err)
		return
	}
	items := make([]map[string]any, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, dcJobWithAlias(job))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": items, "total": len(items)})
}

type dcJobSniffer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (s *dcJobSniffer) Header() http.Header { return s.header }
func (s *dcJobSniffer) WriteHeader(status int) {
	if s.status == 0 {
		s.status = status
	}
}
func (s *dcJobSniffer) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.body.Write(p)
}

func copyHeader(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

// withJobPathID 保证 F Handler 的 routeID 能解析到当前任务 ID（F 优先读取 PathValue("id")）。
func withJobPathID(r *http.Request, jobID string) *http.Request {
	r2 := r.Clone(r.Context())
	r2.SetPathValue("id", jobID)
	return r2
}

func writeDCAllModeUnavailable(w http.ResponseWriter) {
	writeDCError(w, http.StatusServiceUnavailable, geminihistory.GeminiWebHistoryAPIUnavailable,
		"Gemini web history API is unavailable", false, map[string]any{
			"official_urls": []string{
				geminihistory.OfficialHistoryManageURL,
				geminihistory.OfficialHistoryHelpURL,
				geminihistory.OfficialPublicLinksManageURL,
			},
		})
}

// peekJSONMode 轻量读取请求体中的 mode 字段用于服务端一律拒绝 mode=all；不消费请求体（调用方使用回填后的 Body）。
func peekJSONMode(w http.ResponseWriter, r *http.Request) (string, error) {
	if r == nil || r.Body == nil {
		return "", nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024+1))
	if err != nil {
		return "", &dcAPIErr{status: http.StatusBadRequest, code: "ROBIN_PAYLOAD_NOT_JSON", message: "request body could not be read"}
	}
	if len(raw) > 64*1024 {
		return "", &dcAPIErr{status: http.StatusRequestEntityTooLarge, code: "ROBIN_PAYLOAD_OVERFLOW", message: "request body too large"}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	var probe struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(trimmed, &probe) == nil && isModeAll(probe.Mode) {
		return conversations.ModeAll, nil
	}
	// 嵌套 confirm.mode 同样检查；同时兼容 create job 仅给出 confirm.mode=all 而省略顶层 mode 的形态。
	var nested struct {
		Confirm struct {
			Mode string `json:"mode"`
		} `json:"confirm"`
	}
	if json.Unmarshal(trimmed, &nested) == nil && isModeAll(nested.Confirm.Mode) {
		return conversations.ModeAll, nil
	}
	return "", nil
}

// rejectCreateJobAllMode 在进入 F Service 前统一拒绝 any kind of mode=all，返回 503 GEMINI_WEB_HISTORY_API_UNAVAILABLE。
func rejectCreateJobAllMode(w http.ResponseWriter, r *http.Request) (bool, error) {
	if r == nil || r.Body == nil {
		return false, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024+1))
	if err != nil {
		return false, &dcAPIErr{status: http.StatusBadRequest, code: "ROBIN_PAYLOAD_NOT_JSON", message: "request body could not be read"}
	}
	if len(raw) > 64*1024 {
		return false, &dcAPIErr{status: http.StatusRequestEntityTooLarge, code: "ROBIN_PAYLOAD_OVERFLOW", message: "request body too large"}
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil
	}
	var probe map[string]any
	if json.Unmarshal(trimmed, &probe) != nil {
		return false, nil
	}
	if mode, _ := probe["mode"].(string); isModeAll(mode) {
		return true, nil
	}
	if confirm, ok := probe["confirm"].(map[string]any); ok {
		if mode, _ := confirm["mode"].(string); isModeAll(mode) {
			return true, nil
		}
	}
	return false, nil
}

// isModeAll 将大小写/首尾空白变体的 all 同样视为 C2 全量模式，服务端统一拒绝且不依赖前端。
func isModeAll(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), conversations.ModeAll)
}

type dcAPIErr struct {
	status    int
	code      string
	message   string
	retryable bool
}

func (e *dcAPIErr) Error() string { return e.code }

func writeDCFError(w http.ResponseWriter, err error) {
	var apiErr *dcAPIErr
	if errors.As(err, &apiErr) {
		writeDCError(w, apiErr.status, apiErr.code, apiErr.message, apiErr.retryable, nil)
		return
	}
	var convErr *conversations.APIError
	if errors.As(err, &convErr) {
		writeDCError(w, convErr.HTTPStatus(), convErr.Code, convErr.Message, convErr.Retryable, convErr.Details)
		return
	}
	writeDCError(w, http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY", "conversation persistence unavailable", true, nil)
}

// ---------- 设置变更后的调度同步 ----------

func (s *Server) dcSettingsChanged(prev, next store.Settings) {
	if s == nil || s.dc == nil {
		return
	}
	// 后台额度刷新：仅显式启用且总开关打开时运行；关闭或配置变化时重启/停止 ticker。
	s.syncBackgroundQuotaRefresh(prev, next)
	// 定时智能清理：默认关闭，且总开关/清理开关任一关闭都不启动。
	s.syncConversationScheduler(prev, next)
	if s.dc.conv != nil && (prev.ConversationQueuePaused || !prev.DCEnabled || !prev.ConversationCleanupEnabled) && next.DCEnabled && next.ConversationCleanupEnabled && !next.ConversationQueuePaused {
		s.dc.conv.ResumeQueue()
	}
}

func (s *Server) syncBackgroundQuotaRefresh(prev, next store.Settings) {
	_ = prev
	_ = next
	if s == nil || s.dc == nil || s.dc.quota == nil {
		return
	}
	want := next.DCEnabled && next.QuotaBackgroundRefreshEnabled
	sig := fmt.Sprintf("%v|%d|%d", want, next.QuotaRefreshIntervalSeconds, next.QuotaCacheTTLSeconds)
	s.dc.bgMu.Lock()
	defer s.dc.bgMu.Unlock()
	if want && s.dc.bgRunning && sig == s.dc.schedQuotaSig {
		return
	}
	if s.dc.bgCancel != nil {
		s.dc.bgCancel()
		s.dc.bgCancel = nil
		s.dc.bgRunning = false
	}
	s.dc.schedQuotaSig = ""
	if !want {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.dc.bgCancel = cancel
	s.dc.bgRunning = true
	s.dc.schedQuotaSig = sig
	go func() {
		_ = s.dc.quota.RunBackground(ctx)
	}()
}

func (s *Server) syncConversationScheduler(prev, next store.Settings) {
	_ = prev
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return
	}
	want := next.DCEnabled && next.ConversationCleanupEnabled && next.ConversationScheduleEnabled && !next.ConversationQueuePaused
	sig := fmt.Sprintf("%v|%d|%d", want, next.ConversationScheduleIntervalMins, next.ConversationMinIdleSeconds)
	s.dc.bgMu.Lock()
	defer s.dc.bgMu.Unlock()
	if want && s.dc.schedRunning && sig == s.dc.schedConvSig {
		return
	}
	if s.dc.schedCancel != nil {
		s.dc.schedCancel()
		s.dc.schedCancel = nil
		s.dc.schedRunning = false
	}
	s.dc.schedConvSig = ""
	if !want {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.dc.schedCancel = cancel
	s.dc.schedRunning = true
	s.dc.schedConvSig = sig
	go s.runConversationScheduler(ctx, time.Duration(next.ConversationScheduleIntervalMins)*time.Minute, time.Duration(next.ConversationMinIdleSeconds)*time.Second)
}

// runConversationScheduler 仅在显式启用定时清理时运行；停机错过的计划不补跑，单实例串行执行。
func (s *Server) runConversationScheduler(ctx context.Context, interval, minIdle time.Duration) {
	if interval < 5*time.Minute {
		interval = 5 * time.Minute
	}
	s.logInfo("Cleanup", "conversation scheduler started interval=%s idle=%s", interval, minIdle)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.dcSchedulerGateOpen() {
				continue
			}
			s.runScheduledConversationCleanup(ctx)
		}
	}
}
