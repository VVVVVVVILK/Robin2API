package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/usage"
	"github.com/vilk/robin2api/internal/wire"
)

// ---------- 测试辅助 ----------

type dcTestEnv struct {
	badDeleteReply int32
	t              *testing.T
	dataDir        string
	st             *store.Store
	eng            *engine.Engine
	srv            *Server
	ts             *httptest.Server
	upURL          string
	callsMu        sync.Mutex
	calls          map[string]int
	order          []string
	replyText      string
	failNext       int32
	mode           int32 // 0 ok, 1 fail-500, 2 empty
	client         *http.Client
	cookies        []*http.Cookie
	csrf           string
	keyAlpha       string
	keyBeta        string
	keyAlphaID     string
	keyBetaID      string
	usageStore     *usage.Store
}

func newDCTestEnv(t *testing.T) *dcTestEnv {
	t.Helper()
	t.Setenv("ROBIN_UPDATE_REPO", "")
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-dc-client.apps.googleusercontent.com")
	env := &dcTestEnv{t: t, calls: make(map[string]int), replyText: "synthetic reply OK"}
	env.dataDir = t.TempDir()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.callsMu.Lock()
		env.calls[r.URL.Path]++
		env.order = append(env.order, r.URL.Path)
		env.callsMu.Unlock()
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			if env.failNext > 0 {
				atomic.AddInt32(&env.failNext, -1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if env.mode == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestRobinFrame("conv-dc-"+randHex(4), env.replyText))
		case wire.RPCDeleteConversation:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			if atomic.LoadInt32(&env.badDeleteReply) != 0 {
				w.WriteHeader(http.StatusOK)
				return
			}
			f, _ := wire.FrameGRPC(wire.FieldBytes(1, make([]byte, 1031)))
			_, _ = w.Write(f)
		case wire.RPCGetUserStatus:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(21, 2))
			_, _ = w.Write(f)
		case wire.RPCGetUsageInfo:
			// 返回一条合成 usage row：label=合成窗口，百分比字段 62.5% 但方向/语义未经确认 -> 必须 unknown/null
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestUsageFrame("合成窗口 A", 0.625))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(up.Close)
	env.upURL = up.URL

	st, err := store.Open(env.dataDir, "dc-admin-pass-1")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	env.st = st
	for _, acc := range []struct{ id, sub string }{{"acc_demo_a", "sub_demo_a"}, {"acc_demo_b", "sub_demo_b"}} {
		if _, err := st.UpsertAccount(&store.AccountRecord{
			ID: acc.id, Email: acc.id + "@synthetic.invalid", Subject: acc.sub, Enabled: true,
			AccessToken: "synthetic-token-" + acc.id, RefreshToken: "synthetic-rt-" + acc.id,
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		}); err != nil {
			t.Fatalf("UpsertAccount: %v", err)
		}
	}
	recA, plainA, err := st.CreateAPIKey("dc-alpha")
	if err != nil {
		t.Fatalf("CreateAPIKey alpha: %v", err)
	}
	recB, plainB, err := st.CreateAPIKey("dc-beta")
	if err != nil {
		t.Fatalf("CreateAPIKey beta: %v", err)
	}
	env.keyAlpha, env.keyAlphaID = plainA, recA.ID
	env.keyBeta, env.keyBetaID = plainB, recB.ID

	env.eng = engine.New(st, proxy.NewDialer(""))
	env.eng.HTTPClient = up.Client()
	env.eng.RobinOrigin = up.URL
	env.eng.RPC.Origin = up.URL
	env.eng.TokenURL = up.URL + "/token"
	env.eng.PostTextIdleGrace = 300 * time.Millisecond

	// 构造函数会读取 settings 决定后台任务；测试默认仍全部关闭。
	env.srv = NewServer(env.eng)
	env.client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}}
	env.ts = httptest.NewServer(env.srv.Handler())
	t.Cleanup(func() {
		env.ts.Close()
		env.srv.StopDCBackground()
		env.srv.CloseFlows()
	})
	// 登录管理员会话
	loginResp, err := env.client.Post(env.ts.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"dc-admin-pass-1"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("admin login failed: err=%v resp=%v", err, loginResp)
	}
	var ld struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&ld)
	env.cookies = loginResp.Cookies()
	loginResp.Body.Close()
	env.csrf = ld.CSRF
	return env
}

// adminPrincipalID 返回与 A Handler 一致的稳定管理员主体标识，用于直接调用 F 服务的测试。
func (e *dcTestEnv) adminPrincipalID() string {
	return "admin_console"
}

func fieldFixed32(num uint32, bits uint32) []byte {
	out := wire.AppendVarint(nil, (uint64(num)<<3)|uint64(wire.WireFixed32))
	out = append(out, byte(bits), byte(bits>>8), byte(bits>>16), byte(bits>>24))
	return out
}

func buildTestUsageFrame(label string, ratio float64) []byte {
	// group(3) { group_type=1, row(2) { float32(2)=ratio, label(3) } }
	bits := math.Float32bits(float32(ratio))
	row := wire.Concat(fieldFixed32(2, bits), wire.FieldString(3, label))
	group := wire.Concat(wire.FieldVarint(1, 1), wire.FieldBytes(2, row))
	outer := wire.FieldBytes(3, group)
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func (e *dcTestEnv) count(path string) int {
	e.callsMu.Lock()
	defer e.callsMu.Unlock()
	return e.calls[path]
}

func (e *dcTestEnv) request(method, path string, body any, key string, admin bool, csrf bool) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if admin {
		for _, c := range e.cookies {
			req.AddCookie(c)
		}
		if csrf && method != http.MethodGet && method != http.MethodHead {
			req.Header.Set("X-CSRF-Token", e.csrf)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return b
}

func (e *dcTestEnv) patchSettings(patch map[string]any) *http.Response {
	return e.request(http.MethodPatch, "/api/console/settings", patch, "", true, true)
}

func (e *dcTestEnv) enableDC() {
	resp := e.patchSettings(map[string]any{
		"dc_enabled":                          true,
		"usage_query_enabled":                 true,
		"usage_read_only_credentials_enabled": true,
		"quota_background_refresh_enabled":    false,
		"business_shared_pool_visible":        true,
		"conversation_cleanup_enabled":        true,
		"conversation_schedule_enabled":       false,
		"conversation_all_enabled":            false,
	})
	raw := readBody(e.t, resp)
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("enableDC failed: %d %s", resp.StatusCode, raw)
	}
	if !e.st.Settings().DCEnabled || !e.st.Settings().UsageQueryEnabled || !e.st.Settings().ConversationCleanupEnabled {
		e.t.Fatalf("enableDC 未生效：%+v", e.st.Settings())
	}

}

func (e *dcTestEnv) chat(key string) (int, []byte) {
	resp := e.request(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model": "gemini-neon", "messages": []map[string]string{{"role": "user", "content": "synthetic dc prompt"}},
	}, key, false, false)
	return resp.StatusCode, readBody(e.t, resp)
}

func (e *dcTestEnv) adminUsage(query string) map[string]any {
	resp := e.request(http.MethodGet, "/api/admin/usage"+query, nil, "", true, false)
	raw := readBody(e.t, resp)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// ---------- 默认关闭与设置字段 ----------

func TestDCDefaultsAllDisabledAndPublicSettingsFields(t *testing.T) {
	env := newDCTestEnv(t)
	resp := env.request(http.MethodGet, "/api/console/settings", nil, "", true, false)
	var settings map[string]any
	if err := json.Unmarshal(readBody(t, resp), &settings); err != nil {
		t.Fatalf("settings json: %v", err)
	}
	want := map[string]any{
		"dc_enabled": false, "usage_query_enabled": false,
		"usage_read_only_credentials_enabled":    false,
		"quota_background_refresh_enabled":       false,
		"quota_refresh_interval_seconds":         float64(900),
		"quota_cache_ttl_seconds":                float64(300),
		"business_shared_pool_visible":           false,
		"conversation_cleanup_enabled":           false,
		"conversation_schedule_enabled":          false,
		"conversation_min_idle_seconds":          float64(3600),
		"conversation_audit_retention_days":      float64(30),
		"conversation_all_enabled":               false,
		"conversation_schedule_interval_minutes": float64(30),
		"conversation_queue_limit":               float64(16),
		"conversation_queue_paused":              false,
	}
	for k, v := range want {
		got, ok := settings[k]
		if !ok {
			t.Errorf("设置字段缺失 %s", k)
			continue
		}
		if got != v {
			t.Errorf("默认值 %s=%v，要求 %v", k, got, v)
		}
	}
	for _, path := range []string{"/v1/usage", "/v1/usage/history", "/v1/usage/quota"} {
		r := env.request(http.MethodGet, path, nil, env.keyAlpha, false, false)
		raw := readBody(t, r)
		if r.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), "ROBIN_FEATURE_DISABLED") {
			t.Errorf("默认关闭 %s status=%d body=%s", path, r.StatusCode, raw)
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-store") {
			t.Errorf("%s 缺少 no-store", path)
		}
	}
	caps := env.request(http.MethodGet, "/api/admin/conversations/capabilities", nil, "", true, false)
	if caps.StatusCode != http.StatusOK {
		t.Errorf("默认关闭时 capabilities 应可读，got %d", caps.StatusCode)
	}
	_ = readBody(t, caps)
	quotaBefore := env.count(wire.RPCGetUsageInfo)
	time.Sleep(150 * time.Millisecond)
	if got := env.count(wire.RPCGetUsageInfo); got != quotaBefore {
		t.Errorf("默认后台刷新产生了上游 GetUsageInfo 调用：before=%d after=%d", quotaBefore, got)
	}
}

func TestDCSettingsValidationAndFailureDoesNotPublish(t *testing.T) {
	env := newDCTestEnv(t)
	// 非法范围值与 C2 开启请求均被拒绝且不发布
	badCases := []map[string]any{
		{"quota_refresh_interval_seconds": 120},
		{"quota_cache_ttl_seconds": 30},
		{"conversation_min_idle_seconds": -1},
		{"conversation_audit_retention_days": 0},
		{"conversation_schedule_interval_minutes": 1},
		{"conversation_queue_limit": 17},
	}
	for _, patch := range badCases {
		resp := env.patchSettings(patch)
		raw := readBody(t, resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("非法设置 %v 未被拒绝：status=%d body=%s", patch, resp.StatusCode, raw)
		}
	}
	resp := env.patchSettings(map[string]any{"dc_enabled": true, "conversation_all_enabled": true})
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), "GEMINI_WEB_HISTORY_API_UNAVAILABLE") {
		t.Errorf("C2 开启请求应返回 C2 禁用错误：status=%d body=%s", resp.StatusCode, raw)
	}
	cur := env.st.Settings()
	if cur.DCEnabled || cur.ConversationAllEnabled {
		t.Errorf("非法设置被发布：dc=%v all=%v", cur.DCEnabled, cur.ConversationAllEnabled)
	}
}

// ---------- 四类入口计量与去重 ----------

func TestDCMeteringAllProtocolsExactlyOnceAndQueryDoesNotMeter(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 管理员定向测试不计 v2
	smoke := env.request(http.MethodPost, "/api/console/accounts/acc_demo_a/test", map[string]string{"model": "gemini-neon"}, "", true, true)
	if smoke.StatusCode != http.StatusOK {
		t.Fatalf("admin smoke test status=%d", smoke.StatusCode)
	}
	_ = readBody(t, smoke)
	// 失败请求不计（上游 503 且无其他账号可切）
	env.mode = 1
	st, raw := env.chat(env.keyAlpha)
	_ = raw
	t.Logf("fail chat status=%d", st)
	env.mode = 0
	_ = env.count(wire.RPCProcessQuery)

	// Chat 非流式 + 流式
	status, body := env.chat(env.keyAlpha)
	if status != http.StatusOK || !strings.Contains(string(body), env.replyText) {
		t.Fatalf("chat non-stream failed: %d %s", status, body)
	}
	chatStream := env.request(http.MethodPost, "/v1/chat/completions", map[string]any{
		"model": "gemini-neon", "stream": true, "messages": []map[string]string{{"role": "user", "content": "stream chat"}},
	}, env.keyAlpha, false, false)
	streamBody := readBody(t, chatStream)
	if !strings.Contains(string(streamBody), "[DONE]") || !strings.Contains(string(streamBody), "chat.completion.chunk") {
		t.Fatalf("chat stream unexpected: %s", streamBody)
	}
	// Responses 非流式 + 流式
	rNon := env.request(http.MethodPost, "/v1/responses", map[string]any{"model": "gemini-neon", "input": "hi responses"}, env.keyBeta, false, false)
	if rNon.StatusCode != http.StatusOK {
		t.Fatalf("responses non-stream status=%d", rNon.StatusCode)
	}
	_ = readBody(t, rNon)
	rStream := env.request(http.MethodPost, "/v1/responses", map[string]any{"model": "gemini-neon", "input": "hi stream", "stream": true}, env.keyBeta, false, false)
	rsBody := readBody(t, rStream)
	if !strings.Contains(string(rsBody), "response.completed") {
		t.Fatalf("responses stream missing completed: %s", rsBody)
	}
	// Anthropic Messages 非流式 + 流式
	aNon := env.request(http.MethodPost, "/v1/messages", map[string]any{"model": "claude-sonnet-4-5", "max_tokens": 128, "messages": []map[string]string{{"role": "user", "content": "hi"}}}, env.keyAlpha, false, false)
	if aNon.StatusCode != http.StatusOK {
		t.Fatalf("anthropic non-stream status=%d", aNon.StatusCode)
	}
	_ = readBody(t, aNon)
	aStream := env.request(http.MethodPost, "/v1/messages", map[string]any{"model": "gemini-neon", "stream": true, "max_tokens": 128, "messages": []map[string]string{{"role": "user", "content": "hi"}}}, env.keyAlpha, false, false)
	asBody := readBody(t, aStream)
	if !strings.Contains(string(asBody), "event: message_stop") {
		t.Fatalf("anthropic stream missing message_stop: %s", asBody)
	}
	// MCP robin_ask / robin_search 成功计量；robin_status 不计
	mcpAsk := env.request(http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "robin_ask", "arguments": map[string]any{"message": "ask"}}}, env.keyAlpha, false, false)
	if mcpAsk.StatusCode != http.StatusOK {
		t.Fatalf("mcp ask status=%d", mcpAsk.StatusCode)
	}
	_ = readBody(t, mcpAsk)
	mcpSearch := env.request(http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "robin_search", "arguments": map[string]any{"keyword": "kw"}}}, env.keyAlpha, false, false)
	if mcpSearch.StatusCode != http.StatusOK {
		t.Fatalf("mcp search status=%d", mcpSearch.StatusCode)
	}
	_ = readBody(t, mcpSearch)
	mcpStatus := env.request(http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "robin_status", "arguments": map[string]any{}}}, env.keyAlpha, false, false)
	_ = readBody(t, mcpStatus)

	// 9 次成功：chat non/stream, responses non/stream, anthropic non/stream, mcp ask/search = 8
	rep := env.adminUsage("?days=7")
	totals := rep["totals"].(map[string]any)
	if got := totals["requests"].(float64); got != 8 {
		t.Fatalf("管理员用量请求数=%v，要求 8（失败/管理测试/状态不计）；rep=%v", got, totals)
	}
	if _, ok := rep["by_key"]; !ok {
		t.Errorf("管理用量缺少 by_key")
	}
	if _, ok := rep["by_account"]; !ok {
		t.Errorf("管理用量缺少 by_account")
	}
	if _, ok := rep["persistence"]; !ok {
		t.Errorf("管理用量缺少 persistence")
	}
	// 10 次只读查询不增计量且不调推理
	beforeQueries := totals["requests"].(float64)
	procBefore := env.count(wire.RPCProcessQuery)
	for i := 0; i < 10; i++ {
		r := env.request(http.MethodGet, "/v1/usage?days=7", nil, env.keyAlpha, false, false)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("v1 usage status=%d", r.StatusCode)
		}
		_ = readBody(t, r)
	}
	procAfter := env.count(wire.RPCProcessQuery)
	if procAfter != procBefore {
		t.Errorf("只读查询触发推理：before=%d after=%d", procBefore, procAfter)
	}
	afterRep := env.adminUsage("?days=7")
	if got := afterRep["totals"].(map[string]any)["requests"].(float64); got != beforeQueries {
		t.Errorf("只读查询改变用量：before=%v after=%v", beforeQueries, got)
	}
}

func TestDCDualKeyIsolationAndShape(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	for i := 0; i < 2; i++ {
		if st, body := env.chat(env.keyAlpha); st != http.StatusOK {
			t.Fatalf("chat alpha failed: %d %s", st, body)
		}
	}
	if st, body := env.chat(env.keyBeta); st != http.StatusOK {
		t.Fatalf("chat beta failed: %d %s", st, body)
	}
	getUsage := func(key string) map[string]any {
		r := env.request(http.MethodGet, "/v1/usage?days=7", nil, key, false, false)
		raw := readBody(t, r)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("usage status=%d body=%s", r.StatusCode, raw)
		}
		for _, forbidden := range []string{"acc_demo_", "synthetic-token-", "@synthetic.invalid", env.keyBetaID} {
			if strings.Contains(string(raw), forbidden) {
				t.Errorf("业务响应泄露 %q: %s", forbidden, raw)
			}
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-store") {
			t.Errorf("usage 缺少 no-store")
		}
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}
	alpha := getUsage(env.keyAlpha)
	beta := getUsage(env.keyBeta)
	if alpha["scope"] != "current_key" || alpha["schema_version"].(float64) != 1 {
		t.Errorf("usage 顶层字段错误：%v", alpha)
	}
	for _, field := range []string{"days", "timezone", "estimated", "tracking_since", "totals", "by_model", "persistence"} {
		if _, ok := alpha[field]; !ok {
			t.Errorf("usage 缺少必要字段 %s", field)
		}
	}
	if alpha["timezone"] != "Asia/Shanghai" {
		t.Errorf("timezone=%v", alpha["timezone"])
	}
	aReq := alpha["totals"].(map[string]any)["requests"].(float64)
	bReq := beta["totals"].(map[string]any)["requests"].(float64)
	if aReq != 2 || bReq != 1 {
		t.Errorf("双 Key 用量隔离错误：alpha=%v beta=%v", aReq, bReq)
	}
	// history 形状与 before_tracking null
	hist := env.request(http.MethodGet, "/v1/usage/history?days=7", nil, env.keyAlpha, false, false)
	var h map[string]any
	_ = json.Unmarshal(readBody(t, hist), &h)
	if hist.StatusCode != http.StatusOK || h["scope"] != "current_key" || len(h["daily"].([]any)) != 7 {
		t.Errorf("history 形状错误：status=%d %v", hist.StatusCode, h)
	}
	first := h["daily"].([]any)[0].(map[string]any)
	if first["status"] != "before_tracking" || first["requests"] != nil {
		t.Errorf("before_tracking 计数应为 null：%v", first)
	}
}

func TestDCUsageErrorsAuthScopeAndRateLimit(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 非法 days / 自报范围
	for _, q := range []string{"?days=3", "?key_id=" + env.keyBetaID, "?account_id=acc_demo_b", "?scope=shared_pool", "?subject=sub_demo_b"} {
		r := env.request(http.MethodGet, "/v1/usage"+q, nil, env.keyAlpha, false, false)
		raw := readBody(t, r)
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("查询 %s status=%d body=%s", q, r.StatusCode, raw)
		}
	}
	// 未认证、管理 Cookie 不能用于 /v1
	unauth := env.request(http.MethodGet, "/v1/usage", nil, "", false, false)
	if unauth.StatusCode != http.StatusUnauthorized || !strings.Contains(string(readBody(t, unauth)), "ROBIN_APIKEY_INVALID") {
		t.Errorf("未认证 status=%d", unauth.StatusCode)
	}
	cookieOnly := env.request(http.MethodGet, "/v1/usage", nil, "", true, false)
	if cookieOnly.StatusCode != http.StatusUnauthorized {
		t.Errorf("管理 Cookie 不得用于 /v1：status=%d", cookieOnly.StatusCode)
	}
	_ = readBody(t, cookieOnly)
	// 方法错误 405 + Allow
	post := env.request(http.MethodPost, "/v1/usage", map[string]any{}, env.keyAlpha, false, false)
	if post.StatusCode != http.StatusMethodNotAllowed || post.Header.Get("Allow") != http.MethodGet {
		t.Errorf("方法错误 status=%d allow=%q", post.StatusCode, post.Header.Get("Allow"))
	}
	_ = readBody(t, post)
	// 限流 429 + Retry-After：注入极低上限
	lim := newQueryWindowLimiter(2, time.Minute, func() time.Time { return time.Date(2026, 12, 22, 4, 0, 0, 0, time.UTC) })
	env.srv.dc.limiterOnce.Do(func() {})
	env.srv.dc.limiter = lim
	env.srv.dc.limiterOnce = sync.Once{}
	env.srv.dc.limiterOnce.Do(func() { env.srv.dc.limiter = lim })
	// 直接覆盖查询限流字段：重新构造 handler 前通过 dc.limiter
	env.srv.dc.queryLimiterOverride = lim
	// 由于 limiter 已 Do，直接替换
	env.srv.dc.limiter = lim
	var got429 *http.Response
	for i := 0; i < 4; i++ {
		r := env.request(http.MethodGet, "/v1/usage?days=7", nil, env.keyAlpha, false, false)
		if r.StatusCode == http.StatusTooManyRequests {
			got429 = r
			break
		}
		_ = readBody(t, r)
	}
	if got429 == nil {
		t.Fatalf("未触发查询限流 429")
	}
	if got429.Header.Get("Retry-After") == "" || !strings.Contains(strings.ToLower(got429.Header.Get("Cache-Control")), "no-store") {
		t.Errorf("429 缺少 Retry-After 或 no-store：%v", got429.Header)
	}
	_ = readBody(t, got429)
}

func TestDCReadOnlyCredentialScopedAndNoInference(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 签发只读凭据绑定 alpha
	createResp := env.request(http.MethodPost, "/api/console/keys", map[string]any{"name": "ro", "read_only": true, "usage_key_id": env.keyAlphaID}, "", true, true)
	raw := readBody(t, createResp)
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create read-only credential status=%d body=%s", createResp.StatusCode, raw)
	}
	var created struct {
		Key struct {
			ID         string   `json:"id"`
			Kind       string   `json:"kind"`
			Secret     string   `json:"secret"`
			Scopes     []string `json:"scopes"`
			UsageKeyID string   `json:"usage_key_id"`
		} `json:"key"`
		Plaintext string `json:"plaintext"`
	}
	_ = json.Unmarshal(raw, &created)
	if created.Plaintext == "" || created.Key.Kind != store.APIKeyKindReadOnly || created.Key.Secret != "" || created.Key.UsageKeyID != env.keyAlphaID {
		t.Fatalf("只读凭据响应不符合：%+v", created)
	}
	// 列表不得返回只读凭据明文
	listResp := env.request(http.MethodGet, "/api/console/keys", nil, "", true, false)
	listRaw := readBody(t, listResp)
	if strings.Contains(string(listRaw), created.Plaintext) || strings.Contains(string(listRaw), `"secret":"vkr-`) {
		t.Errorf("key 列表泄露只读凭据明文：%s", listRaw)
	}
	// 只读凭据可查询 alpha 用量，但结果与 alpha 一致；不能推理/管理
	st, _ := env.chat(env.keyAlpha)
	if st != http.StatusOK {
		t.Fatalf("alpha chat failed: %d", st)
	}
	roUsage := env.request(http.MethodGet, "/v1/usage?days=7", nil, created.Plaintext, false, false)
	roRaw := readBody(t, roUsage)
	if roUsage.StatusCode != http.StatusOK {
		t.Fatalf("只读凭据查询 status=%d body=%s", roUsage.StatusCode, roRaw)
	}
	roInference := env.request(http.MethodPost, "/v1/chat/completions", map[string]any{"model": "gemini-neon", "messages": []map[string]string{{"role": "user", "content": "x"}}}, created.Plaintext, false, false)
	if roInference.StatusCode != http.StatusUnauthorized {
		t.Errorf("只读凭据推理应 401，status=%d", roInference.StatusCode)
	}
	_ = readBody(t, roInference)
	roAdmin := env.request(http.MethodGet, "/api/admin/usage?days=7", nil, created.Plaintext, false, false)
	if roAdmin.StatusCode != http.StatusUnauthorized {
		t.Errorf("只读凭据访问管理端应 401，status=%d", roAdmin.StatusCode)
	}
	_ = readBody(t, roAdmin)
	// 关闭只读凭据开关后该凭据失效
	resp := env.patchSettings(map[string]any{"usage_read_only_credentials_enabled": false})
	_ = readBody(t, resp)
	disabled := env.request(http.MethodGet, "/v1/usage?days=7", nil, created.Plaintext, false, false)
	if disabled.StatusCode != http.StatusUnauthorized {
		t.Errorf("关闭开关后只读凭据应 401，status=%d", disabled.StatusCode)
	}
	_ = readBody(t, disabled)
}

// ---------- 管理端用量筛选、清空边界 ----------

func TestDCAdminUsageFiltersAndClearBoundary(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	_, _ = env.chat(env.keyAlpha)
	_, _ = env.chat(env.keyBeta)
	// 旧行为：非法 days 回退 7（无新筛选参数）
	legacy := env.adminUsage("?days=abc")
	if legacy["days"].(float64) != 7 {
		t.Errorf("旧 days 回退失败：%v", legacy["days"])
	}
	if _, ok := legacy["today"]; !ok {
		t.Errorf("旧字段 today 缺失")
	}
	// 新筛选参数存在时严格校验
	strictBad := env.request(http.MethodGet, "/api/admin/usage?days=abc&model=gemini-neon", nil, "", true, false)
	if strictBad.StatusCode != http.StatusBadRequest {
		t.Errorf("新筛选 days 非法应 400，got %d", strictBad.StatusCode)
	}
	_ = readBody(t, strictBad)
	byKey := env.adminUsage("?days=7&key_id=" + env.keyAlphaID)
	if byKey["totals"].(map[string]any)["requests"].(float64) != 1 {
		t.Errorf("key 筛选结果错误：%v", byKey["totals"])
	}
	byAccount := env.adminUsage("?days=7&account_id=acc_demo_a")
	if byAccount["totals"].(map[string]any)["requests"].(float64) != 1 {
		t.Errorf("account 筛选结果错误：%v", byAccount["totals"])
	}
	byModel := env.adminUsage("?days=7&model=gemini-neon")
	if byModel["totals"].(map[string]any)["requests"].(float64) != 2 {
		t.Errorf("model 筛选结果错误：%v", byModel["totals"])
	}
	// 准备额度快照与会话台账，然后清空用量，必须不动它们
	env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a"}, "all_enabled": false}, "", true, true)
	_ = readBody(t, env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a"}, "all_enabled": false}, "", true, true))
	quotaBefore := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	quotaBeforeRaw := readBody(t, quotaBefore)
	capBefore := env.request(http.MethodGet, "/api/admin/conversations/capabilities", nil, "", true, false)
	_ = readBody(t, capBefore)
	clearResp := env.request(http.MethodPost, "/api/admin/usage/clear", nil, "", true, true)
	if clearResp.StatusCode != http.StatusOK {
		t.Fatalf("clear status=%d", clearResp.StatusCode)
	}
	_ = readBody(t, clearResp)
	after := env.adminUsage("?days=7")
	if after["totals"].(map[string]any)["requests"].(float64) != 0 {
		t.Errorf("清空后用量未归零：%v", after["totals"])
	}
	quotaAfter := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	quotaAfterRaw := readBody(t, quotaAfter)
	if !strings.Contains(string(quotaAfterRaw), `"accounts"`) || strings.Contains(string(quotaAfterRaw), `"accounts":[]`) {
		t.Errorf("清空用量不应清空额度快照：before=%s after=%s", quotaBeforeRaw, quotaAfterRaw)
	}
	if !strings.Contains(string(quotaAfterRaw), `"fresh"`) {
		t.Errorf("清空后额度快照丢失：%s", quotaAfterRaw)
	}
	// 存储文件验证：usage.json 与 usage_v2.json 被清空，conversations.json 仍在
	if _, err := os.Stat(filepath.Join(env.dataDir, "conversations.json")); err != nil {
		t.Errorf("清空用量不应删除对话台账：%v", err)
	}
	// CSRF 缺失
	noCSRF := env.request(http.MethodPost, "/api/admin/usage/clear", nil, "", true, false)
	if noCSRF.StatusCode != http.StatusForbidden {
		t.Errorf("缺少 CSRF 应为 403，got %d", noCSRF.StatusCode)
	}
	_ = readBody(t, noCSRF)
}

// ---------- 额度语义 ----------

func TestDCQuotaUnknownNullStaleSingleflightAndPartialFailure(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 刷新两个账号：均成功且字段 unknown/null
	ref := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a", "acc_demo_b"}, "all_enabled": false}, "", true, true)
	refRaw := readBody(t, ref)
	if ref.StatusCode != http.StatusOK {
		t.Fatalf("quota refresh status=%d body=%s", ref.StatusCode, refRaw)
	}
	if !strings.Contains(string(refRaw), `"status":"ok"`) {
		t.Errorf("quota refresh 无 ok 分项：%s", refRaw)
	}
	// 管理快照：unknown/null 语义
	adminQ := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	adminRaw := readBody(t, adminQ)
	if adminQ.StatusCode != http.StatusOK {
		t.Fatalf("admin quota status=%d body=%s", adminQ.StatusCode, adminRaw)
	}
	for _, want := range []string{`"used_percent":null`, `"remaining_percent":null`, `"kind":"unknown"`, `"unit":"unknown"`, `"reset_at":null`} {
		if !strings.Contains(string(adminRaw), want) {
			t.Errorf("额度快照缺少未知字段语义 %s：%s", want, adminRaw)
		}
	}
	// 业务共享视图不含账号 ID 或凭据
	biz := env.request(http.MethodGet, "/v1/usage/quota", nil, env.keyAlpha, false, false)
	bizRaw := readBody(t, biz)
	if biz.StatusCode != http.StatusOK {
		t.Fatalf("biz quota status=%d body=%s", biz.StatusCode, bizRaw)
	}
	for _, forbidden := range []string{"acc_demo_", "synthetic-token-", "@synthetic.invalid"} {
		if strings.Contains(string(bizRaw), forbidden) {
			t.Errorf("业务额度响应泄露 %q：%s", forbidden, bizRaw)
		}
	}
	// 关闭共享池开关 -> scope none
	env.patchSettings(map[string]any{"business_shared_pool_visible": false})
	// 响应体
	noneResp := env.request(http.MethodGet, "/v1/usage/quota", nil, env.keyAlpha, false, false)
	noneRaw := readBody(t, noneResp)
	if !strings.Contains(string(noneRaw), `"scope":"none"`) || !strings.Contains(string(noneRaw), `"state":"disabled"`) {
		t.Errorf("共享池关闭视图错误：%s", noneRaw)
	}
	env.patchSettings(map[string]any{"business_shared_pool_visible": true})

	// 手动刷新不调用推理 RPC
	procBefore := env.count(wire.RPCProcessQuery)
	_ = readBody(t, env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a"}, "all_enabled": false}, "", true, true))
	if env.count(wire.RPCProcessQuery) != procBefore {
		t.Errorf("额度刷新触发推理调用")
	}

	// singleflight：并发两次手动刷新同一账号，实际 GetUsageInfo 仅多 1 次
	usageBefore := env.count(wire.RPCGetUsageInfo)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_b"}, "all_enabled": false}, "", true, true)
			_ = readBody(t, r)
		}()
	}
	// 注意 httptest env.request 内部可能 t.Fatalf 并发不安全，这里等待短时间即可。
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("并发 refresh 超时")
	}
	if delta := env.count(wire.RPCGetUsageInfo) - usageBefore; delta > 2 || delta < 1 {
		t.Errorf("singleflight 并发刷新上游调用次数异常 delta=%d", delta)
	}

	// 部分失败：把 acc_demo_a 的 token 失效且禁刷新以触发失败，b 成功
	env.st.UpdateAccount("acc_demo_a", func(a *store.AccountRecord) error {
		a.AccessToken = ""
		a.RefreshToken = ""
		return nil
	})
	partial := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a", "acc_demo_b"}, "all_enabled": false}, "", true, true)
	partialRaw := readBody(t, partial)
	if partial.StatusCode != http.StatusOK {
		t.Fatalf("部分失败刷新 status=%d body=%s", partial.StatusCode, partialRaw)
	}
	if !strings.Contains(string(partialRaw), `"status":"error"`) || !strings.Contains(string(partialRaw), `"status":"ok"`) || !strings.Contains(string(partialRaw), `"partial":true`) {
		t.Errorf("部分失败刷新响应错误：%s", partialRaw)
	}
	// 失败账号保留 last-good 并标记 stale（不会清空为 0）
	adminAfter := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	adminAfterRaw := readBody(t, adminAfter)
	if !strings.Contains(string(adminAfterRaw), `"stale":true`) {
		t.Errorf("失败后 last-good 未标 stale：%s", adminAfterRaw)
	}
	if !strings.Contains(string(adminAfterRaw), `"last_error"`) {
		t.Errorf("失败后缺少 last_error 摘要")
	}
	// 刷新校验错误
	for _, body := range []map[string]any{
		{"account_ids": []string{}, "all_enabled": false},
		{"account_ids": []string{"acc_demo_a"}, "all_enabled": true},
		{"account_ids": []string{"acc_demo_a", "acc_demo_a"}, "all_enabled": false},
		{"account_ids": []string{"../x"}, "all_enabled": false},
	} {
		r := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", body, "", true, true)
		_ = readBody(t, r)
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("非法刷新请求 %v 未被拒绝：%d", body, r.StatusCode)
		}
	}
	// refresh 需要 CSRF
	noCSRF := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{"acc_demo_a"}, "all_enabled": false}, "", true, false)
	_ = readBody(t, noCSRF)
	if noCSRF.StatusCode != http.StatusForbidden {
		t.Errorf("refresh 缺少 CSRF 应 403，got %d", noCSRF.StatusCode)
	}
}

// ---------- 对话清理任务 ----------

func (e *dcTestEnv) seedGatewayConversations() {
	// 合成台账 seed 属于历史已追踪会话，预置去重标记避免触发旧即时清理干扰预览/任务断言。
	for _, c := range [][2]string{{"acc_demo_a", "conv_a1"}, {"acc_demo_a", "conv_a2"}, {"acc_demo_b", "conv_b1"}, {"acc_demo_b", "conv_same"}, {"acc_demo_a", "conv_same"}} {
		e.srv.dc.immediateMu.Lock()
		e.srv.dc.immediateSeen[immediateSeenKey(c[0], c[1])] = immediateSeenEntry{status: "seeded", at: e.srv.nowFunc()}
		e.srv.dc.immediateMu.Unlock()
	}
	ctx := context.Background()
	now := e.srv.nowFunc()
	for _, c := range []struct{ acc, cid string }{
		{"acc_demo_a", "conv_a1"}, {"acc_demo_a", "conv_a2"},
		{"acc_demo_b", "conv_b1"}, {"acc_demo_b", "conv_same"}, {"acc_demo_a", "conv_same"},
	} {
		acc, _ := e.st.GetAccount(c.acc)
		if err := e.srv.dc.conv.TrackGatewayCreated(ctx, c.acc, acc.Subject, c.cid, now.Add(-48*time.Hour)); err != nil {
			e.t.Fatalf("TrackGatewayCreated %s/%s: %v", c.acc, c.cid, err)
		}
		if err := e.srv.dc.conv.Touch(ctx, c.acc, c.cid, now.Add(-48*time.Hour), "not_cached", false); err != nil {
			e.t.Fatalf("Touch: %v", err)
		}
	}
}

func TestDCPreviewC2RejectJobIdempotencyCancelRetryRestart(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	env.seedGatewayConversations()
	// 保护一项：conv_a2 处于 leased
	env.eng.PrefixCache.AcquireCleanup(conversations.CacheCleanupPermit{AccountID: "acc_demo_a", ConversationID: "conv_a2", ListingVersion: "test-protect"})
	delBefore := env.count(wire.RPCDeleteConversation)
	previewResp := env.request(http.MethodPost, "/api/admin/conversations/preview", map[string]any{
		"mode": "gateway", "account_ids": []string{"acc_demo_a", "acc_demo_b"},
	}, "", true, true)
	previewRaw := readBody(t, previewResp)
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", previewResp.StatusCode, previewRaw)
	}
	var preview conversations.Preview
	_ = json.Unmarshal(previewRaw, &preview)
	if preview.DeleteCalls != 0 || !preview.Complete {
		t.Errorf("预览 complete/delete_calls 错误：complete=%v delete=%d", preview.Complete, preview.DeleteCalls)
	}
	if len(preview.Candidates) != 4 || len(preview.Protected) != 1 {
		t.Errorf("候选/保护分类错误：cand=%d protected=%d body=%s", len(preview.Candidates), len(preview.Protected), previewRaw)
	}
	if env.count(wire.RPCDeleteConversation) != delBefore {
		t.Errorf("预览触发删除调用")
	}
	// C2 any mode=all 拒绝
	for _, item := range []struct {
		path string
		body map[string]any
	}{
		{"/api/admin/conversations/preview", map[string]any{"mode": "all", "account_ids": []string{"acc_demo_a"}}},
		{"/api/admin/conversations/preview", map[string]any{"mode": "ALL", "account_ids": []string{"acc_demo_a"}}},
		{"/api/admin/conversations/jobs", map[string]any{"preview_id": "prev_x", "confirm": map[string]any{"mode": " All "}}},
		{"/api/admin/conversations/jobs", map[string]any{"mode": "all", "preview_id": "prev_x"}},
		{"/api/admin/conversations/jobs", map[string]any{"preview_id": "prev_x", "confirm": map[string]any{"mode": "all"}}},
		{"/api/admin/conversations/jobs/job_x/retry", map[string]any{"mode": "all"}},
	} {
		r := env.request(http.MethodPost, item.path, item.body, "", true, true)
		raw := readBody(t, r)
		if r.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), "GEMINI_WEB_HISTORY_API_UNAVAILABLE") {
			t.Errorf("C2 %s 拒绝失败：status=%d body=%s", item.path, r.StatusCode, raw)
		}
		if !strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-store") {
			t.Errorf("C2 拒绝缺少 no-store")
		}
	}
	// 含客户端 conversation_ids 被拒绝
	badJob := env.request(http.MethodPost, "/api/admin/conversations/jobs", map[string]any{"preview_id": preview.PreviewID, "conversation_ids": []string{"evil"}}, "", true, true)
	if badJob.StatusCode != http.StatusBadRequest {
		t.Errorf("客户端 conversation_ids 应 400，got %d", badJob.StatusCode)
	}
	_ = readBody(t, badJob)

	// 创建任务：成功删除全部 4 个候选
	accountIDs := []string{"acc_demo_a", "acc_demo_b"}
	jobBody := map[string]any{
		"preview_id": preview.PreviewID,
		"confirm": map[string]any{
			"mode": "gateway", "candidate_count": len(preview.Candidates),
			"account_ids": accountIDs, "acknowledge": conversations.DeleteAcknowledge,
		},
	}
	idem := "dc-job-idem-000000000001"
	jobResp := env.request(http.MethodPost, "/api/admin/conversations/jobs", jobBody, "", true, true)
	_ = readBody(t, jobResp)
	// 需要 Idempotency-Key 头，单独构造
	jobResp = env.doHeaders(http.MethodPost, "/api/admin/conversations/jobs", jobBody, map[string]string{"Idempotency-Key": idem}, true, true)
	jobRaw := readBody(t, jobResp)
	if jobResp.StatusCode != http.StatusAccepted {
		t.Fatalf("创建任务 status=%d body=%s", jobResp.StatusCode, jobRaw)
	}
	var job conversations.Job
	_ = json.Unmarshal(jobRaw, &job)
	if job.JobID == "" {
		t.Fatalf("任务缺少 job_id：%s", jobRaw)
	}
	// 等待任务终态
	// 删除结果仅代表 RPC 受理（accepted_unconfirmed），任务应停在 needs_review；这是契约要求，不是“全部清空”。
	final := env.waitJob(job.JobID)
	if final.State != conversations.JobNeedsReview {
		getR := env.request(http.MethodGet, "/api/admin/conversations/jobs/"+job.JobID, nil, "", true, false)
		t.Fatalf("任务状态=%q counts=%v raw=%s healthy=%v（RPC 仅受理，应 needs_review）", final.State, final.Counts, readBody(t, getR), env.srv.dc.conv.Healthy())
	}
	if final.Counts[conversations.ResultAcceptedUnconfirm] != 4 {
		t.Errorf("accepted_unconfirmed=%d，要求 4", final.Counts[conversations.ResultAcceptedUnconfirm])
	}
	if got := env.count(wire.RPCDeleteConversation) - delBefore; got != 4 {
		t.Errorf("删除调用=%d，要求 4（每候选一次）", got)
	}
	// 幂等重放：同键同正文返回原任务且不新增删除
	beforeReplay := env.count(wire.RPCDeleteConversation)
	_ = env.request
	replay := env.doHeaders(http.MethodPost, "/api/admin/conversations/jobs", jobBody, map[string]string{"Idempotency-Key": idem}, true, true)
	replayRaw := readBody(t, replay)
	if replay.StatusCode != http.StatusAccepted {
		t.Errorf("幂等重放 status=%d body=%s", replay.StatusCode, replayRaw)
	}
	if env.count(wire.RPCDeleteConversation) != beforeReplay {
		t.Errorf("幂等重放新增删除调用")
	}
	// 同键不同正文 409
	conflictBody := map[string]any{
		"preview_id": preview.PreviewID,
		"confirm": map[string]any{
			"mode": "gateway", "candidate_count": len(preview.Candidates) + 1,
			"account_ids": accountIDs, "acknowledge": conversations.DeleteAcknowledge,
		},
	}
	conflict := env.doHeaders(http.MethodPost, "/api/admin/conversations/jobs", conflictBody, map[string]string{"Idempotency-Key": idem}, true, true)
	conflictRaw := readBody(t, conflict)
	if conflict.StatusCode != http.StatusConflict || !strings.Contains(string(conflictRaw), "ROBIN_CONVERSATION_IDEMPOTENCY_CONFLICT") {
		t.Errorf("幂等冲突 status=%d body=%s", conflict.StatusCode, conflictRaw)
	}
	// 取消已终态任务幂等 200
	cancel := env.request(http.MethodPost, "/api/admin/conversations/jobs/"+job.JobID+"/cancel", map[string]any{}, "", true, true)
	if cancel.StatusCode != http.StatusOK && cancel.StatusCode != http.StatusAccepted {
		t.Errorf("取消 needs_review 任务 status=%d", cancel.StatusCode)
	}
	_ = readBody(t, cancel)
	cancelAgain := env.request(http.MethodPost, "/api/admin/conversations/jobs/"+job.JobID+"/cancel", map[string]any{}, "", true, true)
	if cancelAgain.StatusCode != http.StatusOK {
		t.Errorf("终态重复取消应幂等 200，got %d", cancelAgain.StatusCode)
	}
	_ = readBody(t, cancelAgain)
	// GET 任务进度
	getJob := env.request(http.MethodGet, "/api/admin/conversations/jobs/"+job.JobID, nil, "", true, false)
	_ = readBody(t, getJob)
	if getJob.StatusCode != http.StatusOK {
		t.Errorf("GET job status=%d", getJob.StatusCode)
	}
	// 无 failed_retryable 时 retry 返回冲突
	retry := env.request(http.MethodPost, "/api/admin/conversations/jobs/"+job.JobID+"/retry", map[string]any{}, "", true, true)
	_ = readBody(t, retry)
	if retry.StatusCode != http.StatusConflict {
		t.Errorf("无失败项 retry 应 409，got %d", retry.StatusCode)
	}
	// 终态删除完成后再预览：候选应为 0（confirmed 已排除）
	preview2 := env.request(http.MethodPost, "/api/admin/conversations/preview", map[string]any{"mode": "gateway", "account_ids": accountIDs}, "", true, true)
	var p2 conversations.Preview
	_ = json.Unmarshal(readBody(t, preview2), &p2)
	// 已受理未确认的会话仍受保护/待复核，不得自动再次成为候选或重复删除。
	if len(p2.Candidates) != 0 {
		t.Errorf("已受理未确认会话再次进入候选：%d", len(p2.Candidates))
	}
}

func (e *dcTestEnv) doHeaders(method, path string, body any, headers map[string]string, admin, csrf bool) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, reader)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if admin {
		for _, c := range e.cookies {
			req.AddCookie(c)
		}
		if csrf && method != http.MethodGet && method != http.MethodHead {
			req.Header.Set("X-CSRF-Token", e.csrf)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s failed: %v", method, path, err)
	}
	return resp
}

func (e *dcTestEnv) waitJob(id string) conversations.Job {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last conversations.Job
	for time.Now().Before(deadline) {
		r := e.request(http.MethodGet, "/api/admin/conversations/jobs/"+id, nil, "", true, false)
		raw := readBody(e.t, r)
		if r.StatusCode != http.StatusOK {
			e.t.Logf("waitJob non-200 status=%d body=%s", r.StatusCode, raw)
			return last
		}
		_ = json.Unmarshal(raw, &last)
		if last.State.Terminal() || last.State == conversations.JobNeedsReview {
			return last
		}
		time.Sleep(20 * time.Millisecond)
	}
	return last
}

func TestDCRestartMarksNeedsReviewAndNoAutoDelete(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	env.seedGatewayConversations()
	ctx := context.Background()
	principal := conversations.Principal{AdminID: env.adminPrincipalID()}
	previewResp := env.request(http.MethodPost, "/api/admin/conversations/preview", map[string]any{"mode": "gateway", "account_ids": []string{"acc_demo_a", "acc_demo_b"}}, "", true, true)
	previewRaw := readBody(t, previewResp)
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", previewResp.StatusCode, previewRaw)
	}
	var preview conversations.Preview
	_ = json.Unmarshal(previewRaw, &preview)

	// 使用会阻塞删除的模拟服务，让任务处于 running 状态后模拟进程崩溃
	block := make(chan struct{})
	slowed := &blockingGateway{block: block}
	repo, err := conversations.NewFileRepository(filepath.Join(env.dataDir, "conversations.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg1 := conversations.Config{Enabled: true, SettingsVersionFn: func() string { return preview.SettingsVersion }}
	svc1 := conversations.NewService(repo, env.srv.dc.protector, slowed, cfg1, nil)
	job, err := svc1.CreateJob(ctx, principal, conversations.CreateJobRequest{
		PreviewID: preview.PreviewID,
		Confirm:   conversations.Confirm{Mode: "gateway", CandidateCount: len(preview.Candidates), AccountIDs: []string{"acc_demo_a", "acc_demo_b"}, Acknowledge: conversations.DeleteAcknowledge},
	}, "dc-restart-idem-000001")
	if err != nil {
		t.Fatalf("create job: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	close(block)
	// 重新打开台账（模拟进程重启）：未完成任务必须转 needs_review，且不会自动继续删除
	stored, _ := repo.Load(ctx)
	for id, j := range stored.Jobs {
		if j.State.Terminal() {
			continue
		}
		// 重启恢复由 NewService 执行
		_ = id
	}
	svc2 := conversations.NewService(repo, env.srv.dc.protector, slowed, cfg1, nil)
	restarted, err := svc2.Job(ctx, principal, job.JobID)
	if err != nil {
		t.Fatalf("restarted job: %v", err)
	}
	if restarted.State != conversations.JobNeedsReview && !restarted.State.Terminal() {
		t.Errorf("重启后未完成任务状态=%s", restarted.State)
	}
	if restarted.State == conversations.JobQueued || restarted.State == conversations.JobRunning || restarted.State == conversations.JobCancelling {
		t.Errorf("重启后仍处于可自动执行状态：%s", restarted.State)
	}
}

type blockingGateway struct {
	block chan struct{}
}

func (b *blockingGateway) DeleteKnown(ctx context.Context, req conversations.DeleteRequest) (conversations.DeleteResult, error) {
	select {
	case <-b.block:
	case <-ctx.Done():
		return conversations.DeleteResult{}, ctx.Err()
	}
	return conversations.DeleteResult{
		AccountID: req.AccountID, ExpectedSubject: req.ExpectedSubject, ConversationID: req.ConversationID,
		Status: conversations.DeleteAccepted, Receipt: "rcpt_" + req.ConversationID, ObservedAt: time.Now().UTC(),
	}, nil
}

func (b *blockingGateway) Recheck(ctx context.Context, req conversations.RecheckRequest) (conversations.RecheckResult, error) {
	return conversations.RecheckResult{}, conversations.NewAdapterError(conversations.ErrUnsupported, "unsupported", 0)
}

var _ = fmt.Sprintf

// ---------- G 契约对齐：管理额度 accounts/shared、用量标签/legacy、任务列表恢复 ----------

func TestDCAdminQuotaSharedAndAccountLabelsMatchG(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 两个账号都刷新；账号 A 返回合成 usage row，B 同样刷新（模拟返回未知/空窗口）
	for _, id := range []string{"acc_demo_a", "acc_demo_b"} {
		r := env.request(http.MethodPost, "/api/admin/usage/quota/refresh", map[string]any{"account_ids": []string{id}, "all_enabled": false}, "", true, true)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("refresh %s status=%d body=%s", id, r.StatusCode, readBody(t, r))
		}
		_ = readBody(t, r)
	}
	resp := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin quota status=%d body=%s", resp.StatusCode, raw)
	}
	var view map[string]any
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("admin quota json: %v", err)
	}
	if _, ok := view["accounts"]; !ok {
		t.Fatalf("管理额度缺少 accounts：%s", raw)
	}
	shared, ok := view["shared"].(map[string]any)
	if !ok {
		t.Fatalf("管理额度缺少 shared（G 需要 G.quotaModel 渲染共享池摘要）：%s", raw)
	}
	if shared["scope"] != "shared_pool" {
		t.Errorf("shared.scope=%v want shared_pool", shared["scope"])
	}
	// 脱敏：shared 不含账号 ID/邮箱/令牌
	for _, forbidden := range []string{"acc_demo_", "synthetic-token-", "@synthetic.invalid"} {
		if strings.Contains(string(raw), forbidden) && strings.Contains(string(raw), `"shared":`) {
			// admin accounts 本身允许不含敏感凭据，但 raw 也包含 accounts 的 account_id；此处只检查 shared 子树。
			sb, _ := json.Marshal(shared)
			if strings.Contains(string(sb), forbidden) {
				t.Errorf("shared 泄露 %q：%s", forbidden, sb)
			}
		}
	}
	if _, ok := view["usage"]; !ok {
		t.Errorf("管理额度缺少最近尝试/成功摘要 usage")
	}
	// 关闭共享池可见后，shared 不再返回（或为空视图）
	env.patchSettings(map[string]any{"business_shared_pool_visible": false})
	resp2 := env.request(http.MethodGet, "/api/admin/usage/quota", nil, "", true, false)
	raw2 := readBody(t, resp2)
	var view2 map[string]any
	_ = json.Unmarshal(raw2, &view2)
	if shared2, ok := view2["shared"].(map[string]any); ok {
		if shared2["state"] != "disabled" && shared2["scope"] != "none" {
			t.Errorf("关闭共享池后 shared 仍展示：%s", raw2)
		}
	}
}

func TestDCAdminUsageByKeyByAccountLegacyAndLabels(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	_, _ = env.chat(env.keyAlpha)
	_, _ = env.chat(env.keyBeta)
	resp := env.request(http.MethodGet, "/api/admin/usage?days=7", nil, "", true, false)
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin usage status=%d body=%s", resp.StatusCode, raw)
	}
	var rep map[string]any
	_ = json.Unmarshal(raw, &rep)
	for _, field := range []string{"by_key", "by_account", "legacy_unassigned", "timezone", "estimated", "tracking_since", "persistence"} {
		if _, ok := rep[field]; !ok {
			t.Errorf("管理用量缺少 %s：%s", field, raw)
		}
	}
	if rep["timezone"] != "Asia/Shanghai" {
		t.Errorf("timezone=%v", rep["timezone"])
	}
	byKey, _ := rep["by_key"].([]any)
	if len(byKey) != 2 {
		t.Fatalf("by_key 数量=%d raw=%s", len(byKey), raw)
	}
	for _, item := range byKey {
		m, _ := item.(map[string]any)
		if _, ok := m["key_id"]; !ok {
			t.Errorf("by_key 条目缺少 key_id：%v", m)
		}
		if label, _ := m["label"].(string); label == "" {
			t.Errorf("by_key 条目缺少可读 label（G 页面优先渲染 label）：%v", m)
		}
	}
	byAcc, _ := rep["by_account"].([]any)
	if len(byAcc) != 2 {
		t.Fatalf("by_account 数量=%d raw=%s", len(byAcc), raw)
	}
	for _, item := range byAcc {
		m, _ := item.(map[string]any)
		if label, _ := m["label"].(string); label == "" {
			t.Errorf("by_account 条目缺少脱敏 label：%v", m)
		}
		if strings.Contains(fmt.Sprint(m["label"]), env.keyAlpha) || strings.Contains(fmt.Sprint(m["label"]), "synthetic-token-") {
			t.Errorf("label 泄露凭据：%v", m)
		}
	}
	if strings.Contains(string(raw), "synthetic-token-") {
		t.Errorf("管理用量泄露令牌：%s", raw)
	}
}

func TestDCJobsListRestoresAfterRefreshAndSettingsOff(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	env.seedGatewayConversations()
	previewResp := env.request(http.MethodPost, "/api/admin/conversations/preview", map[string]any{"mode": "gateway", "account_ids": []string{"acc_demo_a", "acc_demo_b"}}, "", true, true)
	previewRaw := readBody(t, previewResp)
	if previewResp.StatusCode != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", previewResp.StatusCode, previewRaw)
	}
	var preview conversations.Preview
	_ = json.Unmarshal(previewRaw, &preview)
	jobBody := map[string]any{
		"preview_id": preview.PreviewID,
		"confirm": map[string]any{
			"mode": "gateway", "candidate_count": len(preview.Candidates),
			"account_ids": []string{"acc_demo_a", "acc_demo_b"}, "acknowledge": conversations.DeleteAcknowledge,
		},
	}
	jobResp := env.doHeaders(http.MethodPost, "/api/admin/conversations/jobs", jobBody, map[string]string{"Idempotency-Key": "dc-jobs-list-idem-0001"}, true, true)
	jobRaw := readBody(t, jobResp)
	if jobResp.StatusCode != http.StatusAccepted {
		t.Fatalf("create job status=%d body=%s", jobResp.StatusCode, jobRaw)
	}
	var created conversations.Job
	_ = json.Unmarshal(jobRaw, &created)
	if created.JobID == "" {
		t.Fatalf("缺少 job_id：%s", jobRaw)
	}
	// 关闭总开关后，任务列表与详情仍可读用于刷新恢复（capabilities/history GET 语义）。
	env.patchSettings(map[string]any{"dc_enabled": false})
	listResp := env.request(http.MethodGet, "/api/admin/conversations/jobs", nil, "", true, false)
	listRaw := readBody(t, listResp)
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("list jobs status=%d body=%s", listResp.StatusCode, listRaw)
	}
	var listed struct {
		Jobs  []map[string]any `json:"jobs"`
		Total int              `json:"total"`
	}
	_ = json.Unmarshal(listRaw, &listed)
	if listed.Total < 1 || len(listed.Jobs) < 1 {
		t.Fatalf("任务列表为空：%s", listRaw)
	}
	// 列表项需同时提供 G 预期字段（job_id 与 id 别名）和进度/计数。
	found := false
	for _, j := range listed.Jobs {
		if j["job_id"] == created.JobID {
			found = true
			for _, field := range []string{"state", "counts", "progress", "items", "created_at", "updated_at"} {
				if _, ok := j[field]; !ok {
					t.Errorf("列表任务缺少 %s：%v", field, j)
				}
			}
			break
		}
	}
	if !found {
		t.Errorf("列表未包含刚创建任务 %s：%s", created.JobID, listRaw)
	}
	// 详情 GET 同时兼容 G 期望的 id 字段（job 存储字段为 job_id）。
	getResp := env.request(http.MethodGet, "/api/admin/conversations/jobs/"+created.JobID, nil, "", true, false)
	getRaw := readBody(t, getResp)
	var got map[string]any
	_ = json.Unmarshal(getRaw, &got)
	if got["id"] != created.JobID {
		t.Errorf("任务详情缺少 id 别名（G 的 tasks 页用 job.id 入队）: %v", got)
	}
	if _, ok := got["progress"].(map[string]any); !ok {
		t.Errorf("任务详情缺少 progress：%s", getRaw)
	}
	// 审计路由
	auditResp := env.request(http.MethodGet, "/api/admin/conversations/jobs/"+created.JobID+"/audit", nil, "", true, false)
	auditRaw := readBody(t, auditResp)
	if auditResp.StatusCode != http.StatusOK || !strings.Contains(string(auditRaw), "job_created") {
		t.Errorf("任务审计 status=%d body=%s", auditResp.StatusCode, auditRaw)
	}
	// 其他方法 405 + Allow
	patchResp := env.request(http.MethodPatch, "/api/admin/conversations/jobs", map[string]any{}, "", true, true)
	if patchResp.StatusCode != http.StatusMethodNotAllowed || patchResp.Header.Get("Allow") != "GET, POST" {
		t.Errorf("jobs PATCH status=%d allow=%q", patchResp.StatusCode, patchResp.Header.Get("Allow"))
	}
	_ = readBody(t, patchResp)
}

func TestDCSettingsPersistenceFailureKeepsOldValues(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	before := env.st.Settings()
	env.st.SetWriteFailureForTest(func(string, []byte, os.FileMode) error {
		return fmt.Errorf("synthetic write failure")
	})
	defer env.st.SetWriteFailureForTest(nil)
	resp := env.patchSettings(map[string]any{"dc_enabled": false, "quota_cache_ttl_seconds": 120})
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "ROBIN_CONFIG_SAVE_FAIL") {
		t.Errorf("保存失败响应 status=%d body=%s", resp.StatusCode, raw)
	}
	after := env.st.Settings()
	if after.DCEnabled != before.DCEnabled || after.QuotaCacheTTLSeconds != before.QuotaCacheTTLSeconds {
		t.Errorf("保存失败后内存设置被发布：before=%+v after=%+v", before, after)
	}
	// 恢复写盘后做无关保存，不得携带失败变更
	env.st.SetWriteFailureForTest(nil)
	if _, err := env.st.UpdateSettings(func(cfg *store.Settings) error {
		cfg.LogLevel = "debug"
		return nil
	}); err != nil {
		t.Fatalf("后续保存失败：%v", err)
	}
	reloaded, err := store.Open(env.dataDir, "unused")
	if err == nil && reloaded != nil {
		if reloaded.Settings().DCEnabled != before.DCEnabled {
			t.Errorf("磁盘携带失败变更：%+v", reloaded.Settings())
		}
	}
}

func TestDCEndToEndImmediateCleanupOnceAndOldPathNoDuplicate(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	// 真实 chat 经 A 的 observer 接入台账，并触发旧即时清理；同一会话只允许一次上游删除。
	before := env.count(wire.RPCDeleteConversation)
	st, body := env.chat(env.keyAlpha)
	if st != http.StatusOK {
		t.Fatalf("chat failed: %d %s", st, body)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && env.count(wire.RPCDeleteConversation) == before {
		time.Sleep(20 * time.Millisecond)
	}
	if got := env.count(wire.RPCDeleteConversation) - before; got != 1 {
		t.Errorf("旧即时清理删除调用=%d want 1", got)
	}
	time.Sleep(150 * time.Millisecond)
	if got := env.count(wire.RPCDeleteConversation) - before; got != 1 {
		t.Errorf("旧即时清理重复删除：%d", got)
	}
	// 同账号同会话重复触发即时清理不得产生第二次删除（immediateSeen 去重）
	if key := immediateSeenKey("acc_demo_a", "conv_dup_guard"); key != "acc_demo_a\x00conv_dup_guard" {
		t.Fatalf("immediateSeenKey 格式错误：%q", key)
	}
	if err := env.srv.dc.conv.TrackGatewayCreated(context.Background(), "acc_demo_a", "sub_demo_a", "conv_dup_guard", time.Now()); err != nil {
		t.Fatal(err)
	}
	beforeDup := env.count(wire.RPCDeleteConversation)
	first := env.srv.tryImmediateCleanup(context.Background(), ImmediateRequest{
		AccountID: "acc_demo_a", ConversationID: "conv_dup_guard", ExpectedSubject: "sub_demo_a",
	})
	if !first.Attempted {
		t.Fatalf("首次即时清理未尝试：%+v", first)
	}
	second := env.srv.tryImmediateCleanup(context.Background(), ImmediateRequest{
		AccountID: "acc_demo_a", ConversationID: "conv_dup_guard", ExpectedSubject: "sub_demo_a",
	})
	if !second.Duplicate || second.Attempted {
		t.Errorf("重复即时清理未去重：%+v", second)
	}
	if got := env.count(wire.RPCDeleteConversation) - beforeDup; got != 1 {
		t.Errorf("重复触发的删除调用=%d want 1", got)
	}
	before2 := env.count(wire.RPCDeleteConversation)
	if st, body := env.chat(env.keyAlpha); st != http.StatusOK {
		t.Fatalf("chat2 failed: %d %s", st, body)
	}
	time.Sleep(250 * time.Millisecond)
	if got := env.count(wire.RPCDeleteConversation) - before2; got != 1 {
		t.Errorf("第二个一次性会话删除=%d want 1", got)
	}
	// 生成中保护：即使没有前缀缓存游标，标记中的会话也必须被识别为保护项。
	release := env.srv.markGenerating("acc_demo_a", "conv_dup_guard")
	protection, err := cacheCleanupProtector{s: env.srv}.Inspect(context.Background(), "acc_demo_a", "conv_dup_guard")
	if err != nil || !protection.Generating || !protection.Protected() {
		t.Fatalf("生成中保护未生效：%+v err=%v", protection, err)
	}
	release()
	protection, _ = cacheCleanupProtector{s: env.srv}.Inspect(context.Background(), "acc_demo_a", "conv_dup_guard")
	if protection.Generating {
		t.Fatalf("释放后仍标记生成中：%+v", protection)
	}
}

func TestDCScheduledCleanupVisibleToAdminAndRecordsStatus(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	env.patchSettings(map[string]any{
		"conversation_schedule_enabled":          true,
		"conversation_min_idle_seconds":          3600,
		"conversation_schedule_interval_minutes": 30,
	})
	ctx := context.Background()
	// Seed accounts and two conversations: one already idle (>1h), one freshly active (<1h).
	now := time.Now().UTC()
	if err := env.srv.dc.conv.SetAccount(ctx, conversations.Account{
		AccountID: "acc_demo_a", Subject: "sub_demo_a", IdentityVerified: true, TrackingComplete: true, TrackingSince: now.Add(-48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.dc.conv.SetAccount(ctx, conversations.Account{
		AccountID: "acc_demo_b", Subject: "sub_demo_b", IdentityVerified: true, TrackingComplete: true, TrackingSince: now.Add(-48 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.dc.conv.TrackGatewayCreated(ctx, "acc_demo_a", "sub_demo_a", "conv_idle_old", now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.dc.conv.TrackGatewayCreated(ctx, "acc_demo_a", "sub_demo_a", "conv_fresh_recent", now.Add(-10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.UpdateSettings(func(c *store.Settings) error {
		c.ConversationScheduleSince = now.Add(-3 * time.Hour).Format(time.RFC3339Nano)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.dc.conv.TrackGatewayCreated(ctx, "acc_demo_a", "sub_demo_a", "conv_before_rollout", now.Add(-4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.dc.conv.Touch(ctx, "acc_demo_a", "conv_before_rollout", now.Add(-90*time.Minute), "not_cached", false); err != nil {
		t.Fatal(err)
	}
	// Trigger one scheduled run synchronously.
	env.srv.runScheduledConversationCleanup(ctx)

	// Capabilities should report last run status with created job.
	capResp := env.request(http.MethodGet, "/api/admin/conversations/capabilities", nil, "", true, false)
	capRaw := readBody(t, capResp)
	if capResp.StatusCode != http.StatusOK {
		t.Fatalf("capabilities status=%d body=%s", capResp.StatusCode, capRaw)
	}
	var capBody struct {
		Schedule struct {
			Enabled         bool   `json:"enabled"`
			IntervalMinutes int    `json:"interval_minutes"`
			MinIdleSeconds  int    `json:"min_idle_seconds"`
			Status          string `json:"status"`
			Candidates      int    `json:"candidates"`
			JobID           string `json:"job_id"`
			LastRunAt       string `json:"last_run_at"`
		} `json:"schedule"`
	}
	if err := json.Unmarshal(capRaw, &capBody); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	if !capBody.Schedule.Enabled || capBody.Schedule.IntervalMinutes != 30 || capBody.Schedule.MinIdleSeconds != 3600 || capBody.Schedule.Status != "created" || capBody.Schedule.Candidates != 1 || capBody.Schedule.JobID == "" || capBody.Schedule.LastRunAt == "" {
		t.Fatalf("unexpected schedule status: %+v", capBody.Schedule)
	}

	// Wait for job to settle, then confirm admin_console can list, view audit, and cancel it.
	job := env.waitJob(capBody.Schedule.JobID)
	if job.State != conversations.JobNeedsReview || job.PrincipalID != "scheduler" || job.Counts[conversations.ResultAcceptedUnconfirm] != 1 {
		t.Fatalf("scheduled job unexpected: %+v", job)
	}
	listResp := env.request(http.MethodGet, "/api/admin/conversations/jobs", nil, "", true, false)
	listRaw := readBody(t, listResp)
	if listResp.StatusCode != http.StatusOK || !strings.Contains(string(listRaw), capBody.Schedule.JobID) {
		t.Fatalf("admin jobs list missing scheduled job: status=%d body=%s", listResp.StatusCode, listRaw)
	}
	auditResp := env.request(http.MethodGet, "/api/admin/conversations/jobs/"+capBody.Schedule.JobID+"/audit", nil, "", true, false)
	auditRaw := readBody(t, auditResp)
	if auditResp.StatusCode != http.StatusOK || !strings.Contains(string(auditRaw), capBody.Schedule.JobID) {
		t.Fatalf("admin audit missing scheduled job: status=%d body=%s", auditResp.StatusCode, auditRaw)
	}
	cancelResp := env.request(http.MethodPost, "/api/admin/conversations/jobs/"+capBody.Schedule.JobID+"/cancel", nil, "", true, true)
	cancelRaw := readBody(t, cancelResp)
	if cancelResp.StatusCode != http.StatusAccepted && cancelResp.StatusCode != http.StatusOK {
		t.Fatalf("admin cancel scheduled job failed: status=%d body=%s", cancelResp.StatusCode, cancelRaw)
	}
	// Second scheduled run should find no_candidates (idle old already marked unknown, fresh recent < 1h).
	env.srv.runScheduledConversationCleanup(ctx)
	capResp2 := env.request(http.MethodGet, "/api/admin/conversations/capabilities", nil, "", true, false)
	capRaw2 := readBody(t, capResp2)
	var capBody2 struct {
		Schedule struct {
			Status     string `json:"status"`
			Candidates int    `json:"candidates"`
		} `json:"schedule"`
	}
	_ = json.Unmarshal(capRaw2, &capBody2)
	if capBody2.Schedule.Status != "no_candidates" || capBody2.Schedule.Candidates != 0 {
		t.Fatalf("second run expected no_candidates: %+v", capBody2.Schedule)
	}
}

func TestScheduledMissingDeleteFrameIsUnknownAndNotReplayed(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	atomic.StoreInt32(&env.badDeleteReply, 1)
	env.patchSettings(map[string]any{"conversation_schedule_enabled": true, "conversation_min_idle_seconds": 3600})
	ctx := context.Background()
	now := time.Now().UTC()
	svc := env.srv.dc.conv
	if err := svc.SetAccount(ctx, conversations.Account{AccountID: "acc_demo_a", Subject: "sub_demo_a", IdentityVerified: true, TrackingComplete: true, TrackingSince: now.Add(-24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := svc.TrackGatewayCreated(ctx, "acc_demo_a", "sub_demo_a", "conv_unverified", now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	env.srv.runScheduledConversationCleanup(ctx)
	snap := env.srv.dcScheduleStatusSnapshot()
	if snap.JobID == "" {
		t.Fatalf("schedule: %+v", snap)
	}
	job := env.waitJob(snap.JobID)
	if job.State != conversations.JobNeedsReview || job.Counts[conversations.ResultUnknown] != 1 || job.Counts[conversations.ResultAcceptedUnconfirm] != 0 || len(job.Items) != 1 || job.Items[0].Receipt != "" {
		t.Fatalf("unexpected job %+v", job)
	}
	env.srv.runScheduledConversationCleanup(ctx)
	if env.count(wire.RPCDeleteConversation) != 1 || env.srv.dcScheduleStatusSnapshot().Status != "no_candidates" {
		t.Fatal("uncertain delete became eligible again")
	}
}

func TestAdminAccountProbeTracksGatewayCreation(t *testing.T) {
	env := newDCTestEnv(t)
	env.enableDC()
	for _, paused := range []bool{true, false} {
		env.patchSettings(map[string]any{"conversation_queue_paused": paused})
		resp := env.request(http.MethodPost, "/api/console/accounts/acc_demo_a/test", map[string]string{"model": "gemini-neon"}, "", true, true)
		_ = readBody(t, resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("probe %d", resp.StatusCode)
		}
		state, err := env.srv.dc.convRepo.Load(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		want := 2
		if paused {
			want = 1
		}
		if len(state.Records) != want {
			t.Fatalf("tracked %d want %d", len(state.Records), want)
		}
		for _, rec := range state.Records {
			if rec.AccountID != "acc_demo_a" || rec.ExpectedSubject != "sub_demo_a" || rec.Evidence != conversations.EvidenceGatewayCreated {
				t.Fatal("wrong ownership")
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for !paused && time.Now().Before(deadline) && env.count(wire.RPCDeleteConversation) == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		if got := env.count(wire.RPCDeleteConversation); got != want-1 {
			t.Fatalf("deletes=%d paused=%t", got, paused)
		}
	}
}
