package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/media"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/scheduler"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

// 流式收尾三档默认空闲宽限时长（可通过 Engine 实例字段覆写以便测试）。
const (
	// postCompleteGrace: 上游已返回 completed 或 CompletenessState=2 且已有正文时，若长连接未发 EOF，快速收尾。
	postCompleteGrace = 800 * time.Millisecond
	// postCompleteCursorWaitGrace: 开启前缀缓存但尚未收到 1014 会话游标时的稍长收尾宽限。
	postCompleteCursorWaitGrace = 2 * time.Second
	// postToolIdleGrace: 已解析出完整 tool_call 且不在未闭合工具围栏内时，避免继续空等。
	postToolIdleGrace = 6 * time.Second
	// postTextIdleGrace: 上游已输出自然收尾正文但既不发 completed 也不发 EOF 时的默认静默宽限（半句/未闭合块自动放大）。
	// 默认 30s 兼顾 SillyTavern 长剧情/段间停顿防误截断与挂死兜底，可在设置页按需下调。
	postTextIdleGrace = 30 * time.Second
	// defaultAccountStatePersistInterval: 账号模型验证时间与相同诊断错误码的落盘节流间隔，避免长工具链每轮全量重写 state.json。
	defaultAccountStatePersistInterval = 5 * time.Minute
	// defaultErrorPersistInterval: 相同错误码和模型的重复落盘节流间隔。
	defaultErrorPersistInterval = 1 * time.Minute
)

// ModelSpec 定义对外在 /v1/models 与 MCP 中暴露的模型元数据。
type ModelSpec struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	ModeCategory  int      `json:"mode_category"` // -1 表示自动路由模式
	MinTier       string   `json:"min_tier,omitempty"`
	ContextWindow int      `json:"context_window"`
	MaxTokens     int      `json:"max_tokens"`
	Reasoning     bool     `json:"reasoning"`
	Aliases       []string `json:"aliases,omitempty"`
}

func makeModelSpec(id, label string, mode int, minTier string, ctxWin, maxOut int, thinking bool, aliases ...string) ModelSpec {
	return ModelSpec{
		ID:            id,
		Name:          label,
		ModeCategory:  mode,
		MinTier:       minTier,
		ContextWindow: ctxWin,
		MaxTokens:     maxOut,
		Reasoning:     thinking,
		Aliases:       aliases,
	}
}

// ModelCatalog 定义 Robin2API 内置默认模型目录（作为远程 models.json 与本地缓存不可用时的兜底）。
var ModelCatalog = []ModelSpec{
	makeModelSpec("gemini-auto", "Gemini Auto", -1, "free", 128000, 8192, false),
	makeModelSpec("gemini-flash-lite", "Gemini Flash Lite", 6, "free", 128000, 8192, true),
	makeModelSpec("gemini-helium", "Gemini Helium", 1, "free", 512000, 16384, true, "gemini-hydrogen"),
	makeModelSpec("gemini-neon", "Gemini Neon", 3, "pro", 512000, 16384, true),
	makeModelSpec("gemini-carbon", "Gemini Carbon", 8, "ultra", 512000, 16384, true),
}

var modelSpecMap = func() map[string]ModelSpec {
	m := make(map[string]ModelSpec, len(ModelCatalog)*2)
	for _, s := range ModelCatalog {
		m[s.ID] = s
		for _, a := range s.Aliases {
			m[a] = s
		}
	}
	return m
}()

// CanonicalModel 去除可选 `models/` 前缀并在内置默认目录中查找受支持的模型定义（含兼容别名）。
func CanonicalModel(raw string) (ModelSpec, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "models/")
	spec, ok := modelSpecMap[s]
	return spec, ok
}

// ConfiguredEffortForModel 查询控制台为该模型（或其历史兼容别名）配置的思考档位。
func ConfiguredEffortForModel(spec ModelSpec, efforts map[string]string) string {
	if len(efforts) == 0 {
		return ""
	}
	if v := strings.TrimSpace(efforts[spec.ID]); v != "" {
		return v
	}
	for _, a := range spec.Aliases {
		if v := strings.TrimSpace(efforts[a]); v != "" {
			return v
		}
	}
	return ""
}

// DefaultUpstreamEffort 表示上游支持思考模型的默认思考强度标签。
const DefaultUpstreamEffort = "high"

// NormalizeEffortValue 将思考强度字符串归一化为规范标签（none | low | medium | high）。
// 非法值或空字符串返回 ("", false)。
func NormalizeEffortValue(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "off", "minimal", "0":
		return "none", true
	case "low", "1":
		return "low", true
	case "medium":
		return "medium", true
	case "high", "xhigh", "2":
		return "high", true
	default:
		return "", false
	}
}

// EffortToThinkingLevel 将规范或原始思考强度字符串映射为上游 thinking_level（0 / 1 / 2）。
func EffortToThinkingLevel(effort string) (int, bool) {
	norm, ok := NormalizeEffortValue(effort)
	if !ok {
		return 0, false
	}
	switch norm {
	case "none":
		return 0, true
	case "low":
		return 1, true
	case "medium", "high":
		return 2, true
	default:
		return 2, true
	}
}

// SplitModelEffortSuffix 解析模型名末尾的思考强度后缀（优先匹配 `@<effort>`，兼容 `-low/-medium/-high/-off/-none`）。
// 仅当末尾确实为合法思考档位时才剥离并返回规范档位；不合法后缀保持原模型名不变。
func SplitModelEffortSuffix(raw string) (string, string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	if idx := strings.LastIndexByte(s, '@'); idx > 0 && idx < len(s)-1 {
		base := strings.TrimSpace(s[:idx])
		if effort, ok := NormalizeEffortValue(s[idx+1:]); ok && base != "" {
			return base, effort
		}
		return s, ""
	}
	if idx := strings.LastIndexByte(s, '-'); idx > 0 && idx < len(s)-1 {
		tail := strings.ToLower(strings.TrimSpace(s[idx+1:]))
		switch tail {
		case "low", "medium", "high", "off", "none":
			base := strings.TrimSpace(s[:idx])
			if effort, ok := NormalizeEffortValue(tail); ok && base != "" {
				return base, effort
			}
		}
	}
	return s, ""
}

// ResolveThinkingLevel 将思考强度参数归一化到 0..2 档位。
func ResolveThinkingLevel(explicit *int, effort string) (int, error) {
	if explicit != nil {
		if *explicit == 3 {
			return 0, &TurnError{Code: "ROBIN_DEEP_THINK_UNSUPPORTED", Status: 422, Message: "asynchronous deep think (3) is unsupported"}
		}
		if *explicit < 0 || *explicit > 4 {
			return 0, &TurnError{Code: "ROBIN_THINK_LEVEL_INVALID", Status: 400, Message: "thinking_level must be 0..4"}
		}
		return *explicit, nil
	}
	if strings.TrimSpace(effort) != "" {
		if lvl, ok := EffortToThinkingLevel(effort); ok {
			return lvl, nil
		}
		// 兼容客户端传入的非标数值或 "auto"
		return 2, nil
	}
	return 2, nil
}

// ResolveEffectiveThinkingLevel 按四级优先级解析单次请求的最终思考档位：
// 1. 模型名 @<effort> / -<effort> 后缀（最高优先级）
// 2. 请求参数（thinking_level / reasoning_effort / reasoning.effort）
// 3. 控制台该模型下拉框配置（settings.ModelEfforts[spec.ID]）
// 4. 兜底默认（high / 2）
// 当 spec.Reasoning 为 false（如 gemini-auto）时，始终忽略全部思考档位并返回 0。
func ResolveEffectiveThinkingLevel(spec ModelSpec, suffixEffort string, reqExplicit *int, reqEffort string, configuredEffort string) (int, error) {
	if !spec.Reasoning {
		return 0, nil
	}
	// 无论优先级如何，显式传入异步 Deep Think（3）或非法越界 thinking_level 仍做参数拦截。
	if reqExplicit != nil {
		if *reqExplicit == 3 {
			return 0, &TurnError{Code: "ROBIN_DEEP_THINK_UNSUPPORTED", Status: 422, Message: "asynchronous deep think (3) is unsupported"}
		}
		if *reqExplicit < 0 || *reqExplicit > 4 {
			return 0, &TurnError{Code: "ROBIN_THINK_LEVEL_INVALID", Status: 400, Message: "thinking_level must be 0..4"}
		}
	}
	// 1. 模型名后缀（最高优先级）
	if strings.TrimSpace(suffixEffort) != "" {
		if lvl, ok := EffortToThinkingLevel(suffixEffort); ok {
			return lvl, nil
		}
	}
	// 2. 请求参数
	if reqExplicit != nil {
		return *reqExplicit, nil
	}
	if strings.TrimSpace(reqEffort) != "" {
		if lvl, ok := EffortToThinkingLevel(reqEffort); ok {
			return lvl, nil
		}
	}
	// 3. 控制台按模型独立配置
	if strings.TrimSpace(configuredEffort) != "" {
		if lvl, ok := EffortToThinkingLevel(configuredEffort); ok {
			return lvl, nil
		}
	}
	// 4. 兜底默认（high / 2）
	return 2, nil
}

// TurnError 封装引擎与上游调用的结构化错误及重试属性。
type TurnError struct {
	Code             string
	Status           int
	Message          string
	RetryAfter       int
	VerifiedEmpty    bool
	EmptyReason      string
	DowngradeCode    uint64
	ResponseStarted  bool
	PreconditionFail bool
}

// TurnRequest 表示引擎执行的内部标准回合请求。
type TurnRequest struct {
	OwnerID        string
	Partition      string // "chat" | "responses" | "mcp"
	SessionHint    string
	ForceAccountID string // 可选：强制仅使用指定账号且禁用跨号故障切换（如管理台单账号冒烟测试）
	Model          string
	ThinkingLevel  int
	Messages       []cache.ChatMessage
	SystemPrompt   string
	FullPrompt     string
	Images         []*media.ImageInput
	Policy         *toolproto.Policy
	ResponseFormat *toolproto.ResponseFormat
	StoreDisabled  bool
	NativeSearch   bool
	NativeYoutube  bool
	RawBodyBytes   int64
	// StreamSingleCallProse 允许在 SingleCall 模式下显式放行安全纯文本预览以降低首字延迟（默认关闭以保持整轮校验与重试语义）。
	StreamSingleCallProse bool
	OnTextDelta    func(delta string) error // 可选流式增量回调
	// MarkGenerating 从首个会话帧开始保护会话，尝试结束时释放。
	MarkGenerating         func(accountID, conversationID string) func()
	OnConversationObserved func(accountID, subject, conversationID string, cached, continued, success bool)
}

// TurnResult 保存单轮生成的最终输出与统计信息。
type TurnResult struct {
	Model                  string
	AccountID              string
	Text                   string
	ToolCalls              []toolproto.ParsedToolCall
	FinishReason           string // "stop" | "tool_calls"
	PromptTokens           int
	CachedTokens           int
	CompletionTokens       int
	PrefixCacheState       string // "hit" | "seed" | "miss" | "fallback" | "bypass"
	QueueWaitMs            int64
	ConversationID         string
	ThoughtBytes           int
	ThoughtsPresent        bool
	EffectiveThinkingLevel int
	Attribution            string
}

// Engine 负责编排账号凭据、HTTP/2 代理传输、前缀缓存、准入排队、图片上传与重试调度。
type Engine struct {
	Store             *store.Store
	Dialer            *proxy.Dialer
	Catalog           *ModelCatalogSyncer
	Pool              *scheduler.AccountPool
	Queue             *scheduler.AdmissionQueue
	PrefixCache       *cache.PrefixCache
	Uploader          *media.Uploader
	RPC               *oauth.RobinRPCClient
	HTTPClient        *http.Client
	RobinOrigin       string
	TokenURL          string        // 测试用令牌接口覆盖地址
	PostCompleteGrace time.Duration // 可选覆盖 postCompleteGrace（<=0 时使用默认 800ms / 缺游标 2s）
	PostToolIdleGrace time.Duration // 可选覆盖 postToolIdleGrace（<=0 时使用默认 6s）
	PostTextIdleGrace time.Duration // 可选覆盖 postTextIdleGrace（<=0 时读取 Settings 或默认 30s，半句/未闭合块自动放大）
	// AccountStatePersistInterval 控制相同验证状态/被动额度的落盘节流间隔（<=0 时使用默认 5m）。
	AccountStatePersistInterval time.Duration
	// ErrorPersistInterval 控制相同错误码的落盘节流间隔（<=0 时使用默认 1m）。
	ErrorPersistInterval time.Duration
	// OnPassiveQuota 在被动额度实质变更并落盘后通知额度服务刷新内存快照（可选）。
	OnPassiveQuota func(accountID string, pq *oauth.QuotaInfo)

	refreshMu    sync.Mutex
	refreshLocks map[string]*sync.Mutex
	deleteSem    chan struct{}
	// ImmediateCleanupSem 在调用方接管旧即时清理时继续限制后台清理并发。
	ImmediateCleanupSem chan struct{}
}

// New 构造并初始化核心调度引擎。
func New(st *store.Store, dialer *proxy.Dialer) *Engine {
	httpClient := dialer.NewHTTPClient(0, nil) // 超时由单次请求上下文控制
	dataDir := ""
	if st != nil {
		dataDir = st.DataDir()
	}
	cat := NewModelCatalogSyncer(dataDir, dialer, "")
	pool := scheduler.NewAccountPool(st)
	pool.SetMinTierFunc(cat.MinTierFor)
	q := scheduler.NewAdmissionQueue(pool, func() (int, int, int) {
		cfg := st.Settings()
		return cfg.MaxConcurrent, cfg.QueueWaitMs, cfg.QueueMaxPending
	})
	return &Engine{
		Store:               st,
		Dialer:              dialer,
		Catalog:             cat,
		Pool:                pool,
		Queue:               q,
		PrefixCache:         cache.NewPrefixCache(),
		Uploader:            &media.Uploader{Client: httpClient, Cache: media.NewBlobCache(2048, 15*time.Minute)},
		RPC:                 &oauth.RobinRPCClient{HTTPClient: httpClient},
		HTTPClient:          httpClient,
		RobinOrigin:         wire.RobinOrigin,
		refreshLocks:        make(map[string]*sync.Mutex),
		deleteSem:           make(chan struct{}, 8),
		ImmediateCleanupSem: make(chan struct{}, 8),
	}
}

// ActiveCatalog 返回当前活动模型目录（支持远程热更新）。
func (e *Engine) ActiveCatalog() []ModelSpec {
	if e != nil && e.Catalog != nil {
		return e.Catalog.List()
	}
	return cloneModelSpecs(ModelCatalog)
}

// CanonicalModel 在当前活动模型目录中查找模型定义（支持 models/ 前缀与目录内置 aliases）。
func (e *Engine) CanonicalModel(raw string) (ModelSpec, bool) {
	if e != nil && e.Catalog != nil {
		return e.Catalog.Lookup(raw)
	}
	return CanonicalModel(raw)
}

// Shutdown 关闭等待队列并断开活跃出站连接。
func (e *Engine) Shutdown() {
	e.Queue.Close()
	if e.Pool != nil {
		e.Pool.Close()
	}
	e.Dialer.CloseAll()
}

// EnsureValidAccessToken 返回指定账号的可用访问令牌，临期时通过单飞锁自动续期。
func (e *Engine) EnsureValidAccessToken(ctx context.Context, accountID string) (string, error) {
	acc, ok := e.Store.GetAccount(accountID)
	if !ok {
		return "", &TurnError{Code: "ROBIN_ACCOUNT_MISSING", Status: 404}
	}
	nowMs := time.Now().UnixMilli()
	if acc.AccessToken != "" && (acc.ExpiresAt == 0 || acc.ExpiresAt-nowMs > 90_000) {
		return acc.AccessToken, nil
	}
	if acc.RefreshToken == "" {
		return "", &TurnError{Code: "ROBIN_AUTH_EXPIRED", Status: 401, Message: "refresh token missing"}
	}

	e.refreshMu.Lock()
	lk, ok := e.refreshLocks[accountID]
	if !ok {
		lk = &sync.Mutex{}
		e.refreshLocks[accountID] = lk
	}
	e.refreshMu.Unlock()

	lk.Lock()
	defer lk.Unlock()

	// 获取单账号锁后二次检查令牌有效期。
	acc, ok = e.Store.GetAccount(accountID)
	if !ok {
		return "", &TurnError{Code: "ROBIN_ACCOUNT_MISSING", Status: 404}
	}
	if acc.AccessToken != "" && (acc.ExpiresAt == 0 || acc.ExpiresAt-time.Now().UnixMilli() > 90_000) {
		return acc.AccessToken, nil
	}

	stCfg := e.Store.Settings()
	toks, err := oauth.RefreshAccessToken(ctx, oauth.Config{
		ClientID:       stCfg.OAuthClientID,
		ClientSecret:   stCfg.OAuthClientSecret,
		NativeLoopback: true,
		TokenURL:       e.TokenURL,
		HTTPClient:     e.HTTPClient,
	}, acc.RefreshToken)
	if err != nil {
		code := "ROBIN_TOKEN_RENEW_FAIL"
		var fe *oauth.FlowError
		if errors.As(err, &fe) && fe.Code == "invalid_grant" {
			code = "ROBIN_AUTH_EXPIRED"
		}
		_, _ = e.Store.UpdateAccount(accountID, func(a *store.AccountRecord) error {
			a.LastErrorCode = code
			a.LastErrorAt = time.Now().UnixMilli()
			return nil
		})
		return "", &TurnError{Code: code, Status: 401, Message: err.Error()}
	}
	if _, err := e.Store.UpdateAccount(accountID, func(a *store.AccountRecord) error {
		a.AccessToken = toks.AccessToken
		if toks.RefreshToken != "" {
			a.RefreshToken = toks.RefreshToken
		}
		a.ExpiresAt = toks.ExpiresAt
		a.LastErrorCode = ""
		return nil
	}); err != nil {
		return "", &TurnError{
			Code:    "ROBIN_STORAGE_FAIL",
			Status:  http.StatusInternalServerError,
			Message: "刷新凭据已获取但保存失败，请检查数据目录后重试：" + err.Error(),
		}
	}
	return toks.AccessToken, nil
}

// CheckModelEligibility 检查当前账号池是否至少存在一个具备目标模型调用资格的启用账号。
// 当账号池存在启用账号但无满足套餐要求的账号时，返回清晰的 403 中文错误，避免盲目发往上游。
func (e *Engine) CheckModelEligibility(model string) *TurnError {
	if e.Pool.HasEligibleAccount(model) {
		return nil
	}
	hasEnabled := false
	for _, acc := range e.Store.ListAccounts() {
		if acc != nil && acc.Enabled && (acc.AccessToken != "" || acc.RefreshToken != "") {
			hasEnabled = true
			break
		}
	}
	if !hasEnabled {
		return &TurnError{
			Code:    "ROBIN_POOL_EMPTY",
			Status:  503,
			Message: "当前账号池暂无可用账号，请先在控制台添加并启用 Google 账号",
		}
	}
	minTier := "free"
	if e != nil && e.Catalog != nil {
		minTier = e.Catalog.MinTierFor(model)
	}
	switch minTier {
	case "ultra":
		return &TurnError{
			Code:    "ROBIN_MODEL_TIER_REQUIRED",
			Status:  403,
			Message: fmt.Sprintf("当前账号池无 Ultra 资格账号，无法调用 %s", model),
		}
	case "pro":
		return &TurnError{
			Code:    "ROBIN_MODEL_TIER_REQUIRED",
			Status:  403,
			Message: fmt.Sprintf("当前账号池无 Pro / Ultra 资格账号，无法调用 %s", model),
		}
	case "plus":
		return &TurnError{
			Code:    "ROBIN_MODEL_TIER_REQUIRED",
			Status:  403,
			Message: fmt.Sprintf("当前账号池无 Plus / Pro / Ultra 资格账号，无法调用 %s", model),
		}
	default:
		return &TurnError{
			Code:    "ROBIN_MODEL_TIER_REQUIRED",
			Status:  403,
			Message: fmt.Sprintf("当前账号池无可用资格账号，无法调用 %s", model),
		}
	}
}

// ExecuteTurn 执行完整一轮对话请求，包含准入排队、会话粘滞、前缀缓存、瞬时降级退避、空响应重试与多账号故障切换。
func (e *Engine) ExecuteTurn(ctx context.Context, req TurnRequest) (*TurnResult, error) {
	spec, ok := e.CanonicalModel(req.Model)
	if !ok {
		return nil, &TurnError{Code: "ROBIN_MODEL_UNSUPPORTED", Status: 400, Message: "unsupported model: " + req.Model}
	}
	req.Model = spec.ID
	if !spec.Reasoning {
		// gemini-auto 始终禁用思考档位（上游省略字段 47/48，走 smartModelSelection）。
		req.ThinkingLevel = 0
	}
	if eligErr := e.CheckModelEligibility(req.Model); eligErr != nil {
		return nil, eligErr
	}

	// 占用账号槽位前先拉取远程图片，避免慢下载阻塞并发配额。
	if len(req.Images) > 0 {
		if err := media.DownloadRemoteImages(ctx, req.Images, 30*time.Second); err != nil {
			return nil, &TurnError{Code: "ROBIN_MEDIA_FETCH_FAIL", Status: 400, Message: err.Error()}
		}
	}

	settings := e.Store.Settings()
	prefixEnabled := settings.PrefixCacheEnabled
	var plan cache.ContinuationPlan
	if prefixEnabled {
		plan = cache.BuildPlan(cache.PlanInput{
			Model:         req.Model,
			ThinkingLevel: req.ThinkingLevel,
			Messages:      req.Messages,
			Policy:        req.Policy,
			StoreDisabled: req.StoreDisabled,
			HasImages:     len(req.Images) > 0,
			HasStructured: req.ResponseFormat != nil,
			NativeSearch:  req.NativeSearch,
			NativeYoutube: req.NativeYoutube,
			FullPromptLen: len(req.FullPrompt),
		})
		if !plan.Eligible {
			e.PrefixCache.RecordBypass()
		}
	}

	if len(req.FullPrompt) > cache.MaxPromptBytes && (!plan.CanHit || len(req.FullPrompt) > 2*cache.MaxPromptBytes) {
		return nil, promptOverflow(len(req.FullPrompt))
	}
	var activeRes *scheduler.Reservation
	var queueWaitMs int64
	if req.ForceAccountID != "" {
		targetAcc, exists := e.Store.GetAccount(req.ForceAccountID)
		if !exists || targetAcc == nil {
			return nil, &TurnError{Code: "ROBIN_ACCOUNT_MISSING", Status: 404, Message: "指定的 Google 账号不存在"}
		}
		if !e.Pool.ModelRoutingAllowed(targetAcc, req.Model) {
			return nil, &TurnError{Code: "ROBIN_MODEL_TIER_REQUIRED", Status: 403, Message: fmt.Sprintf("指定账号不满足 %s 调用条件或已禁用", req.Model)}
		}
		forcedRes := e.Pool.TryReserveAccount(req.Model, req.ForceAccountID)
		if forcedRes == nil {
			return nil, &TurnError{Code: "ROBIN_POOL_BUSY", Status: 429, Message: "指定账号当前繁忙或处于冷却中，请稍后重试"}
		}
		activeRes = forcedRes
		defer func() {
			if activeRes != nil {
				activeRes.Release()
			}
		}()
	} else {
		preferredAcc := ""
		if prefixEnabled && plan.CanHit {
			preferredAcc = e.PrefixCache.LookupAccount(req.OwnerID, req.Partition, plan.PrefixHash)
		}
		if preferredAcc == "" {
			preferredAcc = e.Pool.StickyAccount(req.OwnerID, req.SessionHint)
		}

		grant, err := e.Queue.Acquire(ctx, req.Model, preferredAcc, req.RawBodyBytes)
		if err != nil {
			if qe, ok := scheduler.IsQueueError(err); ok {
				return nil, &TurnError{Code: qe.Code, Status: qe.Status, RetryAfter: qe.RetryAfter}
			}
			return nil, &TurnError{Code: "ROBIN_POOL_BUSY", Status: 429, Message: err.Error()}
		}
		defer grant.Release()
		queueWaitMs = grant.QueueWaitMs
		activeRes = grant.Reservation
		defer func() {
			if activeRes != nil && activeRes != grant.Reservation {
				activeRes.Release()
			}
		}()
	}

	// 主执行循环：支持前缀缓存回退、工具格式自动修复、空响应重试、切号容错与短时退避。
	initialRes := activeRes

	triedAccounts := map[string]bool{activeRes.Account.ID: true}
	emptyRetries := 0
	toolRecoveryRetries := 0
	const maxToolRecoveryRetries = 1
	baseFullPrompt := req.FullPrompt
	forceFullReplay := false
	downgradeBackoffs := 0
	maxBackoffs := settings.DowngradeBackoffRetries

	for {
		acc := activeRes.Account
		var lease *cache.Lease
		prefixState := "bypass"
		if prefixEnabled && plan.Eligible && !forceFullReplay {
			prefixState = "miss"
			if plan.CanHit {
				lease = e.PrefixCache.AcquireLease(req.OwnerID, req.Partition, plan.PrefixHash, map[string]bool{acc.ID: true})
				if lease != nil {
					prefixState = "hit"
				}
			}
		}

		seedGuard := e.PrefixCache.CaptureGuard(req.OwnerID, acc.ID)
		res, turnErr := e.runSingleAttempt(ctx, req, spec, acc, plan, lease, prefixState, seedGuard, queueWaitMs)
		if turnErr == nil {
			if req.SessionHint != "" && req.ForceAccountID == "" {
				e.Pool.BindSticky(req.OwnerID, req.SessionHint, acc.ID)
			}
			return res, nil
		}

		// 若命中的前缀缓存租约在输出任何内容前失败，作废游标并就地回退为全量回放。
		canPrefixFallback := turnErr.Code == "ROBIN_CACHE_REPLAY_NEEDED" || turnErr.Code == "ROBIN_EMPTY_REPLY" || turnErr.Code == "ROBIN_UPSTREAM_FRAME_BAD" || isRecoverableToolError(turnErr.Code)
		if lease != nil && !turnErr.ResponseStarted && canPrefixFallback {
			lease.Invalidate()
			e.PrefixCache.RecordFallback()
			res2, err2 := e.runSingleAttempt(ctx, req, spec, acc, plan, nil, "fallback", seedGuard, queueWaitMs)
			if err2 == nil {
				if req.SessionHint != "" && req.ForceAccountID == "" {
					e.Pool.BindSticky(req.OwnerID, req.SessionHint, acc.ID)
				}
				return res2, nil
			}
			turnErr = err2
		} else if lease != nil {
			lease.Invalidate()
		}

		if turnErr.ResponseStarted || ctx.Err() != nil || turnErr.Code == "ROBIN_PROMPT_OVERFLOW" {
			return nil, turnErr
		}

		// 流式输出尚未开始前，对缺失或畸形的 tool_call 自动追加纠偏提示重试一次。
		if (isRecoverableToolError(turnErr.Code) || turnErr.Code == "ROBIN_PARALLEL_TOOL_CALLS_DISABLED") && req.Policy != nil && req.Policy.Enabled && toolRecoveryRetries < maxToolRecoveryRetries {
			toolRecoveryRetries++
			forceFullReplay = true
			req.FullPrompt = baseFullPrompt + toolproto.BuildToolRecoveryInstruction(req.Policy, turnErr.Code, turnErr.Message)
			continue
		}

		// 前置条件错误只报告给调用方；普通推理绝不代替管理员确认服务条款。

		// 仅记录最近诊断错误码（严禁写入 ModelStates="rejected" 永久锁死或隐藏模型）。
		e.persistAccountErrorThrottled(acc.ID, turnErr.Code, req.Model)
		if turnErr.Code == "ROBIN_QUOTA_DEPLETED" {
			e.Pool.MarkQuotaCooldownForAccount(acc, req.Model)
		}

		// 经验证的空响应允许自动重试一次（非指定账号时优先切换其他可用账号）。
		if turnErr.VerifiedEmpty && emptyRetries < 1 {
			emptyRetries++
			if req.ForceAccountID == "" {
				if alt := e.Pool.TryReserve(req.Model, "", triedAccounts); alt != nil {
					if activeRes != initialRes {
						activeRes.Release()
					}
					activeRes = alt
					triedAccounts[alt.Account.ID] = true
				}
			}
			continue
		}

		// 遇到限流、上游瞬时故障或前置条件不满足时尝试切换到池内其他账号。
		canFailover := turnErr.Code != "ROBIN_PARALLEL_TOOL_CALLS_DISABLED" && req.ForceAccountID == "" && (turnErr.Status == 429 || turnErr.Status == 503 || turnErr.Status == 502 || turnErr.Status == 504 || turnErr.PreconditionFail)
		if canFailover {
			if alt := e.Pool.TryReserve(req.Model, "", triedAccounts); alt != nil {
				if activeRes != initialRes {
					activeRes.Release()
				}
				activeRes = alt
				triedAccounts[alt.Account.ID] = true
				continue
			}
		}

		// 无其他可用账号时，仅对瞬时额度紧张（DowngradeCode=8）执行短抖动退避；硬额度耗尽不在同账号重试。
		if turnErr.Code == "ROBIN_QUOTA_TRANSIENT" && downgradeBackoffs < maxBackoffs {
			delay := scheduler.ComputeDowngradeBackoffDelay(downgradeBackoffs)
			downgradeBackoffs++
			e.Pool.SetModelPacing(acc.ID, req.Model, delay)
			select {
			case <-time.After(delay):
				continue
			case <-ctx.Done():
				return nil, &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499}
			}
		}

		return nil, turnErr
	}
}

func (e *Engine) runSingleAttempt(
	ctx context.Context,
	req TurnRequest,
	spec ModelSpec,
	acc *store.AccountRecord,
	plan cache.ContinuationPlan,
	lease *cache.Lease,
	prefixState string,
	seedGuard cache.Guard,
	queueWaitMs int64,
) (*TurnResult, *TurnError) {
	// Never send an oversized replay, including on lease invalidation or retry.
	if len(req.FullPrompt) > cache.MaxPromptBytes && (lease == nil || plan.DeltaPrompt == "" || len(plan.DeltaPrompt) > cache.MaxPromptBytes) {
		return nil, promptOverflow(len(req.FullPrompt))
	}
	token, err := e.EnsureValidAccessToken(ctx, acc.ID)
	if err != nil {
		if te, ok := err.(*TurnError); ok {
			return nil, te
		}
		return nil, &TurnError{Code: "ROBIN_TOKEN_RENEW_FAIL", Status: 502, Message: err.Error()}
	}

	var blobRefs []wire.ImageBlobRef
	if len(req.Images) > 0 {
		tokSum := sha256.Sum256([]byte(token))
		scope := acc.ID + ":" + hex.EncodeToString(tokSum[:8])
		refs, err := e.Uploader.UploadBatch(ctx, scope, token, req.Images)
		if err != nil {
			return nil, &TurnError{Code: "ROBIN_MEDIA_UPLOAD_FAIL", Status: 502, Message: err.Error()}
		}
		blobRefs = refs
	}

	promptText := req.FullPrompt
	sysText := req.SystemPrompt
	var contBytes []byte
	expectedConvID := ""
	if lease != nil && plan.DeltaPrompt != "" {
		promptText = plan.DeltaPrompt
		sysText = "" // 系统指令已保存在续聊游标对应的上游会话中
		contBytes = lease.ContBytes
		expectedConvID = lease.ConvID
	}

	var modePtr, thinkPtr *uint64
	smartSelect := false
	if spec.ModeCategory >= 0 {
		m := uint64(spec.ModeCategory)
		t := uint64(req.ThinkingLevel)
		modePtr = &m
		thinkPtr = &t
	} else {
		smartSelect = true
	}

	// Google 上游将 TemporaryChat (f31=1) 强锁为 mode 6 (Flash-Lite + thinking=1)，
	// 默认以普通对话发起请求（省略字段 31），回合结束后对非续聊会话异步调用 DeleteConversation 清理。
	tempChat := false
	wireBody, err := wire.BuildTurnWire(wire.TurnOptions{
		UserText:            promptText,
		SystemText:          sysText,
		Images:              blobRefs,
		ModeCategory:        modePtr,
		ThinkingLevel:       thinkPtr,
		SmartModelSelection: smartSelect,
		TemporaryChat:       tempChat,
		AllowNativeTools:    req.NativeSearch || req.NativeYoutube,
		Continuation:        contBytes,
	})
	if err != nil {
		return nil, &TurnError{Code: "ROBIN_PROMPT_OVERFLOW", Status: 413, Message: err.Error()}
	}

	turnCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	origin := e.RobinOrigin
	if origin == "" {
		origin = wire.RobinOrigin
	}
	httpReq, err := http.NewRequestWithContext(turnCtx, http.MethodPost, strings.TrimRight(origin, "/")+wire.RPCProcessQuery, bytes.NewReader(wireBody))
	if err != nil {
		return nil, &TurnError{Code: "ROBIN_UPSTREAM_DIAL_FAIL", Status: 502, Message: "网络/代理不可达，请检查梯子或代理配置：" + err.Error()}
	}
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/grpc")
	httpReq.Header.Set("TE", "trailers")
	httpReq.Header.Set("Grpc-Timeout", "600000m")
	httpReq.Header.Set("User-Agent", wire.UserAgent)

	resp, err := e.HTTPClient.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499}
		}
		return nil, &TurnError{Code: "ROBIN_UPSTREAM_DIAL_FAIL", Status: 502, Message: "网络/代理不可达，请检查梯子或代理连接：" + err.Error()}
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &TurnError{Code: "ROBIN_QUOTA_DEPLETED", Status: 429, Message: "上游额度暂时耗尽，请稍后重试或切换账号"}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, &TurnError{Code: "ROBIN_AUTH_EXPIRED", Status: http.StatusUnauthorized, Message: "账号登录凭据已失效，请在「账号管理」重新登录授权"}
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, &TurnError{Code: "ROBIN_UPSTREAM_FORBIDDEN", Status: http.StatusForbidden, Message: classifyForbiddenMessage(extractGRPCMessage(resp))}
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return nil, &TurnError{Code: "ROBIN_UPSTREAM_DOWN", Status: 503, Message: "上游服务暂时不可用，请稍后重试"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &TurnError{Code: "ROBIN_UPSTREAM_HTTP_ERR", Status: 502, Message: fmt.Sprintf("上游返回异常 HTTP %d", resp.StatusCode)}
	}

	splitter := toolproto.NewSplitter(req.Policy, nil)
	decoder := wire.NewStreamFrameDecoder(wire.MaxMessageBytes)

	var (
		rawTextSeen     string
		emittedTextLen  int
		committedText   strings.Builder
		toolCalls       []toolproto.ParsedToolCall
		responseStarted bool
		lastConvID      string
		lastContHandle  *wire.ContinuationHandle
		observedMode    *uint64
		observedAttr    string
		modelCompleted  bool
		lastShape       wire.OutputShape
		maxThoughtBytes int
		sawThoughts     bool
		lastDowngrade   *uint64
		lastFallback    *uint64
		verifiedModel   bool
		passiveQuota    *oauth.QuotaInfo
	)

	var releaseGeneration func()
	var observed, completed, retained, conflicting bool
	track := func(id string) {
		if id == "" {
			return
		}
		if (expectedConvID != "" && expectedConvID != id) || (lastConvID != "" && lastConvID != id) {
			conflicting = true
			return
		}
		if !observed {
			observed = true
			if req.MarkGenerating != nil {
				releaseGeneration = req.MarkGenerating(acc.ID, id)
			}
		}
	}
	defer func() {
		if releaseGeneration != nil {
			releaseGeneration()
		}
		if observed && !conflicting && lastConvID != "" && req.OnConversationObserved != nil {
			req.OnConversationObserved(acc.ID, acc.Subject, lastConvID, retained, lease != nil, completed)
		}
	}()
	mustEmitToolCall := req.Policy != nil && req.Policy.RequiresToolCall()
	emitStreamPreview := func() *TurnError {
		if req.OnTextDelta == nil || req.ResponseFormat != nil || mustEmitToolCall {
			return nil
		}
		if req.Policy != nil && req.Policy.Enabled && req.Policy.SingleCall && !req.StreamSingleCallProse {
			return nil
		}
		// 命中续聊游标时需待确认会话 ID 一致后再向客户端放行流式字节。
		if expectedConvID != "" && lastConvID != expectedConvID {
			return nil
		}
		visibleNow := committedText.String() + splitter.Preview()
		if len(visibleNow) > emittedTextLen {
			delta := visibleNow[emittedTextLen:]
			if err := req.OnTextDelta(delta); err != nil {
				return &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499, ResponseStarted: responseStarted}
			}
			emittedTextLen = len(visibleNow)
			responseStarted = true
		}
		return nil
	}

	type readChunk struct {
		data []byte
		err  error
	}
	readCh := make(chan readChunk, 8)
	go func() {
		defer close(readCh)
		buf := make([]byte, 32*1024)
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case readCh <- readChunk{data: cp}:
				case <-turnCtx.Done():
					return
				}
			}
			if rErr != nil {
				select {
				case readCh <- readChunk{err: rErr}:
				case <-turnCtx.Done():
				}
				return
			}
		}
	}()

	completeGrace := postCompleteGrace
	if e.PostCompleteGrace > 0 {
		completeGrace = e.PostCompleteGrace
	}
	toolIdleGrace := postToolIdleGrace
	if e.PostToolIdleGrace > 0 {
		toolIdleGrace = e.PostToolIdleGrace
	}
	textIdleGrace := postTextIdleGrace
	capTextIdleForProd := true
	if e.PostTextIdleGrace > 0 {
		textIdleGrace = e.PostTextIdleGrace
		capTextIdleForProd = false
	} else if cfgMs := e.Store.Settings().PostTextIdleGraceMs; cfgMs > 0 {
		textIdleGrace = time.Duration(cfgMs) * time.Millisecond
	}

	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	resetIdleTimer := func() {
		if idleTimer != nil {
			idleTimer.Stop()
			idleTimer = nil
			idleCh = nil
		}
		// 若末尾已出现闭合 ``` 围栏仅缺尾部换行，视同工具块已闭合，避免无 EOF 时死等 10 分钟。
		pendingClose := splitter.HasPendingClosingFence()
		inOpenToolFence := splitter.InToolFence() && !pendingClose
		hasClosedTool := len(toolCalls) > 0 || pendingClose
		var d time.Duration
		if modelCompleted && strings.TrimSpace(rawTextSeen) != "" && !inOpenToolFence {
			d = completeGrace
			if e.PostCompleteGrace <= 0 && e.Store.Settings().PrefixCacheEnabled && plan.Eligible && lastContHandle == nil {
				d = postCompleteCursorWaitGrace
			}
		} else if hasClosedTool && !inOpenToolFence {
			d = toolIdleGrace
		} else if strings.TrimSpace(rawTextSeen) != "" && !inOpenToolFence {
			tier := classifyTextIdleTier(rawTextSeen, req.ResponseFormat, mustEmitToolCall, hasClosedTool)
			d = textIdleDurationForTier(textIdleGrace, tier, capTextIdleForProd)
		}
		if d > 0 {
			idleTimer = time.NewTimer(d)
			idleCh = idleTimer.C
		}
	}
	defer func() {
		if idleTimer != nil {
			idleTimer.Stop()
		}
	}()

	earlyStop := false
	idleCut := false
readLoop:
	for {
		var chunk readChunk
		var ok bool
		select {
		case chunk, ok = <-readCh:
			if !ok {
				break readLoop
			}
		case <-idleCh:
			// 上游已返回 completed、已生成完整 tool_call 或正文静默超时但长连接未发 EOF，主动干净收尾避免卡死。
			earlyStop = true
			idleCut = true
			cancel()
			break readLoop
		case <-turnCtx.Done():
			if ctx.Err() != nil {
				return nil, &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499, ResponseStarted: responseStarted}
			}
			return nil, &TurnError{Code: "ROBIN_TURN_TIMEOUT", Status: 504, ResponseStarted: responseStarted}
		}

		if len(chunk.data) > 0 {
			prevText := rawTextSeen
			prevToolCount := len(toolCalls)
			prevCompleted := modelCompleted
			prevHadCont := lastContHandle != nil
			prevThoughtBytes := maxThoughtBytes
			prevPendingClose := splitter.HasPendingClosingFence()
			prevInOpenToolFence := splitter.InToolFence() && !prevPendingClose

			frames, err := decoder.Feed(chunk.data)
			if err != nil {
				return nil, &TurnError{Code: "ROBIN_FRAME_CORRUPT", Status: 502, ResponseStarted: responseStarted}
			}
			for _, fBytes := range frames {
				if ch, err := wire.DecodeContinuationFrame(fBytes); err == nil && ch != nil {
					track(ch.ConversationID)
					lastContHandle = ch
					if lastConvID == "" {
						lastConvID = ch.ConversationID
					}
				}
				gf, err := wire.DecodeGenerateFrame(fBytes)
				if err != nil {
					return nil, &TurnError{Code: "ROBIN_UPSTREAM_FRAME_BAD", Status: 502, ResponseStarted: responseStarted}
				}
				if gf == nil {
					continue
				}
				if gf.ConversationID != "" {
					if expectedConvID != "" && gf.ConversationID != expectedConvID && !responseStarted {
						return nil, &TurnError{Code: "ROBIN_CACHE_REPLAY_NEEDED", Status: 502}
					}
					track(gf.ConversationID)
					lastConvID = gf.ConversationID
				}
				if gf.ResolvedModeCategory != nil {
					v := *gf.ResolvedModeCategory
					observedMode = &v
				}
				if gf.Attribution != "" {
					observedAttr = gf.Attribution
				}
				if gf.DowngradeCode != nil && *gf.DowngradeCode != 0 {
					v := *gf.DowngradeCode
					lastDowngrade = &v
				}
				if gf.Fallback != nil {
					v := *gf.Fallback
					lastFallback = &v
				}
				if gf.Completed || (gf.Shape.CompletenessState != nil && *gf.Shape.CompletenessState == 2) {
					modelCompleted = true
				}
				lastShape = gf.Shape
				if gf.Shape.ThoughtsPresent || gf.Shape.ThoughtBytes > 0 {
					sawThoughts = true
					if gf.Shape.ThoughtBytes > maxThoughtBytes {
						maxThoughtBytes = gf.Shape.ThoughtBytes
					}
				}
				if pq := oauth.DecodePassiveQuota(gf.ParsedClientFields); pq != nil {
					passiveQuota = pq
				}

				// 在输出文本前优先检查上游返回的额度降级码。
				if lastDowngrade != nil {
					if qCode, isQuota := scheduler.QuotaDowngradeCode(*lastDowngrade); isQuota && !responseStarted {
						return nil, &TurnError{Code: qCode, Status: 429, DowngradeCode: *lastDowngrade}
					}
				}

				// 对固定模型执行严格的模式编号与归属校验。
				if spec.ModeCategory >= 0 && observedMode != nil {
					if err := verifyModelAttribution(spec, *observedMode, observedAttr); err != nil && !responseStarted {
						return nil, err
					}
					if *observedMode == uint64(spec.ModeCategory) {
						verifiedModel = true
					}
				}

				if gf.HasText {
					if strings.HasPrefix(gf.Text, rawTextSeen) {
						delta := gf.Text[len(rawTextSeen):]
						rawTextSeen = gf.Text
						if delta != "" {
							evs, err := splitter.Push(delta)
							if err != nil {
								return nil, &TurnError{Code: protoErrCode(err, "ROBIN_TOOL_SYNTAX_BAD"), Status: 502, Message: err.Error(), ResponseStarted: responseStarted}
							}
							for _, ev := range evs {
								if ev.Type == "content" {
									committedText.WriteString(ev.Text)
								} else if ev.Type == "call" && ev.Call != nil {
									toolCalls = append(toolCalls, *ev.Call)
								}
							}
							if sErr := emitStreamPreview(); sErr != nil {
								return nil, sErr
							}
						}
					} else if !responseStarted {
						// 尚未输出给客户端前允许安全重置累积文本快照。
						splitter = toolproto.NewSplitter(req.Policy, nil)
						committedText.Reset()
						toolCalls = nil
						rawTextSeen = gf.Text
						evs, err := splitter.Push(gf.Text)
						if err != nil {
							return nil, &TurnError{Code: protoErrCode(err, "ROBIN_TOOL_SYNTAX_BAD"), Status: 502, Message: err.Error()}
						}
						for _, ev := range evs {
							if ev.Type == "content" {
								committedText.WriteString(ev.Text)
							} else if ev.Type == "call" && ev.Call != nil {
								toolCalls = append(toolCalls, *ev.Call)
							}
						}
					} else {
						// 已开始流式输出后，若上游对前文做了轻微修订导致前缀不再完全匹配，
						// 按末尾锚点计算真正未发送的新增续写片段，避免后续正文或末尾 tool_call 被静默截断。
						if delta := computeRevisedDelta(rawTextSeen, gf.Text); delta != "" {
							rawTextSeen = gf.Text
							evs, err := splitter.Push(delta)
							if err != nil {
								return nil, &TurnError{Code: protoErrCode(err, "ROBIN_TOOL_SYNTAX_BAD"), Status: 502, Message: err.Error(), ResponseStarted: responseStarted}
							}
							for _, ev := range evs {
								if ev.Type == "content" {
									committedText.WriteString(ev.Text)
								} else if ev.Type == "call" && ev.Call != nil {
									toolCalls = append(toolCalls, *ev.Call)
								}
							}
							if sErr := emitStreamPreview(); sErr != nil {
								return nil, sErr
							}
						} else if len(gf.Text) > len(rawTextSeen) {
							rawTextSeen = gf.Text
						}
					}

					// 模型已输出有效工具调用或正文并开始幻觉伪造 [Caller tool result] 时，立即中止上游流返回。
					if splitter.Suppressed() && (len(toolCalls) > 0 || strings.TrimSpace(committedText.String()) != "") {
						earlyStop = true
						modelCompleted = true
						cancel()
						break readLoop
					}
				}
			}
			curPendingClose := splitter.HasPendingClosingFence()
			curInOpenToolFence := splitter.InToolFence() && !curPendingClose
			madeProgress := (rawTextSeen != prevText) ||
				(len(toolCalls) != prevToolCount) ||
				(modelCompleted != prevCompleted) ||
				(maxThoughtBytes > prevThoughtBytes) ||
				(curPendingClose != prevPendingClose) ||
				(curInOpenToolFence != prevInOpenToolFence) ||
				(modelCompleted && !prevHadCont && lastContHandle != nil)
			if madeProgress || idleTimer == nil {
				resetIdleTimer()
			}
		}
		if chunk.err == io.EOF {
			break readLoop
		}
		if chunk.err != nil {
			if ctx.Err() != nil {
				return nil, &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499, ResponseStarted: responseStarted}
			}
			return nil, &TurnError{Code: "ROBIN_STREAM_BROKEN", Status: 502, Message: chunk.err.Error(), ResponseStarted: responseStarted}
		}
	}

	if !earlyStop {
		if err := decoder.Finish(); err != nil {
			return nil, &TurnError{Code: "ROBIN_FRAME_CORRUPT", Status: 502, ResponseStarted: responseStarted}
		}

		// 校验 gRPC Trailer 返回状态码
		grpcStatus := 0
		rawGS := resp.Trailer.Get("Grpc-Status")
		if rawGS == "" {
			rawGS = resp.Header.Get("Grpc-Status")
		}
		if rawGS != "" {
			if parsed, err := strconv.Atoi(strings.TrimSpace(rawGS)); err == nil {
				grpcStatus = parsed
			}
		}
		grpcMsg := extractGRPCMessage(resp)
		if grpcStatus == 8 {
			return nil, &TurnError{Code: "ROBIN_QUOTA_DEPLETED", Status: 429, Message: "上游额度暂时耗尽，请稍后重试或切换账号", ResponseStarted: responseStarted}
		}
		if grpcStatus == 16 {
			return nil, &TurnError{Code: "ROBIN_AUTH_EXPIRED", Status: 401, Message: "账号登录凭据已失效，请在「账号管理」重新登录授权", ResponseStarted: responseStarted}
		}
		if grpcStatus == 7 {
			return nil, &TurnError{Code: "ROBIN_UPSTREAM_FORBIDDEN", Status: 403, Message: classifyForbiddenMessage(grpcMsg), ResponseStarted: responseStarted}
		}
		if grpcStatus == 9 {
			if isRegionRestrictionMsg(grpcMsg) {
				return nil, &TurnError{
					Code:            "ROBIN_UPSTREAM_FORBIDDEN",
					Status:          http.StatusForbidden,
					Message:         classifyForbiddenMessage(grpcMsg),
					ResponseStarted: responseStarted,
				}
			}
			return nil, &TurnError{
				Code:             "ROBIN_UPSTREAM_PRECONDITION",
				Status:           http.StatusPreconditionFailed,
				Message:          classifyPreconditionMessage(grpcMsg),
				PreconditionFail: true,
				ResponseStarted:  responseStarted,
			}
		}
		if grpcStatus != 0 {
			if lease != nil && !responseStarted {
				return nil, &TurnError{Code: "ROBIN_CACHE_REPLAY_NEEDED", Status: 502}
			}
			return nil, &TurnError{Code: "ROBIN_TURN_ABORTED", Status: 502, Message: fmt.Sprintf("grpc-status=%d", grpcStatus), ResponseStarted: responseStarted}
		}
	}

	// 在流干净结束后冲刷切分器，原样释放暂存的末尾 URL。
	finEvs, err := splitter.Flush(false)
	if err != nil {
		return nil, &TurnError{Code: protoErrCode(err, "ROBIN_TOOL_SYNTAX_BAD"), Status: 502, Message: err.Error(), ResponseStarted: responseStarted}
	}
	for _, ev := range finEvs {
		if ev.Type == "content" {
			committedText.WriteString(ev.Text)
		} else if ev.Type == "call" && ev.Call != nil {
			toolCalls = append(toolCalls, *ev.Call)
		}
	}

	finalText := committedText.String()

	// 若主切分器未命中标准 ```tool_call，尝试从 <tool_call>、```json 围栏或顶层合法 JSON 中兜底提取。
	// 若已向客户端流式推送正文，仅当提取后正文仍保留已发送前缀时才应用兜底提取，避免终包与增量不一致。
	if len(toolCalls) == 0 && req.Policy != nil && req.Policy.Enabled {
		if fbCalls, cleaned := toolproto.ExtractFallbackToolCalls(finalText, req.Policy, nil); len(fbCalls) > 0 {
			emittedPrefix := finalText[:emittedTextLen]
			if emittedTextLen == 0 || (len(cleaned) >= emittedTextLen && strings.HasPrefix(cleaned, emittedPrefix)) {
				toolCalls = fbCalls
				finalText = cleaned
			} else if strings.HasPrefix(emittedPrefix, cleaned) && strings.TrimSpace(emittedPrefix[len(cleaned):]) == "" {
				toolCalls = fbCalls
				finalText = emittedPrefix
			}
		}
	}

	// 若请求要求结构化输出且未触发工具调用，校验输出 JSON 结构。
	if req.ResponseFormat != nil && len(toolCalls) == 0 {
		validated, err := toolproto.ValidateStructuredOutput(finalText, req.ResponseFormat)
		if err != nil {
			return nil, buildStructuredFailureError(finalText, lastShape.RefusalPresent, err, responseStarted)
		}
		finalText = validated
	}

	// 校验强制工具调用策略是否满足。
	if req.Policy != nil && req.Policy.SingleCall && len(toolCalls) > 1 {
		return nil, &TurnError{Code: "ROBIN_PARALLEL_TOOL_CALLS_DISABLED", Status: 502, Message: "Model returned multiple calls despite parallel_tool_calls=false. No calls were dispatched.", ResponseStarted: responseStarted}
	}
	if err := req.Policy.ValidateCompletion(len(toolCalls)); err != nil {
		return nil, buildToolMissingError(finalText, lastShape.RefusalPresent, err, responseStarted)
	}

	// 识别经确认的空回复（满足条件时允许自动重试一次）。
	if len(toolCalls) == 0 && strings.TrimSpace(finalText) == "" {
		reason := "no_text"
		if len(rawTextSeen) > 0 {
			reason = "whitespace_only"
		} else if lastShape.ThoughtsPresent {
			reason = "thoughts_only"
		}
		canRetryEmpty := modelCompleted && lastShape.ShareableTextBytes == 0 && !lastShape.StructuredPresent && !lastShape.RefusalPresent &&
			(lastFallback == nil || *lastFallback == 0) && lastDowngrade == nil
		return nil, buildEmptyReplyError(reason, lastShape.RefusalPresent, lastDowngrade, canRetryEmpty, responseStarted)
	}

	// 推送剩余未发送的文本增量给流式回调。
	if req.OnTextDelta != nil && len(finalText) > emittedTextLen {
		if err := req.OnTextDelta(finalText[emittedTextLen:]); err != nil {
			return nil, &TurnError{Code: "ROBIN_CLIENT_ABORTED", Status: 499, ResponseStarted: true}
		}
	}

	// 持久化已验证的模型可用状态、被动额度信息，并在恢复成功后清空历史诊断错误码。
	if verifiedModel || passiveQuota != nil || acc.LastErrorCode != "" {
		e.persistAccountSuccessThrottled(acc.ID, spec, verifiedModel, passiveQuota)
	}

	// 仅在流干净结束（或已收到上游完成标记）且未发生幻觉抑制时提交前缀缓存游标，
	// 避免静默截断的未完成会话游标污染后续续聊上下文。
	savedBytes := int64(0)
	keptForPrefixCache := false
	if plan.Eligible && lastContHandle != nil && !splitter.Suppressed() && (!idleCut || modelCompleted) {
		asstMsg := cache.ChatMessage{Role: "assistant", Content: finalText, ToolCalls: toolCalls}
		nextHash := plan.ComputeNextPrefixHash(asstMsg)
		if lease != nil {
			if diff := int64(plan.FullPromptChars - plan.DeltaPromptChars); diff > 0 {
				savedBytes = diff
			}
			if lease.CommitWithSize(nextHash, lastContHandle.ConversationID, lastContHandle.RawBytes, savedBytes, len(req.FullPrompt)) {
				keptForPrefixCache = true
			}
		} else if plan.CanSeed && e.Store.Settings().PrefixCacheEnabled {
			if e.PrefixCache.SaveTurnCursor(req.OwnerID, req.Partition, acc.ID, nextHash, lastContHandle.ConversationID, lastContHandle.RawBytes, seedGuard) {
				keptForPrefixCache = true
				if prefixState == "miss" {
					prefixState = "seed"
				}
			}
		}
	}

	completed, retained = true, keptForPrefixCache
	if req.OnConversationObserved == nil && !conflicting && !keptForPrefixCache && lastConvID != "" && e.RPC != nil {
		rpcClient := e.RPC
		if rpcClient.Origin == "" && e.RobinOrigin != "" && e.RobinOrigin != wire.RobinOrigin {
			cp := *rpcClient
			cp.Origin = e.RobinOrigin
			if e.HTTPClient != nil {
				cp.HTTPClient = e.HTTPClient
			}
			rpcClient = &cp
		}
		sem := e.deleteSem
		if sem != nil {
			select {
			case sem <- struct{}{}:
				go func(cli *oauth.RobinRPCClient, tok, cid string) {
					defer func() { <-sem }()
					cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cleanCancel()
					_ = cli.DeleteConversation(cleanCtx, tok, cid)
				}(rpcClient, token, lastConvID)
			default:
				// 后台清理并发已满时丢弃本次清理，避免协程堆积。
			}
		} else {
			go func(cli *oauth.RobinRPCClient, tok, cid string) {
				cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cleanCancel()
				_ = cli.DeleteConversation(cleanCtx, tok, cid)
			}(rpcClient, token, lastConvID)
		}
	}

	finishReason := "stop"
	if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}
	promptTokens := estimateTokens(req.FullPrompt)
	cachedTokens := 0
	if lease != nil && savedBytes > 0 {
		cachedTokens = min(promptTokens, int(savedBytes/4))
	}
	completionTokens := estimateTokens(finalText)
	for _, tc := range toolCalls {
		completionTokens += estimateTokens(tc.Function.Name + tc.Function.Arguments)
	}

	return &TurnResult{
		Model:                  spec.ID,
		AccountID:              acc.ID,
		Text:                   finalText,
		ToolCalls:              toolCalls,
		FinishReason:           finishReason,
		PromptTokens:           promptTokens,
		CachedTokens:           cachedTokens,
		CompletionTokens:       completionTokens,
		PrefixCacheState:       prefixState,
		QueueWaitMs:            queueWaitMs,
		ConversationID:         lastConvID,
		ThoughtBytes:           maxThoughtBytes,
		ThoughtsPresent:        sawThoughts,
		EffectiveThinkingLevel: req.ThinkingLevel,
		Attribution:            observedAttr,
	}, nil
}

func extractGRPCMessage(resp *http.Response) string {
	if resp == nil {
		return ""
	}
	raw := strings.TrimSpace(resp.Trailer.Get("Grpc-Message"))
	if raw == "" {
		raw = strings.TrimSpace(resp.Header.Get("Grpc-Message"))
	}
	if raw == "" {
		return ""
	}
	if decoded, err := url.QueryUnescape(raw); err == nil && decoded != "" {
		return decoded
	}
	return raw
}

func isRegionRestrictionMsg(msg string) bool {
	low := strings.ToLower(strings.TrimSpace(msg))
	if low == "" {
		return false
	}
	for _, kw := range []string{"location", "region", "country", "territory", "not available", "unsupported locale", "user location"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func classifyForbiddenMessage(grpcMsg string) string {
	if isRegionRestrictionMsg(grpcMsg) {
		return "节点地区不受支持，请切换代理节点后重试"
	}
	if grpcMsg != "" {
		return "上游拒绝访问（请检查节点地区或账号状态）：" + grpcMsg
	}
	return "节点地区不受支持或上游拒绝访问，请切换代理节点后重试"
}

func classifyPreconditionMessage(grpcMsg string) string {
	if isRegionRestrictionMsg(grpcMsg) {
		return "节点地区不受支持，请切换代理节点后重试"
	}
	if grpcMsg != "" {
		return "服务条款未确认，请在账号操作台点击「确认服务条款」（" + grpcMsg + "）"
	}
	return "服务条款未确认，请在账号操作台点击「确认服务条款」后重试"
}

func verifyModelAttribution(spec ModelSpec, observedMode uint64, attribution string) *TurnError {
	// 对固定模型校验上游返回的模式编号，避免静默降级到其他模型档位。
	if spec.ModeCategory >= 0 && observedMode != uint64(spec.ModeCategory) {
		return &TurnError{
			Code:    "ROBIN_MODEL_DRIFT_REJECTED",
			Status:  502,
			Message: fmt.Sprintf("requested mode %d but upstream resolved mode %d", spec.ModeCategory, observedMode),
		}
	}
	_ = attribution
	return nil
}

func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	t := (len(s) + 3) / 4
	if t < 1 {
		return 1
	}
	return t
}

func protoErrCode(err error, fallback string) string {
	var pe *toolproto.ProtoError
	if errors.As(err, &pe) && pe.Code != "" {
		return pe.Code
	}
	return fallback
}

func isRecoverableToolError(code string) bool {
	switch code {
	case "ROBIN_TOOL_SYNTAX_BAD",
		"ROBIN_TOOL_CALL_MISSING",
		"ROBIN_TOOL_SCHEMA_INVALID",
		"ROBIN_TOOL_ARGS_INVALID",
		"ROBIN_TOOL_TRUNCATED",
		"ROBIN_TOOL_UNKNOWN",
		"ROBIN_TOOL_CHOICE_MISMATCH":
		return true
	default:
		return false
	}
}

// computeRevisedDelta 在上游流式累积文本对前文做了轻微修订时，提取尚未下发的新增续写部分。
func computeRevisedDelta(prev, next string) string {
	if next == "" {
		return ""
	}
	if prev == "" {
		return next
	}
	if strings.HasPrefix(next, prev) {
		return next[len(prev):]
	}

	// 尝试用 prev 末尾的锚点片段在 next 对应位置附近定位接续点（容忍前文字符微调或空白变动）。
	searchStart := len(prev) - 256
	if searchStart < 0 {
		searchStart = 0
	}
	for searchStart < len(next) && !utf8.RuneStart(next[searchStart]) {
		searchStart++
	}
	for _, win := range []int{64, 32, 16} {
		if len(prev) < win {
			continue
		}
		anchorStart := len(prev) - win
		for anchorStart < len(prev) && !utf8.RuneStart(prev[anchorStart]) {
			anchorStart++
		}
		anchor := prev[anchorStart:]
		if len(anchor) < 8 {
			continue
		}
		if searchStart < len(next) {
			if rel := strings.LastIndex(next[searchStart:], anchor); rel >= 0 {
				after := searchStart + rel + len(anchor)
				if after <= len(next) {
					return next[after:]
				}
			}
		}
	}

	// 锚点未命中但新快照更长时，按 UTF-8 字符边界截取新增尾部，避免静默丢失。
	if len(next) > len(prev) {
		pos := len(prev)
		for pos < len(next) && !utf8.RuneStart(next[pos]) {
			pos++
		}
		return next[pos:]
	}
	return ""
}

func promptOverflow(size int) *TurnError {
	return &TurnError{Status: 413, Code: "ROBIN_PROMPT_OVERFLOW", Message: fmt.Sprintf("Full prompt is %d bytes (replay limit %d). No usable continuation. Compact completed turns and resend all pending tool results.", size, cache.MaxPromptBytes)}
}
