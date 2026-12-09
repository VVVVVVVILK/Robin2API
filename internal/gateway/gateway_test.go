package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func buildTestRobinFrame(convID, text string) []byte {
	modelResp := wire.Concat(
		wire.FieldString(1, "resp-1"),
		wire.FieldBytes(2, wire.FieldString(1, text)),
	)
	clientResp := wire.Concat(
		wire.FieldBytes(1, modelResp),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, convID), wire.FieldString(2, "req-1"))),
		wire.FieldVarint(9, 1),
		wire.FieldString(30, "Gemini Neon"),
		wire.FieldVarint(41, 3),
		wire.FieldVarint(42, 2),
	)
	outer := wire.FieldBytes(1003, wire.FieldBytes(1, clientResp))
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func TestGatewayEndToEndRoutesAdminAnthropicAndManualOAuth(t *testing.T) {
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-gw-client.apps.googleusercontent.com")
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCProcessQuery:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(buildTestRobinFrame("conv-e2e", "Lunar response OK"))
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "mock-access-token",
				"refresh_token": "mock-refresh-token",
				"expires_in":    3600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email":          "pilot@lunar.test",
				"email_verified": true,
				"sub":            "sub_pilot_99",
				"name":           "Lunar Pilot",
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
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()

	// Test first-run password setup (empty env password => needs_setup=true)
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if !st.NeedsSetup() {
		t.Fatal("expected fresh store without env password to require first-run setup")
	}
	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"

	srv := NewServer(eng)
	srv.UserInfoURL = mockUpstream.URL + "/userinfo"
	srv.ProxyTestURL = mockUpstream.URL + "/probe204"
	defer srv.CloseFlows()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Embedded Web UI homepage and static assets must return 200
	for _, path := range []string{"/", "/style.css", "/app.js", "/healthz"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: err=%v status=%v", path, err, resp)
		}
		resp.Body.Close()
	}

	// 2. Auth status reports needs_setup=true; initialize password via /api/console/auth/setup
	statusResp, _ := http.Get(ts.URL + "/api/console/auth/status")
	var stBody struct {
		NeedsSetup bool `json:"needs_setup"`
	}
	_ = json.NewDecoder(statusResp.Body).Decode(&stBody)
	statusResp.Body.Close()
	if !stBody.NeedsSetup {
		t.Fatal("expected /api/console/auth/status needs_setup=true")
	}

	setupPayload, _ := json.Marshal(map[string]string{"password": "lunar-admin-pass"})
	setupResp, err := http.Post(ts.URL+"/api/console/auth/setup", "application/json", bytes.NewReader(setupPayload))
	if err != nil || setupResp.StatusCode != http.StatusOK {
		t.Fatalf("first-run setup failed: err=%v resp=%v", err, setupResp)
	}
	var setupData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(setupResp.Body).Decode(&setupData)
	setupResp.Body.Close()
	cookies := setupResp.Cookies()

	adminDo := func(method, path string, body any) *http.Response {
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
		return res
	}

	// 3. Mint API Key (default Chinese name + vk- prefix) + rename/toggle test
	keyResp := adminDo(http.MethodPost, "/api/console/keys", map[string]string{"name": ""})
	if keyResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 creating API key, got %d", keyResp.StatusCode)
	}
	var keyData struct {
		Key struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			CreatedAt string `json:"created_at"`
		} `json:"key"`
		Plaintext string `json:"plaintext"`
	}
	_ = json.NewDecoder(keyResp.Body).Decode(&keyData)
	keyResp.Body.Close()
	if !strings.HasPrefix(keyData.Plaintext, "vk-") || keyData.Key.Name != "默认密钥" {
		t.Fatalf("unexpected api key: prefix=%q name=%q", keyData.Plaintext, keyData.Key.Name)
	}

	// Disable and re-enable key via PATCH
	disResp := adminDo(http.MethodPatch, "/api/console/keys/"+keyData.Key.ID, map[string]any{"enabled": false, "name": "ci-renamed"})
	disResp.Body.Close()
	enResp := adminDo(http.MethodPatch, "/api/console/keys/"+keyData.Key.ID, map[string]any{"enabled": true})
	enResp.Body.Close()

	// 3b. Dynamic model catalog: with 0 accounts, /v1/models and admin overview must return empty
	emptyModelsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	emptyModelsReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	emptyModelsResp, err := http.DefaultClient.Do(emptyModelsReq)
	if err != nil || emptyModelsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models (0 accounts) failed: err=%v resp=%v", err, emptyModelsResp)
	}
	var emptyModelsBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(emptyModelsResp.Body).Decode(&emptyModelsBody)
	emptyModelsResp.Body.Close()
	if len(emptyModelsBody.Data) != 0 {
		t.Fatalf("expected 0 models when no accounts exist, got %d: %+v", len(emptyModelsBody.Data), emptyModelsBody.Data)
	}
	ovEmptyResp := adminDo(http.MethodGet, "/api/console/overview", nil)
	var ovEmpty struct {
		ActiveModelCnt int   `json:"active_model_cnt"`
		Models         []any `json:"models"`
	}
	_ = json.NewDecoder(ovEmptyResp.Body).Decode(&ovEmpty)
	ovEmptyResp.Body.Close()
	if ovEmpty.ActiveModelCnt != 0 || len(ovEmpty.Models) != 0 {
		t.Fatalf("expected empty overview models with 0 accounts, got cnt=%d len=%d", ovEmpty.ActiveModelCnt, len(ovEmpty.Models))
	}

	// 4. Start OAuth flow and complete via manual callback URL paste endpoint
	oauthStartResp := adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{"accept_terms": false})
	var startData struct {
		FlowID           string `json:"flow_id"`
		AuthorizationURL string `json:"authorization_url"`
		RedirectURI      string `json:"redirect_uri"`
	}
	_ = json.NewDecoder(oauthStartResp.Body).Decode(&startData)
	oauthStartResp.Body.Close()

	authParsed, _ := url.Parse(startData.AuthorizationURL)
	stateParam := authParsed.Query().Get("state")

	goodCb := adminDo(http.MethodPost, "/api/console/accounts/oauth/"+startData.FlowID+"/callback", map[string]string{
		"callback_url": startData.RedirectURI + "/?state=" + url.QueryEscape(stateParam) + "&code=valid-code",
	})
	if goodCb.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(goodCb.Body)
		t.Fatalf("expected 200 on manual callback paste, got %d: %s", goodCb.StatusCode, string(b))
	}
	goodCb.Body.Close()

	// 4b. After adding a Pro account, /v1/models and /api/console/models/refresh expose live models
	liveModelsReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	liveModelsReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	liveModelsResp, _ := http.DefaultClient.Do(liveModelsReq)
	var liveModelsBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(liveModelsResp.Body).Decode(&liveModelsBody)
	liveModelsResp.Body.Close()
	if len(liveModelsBody.Data) != 5 {
		t.Fatalf("expected 5 live models for Pro account, got %d: %+v", len(liveModelsBody.Data), liveModelsBody.Data)
	}

	refreshModelsResp := adminDo(http.MethodPost, "/api/console/models/refresh", nil)
	if refreshModelsResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/console/models/refresh failed: %d", refreshModelsResp.StatusCode)
	}
	refreshModelsResp.Body.Close()

	// 4c. 测试模型禁用与自定义别名映射
	rulesResp := adminDo(http.MethodPatch, "/api/console/models/rules", map[string]any{
		"disabled_models": []string{"gemini-flash-lite"},
		"model_aliases":   map[string]string{"gpt-4o": "gemini-neon"},
	})
	if rulesResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(rulesResp.Body)
		t.Fatalf("PATCH /api/console/models/rules failed: %d %s", rulesResp.StatusCode, string(b))
	}
	rulesResp.Body.Close()

	ruledReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
	ruledReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	ruledResp, _ := http.DefaultClient.Do(ruledReq)
	var ruledBody struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(ruledResp.Body).Decode(&ruledBody)
	ruledResp.Body.Close()
	foundAlias, foundDisabled := false, false
	for _, m := range ruledBody.Data {
		if m.ID == "gpt-4o" {
			foundAlias = true
		}
		if m.ID == "gemini-flash-lite" {
			foundDisabled = true
		}
	}
	if !foundAlias || foundDisabled {
		t.Fatalf("model rules mismatch: foundAlias=%v foundDisabled=%v data=%+v", foundAlias, foundDisabled, ruledBody.Data)
	}

	disChatReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-flash-lite","messages":[{"role":"user","content":"blocked"}]}`))
	disChatReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	disChatReq.Header.Set("Content-Type", "application/json")
	disChatResp, _ := http.DefaultClient.Do(disChatReq)
	disChatResp.Body.Close()
	if disChatResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for disabled model, got %d", disChatResp.StatusCode)
	}

	aliasChatReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"via alias"}]}`))
	aliasChatReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	aliasChatReq.Header.Set("Content-Type", "application/json")
	aliasChatResp, err := http.DefaultClient.Do(aliasChatReq)
	if err != nil || aliasChatResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for aliased model gpt-4o, got err=%v resp=%v", err, aliasChatResp)
	}
	aliasChatResp.Body.Close()

	// 5. Batch refresh-all + Proxy test + Logs query
	refAllResp := adminDo(http.MethodPost, "/api/console/accounts/refresh-all", nil)
	if refAllResp.StatusCode != http.StatusOK {
		t.Fatalf("refresh-all failed: %d", refAllResp.StatusCode)
	}
	refAllResp.Body.Close()

	proxyTestResp := adminDo(http.MethodPost, "/api/console/proxy/test", map[string]string{"proxy_url": ""})
	var proxyRes struct {
		OK         bool `json:"ok"`
		HTTPStatus int  `json:"http_status"`
	}
	_ = json.NewDecoder(proxyTestResp.Body).Decode(&proxyRes)
	proxyTestResp.Body.Close()
	if !proxyRes.OK || proxyRes.HTTPStatus != 204 {
		t.Fatalf("expected proxy test ok HTTP 204, got %+v", proxyRes)
	}

	logsResp := adminDo(http.MethodGet, "/api/console/logs?level=INFO&q=OAuth", nil)
	logsRaw, _ := io.ReadAll(logsResp.Body)
	logsResp.Body.Close()
	if logsResp.StatusCode != http.StatusOK || !strings.Contains(string(logsRaw), "OAuth") {
		t.Fatalf("expected OAuth log entries, got %s", string(logsRaw))
	}

	// 6. 鉴权调用 /v1/chat/completions
	chatReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-neon","messages":[{"role":"user","content":"hello"}]}`))
	chatReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := http.DefaultClient.Do(chatReq)
	if err != nil || chatResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/chat/completions failed: err=%v status=%v", err, chatResp)
	}
	chatRaw, _ := io.ReadAll(chatResp.Body)
	chatResp.Body.Close()
	if !strings.Contains(string(chatRaw), "Lunar response OK") {
		t.Fatalf("unexpected chat response: %s", string(chatRaw))
	}

	// 7. Authenticated Anthropic POST /v1/messages (non-stream + SSE stream with x-api-key)
	anthReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-5","max_tokens":128,"messages":[{"role":"user","content":"hello claude"}]}`))
	anthReq.Header.Set("x-api-key", keyData.Plaintext)
	anthReq.Header.Set("Content-Type", "application/json")
	anthResp, err := http.DefaultClient.Do(anthReq)
	if err != nil || anthResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/messages non-stream failed: err=%v status=%v", err, anthResp)
	}
	anthRaw, _ := io.ReadAll(anthResp.Body)
	anthResp.Body.Close()
	if !strings.Contains(string(anthRaw), `"type":"message"`) || !strings.Contains(string(anthRaw), "Lunar response OK") {
		t.Fatalf("unexpected Anthropic response: %s", string(anthRaw))
	}

	anthStreamReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(`{"model":"gemini-neon","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"stream me"}]}`))
	anthStreamReq.Header.Set("x-api-key", keyData.Plaintext)
	anthStreamReq.Header.Set("Content-Type", "application/json")
	anthStreamResp, err := http.DefaultClient.Do(anthStreamReq)
	if err != nil || anthStreamResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/messages stream failed: err=%v status=%v", err, anthStreamResp)
	}
	streamRaw, _ := io.ReadAll(anthStreamResp.Body)
	anthStreamResp.Body.Close()
	if !strings.Contains(string(streamRaw), "event: message_start") || !strings.Contains(string(streamRaw), "event: message_stop") {
		t.Fatalf("unexpected Anthropic SSE stream: %s", string(streamRaw))
	}

	// 8. 鉴权调用 /v1/responses 与 /mcp
	rReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/responses", strings.NewReader(`{"model":"gemini-neon","input":"hello responses"}`))
	rReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	rResp, _ := http.DefaultClient.Do(rReq)
	rResp.Body.Close()
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/responses status=%d", rResp.StatusCode)
	}

	mReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mReq.Header.Set("Authorization", "Bearer "+keyData.Plaintext)
	mResp, _ := http.DefaultClient.Do(mReq)
	mBody, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("/mcp status=%d", mResp.StatusCode)
	}
	if !strings.Contains(string(mBody), "robin_ask") || !strings.Contains(string(mBody), "robin_search") || !strings.Contains(string(mBody), "robin_status") {
		t.Fatalf("unexpected mcp tools list: %s", string(mBody))
	}

	// 9. 验证 /api/console/overview 中的实时请求计数
	ovFinalResp := adminDo(http.MethodGet, "/api/console/overview", nil)
	var ovFinal struct {
		TodayRequests int64 `json:"today_requests"`
		TotalRequests int64 `json:"total_requests"`
	}
	_ = json.NewDecoder(ovFinalResp.Body).Decode(&ovFinal)
	ovFinalResp.Body.Close()
	if ovFinal.TodayRequests < 5 || ovFinal.TotalRequests < 5 {
		t.Fatalf("expected live request counters >= 5, got today=%d total=%d", ovFinal.TodayRequests, ovFinal.TotalRequests)
	}

	_ = time.Second
}
