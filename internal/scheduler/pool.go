package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/store"
)

const (
	MaxInFlightPerAccount = 2
	StickySessionTTL      = time.Hour
	MaxStickySessions     = 256
	DefaultQuotaCooldown  = 2 * time.Minute
	MinDynamicCooldown    = 15 * time.Second
	MaxDynamicCooldown    = 30 * time.Minute
)

// AccountQuotaHint 提供调度器选号与动态冷却所需的只读内存额度摘要（不触发磁盘或网络 I/O）。
type AccountQuotaHint struct {
	HasData           bool
	FiveHourRemaining *float64 // 0..100
	WeeklyRemaining   *float64 // 0..100
	RemainingPercent  *float64 // 兜底剩余比例 0..100
	NextResetAt       time.Time
}

// QuotaDowngradeCode 将上游返回的 DowngradeCode 映射为内部错误码。
// 8 表示瞬时额度紧张（允许单账号短退避）；2/3/6 表示硬额度耗尽（直接冷却切换账号）。
func QuotaDowngradeCode(code uint64) (string, bool) {
	switch code {
	case 2, 3, 6:
		return "ROBIN_QUOTA_DEPLETED", true
	case 8:
		return "ROBIN_QUOTA_TRANSIENT", true
	default:
		return "", false
	}
}

// ComputeDowngradeBackoffDelay 计算瞬时降级（DowngradeCode=8）的抖动退避时长（4000ms/9000ms ±15%）。
func ComputeDowngradeBackoffDelay(attempt int) time.Duration {
	schedule := []float64{4000, 9000}
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(schedule) {
		attempt = len(schedule) - 1
	}
	base := schedule[attempt]
	factor := 1.0 + (rand.Float64()*2.0-1.0)*0.15
	ms := math.Max(1, math.Round(base*factor))
	return time.Duration(ms) * time.Millisecond
}

// Reservation 表示已占用的单账号在途并发槽位。
type Reservation struct {
	Account   *store.AccountRecord
	Model     string
	pool      *AccountPool
	releaseFn func()
	once      sync.Once
}

// Release 归还当前账号的在途并发槽位。
func (r *Reservation) Release() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.releaseFn != nil {
			r.releaseFn()
		}
	})
}

type accountRuntime struct {
	// Smooth weighted round robin. Each eligible turn earns a fraction of a turn.
	credit             map[string]float64
	weightedSelections int64
	inFlight           int
	requests           int64
	failures           int64
	lastUsedAt         time.Time
}

type stickyBinding struct {
	accountID string
	expiresAt time.Time
}

// AccountPool 负责多账号轮询调度、会话粘滞、按订阅等级路由模型以及内存退避冷却。
type AccountPool struct {
	store        *store.Store
	closed       bool
	creditModels []string

	mu             sync.Mutex
	cursor         int
	nowFn          func() time.Time
	runtime        map[string]*accountRuntime
	sessions       map[string]stickyBinding
	pacing         map[string]time.Time
	pacingTimers   map[string]*time.Timer
	cooldown       map[string]time.Time
	cooldownTimers map[string]*time.Timer
	onCapChange    func()
	minTierFn      func(model string) string
	quotaHintFn    func(accountID string) AccountQuotaHint
}

// NewAccountPool 创建绑定到持久化存储的账号池调度器。
func NewAccountPool(st *store.Store) *AccountPool {
	return &AccountPool{
		store:          st,
		nowFn:          time.Now,
		runtime:        make(map[string]*accountRuntime),
		sessions:       make(map[string]stickyBinding),
		pacing:         make(map[string]time.Time),
		pacingTimers:   make(map[string]*time.Timer),
		cooldown:       make(map[string]time.Time),
		cooldownTimers: make(map[string]*time.Timer),
	}
}

// Close 停止并清理所有在途节流与冷却定时器，避免服务优雅停机后残留后台回调。
func (p *AccountPool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for k, t := range p.pacingTimers {
		if t != nil {
			t.Stop()
		}
		delete(p.pacingTimers, k)
	}
	for k, t := range p.cooldownTimers {
		if t != nil {
			t.Stop()
		}
		delete(p.cooldownTimers, k)
	}
}

func (p *AccountPool) now() time.Time {
	if p != nil && p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// SetMinTierFunc 注入动态模型最低套餐查询器（由引擎根据活动 models.json 目录提供）。
func (p *AccountPool) SetMinTierFunc(fn func(model string) string) {
	p.mu.Lock()
	p.minTierFn = fn
	p.mu.Unlock()
}

// SetQuotaHintFunc 注入只读内存额度摘要查询器，用于额度感知选号与动态冷却。
func (p *AccountPool) SetQuotaHintFunc(fn func(accountID string) AccountQuotaHint) {
	p.mu.Lock()
	p.quotaHintFn = fn
	p.mu.Unlock()
}

// SetCapacityCallback 注册容量变化回调，在槽位释放或退避结束时唤醒排队请求。
func (p *AccountPool) SetCapacityCallback(fn func()) {
	p.mu.Lock()
	p.onCapChange = fn
	p.mu.Unlock()
}

// TierSatisfies 判断上游已确认的账号订阅等级是否满足模型要求的最低套餐门槛（min_tier）。
func TierSatisfies(confirmedTier, minTier string) bool {
	rank := func(t string) int {
		switch t {
		case "ultra":
			return 3
		case "pro":
			return 2
		case "plus":
			return 1
		default:
			return 0
		}
	}
	req := rank(minTier)
	if req == 0 {
		return true
	}
	return rank(confirmedTier) >= req
}

func defaultMinTierForModel(model string) string {
	switch model {
	case "gemini-carbon":
		return "ultra"
	case "gemini-neon":
		return "pro"
	default:
		return "free"
	}
}

// ModelRoutingAllowed 严格以上游已确认套餐等级（ConfirmedTier）为唯一真相源判断账号是否有资格承接目标模型：
// - Free / Plus / Unknown：默认开放 free 档模型（gemini-auto / gemini-flash-lite / gemini-helium）
// - Pro：额外开放 pro 档模型（如 gemini-neon）
// - Ultra（含 ultra_pro）：全量开放（含 gemini-carbon）
// 绝不因任何历史调用报错（rejected 状态）永久隐藏或拦截模型。
func ModelRoutingAllowed(acc *store.AccountRecord, model string) bool {
	return ModelRoutingAllowedForTier(acc, defaultMinTierForModel(model))
}

// ModelRoutingAllowedForTier 按显式 min_tier 门槛判断账号是否有资格承接目标模型。
func ModelRoutingAllowedForTier(acc *store.AccountRecord, minTier string) bool {
	if acc == nil || !acc.Enabled {
		return false
	}
	if acc.AccessToken == "" && acc.RefreshToken == "" {
		return false
	}
	return TierSatisfies(acc.Subscription.ConfirmedTier(), minTier)
}

// ModelRoutingAllowed 按当前动态目录的 min_tier 规则判断账号是否有资格承接目标模型。
func (p *AccountPool) ModelRoutingAllowed(acc *store.AccountRecord, model string) bool {
	p.mu.Lock()
	fn := p.minTierFn
	p.mu.Unlock()
	minTier := defaultMinTierForModel(model)
	if fn != nil {
		minTier = fn(model)
	}
	return ModelRoutingAllowedForTier(acc, minTier)
}

// HasEligibleAccount 检查当前是否至少有一个启用账号可路由到指定模型。
func (p *AccountPool) HasEligibleAccount(model string) bool {
	for _, acc := range p.store.ListAccounts() {
		if p.ModelRoutingAllowed(acc, model) {
			return true
		}
	}
	return false
}

// EligibleAccountSet 返回当前处于空闲且可承接目标模型的账号 ID 集合。
func (p *AccountPool) EligibleAccountSet(model string) map[string]bool {
	accs := p.store.ListAccounts()
	p.mu.Lock()
	tierFn := p.minTierFn
	p.mu.Unlock()
	minTier := defaultMinTierForModel(model)
	if tierFn != nil {
		minTier = tierFn(model)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	out := make(map[string]bool, len(accs))
	for _, acc := range accs {
		if !ModelRoutingAllowedForTier(acc, minTier) {
			continue
		}
		if p.isBusyOrPacedLocked(acc.ID, model, now) {
			continue
		}
		out[acc.ID] = true
	}
	return out
}

// StickyAccount 查询指定调用方与会话标识对应的未过期粘滞账号。
func (p *AccountPool) StickyAccount(owner, sessionHint string) string {
	if owner == "" || sessionHint == "" {
		return ""
	}
	k := stickyKey(owner, sessionHint)
	p.mu.Lock()
	defer p.mu.Unlock()
	b, ok := p.sessions[k]
	if !ok || p.now().After(b.expiresAt) {
		delete(p.sessions, k)
		return ""
	}
	return b.accountID
}

// BindSticky 绑定调用方会话与目标账号，有效期为 StickySessionTTL。
func (p *AccountPool) BindSticky(owner, sessionHint, accountID string) {
	if owner == "" || sessionHint == "" || accountID == "" {
		return
	}
	k := stickyKey(owner, sessionHint)
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.sessions[k]; !exists && len(p.sessions) >= MaxStickySessions {
		now := p.now()
		for sk, b := range p.sessions {
			if now.After(b.expiresAt) {
				delete(p.sessions, sk)
			}
		}
		if len(p.sessions) >= MaxStickySessions {
			var oldest string
			var expiry time.Time
			for sk, b := range p.sessions {
				if oldest == "" || b.expiresAt.Before(expiry) {
					oldest, expiry = sk, b.expiresAt
				}
			}
			delete(p.sessions, oldest)
		}
	}
	p.sessions[k] = stickyBinding{accountID: accountID, expiresAt: p.now().Add(StickySessionTTL)}
}

// TryReserve 原子挑选并预留一个满足条件的账号槽位，优先尝试 preferredID 并跳过 excludeIDs。
// 在多个可用账号之间综合订阅权重、剩余额度与当前在途负载择优，同分时保持游标轮询公平。
func (p *AccountPool) TryReserve(model, preferredID string, excludeIDs map[string]bool) *Reservation {
	accs := p.store.ListAccounts()
	if len(accs) == 0 {
		return nil
	}
	p.mu.Lock()
	tierFn := p.minTierFn
	hintFn := p.quotaHintFn
	p.mu.Unlock()
	minTier := defaultMinTierForModel(model)
	if tierFn != nil {
		minTier = tierFn(model)
	}
	var hints []AccountQuotaHint
	if hintFn != nil {
		hints = make([]AccountQuotaHint, len(accs))
		for i, acc := range accs {
			if acc != nil && !excludeIDs[acc.ID] && ModelRoutingAllowedForTier(acc, minTier) {
				hints[i] = hintFn(acc.ID)
			}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()

	canUse := func(acc *store.AccountRecord) bool {
		if acc == nil || (excludeIDs != nil && excludeIDs[acc.ID]) {
			return false
		}
		if !ModelRoutingAllowedForTier(acc, minTier) {
			return false
		}
		return !p.isBusyOrPacedLocked(acc.ID, model, now)
	}

	reserveLocked := func(acc *store.AccountRecord) *Reservation {
		rt := p.rtLocked(acc.ID)
		rt.inFlight++
		rt.requests++
		rt.lastUsedAt = now
		return &Reservation{
			Account: acc,
			Model:   model,
			pool:    p,
			releaseFn: func() {
				p.mu.Lock()
				if r, ok := p.runtime[acc.ID]; ok && r.inFlight > 0 {
					r.inFlight--
				}
				cb := p.onCapChange
				p.mu.Unlock()
				if cb != nil {
					cb()
				}
			},
		}
	}

	if preferredID != "" {
		for _, acc := range accs {
			if acc.ID == preferredID {
				if canUse(acc) {
					return reserveLocked(acc)
				}
				break
			}
		}
	}

	n := len(accs)
	start := p.cursor % n
	bestIdx := -1
	bestScore := math.Inf(-1)
	weights := make([]float64, n)
	total := 0.0
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		acc := accs[idx]
		if !canUse(acc) {
			continue
		}
		inFlight := 0
		if rt, ok := p.runtime[acc.ID]; ok {
			inFlight = rt.inFlight
		}
		var hint AccountQuotaHint
		if hintFn != nil {
			hint = hints[idx]
		}
		score := scoreAccountCandidate(acc, hint, inFlight, now)
		weights[idx] = score
		total += score
		if bestIdx < 0 {
			bestIdx = idx
		}
	}
	// Preserve the cursor fallback when every known balance is zero.
	if total > 0 {
		// Evict one model across all accounts, keeping the other credit sums intact.
		if !slices.Contains(p.creditModels, model) {
			if len(p.creditModels) >= 64 {
				for _, rt := range p.runtime {
					delete(rt.credit, p.creditModels[0])
				}
				p.creditModels = p.creditModels[1:]
			}
			p.creditModels = append(p.creditModels, model)
		}
		for i := 0; i < n; i++ {
			idx := (start + i) % n
			if weights[idx] <= 0 {
				continue
			}
			rt := p.rtLocked(accs[idx].ID)
			if rt.credit == nil {
				rt.credit = make(map[string]float64)
			}
			rt.credit[model] += weights[idx] / total
			score := rt.credit[model]
			if score > bestScore+1e-12 {
				bestIdx = idx
				bestScore = score
			}
		}
		p.rtLocked(accs[bestIdx].ID).credit[model]--
	}
	if bestIdx >= 0 {
		p.rtLocked(accs[bestIdx].ID).weightedSelections++
		p.cursor = (bestIdx + 1) % n
		return reserveLocked(accs[bestIdx])
	}
	return nil
}

// TryReserveAccount 仅尝试为指定的 accountID 预留槽位，绝不回退到其他账号。
func (p *AccountPool) TryReserveAccount(model, accountID string) *Reservation {
	if accountID == "" {
		return nil
	}
	acc, ok := p.store.GetAccount(accountID)
	if !ok || acc == nil {
		return nil
	}
	p.mu.Lock()
	tierFn := p.minTierFn
	p.mu.Unlock()
	minTier := defaultMinTierForModel(model)
	if tierFn != nil {
		minTier = tierFn(model)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if !ModelRoutingAllowedForTier(acc, minTier) {
		return nil
	}
	if p.isBusyOrPacedLocked(acc.ID, model, now) {
		return nil
	}
	rt := p.rtLocked(acc.ID)
	rt.inFlight++
	rt.requests++
	rt.lastUsedAt = now
	return &Reservation{
		Account: acc,
		Model:   model,
		pool:    p,
		releaseFn: func() {
			p.mu.Lock()
			if r, ok := p.runtime[acc.ID]; ok && r.inFlight > 0 {
				r.inFlight--
			}
			cb := p.onCapChange
			p.mu.Unlock()
			if cb != nil {
				cb()
			}
		},
	}
}

// Called with p.mu held. A replaced or stopped timer must not notify waiters.
func (p *AccountPool) scheduleWakeLocked(key string, until time.Time, deadlines map[string]time.Time, timers map[string]*time.Timer) {
	if current := deadlines[key]; current.After(until) {
		until = current
	}
	deadlines[key] = until
	if prev := timers[key]; prev != nil {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(max(time.Millisecond, until.Sub(p.now())), func() {
		p.mu.Lock()
		if p.closed || timers[key] != timer {
			p.mu.Unlock()
			return
		}
		if remaining := until.Sub(p.now()); remaining > 0 {
			timer.Reset(remaining)
			p.mu.Unlock()
			return
		}
		delete(timers, key)
		delete(deadlines, key)
		cb := p.onCapChange
		p.mu.Unlock()
		if cb != nil {
			cb()
		}
	})
	timers[key] = timer
}

// SetModelPacing 为指定账号和模型设置短时内存节流窗口（用于 DowngradeCode=8 退避）。
func (p *AccountPool) SetModelPacing(accountID, model string, delay time.Duration) {
	if delay <= 0 {
		return
	}
	key := accountID + "\x00" + model
	until := p.now().Add(delay)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.scheduleWakeLocked(key, until, p.pacing, p.pacingTimers)
	p.mu.Unlock()
}

// MarkQuotaCooldown 在触发硬额度耗尽（429）后将账号和模型放入临时冷却期，并在到期时主动唤醒排队请求。
func (p *AccountPool) MarkQuotaCooldown(accountID, model string, d time.Duration) {
	if d <= 0 {
		d = DefaultQuotaCooldown
	}
	key := accountID + "\x00" + model
	until := p.now().Add(d)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.scheduleWakeLocked(key, until, p.cooldown, p.cooldownTimers)
	rt := p.rtLocked(accountID)
	rt.failures++
	p.mu.Unlock()
}

// MarkQuotaCooldownForAccount 根据账号当前已知重置时间计算动态冷却时长，并注册到期唤醒。
func (p *AccountPool) MarkQuotaCooldownForAccount(acc *store.AccountRecord, model string) time.Duration {
	if acc == nil {
		return 0
	}
	p.mu.Lock()
	hintFn := p.quotaHintFn
	p.mu.Unlock()
	var hint AccountQuotaHint
	if hintFn != nil {
		hint = hintFn(acc.ID)
	}
	d := ComputeQuotaCooldown(acc, hint, p.now())
	p.MarkQuotaCooldown(acc.ID, model, d)
	return d
}

// ComputeQuotaCooldown 结合内存快照与账号记录中的最近未来重置时间推导动态冷却时长（15s..30m，无数据时回退 2m）。
func ComputeQuotaCooldown(acc *store.AccountRecord, hint AccountQuotaHint, now time.Time) time.Duration {
	var earliest time.Time
	consider := func(t time.Time) {
		if t.IsZero() || !t.After(now) {
			return
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	consider(hint.NextResetAt)
	if acc != nil {
		for _, rf := range acc.Quota.Refills {
			if ts, ok := parseResetTimestamp(rf.RefillAt); ok {
				consider(ts)
			}
		}
		for _, row := range acc.Quota.UsageRows {
			if ts, ok := parseResetTimestamp(row.ProviderTimestamp); ok {
				consider(ts)
			}
		}
		for _, b := range acc.Quota.Budgets {
			if ts, ok := parseResetTimestamp(b.RefillAt); ok {
				consider(ts)
			}
		}
	}
	if earliest.IsZero() {
		return DefaultQuotaCooldown
	}
	wait := earliest.Sub(now)
	if wait < MinDynamicCooldown {
		return MinDynamicCooldown
	}
	if wait > MaxDynamicCooldown {
		return MaxDynamicCooldown
	}
	return wait
}

// CooldownRemaining 返回指定账号与模型当前的剩余冷却时长。
func (p *AccountPool) CooldownRemaining(accountID, model string) time.Duration {
	key := accountID + "\x00" + model
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	until, ok := p.cooldown[key]
	if !ok || !now.Before(until) {
		return 0
	}
	return until.Sub(now)
}

func subscriptionScheduleWeight(acc *store.AccountRecord) float64 {
	if acc == nil {
		return 1
	}
	switch acc.Subscription.ConfirmedTier() {
	case "ultra":
		if acc.UltraMultiplier == 5 || acc.UltraMultiplier == 20 {
			return float64(acc.UltraMultiplier * 4)
		}
		// 官方 Google AI Ultra 仅分 5x Pro (20) 与 20x Pro (80) 两档，未显式配置倍率时保守按官方下限 Ultra 5x (20) 计权。
		return 20
	case "pro":
		return 4
	case "plus":
		return 2
	default:
		return 1
	}
}

func extractAccountRemainingPercent(acc *store.AccountRecord, hint AccountQuotaHint, now time.Time) (float64, bool) {
	var fiveH, weekly, fallback *float64
	if hint.HasData && (hint.NextResetAt.IsZero() || hint.NextResetAt.After(now)) {
		fiveH = clampValidPct(hint.FiveHourRemaining)
		weekly = clampValidPct(hint.WeeklyRemaining)
		fallback = clampValidPct(hint.RemainingPercent)
	}
	if (fiveH == nil || weekly == nil) && acc != nil {
		aFive, aWeek, aFall := extractRecordRemaining(acc.Quota, now)
		if fiveH == nil {
			fiveH = aFive
		}
		if weekly == nil {
			weekly = aWeek
		}
		if fallback == nil {
			fallback = aFall
		}
	}
	if fiveH != nil && weekly != nil {
		return math.Min(*fiveH, *weekly), true
	}
	if fiveH != nil {
		return *fiveH, true
	}
	if weekly != nil {
		return *weekly, true
	}
	if fallback != nil {
		return *fallback, true
	}
	return 0, false
}

func extractRecordRemaining(q oauth.QuotaInfo, now time.Time) (fiveH, weekly, fallback *float64) {
	for _, row := range q.UsageRows {
		if row.RatioMode != "consumed_ratio" || row.ProviderPercent == nil || row.GroupType == nil {
			continue
		}
		// 若窗口重置时间已过，视为过期消费数据不再压低分值。
		if ts, ok := parseResetTimestamp(row.ProviderTimestamp); ok && !ts.After(now) {
			continue
		}
		used := *row.ProviderPercent
		if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > 100 {
			continue
		}
		rem := 100 - used
		switch *row.GroupType {
		case 1:
			fiveH = &rem
		case 2:
			weekly = &rem
		}
	}
	if q.RemainingPercent != nil {
		fallback = clampValidPct(q.RemainingPercent)
	}
	if fallback == nil {
		for _, b := range q.Budgets {
			if p := clampValidPct(b.RemainingPercent); p != nil {
				if fallback == nil || *p < *fallback {
					v := *p
					fallback = &v
				}
			}
		}
	}
	return fiveH, weekly, fallback
}

func clampValidPct(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > 100 {
		return nil
	}
	cp := *v
	return &cp
}

func parseResetTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), true
	}
	return time.Time{}, false
}

func scoreAccountCandidate(acc *store.AccountRecord, hint AccountQuotaHint, inFlight int, now time.Time) float64 {
	weight := subscriptionScheduleWeight(acc)
	remPct := 50.0 // 未知额度时采用中性默认值，避免饿死尚未探测的新账号
	if pct, ok := extractAccountRemainingPercent(acc, hint, now); ok {
		remPct = pct
	}
	// A modest boost for expiring capacity, never for expired windows.
	if until := hint.NextResetAt.Sub(now); hint.HasData && until > 0 && until < time.Hour {
		weight *= 1 + 0.2*(1-float64(until)/float64(time.Hour))
	}
	loadDiv := float64(inFlight + 1)
	return weight * (remPct / 100.0) / loadDiv
}

// RecordFailure 累加账号请求失败次数。
func (p *AccountPool) RecordFailure(accountID string) {
	p.mu.Lock()
	rt := p.rtLocked(accountID)
	rt.failures++
	p.mu.Unlock()
}

// RuntimeSnapshot 返回各账号的实时在途数、总请求数和失败数。
func (p *AccountPool) RuntimeSnapshot() map[string]map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]map[string]any, len(p.runtime))
	for id, rt := range p.runtime {
		out[id] = map[string]any{
			"in_flight":           rt.inFlight,
			"requests":            rt.requests,
			"weighted_selections": rt.weightedSelections,
			"failures":            rt.failures,
		}
	}
	return out
}

func (p *AccountPool) isBusyOrPacedLocked(accountID, model string, now time.Time) bool {
	if rt, ok := p.runtime[accountID]; ok && rt.inFlight >= MaxInFlightPerAccount {
		return true
	}
	key := accountID + "\x00" + model
	if until, ok := p.pacing[key]; ok {
		if now.Before(until) {
			return true
		}
		delete(p.pacing, key)
	}
	if until, ok := p.cooldown[key]; ok {
		if now.Before(until) {
			return true
		}
		delete(p.cooldown, key)
	}
	return false
}

func (p *AccountPool) rtLocked(id string) *accountRuntime {
	rt, ok := p.runtime[id]
	if !ok {
		rt = &accountRuntime{}
		p.runtime[id] = rt
	}
	return rt
}

func stickyKey(owner, hint string) string {
	s := sha256.Sum256([]byte("robin2api-session:" + strconv.Itoa(len(owner)) + ":" + owner + hint))
	return hex.EncodeToString(s[:])
}
