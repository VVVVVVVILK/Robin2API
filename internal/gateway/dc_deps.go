package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/geminihistory"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/quota"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/usage"
)

// DCDependencies 承载 D+C 新模块的可选依赖。零值表示新功能全部关闭且不连线路由。
type DCDependencies struct {
	UsageRecorder *usage.Store
	UsageReader   usage.Reader
	Quota         *quota.Service
	QuotaStore    quota.Store
	Conversations *conversations.Service
	ConvRepo      conversations.Repository
	Protector     conversations.Protector
	UsageInitErr  error
	QuotaInitErr  error
	ConvInitErr   error
	// Now 为测试注入时钟；生产留空使用 time.Now。
	Now func() time.Time
}

type immediateSeenEntry struct {
	status string
	at     time.Time
}

// dCState 串联 v2 用量存储、额度服务、对话台账与后台调度。
type dCState struct {
	engine    *engine.Engine
	usage     *usage.Store
	reader    usage.Reader
	quota     *quota.Service
	quotaRead bool
	conv      *conversations.Service
	convRepo  conversations.Repository
	protector conversations.Protector
	now       func() time.Time

	convMu      sync.Mutex
	convHandler *conversations.Handler

	limiterOnce            sync.Once
	limiter                quota.QueryRateLimiter
	queryLimiterOverride   quota.QueryRateLimiter
	quotaAdminViewOverride func(ctx context.Context, service *quota.Service) (quota.AdminView, error)

	// 后台任务（默认不启动）。
	bgMu          sync.Mutex
	bgCancel      context.CancelFunc
	bgRunning     bool
	schedQuotaSig string
	schedCancel   context.CancelFunc
	schedRunning  bool
	schedConvSig  string

	schedStatusMu sync.RWMutex
	schedStatus   dcScheduleStatus

	// 旧即时清理与新台账共用去重状态。
	immediateMu   sync.Mutex
	immediateSeen map[string]immediateSeenEntry

	usageInitFailed bool
	quotaInitFailed bool
	convInitFailed  bool
}

type dcScheduleStatus struct {
	Enabled         bool   `json:"enabled"`
	Paused          bool   `json:"paused"`
	Running         bool   `json:"running"`
	IntervalMinutes int    `json:"interval_minutes"`
	MinIdleSeconds  int    `json:"min_idle_seconds"`
	LastRunAt       string `json:"last_run_at,omitempty"`
	Status          string `json:"status"`
	Reason          string `json:"reason,omitempty"`
	Candidates      int    `json:"candidates"`
	JobID           string `json:"job_id,omitempty"`
}

func newDCState(deps DCDependencies, eng *engine.Engine, now func() time.Time) *dCState {
	if now == nil {
		now = time.Now
	}
	st := &dCState{
		engine:        eng,
		usage:         deps.UsageRecorder,
		reader:        deps.UsageReader,
		quota:         deps.Quota,
		conv:          deps.Conversations,
		convRepo:      deps.ConvRepo,
		protector:     deps.Protector,
		now:           now,
		immediateSeen: make(map[string]immediateSeenEntry),
		usageInitFailed: deps.UsageInitErr != nil,
		quotaInitFailed: deps.QuotaInitErr != nil,
		convInitFailed:  deps.ConvInitErr != nil,
	}
	if st.reader == nil && st.usage != nil {
		st.reader = st.usage
	}
	// 对话服务始终由 Server.configureConversationService 统一构造（注入策略与回调），此处不提前构建。
	return st
}

// OnSettingsChanged 由设置更新入口在候选落盘并发布后调用，同步后台调度器。
func (s *Server) OnSettingsChanged(prev, next store.Settings) {
	s.dcSettingsChanged(prev, next)
}

// DefaultDCDataDir 按现有 state 文件路径推导 D+C 数据目录（与 store.DataDir 一致）。
func DefaultDCDataDir(st *store.Store) string {
	if st == nil {
		return ""
	}
	return filepath.Clean(st.DataDir())
}

// OpenDCUsageStore 打开 v2 用量存储；旧 usage.json 仅作只读迁移来源，由 usage.Store 保证不覆盖损坏/高版本文件。
func OpenDCUsageStore(dataDir string) (*usage.Store, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("gateway: empty data dir")
	}
	return usage.OpenV2(dataDir)
}

// ---------- 用量计量 ----------

// recordTurnUsageV2 在四类入口唯一最终成功点写入一条 v2 成功事件。
// 旧 Tracker 行为保持不变（由 recordTurnUsage 单独调用），v2 与旧视图解耦。
func (s *Server) recordTurnUsageV2(operation usage.Operation, req engine.TurnRequest, res *engine.TurnResult, startedAt time.Time, logicalID string) {
	if s == nil || res == nil || s.dc == nil || s.dc.usage == nil {
		return
	}
	if req.ForceAccountID != "" || req.OwnerID == "" || req.OwnerID == "admin_test" || strings.HasPrefix(req.Partition, "admin") {
		// 管理员定向测试等非业务入口不计成功用量。
		return
	}
	keyID := strings.TrimSpace(req.OwnerID)
	accountID := strings.TrimSpace(res.AccountID)
	model := strings.TrimSpace(res.Model)
	if keyID == "" || accountID == "" || model == "" {
		return
	}
	if startedAt.IsZero() {
		startedAt = s.nowFunc()
	}
	completedAt := s.nowFunc()
	if completedAt.Before(startedAt) {
		completedAt = startedAt
	}
	if logicalID == "" {
		logicalID = newLogicalRequestID()
	}
	protocol := protocolForOperation(operation)
	eventID := deriveUsageEventID(logicalID)
	inTok := int64(res.PromptTokens)
	outTok := int64(res.CompletionTokens)
	cached := int64(res.CachedTokens)
	if inTok < 0 {
		inTok = 0
	}
	if outTok < 0 {
		outTok = 0
	}
	if cached < 0 {
		cached = 0
	}
	if cached > inTok {
		cached = inTok
	}
	ev, err := usage.NewSuccessEvent(usage.SuccessInput{
		EventID:          eventID,
		LogicalRequestID: logicalID,
		KeyID:            keyID,
		AccountID:        accountID,
		Protocol:         protocol,
		Operation:        operation,
		Model:            model,
		StartedAt:        startedAt,
		CompletedAt:      completedAt,
		InputTokens:      inTok,
		OutputTokens:     outTok,
		CachedTokens:     cached,
		Estimated:        true,
		TokenSource:      "estimate",
	})
	if err != nil {
		s.logWarn("Usage", "v2 用量事件组装失败: %v", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.dc.usage.RecordSuccess(ctx, ev); err != nil {
		s.logWarn("Usage", "v2 用量事件写入失败（已标记健康状态）: logic=%s err=%v", logicalID, err)
	}
}

func protocolForOperation(op usage.Operation) usage.Protocol {
	switch op {
	case usage.OperationResponsesCreate:
		return usage.ProtocolResponses
	case usage.OperationMessagesCreate:
		return usage.ProtocolMessages
	case usage.OperationMCPAsk, usage.OperationMCPSearch:
		return usage.ProtocolMCP
	default:
		return usage.ProtocolChat
	}
}

func newLogicalRequestID() string {
	return "lr_" + randHex(16)
}

func deriveUsageEventID(logicalID string) string {
	sum := sha256.Sum256([]byte("robin2api-usage-event-v1\x00" + logicalID))
	return "ue_" + hex.EncodeToString(sum[:16])
}

func (s *Server) nowFunc() time.Time {
	if s != nil && s.dc != nil && s.dc.now != nil {
		return s.dc.now().UTC()
	}
	return time.Now().UTC()
}

// ---------- 业务认证适配 ----------

type dcBusinessAuth struct {
	s *Server
}

// dcScopeResolverAdapter 实现 quota.ScopeResolver：业务查询的个人范围只由认证阶段的绑定决定，不接受请求参数。
type dcScopeResolverAdapter struct{}

func (dcScopeResolverAdapter) ResolveAccounts(_ context.Context, keyID string) ([]quota.AccountRef, error) {
	_ = keyID
	return []quota.AccountRef{}, nil
}

// AuthenticateBusiness 仅接受 Bearer/x-api-key，并把服务端认证结果绑定为 Scope；绝不下发客户端自报范围。
func (a dcBusinessAuth) AuthenticateBusiness(ctx context.Context, r *http.Request) (quota.Scope, error) {
	if a.s == nil || a.s.Engine == nil || a.s.Engine.Store == nil {
		return quota.Scope{}, quota.ErrAPIKeyInvalid
	}
	token := bearerTokenFromRequest(r)
	if token == "" {
		return quota.Scope{}, quota.ErrAPIKeyInvalid
	}
	rec, ok := a.s.Engine.Store.AuthenticateAPIKey(token)
	if !ok || rec == nil {
		return quota.Scope{}, quota.ErrAPIKeyInvalid
	}
	cfg := a.s.Engine.Store.Settings()
	var scope quota.Scope
	if rec.IsReadOnly() {
		// 只读凭据：仅当显式启用且具备 usage:read 时才可查询服务端绑定的内部 Key。
		if !cfg.UsageReadOnlyCredentialsEnabled {
			return quota.Scope{}, quota.ErrAPIKeyInvalid
		}
		if !rec.HasScope(store.ScopeUsageRead) {
			return quota.Scope{}, quota.ErrScopeForbidden
		}
		boundKeyID := strings.TrimSpace(rec.UsageKeyID)
		if boundKeyID == "" {
			return quota.Scope{}, quota.ErrAPIKeyInvalid
		}
		scope = quota.Scope{
			KeyID:         boundKeyID,
			ReadOnly:      true,
			UsageRead:     true,
			SharedVisible: cfg.DCEnabled && cfg.UsageQueryEnabled && cfg.BusinessSharedPoolVisible,
		}
	} else {
		scope = quota.Scope{
			KeyID:         rec.ID,
			ReadOnly:      false,
			SharedVisible: cfg.DCEnabled && cfg.UsageQueryEnabled && cfg.BusinessSharedPoolVisible,
		}
	}
	return scope, nil
}

func bearerTokenFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if xKey := strings.TrimSpace(r.Header.Get("x-api-key")); xKey != "" {
		return xKey
	}
	return ""
}

// ---------- 管理认证适配 ----------

type dcAdminAuth struct {
	s *Server
}

// AuthorizeAdmin 复用现有管理会话与 CSRF 校验，不改变其语义。
func (a dcAdminAuth) AuthorizeAdmin(_ context.Context, r *http.Request, write bool) error {
	if a.s == nil {
		return quota.ErrConsoleAuthRequired
	}
	sess, ok := a.s.getSession(r)
	if !ok {
		return quota.ErrConsoleAuthRequired
	}
	if write {
		csrf := strings.TrimSpace(r.Header.Get("X-CSRF-Token"))
		if len(csrf) != len(sess.CSRFToken) || subtleCompare(csrf, sess.CSRFToken) != 1 {
			return quota.ErrCSRFMismatch
		}
	}
	return nil
}

func subtleCompare(a, b string) int {
	if len(a) != len(b) {
		return 0
	}
	var diff byte
	for i := 0; i < len(a); i++ {
		diff |= a[i] ^ b[i]
	}
	if diff == 0 {
		return 1
	}
	return 0
}

// ---------- 查询限流 ----------

type queryWindowLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	now     func() time.Time
	buckets map[string]*rateBucket
}

type rateBucket struct {
	start time.Time
	count int
}

func newQueryWindowLimiter(limit int, window time.Duration, now func() time.Time) *queryWindowLimiter {
	if limit <= 0 {
		limit = 120
	}
	if window <= 0 {
		window = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &queryWindowLimiter{limit: limit, window: window, now: now, buckets: make(map[string]*rateBucket)}
}

func (l *queryWindowLimiter) AllowQuery(_ context.Context, keyID string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.start) >= l.window {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[keyID]
	if b == nil || now.Sub(b.start) >= l.window {
		l.buckets[keyID] = &rateBucket{start: now, count: 1}
		return true, 0
	}
	if b.count >= l.limit {
		wait := b.start.Add(l.window).Sub(now)
		if wait < time.Second {
			wait = time.Second
		}
		return false, wait
	}
	b.count++
	return true, 0
}

// ---------- 用量 Reader 适配（C -> D） ----------

type dcUsageReader struct {
	reader usage.Reader
}

func (r dcUsageReader) Report(ctx context.Context, q quota.UsageQuery) (quota.UsageReport, error) {
	if r.reader == nil {
		return quota.UsageReport{}, errors.New("usage reader unavailable")
	}
	rep, err := r.reader.Report(ctx, usage.Query{Days: q.Days, CurrentKeyID: q.KeyID, Model: ""})
	if err != nil {
		return quota.UsageReport{}, err
	}
	out := quota.UsageReport{
		SchemaVersion: quota.SchemaVersion,
		Scope:         quota.ScopeCurrentKey,
		Days:          rep.Days,
		Timezone:      quota.UsageTimezone,
		Estimated:     rep.Estimated,
		TrackingSince: rep.TrackingSince,
		Totals: quota.UsageCounts{
			Requests:     rep.Totals.Requests,
			InputTokens:  rep.Totals.InputTokens,
			OutputTokens: rep.Totals.OutputTokens,
			CachedTokens: rep.Totals.CachedTokens,
			TotalTokens:  rep.Totals.TotalTokens,
		},
		ByModel: make([]quota.ModelUsage, 0, len(rep.ByModel)),
	}
	for _, m := range rep.ByModel {
		out.ByModel = append(out.ByModel, quota.ModelUsage{
			Model: m.Model, Requests: m.Requests, InputTokens: m.InputTokens,
			OutputTokens: m.OutputTokens, CachedTokens: m.CachedTokens,
			TotalTokens: m.TotalTokens, SharePercent: m.SharePercent,
		})
	}
	state := usage.HealthOK
	if rep.Persistence != nil && rep.Persistence.State != "" {
		state = rep.Persistence.State
	}
	out.Persistence = quota.UsagePersistence{State: state}
	return out, nil
}

func (r dcUsageReader) History(ctx context.Context, q quota.UsageQuery) (quota.UsageHistory, error) {
	if r.reader == nil {
		return quota.UsageHistory{}, errors.New("usage reader unavailable")
	}
	hist, err := r.reader.History(ctx, usage.Query{Days: q.Days, CurrentKeyID: q.KeyID})
	if err != nil {
		return quota.UsageHistory{}, err
	}
	out := quota.UsageHistory{
		SchemaVersion: quota.SchemaVersion,
		Scope:         quota.ScopeCurrentKey,
		Days:          hist.Days,
		Timezone:      quota.UsageTimezone,
		TrackingSince: hist.TrackingSince,
		Daily:         make([]quota.UsageDay, 0, len(hist.Daily)),
	}
	for _, d := range hist.Daily {
		out.Daily = append(out.Daily, quota.UsageDay{
			Date: d.Date, Status: d.Status, Requests: d.Requests, InputTokens: d.InputTokens,
			OutputTokens: d.OutputTokens, CachedTokens: d.CachedTokens, TotalTokens: d.TotalTokens,
		})
	}
	return out, nil
}

// ---------- 额度账户目录与 Provider ----------

type dcQuotaCatalog struct {
	s *Server
}

// Units are relative to the standard Gemini Apps limit. Never infer
// the Ultra multiplier from undocumented native tier integers.
func quotaWeight(a *store.AccountRecord) int {
	sub := a.Subscription
	if sub.Status != "ok" || sub.Source != "official" || sub.RPC != "GetUserStatus" {
		return 0
	}
	switch sub.ConfirmedTier() {
	case "free":
		return 1
	case "plus":
		return 2
	case "pro":
		return 4
	case "ultra":
		if a.UltraMultiplier == 5 || a.UltraMultiplier == 20 {
			return a.UltraMultiplier * 4
		}
	}
	return 0
}
func (c dcQuotaCatalog) EnabledAccounts(_ context.Context) ([]quota.AccountRef, error) {
	if c.s == nil || c.s.Engine == nil || c.s.Engine.Store == nil {
		return nil, errors.New("account catalog unavailable")
	}
	accs := c.s.Engine.Store.ListAccounts()
	out := make([]quota.AccountRef, 0, len(accs))
	for _, a := range accs {
		if a != nil && a.Enabled {
			out = append(out, quota.AccountRef{ID: a.ID, Weight: quotaWeight(a)})
		}
	}
	return out, nil
}

// dcQuotaScopeResolver 把认证 Key 映射到服务端绑定账号；未显式绑定时返回空集合（不放大为全池）。
type dcQuotaScopeResolver struct {
	s *Server
}

func (r dcQuotaScopeResolver) ResolveAccounts(_ context.Context, keyID string) ([]quota.AccountRef, error) {
	_ = keyID
	return []quota.AccountRef{}, nil
}

// dcQuotaProvider 仅调用只读 GetUsageInfo，不触发任何推理。字段语义不可靠时保持 unknown/null。
type dcQuotaProvider struct {
	s   *Server
	now func() time.Time
}

func (p dcQuotaProvider) Refresh(ctx context.Context, account quota.AccountRef) (quota.Snapshot, error) {
	if p.s == nil || p.s.Engine == nil || p.s.Engine.Store == nil || p.s.Engine.RPC == nil {
		return quota.Snapshot{}, errors.New("quota provider unavailable")
	}
	if _, ok := p.s.Engine.Store.GetAccount(account.ID); !ok {
		return quota.Snapshot{}, errors.New("account not found")
	}
	tok, err := p.s.Engine.EnsureValidAccessToken(ctx, account.ID)
	if err != nil {
		return quota.Snapshot{}, err
	}
	info, err := p.s.Engine.RPC.FetchUsageInfo(ctx, tok)
	if err != nil {
		return quota.Snapshot{}, err
	}
	if info.Status == "error" {
		return quota.Snapshot{}, errors.New("quota probe failed")
	}
	now := time.Now().UTC()
	if p.now != nil {
		now = p.now().UTC()
	}
	return buildQuotaSnapshotFromUsageInfo(info, now), nil
}

func usageWindowLabel(row oauth.UsageRow) string {
	label := strings.TrimSpace(row.Label)
	if row.GroupType != nil && *row.GroupType == 1 && label == "Current usage" {
		return "5h额度"
	}
	if row.GroupType != nil && *row.GroupType == 2 && label == "Weekly limit" {
		return "周额度"
	}
	return label
}

// Only the two observed native GxuPool rows have a known pctUsed direction.
// Never infer a full reset or absolute capacity from a display fraction.
func buildQuotaSnapshotFromUsageInfo(info oauth.QuotaInfo, now time.Time) quota.Snapshot {
	windows := make([]quota.Window, 0, len(info.UsageRows))
	counts := map[int]int{}
	for _, row := range info.UsageRows {
		if row.GroupType != nil {
			counts[*row.GroupType]++
		}
	}
	for i, row := range info.UsageRows {
		rawLabel := strings.TrimSpace(row.Label)
		label := usageWindowLabel(row)
		if label == "" {
			label = fmt.Sprintf("额度窗口 %d", i+1)
		}
		w := quota.Window{WindowID: fmt.Sprintf("win_row_%03d", i+1), Label: label, Kind: "unknown", Unit: "unknown", Source: quota.SourceProvider, Semantics: "unknown"}
		if info.Provider == "robin-native" && info.Source == "official" && info.Status == "ok" && row.GroupType != nil && counts[*row.GroupType] == 1 && row.RatioMode == "consumed_ratio" && row.ProviderPercent != nil {
			group := *row.GroupType
			used := *row.ProviderPercent
			if ((group == 1 && rawLabel == "Current usage") || (group == 2 && rawLabel == "Weekly limit")) && used >= 0 && used <= 100 {
				rem := math.Round((100-used)*10) / 10
				w.WindowID = fmt.Sprintf("gxu_%d", group)
				w.Kind = "gxu_usage"
				w.Unit = "percent"
				w.Semantics = "confirmed"
				w.RemainingPercent = &rem
				w.UsedPercent = &used
				if ts := strings.TrimSpace(row.ProviderTimestamp); ts != "" {
					if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
						utc := parsed.UTC()
						w.ResetAt = &utc
					}
				}
			}
		}
		windows = append(windows, w)
	}
	snap := quota.Snapshot{
		SchemaVersion: quota.SchemaVersion,
		Scope:         quota.ScopeAccount,
		AccountID:     "",
		Source:        quota.SourceProvider,
		AsOf:          nil,
		ObservedAt:    &now,
		LastAttemptAt: &now,
		LastSuccessAt: &now,
		Windows:       windows,
		Partial:       len(windows) == 0,
	}
	return snap
}

// ---------- 对话缓存保护适配（cache.PrefixCache -> conversations.Protector） ----------

type cacheCleanupProtector struct {
	s *Server
}

// Inspect 读取前缀缓存元数据（只读、不跨网络），合并活跃回合的 generating 标记。
func (p cacheCleanupProtector) Inspect(_ context.Context, accountID, conversationID string) (conversations.Protection, error) {
	out := conversations.Protection{}
	if p.s == nil || p.s.Engine == nil {
		return out, nil
	}
	// 生成中标记与缓存无关：即使关闭前缀缓存，正在生成的续聊会话也必须被保护。
	if p.s.dc != nil && p.s.dc.conv != nil && p.s.dc.conv.IsGenerating(accountID, conversationID) {
		out.Generating = true
	}
	if p.s.Engine.PrefixCache == nil {
		return out, nil
	}
	cp := p.s.Engine.PrefixCache.InspectCleanupProtection(accountID, conversationID)
	out.Leased = cp.Leased
	out.UsableCursor = cp.UsableCursor
	out.Committing = cp.Committing
	out.CleanupPending = cp.CleanupPending
	// AcquireCleanup 分配下一代许可，释放时必须使用实际代数。
	out.Generation = cp.Generation + 1
	return out, nil
}

func (p cacheCleanupProtector) Acquire(_ context.Context, permit conversations.Permit) (bool, error) {
	if p.s == nil || p.s.Engine == nil || p.s.Engine.PrefixCache == nil {
		return false, errors.New("prefix cache unavailable")
	}
	if p.s.dc != nil && p.s.dc.conv != nil && p.s.dc.conv.IsGenerating(permit.AccountID, permit.ConversationID) {
		return false, nil
	}
	held, ok := p.s.Engine.PrefixCache.AcquireCleanup(conversations.CacheCleanupPermit{
		AccountID:      permit.AccountID,
		ConversationID: permit.ConversationID,
		ListingVersion: permit.ListingVersion,
		Generation:     permit.Generation,
	})
	if !ok {
		return false, nil
	}
	if held.Generation != permit.Generation || (p.s.dc != nil && p.s.dc.conv != nil && p.s.dc.conv.IsGenerating(permit.AccountID, permit.ConversationID)) {
		p.s.Engine.PrefixCache.ReleaseCleanup(held, false)
		return false, nil
	}
	return true, nil
}

func (p cacheCleanupProtector) Confirm(_ context.Context, permit conversations.Permit) error {
	if p.s == nil || p.s.Engine == nil || p.s.Engine.PrefixCache == nil {
		return errors.New("prefix cache unavailable")
	}
	if !p.s.Engine.PrefixCache.ConfirmCleanup(conversations.CacheCleanupPermit{
		AccountID:      permit.AccountID,
		ConversationID: permit.ConversationID,
		ListingVersion: permit.ListingVersion,
		Generation:     permit.Generation,
	}) {
		return errors.New("cleanup permit not held")
	}
	return nil
}

func (p cacheCleanupProtector) Release(_ context.Context, permit conversations.Permit, keepProtected bool) error {
	if p.s == nil || p.s.Engine == nil || p.s.Engine.PrefixCache == nil {
		return errors.New("prefix cache unavailable")
	}
	ok := p.s.Engine.PrefixCache.ReleaseCleanup(conversations.CacheCleanupPermit{
		AccountID:      permit.AccountID,
		ConversationID: permit.ConversationID,
		ListingVersion: permit.ListingVersion,
		Generation:     permit.Generation,
	}, keepProtected)
	if !ok {
		return errors.New("cleanup permit not held")
	}
	return nil
}

// newCacheCleanupProtector 供构造时注入。
func newCacheCleanupProtector(s *Server) conversations.Protector {
	return cacheCleanupProtector{s: s}
}

// ---------- KnownConversationGateway 适配（仅受理不伪确认） ----------

type engineTokenProvider struct {
	eng *engine.Engine
}

func (t engineTokenProvider) AccessToken(ctx context.Context, accountID, expectedSubject string) (string, error) {
	if t.eng == nil || t.eng.Store == nil {
		return "", geminihistory.NewError(geminihistory.ErrPermission, "account store unavailable", 0)
	}
	acc, ok := t.eng.Store.GetAccount(accountID)
	if !ok || acc == nil {
		return "", geminihistory.NewError(geminihistory.ErrPermission, "account missing", 0)
	}
	if !acc.Enabled || expectedSubject == "" || acc.Subject != expectedSubject {
		return "", geminihistory.NewError(geminihistory.ErrIdentityMismatch, "subject mismatch", 0)
	}
	tok, err := t.eng.EnsureValidAccessToken(ctx, accountID)
	if err != nil {
		return "", geminihistory.NewError(geminihistory.ErrPermission, "token unavailable", 0)
	}
	current, ok := t.eng.Store.GetAccount(accountID)
	if !ok || current == nil || !current.Enabled || current.Subject != expectedSubject || current.AccessToken != tok {
		return "", geminihistory.NewError(geminihistory.ErrIdentityMismatch, "account changed", 0)
	}
	return tok, nil
}

func newKnownConversationGateway(s *Server) conversations.KnownConversationGateway {
	if s == nil || s.Engine == nil || s.Engine.RPC == nil {
		return nil
	}
	return &oauth.KnownConversationGateway{
		RPC:    s.Engine.RPC,
		Tokens: engineTokenProvider{eng: s.Engine},
	}
}
