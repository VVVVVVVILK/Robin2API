package geminihistory

import (
	"context"
	"errors"
	"testing"
	"time"
)

var syntheticTime = time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC)

func TestCapabilitiesKeepC2DisabledDuringSyntheticList(t *testing.T) {
	mock := NewMockAdapter()
	account := testAccountRef("acct-a", "sub-a")
	capabilities, err := mock.Capabilities(context.Background(), account)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	assertDisabledCapabilities(t, capabilities)
	if capabilities.OfficialManageURL != OfficialHistoryManageURL ||
		capabilities.OfficialHelpURL != OfficialHistoryHelpURL ||
		capabilities.OfficialPublicLinksURL != OfficialPublicLinksManageURL {
		t.Fatalf("official links changed: %+v", capabilities)
	}
	if capabilities.DeleteKnownID.State != SupportRestricted || capabilities.Recheck.State != SupportRestricted {
		t.Fatalf("mock C1 capabilities must remain restricted: %+v", capabilities)
	}
	if mock.DeleteCalls() != 0 || mock.ListCalls() != 0 || mock.RecheckCalls() != 0 {
		t.Fatalf("capability probing caused side effects: delete=%d list=%d recheck=%d",
			mock.DeleteCalls(), mock.ListCalls(), mock.RecheckCalls())
	}

	mustSetList(t, mock, "acct-a", "sub-a", "listing-disabled", ListResponse{
		Page: testListPage("acct-a", "sub-a", "listing-disabled", testMeta("conv-one", OriginUnknown)),
	})
	if _, err := mock.List(context.Background(), ListRequest{Account: account, ListingID: "listing-disabled"}); err != nil {
		t.Fatalf("synthetic List: %v", err)
	}
	capabilities, err = mock.Capabilities(context.Background(), account)
	if err != nil {
		t.Fatalf("Capabilities after synthetic List: %v", err)
	}
	assertDisabledCapabilities(t, capabilities)
	if mock.DeleteCalls() != 0 {
		t.Fatalf("preview/list called Delete %d times", mock.DeleteCalls())
	}
}

func TestListTwoPagesComplete(t *testing.T) {
	mock := NewMockAdapter()
	mustSetList(t, mock, "acct-a", "sub-a", "listing-two",
		ListResponse{Page: testListPage("acct-a", "sub-a", "listing-two",
			testMeta("conv-gateway", OriginGateway), testMeta("conv-manual", OriginManual))},
		ListResponse{Page: testListPage("acct-a", "sub-a", "listing-two",
			testMeta("conv-unknown", OriginUnknown))},
	)

	first, err := mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-two", Limit: 2,
	})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	if first.NextPageToken == "" || first.Integrity != IntegrityComplete || len(first.Items) != 2 {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second, err := mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-two",
		PageToken: first.NextPageToken, Limit: 2,
	})
	if err != nil {
		t.Fatalf("second page: %v", err)
	}
	if second.NextPageToken != "" || second.Integrity != IntegrityComplete || len(second.Items) != 1 {
		t.Fatalf("unexpected final page: %+v", second)
	}
	if first.ListingID != second.ListingID || first.ListingID != "listing-two" {
		t.Fatalf("listing ID changed: %q vs %q", first.ListingID, second.ListingID)
	}
	gotOrder := []string{first.Items[0].ID, first.Items[1].ID, second.Items[0].ID}
	wantOrder := []string{"conv-gateway", "conv-manual", "conv-unknown"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("order = %v, want %v", gotOrder, wantOrder)
		}
	}
	for _, item := range append(append([]ConversationMeta(nil), first.Items...), second.Items...) {
		if item.CreatedAt != nil {
			t.Fatalf("synthetic missing-time fixture gained CreatedAt: %+v", item)
		}
		if item.Pinned != TriUnknown || item.Shared != TriUnknown {
			t.Fatalf("tri-state evidence was guessed: %+v", item)
		}
	}
	if mock.ListCalls() != 2 || mock.DeleteCalls() != 0 {
		t.Fatalf("preview counts: list=%d delete=%d", mock.ListCalls(), mock.DeleteCalls())
	}
}

func TestCrossAccountSameIDAndCursorIsolation(t *testing.T) {
	mock := NewMockAdapter()
	for _, fixture := range []struct {
		account string
		subject string
		listing string
		lastID  string
		origin  Origin
	}{
		{"acct-a", "sub-a", "listing-a", "conv-a-last", OriginGateway},
		{"acct-b", "sub-b", "listing-b", "conv-b-last", OriginManual},
	} {
		mustSetList(t, mock, fixture.account, fixture.subject, fixture.listing,
			ListResponse{Page: testListPage(fixture.account, fixture.subject, fixture.listing,
				testMeta("conv-same", fixture.origin))},
			ListResponse{Page: testListPage(fixture.account, fixture.subject, fixture.listing,
				testMeta(fixture.lastID, OriginUnknown))},
		)
	}

	pageA, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-a"})
	if err != nil {
		t.Fatalf("account A first page: %v", err)
	}
	pageB, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-b", "sub-b"), ListingID: "listing-b"})
	if err != nil {
		t.Fatalf("account B first page: %v", err)
	}
	if pageA.Items[0].ID != "conv-same" || pageB.Items[0].ID != "conv-same" ||
		pageA.Items[0].Origin != OriginGateway || pageB.Items[0].Origin != OriginManual {
		t.Fatalf("same ID was incorrectly deduplicated or merged: A=%+v B=%+v", pageA.Items, pageB.Items)
	}
	_, err = mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-b", "sub-b"), ListingID: "listing-b", PageToken: pageA.NextPageToken,
	})
	requireErrorKind(t, err, ErrInvalidCursor)

	lastA, err := mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-a", PageToken: pageA.NextPageToken,
	})
	if err != nil {
		t.Fatalf("account A own cursor: %v", err)
	}
	lastB, err := mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-b", "sub-b"), ListingID: "listing-b", PageToken: pageB.NextPageToken,
	})
	if err != nil {
		t.Fatalf("account B own cursor: %v", err)
	}
	if lastA.Items[0].ID != "conv-a-last" || lastB.Items[0].ID != "conv-b-last" {
		t.Fatalf("accounts crossed pages: A=%+v B=%+v", lastA.Items, lastB.Items)
	}

	reqA := testDeleteRequest("acct-a", "sub-a", "conv-same", "listing-a", "idem-a")
	reqB := testDeleteRequest("acct-b", "sub-b", "conv-same", "listing-b", "idem-b")
	mustQueueDelete(t, mock, reqA, DeleteResponse{Result: testDeleteResult(reqA, DeleteAccepted)})
	mustQueueDelete(t, mock, reqB, DeleteResponse{Result: testDeleteResult(reqB, DeleteAccepted)})
	resultA, err := mock.DeleteKnown(context.Background(), reqA)
	if err != nil {
		t.Fatalf("account A delete: %v", err)
	}
	resultB, err := mock.DeleteKnown(context.Background(), reqB)
	if err != nil {
		t.Fatalf("account B delete: %v", err)
	}
	if resultA.Receipt == resultB.Receipt || resultA.AccountID != "acct-a" || resultB.AccountID != "acct-b" ||
		resultA.ExpectedSubject != "sub-a" || resultB.ExpectedSubject != "sub-b" {
		t.Fatalf("delete results crossed accounts: A=%+v B=%+v", resultA, resultB)
	}

	cross := testDeleteRequest("acct-b", "sub-b", "conv-same", "listing-a", "idem-cross")
	_, err = mock.DeleteKnown(context.Background(), cross)
	requireErrorKind(t, err, ErrPermission)
	if mock.DeleteCalls() != 3 {
		t.Fatalf("DeleteCalls = %d, want 3", mock.DeleteCalls())
	}
}

func TestIdentityChangeOnSecondPageStopsAccount(t *testing.T) {
	mock := NewMockAdapter()
	changed := testListPage("acct-a", "sub-a", "listing-identity", testMeta("conv-two", OriginUnknown))
	changed.Account.Subject = "sub-other"
	mustSetList(t, mock, "acct-a", "sub-a", "listing-identity",
		ListResponse{Page: testListPage("acct-a", "sub-a", "listing-identity", testMeta("conv-one", OriginGateway))},
		ListResponse{Page: changed},
	)
	first, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-identity"})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	page, err := mock.List(context.Background(), ListRequest{
		Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-identity", PageToken: first.NextPageToken,
	})
	requireErrorKind(t, err, ErrIdentityMismatch)
	if page.Account.LocalAccountID != "" || len(page.Items) != 0 {
		t.Fatalf("mismatched page was exposed: %+v", page)
	}
	if mock.DeleteCalls() != 0 {
		t.Fatalf("identity-change preview issued %d deletes", mock.DeleteCalls())
	}
	_, err = mock.Capabilities(context.Background(), testAccountRef("acct-a", "sub-a"))
	requireErrorKind(t, err, ErrIdentityMismatch)
}

func TestListMissingPageEmptyPageAndCursorConflicts(t *testing.T) {
	t.Run("missing page", func(t *testing.T) {
		mock := NewMockAdapter()
		mustSetList(t, mock, "acct-a", "sub-a", "listing-missing",
			ListResponse{Page: testListPage("acct-a", "sub-a", "listing-missing", testMeta("conv-one", OriginUnknown))},
			ListResponse{Err: NewError(ErrIncompletePage, "synthetic missing page", 0)},
		)
		first, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-missing"})
		if err != nil {
			t.Fatalf("first page: %v", err)
		}
		_, err = mock.List(context.Background(), ListRequest{
			Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-missing", PageToken: first.NextPageToken,
		})
		requireErrorKind(t, err, ErrIncompletePage)
		if mock.DeleteCalls() != 0 {
			t.Fatalf("incomplete preview issued deletes")
		}
	})

	t.Run("empty intermediate page", func(t *testing.T) {
		mock := NewMockAdapter()
		mustSetList(t, mock, "acct-a", "sub-a", "listing-empty",
			ListResponse{Page: testListPage("acct-a", "sub-a", "listing-empty")},
			ListResponse{Page: testListPage("acct-a", "sub-a", "listing-empty", testMeta("conv-late", OriginUnknown))},
		)
		_, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-empty"})
		requireErrorKind(t, err, ErrIncompletePage)
	})

	t.Run("cross listing cursor", func(t *testing.T) {
		mock := NewMockAdapter()
		for _, listing := range []string{"listing-a", "listing-b"} {
			mustSetList(t, mock, "acct-a", "sub-a", listing,
				ListResponse{Page: testListPage("acct-a", "sub-a", listing, testMeta("conv-first-"+listing, OriginUnknown))},
				ListResponse{Page: testListPage("acct-a", "sub-a", listing, testMeta("conv-last-"+listing, OriginUnknown))},
			)
		}
		pageA, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-a"})
		if err != nil {
			t.Fatalf("listing A: %v", err)
		}
		_, err = mock.List(context.Background(), ListRequest{
			Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-b", PageToken: pageA.NextPageToken,
		})
		requireErrorKind(t, err, ErrInvalidCursor)
	})

	t.Run("cursor loop", func(t *testing.T) {
		mock := NewMockAdapter()
		first := testListPage("acct-a", "sub-a", "listing-loop", testMeta("conv-one", OriginUnknown))
		first.NextPageToken = "synthetic-loop-token"
		second := testListPage("acct-a", "sub-a", "listing-loop", testMeta("conv-two", OriginUnknown))
		second.NextPageToken = "synthetic-loop-token"
		mustSetList(t, mock, "acct-a", "sub-a", "listing-loop", ListResponse{Page: first}, ListResponse{Page: second})
		page, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-loop"})
		if err != nil {
			t.Fatalf("loop first page: %v", err)
		}
		_, err = mock.List(context.Background(), ListRequest{
			Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-loop", PageToken: page.NextPageToken,
		})
		requireErrorKind(t, err, ErrInvalidCursor)
	})
}

func TestDeleteAcceptedThenAuthoritativeRecheck(t *testing.T) {
	mock := NewMockAdapter()
	req := testDeleteRequest("acct-a", "sub-a", "conv-accepted", "listing-a", "idem-accepted")
	accepted := testDeleteResult(req, DeleteAccepted)
	mustQueueDelete(t, mock, req, DeleteResponse{Result: accepted})
	result, err := mock.DeleteKnown(context.Background(), req)
	if err != nil {
		t.Fatalf("DeleteKnown: %v", err)
	}
	if result.Status != DeleteAccepted || result.Receipt == "" || result.Status == DeleteConfirmed {
		t.Fatalf("accepted result was misreported: %+v", result)
	}

	recheckReq := RecheckRequest{
		AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject, ListingVersion: req.ListingVersion,
		Items: []RecheckRef{{ConversationID: req.ConversationID, Receipt: result.Receipt}},
	}
	mustQueueRecheck(t, mock, recheckReq,
		RecheckResponse{Result: testRecheckResult(req.AccountID, req.ExpectedSubject, PresenceResult{
			ConversationID: req.ConversationID, Presence: PresencePresent, Basis: BasisDirectLookup, Integrity: IntegrityComplete,
		})},
		RecheckResponse{Result: testRecheckResult(req.AccountID, req.ExpectedSubject, PresenceResult{
			ConversationID: req.ConversationID, Presence: PresenceAbsent, Basis: BasisProviderConfirmation, Integrity: IntegrityComplete,
		})},
	)
	first, err := mock.Recheck(context.Background(), recheckReq)
	if err != nil {
		t.Fatalf("first Recheck: %v", err)
	}
	if first.Items[0].Presence != PresencePresent {
		t.Fatalf("accepted item prematurely disappeared: %+v", first)
	}
	second, err := mock.Recheck(context.Background(), recheckReq)
	if err != nil {
		t.Fatalf("second Recheck: %v", err)
	}
	if second.Items[0].Presence != PresenceAbsent || second.Items[0].Basis != BasisProviderConfirmation || second.Items[0].Integrity != IntegrityComplete {
		t.Fatalf("absence lacks authoritative evidence: %+v", second)
	}
	if mock.DeleteCalls() != 1 || mock.RecheckCalls() != 2 {
		t.Fatalf("calls: delete=%d recheck=%d", mock.DeleteCalls(), mock.RecheckCalls())
	}
}

func TestDeleteConfirmedAndAlreadyAbsent(t *testing.T) {
	for _, status := range []DeleteStatus{DeleteConfirmed, DeleteAlreadyAbsent} {
		t.Run(string(status), func(t *testing.T) {
			mock := NewMockAdapter()
			req := testDeleteRequest("acct-a", "sub-a", "conv-"+string(status), "listing-a", "idem-"+string(status))
			mustQueueDelete(t, mock, req, DeleteResponse{Result: testDeleteResult(req, status)})
			result, err := mock.Delete(context.Background(), req)
			if err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if result.Status != status || result.AccountID != req.AccountID || result.ExpectedSubject != req.ExpectedSubject {
				t.Fatalf("unexpected result: %+v", result)
			}
		})
	}
}

func TestDeleteTemporaryRateLimitedThenConfirmed(t *testing.T) {
	mock := NewMockAdapter()
	req := testDeleteRequest("acct-a", "sub-a", "conv-retry", "listing-a", "stable-idempotency")
	retryAfter := 3 * time.Second
	mustQueueDelete(t, mock, req,
		DeleteResponse{Err: NewError(ErrTemporary, "synthetic 503", 0)},
		DeleteResponse{Err: NewError(ErrRateLimited, "synthetic 429", retryAfter)},
		DeleteResponse{Result: testDeleteResult(req, DeleteConfirmed)},
	)

	result, err := mock.Delete(context.Background(), req)
	if result != (DeleteResult{}) {
		t.Fatalf("temporary failure returned a result: %+v", result)
	}
	temporary := requireErrorKind(t, err, ErrTemporary)
	if !temporary.Retryable() {
		t.Fatalf("temporary error is not retryable")
	}
	result, err = mock.Delete(context.Background(), req)
	if result != (DeleteResult{}) {
		t.Fatalf("rate limit returned a result: %+v", result)
	}
	limited := requireErrorKind(t, err, ErrRateLimited)
	if !limited.Retryable() || limited.RetryAfter() != retryAfter {
		t.Fatalf("RetryAfter = %v, retryable=%v", limited.RetryAfter(), limited.Retryable())
	}
	result, err = mock.Delete(context.Background(), req)
	if err != nil || result.Status != DeleteConfirmed {
		t.Fatalf("final same-key retry: result=%+v err=%v", result, err)
	}
	if mock.DeleteCalls() != 3 {
		t.Fatalf("DeleteCalls = %d, want 3", mock.DeleteCalls())
	}
}

func TestDeleteTimeoutUnknownAndRecheckOutcomes(t *testing.T) {
	tests := []struct {
		name      string
		presence  Presence
		basis     EvidenceBasis
		integrity Integrity
	}{
		{"still present", PresencePresent, BasisDirectLookup, IntegrityComplete},
		{"authoritative absent", PresenceAbsent, BasisCompleteListing, IntegrityComplete},
		{"permanently unknown", PresenceUnknown, BasisNone, IntegrityUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := NewMockAdapter()
			req := testDeleteRequest("acct-a", "sub-a", "conv-timeout", "listing-a", "idem-timeout")
			mustQueueDelete(t, mock, req, DeleteResponse{Err: NewError(ErrTimeoutUnknown, "synthetic dispatched timeout", 0)})
			result, err := mock.DeleteKnown(context.Background(), req)
			timeout := requireErrorKind(t, err, ErrTimeoutUnknown)
			if timeout.Retryable() {
				t.Fatalf("timeout-unknown must not be blindly retryable")
			}
			if result.Status != DeleteUnknown || result.AccountID != req.AccountID ||
				result.ExpectedSubject != req.ExpectedSubject || result.ConversationID != req.ConversationID || result.ObservedAt.IsZero() {
				t.Fatalf("timeout did not preserve a complete unknown result: %+v", result)
			}

			recheckReq := RecheckRequest{
				AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject, ListingVersion: req.ListingVersion,
				Items: []RecheckRef{{ConversationID: req.ConversationID}},
			}
			mustQueueRecheck(t, mock, recheckReq, RecheckResponse{Result: testRecheckResult(req.AccountID, req.ExpectedSubject, PresenceResult{
				ConversationID: req.ConversationID, Presence: test.presence, Basis: test.basis, Integrity: test.integrity,
			})})
			rechecked, err := mock.Recheck(context.Background(), recheckReq)
			if err != nil {
				t.Fatalf("Recheck: %v", err)
			}
			if rechecked.Items[0].Presence != test.presence || rechecked.Items[0].Basis != test.basis || rechecked.Items[0].Integrity != test.integrity {
				t.Fatalf("unexpected recheck evidence: %+v", rechecked.Items[0])
			}
			if mock.DeleteCalls() != 1 {
				t.Fatalf("timeout caused blind re-delete; calls=%d", mock.DeleteCalls())
			}
		})
	}
}

func TestContractRejectsMissingIdentityAndEvidence(t *testing.T) {
	t.Run("accepted without receipt", func(t *testing.T) {
		mock := NewMockAdapter()
		req := testDeleteRequest("acct-a", "sub-a", "conv-receipt", "listing-a", "idem-receipt")
		result := testDeleteResult(req, DeleteAccepted)
		result.Receipt = ""
		mustQueueDelete(t, mock, req, DeleteResponse{Result: result})
		_, err := mock.Delete(context.Background(), req)
		requireErrorKind(t, err, ErrContractViolation)
	})

	t.Run("delete identity missing", func(t *testing.T) {
		mock := NewMockAdapter()
		req := testDeleteRequest("acct-a", "sub-a", "conv-identity", "listing-a", "idem-identity")
		result := testDeleteResult(req, DeleteConfirmed)
		result.AccountID = ""
		mustQueueDelete(t, mock, req, DeleteResponse{Result: result})
		_, err := mock.Delete(context.Background(), req)
		requireErrorKind(t, err, ErrIdentityMismatch)
	})

	t.Run("absent without authoritative basis", func(t *testing.T) {
		mock := NewMockAdapter()
		req := RecheckRequest{AccountID: "acct-a", ExpectedSubject: "sub-a", ListingVersion: "listing-a", Items: []RecheckRef{{ConversationID: "conv-absent"}}}
		mustQueueRecheck(t, mock, req, RecheckResponse{Result: testRecheckResult(req.AccountID, req.ExpectedSubject, PresenceResult{
			ConversationID: "conv-absent", Presence: PresenceAbsent, Basis: BasisNone, Integrity: IntegrityComplete,
		})})
		_, err := mock.Recheck(context.Background(), req)
		requireErrorKind(t, err, ErrContractViolation)
	})

	t.Run("page integrity missing", func(t *testing.T) {
		mock := NewMockAdapter()
		page := testListPage("acct-a", "sub-a", "listing-a", testMeta("conv-one", OriginUnknown))
		page.Integrity = ""
		mustSetList(t, mock, "acct-a", "sub-a", "listing-a", ListResponse{Page: page})
		_, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-a"})
		requireErrorKind(t, err, ErrContractViolation)
	})

	t.Run("page identity missing", func(t *testing.T) {
		mock := NewMockAdapter()
		page := testListPage("acct-a", "sub-a", "listing-a", testMeta("conv-one", OriginUnknown))
		page.Account = AccountIdentity{}
		mustSetList(t, mock, "acct-a", "sub-a", "listing-a", ListResponse{Page: page})
		_, err := mock.List(context.Background(), ListRequest{Account: testAccountRef("acct-a", "sub-a"), ListingID: "listing-a"})
		requireErrorKind(t, err, ErrIdentityMismatch)
	})
}

func assertDisabledCapabilities(t *testing.T, capabilities CapabilitySet) {
	t.Helper()
	if capabilities.Enumerate.State != SupportUnsupported || capabilities.FullClean.State != SupportUnsupported {
		t.Fatalf("C2 enabled: enumerate=%s full_clean=%s", capabilities.Enumerate.State, capabilities.FullClean.State)
	}
	if capabilities.Enumerate.ReasonCode != GeminiWebHistoryAPIUnavailable || capabilities.FullClean.ReasonCode != GeminiWebHistoryAPIUnavailable {
		t.Fatalf("wrong disabled reason: %+v", capabilities)
	}
	if capabilities.CheckedAt.IsZero() || capabilities.Account.VerifiedAt.IsZero() {
		t.Fatalf("capability identity/check time missing: %+v", capabilities)
	}
}

func testAccountRef(accountID, subject string) AccountRef {
	return AccountRef{LocalAccountID: accountID, ExpectedSubject: subject}
}

func testIdentity(accountID, subject string) AccountIdentity {
	return AccountIdentity{LocalAccountID: accountID, Subject: subject, Kind: AccountPersonal, VerifiedAt: syntheticTime}
}

func testMeta(id string, origin Origin) ConversationMeta {
	return ConversationMeta{ID: id, Origin: origin, Pinned: TriUnknown, Shared: TriUnknown}
}

func testListPage(accountID, subject, listingID string, items ...ConversationMeta) ListPage {
	return ListPage{
		Account: testIdentity(accountID, subject), ListingID: listingID, Items: items,
		Integrity: IntegrityComplete, ObservedAt: syntheticTime,
	}
}

func testDeleteRequest(accountID, subject, conversationID, listingVersion, idempotencyKey string) DeleteRequest {
	return DeleteRequest{
		AccountID: accountID, ExpectedSubject: subject, ConversationID: conversationID,
		ListingVersion: listingVersion, IdempotencyKey: idempotencyKey,
	}
}

func testDeleteResult(req DeleteRequest, status DeleteStatus) DeleteResult {
	result := DeleteResult{
		AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject, ConversationID: req.ConversationID,
		Status: status, ObservedAt: syntheticTime,
	}
	if status == DeleteAccepted {
		result.Receipt = "synthetic-receipt-" + req.AccountID
	}
	return result
}

func testRecheckResult(accountID, subject string, items ...PresenceResult) RecheckResult {
	return RecheckResult{AccountID: accountID, ExpectedSubject: subject, Items: items, ObservedAt: syntheticTime}
}

func mustSetList(t *testing.T, mock *MockAdapter, accountID, subject, listingID string, responses ...ListResponse) {
	t.Helper()
	if err := mock.SetListScript(accountID, subject, listingID, responses...); err != nil {
		t.Fatalf("SetListScript: %v", err)
	}
}

func mustQueueDelete(t *testing.T, mock *MockAdapter, req DeleteRequest, responses ...DeleteResponse) {
	t.Helper()
	if err := mock.QueueDelete(req, responses...); err != nil {
		t.Fatalf("QueueDelete: %v", err)
	}
}

func mustQueueRecheck(t *testing.T, mock *MockAdapter, req RecheckRequest, responses ...RecheckResponse) {
	t.Helper()
	if err := mock.QueueRecheck(req, responses...); err != nil {
		t.Fatalf("QueueRecheck: %v", err)
	}
}

func requireErrorKind(t *testing.T, err error, kind ErrorKind) AdapterError {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", kind)
	}
	var adapterErr AdapterError
	if !errors.As(err, &adapterErr) {
		t.Fatalf("error %T (%v) does not implement AdapterError", err, err)
	}
	if adapterErr.Kind() != kind {
		t.Fatalf("error kind = %s, want %s (error: %v)", adapterErr.Kind(), kind, err)
	}
	return adapterErr
}
