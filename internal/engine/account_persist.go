package engine

import (
	"time"

	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/store"
)

func (e *Engine) accountStatePersistInterval() time.Duration {
	if e != nil && e.AccountStatePersistInterval > 0 {
		return e.AccountStatePersistInterval
	}
	return defaultAccountStatePersistInterval
}

func (e *Engine) errorPersistInterval() time.Duration {
	if e != nil && e.ErrorPersistInterval > 0 {
		return e.ErrorPersistInterval
	}
	return defaultErrorPersistInterval
}

// persistAccountErrorThrottled 记录最近诊断错误码；相同账号/错误码/模型在节流窗口内跳过重复落盘。
func (e *Engine) persistAccountErrorThrottled(accountID, errCode, model string) {
	if e == nil || e.Store == nil || accountID == "" {
		return
	}
	nowMs := time.Now().UnixMilli()
	intervalMs := e.errorPersistInterval().Milliseconds()
	_, _, _ = e.Store.UpdateAccountIfChanged(accountID, func(a *store.AccountRecord) (bool, error) {
		if a.LastErrorCode == errCode && a.LastErrorModel == model && a.LastErrorAt > 0 && nowMs-a.LastErrorAt < intervalMs {
			return false, nil
		}
		a.LastErrorCode = errCode
		a.LastErrorModel = model
		a.LastErrorAt = nowMs
		return true, nil
	})
}

// persistAccountSuccessThrottled 合并并节流成功回合后的账号状态落盘。
// 仅在错误码清零、模型验证状态变化、被动额度有实质更新或超过节流间隔时才执行整库写盘。
func (e *Engine) persistAccountSuccessThrottled(accountID string, spec ModelSpec, verifiedModel bool, passiveQuota *oauth.QuotaInfo) {
	if e == nil || e.Store == nil || accountID == "" {
		return
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	interval := e.accountStatePersistInterval()
	intervalMs := interval.Milliseconds()

	quotaPersisted := false
	_, _, err := e.Store.UpdateAccountIfChanged(accountID, func(a *store.AccountRecord) (bool, error) {
		changed := false
		if a.LastErrorCode != "" || a.LastErrorModel != "" || a.LastErrorAt != 0 {
			a.LastErrorCode = ""
			a.LastErrorModel = ""
			a.LastErrorAt = 0
			changed = true
		}

		needVerifyUpdate := false
		if verifiedModel {
			cur, exists := a.ModelStates[spec.ID]
			if !exists || cur.State != "verified" || cur.Mode != spec.ModeCategory || !cur.AttributionVerified || cur.ErrorCode != "" || cur.CheckedAt <= 0 || nowMs-cur.CheckedAt >= intervalMs {
				needVerifyUpdate = true
				changed = true
			}
		}

		needQuotaUpdate := false
		if passiveQuota != nil {
			if passiveQuotaChanged(a.Quota, *passiveQuota, now, interval) {
				needQuotaUpdate = true
				changed = true
			}
		}

		if !changed {
			return false, nil
		}

		// 既然本次已决定落盘，顺带合并更新模型验证时间与被动额度，避免短时间内再次触发落盘。
		if verifiedModel && (needVerifyUpdate || changed) {
			if a.ModelStates == nil {
				a.ModelStates = make(map[string]store.ModelVerification)
			}
			a.ModelStates[spec.ID] = store.ModelVerification{
				State:               "verified",
				CheckedAt:           nowMs,
				Mode:                spec.ModeCategory,
				AttributionVerified: true,
			}
		}
		if passiveQuota != nil && (needQuotaUpdate || changed) {
			a.Quota.Source = "official"
			a.Quota.Status = "ok"
			a.Quota.UpdatedAt = passiveQuota.UpdatedAt
			if len(passiveQuota.Budgets) > 0 {
				a.Quota.Budgets = passiveQuota.Budgets
				a.Quota.RemainingPercent = passiveQuota.RemainingPercent
			}
			if len(passiveQuota.Refills) > 0 {
				a.Quota.Refills = passiveQuota.Refills
			}
			quotaPersisted = true
		}
		return true, nil
	})
	if err == nil && quotaPersisted && passiveQuota != nil && e.OnPassiveQuota != nil {
		e.OnPassiveQuota(accountID, passiveQuota)
	}
}

func passiveQuotaChanged(cur, incoming oauth.QuotaInfo, now time.Time, interval time.Duration) bool {
	if cur.Source != "official" || cur.Status != "ok" {
		return true
	}
	if len(incoming.Budgets) > 0 {
		if !equalFloatPtr(cur.RemainingPercent, incoming.RemainingPercent) || !equalQuotaBudgets(cur.Budgets, incoming.Budgets) {
			return true
		}
	}
	if len(incoming.Refills) > 0 {
		if !equalQuotaRefills(cur.Refills, incoming.Refills) {
			return true
		}
	}
	if cur.UpdatedAt == "" {
		return incoming.UpdatedAt != ""
	}
	if ts, err := time.Parse(time.RFC3339Nano, cur.UpdatedAt); err != nil || now.Sub(ts) >= interval {
		return true
	}
	return false
}

func equalFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func equalQuotaBudgets(a, b []oauth.QuotaBudget) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].SourcePath != b[i].SourcePath ||
			!equalFloatPtr(a[i].Available, b[i].Available) ||
			!equalFloatPtr(a[i].Max, b[i].Max) ||
			!equalFloatPtr(a[i].RemainingPercent, b[i].RemainingPercent) ||
			!equalIntPtr(a[i].ProviderPercent, b[i].ProviderPercent) ||
			!equalIntPtr(a[i].Unit, b[i].Unit) ||
			a[i].RefillAt != b[i].RefillAt {
			return false
		}
	}
	return true
}

func equalQuotaRefills(a, b []oauth.QuotaRefill) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].SourcePath != b[i].SourcePath ||
			a[i].RefillAt != b[i].RefillAt ||
			!equalIntPtr(a[i].Action, b[i].Action) ||
			!equalIntPtr(a[i].FeatureMode, b[i].FeatureMode) {
			return false
		}
	}
	return true
}
