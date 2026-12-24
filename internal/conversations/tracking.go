package conversations

import (
	"context"
	"errors"
	"time"

	"github.com/vilk/robin2api/internal/geminihistory"
)

var errIdentityChanged = errors.New("identity_mismatch")

type CapabilityReport struct {
	Enumeration            string              `json:"enumeration"`
	FullClean              string              `json:"full_clean"`
	KnownDelete            string              `json:"known_delete"`
	KnownDeleteConfirmed   bool                `json:"known_delete_confirmed"`
	All                    AllCapability       `json:"all"`
	OfficialURLs           OfficialURLs        `json:"official_urls"`
	OfficialManageURL      string              `json:"official_manage_url"`
	OfficialHelpURL        string              `json:"official_help_url"`
	OfficialPublicLinksURL string              `json:"official_public_links_url"`
	Accounts               []AccountCapability `json:"accounts"`
	TrackingSince          time.Time           `json:"tracking_since"`
	CheckedAt              time.Time           `json:"checked_at"`
	DeleteCalls            int                 `json:"delete_calls"`
	Note                   string              `json:"note"`
}

type AllCapability struct {
	Enabled    bool   `json:"enabled"`
	ReasonCode string `json:"reason_code"`
}

type OfficialURLs struct {
	ManageHistory string `json:"manage_history"`
	Help          string `json:"help"`
	PublicLinks   string `json:"public_links"`
}

type AccountCapability struct {
	Available        bool      `json:"available"`
	AccountID        string    `json:"account_id"`
	Subject          string    `json:"subject,omitempty"`
	IdentityVerified bool      `json:"identity_verified"`
	TrackingSince    time.Time `json:"tracking_since,omitempty"`
	TrackingComplete bool      `json:"tracking_complete"`
	KnownDelete      string    `json:"known_delete"`
	FullClean        string    `json:"full_clean"`
}

func (s *Service) Capabilities(ctx context.Context) (CapabilityReport, error) {
	now := s.clock.Now().UTC()
	report := CapabilityReport{
		Enumeration:            string(geminihistory.SupportUnsupported),
		FullClean:              string(geminihistory.SupportUnsupported),
		KnownDelete:            string(geminihistory.SupportRestricted),
		KnownDeleteConfirmed:   false,
		All:                    AllCapability{Enabled: false, ReasonCode: geminihistory.GeminiWebHistoryAPIUnavailable},
		OfficialManageURL:      geminihistory.OfficialHistoryManageURL,
		OfficialHelpURL:        geminihistory.OfficialHistoryHelpURL,
		OfficialPublicLinksURL: geminihistory.OfficialPublicLinksManageURL,
		OfficialURLs: OfficialURLs{
			ManageHistory: geminihistory.OfficialHistoryManageURL,
			Help:          geminihistory.OfficialHistoryHelpURL,
			PublicLinks:   geminihistory.OfficialPublicLinksManageURL,
		},
		Accounts:    []AccountCapability{},
		CheckedAt:   now,
		DeleteCalls: 0,
		Note:        "请前往 Google 官方页面手动管理；ROBIN2API 未执行全量清理",
	}
	state, err := s.load(ctx)
	if err != nil {
		report.TrackingSince = time.Time{}
		return report, wrappedPersist(err)
	}
	report.TrackingSince = state.TrackingSince
	ids := make([]string, 0, len(state.Accounts))
	for id := range state.Accounts {
		ids = append(ids, id)
	}
	sortStrings(ids)
	for _, id := range ids {
		account := state.Accounts[id]
		since := account.TrackingSince
		if since.IsZero() {
			since = state.TrackingSince
		}
		report.Accounts = append(report.Accounts, AccountCapability{
			Available:        s.cfg.enabled() && account.IdentityVerified && state.TrackingComplete && account.TrackingComplete,
			AccountID:        account.AccountID,
			Subject:          account.Subject,
			IdentityVerified: account.IdentityVerified,
			TrackingSince:    since,
			TrackingComplete: state.TrackingComplete && account.TrackingComplete,
			KnownDelete:      string(geminihistory.SupportRestricted),
			FullClean:        string(geminihistory.SupportUnsupported),
		})
	}
	return report, nil
}

func (s *Service) SetAccount(ctx context.Context, account Account) error {
	if account.AccountID == "" || account.Subject == "" {
		return errParam("account_id and subject are required")
	}
	return s.mutate(ctx, func(state *State) error {
		existing, ok := state.Accounts[account.AccountID]
		now := s.clock.Now().UTC()
		if ok && existing.Subject != account.Subject {
			state.TrackingComplete = false
			existing.IdentityVerified = account.IdentityVerified
			existing.Subject = account.Subject
			existing.TrackingComplete = false
			state.Accounts[account.AccountID] = existing
			for key, rec := range state.Records {
				if rec.AccountID == account.AccountID {
					rec.TrackingComplete = false
					state.Records[key] = rec
				}
			}
			return errIdentityChanged
		}
		if !ok {
			if account.TrackingSince.IsZero() {
				account.TrackingSince = state.TrackingSince
				if account.TrackingSince.IsZero() {
					account.TrackingSince = now
				}
			}
			if !account.TrackingSince.IsZero() && !state.TrackingSince.IsZero() && account.TrackingSince.Before(state.TrackingSince) {
				state.TrackingSince = account.TrackingSince
			}
			account.TrackingComplete = state.TrackingComplete
			state.Accounts[account.AccountID] = account
			return nil
		}
		existing.IdentityVerified = account.IdentityVerified
		if !account.TrackingSince.IsZero() && account.TrackingSince.Before(existing.TrackingSince) {
			existing.TrackingSince = account.TrackingSince
		}
		state.Accounts[account.AccountID] = existing
		return nil
	})
}

func (s *Service) TrackGatewayCreated(ctx context.Context, accountID, expectedSubject, conversationID string, at time.Time) error {
	if accountID == "" || expectedSubject == "" || conversationID == "" {
		return errParam("account_id, expected subject and conversation_id are required")
	}
	if at.IsZero() {
		at = s.clock.Now().UTC()
	} else {
		at = at.UTC()
	}
	err := s.mutate(ctx, func(state *State) error {
		now := s.clock.Now().UTC()
		account, ok := state.Accounts[accountID]
		if ok && account.Subject != "" && account.Subject != expectedSubject {
			state.TrackingComplete = false
			account.TrackingComplete = false
			state.Accounts[accountID] = account
			return errIdentityChanged
		}
		if !ok {
			account = Account{
				AccountID:        accountID,
				Subject:          expectedSubject,
				IdentityVerified: true,
				TrackingSince:    state.TrackingSince,
				TrackingComplete: state.TrackingComplete,
			}
			if account.TrackingSince.IsZero() {
				account.TrackingSince = now
				state.TrackingSince = now
			}
		}
		if !account.IdentityVerified {
			account.IdentityVerified = true
		}
		state.Accounts[accountID] = account

		key := recordKey(accountID, conversationID)
		record, exists := state.Records[key]
		if exists && record.ExpectedSubject != "" && record.ExpectedSubject != expectedSubject {
			state.TrackingComplete = false
			account.TrackingComplete = false
			state.Accounts[accountID] = account
			record.TrackingComplete = false
			state.Records[key] = record
			return errIdentityChanged
		}
		if !exists {
			record = Record{
				AccountID:        accountID,
				ConversationID:   conversationID,
				ExpectedSubject:  expectedSubject,
				Origin:           OriginGateway,
				Evidence:         EvidenceGatewayCreated,
				FirstObservedAt:  at,
				LastActivityAt:   timePtr(at),
				CleanupState:     CleanupNone,
				TrackingComplete: state.TrackingComplete,
			}
		} else {
			if record.FirstObservedAt.IsZero() || at.Before(record.FirstObservedAt) {
				record.FirstObservedAt = at
			}
			if record.LastActivityAt == nil || at.After(*record.LastActivityAt) {
				record.LastActivityAt = timePtr(at)
			}
			record.ExpectedSubject = expectedSubject
			record.Origin = OriginGateway
			record.Evidence = EvidenceGatewayCreated
			if state.TrackingComplete {
				record.TrackingComplete = true
			}
		}
		state.Records[key] = record
		return nil
	})
	if errors.Is(err, errIdentityChanged) {
		return newAPIError(409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT", "account identity changed", false)
	}
	if err != nil {
		return wrappedPersist(err)
	}
	// 旧即时清理由 A 在取得可信会话 ID 后统一触发（仅非缓存一次性会话），此处不自动回调，避免对缓存会话误删。
	return nil
}

type Observation struct {
	AccountID       string
	ExpectedSubject string
	ConversationID  string
	Origin          Origin
	Evidence        EvidenceKind
	ObservedAt      time.Time
	LastActivityAt  *time.Time
	CacheState      string
	Active          bool
}

func (s *Service) Observe(ctx context.Context, obs Observation) error {
	if obs.AccountID == "" || obs.ConversationID == "" {
		return errParam("account_id and conversation_id are required")
	}
	if obs.ObservedAt.IsZero() {
		obs.ObservedAt = s.clock.Now().UTC()
	}
	if obs.Origin == "" {
		obs.Origin = OriginUnknown
	}
	if obs.Origin != OriginGateway {
		obs.Evidence = EvidenceNone
	}
	if obs.Origin == OriginGateway && obs.Evidence != EvidenceGatewayCreated {
		return errParam("gateway origin requires gateway creation evidence")
	}
	return s.mutate(ctx, func(state *State) error {
		key := recordKey(obs.AccountID, obs.ConversationID)
		if existing, ok := state.Records[key]; ok && existing.ExpectedSubject != "" &&
			obs.ExpectedSubject != "" && existing.ExpectedSubject != obs.ExpectedSubject {
			state.TrackingComplete = false
			return errIdentityChanged
		}
		account, exists := state.Accounts[obs.AccountID]
		if !exists {
			account = Account{
				AccountID:        obs.AccountID,
				Subject:          obs.ExpectedSubject,
				IdentityVerified: obs.ExpectedSubject != "",
				TrackingSince:    state.TrackingSince,
				TrackingComplete: state.TrackingComplete,
			}
			if account.TrackingSince.IsZero() {
				account.TrackingSince = obs.ObservedAt.UTC()
			}
			state.Accounts[obs.AccountID] = account
		}
		record, ok := state.Records[key]
		if !ok {
			record = Record{
				AccountID:        obs.AccountID,
				ConversationID:   obs.ConversationID,
				ExpectedSubject:  obs.ExpectedSubject,
				Origin:           obs.Origin,
				Evidence:         obs.Evidence,
				FirstObservedAt:  obs.ObservedAt.UTC(),
				LastActivityAt:   cloneTime(obs.LastActivityAt),
				CleanupState:     CleanupNone,
				TrackingComplete: state.TrackingComplete,
			}
		} else {
			if record.Origin != OriginGateway && obs.Origin == OriginGateway {
				record.Origin = OriginGateway
				record.Evidence = EvidenceGatewayCreated
			}
			if obs.LastActivityAt != nil {
				if record.LastActivityAt == nil || obs.LastActivityAt.After(*record.LastActivityAt) {
					record.LastActivityAt = cloneTime(obs.LastActivityAt)
				}
			}
			if obs.CacheState != "" {
				record.CacheState = obs.CacheState
			}
			record.Active = obs.Active
		}
		if state.TrackingComplete {
			record.TrackingComplete = true
		}
		state.Records[key] = record
		return nil
	})
}

func (s *Service) SetTrackingHealth(ctx context.Context, complete bool, status string) error {
	if s.unhealthy != nil {
		return errPersistence(s.unhealthy)
	}
	return s.mutate(ctx, func(state *State) error {
		state.TrackingComplete = complete
		state.TrackingHealth = status
		if !complete {
			for key, record := range state.Records {
				record.TrackingComplete = false
				state.Records[key] = record
			}
			for key, account := range state.Accounts {
				account.TrackingComplete = false
				state.Accounts[key] = account
			}
		}
		return nil
	})
}

func (s *Service) Touch(ctx context.Context, accountID, conversationID string, activityAt time.Time, cacheState string, active bool) error {
	if accountID == "" || conversationID == "" {
		return errParam("account_id and conversation_id are required")
	}
	return s.mutate(ctx, func(state *State) error {
		key := recordKey(accountID, conversationID)
		record, ok := state.Records[key]
		if !ok {
			return nil
		}
		if !activityAt.IsZero() && (record.LastActivityAt == nil || activityAt.After(*record.LastActivityAt)) {
			record.LastActivityAt = timePtr(activityAt.UTC())
		}
		if cacheState != "" {
			record.CacheState = cacheState
		}
		record.Active = active
		state.Records[key] = record
		return nil
	})
}

func (s *Service) MarkTrackingIncomplete(ctx context.Context, accountID, errorClass string) error {
	err := s.mutate(ctx, func(state *State) error {
		state.TrackingComplete = false
		state.TrackingHealth = "tracking_incomplete"
		if accountID != "" {
			account, ok := state.Accounts[accountID]
			if ok {
				account.TrackingComplete = false
				state.Accounts[accountID] = account
			}
			for key, record := range state.Records {
				if record.AccountID == accountID {
					record.TrackingComplete = false
					if errorClass != "" {
						record.LastErrorClass = errorClass
					}
					state.Records[key] = record
				}
			}
		}
		return nil
	})
	if err != nil {
		s.markUnhealthy()
		return wrappedPersist(err)
	}
	return nil
}

// ObserveGatewayTurn 在单次事务中原子完成“查询记录 + 新建归属入账 + 更新活跃与缓存态”，
// 将原 3 次整文件读取与 2 次写盘合并为 1 次读盘 + 至多 1 次写盘。
func (s *Service) ObserveGatewayTurn(ctx context.Context, accountID, expectedSubject, conversationID string, at time.Time, cacheState string, continued bool) (existed bool, tracked bool, err error) {
	if accountID == "" || expectedSubject == "" || conversationID == "" {
		return false, false, errParam("account_id, expected subject and conversation_id are required")
	}
	if at.IsZero() {
		at = s.clock.Now().UTC()
	} else {
		at = at.UTC()
	}
	errNoWrite := errors.New("conversations: observe skipped")
	mutateErr := s.mutate(ctx, func(state *State) error {
		now := s.clock.Now().UTC()
		key := recordKey(accountID, conversationID)
		record, ok := state.Records[key]
		existed = ok
		if ok {
			if record.ExpectedSubject != expectedSubject || record.Origin != OriginGateway || record.Evidence != EvidenceGatewayCreated {
				return errNoWrite
			}
			if !at.IsZero() && (record.LastActivityAt == nil || at.After(*record.LastActivityAt)) {
				record.LastActivityAt = timePtr(at)
			}
			if cacheState != "" {
				record.CacheState = cacheState
			}
			record.Active = false
			state.Records[key] = record
			tracked = true
			return nil
		}
		if continued {
			return errNoWrite
		}
		account, accOK := state.Accounts[accountID]
		if accOK && account.Subject != "" && account.Subject != expectedSubject {
			state.TrackingComplete = false
			account.TrackingComplete = false
			state.Accounts[accountID] = account
			return errIdentityChanged
		}
		if !accOK {
			account = Account{
				AccountID:        accountID,
				Subject:          expectedSubject,
				IdentityVerified: true,
				TrackingSince:    state.TrackingSince,
				TrackingComplete: state.TrackingComplete,
			}
			if account.TrackingSince.IsZero() {
				account.TrackingSince = now
				state.TrackingSince = now
			}
		}
		if !account.IdentityVerified {
			account.IdentityVerified = true
		}
		state.Accounts[accountID] = account
		state.Records[key] = Record{
			AccountID:        accountID,
			ConversationID:   conversationID,
			ExpectedSubject:  expectedSubject,
			Origin:           OriginGateway,
			Evidence:         EvidenceGatewayCreated,
			FirstObservedAt:  at,
			LastActivityAt:   timePtr(at),
			CleanupState:     CleanupNone,
			TrackingComplete: state.TrackingComplete,
			CacheState:       cacheState,
			Active:           false,
		}
		tracked = true
		return nil
	})
	if errors.Is(mutateErr, errNoWrite) {
		return existed, false, nil
	}
	if errors.Is(mutateErr, errIdentityChanged) {
		return existed, false, newAPIError(409, "ROBIN_CONVERSATION_PREVIEW_CONFLICT", "account identity changed", false)
	}
	if mutateErr != nil {
		return existed, false, wrappedPersist(mutateErr)
	}
	return existed, tracked, nil
}

func (s *Service) FetchRecord(ctx context.Context, accountID, conversationID string) (Record, bool, error) {
	state, err := s.load(ctx)
	if err != nil {
		return Record{}, false, wrappedPersist(err)
	}
	record, ok := state.Records[recordKey(accountID, conversationID)]
	return record, ok, nil
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copied := value.UTC()
	return &copied
}

func timePtr(value time.Time) *time.Time {
	copied := value.UTC()
	return &copied
}

// ReserveImmediate 持久化未确认状态后才能派发。进程中断也不自动重删。
func (s *Service) ReserveImmediate(ctx context.Context, accountID, subject, id string) error {
	return s.mutate(ctx, func(state *State) error {
		key := recordKey(accountID, id)
		r, ok := state.Records[key]
		a := state.Accounts[accountID]
		if !ok || !state.TrackingComplete || !a.TrackingComplete || !a.IdentityVerified || a.Subject != subject || subject == "" || r.ExpectedSubject != subject || r.Origin != OriginGateway || r.Evidence != EvidenceGatewayCreated || !r.TrackingComplete || r.Active || r.CleanupPending || r.CleanupState != CleanupNone || s.IsGenerating(accountID, id) {
			return errors.New("immediate cleanup unavailable")
		}
		now := s.clock.Now().UTC()
		r.CleanupState = CleanupUnknown
		r.LastCleanupAt = &now
		r.Attempts++
		state.Records[key] = r
		return nil
	})
}
