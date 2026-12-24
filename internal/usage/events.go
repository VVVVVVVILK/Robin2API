package usage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// EventSchemaVersion 是统一成功事件的冻结版本。
	EventSchemaVersion = 1
	// StorageSchemaVersion 是 usage_v2.json 的存储版本。
	StorageSchemaVersion = 2
	// ResponseSchemaVersion 是查询响应的冻结版本。
	ResponseSchemaVersion = 1

	TimezoneName = "Asia/Shanghai"

	HealthOK                    = "ok"
	HealthDegraded              = "degraded"
	HealthUnhealthy             = "unhealthy"
	HealthCodePersistence       = "ROBIN_USAGE_PERSISTENCE_UNHEALTHY"
	HealthCodeCorrupt           = "ROBIN_USAGE_STORAGE_CORRUPT"
	HealthCodeFutureVersion     = "ROBIN_USAGE_STORAGE_FUTURE_VERSION"
	HealthCodeDedupConflict     = "ROBIN_USAGE_DEDUP_CONFLICT"
	HealthCodeInvalidEvent      = "ROBIN_USAGE_EVENT_INVALID"
	HealthCodeEventLimit        = "ROBIN_USAGE_EVENT_LIMIT"
	HealthCodeDimensionLimit    = "ROBIN_USAGE_DIMENSION_LIMIT"
	HealthCodeStorageRead       = "ROBIN_USAGE_STORAGE_READ_FAILED"
	defaultTokenSourceEstimate  = "estimate"
	maxEventIDBytes             = 128
	maxLogicalRequestIDBytes    = 128
	maxDimensionIDBytes         = 128
	maxModelBytes               = 256
	maxTokenSourceBytes         = 32
	maxTokensPerEvent     int64 = 1_000_000_000_000
)

var (
	ErrInvalidDays       = errors.New("usage: days must be 7, 14, or 30")
	ErrScopeRequired     = errors.New("usage: an explicit admin or current-key scope is required")
	ErrScopeForbidden    = errors.New("usage: query scope is forbidden")
	ErrInvalidEvent      = errors.New("usage: invalid success event")
	ErrDedupConflict     = errors.New("usage: event dedup conflict")
	ErrEventLimit        = errors.New("usage: event detail limit reached")
	ErrDimensionLimit    = errors.New("usage: dimension cardinality limit reached")
	ErrStorageCorrupt    = errors.New("usage: storage is corrupt")
	ErrFutureVersion     = errors.New("usage: storage was written by a newer version")
	ErrPersistence       = errors.New("usage: persistence failed")
	ErrStorageRead       = errors.New("usage: storage read failed")
)

// Protocol 是产生成功用量的入口协议。
type Protocol string

const (
	ProtocolChat      Protocol = "chat"
	ProtocolResponses Protocol = "responses"
	ProtocolMessages  Protocol = "messages"
	ProtocolMCP       Protocol = "mcp"
)

// Operation 区分同一协议内的具体成功操作。
type Operation string

const (
	OperationChatCompletions Operation = "chat.completions"
	OperationResponsesCreate Operation = "responses.create"
	OperationMessagesCreate  Operation = "messages.create"
	OperationMCPAsk          Operation = "mcp.robin_ask"
	OperationMCPSearch       Operation = "mcp.robin_search"
)

// Outcome 当前只允许最终成功。
type Outcome string

const OutcomeSuccess Outcome = "success"

// Event 只包含计量所需的稳定 ID 和计数，不包含明文 Key、邮箱、凭据或正文。
type Event struct {
	SchemaVersion    int       `json:"schema_version"`
	EventID          string    `json:"event_id"`
	LogicalRequestID string    `json:"logical_request_id"`
	KeyID            string    `json:"key_id"`
	AccountID        string    `json:"account_id"`
	Protocol         Protocol  `json:"protocol"`
	Operation        Operation `json:"operation"`
	Model            string    `json:"model"`
	StartedAt        time.Time `json:"started_at"`
	CompletedAt      time.Time `json:"completed_at"`
	Outcome          Outcome   `json:"outcome"`
	InputTokens      int64     `json:"input_tokens"`
	OutputTokens     int64     `json:"output_tokens"`
	CachedTokens     int64     `json:"cached_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	Estimated        bool      `json:"estimated"`
	TokenSource      string    `json:"token_source"`
}

// SuccessInput 是四类入口在唯一完成点组装的事件输入。
type SuccessInput struct {
	EventID          string
	LogicalRequestID string
	KeyID            string
	AccountID        string
	Protocol         Protocol
	Operation        Operation
	Model            string
	StartedAt        time.Time
	CompletedAt      time.Time
	InputTokens      int64
	OutputTokens     int64
	CachedTokens     int64
	Estimated        bool
	TokenSource      string
}

// NewSuccessEvent 校验输入、计算总量，并将持久化时间规范化为 UTC。
func NewSuccessEvent(in SuccessInput) (Event, error) {
	total, err := checkedTotal(in.InputTokens, in.OutputTokens)
	if err != nil {
		return Event{}, err
	}
	ev := Event{
		SchemaVersion:    EventSchemaVersion,
		EventID:          in.EventID,
		LogicalRequestID: in.LogicalRequestID,
		KeyID:            in.KeyID,
		AccountID:        in.AccountID,
		Protocol:         in.Protocol,
		Operation:        in.Operation,
		Model:            in.Model,
		StartedAt:        in.StartedAt.UTC(),
		CompletedAt:      in.CompletedAt.UTC(),
		Outcome:          OutcomeSuccess,
		InputTokens:      in.InputTokens,
		OutputTokens:     in.OutputTokens,
		CachedTokens:     in.CachedTokens,
		TotalTokens:      total,
		Estimated:        in.Estimated,
		TokenSource:      in.TokenSource,
	}
	if err := validateEvent(ev); err != nil {
		return Event{}, err
	}
	return ev, nil
}

// Recorder 同步持久化成功事件；只有落盘成功才发布内存候选。
type Recorder interface {
	RecordSuccess(ctx context.Context, ev Event) error
	Health() Health
}

// Reader 提供管理员和当前 Key 的汇总与自然日历史查询。
type Reader interface {
	Report(ctx context.Context, q Query) (Report, error)
	History(ctx context.Context, q Query) (History, error)
}

// Health 是脱敏的持久化健康状态。StoragePath 仅允许管理端使用。
type Health struct {
	State               string     `json:"state"`
	LastSuccessAt       *time.Time `json:"last_success_at"`
	LastErrorCode       string     `json:"last_error_code"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	PendingEvents       int        `json:"pending_events"`
	RejectedEvents      int64      `json:"rejected_events"`
	StoragePath         string     `json:"storage_path,omitempty"`
}

func checkedTotal(input, output int64) (int64, error) {
	if input < 0 || output < 0 || input > maxTokensPerEvent || output > maxTokensPerEvent {
		return 0, fmt.Errorf("%w: token counts are out of range", ErrInvalidEvent)
	}
	if input > math.MaxInt64-output {
		return 0, fmt.Errorf("%w: total_tokens overflow", ErrInvalidEvent)
	}
	return input + output, nil
}

func validateEvent(ev Event) error {
	if ev.SchemaVersion != EventSchemaVersion {
		return fmt.Errorf("%w: schema_version", ErrInvalidEvent)
	}
	if err := validateSafeText(ev.EventID, "event_id", maxEventIDBytes, false); err != nil {
		return err
	}
	if err := validateSafeText(ev.LogicalRequestID, "logical_request_id", maxLogicalRequestIDBytes, false); err != nil {
		return err
	}
	if err := validateSafeText(ev.KeyID, "key_id", maxDimensionIDBytes, false); err != nil {
		return err
	}
	if err := validateSafeText(ev.AccountID, "account_id", maxDimensionIDBytes, false); err != nil {
		return err
	}
	if err := validateSafeText(ev.Model, "model", maxModelBytes, true); err != nil {
		return err
	}
	if ev.StartedAt.IsZero() || ev.CompletedAt.IsZero() {
		return fmt.Errorf("%w: started_at and completed_at are required", ErrInvalidEvent)
	}
	if ev.CompletedAt.Before(ev.StartedAt) {
		return fmt.Errorf("%w: completed_at precedes started_at", ErrInvalidEvent)
	}
	if ev.Outcome != OutcomeSuccess {
		return fmt.Errorf("%w: outcome must be success", ErrInvalidEvent)
	}
	if !validProtocolOperation(ev.Protocol, ev.Operation) {
		return fmt.Errorf("%w: protocol and operation do not match", ErrInvalidEvent)
	}
	total, err := checkedTotal(ev.InputTokens, ev.OutputTokens)
	if err != nil {
		return err
	}
	if ev.CachedTokens < 0 || ev.CachedTokens > ev.InputTokens || ev.CachedTokens > maxTokensPerEvent {
		return fmt.Errorf("%w: cached_tokens must be an input subset", ErrInvalidEvent)
	}
	if ev.TotalTokens != total {
		return fmt.Errorf("%w: total_tokens must equal input_tokens plus output_tokens", ErrInvalidEvent)
	}
	if err := validateSafeText(ev.TokenSource, "token_source", maxTokenSourceBytes, false); err != nil {
		return err
	}
	if ev.Estimated && ev.TokenSource != defaultTokenSourceEstimate {
		return fmt.Errorf("%w: estimated events require token_source=estimate", ErrInvalidEvent)
	}
	if !ev.Estimated && ev.TokenSource == defaultTokenSourceEstimate {
		return fmt.Errorf("%w: exact events cannot use token_source=estimate", ErrInvalidEvent)
	}
	return nil
}

func validateSafeText(value, field string, maxBytes int, allowSlash bool) error {
	if value == "" || len(value) > maxBytes || strings.TrimSpace(value) != value {
		return fmt.Errorf("%w: invalid %s", ErrInvalidEvent, field)
	}
	for _, r := range value {
		if r < 0x21 || r > 0x7e || r == '@' || (!allowSlash && r == '/') {
			return fmt.Errorf("%w: invalid %s", ErrInvalidEvent, field)
		}
	}
	return nil
}

func validProtocolOperation(protocol Protocol, operation Operation) bool {
	switch protocol {
	case ProtocolChat:
		return operation == OperationChatCompletions
	case ProtocolResponses:
		return operation == OperationResponsesCreate
	case ProtocolMessages:
		return operation == OperationMessagesCreate
	case ProtocolMCP:
		return operation == OperationMCPAsk || operation == OperationMCPSearch
	default:
		return false
	}
}

func normalizeEvent(ev Event) Event {
	ev.StartedAt = ev.StartedAt.UTC()
	ev.CompletedAt = ev.CompletedAt.UTC()
	return ev
}

func eventsEqual(a, b Event) bool {
	a = normalizeEvent(a)
	b = normalizeEvent(b)
	return a.SchemaVersion == b.SchemaVersion &&
		a.EventID == b.EventID &&
		a.LogicalRequestID == b.LogicalRequestID &&
		a.KeyID == b.KeyID &&
		a.AccountID == b.AccountID &&
		a.Protocol == b.Protocol &&
		a.Operation == b.Operation &&
		a.Model == b.Model &&
		a.StartedAt.Equal(b.StartedAt) &&
		a.CompletedAt.Equal(b.CompletedAt) &&
		a.Outcome == b.Outcome &&
		a.InputTokens == b.InputTokens &&
		a.OutputTokens == b.OutputTokens &&
		a.CachedTokens == b.CachedTokens &&
		a.TotalTokens == b.TotalTokens &&
		a.Estimated == b.Estimated &&
		a.TokenSource == b.TokenSource
}
