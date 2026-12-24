package quota

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxConcurrentRefreshes = 2

type flight struct {
	done    chan struct{}
	snap    Snapshot
	hasGood bool
	err     error
}

type backoffState struct {
	failures int
	next     time.Time
}

type accountResult struct {
	ref     AccountRef
	snap    Snapshot
	hasGood bool
	err     error
}

// Service 统一承载业务受控刷新、管理手动刷新和后台刷新。
type Service struct {
	store    Store
	provider Provider
	cfg      Config
	clock    Clock
	sem      chan struct{}

	flightMu sync.Mutex
	flights  map[string]*flight

	backoffMu sync.Mutex
	backoff   map[string]backoffState

	queueMu sync.Mutex
	queued  int

	writeMu sync.Mutex

	cacheMu  sync.RWMutex
	memCache map[string]Snapshot
}

func NewService(store Store, provider Provider, cfg Config, clock Clock) *Service {
	if store == nil {
		store = NewMemoryStore()
	}
	if clock == nil {
		clock = realClock{}
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = maxConcurrentRefreshes
	}
	if cfg.MaxConcurrent > maxConcurrentRefreshes {
		cfg.MaxConcurrent = maxConcurrentRefreshes
	}
	if cfg.QueueLimit <= 0 {
		cfg.QueueLimit = 16
	}
	if cfg.QueueRetryAfter <= 0 {
		cfg.QueueRetryAfter = time.Second
	}
	if cfg.RefreshTimeout <= 0 {
		cfg.RefreshTimeout = 10 * time.Second
	}
	if cfg.BackoffBase <= 0 {
		cfg.BackoffBase = time.Second
	}
	if cfg.BackoffMax <= 0 {
		cfg.BackoffMax = 30 * time.Second
	}
	if cfg.BackoffMax < cfg.BackoffBase {
		cfg.BackoffMax = cfg.BackoffBase
	}
	return &Service{
		store: store, provider: provider, cfg: cfg, clock: clock,
		sem:     make(chan struct{}, cfg.MaxConcurrent),
		flights: make(map[string]*flight), backoff: make(map[string]backoffState),
		memCache: make(map[string]Snapshot),
	}
}

func (s *Service) cacheSnapshot(accountID string, snap Snapshot) {
	if s == nil || accountID == "" {
		return
	}
	s.cacheMu.Lock()
	if s.memCache == nil {
		s.memCache = make(map[string]Snapshot)
	}
	s.memCache[accountID] = cloneSnapshot(snap)
	s.cacheMu.Unlock()
}

// CachedAccountSnapshot 返回进程内最近一次已加载/写入的账号额度快照，不触发磁盘或上游 RPC。
func (s *Service) CachedAccountSnapshot(accountID string) (Snapshot, bool) {
	if s == nil || accountID == "" {
		return Snapshot{}, false
	}
	s.cacheMu.RLock()
	snap, ok := s.memCache[accountID]
	s.cacheMu.RUnlock()
	if !ok {
		return Snapshot{}, false
	}
	return cloneSnapshot(snap), true
}

func (s *Service) settings() Settings { return s.cfg.settings() }

func (s *Service) cacheTTL() time.Duration {
	ttl := s.settings().CacheTTL
	if ttl <= 0 {
		ttl = 300 * time.Second
	}
	// 契约允许 60–3600 秒，直接配置路径越界时钳制到合法区间。
	if ttl < 60*time.Second {
		ttl = 60 * time.Second
	}
	if ttl > 3600*time.Second {
		ttl = 3600 * time.Second
	}
	return ttl
}

func (s *Service) refreshInterval() time.Duration {
	interval := s.settings().RefreshInterval
	if interval <= 0 {
		interval = 900 * time.Second
	}
	// 契约允许 300–86400 秒（最短 5 分钟），直接配置路径越界时钳制到合法区间。
	if interval < 300*time.Second {
		interval = 300 * time.Second
	}
	if interval > 86400*time.Second {
		interval = 86400 * time.Second
	}
	return interval
}

// StoreHealth 返回快照存储的脱敏健康枚举（healthy/unhealthy），不含路径和内部错误。
func (s *Service) StoreHealth() Health {
	if s == nil || s.store == nil {
		return Health{State: "unhealthy"}
	}
	h := s.store.Health()
	if strings.TrimSpace(h.State) == "" {
		h.State = "unknown"
	}
	return h
}

func (s *Service) featureEnabled() bool { return s != nil && s.settings().DCEnabled }

func (s *Service) usageEnabled() bool {
	settings := s.settings()
	return settings.DCEnabled && settings.UsageQueryEnabled
}

func (s *Service) accounts(ctx context.Context) ([]AccountRef, error) {
	if s.cfg.Catalog == nil {
		return nil, unavailableError(errors.New("quota account catalog not configured"))
	}
	refs, err := s.cfg.Catalog.EnabledAccounts(ctx)
	if err != nil {
		return nil, unavailableError(err)
	}
	return normalizeAccountRefs(refs)
}

func normalizeAccountRefs(refs []AccountRef) ([]AccountRef, error) {
	seen := make(map[string]struct{}, len(refs))
	out := make([]AccountRef, 0, len(refs))
	for _, ref := range refs {
		if !validAccountID(ref.ID) {
			return nil, paramError()
		}
		if _, ok := seen[ref.ID]; ok {
			continue
		}
		seen[ref.ID] = struct{}{}
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (s *Service) resolveRefreshAccounts(ctx context.Context, req RefreshRequest) ([]AccountRef, error) {
	if err := validateRefreshRequest(req); err != nil {
		return nil, err
	}
	if req.AllEnabled {
		return s.accounts(ctx)
	}
	if s.cfg.Catalog == nil {
		refs := make([]AccountRef, len(req.AccountIDs))
		for i, id := range req.AccountIDs {
			refs[i] = AccountRef{ID: id}
		}
		return refs, nil
	}
	enabled, err := s.accounts(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]AccountRef, len(enabled))
	for _, ref := range enabled {
		byID[ref.ID] = ref
	}
	refs := make([]AccountRef, 0, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		ref, ok := byID[id]
		if !ok {
			return nil, accountNotFound(id)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// Refresh 同步返回逐账号结果；账号级失败不会抹掉其他成功或 last-good。
// 缓存仍在 TTL 内时复用快照；后台/业务路径不得借此放大为上游 RPC。
func (s *Service) Refresh(ctx context.Context, req RefreshRequest) (RefreshReport, error) {
	return s.refreshWithMode(ctx, req, false)
}

// RefreshManual 是管理员显式手动刷新：跳过 TTL 缓存复用，但保留 singleflight、
// 全局并发 2、等待队列、失败退避与 last-good 保留等约束。
func (s *Service) RefreshManual(ctx context.Context, req RefreshRequest) (RefreshReport, error) {
	return s.refreshWithMode(ctx, req, true)
}

func (s *Service) refreshWithMode(ctx context.Context, req RefreshRequest, bypassTTL bool) (RefreshReport, error) {
	if !s.featureEnabled() {
		return RefreshReport{}, ErrFeatureDisabled
	}
	refs, err := s.resolveRefreshAccounts(ctx, req)
	if err != nil {
		return RefreshReport{}, err
	}
	if health := s.store.Health(); health.State == "unhealthy" {
		return RefreshReport{}, persistenceError(errors.New("quota snapshot store unhealthy"))
	}
	results := s.refreshAccountsMode(ctx, refs, bypassTTL)
	report := RefreshReport{Total: len(results), Results: make([]RefreshResult, 0, len(results))}
	var queueErr *APIError
	for _, result := range results {
		item := RefreshResult{AccountID: result.ref.ID, Status: "ok"}
		if result.err != nil {
			item.Status = "error"
			item.Error = errorSummary(s.clock.Now())
			if apiErr, ok := asAPIError(result.err); ok && apiErr.Code == ErrRefreshQueueFull.Code {
				queueErr = apiErr
			}
		} else {
			report.Success++
		}
		if result.hasGood {
			snap := cloneSnapshot(result.snap)
			item.Snapshot = &snap
		}
		if result.err != nil || result.snap.Partial {
			report.Partial = true
		}
		report.Results = append(report.Results, item)
	}
	if queueErr != nil {
		return RefreshReport{}, queueErr
	}
	return report, nil
}

func (s *Service) refreshAccounts(ctx context.Context, refs []AccountRef) []accountResult {
	return s.refreshAccountsMode(ctx, refs, false)
}

func (s *Service) refreshAccountsMode(ctx context.Context, refs []AccountRef, bypassTTL bool) []accountResult {
	results := make([]accountResult, len(refs))
	var wg sync.WaitGroup
	for i, ref := range refs {
		i, ref := i, ref
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, hasGood, err := s.refreshAccountMode(ctx, ref, bypassTTL)
			results[i] = accountResult{ref: ref, snap: snap, hasGood: hasGood, err: err}
		}()
	}
	wg.Wait()
	return results
}

// WarmCache 将磁盘已有账号快照预热到进程内只读缓存，不发起任何上游 RPC。
func (s *Service) WarmCache(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	refs, err := s.accounts(ctx)
	if err != nil {
		return
	}
	for _, ref := range refs {
		if ctx != nil && ctx.Err() != nil {
			return
		}
		stored, found, getErr := s.store.Get(ref.ID)
		if getErr != nil || !found {
			continue
		}
		raw := normalizeSnapshot(stored)
		raw.AccountID = ref.ID
		s.cacheSnapshot(ref.ID, raw)
	}
}

func (s *Service) load(accountID string, now time.Time) (Snapshot, bool, bool, error) {
	stored, found, err := s.store.Get(accountID)
	if err != nil {
		return missingSnapshot(accountID), false, false, err
	}
	if !found {
		return missingSnapshot(accountID), false, false, nil
	}
	raw := normalizeSnapshot(stored)
	raw.AccountID = accountID
	// 保留原始 ResetAt 供调度器准确识别已过期的重置窗口，避免被 materialize 剥离后误判 0% 耗尽。
	s.cacheSnapshot(accountID, raw)
	stored = materialize(raw, now, s.cacheTTL())
	return stored, hasLastGood(stored), true, nil
}

func (s *Service) refreshAccount(ctx context.Context, ref AccountRef) (Snapshot, bool, error) {
	return s.refreshAccountMode(ctx, ref, false)
}

func (s *Service) refreshAccountMode(ctx context.Context, ref AccountRef, bypassTTL bool) (Snapshot, bool, error) {
	now := s.clock.Now()
	stored, hasGood, _, loadErr := s.load(ref.ID, now)
	if !bypassTTL && loadErr == nil && hasGood && !stored.Stale {
		return stored, true, nil
	}

	s.flightMu.Lock()
	if existing, ok := s.flights[ref.ID]; ok {
		s.flightMu.Unlock()
		select {
		case <-existing.done:
			return cloneSnapshot(existing.snap), existing.hasGood, existing.err
		case <-ctx.Done():
			if hasGood {
				stored.Stale = true
				stored.State = StateStale
			}
			return stored, hasGood, unavailableError(ctx.Err())
		}
	}
	current := &flight{done: make(chan struct{})}
	s.flights[ref.ID] = current
	s.flightMu.Unlock()

	snap, good, err := s.executeRefreshMode(ctx, ref, stored, hasGood, loadErr, bypassTTL)

	s.flightMu.Lock()
	current.snap = cloneSnapshot(snap)
	current.hasGood = good
	current.err = err
	delete(s.flights, ref.ID)
	close(current.done)
	s.flightMu.Unlock()
	return snap, good, err
}

func (s *Service) executeRefresh(ctx context.Context, ref AccountRef, stored Snapshot, hasGood bool, loadErr error) (Snapshot, bool, error) {
	return s.executeRefreshMode(ctx, ref, stored, hasGood, loadErr, false)
}

func (s *Service) executeRefreshMode(ctx context.Context, ref AccountRef, stored Snapshot, hasGood bool, loadErr error, bypassTTL bool) (Snapshot, bool, error) {
	if loadErr != nil {
		return stored, hasGood, unavailableError(loadErr)
	}
	// 手动刷新显式绕过 TTL 与退避，但不绕过 singleflight、全局并发与 last-good 保护。
	if wait, ok := s.backoffWait(ref.ID); ok && wait > 0 && !bypassTTL {
		if hasGood {
			stored.Stale = true
			stored.State = StateStale
		}
		return stored, hasGood, unavailableError(fmt.Errorf("quota refresh backoff active"))
	}
	if err := s.acquire(ctx); err != nil {
		if hasGood {
			stored.Stale = true
			stored.State = StateStale
		}
		return stored, hasGood, err
	}
	defer s.release()

	started := s.clock.Now()
	if s.provider == nil {
		return s.recordFailure(ref, stored, hasGood, errors.New("quota provider not configured"), true)
	}
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.RefreshTimeout)
	provided, err := s.provider.Refresh(callCtx, AccountRef{ID: ref.ID})
	cancel()
	if err != nil {
		return s.recordFailure(ref, stored, hasGood, err, true)
	}

	now := s.clock.Now()
	candidate := normalizeSnapshot(provided)
	candidate.SchemaVersion = SchemaVersion
	candidate.Scope = ScopeAccount
	candidate.AccountID = ref.ID
	candidate.State = StateFresh
	candidate.Source = SourceProvider
	candidate.AsOf = timePtr(now)
	candidate.ObservedAt = timePtr(now)
	candidate.LastAttemptAt = timePtr(started)
	candidate.LastSuccessAt = timePtr(now)
	candidate.Stale = false
	candidate.LastError = nil
	if len(candidate.Windows) == 0 {
		candidate.Partial = true
	}
	for i := range candidate.Windows {
		if candidate.Windows[i].Source == "" || candidate.Windows[i].Source == SourceUnknown {
			candidate.Windows[i].Source = SourceProvider
		}
	}
	s.writeMu.Lock()
	err = s.store.PutCandidate(ref.ID, candidate)
	s.writeMu.Unlock()
	if err != nil {
		return s.recordFailure(ref, stored, hasGood, err, true)
	}
	s.cacheSnapshot(ref.ID, candidate)
	s.resetBackoff(ref.ID)
	return candidate, true, nil
}

func (s *Service) recordFailure(ref AccountRef, stored Snapshot, hasGood bool, cause error, applyBackoff bool) (Snapshot, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// 重新读取，避免失败收尾覆盖刷新期间写入的 passive last-good。
	if latest, found, err := s.store.Get(ref.ID); err == nil && found {
		stored = materialize(normalizeSnapshot(latest), s.clock.Now(), s.cacheTTL())
		stored.AccountID = ref.ID
		hasGood = hasLastGood(stored)
	}
	now := s.clock.Now()
	if hasGood {
		stored.Stale = true
		stored.State = StateStale
	} else {
		stored = missingSnapshot(ref.ID)
	}
	stored.LastAttemptAt = timePtr(now)
	stored.LastError = errorSummary(now)
	if applyBackoff {
		s.recordBackoff(ref.ID, cause)
	}
	if err := s.store.PutCandidate(ref.ID, stored); err != nil {
		return stored, hasGood, unavailableError(errors.Join(cause, err))
	}
	s.cacheSnapshot(ref.ID, stored)
	return stored, hasGood, unavailableError(cause)
}

// RecordPassive 合并推理响应中的被动预算观测。被动观测只更新对应窗口和 observed_at，
// 不会清除 provider last_error，也不会把过期的 provider 快照重新标成 fresh。
func (s *Service) RecordPassive(ctx context.Context, accountID string, observedAt time.Time, windows []Window) (Snapshot, error) {
	if !s.featureEnabled() {
		return Snapshot{}, ErrFeatureDisabled
	}
	if !validAccountID(accountID) {
		return Snapshot{}, paramError()
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, unavailableError(err)
	}
	now := s.clock.Now()
	if observedAt.IsZero() {
		observedAt = now
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	stored, found, err := s.store.Get(accountID)
	if err != nil {
		return Snapshot{}, unavailableError(err)
	}
	var snap Snapshot
	if found {
		snap = normalizeSnapshot(stored)
	} else {
		snap = missingSnapshot(accountID)
	}
	snap.AccountID = accountID
	providerLastGood := hasLastGood(snap) && snap.Source != SourcePassive

	incoming := make([]Window, 0, len(windows))
	for i, w := range windows {
		normalized := normalizeWindow(w, i)
		normalized.Source = SourcePassive
		incoming = append(incoming, normalized)
	}
	for _, w := range incoming {
		merged := false
		for i := range snap.Windows {
			if snap.Windows[i].WindowID != w.WindowID {
				continue
			}
			merged = true
			if w.Semantics == "confirmed" {
				snap.Windows[i] = mergePassiveWindow(snap.Windows[i], w)
			}
			break
		}
		if !merged {
			snap.Windows = append(snap.Windows, w)
		}
		if w.Semantics != "confirmed" {
			snap.Partial = true
		}
	}
	if len(incoming) == 0 {
		snap.Partial = true
	}
	snap.ObservedAt = timePtr(observedAt)
	if providerLastGood {
		snap.Source = SourceMixed
	} else {
		snap.Source = SourcePassive
		snap.AsOf = timePtr(observedAt)
		snap.LastSuccessAt = timePtr(observedAt)
		snap.LastError = nil
		snap.Partial = true
	}
	// 持久化与内存缓存均保留原始 ResetAt，对外返回值使用物化视图。
	rawSnap := cloneSnapshot(snap)
	materialized := materialize(snap, now, s.cacheTTL())
	rawSnap.State = materialized.State
	rawSnap.Stale = materialized.Stale
	rawSnap.Partial = materialized.Partial
	rawSnap.LastError = materialized.LastError
	if err := s.store.PutCandidate(accountID, rawSnap); err != nil {
		return Snapshot{}, unavailableError(err)
	}
	s.cacheSnapshot(accountID, rawSnap)
	return cloneSnapshot(materialized), nil
}

func mergePassiveWindow(existing, incoming Window) Window {
	out := cloneWindow(existing)
	out.Source = SourcePassive
	out.Semantics = "confirmed"
	if incoming.Label != "" && !strings.HasPrefix(incoming.Label, "额度窗口") {
		out.Label = incoming.Label
	}
	if incoming.Kind != "" && incoming.Kind != "unknown" {
		out.Kind = incoming.Kind
	}
	if incoming.Unit != "" && incoming.Unit != "unknown" {
		out.Unit = incoming.Unit
	}
	if incoming.DurationSeconds != nil {
		out.DurationSeconds = clonePtr(incoming.DurationSeconds)
	}
	if incoming.UsedPercent != nil {
		out.UsedPercent = clonePtr(incoming.UsedPercent)
	}
	if incoming.RemainingPercent != nil {
		out.RemainingPercent = clonePtr(incoming.RemainingPercent)
	}
	if incoming.Used != nil {
		out.Used = clonePtr(incoming.Used)
	}
	if incoming.Remaining != nil {
		out.Remaining = clonePtr(incoming.Remaining)
	}
	if incoming.Total != nil {
		out.Total = clonePtr(incoming.Total)
	}
	if incoming.ResetAt != nil {
		out.ResetAt = clonePtr(incoming.ResetAt)
	}
	return out
}

func (s *Service) acquire(ctx context.Context) error {
	select {
	case s.sem <- struct{}{}:
		return nil
	default:
	}
	s.queueMu.Lock()
	if s.queued >= s.cfg.QueueLimit {
		s.queueMu.Unlock()
		err := *ErrRefreshQueueFull
		err.RetryAfter = s.cfg.QueueRetryAfter
		return &err
	}
	s.queued++
	s.queueMu.Unlock()
	defer func() {
		s.queueMu.Lock()
		s.queued--
		s.queueMu.Unlock()
	}()
	select {
	case s.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return unavailableError(ctx.Err())
	}
}

func (s *Service) release() { <-s.sem }

func (s *Service) backoffWait(accountID string) (time.Duration, bool) {
	s.backoffMu.Lock()
	defer s.backoffMu.Unlock()
	state, ok := s.backoff[accountID]
	if !ok {
		return 0, false
	}
	wait := state.next.Sub(s.clock.Now())
	return wait, wait > 0
}

func (s *Service) recordBackoff(accountID string, cause error) {
	s.backoffMu.Lock()
	defer s.backoffMu.Unlock()
	state := s.backoff[accountID]
	state.failures++
	exponent := state.failures - 1
	if exponent > 5 {
		exponent = 5
	}
	base := s.cfg.BackoffBase * time.Duration(1<<exponent)
	if base > s.cfg.BackoffMax {
		base = s.cfg.BackoffMax
	}
	delay := base
	if s.cfg.Jitter != nil {
		delay = s.cfg.Jitter(base)
	} else if base > 0 {
		if n, err := cryptorand.Int(cryptorand.Reader, big.NewInt(int64(base)+1)); err == nil {
			delay = time.Duration(n.Int64())
		}
	}
	if delay < 0 {
		delay = 0
	}
	if delay > base {
		delay = base
	}
	var retryAfter interface{ RetryAfter() time.Duration }
	if errors.As(cause, &retryAfter) && retryAfter.RetryAfter() > delay {
		delay = retryAfter.RetryAfter()
	}
	state.next = s.clock.Now().Add(delay)
	s.backoff[accountID] = state
}

func (s *Service) resetBackoff(accountID string) {
	s.backoffMu.Lock()
	delete(s.backoff, accountID)
	s.backoffMu.Unlock()
}

// Snapshot 返回业务视图。非新鲜账号通过同一 singleflight 和并发调度器受控刷新。
func (s *Service) Snapshot(ctx context.Context, scope Scope) (View, error) {
	settings := s.settings()
	if !settings.DCEnabled || !settings.UsageQueryEnabled {
		return View{}, ErrFeatureDisabled
	}
	if scope.Kind == ScopeNone {
		return disabledView(), nil
	}
	isPersonal := scope.Kind == ScopeCurrentKey
	if !isPersonal {
		if !scope.SharedVisible || !settings.BusinessSharedPoolVisible {
			return disabledView(), nil
		}
		scope.Kind = ScopeSharedPool
	}

	var refs []AccountRef
	var err error
	if isPersonal {
		refs, err = s.personalAccounts(ctx, scope)
	} else {
		refs, err = s.accounts(ctx)
	}
	if err != nil {
		return View{}, err
	}
	if len(refs) == 0 {
		return buildView(scope.Kind, nil), nil
	}
	results := s.refreshAccounts(ctx, refs)
	anyGood := false
	var firstErr error
	for _, result := range results {
		anyGood = anyGood || result.hasGood
		if result.err != nil && firstErr == nil {
			firstErr = result.err
		}
	}
	if !anyGood && firstErr != nil {
		if apiErr, ok := asAPIError(firstErr); ok && apiErr.Code == "ROBIN_QUOTA_REFRESH_QUEUE_FULL" {
			return View{}, apiErr
		}
		return View{}, unavailableError(firstErr)
	}
	return buildView(scope.Kind, results), nil
}

func (s *Service) personalAccounts(ctx context.Context, scope Scope) ([]AccountRef, error) {
	if len(scope.AccountIDs) > 0 {
		seen := make(map[string]struct{}, len(scope.AccountIDs))
		refs := make([]AccountRef, 0, len(scope.AccountIDs))
		for _, id := range scope.AccountIDs {
			if !validAccountID(id) {
				return nil, paramError()
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			refs = append(refs, AccountRef{ID: id})
		}
		return refs, nil
	}
	if s.cfg.Scopes == nil {
		return []AccountRef{}, nil
	}
	refs, err := s.cfg.Scopes.ResolveAccounts(ctx, scope.KeyID)
	if err != nil {
		return nil, unavailableError(err)
	}
	return normalizeAccountRefs(refs)
}

// AdminSnapshot 只读已有快照，不触发额度 RPC。
func (s *Service) AdminSnapshot(ctx context.Context) (AdminView, error) {
	if !s.featureEnabled() {
		return AdminView{}, ErrFeatureDisabled
	}
	refs, err := s.accounts(ctx)
	if err != nil {
		return AdminView{}, err
	}
	view := AdminView{SchemaVersion: SchemaVersion, AccountsTotal: len(refs), Accounts: make([]Snapshot, 0, len(refs))}
	now := s.clock.Now()
	for _, ref := range refs {
		snap, found, getErr := s.store.Get(ref.ID)
		if getErr != nil {
			snap = missingSnapshot(ref.ID)
			snap.LastError = errorSummary(now)
			view.Partial = true
		} else if !found {
			snap = missingSnapshot(ref.ID)
			view.Partial = true
		} else {
			raw := normalizeSnapshot(snap)
			raw.AccountID = ref.ID
			s.cacheSnapshot(ref.ID, raw)
			snap = materialize(raw, now, s.cacheTTL())
			if snap.Stale || snap.Partial || !hasLastGood(snap) {
				view.Partial = true
			}
		}
		switch snap.State {
		case StateFresh:
			view.FreshAccounts++
		case StateStale:
			view.StaleAccounts++
		default:
			view.MissingAccounts++
		}
		snap.weight = ref.Weight
		view.Accounts = append(view.Accounts, cloneSnapshot(snap))
		if snap.LastAttemptAt != nil && (view.Usage == nil || view.Usage.LastAttemptAt == nil || snap.LastAttemptAt.After(*view.Usage.LastAttemptAt)) {
			if view.Usage == nil {
				view.Usage = &UsageRefreshSummary{}
			}
			view.Usage.LastAttemptAt = clonePtr(snap.LastAttemptAt)
		}
		if snap.LastSuccessAt != nil && (view.Usage == nil || view.Usage.LastSuccessAt == nil || snap.LastSuccessAt.After(*view.Usage.LastSuccessAt)) {
			if view.Usage == nil {
				view.Usage = &UsageRefreshSummary{}
			}
			view.Usage.LastSuccessAt = clonePtr(snap.LastSuccessAt)
		}
	}
	return view, nil
}

// buildSharedAdminView 仅基于已物化的逐账号快照构建脱敏共享摘要：
// 单账号直接使用其公开窗口；多账号按可比绝对量求和，已识别的 GxuPool 百分比则独立按套餐权重估算。
// AdminSharedViewFromSnapshots 生成管理台用的脱敏共享池摘要；不泄露账号 ID、邮箱或凭据。
func AdminSharedViewFromSnapshots(snaps []Snapshot) View {
	return buildSharedAdminView(snaps)
}

func buildSharedAdminView(snaps []Snapshot) View {
	view := View{SchemaVersion: SchemaVersion, Scope: ScopeSharedPool, State: StateMissing, Source: SourceUnknown, Windows: []Window{}}
	if len(snaps) == 0 {
		return view
	}
	results := make([]accountResult, 0, len(snaps))
	for _, snap := range snaps {
		good := hasLastGood(snap)
		if snap.State == StateFresh || snap.State == StateStale || good {
			results = append(results, accountResult{ref: AccountRef{ID: snap.AccountID, Weight: snap.weight}, snap: snap, hasGood: true})
		} else {
			results = append(results, accountResult{ref: AccountRef{ID: snap.AccountID, Weight: snap.weight}, hasGood: false})
		}
	}
	return buildView(ScopeSharedPool, results)
}

// RunBackground 只有显式启用后才执行周期刷新；调用方负责在设置变化时重启它。
func (s *Service) RunBackground(ctx context.Context) error {
	settings := s.settings()
	if !settings.DCEnabled || !settings.BackgroundRefreshEnabled {
		return nil
	}
	ticker := time.NewTicker(s.refreshInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			settings = s.settings()
			if !settings.DCEnabled || !settings.BackgroundRefreshEnabled {
				continue
			}
			_, _ = s.Refresh(ctx, RefreshRequest{AllEnabled: true})
		}
	}
}

func missingSnapshot(accountID string) Snapshot {
	return Snapshot{
		SchemaVersion: SchemaVersion, Scope: ScopeAccount, AccountID: accountID,
		State: StateMissing, Source: SourceUnknown, Partial: true, Windows: []Window{},
	}
}

func disabledView() View {
	return View{SchemaVersion: SchemaVersion, Scope: ScopeNone, State: StateDisabled, Source: SourceUnknown, Windows: []Window{}}
}

func materialize(snap Snapshot, now time.Time, ttl time.Duration) Snapshot {
	snap = cloneSnapshot(snap)
	for i, w := range snap.Windows {
		if w.Kind == "gxu_usage" && w.ResetAt != nil && !w.ResetAt.After(now) {
			snap.Windows[i].ResetAt = nil
		}
	}
	snap.SchemaVersion = SchemaVersion
	snap.Scope = ScopeAccount
	if snap.Windows == nil {
		snap.Windows = []Window{}
	}
	snap.LastError = sanitizeErrorSummary(snap.LastError)
	if !hasLastGood(snap) {
		snap.State = StateMissing
		snap.Source = SourceUnknown
		snap.AsOf = nil
		snap.LastSuccessAt = nil
		snap.Stale = false
		snap.Partial = true
		return snap
	}
	base := snap.LastSuccessAt
	if base == nil {
		base = snap.AsOf
	}
	if base != nil && now.After(base.Add(ttl)) {
		snap.Stale = true
	}
	if snap.LastError != nil {
		snap.Stale = true
	}
	if snap.Stale {
		snap.State = StateStale
	} else {
		snap.State = StateFresh
	}
	return snap
}

func normalizeSnapshot(snap Snapshot) Snapshot {
	snap = cloneSnapshot(snap)
	snap.SchemaVersion = SchemaVersion
	if snap.Scope == "" {
		snap.Scope = ScopeAccount
	}
	snap.Source = normalizeSource(snap.Source)
	snap.LastError = sanitizeErrorSummary(snap.LastError)
	for i := range snap.Windows {
		snap.Windows[i] = normalizeWindow(snap.Windows[i], i)
		if snap.Windows[i].Semantics != "confirmed" {
			snap.Partial = true
		}
	}
	if len(snap.Windows) == 0 {
		snap.Partial = true
	}
	return snap
}

func normalizeSource(source Source) Source {
	switch source {
	case SourceProvider, SourcePassive, SourceMixed:
		return source
	default:
		return SourceUnknown
	}
}

func normalizeWindow(w Window, index int) Window {
	w = cloneWindow(w)
	w.WindowID = safeToken(w.WindowID, fmt.Sprintf("win_%03d", index+1), 128)
	w.Label = safeLabel(w.Label, fmt.Sprintf("额度窗口 %d", index+1))
	w.Kind = safeToken(w.Kind, "unknown", 64)
	w.Unit = safeToken(w.Unit, "unknown", 64)
	w.Source = normalizeSource(w.Source)
	if w.Semantics != "confirmed" {
		w.Semantics = "unknown"
		w.DurationSeconds = nil
		w.UsedPercent = nil
		w.RemainingPercent = nil
		w.Used = nil
		w.Remaining = nil
		w.Total = nil
		w.ResetAt = nil
		return w
	}
	w.Semantics = "confirmed"
	if w.DurationSeconds != nil && *w.DurationSeconds <= 0 {
		w.DurationSeconds = nil
	}
	w.UsedPercent = validPercent(w.UsedPercent)
	w.RemainingPercent = validPercent(w.RemainingPercent)
	w.Used = validAmount(w.Used)
	w.Remaining = validAmount(w.Remaining)
	w.Total = validAmount(w.Total)
	if w.Total != nil && w.Remaining != nil && *w.Remaining > *w.Total {
		w.Remaining = nil
	}
	if w.Total != nil && w.Used != nil && *w.Used > *w.Total {
		w.Used = nil
	}
	if w.RemainingPercent == nil && w.Remaining != nil && w.Total != nil && *w.Total > 0 {
		value := *w.Remaining * 100 / *w.Total
		w.RemainingPercent = &value
	}
	if w.UsedPercent == nil && w.Used != nil && w.Total != nil && *w.Total > 0 {
		value := *w.Used * 100 / *w.Total
		w.UsedPercent = &value
	}
	return w
}

func validPercent(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) || *value < 0 || *value > 100 {
		return nil
	}
	return clonePtr(value)
}

func validAmount(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) || *value < 0 {
		return nil
	}
	return clonePtr(value)
}

func safeToken(value, fallback string, max int) string {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) {
		return fallback
	}
	runes := []rune(value)
	if len(runes) > max {
		runes = runes[:max]
	}
	return string(runes)
}

func safeLabel(value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" || !utf8.ValidString(value) || strings.Contains(value, "@") {
		return fallback
	}
	runes := []rune(value)
	if len(runes) > 128 {
		runes = runes[:128]
	}
	return string(runes)
}

func buildView(kind ScopeKind, results []accountResult) View {
	view := View{SchemaVersion: SchemaVersion, Scope: kind, State: StateMissing, Source: SourceUnknown, Windows: []Window{}}
	if len(results) == 0 {
		return view
	}
	var earliest *time.Time
	sources := make(map[Source]struct{})
	anyGood, anyMissing, anyStale, partial := false, false, false, false
	accountIDs := make([]string, 0, len(results))
	for _, result := range results {
		accountIDs = append(accountIDs, result.ref.ID)
		if !result.hasGood {
			anyMissing = true
			partial = true
			continue
		}
		anyGood = true
		snap := result.snap
		if snap.AsOf != nil && (earliest == nil || snap.AsOf.Before(*earliest)) {
			earliest = clonePtr(snap.AsOf)
		}
		if snap.Source != SourceUnknown {
			sources[snap.Source] = struct{}{}
		}
		anyStale = anyStale || snap.Stale
		partial = partial || snap.Partial || result.err != nil
	}
	view.AsOf = earliest
	view.Partial = partial
	if len(sources) > 1 {
		view.Source = SourceMixed
	} else {
		for source := range sources {
			view.Source = source
		}
	}
	if !anyGood {
		return view
	}
	view.Stale = anyStale
	view.State = StateFresh
	if anyStale {
		view.State = StateStale
	}

	if len(results) == 1 && results[0].hasGood {
		view.Windows = publicWindows(results[0].snap.Windows, accountIDs)
		return view
	}
	if anyMissing {
		return view
	}
	windows, ok := aggregateWindows(results)
	if !ok {
		view.Partial = true
		return view
	}
	view.Windows = publicWindows(windows, accountIDs)
	return view
}

func publicWindows(windows []Window, accountIDs []string) []Window {
	out := make([]Window, len(windows))
	for i, w := range windows {
		out[i] = cloneWindow(w)
		for _, accountID := range accountIDs {
			if accountID != "" && strings.Contains(out[i].WindowID, accountID) {
				digest := sha256Sum(accountID + "\x00" + out[i].WindowID)
				out[i].WindowID = "win_" + digest[:16]
			}
			if accountID != "" && strings.Contains(out[i].Label, accountID) {
				out[i].Label = "额度窗口"
			}
		}
		if strings.Contains(out[i].Label, "@") {
			out[i].Label = "额度窗口"
		}
	}
	return out
}

func sha256Sum(value string) string {
	// 仅用于脱敏稳定 ID；避免在业务响应中回显内部账号 ID。
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func aggregateWindows(results []accountResult) ([]Window, bool) {
	if len(results) < 2 {
		return []Window{}, false
	}
	first := results[0].snap.Windows
	if len(first) == 0 {
		return []Window{}, false
	}
	aggregated := make([]Window, 0, len(first))
	for _, base := range first {
		matching := []Window{base}
		for _, result := range results[1:] {
			if len(result.snap.Windows) != len(first) {
				return []Window{}, false
			}
			found := false
			for _, candidate := range result.snap.Windows {
				if candidate.WindowID == base.WindowID {
					matching = append(matching, candidate)
					found = true
					break
				}
			}
			if !found {
				return []Window{}, false
			}
		}
		window, ok := aggregateWindow(matching, results)
		if !ok {
			return []Window{}, false
		}
		aggregated = append(aggregated, window)
	}
	return aggregated, true
}

func aggregateWindow(windows []Window, results []accountResult) (Window, bool) {
	base := cloneWindow(windows[0])
	// Plan ratios estimate relative capacity only for matching Gemini Apps windows.
	if base.Kind == "gxu_usage" {
		sum, totalWeight := 0.0, 0.0
		var refNow *time.Time
		for _, r := range results {
			cand := r.snap.ObservedAt
			if cand == nil {
				cand = r.snap.AsOf
			}
			if cand != nil && (refNow == nil || cand.After(*refNow)) {
				refNow = clonePtr(cand)
			}
		}
		var earliestUpcoming *time.Time

		for i, w := range windows {
			weight := float64(results[i].ref.Weight)
			if weight <= 0 {
				return Window{}, false
			}
			if w.Source != SourceProvider || w.WindowID != base.WindowID || w.Label != base.Label || w.Kind != base.Kind || w.Unit != "percent" || w.Semantics != "confirmed" || validPercent(w.UsedPercent) == nil || validPercent(w.RemainingPercent) == nil || math.Abs(*w.UsedPercent+*w.RemainingPercent-100) > 1e-6 {
				return Window{}, false
			}
			sum += *w.UsedPercent * weight
			totalWeight += weight
			if w.ResetAt != nil {
				if refNow == nil || w.ResetAt.After(*refNow) {
					if earliestUpcoming == nil || w.ResetAt.Before(*earliestUpcoming) {
						earliestUpcoming = clonePtr(w.ResetAt)
					}
				}
			}
		}
		used := math.Round(sum*10/totalWeight) / 10
		rem := math.Round((100-used)*10) / 10
		resetAt := earliestUpcoming

		return Window{WindowID: base.WindowID, Label: base.Label, Kind: "plan_weighted", Unit: "percent", Source: SourceProvider, Semantics: "confirmed", UsedPercent: &used, RemainingPercent: &rem, ResetAt: resetAt}, true
	}
	if base.Unit == "unknown" || base.Semantics != "confirmed" || base.Remaining == nil || base.Total == nil || *base.Total <= 0 {
		return Window{}, false
	}
	remaining, total := 0.0, 0.0
	used, usedKnown := 0.0, true
	var reset *time.Time
	resetKnown := true
	for i, w := range windows {
		if w.Unit != base.Unit || w.Semantics != "confirmed" || w.Remaining == nil || w.Total == nil || *w.Total <= 0 || *w.Remaining < 0 || *w.Remaining > *w.Total {
			return Window{}, false
		}
		remaining += *w.Remaining
		total += *w.Total
		if w.Used == nil {
			usedKnown = false
		} else {
			used += *w.Used
		}
		if i == 0 {
			reset = clonePtr(w.ResetAt)
		} else if !sameTime(reset, w.ResetAt) {
			resetKnown = false
		}
	}
	base.Remaining = &remaining
	base.Total = &total
	base.Used = nil
	if usedKnown {
		base.Used = &used
	}
	base.UsedPercent = nil
	value := remaining * 100 / total
	base.RemainingPercent = &value
	base.ResetAt = nil
	if resetKnown {
		base.ResetAt = reset
	}
	sourceSet := make(map[Source]struct{})
	for _, w := range windows {
		sourceSet[w.Source] = struct{}{}
	}
	base.Source = SourceMixed
	if len(sourceSet) == 1 {
		base.Source = windows[0].Source
	}
	return base, true
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
