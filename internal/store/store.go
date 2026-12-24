package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
)

const maxStateFileBytes int64 = 16 << 20

// ModelVerification records per-model upstream verification state (diagnostic only; never hides models).
type ModelVerification struct {
	State               string `json:"state"` // unverified | verified
	CheckedAt           int64  `json:"checked_at,omitempty"`
	Mode                int    `json:"mode,omitempty"`
	AttributionVerified bool   `json:"attribution_verified,omitempty"`
	ErrorCode           string `json:"error_code,omitempty"`
}

// AccountRecord represents a persisted Google OAuth account in the pool.
type AccountRecord struct {
	ID              string                       `json:"id"`
	Email           string                       `json:"email"`
	Subject         string                       `json:"subject"`
	Label           string                       `json:"label"`
	Enabled         bool                         `json:"enabled"`
	AccessToken     string                       `json:"access_token"`
	RefreshToken    string                       `json:"refresh_token"`
	ExpiresAt       int64                        `json:"expires_at_ms"`
	CreatedAt       string                       `json:"created_at"`
	UpdatedAt       string                       `json:"updated_at"`
	UltraMultiplier int                          `json:"ultra_multiplier,omitempty"`
	Subscription    oauth.SubscriptionInfo       `json:"subscription"`
	Terms           oauth.TermsInfo              `json:"terms"`
	Quota           oauth.QuotaInfo              `json:"quota"`
	ModelStates     map[string]ModelVerification `json:"model_states,omitempty"`
	LastErrorCode   string                       `json:"last_error_code,omitempty"`
	LastErrorModel  string                       `json:"last_error_model,omitempty"`
	LastErrorAt     int64                        `json:"last_error_at,omitempty"`
}

// PublicAccountView strips sensitive tokens for safe JSON rendering in Admin UI and APIs.
type PublicAccountView struct {
	ID              string                       `json:"id"`
	Email           string                       `json:"email"`
	Label           string                       `json:"label"`
	Enabled         bool                         `json:"enabled"`
	HasRefresh      bool                         `json:"has_refresh"`
	ExpiresAt       int64                        `json:"expires_at_ms"`
	CreatedAt       string                       `json:"created_at"`
	UpdatedAt       string                       `json:"updated_at"`
	UltraMultiplier int                          `json:"ultra_multiplier,omitempty"`
	Subscription    oauth.SubscriptionInfo       `json:"subscription"`
	Terms           oauth.TermsInfo              `json:"terms"`
	Quota           oauth.QuotaInfo              `json:"quota"`
	ModelStates     map[string]ModelVerification `json:"model_states"`
	LastErrorCode   string                       `json:"last_error_code,omitempty"`
	LastErrorAt     int64                        `json:"last_error_at,omitempty"`
	NeedsReconnect  bool                         `json:"needs_reconnect"`
}

// APIKeyRecord stores a client bearer token. Authentication uses Hash only.
// New keys are shown once at creation and omit Secret; Secret may remain on legacy keys.
// Kind 区分普通业务 Key 与只读查询凭据；只读凭据仅存哈希，永不返回明文，且只能绑定 UsageKeyID 指向的内部 Key。
type APIKeyRecord struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Secret     string   `json:"secret,omitempty"`
	Hash       string   `json:"hash"`
	Kind       string   `json:"kind,omitempty"`
	UsageKeyID string   `json:"usage_key_id,omitempty"`
	Scopes     []string `json:"scopes,omitempty"`
	CreatedAt  string   `json:"created_at"`
	LastUsedAt string   `json:"last_used_at,omitempty"`
	Revoked    bool     `json:"revoked"`
}

// APIKey 类型与范围常量。空 Kind 视为普通业务 Key，保持旧 state.json 兼容。
const (
	APIKeyKindBusiness = "business"
	APIKeyKindReadOnly = "read_only"

	ScopeUsageRead = "usage:read"
)

// IsReadOnly 报告该凭据是否为专用只读查询凭据。
func (r *APIKeyRecord) IsReadOnly() bool {
	return r != nil && strings.EqualFold(strings.TrimSpace(r.Kind), APIKeyKindReadOnly)
}

// HasScope 报告只读凭据是否被授予指定只读范围。
func (r *APIKeyRecord) HasScope(scope string) bool {
	if r == nil {
		return false
	}
	for _, s := range r.Scopes {
		if strings.EqualFold(strings.TrimSpace(s), scope) {
			return true
		}
	}
	return false
}

// Settings holds runtime-configurable gateway options persisted to state.
type Settings struct {
	Host                    string            `json:"host"`
	Port                    int               `json:"port"`
	LogLevel                string            `json:"log_level"`
	MaxConcurrent           int               `json:"max_concurrent"`
	MaxRequestImages        int               `json:"max_request_images"`
	QueueWaitMs             int               `json:"queue_wait_ms"`
	QueueMaxPending         int               `json:"queue_max_pending"`
	PostTextIdleGraceMs     int               `json:"post_text_idle_grace_ms"`
	DowngradeBackoffRetries int               `json:"downgrade_backoff_retries"`
	PrefixCacheEnabled      bool              `json:"prefix_cache_enabled"`
	NativeYoutubeEnabled    bool              `json:"native_youtube_enabled"`
	OutboundProxy           string            `json:"outbound_proxy"`
	OAuthClientID           string            `json:"oauth_client_id,omitempty"`
	OAuthClientSecret       string            `json:"oauth_client_secret,omitempty"`
	DisabledModels          []string          `json:"disabled_models,omitempty"`
	ModelAliases            map[string]string `json:"model_aliases,omitempty"`
	ModelEfforts            map[string]string `json:"model_efforts,omitempty"`

	// D+C 新模块总开关与用量/额度/对话清理设置，全部默认安全关闭。
	DCEnabled                        bool   `json:"dc_enabled"`
	UsageQueryEnabled                bool   `json:"usage_query_enabled"`
	UsageReadOnlyCredentialsEnabled  bool   `json:"usage_read_only_credentials_enabled"`
	QuotaBackgroundRefreshEnabled    bool   `json:"quota_background_refresh_enabled"`
	QuotaRefreshIntervalSeconds      int    `json:"quota_refresh_interval_seconds"`
	QuotaCacheTTLSeconds             int    `json:"quota_cache_ttl_seconds"`
	BusinessSharedPoolVisible        bool   `json:"business_shared_pool_visible"`
	ConversationCleanupEnabled       bool   `json:"conversation_cleanup_enabled"`
	ConversationScheduleSince        string `json:"conversation_schedule_since,omitempty"`
	ConversationScheduleEnabled      bool   `json:"conversation_schedule_enabled"`
	ConversationMinIdleSeconds       int    `json:"conversation_min_idle_seconds"`
	ConversationAuditRetentionDays   int    `json:"conversation_audit_retention_days"`
	ConversationAllEnabled           bool   `json:"conversation_all_enabled"`
	ConversationScheduleIntervalMins int    `json:"conversation_schedule_interval_minutes"`
	ConversationQueueLimit           int    `json:"conversation_queue_limit"`
	ConversationQueuePaused          bool   `json:"conversation_queue_paused"`
}

// 新设置的默认值和允许范围。
const (
	DefaultQuotaRefreshIntervalSeconds      = 900
	MinQuotaRefreshIntervalSeconds          = 300
	MaxQuotaRefreshIntervalSeconds          = 86400
	DefaultQuotaCacheTTLSeconds             = 300
	MinQuotaCacheTTLSeconds                 = 60
	MaxQuotaCacheTTLSeconds                 = 3600
	DefaultConversationMinIdleSeconds       = 3600
	MinConversationMinIdleSeconds           = 0
	MaxConversationMinIdleSeconds           = 30 * 86400
	DefaultConversationAuditRetentionDays   = 30
	MinConversationAuditRetentionDays       = 1
	MaxConversationAuditRetentionDays       = 365
	DefaultConversationScheduleIntervalMins = 30
	MinConversationScheduleIntervalMins     = 5
	MaxConversationScheduleIntervalMins     = 1440
	DefaultConversationQueueLimit           = 16
	MinConversationQueueLimit               = 1
	MaxConversationQueueLimit               = 16
)

// QuotaEvent records a recent quota/tier probe change or anomaly for the Overview panel.
type QuotaEvent struct {
	At        string `json:"at"`
	AccountID string `json:"account_id"`
	Email     string `json:"email"`
	Tier      string `json:"tier"`
	Summary   string `json:"summary"`
	Abnormal  bool   `json:"abnormal"`
}

// AuditEvent records sanitized admin actions (never credentials or prompt contents).
type AuditEvent struct {
	At     string `json:"at"`
	Action string `json:"action"`
	Target string `json:"target,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// PersistedState is the root JSON schema saved atomically to disk.
type PersistedState struct {
	Version           int                       `json:"version"`
	LastRunVersion    string                    `json:"last_run_version,omitempty"`
	AdminPasswordSalt string                    `json:"admin_password_salt"`
	AdminPasswordHash string                    `json:"admin_password_hash"`
	Settings          Settings                  `json:"settings"`
	Accounts          map[string]*AccountRecord `json:"accounts"`
	APIKeys           map[string]*APIKeyRecord  `json:"api_keys"`
	QuotaHistory      []QuotaEvent              `json:"quota_history,omitempty"`
	AuditLog          []AuditEvent              `json:"audit_log,omitempty"`
}

// DefaultSettings returns conservative, safe initial gateway settings.
func DefaultSettings() Settings {
	return Settings{
		Host:                    "127.0.0.1",
		Port:                    8787,
		LogLevel:                "info",
		MaxConcurrent:           12,
		MaxRequestImages:        24,
		QueueWaitMs:             0,
		QueueMaxPending:         16,
		PostTextIdleGraceMs:     30000,
		DowngradeBackoffRetries: 0,
		PrefixCacheEnabled:      false,
		NativeYoutubeEnabled:    false,
		OutboundProxy:           "",
		// D+C 新模块一律默认关闭；仅保留安全的默认间隔/缓存/保留期。
		DCEnabled:                        false,
		UsageQueryEnabled:                false,
		UsageReadOnlyCredentialsEnabled:  false,
		QuotaBackgroundRefreshEnabled:    false,
		QuotaRefreshIntervalSeconds:      DefaultQuotaRefreshIntervalSeconds,
		QuotaCacheTTLSeconds:             DefaultQuotaCacheTTLSeconds,
		BusinessSharedPoolVisible:        false,
		ConversationCleanupEnabled:       false,
		ConversationScheduleEnabled:      false,
		ConversationMinIdleSeconds:       DefaultConversationMinIdleSeconds,
		ConversationAuditRetentionDays:   DefaultConversationAuditRetentionDays,
		ConversationAllEnabled:           false,
		ConversationScheduleIntervalMins: DefaultConversationScheduleIntervalMins,
		ConversationQueueLimit:           DefaultConversationQueueLimit,
		ConversationQueuePaused:          false,
	}
}

// Store provides thread-safe, atomic JSON persistence for Robin2API state.
type Store struct {
	mu       sync.RWMutex
	dir      string
	filePath string
	state    PersistedState
	initPass string // non-empty only when freshly bootstrapped

	// Persistence hooks are configured only by package tests to simulate disk failures.
	writeFile  func(string, []byte, os.FileMode) error
	renameFile func(string, string) error
}

// Open loads or initializes the state store inside dir.
func Open(dir string, envAdminPassword string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		dir = "./data"
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create data dir: %w", err)
	}
	fp := filepath.Join(absDir, "state.json")
	s := &Store{
		dir:      absDir,
		filePath: fp,
		state: PersistedState{
			Version:  1,
			Settings: DefaultSettings(),
			Accounts: make(map[string]*AccountRecord),
			APIKeys:  make(map[string]*APIKeyRecord),
		},
	}

	raw, err := readBoundedFile(fp, maxStateFileBytes)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("store: read state: %w", err)
		}
		if pass := strings.TrimSpace(envAdminPassword); pass != "" {
			setAdminPasswordLocked(&s.state, pass)
		}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}

	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("store: decode state.json: %w", err)
	}
	if s.state.Version > 1 {
		return nil, fmt.Errorf("store: unsupported future state.json version %d", s.state.Version)
	}
	if s.state.Version == 0 {
		s.state.Version = 1
	}
	if s.state.Accounts == nil {
		s.state.Accounts = make(map[string]*AccountRecord)
	}
	if s.state.APIKeys == nil {
		s.state.APIKeys = make(map[string]*APIKeyRecord)
	}
	// 向后兼容旧版 state.json：补齐空 map 防止空指针，完整保留原有 accounts / api_keys / subscription 数据；
	// 同时一次性自愈清理历史上因报错残留的 ModelStates[m].State == "rejected"，避免升级后误锁模型。
	healedRejected := false
	for _, acc := range s.state.Accounts {
		if acc == nil {
			continue
		}
		if acc.ModelStates == nil {
			acc.ModelStates = make(map[string]ModelVerification)
		} else {
			for mKey, ms := range acc.ModelStates {
				if ms.State == "rejected" {
					delete(acc.ModelStates, mKey)
					healedRejected = true
				}
			}
		}
		if acc.Subscription.Status == "" && acc.Subscription.Tier == "" {
			acc.Subscription = oauth.SubscriptionInfo{Source: "unknown", Status: "unqueried", Tier: "unknown"}
		}
		if acc.Terms.Status == "" {
			acc.Terms = oauth.TermsInfo{Status: "unknown"}
		}
		if acc.Quota.Status == "" {
			acc.Quota = oauth.QuotaInfo{Source: "unknown", Provider: "robin-native", Status: "unqueried"}
		}
	}
	normalizeSettings(&s.state.Settings)
	if healedRejected {
		if err := s.saveLocked(); err != nil {
			return nil, fmt.Errorf("store: persist healed state: %w", err)
		}
	}
	if envAdminPassword != "" {
		setAdminPasswordLocked(&s.state, strings.TrimSpace(envAdminPassword))
		if err := s.saveLocked(); err != nil {
			return nil, fmt.Errorf("store: persist admin password: %w", err)
		}
	}
	return s, nil
}

// NeedsSetup reports true when no admin password has been configured yet (first-run Web UI wizard).
func (s *Store) NeedsSetup() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.AdminPasswordHash == ""
}

// SetupAdminPassword sets the initial admin password on first run.
func (s *Store) SetupAdminPassword(password string) error {
	password = strings.TrimSpace(password)
	if len(password) < 6 {
		return errors.New("store: password must be at least 6 characters")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.AdminPasswordHash != "" {
		return errors.New("store: admin password already initialized")
	}
	next := cloneState(s.state)
	setAdminPasswordLocked(&next, password)
	appendAuditLocked(&next, "admin.password.initialized", "", "")
	return s.commitLocked(&next)
}

// InitialPassword returns the generated admin password if this store was freshly created.
func (s *Store) InitialPassword() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.initPass
}

// LastRunVersion returns the gateway version string recorded on the previous successful run.
func (s *Store) LastRunVersion() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.LastRunVersion
}

// SetLastRunVersion records the current gateway version string to state.json.
func (s *Store) SetLastRunVersion(ver string) error {
	ver = strings.TrimSpace(ver)
	if ver == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.LastRunVersion == ver {
		return nil
	}
	next := cloneState(s.state)
	next.LastRunVersion = ver
	return s.commitLocked(&next)
}

// DataDir returns the resolved state directory path.
func (s *Store) DataDir() string {
	return s.dir
}

func normalizeSettings(cfg *Settings) {
	def := DefaultSettings()
	if strings.TrimSpace(cfg.Host) == "" {
		cfg.Host = def.Host
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		cfg.Port = def.Port
	}
	switch strings.ToLower(strings.TrimSpace(cfg.LogLevel)) {
	case "debug", "info", "warn", "error":
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(cfg.LogLevel))
	default:
		cfg.LogLevel = def.LogLevel
	}
	if cfg.MaxConcurrent < 1 || cfg.MaxConcurrent > 128 {
		cfg.MaxConcurrent = def.MaxConcurrent
	}
	if cfg.MaxRequestImages < 0 || cfg.MaxRequestImages > 256 {
		cfg.MaxRequestImages = def.MaxRequestImages
	}
	if cfg.QueueWaitMs != 0 && (cfg.QueueWaitMs < 100 || cfg.QueueWaitMs > 90000) {
		cfg.QueueWaitMs = 0
	}
	if cfg.QueueMaxPending < 1 || cfg.QueueMaxPending > 32 {
		cfg.QueueMaxPending = def.QueueMaxPending
	}
	if cfg.PostTextIdleGraceMs < 3000 || cfg.PostTextIdleGraceMs > 120000 {
		cfg.PostTextIdleGraceMs = def.PostTextIdleGraceMs
	}
	if cfg.DowngradeBackoffRetries < 0 || cfg.DowngradeBackoffRetries > 2 {
		cfg.DowngradeBackoffRetries = 0
	}
	if len(cfg.ModelEfforts) > 0 {
		clean := make(map[string]string, len(cfg.ModelEfforts))
		for k, v := range cfg.ModelEfforts {
			mk := strings.TrimSpace(k)
			if mk == "" || mk == "gemini-auto" {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "none", "off", "minimal", "0":
				clean[mk] = "none"
			case "low", "1":
				clean[mk] = "low"
			case "medium":
				clean[mk] = "medium"
			case "high", "xhigh", "2":
				clean[mk] = "high"
			}
		}
		if len(clean) == 0 {
			cfg.ModelEfforts = nil
		} else {
			cfg.ModelEfforts = clean
		}
	}
	clampInt(&cfg.QuotaRefreshIntervalSeconds, def.QuotaRefreshIntervalSeconds, MinQuotaRefreshIntervalSeconds, MaxQuotaRefreshIntervalSeconds)
	clampInt(&cfg.QuotaCacheTTLSeconds, def.QuotaCacheTTLSeconds, MinQuotaCacheTTLSeconds, MaxQuotaCacheTTLSeconds)
	clampInt(&cfg.ConversationMinIdleSeconds, def.ConversationMinIdleSeconds, MinConversationMinIdleSeconds, MaxConversationMinIdleSeconds)
	clampInt(&cfg.ConversationAuditRetentionDays, def.ConversationAuditRetentionDays, MinConversationAuditRetentionDays, MaxConversationAuditRetentionDays)
	clampInt(&cfg.ConversationScheduleIntervalMins, def.ConversationScheduleIntervalMins, MinConversationScheduleIntervalMins, MaxConversationScheduleIntervalMins)
	clampInt(&cfg.ConversationQueueLimit, def.ConversationQueueLimit, MinConversationQueueLimit, MaxConversationQueueLimit)
	// C2 全量清理永远禁用：任何写入或旧配置都不能开启。
	cfg.ConversationAllEnabled = false
}

func clampInt(value *int, def, minV, maxV int) {
	if *value < minV || *value > maxV {
		*value = def
	}
}

func cloneSettings(src Settings) Settings {
	dst := src
	if len(src.DisabledModels) > 0 {
		dst.DisabledModels = append([]string(nil), src.DisabledModels...)
	}
	if len(src.ModelAliases) > 0 {
		dst.ModelAliases = make(map[string]string, len(src.ModelAliases))
		for k, v := range src.ModelAliases {
			dst.ModelAliases[k] = v
		}
	}
	if len(src.ModelEfforts) > 0 {
		dst.ModelEfforts = make(map[string]string, len(src.ModelEfforts))
		for k, v := range src.ModelEfforts {
			dst.ModelEfforts[k] = v
		}
	}
	return dst
}

// cloneState creates an isolated candidate so failed mutations cannot leak into active state.
func cloneState(src PersistedState) PersistedState {
	dst := src
	dst.Settings = cloneSettings(src.Settings)
	dst.Accounts = make(map[string]*AccountRecord, len(src.Accounts))
	for id, acc := range src.Accounts {
		if acc != nil {
			dst.Accounts[id] = cloneAccount(acc)
		}
	}
	dst.APIKeys = make(map[string]*APIKeyRecord, len(src.APIKeys))
	for id, rec := range src.APIKeys {
		if rec != nil {
			cp := *rec
			dst.APIKeys[id] = &cp
		}
	}
	dst.QuotaHistory = append([]QuotaEvent(nil), src.QuotaHistory...)
	dst.AuditLog = append([]AuditEvent(nil), src.AuditLog...)
	return dst
}

func setAdminPasswordLocked(state *PersistedState, password string) {
	salt := randomHex(16)
	state.AdminPasswordSalt = salt
	state.AdminPasswordHash = hashSecret(salt, password)
}

// VerifyAdminPassword checks the supplied admin password in constant time.
func (s *Store) VerifyAdminPassword(candidate string) bool {
	s.mu.RLock()
	salt := s.state.AdminPasswordSalt
	expected := s.state.AdminPasswordHash
	s.mu.RUnlock()
	if salt == "" || expected == "" || candidate == "" {
		return false
	}
	actual := hashSecret(salt, candidate)
	return subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) == 1
}

// ChangeAdminPassword updates and persists the admin password hash.
func (s *Store) ChangeAdminPassword(newPassword string) error {
	if len(strings.TrimSpace(newPassword)) < 6 {
		return errors.New("store: password must be at least 6 characters")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	setAdminPasswordLocked(&next, strings.TrimSpace(newPassword))
	appendAuditLocked(&next, "admin.password.changed", "", "")
	return s.commitLocked(&next)
}

// Settings returns a copy of current gateway settings.
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSettings(s.state.Settings)
}

// SetWriteFailureForTest 仅在测试中模拟落盘失败（临时写入或 Rename），生产代码不应调用。
// 失败时候选状态不发布；后续保存需显式清空钩子。
func (s *Store) SetWriteFailureForTest(fn func(string, []byte, os.FileMode) error) {
	s.mu.Lock()
	s.writeFile = fn
	s.mu.Unlock()
}

// UpdateSettings validates, persists, and only then publishes updated gateway settings.
func (s *Store) UpdateSettings(mut func(*Settings) error) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := cloneSettings(s.state.Settings)
	next := cloneState(s.state)
	if err := mut(&next.Settings); err != nil {
		return previous, err
	}
	normalizeSettings(&next.Settings)
	appendAuditLocked(&next, "settings.updated", "", "")
	if err := s.commitLocked(&next); err != nil {
		return previous, err
	}
	return cloneSettings(next.Settings), nil
}

// UpsertAccount inserts or updates a Google account record by subject or target ID.
func (s *Store) UpsertAccount(rec *AccountRecord) (*AccountRecord, error) {
	return s.upsertAccount(rec, "")
}

// UpsertAccountWithAudit also records sanitized details for an explicit administrative operation.
func (s *Store) UpsertAccountWithAudit(rec *AccountRecord, auditDetail string) (*AccountRecord, error) {
	return s.upsertAccount(rec, auditDetail)
}

func (s *Store) upsertAccount(rec *AccountRecord, auditDetail string) (*AccountRecord, error) {
	if rec == nil {
		return nil, errors.New("store: account record is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	input := cloneAccount(rec)
	next := cloneState(s.state)

	// Match existing by ID or Subject to preserve label/enabled state on reconnect.
	var existing *AccountRecord
	if input.ID != "" {
		existing = next.Accounts[input.ID]
	}
	if existing == nil && input.Subject != "" {
		for _, acc := range next.Accounts {
			if acc.Subject == input.Subject {
				existing = acc
				break
			}
		}
	}

	if existing != nil {
		existing.Email = input.Email
		if input.Subject != "" {
			existing.Subject = input.Subject
		}
		if input.Label != "" {
			existing.Label = input.Label
		}
		if input.AccessToken != "" {
			existing.AccessToken = input.AccessToken
		}
		if input.RefreshToken != "" {
			existing.RefreshToken = input.RefreshToken
		}
		if input.ExpiresAt > 0 {
			existing.ExpiresAt = input.ExpiresAt
		}
		if input.Subscription.Status == "ok" ||
			(input.Subscription.Status != "" && existing.Subscription.Status != "ok") {
			if existing.Subscription.Tier != input.Subscription.Tier {
				existing.UltraMultiplier = 0
			}
			existing.Subscription = clonePtrAccountSub(input.Subscription)
		}
		if input.Terms.Status != "" {
			existing.Terms = input.Terms
		}
		if input.Quota.Status != "" {
			existing.Quota = clonePtrAccountQuota(input.Quota)
		}
		existing.LastErrorCode = ""
		existing.LastErrorModel = ""
		existing.LastErrorAt = 0
		existing.UpdatedAt = now
		appendAuditLocked(&next, "account.reconnected", existing.ID, auditDetailOr(existing.Email, auditDetail))
		if err := s.commitLocked(&next); err != nil {
			return nil, err
		}
		return cloneAccount(existing), nil
	}

	if input.ID == "" {
		input.ID = "acc_" + randomHex(6)
	}
	if input.Label == "" {
		input.Label = input.Email
	}
	if input.CreatedAt == "" {
		input.CreatedAt = now
	}
	input.UpdatedAt = now
	if input.ModelStates == nil {
		input.ModelStates = make(map[string]ModelVerification)
	}
	if input.Subscription.Status == "" {
		if strings.TrimSpace(input.Subscription.Tier) == "" {
			input.Subscription = oauth.SubscriptionInfo{Source: "unknown", Status: "unqueried", Tier: "unknown"}
		} else {
			input.Subscription.Status = "unqueried"
		}
	}
	if input.Terms.Status == "" {
		input.Terms = oauth.TermsInfo{Status: "unknown"}
	}
	if input.Quota.Status == "" {
		input.Quota = oauth.QuotaInfo{Source: "unknown", Provider: "robin-native", Status: "unqueried"}
	}
	next.Accounts[input.ID] = input
	appendAuditLocked(&next, "account.added", input.ID, auditDetailOr(input.Email, auditDetail))
	if err := s.commitLocked(&next); err != nil {
		return nil, err
	}
	return cloneAccount(input), nil
}

func auditDetailOr(fallback, detail string) string {
	if detail != "" {
		return detail
	}
	return fallback
}

// GetAccount returns a defensive copy of an account by ID.
func (s *Store) GetAccount(id string) (*AccountRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	acc, ok := s.state.Accounts[id]
	if !ok {
		return nil, false
	}
	return cloneAccount(acc), true
}

// SetUltraMultiplier only affects quota display. It never grants model access.
func (s *Store) SetUltraMultiplier(id string, n int) (*AccountRecord, error) {
	return s.updateAccount(id, "account.ultra_multiplier", fmt.Sprintf("multiplier=%d", n), func(a *AccountRecord) error {
		if n != 0 && ((n != 5 && n != 20) || a.Subscription.ConfirmedTier() != "ultra" || a.Subscription.Status != "ok" || a.Subscription.Source != "official" || a.Subscription.RPC != "GetUserStatus") {
			return ErrUltraMultiplier
		}
		a.UltraMultiplier = n
		return nil
	})
}

var ErrUltraMultiplier = errors.New("store: invalid Ultra multiplier or subscription")

// UpdateAccount atomically mutates and persists an account before publishing it.
func (s *Store) UpdateAccount(id string, fn func(*AccountRecord) error) (*AccountRecord, error) {
	return s.updateAccount(id, "", "", fn)
}

// UpdateAccountIfChanged atomically mutates an account and only clones/persists
// full state when fn reports changed=true, reducing disk write amplification.
func (s *Store) UpdateAccountIfChanged(id string, fn func(*AccountRecord) (bool, error)) (*AccountRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.state.Accounts[id]
	if !ok || cur == nil {
		return nil, false, errors.New("store: account not found")
	}
	candidateAcc := cloneAccount(cur)
	oldTier := candidateAcc.Subscription.Tier
	changed, err := fn(candidateAcc)
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return cloneAccount(cur), false, nil
	}
	next := cloneState(s.state)
	if oldTier != candidateAcc.Subscription.Tier {
		candidateAcc.UltraMultiplier = 0
	}
	candidateAcc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	next.Accounts[id] = candidateAcc
	if err := s.commitLocked(&next); err != nil {
		return nil, false, err
	}
	return cloneAccount(candidateAcc), true, nil
}

// AcceptAccountTerms records an explicitly accepted version, actor, and confirmation time.
func (s *Store) AcceptAccountTerms(id string, terms oauth.TermsInfo, operator string) (*AccountRecord, error) {
	operator = strings.TrimSpace(operator)
	if operator == "" {
		operator = "admin_console"
	}
	detail := fmt.Sprintf("version=%d operator=%s accepted_at=%s", terms.Version, operator, terms.AcceptedAt)
	return s.updateAccount(id, "account.terms.accepted", detail, func(a *AccountRecord) error {
		a.Terms = terms
		return nil
	})
}

func (s *Store) updateAccount(
	id, auditAction, auditDetail string,
	fn func(*AccountRecord) error,
) (*AccountRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	acc, ok := next.Accounts[id]
	if !ok {
		return nil, errors.New("store: account not found")
	}
	oldTier := acc.Subscription.Tier
	if err := fn(acc); err != nil {
		return nil, err
	}
	if oldTier != acc.Subscription.Tier {
		acc.UltraMultiplier = 0
	}
	acc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if auditAction != "" {
		appendAuditLocked(&next, auditAction, id, auditDetail)
	}
	if err := s.commitLocked(&next); err != nil {
		return nil, err
	}
	return cloneAccount(acc), nil
}

// DeleteAccount removes an account from the store.
func (s *Store) DeleteAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	if _, ok := next.Accounts[id]; !ok {
		return errors.New("store: account not found")
	}
	delete(next.Accounts, id)
	appendAuditLocked(&next, "account.deleted", id, "")
	return s.commitLocked(&next)
}

// ListAccounts returns all accounts sorted deterministically by CreatedAt then ID.
func (s *Store) ListAccounts() []*AccountRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*AccountRecord, 0, len(s.state.Accounts))
	for _, acc := range s.state.Accounts {
		out = append(out, cloneAccount(acc))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// PublicAccounts returns token-redacted views of all accounts.
func (s *Store) PublicAccounts() []PublicAccountView {
	accs := s.ListAccounts()
	views := make([]PublicAccountView, 0, len(accs))
	for _, a := range accs {
		ms := make(map[string]ModelVerification, len(a.ModelStates))
		for k, v := range a.ModelStates {
			ms[k] = v
		}
		needsReconnect := a.RefreshToken == "" || a.LastErrorCode == "ROBIN_AUTH_EXPIRED" || a.LastErrorCode == "invalid_grant"
		views = append(views, PublicAccountView{
			ID:              a.ID,
			Email:           a.Email,
			Label:           a.Label,
			Enabled:         a.Enabled,
			HasRefresh:      a.RefreshToken != "",
			ExpiresAt:       a.ExpiresAt,
			CreatedAt:       a.CreatedAt,
			UpdatedAt:       a.UpdatedAt,
			Subscription:    a.Subscription,
			UltraMultiplier: a.UltraMultiplier,
			Terms:           a.Terms,
			Quota:           a.Quota,
			ModelStates:     ms,
			LastErrorCode:   a.LastErrorCode,
			LastErrorAt:     a.LastErrorAt,
			NeedsReconnect:  needsReconnect,
		})
	}
	return views
}

// CreateAPIKey mints a new client API key (`vk-...`) and returns the plaintext token once.
var (
	ErrAPIKeyNotFound          = errors.New("store: api key not found")
	ErrAPIKeySecretUnavailable = errors.New("store: api key secret unavailable")
)

// CreateAPIKey mints a new one-time client API key. Only its hash and metadata are persisted.
func (s *Store) CreateAPIKey(name string) (*APIKeyRecord, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "默认密钥"
	}
	if len(name) > 80 {
		return nil, "", errors.New("store: key name too long")
	}
	plain := "vk-" + randomHex(24)
	rec := &APIKeyRecord{
		ID:        "key_" + randomHex(6),
		Name:      name,
		Prefix:    plain[:11] + "...",
		Hash:      sha256Hex(plain),
		CreatedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	next.APIKeys[rec.ID] = rec
	appendAuditLocked(&next, "apikey.created", rec.ID, rec.Name)
	if err := s.commitLocked(&next); err != nil {
		return nil, "", err
	}
	copyRec := *rec
	return &copyRec, plain, nil
}

// RevealAPIKeySecret returns a legacy stored secret after recording an audit event.
// New keys never persist a secret, so they cannot be revealed again after issuance.
func (s *Store) RevealAPIKeySecret(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	rec, ok := next.APIKeys[id]
	if !ok {
		return "", ErrAPIKeyNotFound
	}
	if rec.IsReadOnly() || rec.Secret == "" {
		return "", ErrAPIKeySecretUnavailable
	}
	appendAuditLocked(&next, "apikey.secret_revealed", rec.ID, rec.Name)
	if err := s.commitLocked(&next); err != nil {
		return "", err
	}
	return rec.Secret, nil
}

// AuthenticateAPIKey verifies a bearer token (both vk- and legacy rk- keys) and returns the matching non-revoked APIKeyRecord.
func (s *Store) AuthenticateAPIKey(token string) (*APIKeyRecord, bool) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, false
	}
	digest := sha256Hex(token)
	var (
		matchedID    string
		prevLastUsed string
		cp           APIKeyRecord
		found        bool
	)
	s.mu.RLock()
	for _, rec := range s.state.APIKeys {
		if rec.Revoked {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(digest)) == 1 {
			if rec.IsReadOnly() && !s.readOnlyCredentialUsableLocked(rec) {
				// 绑定 Key 已撤销/删除或本身为只读时，只读凭据同步失效。
				continue
			}
			matchedID = rec.ID
			prevLastUsed = rec.LastUsedAt
			cp = *rec
			if rec.IsReadOnly() {
				cp.Secret = ""
				cp.Scopes = append([]string(nil), rec.Scopes...)
			}
			found = true
			break
		}
	}
	s.mu.RUnlock()
	if !found {
		return nil, false
	}
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	cp.LastUsedAt = nowStr
	if prevLastUsed != nowStr {
		s.mu.Lock()
		if rec, ok := s.state.APIKeys[matchedID]; ok && !rec.Revoked {
			rec.LastUsedAt = nowStr
		}
		s.mu.Unlock()
	}
	return &cp, true
}

// readOnlyCredentialUsableLocked 要求只读凭据绑定的业务 Key 仍存在且未撤销。
func (s *Store) readOnlyCredentialUsableLocked(rec *APIKeyRecord) bool {
	if rec == nil {
		return false
	}
	boundKeyID := strings.TrimSpace(rec.UsageKeyID)
	if boundKeyID == "" {
		return false
	}
	bound, ok := s.state.APIKeys[boundKeyID]
	if !ok || bound == nil || bound.Revoked || bound.IsReadOnly() {
		return false
	}
	return true
}

// CreateReadOnlyUsageCredential 为指定内部业务 Key 创建专用只读查询凭据。
// 只读凭据仅持久化哈希（不保存 Secret/明文），仅授予 usage:read，不可推理或管理。
func (s *Store) CreateReadOnlyUsageCredential(boundKeyID, name string) (*APIKeyRecord, string, error) {
	boundKeyID = strings.TrimSpace(boundKeyID)
	name = strings.TrimSpace(name)
	if boundKeyID == "" {
		return nil, "", errors.New("store: bound key id is required")
	}
	if name == "" {
		name = "只读用量凭据"
	}
	if len(name) > 80 {
		return nil, "", errors.New("store: credential name too long")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	bound, ok := s.state.APIKeys[boundKeyID]
	if !ok {
		return nil, "", errors.New("store: bound api key not found")
	}
	if bound != nil && bound.IsReadOnly() {
		return nil, "", errors.New("store: cannot bind a read-only credential to another read-only credential")
	}
	plain := "vkr-" + randomHex(24)
	rec := &APIKeyRecord{
		ID:         "rok_" + randomHex(6),
		Name:       name,
		Prefix:     plain[:12] + "...",
		Hash:       sha256Hex(plain),
		Kind:       APIKeyKindReadOnly,
		UsageKeyID: boundKeyID,
		Scopes:     []string{ScopeUsageRead},
		CreatedAt:  time.Now().Format("2006-01-02 15:04:05"),
	}
	next := cloneState(s.state)
	next.APIKeys[rec.ID] = rec
	appendAuditLocked(&next, "apikey.readonly.created", rec.ID, boundKeyID)
	if err := s.commitLocked(&next); err != nil {
		return nil, "", err
	}
	copyRec := *rec
	copyRec.Hash = ""
	copyRec.Secret = ""
	return &copyRec, plain, nil
}

// RevokeAPIKey marks an API key as revoked.
func (s *Store) RevokeAPIKey(id string) error {
	return s.UpdateAPIKey(id, nil, boolPtr(true))
}

// UpdateAPIKey updates an API key's label name and/or revoked (disabled) state.
func (s *Store) UpdateAPIKey(id string, name *string, revoked *bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	rec, ok := next.APIKeys[id]
	if !ok {
		return errors.New("store: api key not found")
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed != "" && len(trimmed) <= 80 {
			rec.Name = trimmed
		}
	}
	if revoked != nil {
		rec.Revoked = *revoked
		if *revoked {
			appendAuditLocked(&next, "apikey.disabled", id, rec.Name)
		} else {
			appendAuditLocked(&next, "apikey.enabled", id, rec.Name)
		}
	}
	return s.commitLocked(&next)
}

// DeleteAPIKey permanently deletes an API key from the store.
func (s *Store) DeleteAPIKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	rec, ok := next.APIKeys[id]
	if !ok {
		return errors.New("store: api key not found")
	}
	name := rec.Name
	delete(next.APIKeys, id)
	appendAuditLocked(&next, "apikey.deleted", id, name)
	return s.commitLocked(&next)
}

// RecordQuotaEvent appends a quota/tier change event to the persisted ring (max 50).
func (s *Store) RecordQuotaEvent(ev QuotaEvent) error {
	if ev.At == "" {
		ev.At = time.Now().Format("2006-01-02 15:04:05")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := cloneState(s.state)
	next.QuotaHistory = append(next.QuotaHistory, ev)
	if len(next.QuotaHistory) > 50 {
		next.QuotaHistory = next.QuotaHistory[len(next.QuotaHistory)-50:]
	}
	return s.commitLocked(&next)
}

// QuotaEvents returns recent quota events (newest first) along with abnormal count.
func (s *Store) QuotaEvents() ([]QuotaEvent, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.state.QuotaHistory)
	out := make([]QuotaEvent, n)
	abnormal := 0
	for i := 0; i < n; i++ {
		ev := s.state.QuotaHistory[n-1-i]
		if ev.Abnormal {
			abnormal++
		}
		out[i] = ev
	}
	return out, abnormal
}

func boolPtr(b bool) *bool { return &b }

// ListAPIKeys returns all API key metadata sorted by creation time.
func (s *Store) ListAPIKeys() []APIKeyRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]APIKeyRecord, 0, len(s.state.APIKeys))
	for _, k := range s.state.APIKeys {
		cp := *k
		cp.Hash = ""   // never expose hash
		cp.Secret = "" // lists are metadata-only; explicit reveal is a separate audited operation
		if cp.IsReadOnly() {
			cp.Scopes = append([]string(nil), cp.Scopes...)
		}
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt > out[j].CreatedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// AuditEvents returns recent sanitized audit entries (newest first).
func (s *Store) AuditEvents() []AuditEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := len(s.state.AuditLog)
	out := make([]AuditEvent, n)
	for i := 0; i < n; i++ {
		out[i] = s.state.AuditLog[n-1-i]
	}
	return out
}

func appendAuditLocked(state *PersistedState, action, target, detail string) {
	state.AuditLog = append(state.AuditLog, AuditEvent{
		At:     time.Now().UTC().Format(time.RFC3339),
		Action: action,
		Target: target,
		Detail: detail,
	})
	if len(state.AuditLog) > 100 {
		state.AuditLog = state.AuditLog[len(state.AuditLog)-100:]
	}
}

func (s *Store) saveLocked() error {
	return s.saveStateLocked(&s.state)
}

// commitLocked persists a candidate before publishing it to concurrent readers.
func (s *Store) commitLocked(next *PersistedState) error {
	if err := s.saveStateLocked(next); err != nil {
		return err
	}
	s.state = *next
	return nil
}

func (s *Store) saveStateLocked(state *PersistedState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("store: marshal state: %w", err)
	}
	if int64(len(data)) > maxStateFileBytes {
		return fmt.Errorf("store: state exceeds %d bytes", maxStateFileBytes)
	}
	tmp := s.filePath + ".tmp." + randomHex(8)
	if s.writeFile != nil {
		if err := s.writeFile(tmp, data, 0o600); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("store: write temp file: %w", err)
		}
	} else {
		if err := writeAndSyncTempFile(tmp, data, 0o600); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("store: write temp file: %w", err)
		}
	}
	renameFile := s.renameFile
	if renameFile == nil {
		renameFile = os.Rename
	}
	if err := renameFile(tmp, s.filePath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: atomic rename: %w", err)
	}
	if s.renameFile == nil {
		_ = syncDir(filepath.Dir(s.filePath))
	}
	return nil
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("file exceeds %d bytes", maxBytes)
	}
	return raw, nil
}

func writeAndSyncTempFile(path string, data []byte, perm os.FileMode) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	if runtime.GOOS != "windows" {
		if err = f.Chmod(perm); err != nil {
			return err
		}
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	err = f.Close()
	f = nil
	return err
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func clonePtrAccountSub(src oauth.SubscriptionInfo) oauth.SubscriptionInfo {
	src.NativeTier = clonePtr(src.NativeTier)
	src.IsForced = clonePtr(src.IsForced)
	return src
}

func clonePtrAccountQuota(src oauth.QuotaInfo) oauth.QuotaInfo {
	src.RemainingPercent = clonePtr(src.RemainingPercent)
	if src.Budgets != nil {
		src.Budgets = append([]oauth.QuotaBudget(nil), src.Budgets...)
		for i := range src.Budgets {
			src.Budgets[i].Available = clonePtr(src.Budgets[i].Available)
			src.Budgets[i].Max = clonePtr(src.Budgets[i].Max)
			src.Budgets[i].RemainingPercent = clonePtr(src.Budgets[i].RemainingPercent)
			src.Budgets[i].ProviderPercent = clonePtr(src.Budgets[i].ProviderPercent)
			src.Budgets[i].Unit = clonePtr(src.Budgets[i].Unit)
		}
	}
	if src.Refills != nil {
		src.Refills = append([]oauth.QuotaRefill(nil), src.Refills...)
		for i := range src.Refills {
			src.Refills[i].Action = clonePtr(src.Refills[i].Action)
			src.Refills[i].FeatureMode = clonePtr(src.Refills[i].FeatureMode)
		}
	}
	if src.UsageRows != nil {
		src.UsageRows = append([]oauth.UsageRow(nil), src.UsageRows...)
		for i := range src.UsageRows {
			src.UsageRows[i].ProviderPercent = clonePtr(src.UsageRows[i].ProviderPercent)
			src.UsageRows[i].GroupType = clonePtr(src.UsageRows[i].GroupType)
		}
	}
	return src
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneAccount(a *AccountRecord) *AccountRecord {
	cp := *a
	if a.ModelStates != nil {
		cp.ModelStates = make(map[string]ModelVerification, len(a.ModelStates))
		for k, v := range a.ModelStates {
			cp.ModelStates[k] = v
		}
	}
	cp.Subscription.NativeTier = clonePtr(a.Subscription.NativeTier)
	cp.Subscription.IsForced = clonePtr(a.Subscription.IsForced)
	cp.Quota.RemainingPercent = clonePtr(a.Quota.RemainingPercent)
	if a.Quota.Budgets != nil {
		cp.Quota.Budgets = append([]oauth.QuotaBudget(nil), a.Quota.Budgets...)
		for i := range cp.Quota.Budgets {
			cp.Quota.Budgets[i].Available = clonePtr(a.Quota.Budgets[i].Available)
			cp.Quota.Budgets[i].Max = clonePtr(a.Quota.Budgets[i].Max)
			cp.Quota.Budgets[i].RemainingPercent = clonePtr(a.Quota.Budgets[i].RemainingPercent)
			cp.Quota.Budgets[i].ProviderPercent = clonePtr(a.Quota.Budgets[i].ProviderPercent)
			cp.Quota.Budgets[i].Unit = clonePtr(a.Quota.Budgets[i].Unit)
		}
	}
	if a.Quota.Refills != nil {
		cp.Quota.Refills = make([]oauth.QuotaRefill, len(a.Quota.Refills))
		for i := range a.Quota.Refills {
			cp.Quota.Refills[i] = a.Quota.Refills[i]
			cp.Quota.Refills[i].Action = clonePtr(a.Quota.Refills[i].Action)
			cp.Quota.Refills[i].FeatureMode = clonePtr(a.Quota.Refills[i].FeatureMode)
		}
	}
	if a.Quota.UsageRows != nil {
		cp.Quota.UsageRows = make([]oauth.UsageRow, len(a.Quota.UsageRows))
		for i := range a.Quota.UsageRows {
			cp.Quota.UsageRows[i] = a.Quota.UsageRows[i]
			cp.Quota.UsageRows[i].ProviderPercent = clonePtr(a.Quota.UsageRows[i].ProviderPercent)
			cp.Quota.UsageRows[i].GroupType = clonePtr(a.Quota.UsageRows[i].GroupType)
		}
	}
	return &cp
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sha256Hex(v string) string {
	s := sha256.Sum256([]byte(v))
	return hex.EncodeToString(s[:])
}

func hashSecret(salt, secret string) string {
	// Iterative SHA-256 stretching with robin2api domain prefix (stdlib only).
	cur := sha256.Sum256([]byte("robin2api-pw:" + salt + ":" + secret))
	for i := 0; i < 10000; i++ {
		cur = sha256.Sum256(cur[:])
	}
	return hex.EncodeToString(cur[:])
}
