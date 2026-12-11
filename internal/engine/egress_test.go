package engine

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

func TestEgressForAccountWithoutProxyIsTheEngineWidePath(t *testing.T) {
	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	defer eng.Shutdown()

	eg, err := eng.egressFor(&store.AccountRecord{ID: "acc_1"})
	if err != nil {
		t.Fatalf("egressFor: %v", err)
	}
	if eg.client != eng.HTTPClient || eg.rpc != eng.RPC || eg.uploader != eng.Uploader {
		t.Fatal("an account without a proxy must use the engine-wide path")
	}
	// Replacing the engine-wide client after New (as tests do) still reaches this account.
	other := &http.Client{Timeout: time.Second}
	eng.HTTPClient = other
	eg, err = eng.egressFor(&store.AccountRecord{ID: "acc_1"})
	if err != nil {
		t.Fatalf("egressFor: %v", err)
	}
	if eg.client != other {
		t.Fatal("the engine-wide path must be read on each call, not captured in New")
	}
}

func TestEgressForAccountWithInvalidProxyIsRejected(t *testing.T) {
	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	defer eng.Shutdown()

	const secret = "hunter2-secret"
	_, err = eng.egressFor(&store.AccountRecord{ID: "acc_1", Proxy: "ftp://alice:" + secret + "@127.0.0.1:21"})
	if err == nil {
		t.Fatal("an unusable proxy address must be rejected")
	}
	te, ok := err.(*TurnError)
	if !ok || te.Code != AccountProxyInvalidCode {
		t.Fatalf("expected %s, got %v", AccountProxyInvalidCode, err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("the error must not reveal the proxy password")
	}
}

func TestEgressIsCachedPerProxyAddress(t *testing.T) {
	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	defer eng.Shutdown()

	acc := &store.AccountRecord{ID: "acc_1", Enabled: true, ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	acc.Proxy = "socks5://127.0.0.1:1080"
	first, err := eng.egressFor(acc)
	if err != nil {
		t.Fatalf("egressFor: %v", err)
	}
	// The same address typed with surrounding spaces resolves to the same cached path.
	acc.Proxy = "  socks5://127.0.0.1:1080  "
	second, err := eng.egressFor(acc)
	if err != nil {
		t.Fatalf("egressFor: %v", err)
	}
	if first != second {
		t.Fatal("one proxy address must map to one cached path")
	}
	acc.Proxy = "socks5://127.0.0.1:1081"
	third, err := eng.egressFor(acc)
	if err != nil {
		t.Fatalf("egressFor: %v", err)
	}
	if third == first {
		t.Fatal("a different proxy address must get its own path")
	}
	if first.client == eng.HTTPClient || first.rpc == eng.RPC {
		t.Fatal("a proxied account must not share the engine-wide client")
	}
}
