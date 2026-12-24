package conversations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

type previewHashInput struct {
	Mode            string     `json:"mode"`
	AccountIDs      []string   `json:"account_ids"`
	From            *time.Time `json:"from,omitempty"`
	To              *time.Time `json:"to,omitempty"`
	SettingsVersion string     `json:"settings_version,omitempty"`
}

type listingHashInput struct {
	SettingsVersion  string              `json:"settings_version,omitempty"`
	TrackingSince    time.Time           `json:"tracking_since"`
	TrackingComplete bool                `json:"tracking_complete"`
	TrackingHealth   string              `json:"tracking_health,omitempty"`
	Accounts         []Account           `json:"accounts"`
	Records          []Record            `json:"records"`
	Protections      []listingProtection `json:"protections"`
}

type listingProtection struct {
	Key        string     `json:"key"`
	Protection Protection `json:"protection"`
}

func normalizePreviewRequest(req PreviewRequest) (PreviewRequest, error) {
	if req.Mode == ModeAll {
		return PreviewRequest{}, errAllUnavailable()
	}
	if req.Mode != ModeGateway {
		return PreviewRequest{}, errParam("mode must be gateway")
	}
	if len(req.AccountIDs) == 0 {
		return PreviewRequest{}, errParam("account_ids is required and non-empty")
	}
	seen := make(map[string]bool, len(req.AccountIDs))
	ids := make([]string, 0, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		if strings.TrimSpace(id) == "" || id != strings.TrimSpace(id) {
			return PreviewRequest{}, errParam("account_ids contains invalid account ID")
		}
		if seen[id] {
			return PreviewRequest{}, errParam("account_ids must not contain duplicates")
		}
		seen[id] = true
		ids = append(ids, id)
	}
	sort.Strings(ids)
	normalized := PreviewRequest{Mode: ModeGateway, AccountIDs: ids}
	if (req.From == nil) != (req.To == nil) {
		return PreviewRequest{}, errParam("from and to must both be provided or both omitted")
	}
	if req.From != nil && req.To != nil {
		from := req.From.UTC()
		to := req.To.UTC()
		if !from.Before(to) {
			return PreviewRequest{}, errParam("from must be before to")
		}
		normalized.From = &from
		normalized.To = &to
	}
	return normalized, nil
}

func filtersHash(req PreviewRequest) string {
	input := previewHashInput{
		Mode:            req.Mode,
		AccountIDs:      append([]string(nil), req.AccountIDs...),
		From:            req.From,
		To:              req.To,
		SettingsVersion: "",
	}
	raw, _ := json.Marshal(input)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (s *Service) computeListingVersionLocked(ctx context.Context, state State, req PreviewRequest) (string, map[string]Protection, bool, error) {
	return s.computeListingVersion(ctx, state, req)
}

func (s *Service) computeListingVersion(ctx context.Context, state State, req PreviewRequest) (string, map[string]Protection, bool, error) {
	input := listingHashInput{
		SettingsVersion:  s.cfg.version(),
		TrackingSince:    state.TrackingSince,
		TrackingComplete: state.TrackingComplete,
		TrackingHealth:   state.TrackingHealth,
		Accounts:         make([]Account, 0, len(req.AccountIDs)),
		Records:          make([]Record, 0),
		Protections:      make([]listingProtection, 0),
	}
	selected := make(map[string]bool, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		selected[id] = true
		account, ok := state.Accounts[id]
		if !ok {
			account = Account{AccountID: id, TrackingComplete: false}
		}
		if account.TrackingSince.IsZero() {
			account.TrackingSince = state.TrackingSince
		}
		input.Accounts = append(input.Accounts, account)
	}
	records := make([]Record, 0)
	for _, record := range state.Records {
		if selected[record.AccountID] {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].AccountID != records[j].AccountID {
			return records[i].AccountID < records[j].AccountID
		}
		return records[i].ConversationID < records[j].ConversationID
	})
	protections := make(map[string]Protection, len(records))
	inspectFailed := false
	input.Records = records
	for _, record := range records {
		protection, err := s.inspect(ctx, record.AccountID, record.ConversationID)
		key := recordKey(record.AccountID, record.ConversationID)
		if err != nil {
			inspectFailed = true
			protection = Protection{}
		}
		protections[key] = protection
		input.Protections = append(input.Protections, listingProtection{Key: key, Protection: protection})
	}
	raw, _ := json.Marshal(input)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), protections, inspectFailed, nil
}

func (s *Service) Preview(ctx context.Context, p Principal, req PreviewRequest) (Preview, error) {
	if p.AdminID == "" {
		return Preview{}, newAPIError(403, "ROBIN_CONSOLE_AUTH_REQUIRED", "admin principal required", false)
	}
	if !s.cfg.enabled() {
		return Preview{}, errFeatureDisabled()
	}
	normalized, err := normalizePreviewRequest(req)
	if err != nil {
		return Preview{}, err
	}
	preview, err := s.buildPreview(ctx, normalized, p, "", nil, nil)
	if err != nil {
		return Preview{}, err
	}
	if p.AdminID == "scheduler" {
		if !preview.Complete || len(preview.Candidates) == 0 {
			return preview, nil
		}
		// The scheduler only needs the frozen candidate list. Do not duplicate the whole ledger in every job.
		preview.Excluded = []PreviewItem{}
		preview.Protected = []PreviewItem{}
	}
	if err := s.mutate(ctx, func(state *State) error {
		state.Previews[preview.PreviewID] = preview
		state.Audits = append(state.Audits, AuditEvent{
			EventID:        newID("evt"),
			PrincipalID:    p.AdminID,
			Mode:           ModeGateway,
			Action:         "preview_created",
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

func (s *Service) buildPreview(ctx context.Context, req PreviewRequest, p Principal, sourceJobID string, allowed map[string]bool, notBefore map[string]*time.Time) (Preview, error) {
	if !s.isHealthy() {
		return Preview{}, errPersistence(ErrPersistenceUnhealthy)
	}
	state, err := s.load(ctx)
	if err != nil {
		return Preview{}, wrappedPersist(err)
	}
	now := s.clock.Now().UTC()
	version, protections, inspectFailed, err := s.computeListingVersion(ctx, state, req)
	if err != nil {
		return Preview{}, wrappedPersist(err)
	}
	preview := Preview{
		PreviewID:       newID("prev"),
		Mode:            ModeGateway,
		PrincipalID:     p.AdminID,
		FiltersHash:     filtersHash(req),
		ListingVersion:  version,
		CreatedAt:       now,
		ExpiresAt:       now.Add(PreviewTTL),
		Accounts:        make([]PreviewAccount, 0, len(req.AccountIDs)),
		Candidates:      make([]PreviewCandidate, 0),
		Protected:       make([]PreviewItem, 0),
		Excluded:        make([]PreviewItem, 0),
		Filters:         req,
		Counts:          make(map[string]int),
		DeleteCalls:     0,
		Complete:        state.TrackingComplete && s.isHealthy(),
		SettingsVersion: s.cfg.version(),
		SourceJobID:     sourceJobID,
	}
	for _, id := range req.AccountIDs {
		account, ok := state.Accounts[id]
		item := PreviewAccount{
			AccountID:        id,
			IdentityVerified: ok && account.IdentityVerified && account.Subject != "",
			TrackingSince:    account.TrackingSince,
		}
		if ok {
			item.Subject = account.Subject
		}
		if item.TrackingSince.IsZero() {
			item.TrackingSince = state.TrackingSince
		}
		if !ok || !account.IdentityVerified || account.Subject == "" || !account.TrackingComplete {
			preview.Complete = false
		}
		preview.Accounts = append(preview.Accounts, item)
	}
	if inspectFailed {
		preview.Complete = false
	}
	selected := make(map[string]bool, len(req.AccountIDs))
	for _, id := range req.AccountIDs {
		selected[id] = true
	}
	records := make([]Record, 0)
	for _, record := range state.Records {
		if selected[record.AccountID] {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		if records[i].AccountID != records[j].AccountID {
			return records[i].AccountID < records[j].AccountID
		}
		return records[i].ConversationID < records[j].ConversationID
	})
	for _, record := range records {
		key := recordKey(record.AccountID, record.ConversationID)
		if allowed != nil && !allowed[key] {
			continue
		}
		if !record.TrackingComplete {
			preview.Complete = false
		}
		if record.Origin != OriginGateway || record.Evidence != EvidenceGatewayCreated {
			preview.Excluded = append(preview.Excluded, previewItem(record, "origin_not_gateway", nil))
			preview.Counts["excluded_origin"]++
			preview.Counts["excluded"]++
			continue
		}
		if p.AdminID == "scheduler" && (req.From == nil || !record.FirstObservedAt.After(*req.From) || record.Attempts > 0 || record.LastCleanupAt != nil || record.CleanupState != CleanupNone) {
			continue
		}
		if record.CleanupState == CleanupUnknown || record.CleanupPending {
			preview.Excluded = append(preview.Excluded, previewItem(record, "cleanup_unconfirmed", nil))
			preview.Counts["excluded_cleanup"]++
			preview.Counts["excluded"]++
			continue
		}
		if record.CleanupState == CleanupConfirmed || record.CleanupState == CleanupAbsent {
			preview.Excluded = append(preview.Excluded, previewItem(record, "cleanup_completed", nil))
			preview.Counts["excluded_cleanup"]++
			preview.Counts["excluded"]++
			continue
		}
		if req.From != nil || req.To != nil {
			if record.LastActivityAt == nil {
				preview.Excluded = append(preview.Excluded, previewItem(record, "time_unknown", nil))
				preview.Counts["excluded_time_unknown"]++
				preview.Counts["excluded"]++
				continue
			}
			at := record.LastActivityAt.UTC()
			if at.Before(*req.From) || !at.Before(*req.To) {
				preview.Excluded = append(preview.Excluded, previewItem(record, "outside_time_range", nil))
				preview.Counts["excluded_time_range"]++
				preview.Counts["excluded"]++
				continue
			}
		}
		protection, ok := protections[key]
		if !ok {
			protection = Protection{}
		}
		if protection.Protected() {
			copied := protection
			preview.Protected = append(preview.Protected, previewItem(record, "active_or_cached", &copied))
			preview.Counts["protected"]++
			continue
		}
		if protection.Generation == 0 {
			protection.Generation = 1
		}
		candidate := PreviewCandidate{
			AccountID:       record.AccountID,
			ConversationID:  record.ConversationID,
			ExpectedSubject: record.ExpectedSubject,
			Origin:          record.Origin,
			Evidence:        record.Evidence,
			LastActivityAt:  cloneTime(record.LastActivityAt),
			CleanupState:    record.CleanupState,
			Attempts:        record.Attempts,
			Generation:      protection.Generation,
		}
		if notBefore != nil {
			candidate.NotBefore = cloneTime(notBefore[key])
		}
		preview.Candidates = append(preview.Candidates, candidate)
		preview.Counts["candidates"]++
	}
	if len(preview.Candidates) > MaxCandidates {
		return Preview{}, errBatchTooLarge()
	}
	preview.Counts["delete_calls"] = 0
	if len(preview.Candidates) == 0 && sourceJobID != "" {
		return Preview{}, errJobConflict()
	}
	return preview, nil
}

func previewItem(record Record, reason string, protection *Protection) PreviewItem {
	return PreviewItem{
		AccountID:       record.AccountID,
		ConversationID:  record.ConversationID,
		ExpectedSubject: record.ExpectedSubject,
		Origin:          record.Origin,
		Evidence:        record.Evidence,
		LastActivityAt:  cloneTime(record.LastActivityAt),
		Reason:          reason,
		Protection:      protection,
	}
}

func newID(prefix string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		now := time.Now().UTC().UnixNano()
		return prefix + "_" + hex.EncodeToString([]byte(time.Unix(0, now).Format("20060102150405.000000000")))
	}
	return prefix + "_" + hex.EncodeToString(raw[:])
}
