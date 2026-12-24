// Package geminihistory defines the Gemini web-history adapter contract.
//
// Production C2 (full enumeration and cleaning) is intentionally unavailable.
// The in-memory adapter in this package is a synthetic contract fixture, not
// evidence that a real Gemini web-history API exists.
package geminihistory

import (
	"context"
	"time"
)

const (
	// GeminiWebHistoryAPIUnavailable is the stable reason code for disabled C2.
	GeminiWebHistoryAPIUnavailable = "GEMINI_WEB_HISTORY_API_UNAVAILABLE"
	// ReasonGeminiWebHistoryAPIUnavailable is an explicit alias for callers
	// that name reason constants with a Reason prefix.
	ReasonGeminiWebHistoryAPIUnavailable = GeminiWebHistoryAPIUnavailable

	OfficialHistoryManageURL     = "https://myactivity.google.com/product/gemini"
	OfficialHistoryHelpURL       = "https://support.google.com/gemini/answer/13278892?hl=zh-Hans"
	OfficialPublicLinksManageURL = "https://gemini.google.com/sharing"
)

type SupportState string

const (
	SupportSupported   SupportState = "supported"
	SupportRestricted  SupportState = "restricted"
	SupportUnsupported SupportState = "unsupported"
	SupportUnknown     SupportState = "unknown"
)

type AccountKind string

const (
	AccountPersonal AccountKind = "personal"
	AccountManaged  AccountKind = "managed"
	AccountUnknown  AccountKind = "unknown"
)

type Surface string

const (
	SurfaceSidebar       Surface = "sidebar"
	SurfaceActivity      Surface = "activity"
	SurfacePinned        Surface = "pinned"
	SurfacePublicLinks   Surface = "public_links"
	SurfaceBranches      Surface = "branches"
	SurfaceOtherProducts Surface = "other_products"
)

type Origin string

const (
	OriginGateway Origin = "gateway"
	OriginManual  Origin = "manual"
	OriginUnknown Origin = "unknown"
)

type TriState string

const (
	TriUnknown TriState = "unknown"
	TriYes     TriState = "yes"
	TriNo      TriState = "no"
)

type Integrity string

const (
	IntegrityComplete   Integrity = "complete"
	IntegrityIncomplete Integrity = "incomplete"
	IntegrityUnknown    Integrity = "unknown"
)

type AccountRef struct {
	LocalAccountID  string
	ExpectedSubject string
}

type AccountIdentity struct {
	LocalAccountID string
	Subject        string
	Kind           AccountKind
	VerifiedAt     time.Time
}

type FeatureSupport struct {
	State       SupportState
	ReasonCode  string
	EvidenceURL string
}

type SurfaceSupport struct {
	Surface Surface
	Support FeatureSupport
}

type CapabilitySet struct {
	Account                AccountIdentity
	Enumerate              FeatureSupport
	DeleteKnownID          FeatureSupport
	Recheck                FeatureSupport
	OriginClassification   FeatureSupport
	FullClean              FeatureSupport
	Surfaces               []SurfaceSupport
	OfficialManageURL      string
	OfficialHelpURL        string
	OfficialPublicLinksURL string
	CheckedAt              time.Time
}

type ConversationMeta struct {
	ID             string
	Origin         Origin
	CreatedAt      *time.Time
	LastActivityAt *time.Time
	Pinned         TriState
	Shared         TriState
	Surfaces       []Surface
}

type ListRequest struct {
	Account   AccountRef
	ListingID string
	PageToken string
	Limit     int
}

type ListPage struct {
	Account          AccountIdentity
	ListingID        string
	Items            []ConversationMeta
	NextPageToken    string
	Integrity        Integrity
	IncompleteReason string
	ObservedAt       time.Time
}

type DeleteStatus string

const (
	DeleteAccepted      DeleteStatus = "accepted"
	DeleteConfirmed     DeleteStatus = "confirmed"
	DeleteAlreadyAbsent DeleteStatus = "already_absent"
	DeleteUnknown       DeleteStatus = "unknown"
)

// DeleteRequest is shared with the conversations service. ListingVersion binds
// the operation to a frozen listing; it must never be replaced by a client-side
// conversation list.
type DeleteRequest struct {
	AccountID       string
	ExpectedSubject string
	ConversationID  string
	ListingVersion  string
	IdempotencyKey  string
}

// DeleteResult deliberately exposes AccountID and ExpectedSubject directly so
// every result can be checked against both parts of the request identity.
type DeleteResult struct {
	AccountID       string
	ExpectedSubject string
	ConversationID  string
	Status          DeleteStatus
	Receipt         string
	ObservedAt      time.Time
}

type RecheckRef struct {
	ConversationID string
	Receipt        string
}

// RecheckRequest uses the same account and frozen-listing fields as
// DeleteRequest so internal/conversations can alias these types directly.
type RecheckRequest struct {
	AccountID       string
	ExpectedSubject string
	ListingVersion  string
	Items           []RecheckRef
}

type Presence string

const (
	PresencePresent Presence = "present"
	PresenceAbsent  Presence = "absent"
	PresenceUnknown Presence = "unknown"
)

type EvidenceBasis string

const (
	BasisDirectLookup         EvidenceBasis = "direct_lookup"
	BasisCompleteListing      EvidenceBasis = "complete_listing"
	BasisProviderConfirmation EvidenceBasis = "provider_confirmation"
	BasisNone                 EvidenceBasis = "none"
)

type PresenceResult struct {
	ConversationID string
	Presence       Presence
	Basis          EvidenceBasis
	Integrity      Integrity
}

type RecheckResult struct {
	AccountID       string
	ExpectedSubject string
	Items           []PresenceResult
	ObservedAt      time.Time
}

type ErrorKind string

const (
	ErrUnsupported       ErrorKind = "unsupported"
	ErrPermission        ErrorKind = "permission_denied"
	ErrIdentityMismatch  ErrorKind = "identity_mismatch"
	ErrInvalidCursor     ErrorKind = "invalid_cursor"
	ErrIncompletePage    ErrorKind = "incomplete_page"
	ErrTemporary         ErrorKind = "temporary"
	ErrRateLimited       ErrorKind = "rate_limited"
	ErrTimeoutUnknown    ErrorKind = "timeout_unknown"
	ErrContractViolation ErrorKind = "contract_violation"
)

type AdapterError interface {
	error
	Kind() ErrorKind
	Retryable() bool
	RetryAfter() time.Duration
}

// Adapter includes the research-only List operation. A simulated List response
// never upgrades Capabilities.Enumerate or Capabilities.FullClean.
type Adapter interface {
	Capabilities(ctx context.Context, account AccountRef) (CapabilitySet, error)
	List(ctx context.Context, req ListRequest) (ListPage, error)
	Delete(ctx context.Context, req DeleteRequest) (DeleteResult, error)
	Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error)
}

// KnownConversationGateway is the production C1-facing surface. It has no List
// method and therefore cannot be used to imply full-history enumeration.
type KnownConversationGateway interface {
	DeleteKnown(ctx context.Context, req DeleteRequest) (DeleteResult, error)
	Recheck(ctx context.Context, req RecheckRequest) (RecheckResult, error)
}
