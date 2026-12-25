package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/vilk/robin2api/internal/store"
)

const (
	MaxInFlightPerAccount = 2
	StickySessionTTL      = time.Hour
	MaxStickySessions     = 256
)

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
	inFlight   int
	requests   int64
	failures   int64
	lastUsedAt time.Time
}

type stickyBinding struct {
	accountID string
	expiresAt time.Time
}

// AccountPool 负责多账号轮询调度、会话粘滞、按订阅等级路由模型以及内存退避冷却。
type AccountPool struct {
	store *store.Store

	mu          sync.Mutex
	cursor      int
	runtime     map[string]*accountRuntime
	sessions    map[string]stickyBinding
	pacing      map[string]time.Time
	cooldown    map[string]time.Time
	onCapChange func()
	minTierFn   func(model string) string
}

// NewAccountPool 创建绑定到持久化存储的账号池调度器。
func NewAccountPool(st *store.Store) *AccountPool {
	return &AccountPool{
		store:    st,
		runtime:  make(map[string]*accountRuntime),
		sessions: make(map[string]stickyBinding),
		pacing:   make(map[string]time.Time),
		cooldown: make(map[string]time.Time),
	}
}

// SetMinTierFunc 注入动态模型最低套餐查询器（由引擎根据活动 models.json 目录提供）。
func (p *AccountPool) SetMinTierFunc(fn func(model string) string) {
	p.mu.Lock()
	p.minTierFn = fn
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
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	minTier := defaultMinTierForModel(model)
	if p.minTierFn != nil {
		minTier = p.minTierFn(model)
	}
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
	if !ok || time.Now().After(b.expiresAt) {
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
	if len(p.sessions) >= MaxStickySessions {
		now := time.Now()
		for sk, b := range p.sessions {
			if now.After(b.expiresAt) {
				delete(p.sessions, sk)
			}
		}
		if len(p.sessions) >= MaxStickySessions {
			for sk := range p.sessions {
				delete(p.sessions, sk)
				break
			}
		}
	}
	p.sessions[k] = stickyBinding{accountID: accountID, expiresAt: time.Now().Add(StickySessionTTL)}
}

// TryReserve 原子挑选并预留一个满足条件的账号槽位，优先尝试 preferredID 并跳过 excludeIDs。
func (p *AccountPool) TryReserve(model, preferredID string, excludeIDs map[string]bool) *Reservation {
	accs := p.store.ListAccounts()
	if len(accs) == 0 {
		return nil
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()

	minTier := defaultMinTierForModel(model)
	if p.minTierFn != nil {
		minTier = p.minTierFn(model)
	}

	tryAcc := func(acc *store.AccountRecord) *Reservation {
		if excludeIDs != nil && excludeIDs[acc.ID] {
			return nil
		}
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

	if preferredID != "" {
		for _, acc := range accs {
			if acc.ID == preferredID {
				if res := tryAcc(acc); res != nil {
					return res
				}
				break
			}
		}
	}

	n := len(accs)
	start := p.cursor % n
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		if res := tryAcc(accs[idx]); res != nil {
			p.cursor = (idx + 1) % n
			return res
		}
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
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()

	minTier := defaultMinTierForModel(model)
	if p.minTierFn != nil {
		minTier = p.minTierFn(model)
	}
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

// SetModelPacing 为指定账号和模型设置短时内存节流窗口（用于 DowngradeCode=8 退避）。
func (p *AccountPool) SetModelPacing(accountID, model string, delay time.Duration) {
	if delay <= 0 {
		return
	}
	key := accountID + "\x00" + model
	until := time.Now().Add(delay)
	p.mu.Lock()
	if cur, ok := p.pacing[key]; !ok || until.After(cur) {
		p.pacing[key] = until
	}
	p.mu.Unlock()

	time.AfterFunc(delay, func() {
		p.mu.Lock()
		if cur, ok := p.pacing[key]; ok && !time.Now().Before(cur) {
			delete(p.pacing, key)
		}
		cb := p.onCapChange
		p.mu.Unlock()
		if cb != nil {
			cb()
		}
	})
}

// MarkQuotaCooldown 在触发硬额度耗尽（429）后将账号和模型放入临时冷却期。
func (p *AccountPool) MarkQuotaCooldown(accountID, model string, d time.Duration) {
	if d <= 0 {
		d = 2 * time.Minute
	}
	key := accountID + "\x00" + model
	p.mu.Lock()
	p.cooldown[key] = time.Now().Add(d)
	rt := p.rtLocked(accountID)
	rt.failures++
	p.mu.Unlock()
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
			"in_flight": rt.inFlight,
			"requests":  rt.requests,
			"failures":  rt.failures,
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
	s := sha256.Sum256([]byte("robin2api-session:" + owner + ":" + hint))
	return hex.EncodeToString(s[:])
}
