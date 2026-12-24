package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Handler 同时支持 A 传入可信 Scope，以及通过可注入认证器直接处理请求。
type Handler struct {
	service       *Service
	reader        UsageReader
	business      BusinessAuthenticator
	admin         AdminAuthenticator
	limiter       QueryRateLimiter
	adminViewFunc func(ctx context.Context, service *Service) (AdminView, error)
}

// SetAdminViewFunc 允许 A 在 AdminQuota 响应上附加脱敏扩展字段（如管理台 shared 摘要），
// 同时保持 D 领域逻辑和既有 AdminView 字段不变。
func (h *Handler) SetAdminViewFunc(fn func(ctx context.Context, service *Service) (AdminView, error)) {
	if h != nil {
		h.adminViewFunc = fn
	}
}

type HandlerOption func(*Handler)

func WithUsageReader(reader UsageReader) HandlerOption {
	return func(h *Handler) { h.reader = reader }
}

func WithBusinessAuthenticator(auth BusinessAuthenticator) HandlerOption {
	return func(h *Handler) { h.business = auth }
}

func WithAdminAuthenticator(auth AdminAuthenticator) HandlerOption {
	return func(h *Handler) { h.admin = auth }
}

func WithQueryRateLimiter(limiter QueryRateLimiter) HandlerOption {
	return func(h *Handler) { h.limiter = limiter }
}

func NewHandler(service *Service, options ...HandlerOption) *Handler {
	h := &Handler{service: service}
	for _, option := range options {
		if option != nil {
			option(h)
		}
	}
	return h
}

func prepareResponse(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	prepareResponse(w)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type errorBody struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func writeError(w http.ResponseWriter, err error) {
	apiErr, ok := asAPIError(err)
	if !ok {
		apiErr = ErrQuotaUnavailable
	}
	status := apiErr.HTTPStatus
	if status == 0 {
		status = http.StatusServiceUnavailable
	}
	if status == http.StatusTooManyRequests {
		retryAfter := apiErr.RetryAfter
		if retryAfter <= 0 {
			retryAfter = time.Second
		}
		seconds := int64((retryAfter + time.Second - 1) / time.Second)
		if seconds < 1 {
			seconds = 1
		}
		w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	}
	message := apiErr.Message
	if message == "" {
		message = "request failed"
	}
	writeJSON(w, status, errorEnvelope{Error: errorBody{
		Code: apiErr.Code, Message: message, Retryable: apiErr.Retryable, Details: apiErr.Details,
	}})
}

func methodAllowed(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, &APIError{HTTPStatus: http.StatusMethodNotAllowed, Code: "ROBIN_METHOD_FORBIDDEN", Message: "method not allowed"})
	return false
}

func (h *Handler) businessScope(r *http.Request, trusted []Scope) (Scope, error) {
	var scope Scope
	if h.business != nil {
		var err error
		scope, err = h.business.AuthenticateBusiness(r.Context(), r)
		if err != nil {
			if apiErr, ok := asAPIError(err); ok {
				switch apiErr.Code {
				case ErrAPIKeyInvalid.Code:
					return Scope{}, ErrAPIKeyInvalid
				case ErrScopeForbidden.Code:
					return Scope{}, ErrScopeForbidden
				}
			}
			return Scope{}, ErrAPIKeyInvalid
		}
	} else {
		if len(trusted) != 1 {
			return Scope{}, ErrAPIKeyInvalid
		}
		scope = trusted[0]
	}
	scope.KeyID = strings.TrimSpace(scope.KeyID)
	if scope.KeyID == "" {
		return Scope{}, ErrAPIKeyInvalid
	}
	settings := h.service.settings()
	if scope.ReadOnly && !settings.ReadOnlyCredentialsEnabled {
		return Scope{}, ErrAPIKeyInvalid
	}
	if scope.ReadOnly && !scope.UsageRead {
		return Scope{}, ErrScopeForbidden
	}
	return scope, nil
}

func (h *Handler) adminAuthorized(r *http.Request, write bool) error {
	if h.admin == nil {
		return ErrConsoleAuthRequired
	}
	if err := h.admin.AuthorizeAdmin(r.Context(), r, write); err != nil {
		if apiErr, ok := asAPIError(err); ok && apiErr.Code == ErrCSRFMismatch.Code {
			return ErrCSRFMismatch
		}
		return ErrConsoleAuthRequired
	}
	return nil
}

func rejectClientScope(r *http.Request) error {
	query := r.URL.Query()
	for _, key := range []string{"key_id", "account_id", "scope", "subject"} {
		if _, ok := query[key]; ok {
			return paramError()
		}
	}
	for _, key := range []string{"X-Robin-Key-Id", "X-Robin-Account-Id", "X-Robin-Scope", "X-Robin-Subject"} {
		if strings.TrimSpace(r.Header.Get(key)) != "" {
			return paramError()
		}
	}
	return nil
}

func parseDays(r *http.Request) (int, error) {
	values, ok := r.URL.Query()["days"]
	if !ok {
		return 7, nil
	}
	if len(values) != 1 {
		return 0, daysError()
	}
	switch values[0] {
	case "7":
		return 7, nil
	case "14":
		return 14, nil
	case "30":
		return 30, nil
	default:
		return 0, daysError()
	}
}

func (h *Handler) checkQueryLimit(r *http.Request, keyID string) error {
	if h.limiter == nil {
		return nil
	}
	allowed, retryAfter := h.limiter.AllowQuery(r.Context(), keyID)
	if allowed {
		return nil
	}
	err := *ErrQueryRateLimited
	err.RetryAfter = retryAfter
	return &err
}

// Usage 实现 GET /v1/usage。可选 trusted Scope 只能由 A 在认证后传入。
func (h *Handler) Usage(w http.ResponseWriter, r *http.Request, trusted ...Scope) {
	prepareResponse(w)
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	if h.service == nil {
		writeError(w, ErrFeatureDisabled)
		return
	}
	scope, err := h.businessScope(r, trusted)
	if err != nil {
		writeError(w, err)
		return
	}
	if !h.service.usageEnabled() {
		writeError(w, ErrFeatureDisabled)
		return
	}
	if err := rejectClientScope(r); err != nil {
		writeError(w, err)
		return
	}
	days, err := parseDays(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.checkQueryLimit(r, scope.KeyID); err != nil {
		writeError(w, err)
		return
	}
	if h.reader == nil {
		writeError(w, ErrUsagePersistence)
		return
	}
	report, err := h.reader.Report(r.Context(), UsageQuery{KeyID: scope.KeyID, Days: days, Timezone: UsageTimezone})
	if err != nil {
		writeError(w, wrapAPIError(ErrUsagePersistence, err))
		return
	}
	report.SchemaVersion = SchemaVersion
	report.Scope = ScopeCurrentKey
	report.Days = days
	report.Timezone = UsageTimezone
	if report.ByModel == nil {
		report.ByModel = []ModelUsage{}
	}
	writeJSON(w, http.StatusOK, report)
}

// History 实现 GET /v1/usage/history。
func (h *Handler) History(w http.ResponseWriter, r *http.Request, trusted ...Scope) {
	prepareResponse(w)
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	if h.service == nil {
		writeError(w, ErrFeatureDisabled)
		return
	}
	scope, err := h.businessScope(r, trusted)
	if err != nil {
		writeError(w, err)
		return
	}
	if !h.service.usageEnabled() {
		writeError(w, ErrFeatureDisabled)
		return
	}
	if err := rejectClientScope(r); err != nil {
		writeError(w, err)
		return
	}
	days, err := parseDays(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.checkQueryLimit(r, scope.KeyID); err != nil {
		writeError(w, err)
		return
	}
	if h.reader == nil {
		writeError(w, ErrUsagePersistence)
		return
	}
	history, err := h.reader.History(r.Context(), UsageQuery{KeyID: scope.KeyID, Days: days, Timezone: UsageTimezone})
	if err != nil {
		writeError(w, wrapAPIError(ErrUsagePersistence, err))
		return
	}
	history.SchemaVersion = SchemaVersion
	history.Scope = ScopeCurrentKey
	history.Days = days
	history.Timezone = UsageTimezone
	if history.Daily == nil {
		history.Daily = []UsageDay{}
	}
	for i := range history.Daily {
		if history.Daily[i].Status == "before_tracking" {
			history.Daily[i].Requests = nil
			history.Daily[i].InputTokens = nil
			history.Daily[i].OutputTokens = nil
			history.Daily[i].CachedTokens = nil
			history.Daily[i].TotalTokens = nil
		}
	}
	writeJSON(w, http.StatusOK, history)
}

// Quota 实现 GET /v1/usage/quota。默认是共享池视图，个人额度须显式使用 ScopeCurrentKey。
func (h *Handler) Quota(w http.ResponseWriter, r *http.Request, trusted ...Scope) {
	prepareResponse(w)
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	if h.service == nil {
		writeError(w, ErrFeatureDisabled)
		return
	}
	scope, err := h.businessScope(r, trusted)
	if err != nil {
		writeError(w, err)
		return
	}
	if !h.service.usageEnabled() {
		writeError(w, ErrFeatureDisabled)
		return
	}
	if err := rejectClientScope(r); err != nil {
		writeError(w, err)
		return
	}
	if len(r.URL.Query()) != 0 {
		writeError(w, paramError())
		return
	}
	if err := h.checkQueryLimit(r, scope.KeyID); err != nil {
		writeError(w, err)
		return
	}
	view, err := h.service.Snapshot(r.Context(), scope)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// AdminQuota 实现 GET /api/admin/usage/quota，只读快照，不触发刷新。
func (h *Handler) AdminQuota(w http.ResponseWriter, r *http.Request) {
	prepareResponse(w)
	if !methodAllowed(w, r, http.MethodGet) {
		return
	}
	if h.service == nil {
		writeError(w, ErrFeatureDisabled)
		return
	}
	if err := h.adminAuthorized(r, false); err != nil {
		writeError(w, err)
		return
	}
	var view AdminView
	var err error
	if h.adminViewFunc != nil {
		view, err = h.adminViewFunc(r.Context(), h.service)
	} else {
		view, err = h.service.AdminSnapshot(r.Context())
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// Refresh 实现 POST /api/admin/usage/quota/refresh。
func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	prepareResponse(w)
	if !methodAllowed(w, r, http.MethodPost) {
		return
	}
	if h.service == nil {
		writeError(w, ErrFeatureDisabled)
		return
	}
	if err := h.adminAuthorized(r, true); err != nil {
		writeError(w, err)
		return
	}
	if !h.service.featureEnabled() {
		writeError(w, ErrFeatureDisabled)
		return
	}
	req, err := decodeRefreshRequest(w, r)
	if err != nil {
		writeError(w, err)
		return
	}
	// 管理员显式刷新绕过 TTL 缓存复用，直接触发受控上游 GetUsageInfo（仍受 singleflight/并发/队列/退避约束）。
	report, err := h.service.RefreshManual(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func decodeRefreshRequest(w http.ResponseWriter, r *http.Request) (RefreshRequest, error) {
	if r.Body == nil {
		return RefreshRequest{}, &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_PAYLOAD_NOT_JSON", Message: "request body must be JSON"}
	}
	reader := io.LimitReader(r.Body, maxRefreshBody+1)
	raw, err := io.ReadAll(reader)
	if err != nil {
		return RefreshRequest{}, &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_PAYLOAD_NOT_JSON", Message: "request body must be JSON"}
	}
	if len(raw) > maxRefreshBody {
		return RefreshRequest{}, &APIError{HTTPStatus: http.StatusRequestEntityTooLarge, Code: "ROBIN_PAYLOAD_OVERFLOW", Message: "request body too large"}
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var req RefreshRequest
	if err := decoder.Decode(&req); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return RefreshRequest{}, paramError()
		}
		return RefreshRequest{}, &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_PAYLOAD_NOT_JSON", Message: "request body must be JSON"}
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return RefreshRequest{}, &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_PAYLOAD_NOT_JSON", Message: "request body must be JSON"}
	}
	if err := validateRefreshRequest(req); err != nil {
		return RefreshRequest{}, err
	}
	return req, nil
}
