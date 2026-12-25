package gateway

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

func TestParallelToolCallsDisabledRetriesOnceAndFails502(t *testing.T) {
	var attempts atomic.Int32
	var alwaysTwo atomic.Bool

	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		twoCalls := "```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\n```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"b.go\"}}\n```\n"
		oneCall := "```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\n"
		if alwaysTwo.Load() || n == 1 {
			_, _ = w.Write(buildTestRobinFrame("conv-par", twoCalls))
			return
		}
		_, _ = w.Write(buildTestRobinFrame("conv-par-ok", oneCall))
	})

	doPost := func(path, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// 1. OpenAI parallel_tool_calls=false：首轮多吐 2 个调用 -> 自动纠偏重试 1 次 -> 第 2 轮单调用成功
	chatReq := `{"model":"gemini-neon","stream":false,"parallel_tool_calls":false,"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}}],"messages":[{"role":"user","content":"读文件"}]}`
	code, body := doPost("/v1/chat/completions", chatReq)
	if code != http.StatusOK || attempts.Load() != 2 || !strings.Contains(body, `"read_file"`) {
		t.Fatalf("expected recovery success on attempt 2, got code=%d attempts=%d body=%s", code, attempts.Load(), body)
	}

	// 2. 重试后仍返回多调用 -> 返回 502 ROBIN_PARALLEL_TOOL_CALLS_DISABLED
	attempts.Store(0)
	alwaysTwo.Store(true)
	code, body = doPost("/v1/chat/completions", chatReq)
	if code != http.StatusBadGateway || !strings.Contains(body, "ROBIN_PARALLEL_TOOL_CALLS_DISABLED") || attempts.Load() != 2 {
		t.Fatalf("expected 502 ROBIN_PARALLEL_TOOL_CALLS_DISABLED after 1 retry, got code=%d attempts=%d body=%s", code, attempts.Load(), body)
	}

	// 3. Anthropic disable_parallel_tool_use=true 同样强约束
	attempts.Store(0)
	anthReq := `{"model":"gemini-neon","max_tokens":512,"tool_choice":{"type":"auto","disable_parallel_tool_use":true},"tools":[{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}],"messages":[{"role":"user","content":"读文件"}]}`
	code, body = doPost("/v1/messages", anthReq)
	if code != http.StatusBadGateway || !strings.Contains(body, "ROBIN_PARALLEL_TOOL_CALLS_DISABLED") || attempts.Load() != 2 {
		t.Fatalf("expected Anthropic 502 ROBIN_PARALLEL_TOOL_CALLS_DISABLED, got code=%d attempts=%d body=%s", code, attempts.Load(), body)
	}
}

func TestInlineTextAttachmentsAcrossOpenAIResponsesAndAnthropic(t *testing.T) {
	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		if r.URL.Path == wire.RPCProcessQuery {
			_, _ = w.Write(buildTestRobinFrame("conv-doc", "OK"))
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	doPost := func(path, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	b64Text := base64.StdEncoding.EncodeToString([]byte("hello attachment\nline 2"))

	// 1. OpenAI user input_file (text/plain) -> 200
	code, body := doPost("/v1/chat/completions", `{"model":"gemini-neon","messages":[{"role":"user","content":[{"type":"text","text":"看看"},{"type":"input_file","file_data":"data:text/plain;base64,`+b64Text+`"}]}]}`)
	if code != http.StatusOK {
		t.Fatalf("OpenAI inline text/plain failed: %d %s", code, body)
	}

	// 2. OpenAI 二进制 MIME / 外部文件引用 -> 400
	code, body = doPost("/v1/chat/completions", `{"model":"gemini-neon","messages":[{"role":"user","content":[{"type":"input_file","file_data":"data:application/pdf;base64,`+b64Text+`"}]}]}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "ROBIN_TOOL_OUTPUT_INVALID") {
		t.Fatalf("expected 400 rejecting binary PDF attachment, got %d %s", code, body)
	}

	// 3. 超过 256 KiB -> 413 ROBIN_TOOL_FILE_OVERFLOW
	bigB64 := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", maxToolTextBytes+16)))
	code, body = doPost("/v1/chat/completions", `{"model":"gemini-neon","messages":[{"role":"user","content":[{"type":"input_file","file_data":"data:text/plain;base64,`+bigB64+`"}]}]}`)
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(body, "ROBIN_TOOL_FILE_OVERFLOW") {
		t.Fatalf("expected 413 ROBIN_TOOL_FILE_OVERFLOW, got %d %s", code, body)
	}

	// 4. Anthropic document (inline text + base64) -> 200; binary PDF -> 400
	code, body = doPost("/v1/messages", `{"model":"gemini-neon","max_tokens":128,"messages":[{"role":"user","content":[{"type":"document","title":"notes.md","source":{"type":"text","media_type":"text/markdown","data":"# Hello"}},{"type":"document","source":{"type":"base64","media_type":"application/json","data":"`+base64.StdEncoding.EncodeToString([]byte(`{"ok":true}`))+`"}}]}]}`)
	if code != http.StatusOK {
		t.Fatalf("Anthropic inline document failed: %d %s", code, body)
	}
	code, body = doPost("/v1/messages", `{"model":"gemini-neon","max_tokens":128,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"`+b64Text+`"}}]}]}`)
	if code != http.StatusBadRequest || !strings.Contains(body, "ROBIN_TOOL_OUTPUT_INVALID") {
		t.Fatalf("expected Anthropic 400 on binary PDF document, got %d %s", code, body)
	}
}

func TestResponsesCustomToolsNamespaceAndCompressedHistory(t *testing.T) {
	var turn atomic.Int32
	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusOK)
			return
		}
		if turn.Add(1) == 1 {
			reply := "```tool_call\n{\"name\":\"fs__apply_patch\",\"arguments\":{\"input\":\"*** Begin Patch\\n+ok\"}}\n```\n"
			_, _ = w.Write(buildTestRobinFrame("conv-ns-1", reply))
			return
		}
		_, _ = w.Write(buildTestRobinFrame("conv-ns-2", "patch applied cleanly"))
	})

	doPost := func(body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/responses", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/responses: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// Turn 1: namespace + custom tool + store:true -> returns custom_tool_call with namespace & input, stores compressed history
	turn1Req := `{
		"model": "gemini-neon",
		"stream": false,
		"store": true,
		"input": "apply a patch",
		"tools": [{
			"type": "namespace",
			"name": "fs",
			"tools": [{
				"type": "custom",
				"name": "apply_patch",
				"description": "Apply unified patch",
				"format": {"type": "text"}
			}]
		}]
	}`
	code, body := doPost(turn1Req)
	if code != http.StatusOK {
		t.Fatalf("turn 1 failed: %d %s", code, body)
	}
	var out1 struct {
		ID     string           `json:"id"`
		Store  bool             `json:"store"`
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal([]byte(body), &out1); err != nil {
		t.Fatalf("unmarshal turn 1: %v", err)
	}
	if !out1.Store || out1.ID == "" || len(out1.Output) != 1 {
		t.Fatalf("unexpected turn 1 payload: %+v", out1)
	}
	item := out1.Output[0]
	if item["type"] != "custom_tool_call" || item["name"] != "apply_patch" || item["namespace"] != "fs" || !strings.Contains(item["input"].(string), "*** Begin Patch") {
		t.Fatalf("unexpected custom namespaced tool item: %+v", item)
	}
	callID, _ := item["call_id"].(string)

	// Turn 2: continue via previous_response_id + custom_tool_call_output
	turn2Req := `{
		"model": "gemini-neon",
		"stream": false,
		"previous_response_id": "` + out1.ID + `",
		"input": [{"type":"custom_tool_call_output","call_id":"` + callID + `","output":"patched"}]
	}`
	code, body = doPost(turn2Req)
	if code != http.StatusOK || !strings.Contains(body, "patch applied cleanly") {
		t.Fatalf("turn 2 via previous_response_id failed: %d %s", code, body)
	}

	// Unknown previous_response_id -> 404
	code, body = doPost(`{"model":"gemini-neon","previous_response_id":"resp_missing","input":"hi"}`)
	if code != http.StatusNotFound || !strings.Contains(body, "previous_response_not_found") {
		t.Fatalf("expected 404 previous_response_not_found, got %d %s", code, body)
	}
}

func TestAnthropicStreamClosesOpenTextBlockBeforeError(t *testing.T) {
	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(buildTestRobinFrame("conv-anth-err", "partial prose"))
		if flusher != nil {
			flusher.Flush()
		}
		w.Header().Set("Grpc-Status", "13")
	})

	req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/messages", strings.NewReader(`{"model":"gemini-neon","stream":true,"max_tokens":256,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/messages: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	sse := string(raw)
	stopIdx := strings.Index(sse, "event: content_block_stop")
	errIdx := strings.Index(sse, "event: error")
	if stopIdx < 0 || errIdx < 0 || stopIdx > errIdx {
		t.Fatalf("expected content_block_stop before event: error, got:\n%s", sse)
	}
}

func TestLenientToolHistoryAllowsSillyTavernAndInterruptedTurns(t *testing.T) {
	// 1. 允许：截断头部孤立 tool、assistant 与 tool 间插入 system 作者注、以及尾部未应答 tool_call
	valid := []cache.ChatMessage{
		{Role: "tool", ToolCallID: "call_truncated_head", Content: "old result"},
		{Role: "user", Content: "继续"},
		{Role: "assistant", ToolCalls: []toolproto.ParsedToolCall{{ID: "call_1", Type: "function", Function: toolproto.ParsedFunction{Name: "soliumbra_reply", Arguments: "{}"}}}},
		{Role: "system", Content: "[作者注：保持悬疑节奏]"},
		{Role: "tool", ToolCallID: "call_1", Content: "ok"},
		{Role: "assistant", ToolCalls: []toolproto.ParsedToolCall{{ID: "call_unanswered_tail", Type: "function", Function: toolproto.ParsedFunction{Name: "mvu.update_var", Arguments: "{}"}}}},
	}
	if err := validateToolHistoryLenient(valid); err != nil {
		t.Fatalf("lenient history validation must allow SillyTavern/truncated/interrupted turns, got %v", err)
	}

	// 2. 拦截：非 assistant 携带 tool_calls 或工具名为空
	badRole := []cache.ChatMessage{
		{Role: "user", ToolCalls: []toolproto.ParsedToolCall{{ID: "call_bad", Type: "function", Function: toolproto.ParsedFunction{Name: "x"}}}},
	}
	if err := validateToolHistoryLenient(badRole); err == nil {
		t.Fatal("expected error for non-assistant ToolCalls")
	}
	badEmptyName := []cache.ChatMessage{
		{Role: "assistant", ToolCalls: []toolproto.ParsedToolCall{{ID: "call_bad", Type: "function", Function: toolproto.ParsedFunction{Name: ""}}}},
	}
	if err := validateToolHistoryLenient(badEmptyName); err == nil {
		t.Fatal("expected error for empty tool function name")
	}
}

func TestHealthzStrictSessionCapRotationAndCSP(t *testing.T) {
	st, err := store.Open(t.TempDir(), "init-pass-123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	srv := NewServer(eng)
	defer srv.CloseFlows()
	h := srv.Handler()

	// 1. 无账号时：/healthz 200，/healthz?strict=1 返回 503 degraded；响应含 CSP
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("unexpected /healthz: code=%d csp=%q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
	recStrict := httptest.NewRecorder()
	h.ServeHTTP(recStrict, httptest.NewRequest(http.MethodGet, "/healthz?strict=1", nil))
	if recStrict.Code != http.StatusServiceUnavailable || !strings.Contains(recStrict.Body.String(), `"degraded"`) {
		t.Fatalf("expected 503 degraded on strict healthz with 0 accounts, got %d %s", recStrict.Code, recStrict.Body.String())
	}

	// 添加启用账号后 /healthz?strict=1 -> 200 ok
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_h1", Email: "h1@example.test", Enabled: true, AccessToken: "tok",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "pro"},
	})
	recStrict2 := httptest.NewRecorder()
	h.ServeHTTP(recStrict2, httptest.NewRequest(http.MethodGet, "/healthz?strict=1", nil))
	if recStrict2.Code != http.StatusOK || !strings.Contains(recStrict2.Body.String(), `"ok"`) {
		t.Fatalf("expected 200 ok on strict healthz with 1 account, got %d %s", recStrict2.Code, recStrict2.Body.String())
	}

	// 2. 会话上限 64：签发 70 个会话后总数不超过 64
	var cookies []*http.Cookie
	var lastCSRF string
	for i := 0; i < maxAdminSessions+6; i++ {
		lr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/console/auth/login", strings.NewReader(`{"password":"init-pass-123"}`))
		req.RemoteAddr = "127.0.0.1:10000"
		h.ServeHTTP(lr, req)
		if lr.Code != http.StatusOK {
			t.Fatalf("login #%d failed: %d", i, lr.Code)
		}
		var out struct {
			CSRFToken string `json:"csrf_token"`
		}
		_ = json.Unmarshal(lr.Body.Bytes(), &out)
		lastCSRF = out.CSRFToken
		cookies = lr.Result().Cookies()
	}
	srv.sessionMu.Lock()
	sessCount := len(srv.sessions)
	srv.sessionMu.Unlock()
	if sessCount > maxAdminSessions {
		t.Fatalf("expected sessions capped at %d, got %d", maxAdminSessions, sessCount)
	}

	// 3. 改密后旧会话全部失效，返回新会话与新 csrf_token 可继续访问
	pwRec := httptest.NewRecorder()
	pwReq := httptest.NewRequest(http.MethodPost, "/api/console/auth/password", strings.NewReader(`{"current_password":"init-pass-123","new_password":"new-pass-456"}`))
	for _, c := range cookies {
		pwReq.AddCookie(c)
	}
	pwReq.Header.Set("X-CSRF-Token", lastCSRF)
	h.ServeHTTP(pwRec, pwReq)
	if pwRec.Code != http.StatusOK {
		t.Fatalf("password change failed: %d %s", pwRec.Code, pwRec.Body.String())
	}
	srv.sessionMu.Lock()
	afterPwCount := len(srv.sessions)
	srv.sessionMu.Unlock()
	if afterPwCount != 1 {
		t.Fatalf("expected old sessions cleared and 1 fresh rotated session, got %d", afterPwCount)
	}
	// 旧 cookie 已失效
	oldRec := httptest.NewRecorder()
	oldReq := httptest.NewRequest(http.MethodGet, "/api/console/overview", nil)
	for _, c := range cookies {
		oldReq.AddCookie(c)
	}
	h.ServeHTTP(oldRec, oldReq)
	if oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected old session invalidated after password change, got %d", oldRec.Code)
	}
	// 新 cookie 生效
	newRec := httptest.NewRecorder()
	newReq := httptest.NewRequest(http.MethodGet, "/api/console/overview", nil)
	for _, c := range pwRec.Result().Cookies() {
		newReq.AddCookie(c)
	}
	h.ServeHTTP(newRec, newReq)
	if newRec.Code != http.StatusOK {
		t.Fatalf("expected rotated session to work, got %d", newRec.Code)
	}
}
