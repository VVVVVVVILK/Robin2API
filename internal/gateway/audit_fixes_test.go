package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/quota"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/usage"
	"github.com/vilk/robin2api/internal/wire"
)

func TestAuditMCPRedactionImageCapAndDisabledSearchModel(t *testing.T) {
	e := newDCTestEnv(t)

	// 1. robin_status must not expose account emails or internal IDs.
	statusReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "robin_status",
			"arguments": map[string]any{},
		},
	}
	resp := e.request(http.MethodPost, "/mcp", statusReq, e.keyAlpha, false, false)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MCP robin_status HTTP %d: %s", resp.StatusCode, raw)
	}
	text := string(raw)
	if strings.Contains(text, "acc_demo_a") || strings.Contains(text, "@synthetic.invalid") {
		t.Fatalf("MCP robin_status leaked account identity: %s", text)
	}
	if !strings.Contains(text, "accounts_total") || !strings.Contains(text, "accounts_enabled") || !strings.Contains(text, "tiers") {
		t.Fatalf("MCP robin_status missing aggregate fields: %s", text)
	}

	// 2. robin_ask enforces MaxRequestImages.
	if _, err := e.st.UpdateSettings(func(c *store.Settings) error {
		c.MaxRequestImages = 1
		return nil
	}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}
	askReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "robin_ask",
			"arguments": map[string]any{
				"message": "describe",
				"attachments": []any{
					map[string]any{"url": "https://example.com/1.png"},
					map[string]any{"url": "https://example.com/2.png"},
				},
			},
		},
	}
	resp2 := e.request(http.MethodPost, "/mcp", askReq, e.keyAlpha, false, false)
	raw2 := readBody(t, resp2)
	if resp2.StatusCode != http.StatusOK || !strings.Contains(string(raw2), "image count exceeds") || !strings.Contains(string(raw2), `"isError":true`) {
		t.Fatalf("MCP robin_ask should reject excess images, got status=%d body=%s", resp2.StatusCode, raw2)
	}

	// 3. robin_search honors disabled model rule for gemini-neon.
	if _, err := e.st.UpdateSettings(func(c *store.Settings) error {
		c.DisabledModels = []string{"gemini-neon"}
		return nil
	}); err != nil {
		t.Fatalf("UpdateSettings disable neon: %v", err)
	}
	searchReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "robin_search",
			"arguments": map[string]any{"keyword": "go stdlib"},
		},
	}
	resp3 := e.request(http.MethodPost, "/mcp", searchReq, e.keyAlpha, false, false)
	raw3 := readBody(t, resp3)
	if resp3.StatusCode != http.StatusOK || !strings.Contains(string(raw3), "disabled") || !strings.Contains(string(raw3), `"isError":true`) {
		t.Fatalf("MCP robin_search should reject disabled gemini-neon, got status=%d body=%s", resp3.StatusCode, raw3)
	}
}

func TestAuditHealthzStrictDegradesOnInitErrorsAndQuotaOrUsageDegradation(t *testing.T) {
	// 1. Init errors propagate to /healthz?strict=1 => 503 degraded.
	st, err := store.Open(t.TempDir(), "admin-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	srv := NewServerWithDependencies(eng, nil, DCDependencies{
		UsageInitErr: errors.New("usage init failed"),
		QuotaInitErr: errors.New("quota init failed"),
		ConvInitErr:  errors.New("conv init failed"),
	})
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/healthz?strict=1")
	if err != nil {
		t.Fatalf("GET /healthz?strict=1: %v", err)
	}
	body := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on init failures, got %d: %s", resp.StatusCode, body)
	}
	for _, code := range []string{"ROBIN_USAGE_INIT_FAILED", "ROBIN_QUOTA_INIT_FAILED", "ROBIN_CONVERSATION_INIT_FAILED"} {
		if !strings.Contains(string(body), code) {
			t.Fatalf("missing expected init error code %s in %s", code, body)
		}
	}

	// 2. Corrupted usage_v2.json causes degraded health and 503 in strict mode.
	dirUsage := t.TempDir()
	if err := os.WriteFile(filepath.Join(dirUsage, "usage_v2.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	stU, err := store.Open(dirUsage, "admin-pass")
	if err != nil {
		t.Fatal(err)
	}
	engU := engine.New(stU, proxy.NewDialer(""))
	srvU := NewServer(engU)
	defer srvU.CloseFlows()
	tsU := httptest.NewServer(srvU.Handler())
	defer tsU.Close()
	respU, err := tsU.Client().Get(tsU.URL + "/healthz?strict=1")
	if err != nil {
		t.Fatal(err)
	}
	bodyU := readBody(t, respU)
	if respU.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(bodyU), `"status":"degraded"`) {
		t.Fatalf("expected 503 degraded for corrupt usage_v2.json, got %d: %s", respU.StatusCode, bodyU)
	}

	// 3. Corrupted quota snapshot causes quota state=degraded and 503 in strict mode.
	dirQuota := t.TempDir()
	stQ, err := store.Open(dirQuota, "admin-pass")
	if err != nil {
		t.Fatal(err)
	}
	qStore, err := quota.OpenFileStore(filepath.Join(dirQuota, "quota_snapshots"))
	if err != nil {
		t.Fatal(err)
	}
	engQ := engine.New(stQ, proxy.NewDialer(""))
	srvQ := NewServerWithDependencies(engQ, nil, DCDependencies{QuotaStore: qStore})
	defer srvQ.CloseFlows()
	if err := qStore.PutCandidate("acc_bad", quota.Snapshot{SchemaVersion: quota.SchemaVersion, Scope: quota.ScopeAccount, AccountID: "acc_bad"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(dirQuota, "quota_snapshots"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected quota snapshot file, err=%v", err)
	}
	if err := os.WriteFile(filepath.Join(dirQuota, "quota_snapshots", entries[0].Name()), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _ = qStore.Get("acc_bad")
	if qStore.Health().State != "degraded" {
		t.Fatalf("expected quota store degraded, got %+v", qStore.Health())
	}
	tsQ := httptest.NewServer(srvQ.Handler())
	defer tsQ.Close()
	respQ, err := tsQ.Client().Get(tsQ.URL + "/healthz?strict=1")
	if err != nil {
		t.Fatal(err)
	}
	bodyQ := readBody(t, respQ)
	if respQ.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(bodyQ), `"state":"degraded"`) {
		t.Fatalf("expected 503 degraded for corrupt quota snapshot, got %d: %s", respQ.StatusCode, bodyQ)
	}
	if usage.HealthDegraded != "degraded" {
		t.Fatalf("unexpected HealthDegraded=%q", usage.HealthDegraded)
	}
}

func TestAuditAdminSessionCapPasswordRevocationLogoutCSRFAndCSP(t *testing.T) {
	e := newDCTestEnv(t)

	// 1. CSP header is present on responses.
	hResp, err := e.client.Get(e.ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = readBody(t, hResp)
	csp := hResp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("missing hardened CSP header: %q", csp)
	}

	// 2. Session cap enforces maxAdminSessions.
	for i := 0; i < maxAdminSessions+10; i++ {
		rec := httptest.NewRecorder()
		e.srv.issueSession(rec)
	}
	e.srv.sessionMu.Lock()
	sessCount := len(e.srv.sessions)
	e.srv.sessionMu.Unlock()
	if sessCount != maxAdminSessions {
		t.Fatalf("sessions=%d, want cap %d", sessCount, maxAdminSessions)
	}

	// 3. Create two fresh sessions via login; changing password on session 1 revokes session 2 and rotates session 1.
	login := func(password string) ([]*http.Cookie, string) {
		t.Helper()
		resp := e.request(http.MethodPost, "/api/console/auth/login", map[string]any{"password": password}, "", false, false)
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("login failed status=%d body=%s", resp.StatusCode, raw)
		}
		var out struct {
			CSRF string `json:"csrf_token"`
		}
		_ = json.Unmarshal(raw, &out)
		return resp.Cookies(), out.CSRF
	}
	cookies1, csrf1 := login("dc-admin-pass-1")
	cookies2, csrf2 := login("dc-admin-pass-1")

	doWithSession := func(method, path string, body any, cookies []*http.Cookie, csrf string) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, e.ts.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		resp, err := e.client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp, readBody(t, resp)
	}

	// Logout rejects GET and rejects POST without CSRF.
	respGetLogout, _ := doWithSession(http.MethodGet, "/api/console/auth/logout", nil, cookies1, csrf1)
	if respGetLogout.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET logout, got %d", respGetLogout.StatusCode)
	}
	respNoCSRFLogout, _ := doWithSession(http.MethodPost, "/api/console/auth/logout", nil, cookies1, "")
	if respNoCSRFLogout.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for logout without CSRF, got %d", respNoCSRFLogout.StatusCode)
	}

	// Password change revokes session 2 and returns rotated session + csrf.
	respPwd, rawPwd := doWithSession(http.MethodPost, "/api/console/auth/password", map[string]any{
		"current_password": "dc-admin-pass-1",
		"new_password":     "dc-admin-pass-2",
	}, cookies1, csrf1)
	if respPwd.StatusCode != http.StatusOK {
		t.Fatalf("password change failed: status=%d body=%s", respPwd.StatusCode, rawPwd)
	}
	var pwdOut struct {
		OK   bool   `json:"ok"`
		CSRF string `json:"csrf_token"`
	}
	_ = json.Unmarshal(rawPwd, &pwdOut)
	newCookies := respPwd.Cookies()
	if !pwdOut.OK || pwdOut.CSRF == "" || pwdOut.CSRF == csrf1 || len(newCookies) == 0 {
		t.Fatalf("password change did not rotate session/csrf: out=%+v cookies=%v", pwdOut, newCookies)
	}
	// Old session 2 must now be unauthorized.
	respS2, _ := doWithSession(http.MethodGet, "/api/console/overview", nil, cookies2, csrf2)
	if respS2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected revoked session 2 to receive 401, got %d", respS2.StatusCode)
	}
	// Rotated session works and can logout with POST + new CSRF.
	respOK, _ := doWithSession(http.MethodGet, "/api/console/overview", nil, newCookies, pwdOut.CSRF)
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("expected rotated session to access overview, got %d", respOK.StatusCode)
	}
	respLogout, _ := doWithSession(http.MethodPost, "/api/console/auth/logout", nil, newCookies, pwdOut.CSRF)
	if respLogout.StatusCode != http.StatusOK {
		t.Fatalf("expected POST logout with CSRF to succeed, got %d", respLogout.StatusCode)
	}
}

func TestAuditAnthropicSessionPrefixPartitionAndMidStreamCloseTextBlock(t *testing.T) {
	e := newDCTestEnv(t)
	if _, err := e.st.UpdateSettings(func(c *store.Settings) error {
		c.PrefixCacheEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Session prefix reuse partitions cursors by session scope.
	turn := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		turn++
		w.Header().Set("Content-Type", "application/grpc")
		if turn == 3 {
			// Mid-stream failure: flush valid text frame, then write a truncated gRPC frame.
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(v4Frame("conv-anth-err", "partial answer ", "Gemini Neon", 3, false))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			_, _ = w.Write([]byte{0, 0, 0, 0, 100, 1, 2, 3})
			return
		}
		w.Header().Set("Grpc-Status", "0")
		_, _ = w.Write(v4Frame("conv-anth-sess", "step-ok", "Gemini Neon", 3, true))
	}))
	defer upstream.Close()
	e.eng.RobinOrigin = upstream.URL
	e.eng.RPC.Origin = upstream.URL

	// Turn 1 with session A seeds cursor.
	body1 := map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 64,
		"metadata":   map[string]any{"user_id": "sess-anth-A"},
		"messages": []any{
			map[string]any{"role": "user", "content": strings.Repeat("context ", 150)},
		},
	}
	resp1 := e.doHeaders(http.MethodPost, "/v1/messages", body1, map[string]string{
		"Authorization":        "Bearer " + e.keyAlpha,
		"X-Robin-Prefix-Reuse": "session",
	}, false, false)
	_ = readBody(t, resp1)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("turn 1 failed: %d", resp1.StatusCode)
	}
	// Turn 2 with session B must not hit session A's cursor.
	body2 := map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 64,
		"metadata":   map[string]any{"user_id": "sess-anth-B"},
		"messages": []any{
			map[string]any{"role": "user", "content": strings.Repeat("context ", 150)},
			map[string]any{"role": "assistant", "content": "step-ok"},
			map[string]any{"role": "user", "content": "next"},
		},
	}
	resp2 := e.doHeaders(http.MethodPost, "/v1/messages", body2, map[string]string{
		"Authorization":        "Bearer " + e.keyAlpha,
		"X-Robin-Prefix-Reuse": "session",
	}, false, false)
	_ = readBody(t, resp2)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("turn 2 failed: %d", resp2.StatusCode)
	}
	snap := e.eng.PrefixCache.Snapshot(true)
	if snap.Hits != 0 {
		t.Fatalf("expected 0 cross-session prefix hits, got %+v", snap)
	}

	// Turn 3 streams text then fails mid-stream; Anthropic SSE must emit content_block_stop before error.
	body3 := map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 64,
		"stream":     true,
		"messages": []any{
			map[string]any{"role": "user", "content": "stream fail test"},
		},
	}
	resp3 := e.doHeaders(http.MethodPost, "/v1/messages", body3, map[string]string{
		"Authorization": "Bearer " + e.keyAlpha,
	}, false, false)
	sse := string(readBody(t, resp3))
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected SSE 200 header before mid-stream error, got %d: %s", resp3.StatusCode, sse)
	}
	idxStart := strings.Index(sse, "event: content_block_start")
	idxStop := strings.Index(sse, "event: content_block_stop")
	idxErr := strings.Index(sse, "event: error")
	if idxStart < 0 || idxStop < 0 || idxErr < 0 || !(idxStart < idxStop && idxStop < idxErr) {
		t.Fatalf("expected content_block_start < content_block_stop < error in SSE, got: %s", sse)
	}
}
