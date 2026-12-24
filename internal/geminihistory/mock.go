package geminihistory

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ListResponse is one scripted page or page error.
type ListResponse struct {
	Page ListPage
	Err  error
}

// DeleteResponse is one scripted outcome for a known conversation. A timeout
// error with a zero Result is normalized to an unknown result plus the same
// timeout error.
type DeleteResponse struct {
	Result DeleteResult
	Err    error
}

// RecheckResponse is one scripted recheck outcome for an account and listing.
type RecheckResponse struct {
	Result RecheckResult
	Err    error
}

type listKey struct {
	accountID string
	subject   string
	listingID string
}

type deleteKey struct {
	accountID      string
	subject        string
	conversationID string
	listingVersion string
}

type recheckKey struct {
	accountID      string
	subject        string
	listingVersion string
}

type idempotencyOwnerKey struct {
	accountID string
	subject   string
	key       string
}

type cursorBinding struct {
	listing listKey
	next    int
}

type mockListScript struct {
	responses  []ListResponse
	usedTokens map[string]bool
	seenIDs    map[string]bool
}

// MockAdapter is a pure in-memory, concurrency-safe contract fixture. It does
// not contain credentials, network clients, browser storage, or real upstream
// behavior. All scripts and cursors are local synthetic values.
type MockAdapter struct {
	mu sync.Mutex

	accounts map[string]AccountIdentity
	blocked  map[string]bool

	listScripts map[listKey]*mockListScript
	cursors     map[string]cursorBinding
	cursorSeq   uint64

	deleteScripts     map[deleteKey][]DeleteResponse
	deleteIdempotency map[deleteKey]string
	idempotencyOwners map[idempotencyOwnerKey]deleteKey
	receipts          map[deleteKey]string
	recheckScripts    map[recheckKey][]RecheckResponse

	capabilitiesCalls atomic.Int64
	listCalls         atomic.Int64
	deleteCalls       atomic.Int64
	recheckCalls      atomic.Int64
}

func NewMockAdapter() *MockAdapter {
	return &MockAdapter{
		accounts:          make(map[string]AccountIdentity),
		blocked:           make(map[string]bool),
		listScripts:       make(map[listKey]*mockListScript),
		cursors:           make(map[string]cursorBinding),
		deleteScripts:     make(map[deleteKey][]DeleteResponse),
		deleteIdempotency: make(map[deleteKey]string),
		idempotencyOwners: make(map[idempotencyOwnerKey]deleteKey),
		receipts:          make(map[deleteKey]string),
		recheckScripts:    make(map[recheckKey][]RecheckResponse),
	}
}

// RegisterAccount binds a synthetic local account ID to one expected OIDC
// subject. Rebinding an existing account to another subject is rejected.
func (m *MockAdapter) RegisterAccount(accountID, expectedSubject string, kind AccountKind) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.ensureAccountLocked(accountID, expectedSubject, kind)
	return err
}

// SetListScript replaces a listing's script and invalidates its old cursors.
// Empty intermediate next tokens are replaced with generated opaque synthetic
// cursors. Explicit tokens may be used to script a cursor loop.
func (m *MockAdapter) SetListScript(accountID, expectedSubject, listingID string, responses ...ListResponse) error {
	if listingID == "" || len(responses) == 0 {
		return contractError("list script requires a listing and at least one response")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(accountID, expectedSubject, AccountUnknown); err != nil {
		return err
	}

	key := listKey{accountID: accountID, subject: expectedSubject, listingID: listingID}
	cloned := make([]ListResponse, len(responses))
	bindings := make(map[string]cursorBinding)
	for i, response := range responses {
		cloned[i] = ListResponse{Page: cloneListPage(response.Page), Err: response.Err}
		token := cloned[i].Page.NextPageToken
		if token == "" && i < len(cloned)-1 && cloned[i].Err == nil {
			m.cursorSeq++
			token = fmt.Sprintf("synthetic-cursor-%06d", m.cursorSeq)
			cloned[i].Page.NextPageToken = token
		}
		if token == "" {
			continue
		}
		binding := cursorBinding{listing: key, next: i + 1}
		if existing, ok := m.cursors[token]; ok && existing.listing != key {
			return contractError("synthetic cursor is already bound to another listing")
		}
		// Keep the first binding when a later page repeats a token. List will
		// recognize the repeated/backward cursor as a loop.
		if _, exists := bindings[token]; !exists {
			bindings[token] = binding
		}
	}

	for token, binding := range m.cursors {
		if binding.listing == key {
			delete(m.cursors, token)
		}
	}
	for token, binding := range bindings {
		m.cursors[token] = binding
	}
	m.listScripts[key] = &mockListScript{
		responses:  cloned,
		usedTokens: make(map[string]bool),
		seenIDs:    make(map[string]bool),
	}
	return nil
}

// QueueDelete appends scripted outcomes for the joint account, subject,
// conversation and listing key. Retries must retain the request idempotency key.
func (m *MockAdapter) QueueDelete(req DeleteRequest, responses ...DeleteResponse) error {
	if len(responses) == 0 {
		return contractError("delete script requires at least one response")
	}
	if err := validateDeleteRequest(req); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(req.AccountID, req.ExpectedSubject, AccountUnknown); err != nil {
		return err
	}
	key := makeDeleteKey(req)
	m.deleteScripts[key] = append(m.deleteScripts[key], responses...)
	return nil
}

// QueueRecheck appends scripted outcomes for an account and frozen listing.
// The request Items are not used as a queue key; each actual Recheck response
// must still match its request items exactly.
func (m *MockAdapter) QueueRecheck(req RecheckRequest, responses ...RecheckResponse) error {
	if len(responses) == 0 {
		return contractError("recheck script requires at least one response")
	}
	if req.AccountID == "" || req.ExpectedSubject == "" || req.ListingVersion == "" {
		return contractError("recheck script requires account, subject and listing")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(req.AccountID, req.ExpectedSubject, AccountUnknown); err != nil {
		return err
	}
	key := recheckKey{accountID: req.AccountID, subject: req.ExpectedSubject, listingVersion: req.ListingVersion}
	m.recheckScripts[key] = append(m.recheckScripts[key], responses...)
	return nil
}

func (m *MockAdapter) Capabilities(ctx context.Context, account AccountRef) (CapabilitySet, error) {
	m.capabilitiesCalls.Add(1)
	if err := contextError(ctx); err != nil {
		return CapabilitySet{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	identity, err := m.ensureAccountLocked(account.LocalAccountID, account.ExpectedSubject, AccountUnknown)
	if err != nil {
		return CapabilitySet{}, err
	}
	now := time.Now().UTC()
	identity.VerifiedAt = now
	m.accounts[account.LocalAccountID] = identity

	unavailable := FeatureSupport{
		State:       SupportUnsupported,
		ReasonCode:  GeminiWebHistoryAPIUnavailable,
		EvidenceURL: OfficialHistoryHelpURL,
	}
	knownOnly := FeatureSupport{
		State:       SupportRestricted,
		ReasonCode:  GeminiWebHistoryAPIUnavailable,
		EvidenceURL: OfficialHistoryHelpURL,
	}
	surfaces := []Surface{
		SurfaceSidebar, SurfaceActivity, SurfacePinned,
		SurfacePublicLinks, SurfaceBranches, SurfaceOtherProducts,
	}
	surfaceSupport := make([]SurfaceSupport, 0, len(surfaces))
	for _, surface := range surfaces {
		evidenceURL := OfficialHistoryHelpURL
		if surface == SurfacePublicLinks {
			evidenceURL = OfficialPublicLinksManageURL
		}
		surfaceSupport = append(surfaceSupport, SurfaceSupport{
			Surface: surface,
			Support: FeatureSupport{
				State:       SupportUnknown,
				ReasonCode:  GeminiWebHistoryAPIUnavailable,
				EvidenceURL: evidenceURL,
			},
		})
	}

	return CapabilitySet{
		Account:                identity,
		Enumerate:              unavailable,
		DeleteKnownID:          knownOnly,
		Recheck:                knownOnly,
		OriginClassification:   unavailable,
		FullClean:              unavailable,
		Surfaces:               surfaceSupport,
		OfficialManageURL:      OfficialHistoryManageURL,
		OfficialHelpURL:        OfficialHistoryHelpURL,
		OfficialPublicLinksURL: OfficialPublicLinksManageURL,
		CheckedAt:              now,
	}, nil
}

func (m *MockAdapter) List(ctx context.Context, req ListRequest) (ListPage, error) {
	m.listCalls.Add(1)
	if err := contextError(ctx); err != nil {
		return ListPage{}, err
	}
	if req.Account.LocalAccountID == "" || req.Account.ExpectedSubject == "" || req.ListingID == "" {
		return ListPage{}, contractError("list requires account, expected subject and listing")
	}
	if req.Limit < 0 {
		return ListPage{}, contractError("list limit cannot be negative")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(req.Account.LocalAccountID, req.Account.ExpectedSubject, AccountUnknown); err != nil {
		return ListPage{}, err
	}
	key := listKey{accountID: req.Account.LocalAccountID, subject: req.Account.ExpectedSubject, listingID: req.ListingID}
	script, ok := m.listScripts[key]
	if !ok {
		return ListPage{}, NewError(ErrUnsupported, "no synthetic list script for this listing", 0)
	}

	index := 0
	if req.PageToken != "" {
		binding, exists := m.cursors[req.PageToken]
		if !exists || binding.listing != key || script.usedTokens[req.PageToken] {
			return ListPage{}, NewError(ErrInvalidCursor, "cursor is unknown, reused, or bound to another account/listing", 0)
		}
		index = binding.next
	}
	if index < 0 || index >= len(script.responses) {
		return ListPage{}, NewError(ErrIncompletePage, "scripted listing has a missing page", 0)
	}
	response := script.responses[index]
	if response.Err != nil {
		return ListPage{}, classifiedError(response.Err)
	}
	page := cloneListPage(response.Page)
	if err := validateAccountIdentity(page.Account, req.Account.LocalAccountID, req.Account.ExpectedSubject); err != nil {
		m.blockIdentityOnError(req.Account.LocalAccountID, err)
		return ListPage{}, err
	}
	if page.ListingID == "" || page.ListingID != req.ListingID {
		return ListPage{}, contractError("page listing does not match the frozen listing")
	}
	if page.ObservedAt.IsZero() {
		return ListPage{}, contractError("page is missing observation time")
	}
	if page.Integrity == "" {
		return ListPage{}, contractError("page is missing integrity evidence")
	}
	if page.Integrity != IntegrityComplete {
		return ListPage{}, NewError(ErrIncompletePage, "scripted page is not complete", 0)
	}
	if req.Limit > 0 && len(page.Items) > req.Limit {
		return ListPage{}, NewError(ErrIncompletePage, "scripted page exceeds the requested limit", 0)
	}
	if len(page.Items) == 0 && page.NextPageToken != "" {
		return ListPage{}, NewError(ErrIncompletePage, "empty intermediate page", 0)
	}
	if page.NextPageToken != "" {
		binding, exists := m.cursors[page.NextPageToken]
		if !exists || binding.listing != key || binding.next <= index {
			return ListPage{}, NewError(ErrInvalidCursor, "page emits an invalid or looping cursor", 0)
		}
	}

	pageIDs := make(map[string]bool, len(page.Items))
	for _, item := range page.Items {
		if err := validateConversationMeta(item); err != nil {
			return ListPage{}, err
		}
		if pageIDs[item.ID] || script.seenIDs[item.ID] {
			return ListPage{}, NewError(ErrIncompletePage, "duplicate conversation in frozen listing", 0)
		}
		pageIDs[item.ID] = true
	}
	if req.PageToken != "" {
		script.usedTokens[req.PageToken] = true
	}
	for id := range pageIDs {
		script.seenIDs[id] = true
	}
	return page, nil
}

func (m *MockAdapter) Delete(ctx context.Context, req DeleteRequest) (DeleteResult, error) {
	m.deleteCalls.Add(1)
	if err := contextError(ctx); err != nil {
		result := unknownDeleteResult(req)
		return result, NewError(ErrTimeoutUnknown, "delete outcome is unknown after context completion", 0)
	}
	if err := validateDeleteRequest(req); err != nil {
		return DeleteResult{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(req.AccountID, req.ExpectedSubject, AccountUnknown); err != nil {
		return DeleteResult{}, err
	}
	key := makeDeleteKey(req)
	responses := m.deleteScripts[key]
	if len(responses) == 0 {
		return DeleteResult{}, NewError(ErrPermission, "known conversation is not scripted for this account/listing", 0)
	}
	if previous := m.deleteIdempotency[key]; previous != "" && previous != req.IdempotencyKey {
		return DeleteResult{}, contractError("idempotency key changed for a frozen logical delete")
	}
	ownerKey := idempotencyOwnerKey{accountID: req.AccountID, subject: req.ExpectedSubject, key: req.IdempotencyKey}
	if owner, exists := m.idempotencyOwners[ownerKey]; exists && owner != key {
		return DeleteResult{}, contractError("idempotency key is already bound to another conversation/listing")
	}
	m.deleteIdempotency[key] = req.IdempotencyKey
	m.idempotencyOwners[ownerKey] = key

	response := responses[0]
	m.deleteScripts[key] = responses[1:]
	if response.Err != nil {
		adapterErr := classifiedError(response.Err)
		if adapterErr.Kind() == ErrTimeoutUnknown {
			result := response.Result
			if result == (DeleteResult{}) {
				result = unknownDeleteResult(req)
			}
			if result.Status != DeleteUnknown {
				return DeleteResult{}, contractError("timeout-unknown must carry an unknown delete result")
			}
			if err := validateDeleteResult(req, result); err != nil {
				m.blockIdentityOnError(req.AccountID, err)
				return DeleteResult{}, err
			}
			// Both values are intentionally returned: callers must recheck and
			// must not blindly issue another delete.
			return result, adapterErr
		}
		if response.Result != (DeleteResult{}) {
			return DeleteResult{}, contractError("non-timeout delete error cannot carry a result")
		}
		return DeleteResult{}, adapterErr
	}
	if err := validateDeleteResult(req, response.Result); err != nil {
		m.blockIdentityOnError(req.AccountID, err)
		return DeleteResult{}, err
	}
	if response.Result.Status == DeleteUnknown {
		return DeleteResult{}, contractError("unknown delete result requires a timeout-unknown error")
	}
	if response.Result.Status == DeleteAccepted {
		m.receipts[key] = response.Result.Receipt
	}
	return response.Result, nil
}

// DeleteKnown implements KnownConversationGateway by using the same strictly
// keyed path as Adapter.Delete. It does not add enumeration or C2 behavior.
func (m *MockAdapter) DeleteKnown(ctx context.Context, req DeleteRequest) (DeleteResult, error) {
	return m.Delete(ctx, req)
}

func (m *MockAdapter) Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error) {
	m.recheckCalls.Add(1)
	if err := contextError(ctx); err != nil {
		return RecheckResult{}, err
	}
	if req.AccountID == "" || req.ExpectedSubject == "" || req.ListingVersion == "" {
		return RecheckResult{}, contractError("recheck requires account, expected subject and listing")
	}
	requestIDs := make(map[string]bool, len(req.Items))
	for _, item := range req.Items {
		if item.ConversationID == "" {
			return RecheckResult{}, contractError("recheck item is missing conversation ID")
		}
		if requestIDs[item.ConversationID] {
			return RecheckResult{}, contractError("recheck contains duplicate conversation ID")
		}
		requestIDs[item.ConversationID] = true
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.ensureAccountLocked(req.AccountID, req.ExpectedSubject, AccountUnknown); err != nil {
		return RecheckResult{}, err
	}
	key := recheckKey{accountID: req.AccountID, subject: req.ExpectedSubject, listingVersion: req.ListingVersion}
	responses := m.recheckScripts[key]
	if len(responses) == 0 {
		return RecheckResult{}, contractError("no synthetic recheck script for this account/listing")
	}
	response := responses[0]
	m.recheckScripts[key] = responses[1:]
	if response.Err != nil {
		if response.Result.AccountID != "" || response.Result.ExpectedSubject != "" || len(response.Result.Items) != 0 || !response.Result.ObservedAt.IsZero() {
			return RecheckResult{}, contractError("recheck error cannot also carry a result")
		}
		return RecheckResult{}, classifiedError(response.Err)
	}
	result := cloneRecheckResult(response.Result)
	if err := validateResultIdentity(req.AccountID, req.ExpectedSubject, result.AccountID, result.ExpectedSubject); err != nil {
		m.blockIdentityOnError(req.AccountID, err)
		return RecheckResult{}, err
	}
	if result.ObservedAt.IsZero() {
		return RecheckResult{}, contractError("recheck result is missing observation time")
	}
	if len(result.Items) != len(req.Items) {
		return RecheckResult{}, contractError("recheck result does not match the frozen item count")
	}
	for i, item := range result.Items {
		if item.ConversationID != req.Items[i].ConversationID {
			return RecheckResult{}, contractError("recheck result changed item identity or order")
		}
		if err := validatePresenceResult(item); err != nil {
			return RecheckResult{}, err
		}
		if receipt := req.Items[i].Receipt; receipt != "" {
			deleteID := deleteKey{
				accountID: req.AccountID, subject: req.ExpectedSubject,
				conversationID: item.ConversationID, listingVersion: req.ListingVersion,
			}
			if issued, exists := m.receipts[deleteID]; exists && issued != receipt {
				return RecheckResult{}, contractError("recheck receipt is not bound to this account/conversation/listing")
			}
		}
	}
	return result, nil
}

// The counters are safe for concurrent test assertions and never expose
// credentials, conversation contents, or upstream responses.
func (m *MockAdapter) CapabilitiesCalls() int64 { return m.capabilitiesCalls.Load() }
func (m *MockAdapter) ListCalls() int64         { return m.listCalls.Load() }
func (m *MockAdapter) DeleteCalls() int64       { return m.deleteCalls.Load() }
func (m *MockAdapter) RecheckCalls() int64      { return m.recheckCalls.Load() }

func (m *MockAdapter) ensureAccountLocked(accountID, subject string, kind AccountKind) (AccountIdentity, error) {
	if accountID == "" || subject == "" {
		return AccountIdentity{}, contractError("account ID and expected subject are required")
	}
	if m.blocked[accountID] {
		return AccountIdentity{}, identityError("account processing is stopped after an identity mismatch")
	}
	if existing, ok := m.accounts[accountID]; ok {
		if existing.Subject != subject {
			m.blocked[accountID] = true
			return AccountIdentity{}, identityError("account subject changed")
		}
		if kind != "" && kind != AccountUnknown {
			existing.Kind = kind
			m.accounts[accountID] = existing
		}
		return existing, nil
	}
	if kind == "" {
		kind = AccountUnknown
	}
	if !validAccountKind(kind) {
		return AccountIdentity{}, contractError("invalid account kind")
	}
	identity := AccountIdentity{
		LocalAccountID: accountID,
		Subject:        subject,
		Kind:           kind,
		VerifiedAt:     time.Now().UTC(),
	}
	m.accounts[accountID] = identity
	return identity, nil
}

func (m *MockAdapter) blockIdentityOnError(accountID string, err error) {
	if adapterErr := classifiedError(err); adapterErr.Kind() == ErrIdentityMismatch {
		m.blocked[accountID] = true
	}
}

func validateDeleteRequest(req DeleteRequest) error {
	if req.AccountID == "" || req.ExpectedSubject == "" || req.ConversationID == "" || req.ListingVersion == "" || req.IdempotencyKey == "" {
		return contractError("delete requires account, subject, conversation, listing and idempotency key")
	}
	return nil
}

func makeDeleteKey(req DeleteRequest) deleteKey {
	return deleteKey{
		accountID: req.AccountID, subject: req.ExpectedSubject,
		conversationID: req.ConversationID, listingVersion: req.ListingVersion,
	}
}

func unknownDeleteResult(req DeleteRequest) DeleteResult {
	return DeleteResult{
		AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject,
		ConversationID: req.ConversationID, Status: DeleteUnknown,
		ObservedAt: time.Now().UTC(),
	}
}

func validateDeleteResult(req DeleteRequest, result DeleteResult) error {
	if err := validateResultIdentity(req.AccountID, req.ExpectedSubject, result.AccountID, result.ExpectedSubject); err != nil {
		return err
	}
	if result.ConversationID == "" || result.ConversationID != req.ConversationID {
		return contractError("delete result conversation does not match the request")
	}
	if result.ObservedAt.IsZero() {
		return contractError("delete result is missing observation time")
	}
	switch result.Status {
	case DeleteAccepted:
		if result.Receipt == "" {
			return contractError("accepted delete requires an opaque receipt")
		}
	case DeleteConfirmed, DeleteAlreadyAbsent, DeleteUnknown:
		// Unknown is paired with ErrTimeoutUnknown by Delete.
	default:
		return contractError("delete result has an unknown or missing status")
	}
	return nil
}

func validateResultIdentity(expectedAccount, expectedSubject, actualAccount, actualSubject string) error {
	if actualAccount == "" || actualSubject == "" || actualAccount != expectedAccount || actualSubject != expectedSubject {
		return identityError("result account ID and subject must both match the request")
	}
	return nil
}

func validateAccountIdentity(identity AccountIdentity, expectedAccount, expectedSubject string) error {
	if identity.LocalAccountID == "" || identity.Subject == "" || identity.LocalAccountID != expectedAccount || identity.Subject != expectedSubject {
		return identityError("account identity must match both local account ID and expected subject")
	}
	if !validAccountKind(identity.Kind) {
		return contractError("account identity has an invalid or missing kind")
	}
	if identity.VerifiedAt.IsZero() {
		return contractError("account identity is missing verification time")
	}
	return nil
}

func validAccountKind(kind AccountKind) bool {
	return kind == AccountPersonal || kind == AccountManaged || kind == AccountUnknown
}

func validateConversationMeta(item ConversationMeta) error {
	if item.ID == "" {
		return contractError("conversation metadata is missing ID")
	}
	if item.Origin != OriginGateway && item.Origin != OriginManual && item.Origin != OriginUnknown {
		return contractError("conversation metadata has invalid or missing origin")
	}
	if !validTriState(item.Pinned) || !validTriState(item.Shared) {
		return contractError("conversation metadata must provide explicit pinned/shared tri-state evidence")
	}
	for _, surface := range item.Surfaces {
		if !validSurface(surface) {
			return contractError("conversation metadata has an invalid surface")
		}
	}
	return nil
}

func validTriState(state TriState) bool {
	return state == TriUnknown || state == TriYes || state == TriNo
}

func validSurface(surface Surface) bool {
	switch surface {
	case SurfaceSidebar, SurfaceActivity, SurfacePinned, SurfacePublicLinks, SurfaceBranches, SurfaceOtherProducts:
		return true
	default:
		return false
	}
}

func validatePresenceResult(item PresenceResult) error {
	switch item.Presence {
	case PresencePresent, PresenceAbsent:
		if !authoritativeBasis(item.Basis) || item.Integrity != IntegrityComplete {
			return contractError("present/absent recheck requires authoritative basis and complete integrity")
		}
	case PresenceUnknown:
		if item.Basis != BasisNone || item.Integrity != IntegrityUnknown {
			return contractError("unknown recheck must explicitly use no basis and unknown integrity")
		}
	default:
		return contractError("recheck result has an unknown or missing presence")
	}
	return nil
}

func authoritativeBasis(basis EvidenceBasis) bool {
	return basis == BasisDirectLookup || basis == BasisCompleteListing || basis == BasisProviderConfirmation
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return contractError("context is required")
	}
	if ctx.Err() != nil {
		return NewError(ErrTemporary, "context ended before scripted adapter dispatch", 0)
	}
	return nil
}

func cloneListPage(page ListPage) ListPage {
	cloned := page
	cloned.Items = make([]ConversationMeta, len(page.Items))
	for i, item := range page.Items {
		cloned.Items[i] = item
		cloned.Items[i].CreatedAt = cloneTimePointer(item.CreatedAt)
		cloned.Items[i].LastActivityAt = cloneTimePointer(item.LastActivityAt)
		cloned.Items[i].Surfaces = append([]Surface(nil), item.Surfaces...)
	}
	return cloned
}

func cloneRecheckResult(result RecheckResult) RecheckResult {
	result.Items = append([]PresenceResult(nil), result.Items...)
	return result
}

func cloneTimePointer(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

var _ Adapter = (*MockAdapter)(nil)
var _ KnownConversationGateway = (*MockAdapter)(nil)
