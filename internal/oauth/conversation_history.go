package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vilk/robin2api/internal/geminihistory"
)

// ConversationDeleteRPC is the minimal robin RPC surface needed for C1 known
// conversation cleanup. It maps to RobinRPCClient.DeleteConversation.
type ConversationDeleteRPC interface {
	DeleteConversation(ctx context.Context, accessToken, conversationID string) error
}

// ConversationTokenProvider resolves a short-lived access token for one
// account and expected subject. Implementations live outside this package and
// must not expose credentials to callers.
type ConversationTokenProvider interface {
	AccessToken(ctx context.Context, accountID, expectedSubject string) (string, error)
}

// ConversationTokenProviderFunc adapts a function into ConversationTokenProvider.
type ConversationTokenProviderFunc func(ctx context.Context, accountID, expectedSubject string) (string, error)

func (f ConversationTokenProviderFunc) AccessToken(ctx context.Context, accountID, expectedSubject string) (string, error) {
	return f(ctx, accountID, expectedSubject)
}

// KnownConversationGateway adapts RobinRPCClient.DeleteConversation to the
// conversations.KnownConversationGateway surface without adding List or C2.
type KnownConversationGateway struct {
	RPC           ConversationDeleteRPC
	Tokens        ConversationTokenProvider
	Now           func() time.Time
	RetryAfter    func(error) time.Duration
	OnReceiptHash func(receipt string)
}

var _ geminihistory.KnownConversationGateway = (*KnownConversationGateway)(nil)

func conversationNow(now func() time.Time) time.Time {
	if now != nil {
		return now().UTC()
	}
	return time.Now().UTC()
}

func conversationReceipt(req geminihistory.DeleteRequest, now time.Time) string {
	sum := sha256.Sum256([]byte("robin2api-conv-receipt-v1\x00" + req.AccountID + "\x00" +
		req.ExpectedSubject + "\x00" + req.ConversationID + "\x00" + req.ListingVersion + "\x00" +
		req.IdempotencyKey + "\x00" + strconv.FormatInt(now.UnixNano(), 10)))
	return "rcpt_" + hex.EncodeToString(sum[:16])
}

func validDeleteRequest(req geminihistory.DeleteRequest) bool {
	if req.AccountID == "" || req.ExpectedSubject == "" || req.ConversationID == "" || req.ListingVersion == "" {
		return false
	}
	return !strings.ContainsAny(req.ConversationID, " \t\r\n")
}

func validRecheckRequest(req geminihistory.RecheckRequest) bool {
	return req.AccountID != "" && req.ExpectedSubject != "" && req.ListingVersion != ""
}

func oauthConversationErr(kind geminihistory.ErrorKind, message string, retryAfter time.Duration) error {
	if retryAfter < 0 {
		retryAfter = 0
	}
	return geminihistory.NewError(kind, message, retryAfter)
}

func (g *KnownConversationGateway) accessToken(ctx context.Context, accountID, expectedSubject string) (string, error) {
	if g.Tokens == nil {
		return "", oauthConversationErr(geminihistory.ErrPermission, "token unavailable", 0)
	}
	token, err := g.Tokens.AccessToken(ctx, accountID, expectedSubject)
	if err != nil {
		var adapterErr geminihistory.AdapterError
		if errors.As(err, &adapterErr) {
			return "", adapterErr
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return "", oauthConversationErr(geminihistory.ErrTimeoutUnknown, "token resolution timed out", 0)
		}
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		return "", oauthConversationErr(geminihistory.ErrPermission, "token unavailable", 0)
	}
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", oauthConversationErr(geminihistory.ErrPermission, "token unavailable", 0)
	}
	return token, nil
}

func (g *KnownConversationGateway) retryAfter(err error) time.Duration {
	if g.RetryAfter != nil {
		if d := g.RetryAfter(err); d > 0 {
			return d
		}
	}
	var adapterErr geminihistory.AdapterError
	if errors.As(err, &adapterErr) && adapterErr.RetryAfter() > 0 {
		return adapterErr.RetryAfter()
	}
	return 0
}

// DeleteKnown sends the known conversation ID to Robin RPC and maps the result
// conservatively. A nil RPC error is only accepted (never confirmed) and always
// carries a stable desensitized receipt.
func (g *KnownConversationGateway) DeleteKnown(ctx context.Context, req geminihistory.DeleteRequest) (geminihistory.DeleteResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if g.RPC == nil {
		return geminihistory.DeleteResult{}, oauthConversationErr(geminihistory.ErrContractViolation, "delete RPC is not configured", 0)
	}
	if !validDeleteRequest(req) {
		return geminihistory.DeleteResult{}, oauthConversationErr(geminihistory.ErrContractViolation, "invalid delete request", 0)
	}
	if err := ctx.Err(); err != nil {
		return geminihistory.DeleteResult{}, err
	}
	token, err := g.accessToken(ctx, req.AccountID, req.ExpectedSubject)
	if err != nil {
		return geminihistory.DeleteResult{}, err
	}
	n := conversationNow(g.Now)
	if err := g.RPC.DeleteConversation(ctx, token, req.ConversationID); err != nil {
		return geminihistory.DeleteResult{}, g.classifyDeleteError(err)
	}
	result := geminihistory.DeleteResult{
		AccountID:       req.AccountID,
		ExpectedSubject: req.ExpectedSubject,
		ConversationID:  req.ConversationID,
		Status:          geminihistory.DeleteAccepted,
		Receipt:         conversationReceipt(req, n),
		ObservedAt:      n,
	}
	if g.OnReceiptHash != nil {
		g.OnReceiptHash(result.Receipt)
	}
	return result, nil
}

func (g *KnownConversationGateway) classifyDeleteError(err error) error {
	var adapterErr geminihistory.AdapterError
	if errors.As(err, &adapterErr) {
		return adapterErr
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return oauthConversationErr(geminihistory.ErrTimeoutUnknown, "delete outcome unknown", 0)
	}
	var fe *FlowError
	if errors.As(err, &fe) {
		switch fe.Code {
		case "ROBIN_OAUTH_CODE_MISSING", "ROBIN_RPC_AUTH_FAIL":
			return oauthConversationErr(geminihistory.ErrPermission, "auth rejected", 0)
		case "ROBIN_RPC_THROTTLED":
			return oauthConversationErr(geminihistory.ErrRateLimited, "rate limited", g.retryAfter(err))
		case "ROBIN_RPC_HTTP_ERR":
			switch {
			case fe.Status == http.StatusTooManyRequests:
				return oauthConversationErr(geminihistory.ErrRateLimited, "rate limited", g.retryAfter(err))
			case fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden:
				return oauthConversationErr(geminihistory.ErrPermission, "auth rejected", 0)
			case fe.Status >= http.StatusInternalServerError:
				return oauthConversationErr(geminihistory.ErrTemporary, "upstream temporary failure", g.retryAfter(err))
			default:
				return oauthConversationErr(geminihistory.ErrTimeoutUnknown, "delete outcome unknown", 0)
			}
		case "ROBIN_RPC_PRECONDITION":
			return oauthConversationErr(geminihistory.ErrIdentityMismatch, "precondition failed", 0)
		case "ROBIN_RPC_DIAL_FAIL", "ROBIN_RPC_STREAM_ERR", "ROBIN_RPC_REJECTED", "ROBIN_RPC_BAD_BODY":
			return oauthConversationErr(geminihistory.ErrTimeoutUnknown, "delete outcome unknown", 0)
		default:
			return oauthConversationErr(geminihistory.ErrTimeoutUnknown, "delete outcome unknown", 0)
		}
	}
	return oauthConversationErr(geminihistory.ErrTimeoutUnknown, "delete outcome unknown", 0)
}

// Recheck never fabricates authority: Robin RPC has no production read-back
// contract for known IDs, so this method always reports unsupported.
func (g *KnownConversationGateway) Recheck(ctx context.Context, req geminihistory.RecheckRequest) (geminihistory.RecheckResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !validRecheckRequest(req) {
		return geminihistory.RecheckResult{}, oauthConversationErr(geminihistory.ErrContractViolation, "invalid recheck request", 0)
	}
	return geminihistory.RecheckResult{}, oauthConversationErr(geminihistory.ErrUnsupported, "recheck is unsupported", 0)
}
