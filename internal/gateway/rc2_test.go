package gateway

import (
	"context"
	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/wire"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLiveGenerationProtectedUntilFailedTrailer(t *testing.T) {
	e := newDCTestEnv(t)
	e.enableDC()
	const cid = "conv_failed_stream"
	finish := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		_, _ = w.Write(buildTestRobinFrame(cid, "first piece"))
		w.(http.Flusher).Flush()
		select {
		case <-finish:
		case <-r.Context().Done():
		}
		w.Header().Set("Grpc-Status", "16")
	}))
	defer up.Close()
	e.eng.RobinOrigin = up.URL
	done := make(chan int, 1)
	go func() { status, _ := e.chat(e.keyAlpha); done <- status }()
	var owner string
	for end := time.Now().Add(2 * time.Second); time.Now().Before(end) && owner == ""; {
		for _, id := range []string{"acc_demo_a", "acc_demo_b"} {
			if e.srv.dc.conv.IsGenerating(id, cid) {
				owner = id
				break
			}
		}
		time.Sleep(time.Millisecond)
	}
	close(finish)
	status := <-done
	if owner == "" || status != 401 {
		t.Fatalf("missing generation marker or wrong status: %q %d", owner, status)
	}
	if e.srv.dc.conv.IsGenerating(owner, cid) {
		t.Fatal("marker leaked")
	}
	rec, ok, err := e.srv.dc.conv.FetchRecord(context.Background(), owner, cid)
	if err != nil || !ok || rec.CleanupState != "" || e.count(wire.RPCDeleteConversation) != 0 {
		t.Fatal("failed attempt not tracked safely")
	}
}

func TestImmediateReceiptSurvivesRestart(t *testing.T) {
	e := newDCTestEnv(t)
	e.enableDC()
	const acc, sub, cid = "acc_demo_a", "sub_demo_a", "conv_accepted"
	ctx := context.Background()
	if err := e.srv.dc.conv.TrackGatewayCreated(ctx, acc, sub, cid, time.Now()); err != nil {
		t.Fatal(err)
	}
	req := ImmediateRequest{AccountID: acc, ExpectedSubject: sub, ConversationID: cid}
	if !e.srv.tryImmediateCleanup(ctx, req).Attempted {
		t.Fatal("missing initial dispatch")
	}
	fresh := NewServer(e.eng)
	defer fresh.StopDCBackground()
	if fresh.tryImmediateCleanup(ctx, req).Attempted {
		t.Fatal("duplicate dispatch after restart")
	}
	prev, err := fresh.dc.conv.Preview(ctx, conversations.Principal{AdminID: "fixture"}, conversations.PreviewRequest{Mode: "gateway", AccountIDs: []string{acc}})
	if err != nil || len(prev.Candidates) != 0 || len(prev.Excluded) != 1 || e.count(wire.RPCDeleteConversation) != 1 {
		t.Fatalf("preview after restart: %v %v", prev.Counts, err)
	}
}
func TestContinuationDoesNotClaimUnknownHistory(t *testing.T) {
	e := newDCTestEnv(t)
	e.enableDC()
	const acc, sub, cid = "acc_demo_a", "sub_demo_a", "conv_manual"
	e.srv.observeGatewayConversation(acc, sub, cid, false, true, true)
	if _, ok, err := e.srv.dc.conv.FetchRecord(context.Background(), acc, cid); ok || err != nil {
		t.Fatal("unknown continuation was claimed")
	}
	if err := e.srv.dc.conv.Observe(context.Background(), conversations.Observation{AccountID: acc, ExpectedSubject: sub, ConversationID: cid, Origin: conversations.OriginManual}); err != nil {
		t.Fatal(err)
	}
	e.srv.observeGatewayConversation(acc, sub, cid, false, false, true)
	rec, ok, err := e.srv.dc.conv.FetchRecord(context.Background(), acc, cid)
	if err != nil || !ok || rec.Origin != conversations.OriginManual || e.count(wire.RPCDeleteConversation) != 0 {
		t.Fatal("manual history was claimed")
	}
}
func TestCleanupPermitCanBeReacquired(t *testing.T) {
	e := newDCTestEnv(t)
	p := cacheCleanupProtector{s: e.srv}
	for i := 0; i < 3; i++ {
		prot, err := p.Inspect(context.Background(), "acc_demo_a", "c")
		if err != nil || prot.Protected() {
			t.Fatal("unexpected protection")
		}
		permit := conversations.Permit{AccountID: "acc_demo_a", ConversationID: "c", ListingVersion: "v", Generation: prot.Generation}
		if ok, err := p.Acquire(context.Background(), permit); err != nil || !ok {
			t.Fatal("acquire failed")
		}
		if err := p.Release(context.Background(), permit, false); err != nil {
			t.Fatal(err)
		}
	}
}
