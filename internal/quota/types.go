package quota

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	// SchemaVersion 是 D 侧响应模型的冻结版本。
	SchemaVersion = 1
	// UsageTimezone 是用量自然日窗口唯一允许的时区。
	UsageTimezone  = "Asia/Shanghai"
	maxRefreshBody = 32 << 10
)

type SnapshotState string

const (
	StateFresh       SnapshotState = "fresh"
	StateStale       SnapshotState = "stale"
	StateMissing     SnapshotState = "missing"
	StateUnavailable SnapshotState = "unavailable"
	StateDisabled    SnapshotState = "disabled"
)

type Source string

const (
	SourceProvider Source = "provider"
	SourcePassive  Source = "passive"
	SourceMixed    Source = "mixed"
	SourceUnknown  Source = "unknown"
)

type ScopeKind string

const (
	ScopeAccount    ScopeKind = "account"
	ScopeCurrentKey ScopeKind = "current_key"
	ScopeSharedPool ScopeKind = "shared_pool"
	ScopeNone       ScopeKind = "none"
)

// Scope 只能由服务端认证结果或 A 的可信适配层构造，不能从请求参数解码。
type Scope struct {
	KeyID         string
	AccountIDs    []string
	ReadOnly      bool
	UsageRead     bool
	SharedVisible bool
	Kind          ScopeKind
}

// AccountRef 只携带刷新所需的最小服务端身份。凭据应留在 Provider 适配器内部。
type AccountRef struct {
	Weight int `json:"-"`
	ID     string
}

// ErrorSummary 是可持久化、可展示的脱敏错误，不包含上游正文或内部错误文本。
type ErrorSummary struct {
	Code      string     `json:"code"`
	Retryable bool       `json:"retryable"`
	At        *time.Time `json:"at,omitempty"`
}

// Window 表示一个独立额度窗口。未知语义必须保留 unknown/null。
type Window struct {
	WindowID         string     `json:"window_id"`
	Label            string     `json:"label"`
	Kind             string     `json:"kind"`
	DurationSeconds  *int64     `json:"duration_seconds"`
	Unit             string     `json:"unit"`
	UsedPercent      *float64   `json:"used_percent"`
	RemainingPercent *float64   `json:"remaining_percent"`
	Used             *float64   `json:"used"`
	Remaining        *float64   `json:"remaining"`
	Total            *float64   `json:"total"`
	ResetAt          *time.Time `json:"reset_at"`
	Source           Source     `json:"source"`
	Semantics        string     `json:"semantics"`
}

// Snapshot 是单内部账号的原子快照。AccountID 只允许出现在管理响应。
type Snapshot struct {
	weight        int           // Resolved at read time from the current subscription, never serialized.
	SchemaVersion int           `json:"schema_version"`
	Scope         ScopeKind     `json:"scope"`
	AccountID     string        `json:"account_id,omitempty"`
	State         SnapshotState `json:"state"`
	Source        Source        `json:"source"`
	AsOf          *time.Time    `json:"as_of"`
	ObservedAt    *time.Time    `json:"observed_at"`
	LastAttemptAt *time.Time    `json:"last_attempt_at"`
	LastSuccessAt *time.Time    `json:"last_success_at"`
	Stale         bool          `json:"stale"`
	Partial       bool          `json:"partial"`
	Windows       []Window      `json:"windows"`
	LastError     *ErrorSummary `json:"last_error"`
}

// View 是业务额度响应，刻意不含账号 ID、尝试时间和错误详情。
type View struct {
	SchemaVersion int           `json:"schema_version"`
	Scope         ScopeKind     `json:"scope"`
	State         SnapshotState `json:"state"`
	Source        Source        `json:"source"`
	AsOf          *time.Time    `json:"as_of"`
	Stale         bool          `json:"stale"`
	Partial       bool          `json:"partial"`
	Windows       []Window      `json:"windows"`
}

// AdminView 是逐账号快照及分项健康统计。
type AdminView struct {
	SchemaVersion   int        `json:"schema_version"`
	Partial         bool       `json:"partial"`
	AccountsTotal   int        `json:"accounts_total"`
	FreshAccounts   int        `json:"fresh_accounts"`
	StaleAccounts   int        `json:"stale_accounts"`
	MissingAccounts int        `json:"missing_accounts"`
	Accounts        []Snapshot `json:"accounts"`
	// Shared 是脱敏共享池摘要，供管理台展示；不含账号 ID、邮箱或凭据。共享池开关关闭或无法可靠聚合时为空视图。
	Shared *AdminSharedView `json:"shared,omitempty"`
	// Usage 是最近一次刷新尝试/成功的时间摘要（契约要求“最近尝试/成功”可见）。
	Usage *UsageRefreshSummary `json:"usage,omitempty"`
}

// AdminSharedView 是管理台展示用的共享池摘要（与业务 shared_pool 视图字段一致，不含内部账号身份）。
type AdminSharedView = View

// UsageRefreshSummary 汇总所有账号快照的最近尝试与成功时间，不含凭据或上游正文。
type UsageRefreshSummary struct {
	LastAttemptAt *time.Time `json:"last_attempt_at"`
	LastSuccessAt *time.Time `json:"last_success_at"`
}

type RefreshRequest struct {
	AccountIDs []string `json:"account_ids"`
	AllEnabled bool     `json:"all_enabled"`
}

type RefreshResult struct {
	AccountID string        `json:"account_id"`
	Status    string        `json:"status"`
	Snapshot  *Snapshot     `json:"snapshot"`
	Error     *ErrorSummary `json:"error"`
}

type RefreshReport struct {
	Total   int             `json:"total"`
	Success int             `json:"success"`
	Partial bool            `json:"partial"`
	Results []RefreshResult `json:"results"`
}

// Health 只暴露存储健康枚举，不暴露路径和内部错误。
type Health struct {
	State string `json:"state"`
}

// Store 按账号读写候选快照。PutCandidate 成功后才允许替换活动值。
type Store interface {
	Get(accountID string) (Snapshot, bool, error)
	PutCandidate(accountID string, snap Snapshot) error
	Health() Health
}

// Provider 的适配器负责把原始 UsageRow/QuotaInfo 转为已确认语义的领域快照。
type Provider interface {
	Refresh(ctx context.Context, account AccountRef) (Snapshot, error)
}

// Catalog 返回当前启用的内部账号，不接受客户端提供的范围。
type Catalog interface {
	EnabledAccounts(ctx context.Context) ([]AccountRef, error)
}

// ScopeResolver 将认证后的 Key ID 映射到服务端绑定账号。
type ScopeResolver interface {
	ResolveAccounts(ctx context.Context, keyID string) ([]AccountRef, error)
}

type Clock interface {
	Now() time.Time
}

type ClockFunc func() time.Time

func (f ClockFunc) Now() time.Time { return f() }

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// Settings 是可由 A 动态提供的功能与缓存设置。布尔零值均为安全关闭。
type Settings struct {
	DCEnabled                  bool
	UsageQueryEnabled          bool
	ReadOnlyCredentialsEnabled bool
	BackgroundRefreshEnabled   bool
	BusinessSharedPoolVisible  bool
	CacheTTL                   time.Duration
	RefreshInterval            time.Duration
}

// Config 中并发上限始终钳制为最多 2，单账号由 singleflight 限制为 1。
type Config struct {
	DCEnabled                  bool
	UsageQueryEnabled          bool
	ReadOnlyCredentialsEnabled bool
	BackgroundRefreshEnabled   bool
	BusinessSharedPoolVisible  bool

	CacheTTL        time.Duration
	RefreshTimeout  time.Duration
	RefreshInterval time.Duration
	MaxConcurrent   int
	QueueLimit      int
	QueueRetryAfter time.Duration
	BackoffBase     time.Duration
	BackoffMax      time.Duration

	Catalog          Catalog
	Scopes           ScopeResolver
	SettingsProvider func() Settings
	// Jitter 返回 [0,base] 内的等待时间，测试可注入确定性函数。
	Jitter func(base time.Duration) time.Duration
}

func (c Config) settings() Settings {
	if c.SettingsProvider != nil {
		return c.SettingsProvider()
	}
	return Settings{
		DCEnabled:                  c.DCEnabled,
		UsageQueryEnabled:          c.UsageQueryEnabled,
		ReadOnlyCredentialsEnabled: c.ReadOnlyCredentialsEnabled,
		BackgroundRefreshEnabled:   c.BackgroundRefreshEnabled,
		BusinessSharedPoolVisible:  c.BusinessSharedPoolVisible,
		CacheTTL:                   c.CacheTTL,
		RefreshInterval:            c.RefreshInterval,
	}
}

// APIError 是稳定的脱敏传输错误。Cause 永远不会序列化或写入响应。
type APIError struct {
	HTTPStatus int
	Code       string
	Message    string
	Retryable  bool
	RetryAfter time.Duration
	Details    map[string]any
	Cause      error
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return e.Code
	}
	return "quota error"
}

func (e *APIError) Unwrap() error { return e.Cause }

var (
	ErrFeatureDisabled     = &APIError{HTTPStatus: http.StatusServiceUnavailable, Code: "ROBIN_FEATURE_DISABLED", Message: "feature disabled"}
	ErrAPIKeyInvalid       = &APIError{HTTPStatus: http.StatusUnauthorized, Code: "ROBIN_APIKEY_INVALID", Message: "missing or invalid API key"}
	ErrConsoleAuthRequired = &APIError{HTTPStatus: http.StatusUnauthorized, Code: "ROBIN_CONSOLE_AUTH_REQUIRED", Message: "please sign in to the admin console"}
	ErrCSRFMismatch        = &APIError{HTTPStatus: http.StatusForbidden, Code: "ROBIN_CSRF_MISMATCH", Message: "CSRF verification failed"}
	ErrScopeForbidden      = &APIError{HTTPStatus: http.StatusForbidden, Code: "ROBIN_SCOPE_FORBIDDEN", Message: "credential scope forbidden"}
	ErrQuotaUnavailable    = &APIError{HTTPStatus: http.StatusServiceUnavailable, Code: "ROBIN_QUOTA_UNAVAILABLE", Message: "no quota snapshot available", Retryable: true}
	ErrRefreshQueueFull    = &APIError{HTTPStatus: http.StatusTooManyRequests, Code: "ROBIN_QUOTA_REFRESH_QUEUE_FULL", Message: "quota refresh queue full", Retryable: true, RetryAfter: time.Second}
	ErrQueryRateLimited    = &APIError{HTTPStatus: http.StatusTooManyRequests, Code: "ROBIN_QUERY_RATE_LIMITED", Message: "query rate limited", Retryable: true, RetryAfter: time.Second}
	ErrUsagePersistence    = &APIError{HTTPStatus: http.StatusServiceUnavailable, Code: "ROBIN_USAGE_PERSISTENCE_UNHEALTHY", Message: "usage persistence unhealthy", Retryable: true}
)

func paramError() *APIError {
	return &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_PARAM_INVALID", Message: "invalid request parameter"}
}

func daysError() *APIError {
	return &APIError{HTTPStatus: http.StatusBadRequest, Code: "ROBIN_USAGE_DAYS_INVALID", Message: "days must be 7, 14 or 30"}
}

func validAccountID(id string) bool {
	if id == "" || len(id) > 128 || strings.TrimSpace(id) != id {
		return false
	}
	for i, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if i > 0 && (r == '_' || r == '-' || r == '.' || r == ':' || r == '@') {
			continue
		}
		return false
	}
	return true
}

// UsageCounts 与统一事件契约的五类成功计数一致。
type UsageCounts struct {
	Requests     int64 `json:"requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	CachedTokens int64 `json:"cached_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
}

type ModelUsage struct {
	Model        string  `json:"model"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CachedTokens int64   `json:"cached_tokens"`
	TotalTokens  int64   `json:"total_tokens"`
	SharePercent float64 `json:"share_percent"`
}

type UsagePersistence struct {
	State string `json:"state"`
}

// UsageReport 是 /v1/usage 的 D 侧响应模型；Reader 只做统计，Handler 强制当前 Key 范围。
type UsageReport struct {
	SchemaVersion int              `json:"schema_version"`
	Scope         ScopeKind        `json:"scope"`
	Days          int              `json:"days"`
	Timezone      string           `json:"timezone"`
	Estimated     bool             `json:"estimated"`
	TrackingSince *time.Time       `json:"tracking_since"`
	Totals        UsageCounts      `json:"totals"`
	ByModel       []ModelUsage     `json:"by_model"`
	Persistence   UsagePersistence `json:"persistence"`
}

// UsageDay 使用指针计数区分 before_tracking(null) 与真实 zero(0)。
type UsageDay struct {
	Date         string `json:"date"`
	Status       string `json:"status"`
	Requests     *int64 `json:"requests"`
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
	CachedTokens *int64 `json:"cached_tokens"`
	TotalTokens  *int64 `json:"total_tokens"`
}

type UsageHistory struct {
	SchemaVersion int        `json:"schema_version"`
	Scope         ScopeKind  `json:"scope"`
	Days          int        `json:"days"`
	Timezone      string     `json:"timezone"`
	TrackingSince *time.Time `json:"tracking_since"`
	Daily         []UsageDay `json:"daily"`
}

// UsageQuery 的 KeyID 只能来自认证上下文。
type UsageQuery struct {
	KeyID    string
	Days     int
	Timezone string
}

// UsageReader 是 C 查询能力的 D 侧解耦接口；A 用薄适配器映射 C 的 Query/Report 类型。
type UsageReader interface {
	Report(ctx context.Context, q UsageQuery) (UsageReport, error)
	History(ctx context.Context, q UsageQuery) (UsageHistory, error)
}

// BusinessAuthenticator 只能实现 Bearer/x-api-key 认证，不能回退管理 Cookie。
type BusinessAuthenticator interface {
	AuthenticateBusiness(ctx context.Context, r *http.Request) (Scope, error)
}

// AdminAuthenticator 由 A 适配现有管理会话；写操作必须同时校验 CSRF。
type AdminAuthenticator interface {
	AuthorizeAdmin(ctx context.Context, r *http.Request, write bool) error
}

// QueryRateLimiter 的 retryAfter 会转换成整数秒 Retry-After。
type QueryRateLimiter interface {
	AllowQuery(ctx context.Context, keyID string) (allowed bool, retryAfter time.Duration)
}

// BusinessAuthenticatorFunc 便于测试和薄接线。
type BusinessAuthenticatorFunc func(context.Context, *http.Request) (Scope, error)

func (f BusinessAuthenticatorFunc) AuthenticateBusiness(ctx context.Context, r *http.Request) (Scope, error) {
	return f(ctx, r)
}

type AdminAuthenticatorFunc func(context.Context, *http.Request, bool) error

func (f AdminAuthenticatorFunc) AuthorizeAdmin(ctx context.Context, r *http.Request, write bool) error {
	return f(ctx, r, write)
}

func asAPIError(err error) (*APIError, bool) {
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr, true
	}
	return nil, false
}

func wrapAPIError(base *APIError, cause error) *APIError {
	copy := *base
	copy.Cause = cause
	return &copy
}

func unavailableError(cause error) *APIError {
	return wrapAPIError(ErrQuotaUnavailable, cause)
}

func persistenceError(cause error) *APIError {
	copy := *ErrFeatureDisabled
	copy.Code = "ROBIN_QUOTA_UNAVAILABLE"
	copy.Message = "quota snapshot persistence unavailable"
	copy.Retryable = true
	copy.Cause = cause
	return &copy
}

func validateRefreshRequest(req RefreshRequest) error {
	if req.AllEnabled && len(req.AccountIDs) != 0 || !req.AllEnabled && len(req.AccountIDs) == 0 {
		return paramError()
	}
	seen := make(map[string]struct{}, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		if !validAccountID(id) {
			return paramError()
		}
		if _, ok := seen[id]; ok {
			return paramError()
		}
		seen[id] = struct{}{}
	}
	return nil
}

func errorSummary(at time.Time) *ErrorSummary {
	return &ErrorSummary{Code: "ROBIN_QUOTA_UNAVAILABLE", Retryable: true, At: timePtr(at)}
}

func timePtr(t time.Time) *time.Time {
	copy := t
	return &copy
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	copy := *p
	return &copy
}

func cloneWindow(w Window) Window {
	w.DurationSeconds = clonePtr(w.DurationSeconds)
	w.UsedPercent = clonePtr(w.UsedPercent)
	w.RemainingPercent = clonePtr(w.RemainingPercent)
	w.Used = clonePtr(w.Used)
	w.Remaining = clonePtr(w.Remaining)
	w.Total = clonePtr(w.Total)
	w.ResetAt = clonePtr(w.ResetAt)
	return w
}

func cloneSnapshot(s Snapshot) Snapshot {
	s.AsOf = clonePtr(s.AsOf)
	s.ObservedAt = clonePtr(s.ObservedAt)
	s.LastAttemptAt = clonePtr(s.LastAttemptAt)
	s.LastSuccessAt = clonePtr(s.LastSuccessAt)
	if s.LastError != nil {
		e := *s.LastError
		e.At = clonePtr(e.At)
		s.LastError = &e
	}
	if s.Windows == nil {
		s.Windows = []Window{}
	} else {
		windows := make([]Window, len(s.Windows))
		for i := range s.Windows {
			windows[i] = cloneWindow(s.Windows[i])
		}
		s.Windows = windows
	}
	return s
}

func hasLastGood(s Snapshot) bool {
	return s.AsOf != nil || s.LastSuccessAt != nil
}

func sanitizeErrorSummary(err *ErrorSummary) *ErrorSummary {
	if err == nil {
		return nil
	}
	// 当前刷新路径只公开冻结的额度不可用枚举。
	return &ErrorSummary{Code: "ROBIN_QUOTA_UNAVAILABLE", Retryable: true, At: clonePtr(err.At)}
}

func accountNotFound(id string) error {
	return fmt.Errorf("%w: %s", paramError(), id)
}
