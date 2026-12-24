package gateway

import (
	"github.com/vilk/robin2api/internal/store"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUltraWeightIntegration(t *testing.T) {
	e := newDCTestEnv(t)
	e.enableDC()
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v := 0.1
		if strings.Contains(r.Header.Get("Authorization"), "demo_b") {
			v = 0.5
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.Write(buildTestUsageFrame("Current usage", v))
	}))
	defer u.Close()
	e.eng.RPC.Origin = u.URL
	set := func(n, want int, csrf bool) {
		r := e.request("PATCH", "/api/console/accounts/acc_demo_b", map[string]int{"ultra_multiplier": n}, "", true, csrf)
		readBody(t, r)
		if r.StatusCode != want {
			t.Fatalf("patch %d: got %d want %d", n, r.StatusCode, want)
		}
	}
	set(20, 400, true)
	tier := func(s string) {
		_, err := e.st.UpdateAccount("acc_demo_b", func(a *store.AccountRecord) error { a.Subscription.Tier = s; return nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	tier("ultra_pro")
	set(5, 403, false)
	set(10, 400, true)
	check := func(want string) {
		r := e.request("GET", "/v1/usage/quota", nil, e.keyAlpha, false, false)
		raw := string(readBody(t, r))
		if r.StatusCode != 200 || !strings.Contains(raw, want) || strings.Contains(raw, "acc_demo") || strings.Contains(raw, "ultra_multiplier") {
			t.Fatalf("want %s, got %s", want, raw)
		}
	}
	check(`"windows":[]`)
	set(5, 200, true)
	check(`"remaining_percent":56.7`)
	set(20, 200, true)
	check(`"remaining_percent":51.9`)
	s, err := store.Open(e.dataDir, "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := s.GetAccount("acc_demo_b")
	if b.UltraMultiplier != 20 {
		t.Fatal("not persisted")
	}
	set(0, 200, true)
	check(`"windows":[]`)
	set(20, 200, true)
	tier("pro")
	check(`"remaining_percent":70`)
	b, _ = e.st.GetAccount("acc_demo_b")
	if b.UltraMultiplier != 0 {
		t.Fatal("stale override")
	}
}
