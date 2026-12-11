package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

// connectProxy is a minimal HTTP CONNECT proxy used as a stand-in exit in tests.
// It records every CONNECT target and forwards the tunnel to target (host:port).
type connectProxy struct {
	target string
	ln     net.Listener

	mu       sync.Mutex
	connects []string
}

func newConnectProxy(t *testing.T, target string) *connectProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen for fake proxy: %v", err)
	}
	p := &connectProxy{target: target}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	p.ln = ln
	return p
}

func (p *connectProxy) url() string { return "http://" + p.ln.Addr().String() }

func (p *connectProxy) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.connects)
}

func (p *connectProxy) targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.connects...)
}

func (p *connectProxy) serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	p.mu.Lock()
	p.connects = append(p.connects, req.Host)
	p.mu.Unlock()
	up, err := net.Dial("tcp", p.target)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go func() { _, _ = io.Copy(up, br) }()
	_, _ = io.Copy(c, up)
}

// TestEachAccountUsesItsOwnProxy adds two accounts through two different proxies and checks that every request
// made for an account (OAuth exchange, identity, quota, chat, exit lookup) leaves through that account's proxy.
func TestEachAccountUsesItsOwnProxy(t *testing.T) {
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-gw-client.apps.googleusercontent.com")
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestRobinFrame("conv-px", "Routed via account proxy"))
		case "/token":
			_ = r.ParseForm()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "tok-" + r.PostFormValue("code"),
				"refresh_token": "refresh-" + r.PostFormValue("code"),
				"expires_in":    3600,
			})
		case "/userinfo":
			email, sub := "one@lunar.test", "sub_one"
			if strings.HasSuffix(r.Header.Get("Authorization"), "tok-code-two") {
				email, sub = "two@lunar.test", "sub_two"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email": email, "email_verified": true, "sub": sub, "name": "Lunar Pilot",
			})
		case wire.RPCGetUserStatus:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(21, 2)) // Pro tier
			_, _ = w.Write(f)
		case wire.RPCGetUsageInfo:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		case "/probe204":
			w.WriteHeader(http.StatusNoContent)
		case "/ipinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ip": "203.0.113.9", "city": "Palo Alto", "country": "US", "country_name": "United States", "org": "AS11404 Test Network",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()

	mockPort := mockUpstream.Listener.Addr().String() // 127.0.0.1:port
	_, port, _ := net.SplitHostPort(mockPort)
	exitA := newConnectProxy(t, mockPort)
	exitB := newConnectProxy(t, mockPort)
	exitBWithPassword := "http://alice:s3cret@" + strings.TrimPrefix(exitB.url(), "http://")

	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	// Names that do not resolve locally: any request that skips the account proxy fails instead of reaching the mock.
	eng.RobinOrigin = "http://robin-upstream.test:" + port
	eng.RPC.Origin = eng.RobinOrigin
	eng.TokenURL = "http://oauth-token.test:" + port + "/token"
	srv := NewServer(eng)
	srv.UserInfoURL = "http://user-info.test:" + port + "/userinfo"
	srv.ProxyTestURL = "http://probe.test:" + port + "/probe204"
	srv.EgressInfoURL = "http://exit-info.test:" + port + "/ipinfo"
	defer srv.CloseFlows()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// First-run password setup, then a helper that calls the console with the session cookie and CSRF token.
	setupResp, err := http.Post(ts.URL+"/api/console/auth/setup", "application/json", bytes.NewReader([]byte(`{"password":"lunar-admin-pass"}`)))
	if err != nil || setupResp.StatusCode != http.StatusOK {
		t.Fatalf("first-run setup failed: err=%v resp=%v", err, setupResp)
	}
	var setupData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(setupResp.Body).Decode(&setupData)
	setupResp.Body.Close()
	cookies := setupResp.Cookies()

	adminDo := func(method, path string, body any) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, r)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", setupData.CSRFToken)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("admin %s %s failed: %v", method, path, err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, raw
	}

	// Tunnels are reused for several requests, so idle ones are closed before counting CONNECTs.
	// That makes the next request open a fresh tunnel through its own exit.
	idleFlush := func() {
		for _, addr := range []string{exitA.url(), exitBWithPassword} {
			if c, _, err := eng.EgressFor(addr); err == nil {
				c.CloseIdleConnections()
			}
		}
	}

	type accountView struct {
		ID       string `json:"id"`
		Email    string `json:"email"`
		HasProxy bool   `json:"has_proxy"`
		Proxy    string `json:"proxy"`
	}
	views := func() map[string]accountView {
		t.Helper()
		status, raw := adminDo(http.MethodGet, "/api/console/overview", nil)
		if status != http.StatusOK {
			t.Fatalf("overview failed: %d %s", status, raw)
		}
		var ov struct {
			Accounts []accountView `json:"accounts"`
		}
		if err := json.Unmarshal(raw, &ov); err != nil {
			t.Fatalf("overview JSON: %v", err)
		}
		out := make(map[string]accountView, len(ov.Accounts))
		for _, a := range ov.Accounts {
			out[a.Email] = a
		}
		return out
	}

	addAccount := func(proxyURL, code string) accountView {
		t.Helper()
		status, raw := adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{"accept_terms": true, "proxy": proxyURL})
		if status != http.StatusOK {
			t.Fatalf("oauth/begin (proxy=%q) failed: %d %s", proxyURL, status, raw)
		}
		var start struct {
			FlowID           string `json:"flow_id"`
			AuthorizationURL string `json:"authorization_url"`
			RedirectURI      string `json:"redirect_uri"`
		}
		_ = json.Unmarshal(raw, &start)
		authParsed, _ := url.Parse(start.AuthorizationURL)
		state := authParsed.Query().Get("state")
		status, raw = adminDo(http.MethodPost, "/api/console/accounts/oauth/"+start.FlowID+"/callback", map[string]string{
			"callback_url": start.RedirectURI + "/?state=" + url.QueryEscape(state) + "&code=" + code,
		})
		if status != http.StatusOK {
			t.Fatalf("oauth/callback (proxy=%q) failed: %d %s", proxyURL, status, raw)
		}
		var done struct {
			Account accountView `json:"account"`
		}
		_ = json.Unmarshal(raw, &done)
		return done.Account
	}

	// 1. Onboarding of account one goes through exit A only.
	one := addAccount(exitA.url(), "code-one")
	if one.ID == "" || one.Email != "one@lunar.test" {
		t.Fatalf("account one not created: %+v", one)
	}
	afterA := exitA.count()
	if exitB.count() != 0 {
		t.Fatalf("account one must not use exit B; B targets: %v", exitB.targets())
	}
	need := map[string]int{"probe.test:" + port: 0, "oauth-token.test:" + port: 0, "user-info.test:" + port: 0, "robin-upstream.test:" + port: 0}
	for _, target := range exitA.targets() {
		if _, ok := need[target]; ok {
			need[target]++
		}
	}
	for target, n := range need {
		if n == 0 {
			t.Fatalf("account one did not reach %s through exit A; targets: %v", target, exitA.targets())
		}
	}

	// 2. Onboarding of account two (proxy with a password) goes through exit B only.
	two := addAccount(exitBWithPassword, "code-two")
	if two.ID == "" || two.Email != "two@lunar.test" {
		t.Fatalf("account two not created: %+v", two)
	}
	if exitA.count() != afterA {
		t.Fatalf("account two must not use exit A; A targets: %v", exitA.targets())
	}
	if exitB.count() == 0 {
		t.Fatal("account two did not use exit B")
	}

	// 3. The console shows the password of an account proxy as hidden.
	got := views()
	if v := got["two@lunar.test"]; !v.HasProxy || strings.Contains(v.Proxy, "s3cret") || !strings.Contains(v.Proxy, "alice:***@") {
		t.Fatalf("account two proxy must be reported with a hidden password, got %+v", v)
	}
	if v := got["one@lunar.test"]; !v.HasProxy || v.Proxy != exitA.url() {
		t.Fatalf("account one proxy not reported, got %+v", v)
	}

	// 4. An unusable address is rejected; clearing the address is allowed.
	if status, raw := adminDo(http.MethodPatch, "/api/console/accounts/"+one.ID, map[string]any{"proxy": "ftp://127.0.0.1:21"}); status != http.StatusBadRequest {
		t.Fatalf("an invalid proxy must be rejected with 400, got %d %s", status, raw)
	}
	// Re-sending the masked value keeps the stored address intact.
	if status, raw := adminDo(http.MethodPatch, "/api/console/accounts/"+two.ID, map[string]any{"proxy": got["two@lunar.test"].Proxy}); status != http.StatusOK {
		t.Fatalf("re-saving the masked proxy must succeed, got %d %s", status, raw)
	}
	if status, raw := adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{"proxy": "ftp://127.0.0.1:21"}); status != http.StatusBadRequest {
		t.Fatalf("oauth/begin with an invalid proxy must fail with 400, got %d %s", status, raw)
	}

	// 4b. Re-authorising an account with the masked address the console shows keeps the real proxy: the masked
	// text is neither used to connect nor stored.
	idleFlush()
	a0, b0 := exitA.count(), exitB.count()
	status, raw := adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{
		"target_account_id": two.ID, "accept_terms": true, "proxy": got["two@lunar.test"].Proxy,
	})
	if status != http.StatusOK {
		t.Fatalf("re-authorising with the masked address shown in the console failed: %d %s", status, raw)
	}
	if !(exitB.count() > b0 && exitA.count() == a0) {
		t.Fatalf("the re-authorisation must use exit B (the stored proxy), A %d->%d, B %d->%d", a0, exitA.count(), b0, exitB.count())
	}
	var again struct {
		FlowID           string `json:"flow_id"`
		AuthorizationURL string `json:"authorization_url"`
		RedirectURI      string `json:"redirect_uri"`
	}
	_ = json.Unmarshal(raw, &again)
	authAgain, _ := url.Parse(again.AuthorizationURL)
	if status, raw = adminDo(http.MethodPost, "/api/console/accounts/oauth/"+again.FlowID+"/callback", map[string]string{
		"callback_url": again.RedirectURI + "/?state=" + url.QueryEscape(authAgain.Query().Get("state")) + "&code=code-two",
	}); status != http.StatusOK {
		t.Fatalf("finishing the re-authorisation failed: %d %s", status, raw)
	}
	if acc, ok := st.GetAccount(two.ID); !ok || acc.Proxy != exitBWithPassword {
		stored := "(missing)"
		if ok {
			stored = proxy.MaskURL(acc.Proxy)
		}
		t.Fatalf("re-authorising must keep the real proxy of the account, stored now: %s", stored)
	}
	// Leaving the field empty while re-authorising also keeps the account's exit (it does not switch to the global one).
	if status, raw = adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{
		"target_account_id": two.ID, "accept_terms": true,
	}); status != http.StatusOK {
		t.Fatalf("re-authorising with an empty proxy field failed: %d %s", status, raw)
	}
	if acc, ok := st.GetAccount(two.ID); !ok || acc.Proxy != exitBWithPassword {
		t.Fatal("re-authorising with an empty field must keep the account's exit")
	}

	// 5. Chat uses the proxy of whichever account is enabled.
	apiKeyStatus, apiKeyRaw := adminDo(http.MethodPost, "/api/console/keys", map[string]string{"name": "routing test"})
	if apiKeyStatus != http.StatusCreated {
		t.Fatalf("create API key: %d %s", apiKeyStatus, apiKeyRaw)
	}
	var keyData struct {
		Plaintext string `json:"plaintext"`
	}
	_ = json.Unmarshal(apiKeyRaw, &keyData)
	chat := func() {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-neon","messages":[{"role":"user","content":"hello"}]}`))
		req.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("chat failed: %v", err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK || !strings.Contains(string(raw), "Routed via account proxy") {
			t.Fatalf("chat failed: %d %s", res.StatusCode, raw)
		}
	}
	for _, step := range []struct{ enabled, disabled accountView }{{one, two}, {two, one}} {
		if status, raw := adminDo(http.MethodPatch, "/api/console/accounts/"+step.disabled.ID, map[string]any{"enabled": false}); status != http.StatusOK {
			t.Fatalf("disable %s: %d %s", step.disabled.Email, status, raw)
		}
		if status, raw := adminDo(http.MethodPatch, "/api/console/accounts/"+step.enabled.ID, map[string]any{"enabled": true}); status != http.StatusOK {
			t.Fatalf("enable %s: %d %s", step.enabled.Email, status, raw)
		}
		idleFlush()
		aBefore, bBefore := exitA.count(), exitB.count()
		chat()
		aAfter, bAfter := exitA.count(), exitB.count()
		if step.enabled.Email == "one@lunar.test" && !(aAfter > aBefore && bAfter == bBefore) {
			t.Fatalf("chat for account one must use exit A only: A %d->%d, B %d->%d", aBefore, aAfter, bBefore, bAfter)
		}
		if step.enabled.Email == "two@lunar.test" && !(bAfter > bBefore && aAfter == aBefore) {
			t.Fatalf("chat for account two must use exit B only: A %d->%d, B %d->%d", aBefore, aAfter, bBefore, bAfter)
		}
	}

	// 6. Token renewal of an account leaves through that account's proxy.
	if _, err := st.UpdateAccount(two.ID, func(a *store.AccountRecord) error {
		a.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
		return nil
	}); err != nil {
		t.Fatalf("expire token of account two: %v", err)
	}
	idleFlush()
	aBefore, bBefore := exitA.count(), exitB.count()
	if status, raw := adminDo(http.MethodPost, "/api/console/accounts/"+two.ID+"/refresh", nil); status != http.StatusOK {
		t.Fatalf("refresh account two: %d %s", status, raw)
	}
	if !(exitB.count() > bBefore && exitA.count() == aBefore) {
		t.Fatalf("token renewal of account two must use exit B only: A %d->%d, B %d->%d", aBefore, exitA.count(), bBefore, exitB.count())
	}

	// 7. The exit lookup reports where the account leaves the network, through the account's proxy.
	idleFlush()
	bBefore = exitB.count()
	status, raw = adminDo(http.MethodPost, "/api/console/accounts/"+two.ID+"/egress", nil)
	var egress struct {
		OK       bool   `json:"ok"`
		Proxy    string `json:"proxy"`
		HasProxy bool   `json:"has_proxy"`
		Exit     struct {
			IP      string `json:"ip"`
			Country string `json:"country"`
		} `json:"exit"`
	}
	_ = json.Unmarshal(raw, &egress)
	if status != http.StatusOK || !egress.OK || egress.Exit.IP != "203.0.113.9" || egress.Exit.Country != "US" || !egress.HasProxy || strings.Contains(egress.Proxy, "s3cret") {
		t.Fatalf("egress of account two: %d %s", status, raw)
	}
	if !(exitB.count() > bBefore) {
		t.Fatal("exit lookup of account two did not use exit B")
	}
}
