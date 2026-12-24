package conversations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Service struct {
	repo      Repository
	protector Protector
	upstream  KnownConversationGateway
	cfg       Config
	clock     Clock

	mu         sync.Mutex
	active     map[string]bool
	account    map[string]int
	healthy    bool
	unhealthy  error
	stopped    bool
	stopCtx    context.Context
	stopCancel context.CancelFunc
	wg         sync.WaitGroup

	immediateMu sync.RWMutex
	immediateFn func(ctx context.Context, accountID, conversationID string, cacheKept bool)

	// generating 标记正在执行删除的会话（A 的生成适配或测试注入），使预览/新任务 fail-closed。
	genMu      sync.Mutex
	generating map[string]int
}

// MarkGenerating 标记指定账号会话处于活跃生成中；预览/任务 Inspect 会返回 Generating=true 而跳过候选。
// 返回的释放函数必须被调用一次，可重复调用安全。
func (s *Service) MarkGenerating(accountID, conversationID string) func() {
	if s == nil || accountID == "" || conversationID == "" {
		return func() {}
	}
	key := accountID + "/" + conversationID
	s.genMu.Lock()
	if s.generating == nil {
		s.generating = make(map[string]int)
	}
	s.generating[key]++
	s.genMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.genMu.Lock()
			if n := s.generating[key]; n > 1 {
				s.generating[key] = n - 1
			} else {
				delete(s.generating, key)
			}
			s.genMu.Unlock()
		})
	}
}

func (s *Service) isGenerating(accountID, conversationID string) bool {
	if s == nil {
		return false
	}
	s.genMu.Lock()
	defer s.genMu.Unlock()
	return s.generating[accountID+"/"+conversationID] > 0
}

// IsGenerating 只读查询某账号会话是否正在生成，供缓存保护适配器合并保护状态。
func (s *Service) IsGenerating(accountID, conversationID string) bool {
	return s.isGenerating(accountID, conversationID)
}

// MarkImmediateCleanup 注册旧非缓存会话即时清理回调；台账钩子在取得可信会话 ID 后调用，供 A 复用许可/去重。
func (s *Service) MarkImmediateCleanup(fn func(ctx context.Context, accountID, conversationID string, cacheKept bool)) {
	if s == nil {
		return
	}
	s.immediateMu.Lock()
	s.immediateFn = fn
	s.immediateMu.Unlock()
}

func (s *Service) notifyImmediate(ctx context.Context, accountID, conversationID string, cacheKept bool) {
	if s == nil {
		return
	}
	s.immediateMu.RLock()
	fn := s.immediateFn
	s.immediateMu.RUnlock()
	if fn != nil {
		fn(ctx, accountID, conversationID, cacheKept)
	}
}

func NewService(repo Repository, protector Protector, upstream KnownConversationGateway, cfg Config, clock Clock) *Service {
	if repo == nil {
		repo = NewMemoryRepository()
	}
	if clock == nil {
		clock = SystemClock{}
	}
	if cfg.Now != nil {
		clock = NewClock(cfg.Now)
	}
	cfg = cfg.normalized()
	stopCtx, stopCancel := context.WithCancel(context.Background())
	s := &Service{
		repo:       repo,
		protector:  protector,
		upstream:   upstream,
		cfg:        cfg,
		clock:      clock,
		active:     make(map[string]bool),
		account:    make(map[string]int),
		healthy:    true,
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
	}
	s.recoverOnStartup()
	return s
}

// Shutdown 停止派发新清理项，等待在途项在 ctx 期限内完成；超时后取消在途请求并等待收尾落盘。
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		s.stopCancel()
		return nil
	case <-ctx.Done():
		s.stopCancel()
		grace := time.NewTimer(time.Second)
		defer grace.Stop()
		select {
		case <-done:
		case <-grace.C:
		}
		return ctx.Err()
	}
}

func (s *Service) recoverOnStartup() {
	ctx := context.Background()
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(ctx)
	if err != nil {
		return
	}
	changed := false
	now := s.now()
	for id, job := range state.Jobs {
		if job.State.Terminal() {
			continue
		}
		switch job.State {
		case JobQueued, JobRunning, JobCancelling:
			job.State = JobNeedsReview
			job.ReviewRequired = true
			job.ErrorClass = "restart_unknown"
			job.UpdatedAt = now
			job.Transitioned = false
			state.Jobs[id] = job
			changed = true
		case JobNeedsReview:
			if !job.ReviewRequired {
				job.ReviewRequired = true
				state.Jobs[id] = job
				changed = true
			}
		default:
			continue
		}
		for _, item := range job.Items {
			if !item.Dispatched || item.Result != "" {
				continue
			}
			key := recordKey(item.AccountID, item.ConversationID)
			rec, ok := state.Records[key]
			if !ok || rec.CleanupState == CleanupConfirmed || rec.CleanupState == CleanupAbsent {
				continue
			}
			if rec.CleanupState != CleanupUnknown || !rec.CleanupPending {
				rec.CleanupState = CleanupUnknown
				rec.CleanupPending = true
				if rec.LastErrorClass == "" {
					rec.LastErrorClass = "restart_unknown"
				}
				state.Records[key] = rec
				changed = true
			}
		}
	}
	if changed {
		_ = s.persistLocked(ctx, state)
	}
}

func (s *Service) now() time.Time { return s.clock.Now().UTC() }

func (s *Service) load(ctx context.Context) (State, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(ctx)
}

func (s *Service) loadLocked(ctx context.Context) (State, error) {
	if s.unhealthy != nil {
		return State{}, s.unhealthy
	}
	state, err := s.repo.Load(ctx)
	if err != nil {
		s.healthy = false
		s.unhealthy = err
		return State{}, err
	}
	return state, nil
}

func (s *Service) markUnhealthy() {
	s.markUnhealthyWithError(ErrPersistenceUnhealthy)
}

func (s *Service) markUnhealthyWithError(err error) {
	if err == nil {
		err = ErrPersistenceUnhealthy
	}
	s.mu.Lock()
	s.healthy = false
	s.unhealthy = err
	s.mu.Unlock()
}

func (s *Service) isHealthy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthy && s.unhealthy == nil
}

// Healthy 报告对话台账/任务持久化是否健康（供管理端展示禁用原因，不含私有错误正文）。
func (s *Service) Healthy() bool {
	if s == nil {
		return false
	}
	return s.isHealthy()
}

// ListAudits 返回按时间保留期裁剪后的审计副本（供管理端只读查看）。
func (s *Service) ListAudits(ctx context.Context) ([]AuditEvent, error) {
	return s.AuditEvents(ctx)
}

const (
	principalAdminConsole = "admin_console"
	principalScheduler    = "scheduler"
	maxRetainedJobs       = 100
	maxExpiredPreviews    = 64
	previewPruneGrace     = time.Hour
)

func canAccessJob(p Principal, job Job) bool {
	if p.AdminID == "" {
		return false
	}
	return job.PrincipalID == p.AdminID || (p.AdminID == principalAdminConsole && job.PrincipalID == principalScheduler)
}

// ListJobs 返回当前管理员可见的任务快照（按更新时间倒序），供任务页刷新后恢复。
func (s *Service) ListJobs(ctx context.Context, p Principal) ([]Job, error) {
	if p.AdminID == "" {
		return nil, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	state, err := s.load(ctx)
	if err != nil {
		return nil, wrappedPersist(err)
	}
	out := make([]Job, 0, len(state.Jobs))
	for _, job := range state.Jobs {
		if !canAccessJob(p, job) {
			continue
		}
		job.Transitioned = false
		out = append(out, cloneJob(job))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].JobID < out[j].JobID
	})
	return out, nil
}

func (s *Service) limits() (int, time.Duration) {
	if s.cfg.Limits != nil {
		q, d := s.cfg.Limits()
		if q >= 1 && q <= MaxQueueSize && d > 0 {
			return q, d
		}
	}
	return s.cfg.QueueSize, s.cfg.AuditRetention
}

func (s *Service) mutate(ctx context.Context, fn func(state *State) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := s.loadLocked(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	_, retention := s.limits()
	pruneAudits(&state, now, retention)
	if fnErr := fn(&state); fnErr != nil {
		if errors.Is(fnErr, errIdentityChanged) {
			state.TrackingComplete = false
			state.TrackingHealth = "tracking_incomplete"
			if pErr := s.persistLocked(ctx, state); pErr != nil {
				return pErr
			}
		}
		return fnErr
	}
	pruneAudits(&state, now, retention)
	return s.persistLocked(ctx, state)
}

func (s *Service) persistLocked(ctx context.Context, state State) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, retention := s.limits()
	pruneState(&state, s.now(), retention)
	if err := s.repo.Save(ctx, state); err != nil {
		s.healthy = false
		s.unhealthy = err
		return err
	}
	return nil
}

func isPrunableJob(job Job) bool {
	if job.State == JobQueued || job.State == JobRunning || job.State == JobCancelling {
		return false
	}
	for _, item := range job.Items {
		if item.Dispatched || item.Result == "" {
			return false
		}
	}
	return true
}

func isRoutineAcceptedJob(job Job) bool {
	if job.State != JobNeedsReview {
		return false
	}
	if job.ErrorClass != "" && job.ErrorClass != "accepted" {
		return false
	}
	if job.Counts[ResultFailedRetryable] > 0 || job.Counts[ResultFailedPermanent] > 0 || job.Counts[ResultUnknown] > 0 {
		return false
	}
	return job.Counts[ResultAcceptedUnconfirm] > 0
}

func jobSortTime(job Job) time.Time {
	if !job.UpdatedAt.IsZero() {
		return job.UpdatedAt
	}
	return job.CreatedAt
}

func pruneState(state *State, now time.Time, retention time.Duration) {
	if state == nil {
		return
	}
	pruneAudits(state, now, retention)
	// 1) 按保留期与数量上限裁剪已结束或无未派发项的历史任务（正在执行/待派发任务永不裁剪）。
	if len(state.Jobs) > 0 {
		if retention > 0 {
			cutoff := now.Add(-retention)
			for id, job := range state.Jobs {
				if !isPrunableJob(job) {
					continue
				}
				ts := jobSortTime(job)
				if !ts.IsZero() && ts.Before(cutoff) {
					delete(state.Jobs, id)
				}
			}
		}
		if len(state.Jobs) > maxRetainedJobs {
			type jobRef struct {
				id      string
				routine bool
				at      time.Time
			}
			prunable := make([]jobRef, 0, len(state.Jobs))
			for id, job := range state.Jobs {
				if !isPrunableJob(job) {
					continue
				}
				prunable = append(prunable, jobRef{
					id:      id,
					routine: job.State.Terminal() || isRoutineAcceptedJob(job),
					at:      jobSortTime(job),
				})
			}
			sort.Slice(prunable, func(i, j int) bool {
				if prunable[i].routine != prunable[j].routine {
					return prunable[i].routine
				}
				if !prunable[i].at.Equal(prunable[j].at) {
					return prunable[i].at.Before(prunable[j].at)
				}
				return prunable[i].id < prunable[j].id
			})
			excess := len(state.Jobs) - maxRetainedJobs
			for i := 0; i < len(prunable) && excess > 0; i++ {
				delete(state.Jobs, prunable[i].id)
				excess--
			}
		}
	}
	// 2) 同步移除指向已裁剪任务的幂等记录，防止残留孤儿记录触发持久化健康报错。
	for key, rec := range state.Idempotency {
		if _, ok := state.Jobs[rec.JobID]; !ok {
			delete(state.Idempotency, key)
		}
	}
	// 3) 清理未被任何存活任务引用且已过宽限期的过期预览，同时对未引用过期预览施加上限。
	if len(state.Previews) > 0 {
		referenced := make(map[string]bool, len(state.Jobs))
		for _, job := range state.Jobs {
			if job.PreviewID != "" {
				referenced[job.PreviewID] = true
			}
		}
		type prevRef struct {
			id string
			at time.Time
		}
		expiredUnref := make([]prevRef, 0)
		for id, prev := range state.Previews {
			if referenced[id] || prev.ExpiresAt.IsZero() {
				continue
			}
			if now.After(prev.ExpiresAt.Add(previewPruneGrace)) {
				delete(state.Previews, id)
				continue
			}
			if !now.Before(prev.ExpiresAt) {
				expiredUnref = append(expiredUnref, prevRef{id: id, at: prev.ExpiresAt})
			}
		}
		if len(expiredUnref) > maxExpiredPreviews {
			sort.Slice(expiredUnref, func(i, j int) bool {
				if !expiredUnref[i].at.Equal(expiredUnref[j].at) {
					return expiredUnref[i].at.Before(expiredUnref[j].at)
				}
				return expiredUnref[i].id < expiredUnref[j].id
			})
			excess := len(expiredUnref) - maxExpiredPreviews
			for i := 0; i < excess; i++ {
				delete(state.Previews, expiredUnref[i].id)
			}
		}
	}
	// 4) 当已确认清理完毕（confirmed/already_absent）的历史记录超过容量上限且超过保留期时安全裁剪，
	// 始终保留未清理、在途、unknown 和被活任务引用的记录，不破坏防重语义。
	const maxRetainedConfirmedRecords = 10000
	if retention > 0 && len(state.Records) > maxRetainedConfirmedRecords {
		cutoff := now.Add(-retention)
		referencedRecs := make(map[string]bool)
		for _, job := range state.Jobs {
			for _, item := range job.Items {
				referencedRecs[recordKey(item.AccountID, item.ConversationID)] = true
			}
		}
		type recRef struct {
			key string
			at  time.Time
		}
		prunableRecs := make([]recRef, 0)
		for k, rec := range state.Records {
			if referencedRecs[k] || rec.CleanupPending || rec.Active {
				continue
			}
			if rec.CleanupState != CleanupConfirmed && rec.CleanupState != CleanupAbsent {
				continue
			}
			ts := rec.FirstObservedAt
			if rec.LastCleanupAt != nil && rec.LastCleanupAt.After(ts) {
				ts = *rec.LastCleanupAt
			}
			if !ts.IsZero() && ts.Before(cutoff) {
				prunableRecs = append(prunableRecs, recRef{key: k, at: ts})
			}
		}
		if len(prunableRecs) > 0 {
			sort.Slice(prunableRecs, func(i, j int) bool {
				if !prunableRecs[i].at.Equal(prunableRecs[j].at) {
					return prunableRecs[i].at.Before(prunableRecs[j].at)
				}
				return prunableRecs[i].key < prunableRecs[j].key
			})
			excess := len(state.Records) - maxRetainedConfirmedRecords
			for i := 0; i < len(prunableRecs) && excess > 0; i++ {
				delete(state.Records, prunableRecs[i].key)
				excess--
			}
		}
	}
}

func pruneAudits(state *State, now time.Time, retention time.Duration) {
	if retention <= 0 || len(state.Audits) == 0 {
		return
	}
	cutoff := now.Add(-retention)
	kept := make([]AuditEvent, 0, len(state.Audits))
	for _, event := range state.Audits {
		if !event.At.Before(cutoff) {
			kept = append(kept, event)
		}
	}
	state.Audits = kept
}

func (s *Service) inspect(ctx context.Context, accountID, conversationID string) (Protection, error) {
	if s.protector == nil {
		return Protection{}, errors.New("protector is not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	protection, err := s.protector.Inspect(ctx, accountID, conversationID)
	if err != nil {
		return Protection{}, err
	}
	if s.isGenerating(accountID, conversationID) {
		protection.Generating = true
	}
	return protection, nil
}

func validateIdempotencyKey(key string) error {
	if len(key) < 16 || len(key) > 128 {
		return errParam("Idempotency-Key must be 16 to 128 printable ASCII characters")
	}
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return errParam("Idempotency-Key must contain printable ASCII characters only")
		}
	}
	return nil
}

func idempotencyHash(principalID, previewID, key string) string {
	raw, _ := json.Marshal(struct {
		PrincipalID    string `json:"principal_id"`
		PreviewID      string `json:"preview_id"`
		IdempotencyKey string `json:"idempotency_key"`
	}{principalID, previewID, key})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// requestBodyHash 规范化请求正文摘要，用于判定同幂等键是否对应不同请求正文。
func requestBodyHash(req CreateJobRequest) string {
	accountIDs := append([]string(nil), req.Confirm.AccountIDs...)
	sort.Strings(accountIDs)
	raw, _ := json.Marshal(struct {
		PreviewID      string   `json:"preview_id"`
		Mode           string   `json:"mode"`
		CandidateCount int      `json:"candidate_count"`
		AccountIDs     []string `json:"account_ids"`
		Acknowledge    string   `json:"acknowledge"`
	}{req.PreviewID, req.Confirm.Mode, req.Confirm.CandidateCount, accountIDs, req.Confirm.Acknowledge})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func idempotencyKeyHash(principalID, previewID, key, bodyHash string) string {
	raw, _ := json.Marshal(struct {
		Base string `json:"base"`
		Body string `json:"body"`
	}{idempotencyHash(principalID, previewID, key), bodyHash})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func deriveItemIdempotencyKey(jobID, accountID, conversationID string, attempt int) string {
	if attempt < 1 {
		attempt = 1
	}
	raw, _ := json.Marshal([]any{jobID, accountID, conversationID, attempt})
	sum := sha256.Sum256(raw)
	return "robin_conv_" + hex.EncodeToString(sum[:])
}

func deriveReceipt(jobID, accountID, conversationID, key string) string {
	raw := []byte(jobID + "\x00" + accountID + "\x00" + conversationID + "\x00" + key)
	sum := sha256.Sum256(raw)
	return "r_" + hex.EncodeToString(sum[:16])
}

func equalIDs(a, b []string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	left := append([]string(nil), a...)
	right := append([]string(nil), b...)
	sort.Strings(left)
	sort.Strings(right)
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func (s *Service) CreateJob(ctx context.Context, p Principal, req CreateJobRequest, idempotencyKey string) (Job, error) {
	if p.AdminID == "" {
		return Job{}, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	if !s.cfg.enabled() {
		return Job{}, errFeatureDisabled()
	}
	if req.Confirm.Mode == ModeAll {
		return Job{}, errAllUnavailable()
	}
	if err := validateIdempotencyKey(idempotencyKey); err != nil {
		return Job{}, err
	}
	if req.PreviewID == "" {
		return Job{}, errParam("preview_id is required")
	}
	if req.Confirm.Mode != ModeGateway {
		return Job{}, errParam("confirm.mode must be gateway")
	}
	if req.Confirm.Acknowledge != DeleteAcknowledge {
		return Job{}, errParam("confirm acknowledge text does not match")
	}
	hash := idempotencyKeyHash(p.AdminID, req.PreviewID, idempotencyKey, requestBodyHash(req))
	s.mu.Lock()
	var shouldDispatch string
	job, err := func() (Job, error) {
		defer s.mu.Unlock()
		if s.stopped {
			return Job{}, errFeatureDisabled()
		}
		if err := ctx.Err(); err != nil {
			return Job{}, err
		}
		state, err := s.loadLocked(ctx)
		if err != nil {
			return Job{}, wrappedPersist(err)
		}
		if existing, ok := state.Idempotency[p.AdminID+"|"+idempotencyKey]; ok {
			if existing.Hash != hash {
				return Job{}, errIdemConflict()
			}
			j, ok := state.Jobs[existing.JobID]
			if !ok {
				s.healthy = false
				s.unhealthy = ErrPersistenceUnhealthy
				return Job{}, errPersistence(ErrPersistenceUnhealthy)
			}
			if j.State == JobQueued {
				shouldDispatch = j.JobID
			}
			return cloneJob(j), nil
		}
		preview, ok := state.Previews[req.PreviewID]
		if !ok {
			return Job{}, errPreviewNotFound()
		}
		if preview.Mode == ModeAll {
			return Job{}, errAllUnavailable()
		}
		if preview.PrincipalID != p.AdminID {
			return Job{}, newAPIError(403, "ROBIN_SCOPE_FORBIDDEN", "preview belongs to another administrator", false)
		}
		now := s.now()
		if !now.Before(preview.ExpiresAt) {
			return Job{}, errPreviewExpired()
		}
		if !equalIDs(req.Confirm.AccountIDs, preview.Filters.AccountIDs) {
			return Job{}, errPreviewConflict()
		}
		if req.Confirm.CandidateCount != len(preview.Candidates) {
			return Job{}, errPreviewConflict()
		}
		if preview.SettingsVersion != s.cfg.version() || !state.TrackingComplete {
			return Job{}, errPreviewConflict()
		}
		if !preview.Complete {
			return Job{}, errIncompleteLedger()
		}
		currentVersion, protections, inspectFailed, err := s.computeListingVersionLocked(ctx, state, preview.Filters)
		if err != nil || inspectFailed || currentVersion != preview.ListingVersion {
			return Job{}, errPreviewConflict()
		}
		for _, account := range preview.Accounts {
			stored, ok := state.Accounts[account.AccountID]
			if !ok || !stored.IdentityVerified || stored.Subject == "" || stored.Subject != account.Subject || stored.AccountID != account.AccountID {
				state.TrackingComplete = false
				state.TrackingHealth = "tracking_incomplete"
				_ = s.persistLocked(ctx, state)
				return Job{}, errPreviewConflict()
			}
			if !stored.TrackingComplete {
				return Job{}, errIncompleteLedger()
			}
		}
		for _, candidate := range preview.Candidates {
			key := recordKey(candidate.AccountID, candidate.ConversationID)
			protection := protections[key]
			if protection.Protected() {
				return Job{}, errPreviewConflict()
			}
			record, ok := state.Records[key]
			allowedRetry := preview.SourceJobID != "" && record.CleanupState == CleanupBlocked
			if !ok || record.Origin != OriginGateway || record.Evidence != EvidenceGatewayCreated ||
				record.CleanupPending || !record.TrackingComplete || (record.CleanupState != CleanupNone && !allowedRetry) ||
				record.ExpectedSubject != candidate.ExpectedSubject {
				return Job{}, errPreviewConflict()
			}
		}
		if limit, _ := s.limits(); activeCount(state.Jobs) >= limit {
			return Job{}, errQueueFull()
		}
		job := Job{
			JobID:           newID("job"),
			PreviewID:       preview.PreviewID,
			PrincipalID:     p.AdminID,
			Mode:            ModeGateway,
			State:           JobQueued,
			FiltersHash:     preview.FiltersHash,
			ListingVersion:  preview.ListingVersion,
			CreatedAt:       now,
			UpdatedAt:       now,
			Items:           make([]JobItem, 0, len(preview.Candidates)),
			Counts:          emptyJobCounts(len(preview.Candidates)),
			Accounts:        make([]AccountProgress, 0, len(preview.Accounts)),
			IdempotencyKey:  idempotencyKey,
			IdempotencyHash: hash,
			SourceJobID:     preview.SourceJobID,
		}
		for _, account := range preview.Accounts {
			job.Accounts = append(job.Accounts, AccountProgress{
				AccountID: account.AccountID,
				Subject:   account.Subject,
				Counts:    emptyItemCounts(),
			})
		}
		for _, candidate := range preview.Candidates {
			job.Items = append(job.Items, JobItem{
				AccountID:       candidate.AccountID,
				ConversationID:  candidate.ConversationID,
				ExpectedSubject: candidate.ExpectedSubject,
				ListingVersion:  preview.ListingVersion,
				Generation:      candidate.Generation,
				Attempt:         0,
				NotBefore:       cloneTime(candidate.NotBefore),
			})
		}
		state.Jobs[job.JobID] = job
		state.Idempotency[p.AdminID+"|"+idempotencyKey] = IdempotencyRecord{Hash: hash, JobID: job.JobID}
		state.Audits = append(state.Audits, AuditEvent{
			EventID:        newID("evt"),
			JobID:          job.JobID,
			PrincipalID:    p.AdminID,
			Mode:           ModeGateway,
			Action:         "job_created",
			Result:         string(JobQueued),
			At:             now,
			ListingVersion: job.ListingVersion,
		})
		if err := s.persistLocked(ctx, state); err != nil {
			return Job{}, wrappedPersist(err)
		}
		shouldDispatch = job.JobID
		return cloneJob(job), nil
	}()
	if err != nil {
		return Job{}, err
	}
	if shouldDispatch != "" {
		// 后台任务绑定服务生命周期上下文，脱离单次 HTTP 请求，在优雅停机时可被统一取消与等待。
		s.mu.Lock()
		s.dispatchLocked(s.stopCtx, shouldDispatch)
		s.mu.Unlock()
	}
	return job, nil
}

func emptyItemCounts() map[string]int {
	return map[string]int{
		ResultConfirmed:         0,
		ResultAlreadyAbsent:     0,
		ResultAcceptedUnconfirm: 0,
		ResultSkippedProtected:  0,
		ResultFailedRetryable:   0,
		ResultFailedPermanent:   0,
		ResultUnknown:           0,
	}
}

func emptyJobCounts(candidates int) map[string]int {
	counts := emptyItemCounts()
	counts["candidates"] = candidates
	return counts
}

func activeCount(jobs map[string]Job) int {
	count := 0
	for _, job := range jobs {
		if job.State == JobQueued || job.State == JobRunning || job.State == JobCancelling {
			count++
		}
	}
	return count
}

var errQueuePaused = errors.New("cleanup queue paused")

// ResumeQueue only wakes live jobs. Interrupted jobs require manual review.
func (s *Service) ResumeQueue() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || !s.cfg.enabled() {
		return
	}
	state, err := s.loadLocked(s.stopCtx)
	if err != nil {
		return
	}
	for id, j := range state.Jobs {
		if j.State == JobQueued || j.State == JobRunning {
			s.dispatchLocked(s.stopCtx, id)
		}
	}
}

func (s *Service) dispatchLocked(ctx context.Context, jobID string) {
	if !s.cfg.enabled() || s.unhealthy != nil || s.stopped || ctx == nil || ctx.Err() != nil {
		return
	}
	state, err := s.loadLocked(ctx)
	if err != nil {
		return
	}
	job, ok := state.Jobs[jobID]
	if !ok || (job.State != JobQueued && job.State != JobRunning) {
		return
	}
	for idx, item := range job.Items {
		if item.Result != "" || item.Dispatched {
			continue
		}
		if item.AccountID != "" && jobAccountReviewNeeded(job, item.AccountID) {
			continue
		}
		if s.activeCountForJobLocked(jobID) >= s.cfg.MaxWorkers {
			return
		}
		refKey := job.PrincipalID + "|" + item.AccountID
		if s.account[refKey] > 0 {
			continue
		}
		itemKey := jobID + "\x00" + item.AccountID + "\x00" + strconv.Itoa(idx)
		if s.active[itemKey] {
			continue
		}
		s.active[itemKey] = true
		s.account[refKey]++
		s.wg.Add(1)
		go s.executeItem(ctx, jobID, item.AccountID, item.ConversationID, idx, refKey, itemKey)
	}
	// A job may only run up to MaxWorkers items concurrently; as soon as one
	// worker completes its slot, dispatchLocked is invoked by executeItem to
	// refill the slot.
}

func (s *Service) accountReviewLocked(jobID, accountID string) bool {
	state, err := s.loadLocked(context.Background())
	if err != nil {
		return true
	}
	job, ok := state.Jobs[jobID]
	if !ok {
		return true
	}
	return jobAccountReviewNeeded(job, accountID)
}

func jobAccountReviewNeeded(job Job, accountID string) bool {
	for _, item := range job.Items {
		if item.AccountID == accountID && (item.ErrorClass == "permission_denied" || item.ErrorClass == "identity_mismatch" || item.ErrorClass == "account_stopped") {
			return true
		}
	}
	return false
}

func (s *Service) activeCountForJobLocked(jobID string) int {
	count := 0
	for key := range s.active {
		if strings.HasPrefix(key, jobID+"\x00") {
			count++
		}
	}
	return count
}

func (s *Service) executeItem(parent context.Context, jobID, accountID, conversationID string, idx int, refKey, itemKey string) {
	defer func() {
		s.mu.Lock()
		delete(s.active, itemKey)
		if s.account[refKey] > 0 {
			s.account[refKey]--
		}
		// 释放占位后在同一把锁内补派发剩余项，避免其他 worker 已将任务推进到 needs_review/终态后遗留未派发项。
		s.dispatchLocked(s.stopCtx, jobID)
		s.mu.Unlock()
		s.wg.Done()
	}()
	s.runItem(parent, jobID, idx, accountID, conversationID)
}

func (s *Service) runItem(ctx context.Context, jobID string, idx int, accountID, conversationID string) {
	state, err := s.load(ctx)
	if err != nil {
		return
	}
	job, ok := state.Jobs[jobID]
	if !ok || (job.State != JobRunning && job.State != JobQueued) {
		return
	}
	itemIndex := idx
	if itemIndex < 0 || itemIndex >= len(job.Items) {
		return
	}
	item := job.Items[itemIndex]
	if item.AccountID != accountID || item.ConversationID != conversationID || item.Result != "" || item.Dispatched {
		return
	}
	if !s.isHealthy() {
		s.finishItem(ctx, jobID, itemIndex, ResultUnknown, "persistence_unknown", "", 0, nil)
		return
	}
	record, exists := state.Records[recordKey(accountID, conversationID)]
	if !exists || record.Origin != OriginGateway || record.Evidence != EvidenceGatewayCreated ||
		!record.TrackingComplete || record.ExpectedSubject != item.ExpectedSubject {
		s.finishItem(ctx, jobID, itemIndex, ResultFailedPermanent, "ledger_changed", "", 0, nil)
		return
	}
	account, ok := state.Accounts[accountID]
	if !ok || !account.IdentityVerified || account.Subject == "" || account.Subject != item.ExpectedSubject || !account.TrackingComplete {
		s.finishItem(ctx, jobID, itemIndex, ResultFailedPermanent, "identity_changed", "", 0, nil)
		return
	}
	protection, err := s.inspect(ctx, accountID, conversationID)
	if err != nil {
		s.finishItem(ctx, jobID, itemIndex, ResultUnknown, "protection_unknown", "", 0, nil)
		return
	}
	if protection.Protected() {
		s.finishItem(ctx, jobID, itemIndex, ResultSkippedProtected, "protected", "", 0, nil)
		return
	}
	permit := Permit{
		AccountID:      item.AccountID,
		ConversationID: item.ConversationID,
		ListingVersion: item.ListingVersion,
		Generation:     item.Generation,
	}
	if item.Attempt > 0 && protection.Generation > 0 {
		permit.Generation = protection.Generation
	}
	if s.protector == nil {
		s.finishItem(ctx, jobID, itemIndex, ResultFailedPermanent, "protector_unavailable", "", 0, nil)
		return
	}
	acquired, err := s.protector.Acquire(ctx, permit)
	if err != nil {
		s.finishItem(ctx, jobID, itemIndex, ResultUnknown, "acquire_unknown", "", 0, nil)
		return
	}
	if !acquired {
		s.finishItem(ctx, jobID, itemIndex, ResultSkippedProtected, "protected", "", 0, nil)
		return
	}
	released := false
	release := func(keep bool) {
		if released {
			return
		}
		released = true
		relCtx := ctx
		if relCtx == nil || relCtx.Err() != nil {
			relCtx = context.Background()
		}
		if err := s.protector.Release(relCtx, permit, keep); err != nil {
			s.markUnhealthyWithError(err)
		}
	}
	if s.upstream == nil {
		release(false)
		s.finishItem(ctx, jobID, itemIndex, ResultFailedPermanent, "upstream_unavailable", "", 0, nil)
		return
	}
	attempt := item.Attempt + 1
	if attempt > MaxAttempts {
		release(false)
		s.finishItem(ctx, jobID, itemIndex, ResultFailedPermanent, "max_attempts", "", 0, nil)
		return
	}
	key := deriveItemIdempotencyKey(jobID, accountID, conversationID, attempt)
	req := DeleteRequest{
		AccountID:       accountID,
		ExpectedSubject: item.ExpectedSubject,
		ConversationID:  conversationID,
		ListingVersion:  item.ListingVersion,
		IdempotencyKey:  key,
	}
	if err := s.updateItemDispatch(ctx, jobID, itemIndex, attempt, true); err != nil {
		release(false)
		if errors.Is(err, errQueuePaused) {
			return
		}
		s.finishItem(ctx, jobID, itemIndex, ResultSkippedProtected, "dispatch_blocked", "", 0, nil)
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.RequestTimeout)
	result, deleteErr := s.upstream.DeleteKnown(callCtx, req)
	cancel()
	classification, errorClass := s.classifyDeleteResult(req, result, deleteErr)
	finishCtx := ctx
	var finishCancel context.CancelFunc
	if finishCtx == nil || finishCtx.Err() != nil {
		finishCtx, finishCancel = context.WithTimeout(context.Background(), 2*time.Second)
		defer finishCancel()
	}
	receipt := result.Receipt
	retryAfter := 0
	var retryAt *time.Time
	if classification == ResultFailedRetryable {
		delay := s.cfg.RetryBaseDelay * time.Duration(1<<minInt(attempt-1, 4))
		var adapterErr AdapterError
		if errors.As(deleteErr, &adapterErr) && adapterErr.Kind() == ErrRateLimited && adapterErr.RetryAfter() > 0 {
			delay = adapterErr.RetryAfter()
		}
		if delay > s.cfg.RetryMaxDelay {
			delay = s.cfg.RetryMaxDelay
		}
		if delay < 0 {
			delay = 0
		}
		retryAfter = int((delay + time.Second - time.Nanosecond) / time.Second)
		target := s.now().Add(delay)
		retryAt = &target
	}
	if classification == ResultConfirmed || classification == ResultAlreadyAbsent {
		if err := s.protector.Confirm(finishCtx, permit); err != nil {
			release(true)
			s.finishItem(finishCtx, jobID, itemIndex, ResultUnknown, "protector_confirm_unknown", receipt, 0, nil)
			return
		}
		release(false)
	} else if classification == ResultFailedRetryable || classification == ResultSkippedProtected || classification == ResultFailedPermanent {
		release(false)
	} else {
		release(true)
	}
	s.finishItem(finishCtx, jobID, itemIndex, classification, errorClass, receipt, retryAfter, retryAt)
}

func (s *Service) updateItemDispatch(ctx context.Context, jobID string, idx, attempt int, dispatched bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errJobConflict()
	}
	if !s.cfg.enabled() {
		return errQueuePaused
	}
	state, err := s.loadLocked(ctx)
	if err != nil {
		return err
	}
	job, ok := state.Jobs[jobID]
	if !ok || job.State.Terminal() || job.State == JobCancelling || job.State == JobNeedsReview {
		return errJobConflict()
	}
	if idx < 0 || idx >= len(job.Items) {
		return errJobConflict()
	}
	if job.Items[idx].Result != "" || job.Items[idx].Dispatched {
		return errJobConflict()
	}
	now := s.now()
	job.State = JobRunning
	job.Items[idx].Attempt = attempt
	job.Items[idx].Dispatched = dispatched
	job.UpdatedAt = now
	state.Jobs[jobID] = job
	if dispatched {
		key := recordKey(job.Items[idx].AccountID, job.Items[idx].ConversationID)
		rec, exists := state.Records[key]
		if !exists || rec.Active || !rec.TrackingComplete || rec.ExpectedSubject != job.Items[idx].ExpectedSubject || (rec.CleanupState != CleanupNone && rec.CleanupState != CleanupBlocked && !(attempt > 1 && rec.CleanupState == CleanupUnknown && rec.CleanupPending)) {
			return errJobConflict()
		}
		{
			if job.PrincipalID == "scheduler" {
				preview, ok := state.Previews[job.PreviewID]
				f := preview.Filters
				if !ok || preview.SettingsVersion != s.cfg.version() || f.From == nil || f.To == nil || !rec.FirstObservedAt.After(*f.From) || rec.LastActivityAt == nil || !rec.LastActivityAt.Before(*f.To) || rec.Attempts > 0 || rec.LastCleanupAt != nil || rec.CleanupState != CleanupNone {
					return errJobConflict()
				}
			}
			rec.CleanupState = CleanupUnknown
			rec.CleanupPending = true
			if attempt > rec.Attempts {
				rec.Attempts = attempt
			}
			rec.LastCleanupAt = &now
			state.Records[key] = rec
		}
	}
	return s.persistLocked(ctx, state)
}

func (s *Service) classifyDeleteResult(req DeleteRequest, result DeleteResult, deleteErr error) (string, string) {
	if deleteErr != nil {
		var adapterErr AdapterError
		if errors.As(deleteErr, &adapterErr) {
			switch adapterErr.Kind() {
			case ErrPermission, ErrIdentityMismatch:
				return ResultFailedPermanent, string(adapterErr.Kind())
			case ErrRateLimited, ErrTemporary, ErrInvalidCursor, ErrIncompletePage:
				return ResultFailedRetryable, string(adapterErr.Kind())
			case ErrTimeoutUnknown:
				return ResultUnknown, string(adapterErr.Kind())
			default:
				if result.Status == DeleteUnknown {
					return ResultUnknown, string(adapterErr.Kind())
				}
				return ResultFailedPermanent, string(adapterErr.Kind())
			}
		}
		return ResultUnknown, "upstream_error"
	}
	if result.AccountID != req.AccountID || result.ExpectedSubject != req.ExpectedSubject ||
		result.ConversationID != req.ConversationID || result.AccountID == "" || result.ExpectedSubject == "" || result.ConversationID == "" {
		return ResultUnknown, "identity_mismatch"
	}
	switch result.Status {
	case DeleteConfirmed:
		return ResultConfirmed, ""
	case DeleteAlreadyAbsent:
		return ResultAlreadyAbsent, ""
	case DeleteAccepted:
		if result.Receipt == "" {
			return ResultUnknown, "contract_violation"
		}
		return ResultAcceptedUnconfirm, "accepted"
	case DeleteUnknown:
		return ResultUnknown, "unknown"
	default:
		return ResultUnknown, "contract_violation"
	}
}

func (s *Service) markRecordCleanup(ctx context.Context, accountID, conversationID, result, receipt string, attempt int) error {
	return s.mutate(ctx, func(state *State) error {
		key := recordKey(accountID, conversationID)
		record, ok := state.Records[key]
		if !ok {
			return nil
		}
		record.CleanupState = result
		if attempt > record.Attempts {
			record.Attempts = attempt
		}
		record.LastErrorClass = ""
		record.CleanupPending = false
		now := s.now()
		record.LastCleanupAt = &now
		state.Records[key] = record
		return nil
	})
}

func (s *Service) finishItem(ctx context.Context, jobID string, idx int, result, errorClass, receipt string, retryAfter int, retryAt *time.Time) {
	s.mu.Lock()
	state, err := s.loadLocked(ctx)
	if err != nil {
		s.mu.Unlock()
		return
	}
	job, ok := state.Jobs[jobID]
	if !ok || job.State == JobCancelled || idx < 0 || idx >= len(job.Items) {
		s.mu.Unlock()
		return
	}
	item := &job.Items[idx]
	if item.Result != "" {
		s.mu.Unlock()
		return
	}
	now := s.now()
	job.Transitioned = false
	wasDispatched := item.Dispatched
	item.Result = result
	item.ErrorClass = errorClass
	item.Receipt = receipt
	item.RetryAfter = retryAfter
	item.FinishedAt = &now
	if retryAt != nil && result == ResultFailedRetryable {
		item.NotBefore = retryAt
	} else {
		item.NotBefore = nil
	}
	item.Dispatched = false
	for i := range job.Accounts {
		if job.Accounts[i].AccountID != item.AccountID {
			continue
		}
		if job.Accounts[i].Counts == nil {
			job.Accounts[i].Counts = emptyItemCounts()
		}
		job.Accounts[i].Counts[result]++
		break
	}
	state.Audits = append(state.Audits, AuditEvent{
		EventID:        newID("evt"),
		JobID:          jobID,
		PrincipalID:    job.PrincipalID,
		Mode:           job.Mode,
		AccountID:      item.AccountID,
		ConversationID: item.ConversationID,
		Action:         "delete_item",
		Attempt:        item.Attempt,
		Result:         result,
		ErrorClass:     item.ErrorClass,
		At:             now,
		ListingVersion: item.ListingVersion,
	})
	stopAccount := item.ErrorClass == "identity_mismatch" || item.ErrorClass == "permission_denied"
	if stopAccount {
		for i := range job.Items {
			if job.Items[i].AccountID == item.AccountID && job.Items[i].Result == "" && !job.Items[i].Dispatched {
				job.Items[i].Result = ResultSkippedProtected
				job.Items[i].ErrorClass = "account_stopped"
				job.Items[i].FinishedAt = &now
			}
		}
	}
	if job.PrincipalID != "scheduler" && result == ResultFailedRetryable && item.Attempt < MaxAttempts && job.State != JobCancelling && !s.stopped {
		job.State = JobRunning
		job.UpdatedAt = now
		state.Jobs[jobID] = job
		delay := time.Duration(0)
		if retryAt != nil {
			delay = retryAt.Sub(now)
		}
		item.Result = ""
		item.ErrorClass = ""
		item.Receipt = ""
		item.FinishedAt = nil
		item.NotBefore = nil
		state.Jobs[jobID] = job
		_ = s.persistLocked(ctx, state)
		s.mu.Unlock()
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-s.stopCtx.Done():
				timer.Stop()
				return
			}
		}
		s.mu.Lock()
		retryState, loadErr := s.loadLocked(s.stopCtx)
		if loadErr == nil {
			if retryJob, ok := retryState.Jobs[jobID]; ok && retryJob.State == JobRunning {
				s.dispatchLocked(s.stopCtx, jobID)
			}
		}
		s.mu.Unlock()
		return
	}
	recomputeJob(&job)
	if stopAccount {
		job.State = JobNeedsReview
		job.ReviewRequired = true
		job.ErrorClass = item.ErrorClass
	}
	job.UpdatedAt = now
	// stopAccount 场景下仅停止同账号新派发（由 jobAccountReviewNeeded 阻止），其他账号的未派发项继续派发；
	// 任务先保持 running，待全部项都有分类后再由 recomputeJob 推进终态/待复核。
	pendingDispatch := false
	if stopAccount {
		for _, it := range job.Items {
			if it.Result == "" && it.AccountID != item.AccountID {
				pendingDispatch = true
				break
			}
		}
		if pendingDispatch {
			job.State = JobRunning
			job.ReviewRequired = false
		} else if job.State != JobNeedsReview {
			// 其他账号已全部有分类（或本来就只有本账号）：按计数推进最终状态，并保留待复核所需信息。
			recomputeJob(&job)
			job.State = JobNeedsReview
			job.ReviewRequired = true
			job.ErrorClass = item.ErrorClass
		}
	}
	state.Jobs[jobID] = job
	for key, record := range state.Records {
		if !wasDispatched || record.AccountID != item.AccountID || record.ConversationID != item.ConversationID {
			continue
		}
		if result == ResultConfirmed || result == ResultAlreadyAbsent || result == ResultUnknown {
			record.CleanupState = result
		} else if result == ResultAcceptedUnconfirm {
			record.CleanupState = CleanupUnknown
		} else if result == ResultFailedPermanent || result == ResultSkippedProtected || result == ResultFailedRetryable {
			record.CleanupState = CleanupBlocked
		}
		if item.Attempt > record.Attempts {
			record.Attempts = item.Attempt
		}
		record.LastErrorClass = item.ErrorClass
		record.CleanupPending = result == ResultAcceptedUnconfirm || result == ResultUnknown
		state.Records[key] = record
	}
	_ = s.persistLocked(ctx, state)
	if job.State == JobRunning || job.State == JobQueued {
		s.dispatchLocked(s.stopCtx, jobID)
	}
	s.mu.Unlock()
}

func recomputeJob(job *Job) {
	if job.State == JobCancelled {
		counts := emptyJobCounts(len(job.Items))
		for _, item := range job.Items {
			if item.Result != "" {
				counts[item.Result]++
			}
		}
		job.Counts = counts
		for i := range job.Accounts {
			job.Accounts[i].Counts = emptyItemCounts()
			for _, item := range job.Items {
				if item.AccountID == job.Accounts[i].AccountID && item.Result != "" {
					job.Accounts[i].Counts[item.Result]++
				}
			}
		}
		return
	}
	counts := emptyJobCounts(len(job.Items))
	complete := true
	hasUnknownOrReview := false
	for _, item := range job.Items {
		if item.Result == "" {
			complete = false
			continue
		}
		counts[item.Result]++
		if item.Result == ResultAcceptedUnconfirm || item.Result == ResultUnknown {
			hasUnknownOrReview = true
			complete = false
			continue
		}
		if item.Result != ResultConfirmed && item.Result != ResultAlreadyAbsent {
			complete = false
		}
	}
	job.Counts = counts
	for i := range job.Accounts {
		job.Accounts[i].Counts = emptyItemCounts()
	}
	for _, item := range job.Items {
		for i := range job.Accounts {
			if job.Accounts[i].AccountID == item.AccountID && item.Result != "" {
				job.Accounts[i].Counts[item.Result]++
			}
		}
	}
	completed := 0
	for _, item := range job.Items {
		if item.Result != "" {
			completed++
		}
	}
	okCount := counts[ResultConfirmed] + counts[ResultAlreadyAbsent]
	if job.State == JobCancelling {
		inFlight := false
		for i := range job.Items {
			if job.Items[i].Result == "" {
				if job.Items[i].Dispatched {
					inFlight = true
				} else {
					job.Items[i].Result = ResultFailedPermanent
					job.Items[i].ErrorClass = "cancelled"
					now := job.UpdatedAt
					job.Items[i].FinishedAt = &now
				}
			}
		}
		if !inFlight {
			job.State = JobCancelled
			job.ReviewRequired = false
		}
		job.Counts = emptyJobCounts(len(job.Items))
		for i := range job.Accounts {
			job.Accounts[i].Counts = emptyItemCounts()
		}
		for _, item := range job.Items {
			if item.Result != "" {
				job.Counts[item.Result]++
				for i := range job.Accounts {
					if job.Accounts[i].AccountID == item.AccountID {
						job.Accounts[i].Counts[item.Result]++
					}
				}
			}
		}
		if !inFlight {
			job.State = JobCancelled
		}
		return
	}
	if job.State != JobNeedsReview && completed < len(job.Items) {
		job.State = JobRunning
		job.ReviewRequired = false
		return
	}
	if hasUnknownOrReview {
		job.State = JobNeedsReview
		job.ReviewRequired = true
		return
	}
	for _, item := range job.Items {
		if item.ErrorClass == "permission_denied" || item.ErrorClass == "identity_mismatch" || item.ErrorClass == "account_stopped" {
			job.State = JobNeedsReview
			job.ReviewRequired = true
			return
		}
	}
	if complete && okCount == len(job.Items) && len(job.Items) > 0 {
		job.State = JobSucceeded
		job.ReviewRequired = false
		return
	}
	if okCount > 0 {
		job.State = JobPartial
		job.ReviewRequired = false
		return
	}
	if len(job.Items) == 0 {
		job.State = JobSucceeded
		return
	}
	job.State = JobFailed
	job.ReviewRequired = false
}

func (s *Service) Job(ctx context.Context, p Principal, id string) (Job, error) {
	if p.AdminID == "" {
		return Job{}, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	if id == "" {
		return Job{}, errJobNotFound()
	}
	state, err := s.load(ctx)
	if err != nil {
		return Job{}, wrappedPersist(err)
	}
	job, ok := state.Jobs[id]
	if !ok {
		return Job{}, errJobNotFound()
	}
	if !canAccessJob(p, job) {
		return Job{}, newAPIError(403, "ROBIN_SCOPE_FORBIDDEN", "job belongs to another administrator", false)
	}
	job.Transitioned = false
	return cloneJob(job), nil
}

func cloneJob(job Job) Job {
	cloned := job
	cloned.Items = make([]JobItem, len(job.Items))
	for i, item := range job.Items {
		cloned.Items[i] = item
		cloned.Items[i].NotBefore = cloneTime(item.NotBefore)
		cloned.Items[i].FinishedAt = cloneTime(item.FinishedAt)
	}
	cloned.Counts = cloneCounts(job.Counts)
	cloned.Accounts = make([]AccountProgress, len(job.Accounts))
	for i, account := range job.Accounts {
		cloned.Accounts[i] = account
		cloned.Accounts[i].Counts = cloneCounts(account.Counts)
	}
	cloned.Progress = jobProgressOf(cloned)
	return cloned
}

func jobProgressOf(job Job) JobProgress {
	total := len(job.Items)
	if total == 0 && job.Counts != nil {
		total = job.Counts["candidates"]
	}
	done := 0
	if len(job.Items) > 0 {
		for _, item := range job.Items {
			if item.Result != "" {
				done++
			}
		}
	} else {
		for _, key := range []string{ResultConfirmed, ResultAlreadyAbsent, ResultAcceptedUnconfirm, ResultSkippedProtected, ResultFailedRetryable, ResultFailedPermanent, ResultUnknown} {
			done += job.Counts[key]
		}
	}
	if done > total {
		total = done
	}
	return JobProgress{Done: done, Total: total}
}

func cloneCounts(counts map[string]int) map[string]int {
	out := make(map[string]int, len(counts))
	for key, value := range counts {
		out[key] = value
	}
	return out
}

func (s *Service) Cancel(ctx context.Context, p Principal, id string) (Job, error) {
	if p.AdminID == "" {
		return Job{}, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	if id == "" {
		return Job{}, errJobNotFound()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	state, err := s.loadLocked(ctx)
	if err != nil {
		return Job{}, wrappedPersist(err)
	}
	job, ok := state.Jobs[id]
	if !ok {
		return Job{}, errJobNotFound()
	}
	if !canAccessJob(p, job) {
		return Job{}, newAPIError(403, "ROBIN_SCOPE_FORBIDDEN", "job belongs to another administrator", false)
	}
	job.Transitioned = false
	if job.State.Terminal() {
		return cloneJob(job), nil
	}
	now := s.now()
	switch job.State {
	case JobQueued:
		job.State = JobCancelled
		job.ReviewRequired = false
		job.Transitioned = true
	case JobRunning:
		inFlight := false
		for _, item := range job.Items {
			if item.Result == "" && item.Dispatched {
				inFlight = true
				break
			}
		}
		if inFlight {
			job.State = JobCancelling
		} else {
			for i := range job.Items {
				if job.Items[i].Result == "" {
					job.Items[i].Result = ResultFailedPermanent
					job.Items[i].ErrorClass = "cancelled"
					job.Items[i].FinishedAt = &now
				}
			}
			job.State = JobCancelled
		}
		job.Transitioned = true
	case JobCancelling:
		return cloneJob(job), nil
	case JobNeedsReview:
		for i := range job.Items {
			if job.Items[i].Result == "" {
				job.Items[i].Result = ResultFailedPermanent
				job.Items[i].ErrorClass = "cancelled"
				job.Items[i].FinishedAt = &now
			}
		}
		job.State = JobCancelled
		job.Transitioned = true
	}
	recomputeJob(&job)
	job.UpdatedAt = now
	state.Jobs[id] = job
	state.Audits = append(state.Audits, AuditEvent{
		EventID:        newID("evt"),
		JobID:          id,
		PrincipalID:    p.AdminID,
		Mode:           job.Mode,
		Action:         "job_cancel",
		Result:         string(job.State),
		At:             now,
		ListingVersion: job.ListingVersion,
	})
	if err := s.persistLocked(ctx, state); err != nil {
		return Job{}, wrappedPersist(err)
	}
	return cloneJob(job), nil
}

func (s *Service) Retry(ctx context.Context, p Principal, id string) (Preview, error) {
	if p.AdminID == "" {
		return Preview{}, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	if !s.cfg.enabled() {
		return Preview{}, errFeatureDisabled()
	}
	if id == "" {
		return Preview{}, errJobNotFound()
	}
	state, err := s.load(ctx)
	if err != nil {
		return Preview{}, wrappedPersist(err)
	}
	job, ok := state.Jobs[id]
	if !ok {
		return Preview{}, errJobNotFound()
	}
	if !canAccessJob(p, job) {
		return Preview{}, newAPIError(403, "ROBIN_SCOPE_FORBIDDEN", "job belongs to another administrator", false)
	}
	if !job.State.Terminal() && job.State != JobNeedsReview {
		return Preview{}, errJobConflict()
	}
	allowed := make(map[string]bool)
	notBefore := make(map[string]*time.Time)
	for _, item := range job.Items {
		if item.Result != ResultFailedRetryable {
			continue
		}
		key := recordKey(item.AccountID, item.ConversationID)
		allowed[key] = true
		if item.NotBefore != nil && item.NotBefore.After(s.now().Add(time.Millisecond)) {
			copied := *item.NotBefore
			notBefore[key] = &copied
		}
	}
	if len(allowed) == 0 {
		return Preview{}, errJobConflict()
	}
	original, okPreview := state.Previews[job.PreviewID]
	if !okPreview {
		return Preview{}, errPreviewConflict()
	}
	normalized, err := normalizePreviewRequest(original.Filters)
	if err != nil {
		return Preview{}, err
	}
	preview, err := s.buildPreview(ctx, normalized, p, job.JobID, allowed, notBefore)
	if err != nil {
		return Preview{}, err
	}
	if err := s.mutate(ctx, func(state *State) error {
		state.Previews[preview.PreviewID] = preview
		state.Audits = append(state.Audits, AuditEvent{
			EventID:        newID("evt"),
			JobID:          job.JobID,
			PrincipalID:    p.AdminID,
			Mode:           ModeGateway,
			Action:         "retry_preview_created",
			Result:         "frozen",
			At:             preview.CreatedAt,
			ListingVersion: preview.ListingVersion,
		})
		return nil
	}); err != nil {
		return Preview{}, wrappedPersist(err)
	}
	return preview, nil
}

func (s *Service) AuditEvents(ctx context.Context) ([]AuditEvent, error) {
	state, err := s.load(ctx)
	if err != nil {
		return nil, wrappedPersist(err)
	}
	out := make([]AuditEvent, len(state.Audits))
	copy(out, state.Audits)
	return out, nil
}

func sortStrings(values []string) {
	sort.Strings(values)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
