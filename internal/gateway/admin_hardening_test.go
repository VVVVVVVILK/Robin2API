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

func TestAdminLoginRateLimitProxyHeadersIsolationAndAntiSpoof(t *testing.T) {
	// 1. 默认关闭 ROBIN_TRUST_PROXY_HEADERS：直连场景伪造 X-Forwarded-For / CF-Connecting-IP 不得绕过限流
	t.Setenv("ROBIN_TRUST_PROXY_HEADERS", "")
	st1, err := store.Open(t.TempDir(), "correct-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv1 := NewServer(engine.New(st1, proxy.NewDialer("")))
	defer srv1.CloseFlows()
	if srv1.TrustProxyHeaders {
		t.Fatal("TrustProxyHeaders must default to false")
	}
	h1 := srv1.Handler()

	sendLogin := func(h http.Handler, remoteAddr, password string, hdrs map[string]string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/console/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
		req.RemoteAddr = remoteAddr
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	for i := 0; i < adminLoginMaxFails; i++ {
		fakeIP := "203.0.113." + string(rune('1'+i))
		rec := sendLogin(h1, "198.51.100.55:4000", "wrong", map[string]string{
			"X-Forwarded-For":  fakeIP,
			"CF-Connecting-IP": fakeIP,
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("direct spoof fail %d: expected 401, got %d", i, rec.Code)
		}
	}
	if blocked := sendLogin(h1, "198.51.100.55:4001", "correct-pass", map[string]string{
		"X-Forwarded-For":  "203.0.113.200",
		"CF-Connecting-IP": "203.0.113.200",
	}); blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 despite spoofed proxy headers when TrustProxyHeaders=false, got %d", blocked.Code)
	}

	// 2. 显式开启 ROBIN_TRUST_PROXY_HEADERS=1：回环反代后面按真实客户端 IP 隔离计数，但公网直连仍不信伪造头
	t.Setenv("ROBIN_TRUST_PROXY_HEADERS", "1")
	st2, err := store.Open(t.TempDir(), "correct-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv2 := NewServer(engine.New(st2, proxy.NewDialer("")))
	defer srv2.CloseFlows()
	if !srv2.TrustProxyHeaders {
		t.Fatal("expected TrustProxyHeaders=true when ROBIN_TRUST_PROXY_HEADERS=1")
	}
	h2 := srv2.Handler()

	// 攻击者 A 经本地 127.0.0.1 反代连错 10 次 -> A 被锁 429
	for i := 0; i < adminLoginMaxFails; i++ {
		rec := sendLogin(h2, "127.0.0.1:50000", "wrong", map[string]string{
			"CF-Connecting-IP": "198.51.100.77",
			"X-Forwarded-For":  "198.51.100.77, 127.0.0.1",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("proxied attacker fail %d: expected 401, got %d", i, rec.Code)
		}
	}
	if blocked := sendLogin(h2, "127.0.0.1:50001", "correct-pass", map[string]string{
		"CF-Connecting-IP": "198.51.100.77",
	}); blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected proxied attacker 198.51.100.77 to be blocked with 429, got %d", blocked.Code)
	}

	// 管理员 B 经同一 127.0.0.1 反代，真实 IP 不同 -> 正常 200 登录不被误伤
	if adminOK := sendLogin(h2, "127.0.0.1:50002", "correct-pass", map[string]string{
		"X-Forwarded-For": "198.51.100.88, 10.0.0.1",
	}); adminOK.Code != http.StatusOK {
		t.Fatalf("expected distinct proxied admin IP to succeed with 200, got %d", adminOK.Code)
	}

	// 公网直连对端即便开启了 TrustProxyHeaders，也绝不信任其伪造的 X-Forwarded-For
	for i := 0; i < adminLoginMaxFails; i++ {
		fakeIP := "192.0.2." + string(rune('1'+i))
		rec := sendLogin(h2, "198.51.100.99:6000", "wrong", map[string]string{
			"X-Forwarded-For": fakeIP,
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("public peer spoof fail %d: expected 401, got %d", i, rec.Code)
		}
	}
	if blocked := sendLogin(h2, "198.51.100.99:6001", "correct-pass", map[string]string{
		"X-Forwarded-For": "192.0.2.250",
	}); blocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected public peer 198.51.100.99 to be blocked despite TrustProxyHeaders=true, got %d", blocked.Code)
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
