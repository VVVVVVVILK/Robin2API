package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func TestAdminAccountSmokeTestTargetsRequestedAccountOnly(t *testing.T) {
	var (
		mu         sync.Mutex
		seenTokens []string
	)
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			mu.Lock()
			seenTokens = append(seenTokens, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestRobinFrame("conv-smoke", "OK"))
		default:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "test-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, tc := range []struct {
		id, email, tok string
	}{
		{"acc_one", "one@example.test", "tok-one"},
		{"acc_two", "two@example.test", "tok-two"},
	} {
		if _, err := st.UpsertAccount(&store.AccountRecord{
			ID:           tc.id,
			Email:        tc.email,
			Subject:      "sub_" + tc.id,
			Enabled:      true,
			AccessToken:  tc.tok,
			RefreshToken: "rt_" + tc.id,
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		}); err != nil {
			t.Fatalf("UpsertAccount %s: %v", tc.id, err)
		}
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	loginResp, err := http.Post(ts.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"test-pass"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v resp=%v", err, loginResp)
	}
	var loginData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginData)
	cookies := loginResp.Cookies()
	loginResp.Body.Close()

	postTest := func(accID string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/console/accounts/"+accID+"/test", strings.NewReader(`{"model":"gemini-neon"}`))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", loginData.CSRFToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /test failed: %v", err)
		}
		return res
	}

	// Non-existent account -> 404 ROBIN_ACCOUNT_MISSING
	r404 := postTest("acc_missing")
	r404.Body.Close()
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing account, got %d", r404.StatusCode)
	}

	// Test acc_two multiple times: every call must strictly hit tok-two
	for i := 0; i < 3; i++ {
		r := postTest("acc_two")
		var out struct {
			OK        bool   `json:"ok"`
			AccountID string `json:"account_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || !out.OK || out.AccountID != "acc_two" {
			t.Fatalf("attempt %d: expected acc_two, got status=%d out=%+v", i, r.StatusCode, out)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenTokens) != 3 {
		t.Fatalf("expected 3 upstream calls, got %d", len(seenTokens))
	}
	for i, tok := range seenTokens {
		if tok != "Bearer tok-two" {
			t.Fatalf("call %d used wrong account token: %q", i, tok)
		}
	}
}

func TestAdminLoginRateLimitingAndReset(t *testing.T) {
	st, err := store.Open(t.TempDir(), "correct-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	srv := NewServer(eng)
	defer srv.CloseFlows()
	h := srv.Handler()

	doLogin := func(remoteAddr, password string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/console/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < adminLoginMaxFails; i++ {
		rec := doLogin("198.51.100.10:1234", "wrong")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("fail attempt %d: expected 401, got %d", i, rec.Code)
		}
	}
	blocked := doLogin("198.51.100.10:5678", "correct-pass")
	if blocked.Code != http.StatusTooManyRequests || blocked.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 with Retry-After, got code=%d headers=%v", blocked.Code, blocked.Header())
	}

	// Different IP is unaffected and succeeds cleanly
	okRec := doLogin("198.51.100.20:2222", "correct-pass")
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 from distinct IP, got %d", okRec.Code)
	}
}

func TestMCPBodySizeLimitReturns413(t *testing.T) {
	st, err := store.Open(t.TempDir(), "test-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, keyPlain, err := st.CreateAPIKey("mcp-limit-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	srv := NewServer(eng)
	defer srv.CloseFlows()

	oversized := bytes.Repeat([]byte("a"), maxMCPBodyBytes+1)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(oversized))
	req.Header.Set("Authorization", "Bearer "+keyPlain)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized MCP body, got %d: %s", rec.Code, rec.Body.String())
	}
}
