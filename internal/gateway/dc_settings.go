package gateway

import (
	"errors"

	"github.com/vilk/robin2api/internal/store"
)

// dcSettingPatch 是 PATCH /api/console/settings 中可直接映射到 store.Settings 的 D+C 字段。
type dcSettingPatch struct {
	DCEnabled                        *bool
	UsageQueryEnabled                *bool
	UsageReadOnlyCredentialsEnabled  *bool
	QuotaBackgroundRefreshEnabled    *bool
	QuotaRefreshIntervalSeconds      *int
	QuotaCacheTTLSeconds             *int
	BusinessSharedPoolVisible        *bool
	ConversationCleanupEnabled       *bool
	ConversationScheduleEnabled      *bool
	ConversationMinIdleSeconds       *int
	ConversationAuditRetentionDays   *int
	ConversationAllEnabled           *bool
	ConversationScheduleIntervalMins *int
	ConversationQueueLimit           *int
	ConversationQueuePaused          *bool
}

// applyDCSettingPatch 在候选 Settings 上校验并写入新字段；非法值返回错误使候选整体不发布。
// 注意：该函数只修改内存候选，持久化由 store.UpdateSettings 的候选事务统一完成。
func applyDCSettingPatch(cfg *store.Settings, p dcSettingPatch) error {
	if p.DCEnabled != nil {
		cfg.DCEnabled = *p.DCEnabled
	}
	if p.UsageQueryEnabled != nil {
		cfg.UsageQueryEnabled = *p.UsageQueryEnabled
	}
	if p.UsageReadOnlyCredentialsEnabled != nil {
		cfg.UsageReadOnlyCredentialsEnabled = *p.UsageReadOnlyCredentialsEnabled
	}
	if p.QuotaBackgroundRefreshEnabled != nil {
		cfg.QuotaBackgroundRefreshEnabled = *p.QuotaBackgroundRefreshEnabled
	}
	if p.QuotaRefreshIntervalSeconds != nil {
		v := *p.QuotaRefreshIntervalSeconds
		// 契约范围 300–86400，最短 5 分钟；非法值直接拒绝，不静默修正。
		if v < store.MinQuotaRefreshIntervalSeconds || v > store.MaxQuotaRefreshIntervalSeconds {
			return errors.New("quota_refresh_interval_seconds must be between 300 and 86400")
		}
		cfg.QuotaRefreshIntervalSeconds = v
	}
	if p.QuotaCacheTTLSeconds != nil {
		v := *p.QuotaCacheTTLSeconds
		if v < store.MinQuotaCacheTTLSeconds || v > store.MaxQuotaCacheTTLSeconds {
			return errors.New("quota_cache_ttl_seconds must be between 60 and 3600")
		}
		cfg.QuotaCacheTTLSeconds = v
	}
	if p.BusinessSharedPoolVisible != nil {
		cfg.BusinessSharedPoolVisible = *p.BusinessSharedPoolVisible
	}
	if p.ConversationCleanupEnabled != nil {
		cfg.ConversationCleanupEnabled = *p.ConversationCleanupEnabled
	}
	if p.ConversationScheduleEnabled != nil {
		if *p.ConversationScheduleEnabled && !cfg.ConversationCleanupEnabled && (p.ConversationCleanupEnabled == nil || !*p.ConversationCleanupEnabled) {
			// 契约：定时清理依赖清理开关；不允许在清理关闭时单独开启定时清理（避免“已开启定时”误导）。
			return errors.New("conversation_schedule_enabled requires conversation_cleanup_enabled")
		}
		cfg.ConversationScheduleEnabled = *p.ConversationScheduleEnabled
	}
	if p.ConversationMinIdleSeconds != nil {
		v := *p.ConversationMinIdleSeconds
		if v < store.MinConversationMinIdleSeconds || v > store.MaxConversationMinIdleSeconds {
			return errors.New("conversation_min_idle_seconds is out of range")
		}
		cfg.ConversationMinIdleSeconds = v
	}
	if p.ConversationAuditRetentionDays != nil {
		v := *p.ConversationAuditRetentionDays
		if v < store.MinConversationAuditRetentionDays || v > store.MaxConversationAuditRetentionDays {
			return errors.New("conversation_audit_retention_days is out of range")
		}
		cfg.ConversationAuditRetentionDays = v
	}
	if p.ConversationAllEnabled != nil && *p.ConversationAllEnabled {
		// C2 全量清理永远禁用；显式请求开启返回 C2 禁用错误，不发布变更。
		return &dcAPIErr{status: 503, code: "GEMINI_WEB_HISTORY_API_UNAVAILABLE", message: "Gemini web history API is unavailable", retryable: false}
	}
	if p.ConversationScheduleIntervalMins != nil {
		v := *p.ConversationScheduleIntervalMins
		if v < store.MinConversationScheduleIntervalMins || v > store.MaxConversationScheduleIntervalMins {
			return errors.New("conversation_schedule_interval_minutes must be between 5 and 1440")
		}
		cfg.ConversationScheduleIntervalMins = v
	}
	if p.ConversationQueueLimit != nil {
		v := *p.ConversationQueueLimit
		if v < store.MinConversationQueueLimit || v > store.MaxConversationQueueLimit {
			return errors.New("conversation_queue_limit must be between 1 and 16")
		}
		cfg.ConversationQueueLimit = v
	}
	if p.ConversationQueuePaused != nil {
		cfg.ConversationQueuePaused = *p.ConversationQueuePaused
	}
	return nil
}
