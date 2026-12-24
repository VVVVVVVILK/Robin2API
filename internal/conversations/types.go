package conversations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/geminihistory"
)

const (
	ModeGateway = "gateway"
	ModeAll     = "all"

	DeleteAcknowledge = "DELETE_GATEWAY_CONVERSATIONS"
	PreviewTTL        = 5 * time.Minute
	MaxCandidates     = 500
	MaxAttempts       = 3
	MaxQueueSize      = 16
	MaxGlobalWorkers  = 2

	CleanupNone      = ""
	CleanupPending   = "cleanup_pending"
	CleanupConfirmed = "confirmed"
	CleanupAbsent    = "already_absent"
	CleanupUnknown   = "unknown"
	CleanupBlocked   = "skipped_protected"

	ResultConfirmed         = "confirmed"
	ResultAlreadyAbsent     = "already_absent"
	ResultAcceptedUnconfirm = "accepted_unconfirmed"
	ResultSkippedProtected  = "skipped_protected"
	ResultFailedRetryable   = "failed_retryable"
	ResultFailedPermanent   = "failed_permanent"
	ResultUnknown           = "unknown"
)

type Origin = geminihistory.Origin

const (
	OriginGateway = geminihistory.OriginGateway
	OriginManual  = geminihistory.OriginManual
	OriginUnknown = geminihistory.OriginUnknown
)

type EvidenceKind string

const (
	EvidenceGatewayCreated EvidenceKind = "gateway_created"
	EvidenceNone           EvidenceKind = "none"
)

type DeleteStatus = geminihistory.DeleteStatus
type DeleteRequest = geminihistory.DeleteRequest
type DeleteResult = geminihistory.DeleteResult
type RecheckRef = geminihistory.RecheckRef
type RecheckRequest = geminihistory.RecheckRequest
type RecheckResult = geminihistory.RecheckResult
type Presence = geminihistory.Presence
type PresenceResult = geminihistory.PresenceResult
type EvidenceBasis = geminihistory.EvidenceBasis
type Integrity = geminihistory.Integrity
type KnownConversationGateway = geminihistory.KnownConversationGateway

const (
	DeleteAccepted      = geminihistory.DeleteAccepted
	DeleteConfirmed     = geminihistory.DeleteConfirmed
	DeleteAlreadyAbsent = geminihistory.DeleteAlreadyAbsent
	DeleteUnknown       = geminihistory.DeleteUnknown

	PresencePresent = geminihistory.PresencePresent
	PresenceAbsent  = geminihistory.PresenceAbsent
	PresenceUnknown = geminihistory.PresenceUnknown

	BasisDirectLookup         = geminihistory.BasisDirectLookup
	BasisCompleteListing      = geminihistory.BasisCompleteListing
	BasisProviderConfirmation = geminihistory.BasisProviderConfirmation
	BasisNone                 = geminihistory.BasisNone

	IntegrityComplete geminihistory.Integrity = geminihistory.IntegrityComplete
)

type ErrorKind = geminihistory.ErrorKind
type AdapterError = geminihistory.AdapterError

const (
	ErrUnsupported       = geminihistory.ErrUnsupported
	ErrPermission        = geminihistory.ErrPermission
	ErrIdentityMismatch  = geminihistory.ErrIdentityMismatch
	ErrInvalidCursor     = geminihistory.ErrInvalidCursor
	ErrIncompletePage    = geminihistory.ErrIncompletePage
	ErrTemporary         = geminihistory.ErrTemporary
	ErrRateLimited       = geminihistory.ErrRateLimited
	ErrTimeoutUnknown    = geminihistory.ErrTimeoutUnknown
	ErrContractViolation = geminihistory.ErrContractViolation
)

func NewAdapterError(kind ErrorKind, message string, retryAfter time.Duration) error {
	return geminihistory.NewError(kind, message, retryAfter)
}

type Record struct {
	AccountID        string       `json:"account_id"`
	ConversationID   string       `json:"conversation_id"`
	ExpectedSubject  string       `json:"expected_subject"`
	Origin           Origin       `json:"origin"`
	Evidence         EvidenceKind `json:"evidence"`
	FirstObservedAt  time.Time    `json:"first_observed_at"`
	LastActivityAt   *time.Time   `json:"last_activity_at"`
	CleanupState     string       `json:"cleanup_state"`
	Attempts         int          `json:"attempts"`
	LastErrorClass   string       `json:"last_error_class"`
	TrackingComplete bool         `json:"tracking_complete"`
	CacheState       string       `json:"cache_state,omitempty"`
	Active           bool         `json:"active,omitempty"`
	CleanupPending   bool         `json:"cleanup_pending,omitempty"`
	RetryAfter       int          `json:"retry_after_seconds,omitempty"`
	LastCleanupAt    *time.Time   `json:"last_cleanup_at,omitempty"`
}

func (r Record) Key() string { return recordKey(r.AccountID, r.ConversationID) }

type Account struct {
	AccountID        string    `json:"account_id"`
	Subject          string    `json:"subject"`
	IdentityVerified bool      `json:"identity_verified"`
	TrackingSince    time.Time `json:"tracking_since"`
	TrackingComplete bool      `json:"tracking_complete"`
}

type Protection struct {
	Generating     bool   `json:"generating"`
	Leased         bool   `json:"leased"`
	UsableCursor   bool   `json:"usable_cursor"`
	Committing     bool   `json:"committing"`
	CleanupPending bool   `json:"cleanup_pending"`
	Generation     uint64 `json:"generation,omitempty"`
}

func (p Protection) Protected() bool {
	return p.Generating || p.Leased || p.UsableCursor || p.Committing || p.CleanupPending
}

type Permit struct {
	AccountID      string
	ConversationID string
	ListingVersion string
	Generation     uint64
}

// CacheCleanupPermit 是前缀缓存清理许可的公开类型别名，供 A 侧保护适配器与旧即时清理共用。
type CacheCleanupPermit = cache.CleanupPermit

// CacheCleanupProtection 是前缀缓存只读保护视图的公开类型别名。
type CacheCleanupProtection = cache.CleanupProtection

type Protector interface {
	Inspect(ctx context.Context, accountID, conversationID string) (Protection, error)
	Acquire(ctx context.Context, permit Permit) (bool, error)
	Confirm(ctx context.Context, permit Permit) error
	Release(ctx context.Context, permit Permit, keepProtected bool) error
}

type Principal struct {
	AdminID string
}

type PreviewRequest struct {
	Mode       string     `json:"mode"`
	AccountIDs []string   `json:"account_ids"`
	From       *time.Time `json:"from,omitempty"`
	To         *time.Time `json:"to,omitempty"`
}

type PreviewAccount struct {
	AccountID        string    `json:"account_id"`
	Subject          string    `json:"subject,omitempty"`
	IdentityVerified bool      `json:"identity_verified"`
	TrackingSince    time.Time `json:"tracking_since,omitempty"`
}

type PreviewCandidate struct {
	AccountID       string       `json:"account_id"`
	ConversationID  string       `json:"conversation_id"`
	ExpectedSubject string       `json:"expected_subject"`
	Origin          Origin       `json:"origin"`
	Evidence        EvidenceKind `json:"evidence"`
	LastActivityAt  *time.Time   `json:"last_activity_at"`
	CleanupState    string       `json:"cleanup_state,omitempty"`
	Attempts        int          `json:"attempts"`
	Generation      uint64       `json:"generation,omitempty"`
	NotBefore       *time.Time   `json:"not_before,omitempty"`
}

type PreviewItem struct {
	AccountID       string       `json:"account_id"`
	ConversationID  string       `json:"conversation_id"`
	ExpectedSubject string       `json:"expected_subject,omitempty"`
	Origin          Origin       `json:"origin,omitempty"`
	Evidence        EvidenceKind `json:"evidence,omitempty"`
	LastActivityAt  *time.Time   `json:"last_activity_at,omitempty"`
	Reason          string       `json:"reason"`
	Protection      *Protection  `json:"protection,omitempty"`
}

type Preview struct {
	PreviewID       string             `json:"preview_id"`
	Mode            string             `json:"mode"`
	PrincipalID     string             `json:"principal_id"`
	FiltersHash     string             `json:"filters_hash"`
	ListingVersion  string             `json:"listing_version"`
	CreatedAt       time.Time          `json:"created_at"`
	ExpiresAt       time.Time          `json:"expires_at"`
	Accounts        []PreviewAccount   `json:"accounts"`
	Candidates      []PreviewCandidate `json:"candidates"`
	Protected       []PreviewItem      `json:"protected"`
	Excluded        []PreviewItem      `json:"excluded"`
	Counts          map[string]int     `json:"counts"`
	Complete        bool               `json:"complete"`
	DeleteCalls     int                `json:"delete_calls"`
	Filters         PreviewRequest     `json:"filters"`
	SettingsVersion string             `json:"settings_version,omitempty"`
	JobID           string             `json:"job_id,omitempty"`
	SourceJobID     string             `json:"source_job_id,omitempty"`
}

type Confirm struct {
	Mode           string   `json:"mode"`
	CandidateCount int      `json:"candidate_count"`
	AccountIDs     []string `json:"account_ids"`
	Acknowledge    string   `json:"acknowledge"`
}

type CreateJobRequest struct {
	PreviewID string  `json:"preview_id"`
	Confirm   Confirm `json:"confirm"`
}

type JobState string

const (
	JobQueued      JobState = "queued"
	JobRunning     JobState = "running"
	JobCancelling  JobState = "cancelling"
	JobCancelled   JobState = "cancelled"
	JobSucceeded   JobState = "succeeded"
	JobPartial     JobState = "partial"
	JobFailed      JobState = "failed"
	JobNeedsReview JobState = "needs_review"
)

func (s JobState) Terminal() bool {
	switch s {
	case JobCancelled, JobSucceeded, JobPartial, JobFailed:
		return true
	default:
		return false
	}
}

type JobItem struct {
	AccountID       string     `json:"account_id"`
	ConversationID  string     `json:"conversation_id"`
	ExpectedSubject string     `json:"expected_subject"`
	ListingVersion  string     `json:"listing_version"`
	Generation      uint64     `json:"generation,omitempty"`
	Attempt         int        `json:"attempt"`
	Dispatched      bool       `json:"dispatched,omitempty"`
	Result          string     `json:"result,omitempty"`
	ErrorClass      string     `json:"error_class,omitempty"`
	Receipt         string     `json:"receipt,omitempty"`
	NotBefore       *time.Time `json:"not_before,omitempty"`
	RetryAfter      int        `json:"retry_after_seconds,omitempty"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
}

type AccountProgress struct {
	AccountID string         `json:"account_id"`
	Subject   string         `json:"subject"`
	Counts    map[string]int `json:"counts"`
}

type Job struct {
	JobID           string            `json:"job_id"`
	PreviewID       string            `json:"preview_id"`
	PrincipalID     string            `json:"principal_id"`
	Mode            string            `json:"mode"`
	State           JobState          `json:"state"`
	FiltersHash     string            `json:"filters_hash"`
	ListingVersion  string            `json:"listing_version"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
	Items           []JobItem         `json:"items"`
	Counts          map[string]int    `json:"counts"`
	Accounts        []AccountProgress `json:"accounts"`
	ReviewRequired  bool              `json:"review_required"`
	ErrorClass      string            `json:"error_class,omitempty"`
	Transitioned    bool              `json:"-"`
	SourceJobID     string            `json:"source_job_id,omitempty"`
	IdempotencyKey  string            `json:"idempotency_key,omitempty"`
	IdempotencyHash string            `json:"idempotency_hash,omitempty"`
	// Progress 是供管理台直接渲染的聚合进度（done/total），不属于持久化状态。
	Progress JobProgress `json:"progress"`
}

// JobProgress 是任务进度摘要。
type JobProgress struct {
	Done  int `json:"done"`
	Total int `json:"total"`
}

type AuditEvent struct {
	EventID        string    `json:"event_id"`
	JobID          string    `json:"job_id"`
	PrincipalID    string    `json:"principal_id"`
	Mode           string    `json:"mode"`
	AccountID      string    `json:"account_id"`
	ConversationID string    `json:"conversation_id"`
	Action         string    `json:"action"`
	Attempt        int       `json:"attempt"`
	Result         string    `json:"result"`
	ErrorClass     string    `json:"error_class"`
	At             time.Time `json:"at"`
	ListingVersion string    `json:"listing_version"`
}

type IdempotencyRecord struct {
	Hash  string `json:"hash"`
	JobID string `json:"job_id"`
}

type State struct {
	SchemaVersion    int                          `json:"schema_version"`
	TrackingSince    time.Time                    `json:"tracking_since"`
	TrackingComplete bool                         `json:"tracking_complete"`
	TrackingHealth   string                       `json:"tracking_health,omitempty"`
	Accounts         map[string]Account           `json:"accounts"`
	Records          map[string]Record            `json:"records"`
	Previews         map[string]Preview           `json:"previews"`
	Jobs             map[string]Job               `json:"jobs"`
	Audits           []AuditEvent                 `json:"audits"`
	Idempotency      map[string]IdempotencyRecord `json:"idempotency"`
}

func newState(now time.Time) State {
	return State{
		SchemaVersion:    1,
		TrackingSince:    now.UTC(),
		TrackingComplete: true,
		TrackingHealth:   "ok",
		Accounts:         make(map[string]Account),
		Records:          make(map[string]Record),
		Previews:         make(map[string]Preview),
		Jobs:             make(map[string]Job),
		Idempotency:      make(map[string]IdempotencyRecord),
	}
}

func (s State) Clone() (State, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return State{}, err
	}
	var out State
	if err := json.Unmarshal(raw, &out); err != nil {
		return State{}, err
	}
	if out.Accounts == nil {
		out.Accounts = make(map[string]Account)
	}
	if out.Records == nil {
		out.Records = make(map[string]Record)
	}
	if out.Previews == nil {
		out.Previews = make(map[string]Preview)
	}
	if out.Jobs == nil {
		out.Jobs = make(map[string]Job)
	}
	if out.Idempotency == nil {
		out.Idempotency = make(map[string]IdempotencyRecord)
	}
	return out, nil
}

func recordKey(accountID, conversationID string) string {
	return accountID + "\x00" + conversationID
}

type Repository interface {
	Load(ctx context.Context) (State, error)
	Save(ctx context.Context, state State) error
}

type Clock interface {
	Now() time.Time
}

type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now().UTC() }

type funcClock func() time.Time

func (f funcClock) Now() time.Time { return f().UTC() }

func NewClock(fn func() time.Time) Clock {
	if fn == nil {
		return SystemClock{}
	}
	return funcClock(fn)
}

type Config struct {
	Limits            func() (queue int, retention time.Duration)
	Enabled           bool
	EnabledFunc       func() bool
	SettingsVersion   string
	SettingsVersionFn func() string
	QueueSize         int
	MaxWorkers        int
	RequestTimeout    time.Duration
	RecheckTimeout    time.Duration
	RetryBaseDelay    time.Duration
	RetryMaxDelay     time.Duration
	AuditRetention    time.Duration
	Now               func() time.Time
}

func (c Config) normalized() Config {
	if c.QueueSize <= 0 || c.QueueSize > MaxQueueSize {
		c.QueueSize = MaxQueueSize
	}
	if c.MaxWorkers <= 0 || c.MaxWorkers > MaxGlobalWorkers {
		c.MaxWorkers = MaxGlobalWorkers
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 10 * time.Second
	}
	if c.RecheckTimeout <= 0 {
		c.RecheckTimeout = 5 * time.Second
	}
	if c.RetryBaseDelay < 0 {
		c.RetryBaseDelay = 0
	}
	if c.RetryBaseDelay == 0 {
		c.RetryBaseDelay = time.Second
	}
	if c.RetryMaxDelay <= 0 {
		c.RetryMaxDelay = 30 * time.Second
	}
	if c.AuditRetention <= 0 {
		c.AuditRetention = 30 * 24 * time.Hour
	}
	return c
}

func (c Config) enabled() bool {
	if c.EnabledFunc != nil {
		return c.EnabledFunc()
	}
	return c.Enabled
}

func (c Config) version() string {
	if c.SettingsVersionFn != nil {
		return c.SettingsVersionFn()
	}
	return c.SettingsVersion
}

type APIError struct {
	Status    int            `json:"-"`
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string { return e.Code + ": " + e.Message }

func (e *APIError) HTTPStatus() int { return e.Status }

func newAPIError(status int, code, message string, retryable bool) *APIError {
	return &APIError{Status: status, Code: code, Message: message, Retryable: retryable}
}

func errParam(message string) error {
	return newAPIError(http.StatusBadRequest, "ROBIN_PARAM_INVALID", message, false)
}

func errFeatureDisabled() error {
	return newAPIError(http.StatusServiceUnavailable, "ROBIN_FEATURE_DISABLED", "feature disabled", false)
}

func errAllUnavailable() error {
	return newAPIError(http.StatusServiceUnavailable, geminihistory.GeminiWebHistoryAPIUnavailable,
		"Gemini web history API is unavailable", false)
}

func errPersistence(cause error) error {
	e := newAPIError(http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY",
		"conversation persistence is unavailable", true)
	if cause != nil {
		e.Details = map[string]any{}
	}
	return e
}

func errIncompleteLedger() error {
	return newAPIError(http.StatusConflict, "ROBIN_CONVERSATION_INCOMPLETE_LEDGER", "tracking ledger is incomplete", false)
}

func errPreviewNotFound() error {
	return newAPIError(http.StatusNotFound, "ROBIN_CONVERSATION_PREVIEW_NOT_FOUND", "preview not found", false)
}

func errPreviewExpired() error {
	return newAPIError(http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_EXPIRED", "preview expired", false)
}

func errPreviewConflict() error {
	return newAPIError(http.StatusConflict, "ROBIN_CONVERSATION_PREVIEW_CONFLICT", "preview conflicts with current state", false)
}

func errIdemConflict() error {
	return newAPIError(http.StatusConflict, "ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT", "idempotency key conflicts with another request", false)
}

func errJobConflict() error {
	return newAPIError(http.StatusConflict, "ROBIN_CONVERSATION_JOB_STATE_CONFLICT", "job state does not allow this operation", false)
}

func errJobNotFound() error {
	return newAPIError(http.StatusNotFound, "ROBIN_CONVERSATION_JOB_NOT_FOUND", "job not found", false)
}

func errQueueFull() error {
	return newAPIError(http.StatusTooManyRequests, "ROBIN_CONVERSATION_QUEUE_FULL", "conversation cleanup queue is full", true)
}

func errBatchTooLarge() error {
	return newAPIError(http.StatusRequestEntityTooLarge, "ROBIN_CONVERSATION_BATCH_TOO_LARGE", "frozen candidate batch exceeds limit", false)
}

func asAPIError(err error) *APIError {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return newAPIError(http.StatusServiceUnavailable, "ROBIN_CONVERSATION_PERSISTENCE_UNHEALTHY",
		"internal conversation operation failed", false)
}

func wrappedPersist(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return errPersistence(err)
}

func formatKey(accountID, convID string) string {
	return fmt.Sprintf("%q/%q", accountID, convID)
}
