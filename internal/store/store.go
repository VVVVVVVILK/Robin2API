package store

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
)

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
	ID             string                       `json:"id"`
	Email          string                       `json:"email"`
	Subject        string                       `json:"subject"`
	Label          string                       `json:"label"`
	Enabled        bool                         `json:"enabled"`
	AccessToken    string                       `json:"access_token"`
	RefreshToken   string                       `json:"refresh_token"`
	ExpiresAt      int64                        `json:"expires_at_ms"`
	CreatedAt      string                       `json:"created_at"`
	UpdatedAt      string                       `json:"updated_at"`
	Subscription   oauth.SubscriptionInfo       `json:"subscription"`
	Terms          oauth.TermsInfo              `json:"terms"`
	Quota          oauth.QuotaInfo              `json:"quota"`
	ModelStates    map[string]ModelVerification `json:"model_states,omitempty"`
	LastErrorCode  string                       `json:"last_error_code,omitempty"`
	LastErrorModel string                       `json:"last_error_model,omitempty"`
	LastErrorAt    int64                        `json:"last_error_at,omitempty"`
}

// PublicAccountView strips sensitive tokens for safe JSON rendering in Admin UI and APIs.
type PublicAccountView struct {
	ID             string                       `json:"id"`
	Email          string                       `json:"email"`
	Label          string                       `json:"label"`
	Enabled        bool                         `json:"enabled"`
	HasRefresh     bool                         `json:"has_refresh"`
	ExpiresAt      int64                        `json:"expires_at_ms"`
	CreatedAt      string                       `json:"created_at"`
	UpdatedAt      string                       `json:"updated_at"`
	Subscription   oauth.SubscriptionInfo       `json:"subscription"`
	Terms          oauth.TermsInfo              `json:"terms"`
	Quota          oauth.QuotaInfo              `json:"quota"`
	ModelStates    map[string]ModelVerification `json:"model_states"`
	LastErrorCode  string                       `json:"last_error_code,omitempty"`
	LastErrorAt    int64                        `json:"last_error_at,omitempty"`
	NeedsReconnect bool                         `json:"needs_reconnect"`
}

// APIKeyRecord stores a client bearer token (hash for auth + secret for local admin re-copy).
type APIKeyRecord struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Prefix     string `json:"prefix"`
	Secret     string `json:"secret,omitempty"`
	Hash       string `json:"hash"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at,omitempty"`
	Revoked    bool   `json:"revoked"`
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
	TunnelEnabled           bool              `json:"tunnel_enabled"`
	TunnelMode              string            `json:"tunnel_mode,omitempty"`
	TunnelToken             string            `json:"tunnel_token,omitempty"`
	TunnelAllowAdmin        bool              `json:"tunnel_allow_admin,omitempty"`
}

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
		TunnelEnabled:           false,
		TunnelMode:              "quick",
		TunnelToken:             "",
		TunnelAllowAdmin:        false,
	}
}

// Store provides thread-safe, atomic JSON persistence for Robin2API state.
type Store struct {
	mu        sync.RWMutex
	dir       string
	filePath  string
	state     PersistedState
	initPass  string // non-empty only when freshly bootstrapped
	writeFile func(string, []byte, os.FileMode) error
}

// SetWriteFailureForTest 注入临时文件写入函数（仅用于测试验证原子提交失败回滚）。
func (s *Store) SetWriteFailureForTest(fn func(string, []byte, os.FileMode) error) {
	s.mu.Lock()
	s.writeFile = fn
	s.mu.Unlock()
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

	raw, err := os.ReadFile(fp)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("store: read state: %w", err)
		}
		if pass := strings.TrimSpace(envAdminPassword); pass != "" {
			s.setAdminPasswordLocked(pass)
		}
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return s, nil
	}

	if err := json.Unmarshal(raw, &s.state); err != nil {
		return nil, fmt.Errorf("store: decode state.json: %w", err)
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
		_ = s.saveLocked()
	}
	if envAdminPassword != "" {
		s.setAdminPasswordLocked(strings.TrimSpace(envAdminPassword))
		_ = s.saveLocked()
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
	s.setAdminPasswordLocked(password)
	s.appendAuditLocked("admin.password.initialized", "", "")
	return s.saveLocked()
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
	s.state.LastRunVersion = ver
	return s.saveLocked()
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
	if strings.EqualFold(strings.TrimSpace(cfg.TunnelMode), "named") {
		cfg.TunnelMode = "named"
	} else {
		cfg.TunnelMode = "quick"
	}
	cfg.TunnelToken = strings.TrimSpace(cfg.TunnelToken)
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

func (s *Store) setAdminPasswordLocked(password string) {
	salt := randomHex(16)
	s.state.AdminPasswordSalt = salt
	s.state.AdminPasswordHash = hashSecret(salt, password)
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
	s.setAdminPasswordLocked(strings.TrimSpace(newPassword))
	s.appendAuditLocked("admin.password.changed", "", "")
	return s.saveLocked()
}

// Settings returns a copy of current gateway settings.
func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneSettings(s.state.Settings)
}

func stringSliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func stringMapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func settingsEqual(a, b Settings) bool {
	return a.Host == b.Host &&
		a.Port == b.Port &&
		a.OutboundProxy == b.OutboundProxy &&
		a.OAuthClientID == b.OAuthClientID &&
		a.OAuthClientSecret == b.OAuthClientSecret &&
		a.MaxConcurrent == b.MaxConcurrent &&
		a.MaxRequestImages == b.MaxRequestImages &&
		a.QueueWaitMs == b.QueueWaitMs &&
		a.QueueMaxPending == b.QueueMaxPending &&
		a.PostTextIdleGraceMs == b.PostTextIdleGraceMs &&
		a.DowngradeBackoffRetries == b.DowngradeBackoffRetries &&
		a.PrefixCacheEnabled == b.PrefixCacheEnabled &&
		a.NativeYoutubeEnabled == b.NativeYoutubeEnabled &&
		a.LogLevel == b.LogLevel &&
		stringSliceEqual(a.DisabledModels, b.DisabledModels) &&
		stringMapEqual(a.ModelAliases, b.ModelAliases) &&
		stringMapEqual(a.ModelEfforts, b.ModelEfforts) &&
		a.TunnelEnabled == b.TunnelEnabled &&
		a.TunnelMode == b.TunnelMode &&
		a.TunnelToken == b.TunnelToken &&
		a.TunnelAllowAdmin == b.TunnelAllowAdmin
}

// UpdateSettings validates, applies, and persists updated gateway settings.
// 若归一化后的配置与当前配置完全一致，则直接返回（不写盘、不追加 audit_log）。
func (s *Store) UpdateSettings(mut func(*Settings) error) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := cloneSettings(s.state.Settings)
	next := cloneSettings(s.state.Settings)
	if err := mut(&next); err != nil {
		return prev, err
	}
	normalizeSettings(&next)
	if settingsEqual(prev, next) {
		return prev, nil
	}
	cand := cloneState(s.state)
	cand.Settings = next
	appendAuditToState(&cand, "settings.updated", "", "")
	if err := s.commitLocked(&cand); err != nil {
		return prev, err
	}
	return cloneSettings(next), nil
}

// UpsertAccount inserts or updates a Google account record by subject or target ID.
func (s *Store) UpsertAccount(rec *AccountRecord) (*AccountRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)

	// Match existing by ID or Subject to preserve label/enabled state on reconnect.
	var existing *AccountRecord
	if rec.ID != "" {
		existing = s.state.Accounts[rec.ID]
	}
	if existing == nil && rec.Subject != "" {
		for _, acc := range s.state.Accounts {
			if acc.Subject == rec.Subject {
				existing = acc
				break
			}
		}
	}

	if existing != nil {
		existing.Email = rec.Email
		if rec.Subject != "" {
			existing.Subject = rec.Subject
		}
		if rec.Label != "" {
			existing.Label = rec.Label
		}
		if rec.AccessToken != "" {
			existing.AccessToken = rec.AccessToken
		}
		if rec.RefreshToken != "" {
			existing.RefreshToken = rec.RefreshToken
		}
		if rec.ExpiresAt > 0 {
			existing.ExpiresAt = rec.ExpiresAt
		}
		if rec.Subscription.Status == "ok" || (rec.Subscription.Status != "" && existing.Subscription.Status != "ok") {
			existing.Subscription = rec.Subscription
		}
		if rec.Terms.Status != "" {
			existing.Terms = rec.Terms
		}
		if rec.Quota.Status != "" {
			existing.Quota = rec.Quota
		}
		existing.LastErrorCode = ""
		existing.LastErrorModel = ""
		existing.LastErrorAt = 0
		existing.UpdatedAt = now
		s.appendAuditLocked("account.reconnected", existing.ID, existing.Email)
		if err := s.saveLocked(); err != nil {
			return nil, err
		}
		return cloneAccount(existing), nil
	}

	if rec.ID == "" {
		rec.ID = "acc_" + randomHex(6)
	}
	if rec.Label == "" {
		rec.Label = rec.Email
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	if rec.ModelStates == nil {
		rec.ModelStates = make(map[string]ModelVerification)
	}
	if rec.Subscription.Status == "" {
		if strings.TrimSpace(rec.Subscription.Tier) == "" {
			rec.Subscription = oauth.SubscriptionInfo{Source: "unknown", Status: "unqueried", Tier: "unknown"}
		} else {
			rec.Subscription.Status = "unqueried"
		}
	}
	if rec.Terms.Status == "" {
		rec.Terms = oauth.TermsInfo{Status: "unknown"}
	}
	if rec.Quota.Status == "" {
		rec.Quota = oauth.QuotaInfo{Source: "unknown", Provider: "robin-native", Status: "unqueried"}
	}
	copyRec := cloneAccount(rec)
	s.state.Accounts[copyRec.ID] = copyRec
	s.appendAuditLocked("account.added", copyRec.ID, copyRec.Email)
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return cloneAccount(copyRec), nil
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

// UpdateAccount atomically mutates an account record and persists state.
func (s *Store) UpdateAccount(id string, fn func(*AccountRecord) error) (*AccountRecord, error) {
	acc, _, err := s.UpdateAccountIfChanged(id, func(a *AccountRecord) (bool, error) {
		if err := fn(a); err != nil {
			return false, err
		}
		return true, nil
	})
	return acc, err
}

// UpdateAccountIfChanged 在 fn 返回 changed=true 时才原子落盘并更新内存状态；无变化时跳过磁盘写入。
func (s *Store) UpdateAccountIfChanged(id string, fn func(*AccountRecord) (bool, error)) (*AccountRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.state.Accounts[id]
	if !ok || cur == nil {
		return nil, false, errors.New("store: account not found")
	}
	candidateAcc := cloneAccount(cur)
	changed, err := fn(candidateAcc)
	if err != nil {
		return nil, false, err
	}
	if !changed {
		return cloneAccount(cur), false, nil
	}
	next := cloneState(s.state)
	candidateAcc.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	next.Accounts[id] = candidateAcc
	if err := s.commitLocked(&next); err != nil {
		return nil, false, err
	}
	return cloneAccount(candidateAcc), true, nil
}

// DeleteAccount removes an account from the store.
func (s *Store) DeleteAccount(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.state.Accounts[id]; !ok {
		return errors.New("store: account not found")
	}
	delete(s.state.Accounts, id)
	s.appendAuditLocked("account.deleted", id, "")
	return s.saveLocked()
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
			ID:             a.ID,
			Email:          a.Email,
			Label:          a.Label,
			Enabled:        a.Enabled,
			HasRefresh:     a.RefreshToken != "",
			ExpiresAt:      a.ExpiresAt,
			CreatedAt:      a.CreatedAt,
			UpdatedAt:      a.UpdatedAt,
			Subscription:   a.Subscription,
			Terms:          a.Terms,
			Quota:          a.Quota,
			ModelStates:    ms,
			LastErrorCode:  a.LastErrorCode,
			LastErrorAt:    a.LastErrorAt,
			NeedsReconnect: needsReconnect,
		})
	}
	return views
}

// CreateAPIKey mints a new client API key (`vk-...`) and returns the plaintext token once.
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
		Secret:    plain,
		Hash:      sha256Hex(plain),
		CreatedAt: time.Now().Format("2006-01-02 15:04:05"),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.APIKeys[rec.ID] = rec
	s.appendAuditLocked("apikey.created", rec.ID, rec.Name)
	if err := s.saveLocked(); err != nil {
		return nil, "", err
	}
	copyRec := *rec
	return &copyRec, plain, nil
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
			matchedID = rec.ID
			prevLastUsed = rec.LastUsedAt
			cp = *rec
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

// RevokeAPIKey marks an API key as revoked.
func (s *Store) RevokeAPIKey(id string) error {
	return s.UpdateAPIKey(id, nil, boolPtr(true))
}

// UpdateAPIKey updates an API key's label name and/or revoked (disabled) state.
func (s *Store) UpdateAPIKey(id string, name *string, revoked *bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.APIKeys[id]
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
			s.appendAuditLocked("apikey.disabled", id, rec.Name)
		} else {
			s.appendAuditLocked("apikey.enabled", id, rec.Name)
		}
	}
	return s.saveLocked()
}

// DeleteAPIKey permanently deletes an API key from the store.
func (s *Store) DeleteAPIKey(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.APIKeys[id]
	if !ok {
		return errors.New("store: api key not found")
	}
	name := rec.Name
	delete(s.state.APIKeys, id)
	s.appendAuditLocked("apikey.deleted", id, name)
	return s.saveLocked()
}

// RecordQuotaEvent appends a quota/tier change event to the persisted ring (max 50).
func (s *Store) RecordQuotaEvent(ev QuotaEvent) {
	if ev.At == "" {
		ev.At = time.Now().Format("2006-01-02 15:04:05")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.QuotaHistory = append(s.state.QuotaHistory, ev)
	if len(s.state.QuotaHistory) > 50 {
		s.state.QuotaHistory = s.state.QuotaHistory[len(s.state.QuotaHistory)-50:]
	}
	_ = s.saveLocked()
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
		cp.Hash = "" // never expose hash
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

func appendAuditToState(st *PersistedState, action, target, detail string) {
	st.AuditLog = append(st.AuditLog, AuditEvent{
		At:     time.Now().UTC().Format(time.RFC3339),
		Action: action,
		Target: target,
		Detail: detail,
	})
	if len(st.AuditLog) > 100 {
		st.AuditLog = st.AuditLog[len(st.AuditLog)-100:]
	}
}

func (s *Store) appendAuditLocked(action, target, detail string) {
	appendAuditToState(&s.state, action, target, detail)
}

func (s *Store) saveLocked() error {
	return s.saveStateLocked(&s.state)
}

// commitLocked 先将候选状态原子持久化到磁盘，成功后再提交至内存，避免落盘失败导致内存与磁盘状态分裂。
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
	tmp := s.filePath + ".tmp." + randomHex(8)
	writeFn := os.WriteFile
	if s.writeFile != nil {
		writeFn = s.writeFile
	}
	if err := writeFn(tmp, data, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: write temp file: %w", err)
	}
	if err := os.Rename(tmp, s.filePath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("store: atomic rename: %w", err)
	}
	return nil
}

func cloneState(src PersistedState) PersistedState {
	dst := src
	dst.Settings = cloneSettings(src.Settings)
	dst.Accounts = make(map[string]*AccountRecord, len(src.Accounts))
	for k, v := range src.Accounts {
		if v != nil {
			dst.Accounts[k] = cloneAccount(v)
		}
	}
	dst.APIKeys = make(map[string]*APIKeyRecord, len(src.APIKeys))
	for k, v := range src.APIKeys {
		if v != nil {
			cp := *v
			dst.APIKeys[k] = &cp
		}
	}
	if len(src.QuotaHistory) > 0 {
		dst.QuotaHistory = append([]QuotaEvent(nil), src.QuotaHistory...)
	}
	if len(src.AuditLog) > 0 {
		dst.AuditLog = append([]AuditEvent(nil), src.AuditLog...)
	}
	return dst
}

func cloneAccount(a *AccountRecord) *AccountRecord {
	cp := *a
	if a.ModelStates != nil {
		cp.ModelStates = make(map[string]ModelVerification, len(a.ModelStates))
		for k, v := range a.ModelStates {
			cp.ModelStates[k] = v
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
