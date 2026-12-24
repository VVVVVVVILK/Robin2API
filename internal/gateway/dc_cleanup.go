package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/store"
)

// ---------- 可信会话台账钩子（四类入口共用） ----------

// markGenerating 标记某账号会话正在生成；优先使用 F Service 的并发安全标记，供预览/任务 fail-closed 保护。
func (s *Server) markGenerating(accountID, conversationID string) func() {
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return func() {}
	}
	return s.dc.conv.MarkGenerating(accountID, conversationID)
}

// 续聊只更新既有台账，失败时记录归属但不发起即时删除。
func (s *Server) conversationObserver() func(string, string, string, bool, bool, bool) {
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return nil
	}
	return s.observeGatewayConversation
}

func (s *Server) observeGatewayConversation(accountID, expectedSubject, conversationID string, cacheKept, continued, success bool) {
	if s == nil || s.dc == nil || s.dc.conv == nil || accountID == "" || conversationID == "" {
		return
	}
	if s.Engine == nil || s.Engine.Store == nil {
		return
	}
	account, ok := s.Engine.Store.GetAccount(accountID)
	if !ok || account == nil {
		return
	}
	subject := strings.TrimSpace(account.Subject)
	if subject == "" || subject != expectedSubject {
		// 无本地已验证 subject 时不写入台账，避免伪造归属证据。
		s.markLedgerFailure(accountID, "missing_subject")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	now := s.nowFunc()
	cacheState := "not_cached"
	if cacheKept {
		cacheState = "cached"
	}
	existed, tracked, err := s.dc.conv.ObserveGatewayTurn(ctx, accountID, subject, conversationID, now, cacheState, continued)
	if err != nil {
		s.markLedgerFailure(accountID, "tracking_failed")
		return
	}
	if !tracked {
		return
	}
	if success && !continued && !cacheKept && !existed {
		// 旧非缓存会话即时清理：仅在会话未被前缀缓存保护时触发（缓存命中的续聊由 cacheKept 标记）。
		// 台账仍保留该记录，供后续批量预览/任务按自身保护状态分类。
		s.triggerImmediateCleanup(accountID, subject, conversationID)
	}
}

func (s *Server) markLedgerFailure(accountID, errorClass string) {
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.dc.conv.MarkTrackingIncomplete(ctx, accountID, errorClass)
}

const (
	maxImmediateSeenEntries = 4096
	immediatePendingTTL     = 10 * time.Minute
)

// immediateSeenKey 使用稳定分隔符生成去重键，并在有对话正文的观察点 markGenerating 保护生成中会话。
func immediateSeenKey(accountID, conversationID string) string {
	return accountID + "\x00" + conversationID
}

// ---------- 旧即时清理接管（复用台账/许可/去重；不启动新批任务） ----------

// immediateCleanupRequest 描述旧的非缓存会话即时清理请求。
type ImmediateRequest struct {
	AccountID       string
	ExpectedSubject string
	ConversationID  string
	ListingVersion  string
}

// ImmediateResult 记录一次即时清理的最终去重结果。
type ImmediateResult struct {
	Attempted   bool
	Duplicate   bool
	Protected   bool
	DeleteErr   error
	FinalStatus string
}

// tryImmediateCleanup 用前缀缓存 CleanupProtector 去重后发送一次已知 ID 删除。
// 语义保持旧即时清理的尽力而为：不重试、不建任务、不阻塞回合；同一会话的新旧路径合计最多一次删除。
func (s *Server) tryImmediateCleanup(ctx context.Context, req ImmediateRequest) ImmediateResult {
	res := ImmediateResult{}
	if s == nil || s.dc == nil || s.Engine == nil || s.Engine.RPC == nil {
		return res
	}
	if req.AccountID == "" || req.ConversationID == "" {
		return res
	}
	key := immediateSeenKey(req.AccountID, req.ConversationID)
	now := s.nowFunc()
	s.dc.immediateMu.Lock()
	if prev, ok := s.dc.immediateSeen[key]; ok {
		if prev.status != "pending" || now.Sub(prev.at) < immediatePendingTTL {
			s.dc.immediateMu.Unlock()
			res.Duplicate = true
			res.FinalStatus = "duplicate"
			return res
		}
		delete(s.dc.immediateSeen, key)
	}
	if len(s.dc.immediateSeen) >= maxImmediateSeenEntries {
		// 防止长运行无界增长：清理已完成或超时的 pending 标记。
		for k, entry := range s.dc.immediateSeen {
			if entry.status != "pending" || now.Sub(entry.at) >= immediatePendingTTL {
				delete(s.dc.immediateSeen, k)
			}
		}
		if len(s.dc.immediateSeen) >= maxImmediateSeenEntries {
			s.dc.immediateMu.Unlock()
			return res
		}
	}
	s.dc.immediateSeen[key] = immediateSeenEntry{status: "pending", at: now}
	s.dc.immediateMu.Unlock()

	finish := func(status string, attempted bool, protected bool, delErr error) ImmediateResult {
		s.dc.immediateMu.Lock()
		if status == "pending" {
			status = "unknown"
		}
		s.dc.immediateSeen[key] = immediateSeenEntry{status: status, at: s.nowFunc()}
		s.dc.immediateMu.Unlock()
		res.FinalStatus = status
		res.Attempted = attempted
		res.Protected = protected
		res.DeleteErr = delErr
		return res
	}

	if s.Engine.PrefixCache != nil {
		prot := s.Engine.PrefixCache.InspectCleanupProtection(req.AccountID, req.ConversationID)
		if prot.Protected() {
			return finish("skipped_protected", false, true, nil)
		}
		listingVersion := req.ListingVersion
		if listingVersion == "" {
			listingVersion = "immediate_v1"
		}
		permit, ok := s.Engine.PrefixCache.AcquireCleanup(conversations.CacheCleanupPermit{
			AccountID:      req.AccountID,
			ConversationID: req.ConversationID,
			ListingVersion: listingVersion,
		})
		if !ok {
			return finish("skipped_protected", false, true, nil)
		}
		defer func() {
			// 现有 RPC 无法权威确认，即使用 nil error 也只代表受理；保持保护直到管理员复核。
			_ = s.Engine.PrefixCache.ReleaseCleanup(permit, true)
		}()
	}

	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tok, err := (engineTokenProvider{eng: s.Engine}).AccessToken(callCtx, req.AccountID, req.ExpectedSubject)
	if err != nil || tok == "" || s.dc.conv.IsGenerating(req.AccountID, req.ConversationID) {
		return finish("skipped_protected", false, true, err)
	}
	if s.Engine.Store == nil || s.Engine.Store.Settings().ConversationQueuePaused {
		return finish("skipped_protected", false, true, nil)
	}
	if err := s.dc.conv.ReserveImmediate(callCtx, req.AccountID, req.ExpectedSubject, req.ConversationID); err != nil {
		return finish("skipped_protected", false, true, err)
	}
	if err := s.Engine.RPC.DeleteConversation(callCtx, tok, req.ConversationID); err != nil {
		// 请求未派发或结果未知均保守记 unknown；不重删。
		return finish("unknown", true, false, err)
	}
	// 现有 RPC nil error 只能映射为 accepted，不能伪确认。
	return finish("accepted", true, false, nil)
}

// ---------- 调度门控与定时清理 ----------

func (s *Server) dcSchedulerSettings() (store.Settings, bool) {
	if s == nil || s.Engine == nil || s.Engine.Store == nil {
		return store.Settings{}, false
	}
	return s.Engine.Store.Settings(), true
}

func (s *Server) dcSchedulerGateOpen() bool {
	if s == nil || s.dc == nil || s.dc.conv == nil {
		return false
	}
	cfg, ok := s.dcSchedulerSettings()
	if !ok {
		return false
	}
	return cfg.DCEnabled && cfg.ConversationCleanupEnabled && cfg.ConversationScheduleEnabled && !cfg.ConversationQueuePaused
}

// conversationServiceEnabled 是注入 F Service 的策略回调：要求总开关 + 清理开关。
func (s *Server) conversationServiceEnabled() bool {
	if s == nil || s.Engine == nil || s.Engine.Store == nil {
		return false
	}
	cfg := s.Engine.Store.Settings()
	return cfg.DCEnabled && cfg.ConversationCleanupEnabled && !cfg.ConversationQueuePaused
}

func (s *Server) conversationSettingsVersion() string {
	if s == nil || s.Engine == nil || s.Engine.Store == nil {
		return ""
	}
	cfg := s.Engine.Store.Settings()
	return fmt.Sprintf("cleanup=%v|idle=%d|sched=%v|retain=%d|int=%d",
		cfg.ConversationCleanupEnabled, cfg.ConversationMinIdleSeconds,
		cfg.ConversationScheduleEnabled, cfg.ConversationAuditRetentionDays,
		cfg.ConversationScheduleIntervalMins)
}

func (s *Server) recordScheduleRun(status, reason string, candidates int, jobID string) {
	if s == nil || s.dc == nil {
		return
	}
	s.logInfo("Cleanup", "conversation schedule status=%s reason=%s candidates=%d", status, reason, candidates)
	s.dc.schedStatusMu.Lock()
	s.dc.schedStatus.LastRunAt = s.nowFunc().UTC().Format(time.RFC3339)
	s.dc.schedStatus.Status = status
	s.dc.schedStatus.Reason = reason
	s.dc.schedStatus.Candidates = candidates
	s.dc.schedStatus.JobID = jobID
	s.dc.schedStatusMu.Unlock()
}

func (s *Server) dcScheduleStatusSnapshot() dcScheduleStatus {
	out := dcScheduleStatus{Status: "idle"}
	if s == nil || s.dc == nil {
		return out
	}
	s.dc.schedStatusMu.RLock()
	if s.dc.schedStatus.Status != "" {
		out = s.dc.schedStatus
	}
	s.dc.schedStatusMu.RUnlock()
	s.dc.bgMu.Lock()
	out.Running = s.dc.schedRunning
	s.dc.bgMu.Unlock()
	if cfg, ok := s.dcSchedulerSettings(); ok {
		out.Enabled = cfg.DCEnabled && cfg.ConversationCleanupEnabled && cfg.ConversationScheduleEnabled
		out.Paused = cfg.ConversationQueuePaused
		out.IntervalMinutes = cfg.ConversationScheduleIntervalMins
		out.MinIdleSeconds = cfg.ConversationMinIdleSeconds
	}
	return out
}

func scheduleErrorReason(err error) string {
	if err == nil {
		return ""
	}
	var apiErr *conversations.APIError
	if errors.As(err, &apiErr) && apiErr.Code != "" {
		return apiErr.Code
	}
	return "scheduler_error"
}

// runScheduledConversationCleanup 单实例串行：仅对空闲超过阈值且已确认身份的账号生成新预览。
// 定时任务默认关闭；不补跑停机错过的计划，不在队列暂停时创建任务。
func (s *Server) runScheduledConversationCleanup(ctx context.Context) {
	if !s.dcSchedulerGateOpen() || s.dc.conv == nil || s.Engine == nil || s.Engine.Store == nil {
		s.recordScheduleRun("skipped", "gate_closed", 0, "")
		return
	}
	cfg := s.Engine.Store.Settings()
	caps, err := s.dc.conv.Capabilities(ctx)
	if err != nil {
		s.recordScheduleRun("error", scheduleErrorReason(err), 0, "")
		return
	}
	tracked := map[string]string{}
	for _, a := range caps.Accounts {
		if a.Available {
			tracked[a.AccountID] = a.Subject
		}
	}
	accounts := s.Engine.Store.ListAccounts()
	enabledIDs := make([]string, 0, len(accounts))
	for _, acc := range accounts {
		if acc != nil && acc.Enabled && strings.TrimSpace(acc.Subject) != "" && tracked[acc.ID] == acc.Subject {
			enabledIDs = append(enabledIDs, acc.ID)
		}
	}
	if len(enabledIDs) == 0 {
		s.recordScheduleRun("skipped", "no_verified_accounts", 0, "")
		return
	}
	principal := conversations.Principal{AdminID: "scheduler"}
	jobs, err := s.dc.conv.ListJobs(ctx, principal)
	if err != nil {
		s.recordScheduleRun("error", scheduleErrorReason(err), 0, "")
		return
	}
	for _, j := range jobs {
		if j.State == conversations.JobQueued || j.State == conversations.JobRunning || j.State == conversations.JobCancelling {
			s.recordScheduleRun("skipped", "previous_job_active", 0, j.JobID)
			return
		}
	}
	idle := time.Duration(cfg.ConversationMinIdleSeconds) * time.Second
	to := s.nowFunc().Add(-idle)
	from := to.Add(-365 * 24 * time.Hour)
	if cfg.ConversationScheduleSince != "" {
		since, err := time.Parse(time.RFC3339Nano, cfg.ConversationScheduleSince)
		if err != nil {
			s.recordScheduleRun("error", "invalid_schedule_since", 0, "")
			return
		}
		if !since.Before(to) {
			s.recordScheduleRun("no_candidates", "", 0, "")
			return
		}
		from = since
	}
	req := conversations.PreviewRequest{
		Mode:       conversations.ModeGateway,
		AccountIDs: enabledIDs,
		From:       &from,
		To:         &to,
	}
	preview, err := s.dc.conv.Preview(ctx, principal, req)
	if err != nil {
		s.recordScheduleRun("error", scheduleErrorReason(err), 0, "")
		return
	}
	if !preview.Complete || preview.DeleteCalls != 0 {
		s.recordScheduleRun("skipped", "incomplete_ledger", len(preview.Candidates), "")
		return
	}
	if len(preview.Candidates) == 0 {
		s.recordScheduleRun("no_candidates", "", 0, "")
		return
	}
	accountSet := make([]string, 0, len(preview.Accounts))
	for _, a := range preview.Accounts {
		accountSet = append(accountSet, a.AccountID)
	}
	jobReq := conversations.CreateJobRequest{
		PreviewID: preview.PreviewID,
		Confirm: conversations.Confirm{
			Mode:           conversations.ModeGateway,
			CandidateCount: len(preview.Candidates),
			AccountIDs:     accountSet,
			Acknowledge:    conversations.DeleteAcknowledge,
		},
	}
	if ctx.Err() != nil || !s.dcSchedulerGateOpen() {
		s.recordScheduleRun("skipped", "gate_closed", 0, "")
		return
	}
	idem := fmt.Sprintf("sched-%d-%s", s.nowFunc().UnixNano(), preview.PreviewID)
	job, err := s.dc.conv.CreateJob(ctx, principal, jobReq, idem)
	if err != nil {
		s.recordScheduleRun("error", scheduleErrorReason(err), len(preview.Candidates), "")
		return
	}
	s.recordScheduleRun("created", "", len(preview.Candidates), job.JobID)
}
