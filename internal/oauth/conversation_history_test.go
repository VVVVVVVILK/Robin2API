package oauth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/geminihistory"
	"github.com/vilk/robin2api/internal/wire"
)

func syntheticDeleteRequest() geminihistory.DeleteRequest {
	return geminihistory.DeleteRequest{
		AccountID:       "acc_synth_a",
		ExpectedSubject: "sub_synth_a",
		ConversationID:  "conv_synth_001",
		ListingVersion:  "sha256:listing_synth",
		IdempotencyKey:  "idem_synth_001",
	}
}

func syntheticTokenProvider(calls *atomic.Int32) ConversationTokenProvider {
	return ConversationTokenProviderFunc(func(ctx context.Context, accountID, expectedSubject string) (string, error) {
		calls.Add(1)
		if accountID != "acc_synth_a" || expectedSubject != "sub_synth_a" {
			return "", errors.New("unexpected synthetic account")
		}
		return "synthetic-access-token", nil
	})
}

func syntheticServerGateway(t *testing.T, handler http.HandlerFunc, calls *atomic.Int32) (*KnownConversationGateway, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &KnownConversationGateway{
		RPC: &RobinRPCClient{
			HTTPClient: srv.Client(),
			Origin:     srv.URL,
		},
		Tokens: syntheticTokenProvider(calls),
		Now:    func() time.Time { return time.Unix(1_800_000_000, 0).UTC() },
	}, srv
}

func TestConversationHistoryDeleteNilIsAcceptedNotConfirmed(t *testing.T) {
	var calls atomic.Int32
	var rpcHits atomic.Int32
	var gotAuth atomic.Value
	var gotBody atomic.Value
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		rpcHits.Add(1)
		if r.URL.Path != wire.RPCDeleteConversation {
			t.Errorf("unexpected RPC path: %s", r.URL.Path)
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		buf := make([]byte, 64)
		n, _ := r.Body.Read(buf)
		gotBody.Store(string(buf[:n]))
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		frame, _ := wire.FrameGRPC(nil)
		_, _ = w.Write(frame)
		w.Header().Set("Grpc-Status", "0")
	}, &calls)

	req := syntheticDeleteRequest()
	res, err := gw.DeleteKnown(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected delete error: %v", err)
	}
	if res.Status != geminihistory.DeleteAccepted {
		t.Fatalf("nil RPC error must map to accepted, got %s", res.Status)
	}
	if res.Status == geminihistory.DeleteConfirmed {
		t.Fatal("nil RPC error must never be confirmed")
	}
	if res.AccountID != req.AccountID || res.ExpectedSubject != req.ExpectedSubject || res.ConversationID != req.ConversationID {
		t.Fatalf("result identity mismatch: %+v", res)
	}
	if res.Receipt == "" || !strings.HasPrefix(res.Receipt, "rcpt_") {
		t.Fatalf("missing stable receipt: %q", res.Receipt)
	}
	if strings.Contains(res.Receipt, req.ConversationID) || strings.Contains(res.Receipt, req.ExpectedSubject) {
		t.Fatalf("receipt leaked sensitive identifiers: %q", res.Receipt)
	}
	if res.ObservedAt.IsZero() {
		t.Fatal("observed time is zero")
	}
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
	if rpcHits.Load() != 1 {
		t.Fatalf("rpc hits = %d, want 1", rpcHits.Load())
	}
	auth, _ := gotAuth.Load().(string)
	if auth != "Bearer synthetic-access-token" {
		t.Fatalf("unexpected authorization header: %q", auth)
	}
	body, _ := gotBody.Load().(string)
	if !strings.Contains(body, req.ConversationID) {
		t.Fatal("delete request body does not carry conversation ID")
	}

	again, err := gw.DeleteKnown(context.Background(), req)
	if err != nil {
		t.Fatalf("second delete error: %v", err)
	}
	if again.Receipt != res.Receipt {
		t.Fatalf("receipt is not stable: %q != %q", again.Receipt, res.Receipt)
	}
}

func TestDeleteNonemptyResponseIsNeverConfirmation(t *testing.T) {
	// Synthetic payloads only. The real probe retained response length, not its bytes.
	for _, size := range []int{1, 1031, 2048} {
		var calls atomic.Int32
		frame, err := wire.FrameGRPC(wire.FieldBytes(1, make([]byte, size)))
		if err != nil || (size == 1031 && len(frame) != 1039) {
			t.Fatal("bad fixture")
		}
		gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status")
			_, _ = w.Write(frame)
			w.Header().Set("Grpc-Status", "0")
		}, &calls)
		res, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
		if err != nil || res.Status != geminihistory.DeleteAccepted || calls.Load() != 1 {
			t.Fatalf("size %d status %s err %v", size, res.Status, err)
		}
	}
}

func TestDeleteUnverifiedReplyHasNoReceipt(t *testing.T) {
	empty, _ := wire.FrameGRPC(nil)
	payload, _ := wire.FrameGRPC([]byte{0x0a, 0x05, 0x01})
	for _, tc := range []struct {
		name, status, media string
		body                []byte
	}{
		{"bare200", "", "", nil},
		{"no status", "", "application/grpc", empty},
		{"bad status", "bad", "application/grpc", empty},
		{"missing frame", "0", "application/grpc", nil},
		{"partial frame", "0", "application/grpc", empty[:4]},
		{"truncated protobuf", "0", "application/grpc", payload},
		{"multiple frames", "0", "application/grpc", append(empty, empty...)},
		{"non grpc", "0", "text/html", empty},
		{"duplicate", "0", "application/grpc", empty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls, hits atomic.Int32
			gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", tc.media)
				if tc.status != "" {
					w.Header().Set("Grpc-Status", tc.status)
				}
				if tc.name == "duplicate" {
					w.Header().Add("Grpc-Status", "0")
				}
				w.WriteHeader(200)
				_, _ = w.Write(tc.body)
			}, &calls)
			res, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
			requireAdapterError(t, err, geminihistory.ErrTimeoutUnknown)
			if res != (geminihistory.DeleteResult{}) || hits.Load() != 1 {
				t.Fatal("unexpected receipt or retry")
			}
		})
	}
}

func TestConversationHistoryDeleteTimeoutUnknown(t *testing.T) {
	var calls atomic.Int32
	gate := make(chan struct{})
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		<-gate
	}, &calls)
	t.Cleanup(func() { close(gate) })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	res, err := gw.DeleteKnown(ctx, syntheticDeleteRequest())
	if res != (geminihistory.DeleteResult{}) {
		t.Fatalf("timeout returned a result: %+v", res)
	}
	adapterErr := requireAdapterError(t, err, geminihistory.ErrTimeoutUnknown)
	if adapterErr.Retryable() {
		t.Fatal("timeout unknown must not be retryable")
	}
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
}

func TestConversationHistoryDeleteDialErrorUnknown(t *testing.T) {
	var calls atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	gw := &KnownConversationGateway{
		RPC: &RobinRPCClient{
			HTTPClient: &http.Client{Transport: &http.Transport{}},
			Origin:     "http://" + addr,
		},
		Tokens: syntheticTokenProvider(&calls),
	}
	_, err = gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	requireAdapterError(t, err, geminihistory.ErrTimeoutUnknown)
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
}

func TestConversationHistoryDeleteRateLimited429(t *testing.T) {
	var calls atomic.Int32
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}, &calls)
	res, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	if res != (geminihistory.DeleteResult{}) {
		t.Fatalf("rate limited returned a result: %+v", res)
	}
	adapterErr := requireAdapterError(t, err, geminihistory.ErrRateLimited)
	if !adapterErr.Retryable() {
		t.Fatal("rate limited must be retryable")
	}
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
}

func TestConversationHistoryDeleteGrpcResourceExhaustedIsRateLimited(t *testing.T) {
	var calls atomic.Int32
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Grpc-Status", "8")
		w.WriteHeader(http.StatusOK)
	}, &calls)
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	requireAdapterError(t, err, geminihistory.ErrRateLimited)
}

func TestConversationHistoryDeleteRateLimitedByRetryAfterFunc(t *testing.T) {
	var calls atomic.Int32
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}, &calls)
	gw.RetryAfter = func(error) time.Duration { return 3 * time.Second }
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	adapterErr := requireAdapterError(t, err, geminihistory.ErrRateLimited)
	if adapterErr.RetryAfter() != 3*time.Second {
		t.Fatalf("retry after = %v, want 3s", adapterErr.RetryAfter())
	}
}

func TestConversationHistoryDeleteAuthRejected(t *testing.T) {
	cases := []struct {
		name   string
		status int
		grpc   string
	}{
		{name: "http_401", status: http.StatusUnauthorized},
		{name: "http_403", status: http.StatusForbidden},
		{name: "grpc_7", status: http.StatusOK, grpc: "7"},
		{name: "grpc_16", status: http.StatusOK, grpc: "16"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.grpc != "" {
					w.Header().Set("Grpc-Status", tc.grpc)
				}
				w.WriteHeader(tc.status)
			}, &calls)
			res, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
			if res != (geminihistory.DeleteResult{}) {
				t.Fatalf("auth failure returned a result: %+v", res)
			}
			acceptance := requireAdapterError(t, err, geminihistory.ErrPermission)
			if acceptance.Retryable() {
				t.Fatal("permission failure must not be retryable")
			}
			if calls.Load() != 1 {
				t.Fatalf("token provider calls = %d, want 1", calls.Load())
			}
		})
	}
}

func TestConversationHistoryDeleteTemporary5xx(t *testing.T) {
	var calls atomic.Int32
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}, &calls)
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	adapterErr := requireAdapterError(t, err, geminihistory.ErrTemporary)
	if !adapterErr.Retryable() {
		t.Fatal("temporary failure must be retryable")
	}
}

func TestConversationHistoryDeleteUsesExpiredTokenProviderError(t *testing.T) {
	var calls atomic.Int32
	gw := &KnownConversationGateway{
		RPC: &fakeDeleteRPC{},
		Tokens: ConversationTokenProviderFunc(func(context.Context, string, string) (string, error) {
			calls.Add(1)
			return "", context.DeadlineExceeded
		}),
	}
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	adapterErr := requireAdapterError(t, err, geminihistory.ErrTimeoutUnknown)
	if adapterErr.Retryable() {
		t.Fatal("token resolution timeout must not be retryable")
	}
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
}

func TestConversationHistoryDeleteMissingTokenIsPermission(t *testing.T) {
	var calls atomic.Int32
	rpcCalled := false
	gw := &KnownConversationGateway{
		RPC: &fakeDeleteRPC{onCall: func() { rpcCalled = true }},
		Tokens: ConversationTokenProviderFunc(func(context.Context, string, string) (string, error) {
			calls.Add(1)
			return "", errors.New("no credential")
		}),
	}
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	requireAdapterError(t, err, geminihistory.ErrPermission)
	if rpcCalled {
		t.Fatal("RPC must not be called when token provider returns no token")
	}
	if calls.Load() != 1 {
		t.Fatalf("token provider calls = %d, want 1", calls.Load())
	}
}

func TestConversationHistoryRecheckUnsupported(t *testing.T) {
	var calls atomic.Int32
	gw := &KnownConversationGateway{
		RPC:    &fakeDeleteRPC{},
		Tokens: syntheticTokenProvider(&calls),
	}
	res, err := gw.Recheck(context.Background(), geminihistory.RecheckRequest{
		AccountID:       "acc_synth_a",
		ExpectedSubject: "sub_synth_a",
		ListingVersion:  "sha256:listing_synth",
		Items:           []geminihistory.RecheckRef{{ConversationID: "conv_synth_001", Receipt: "rcpt_x"}},
	})
	if res.AccountID != "" || res.ExpectedSubject != "" || len(res.Items) != 0 {
		t.Fatalf("recheck returned a result: %+v", res)
	}
	requireAdapterError(t, err, geminihistory.ErrUnsupported)
	if calls.Load() != 0 {
		t.Fatalf("token provider calls = %d, want 0", calls.Load())
	}
}

func TestConversationHistoryDeleteRPCUnavailableReturnsRetry(t *testing.T) {
	var calls atomic.Int32
	gw, _ := syntheticServerGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}, &calls)
	_, err := gw.DeleteKnown(context.Background(), syntheticDeleteRequest())
	requireAdapterError(t, err, geminihistory.ErrTemporary)
}

func requireAdapterError(t *testing.T, err error, want geminihistory.ErrorKind) geminihistory.AdapterError {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error, got nil", want)
	}
	var adapterErr geminihistory.AdapterError
	if !errors.As(err, &adapterErr) {
		t.Fatalf("error %v does not implement AdapterError", err)
	}
	if adapterErr.Kind() != want {
		t.Fatalf("error kind = %s, want %s (%v)", adapterErr.Kind(), want, err)
	}
	return adapterErr
}

type fakeDeleteRPC struct {
	onCall func()
}

func (f *fakeDeleteRPC) DeleteConversation(ctx context.Context, accessToken, conversationID string) error {
	if f.onCall != nil {
		f.onCall()
	}
	return nil
}
