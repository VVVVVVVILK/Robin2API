package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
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
	t.Setenv("ROBIN_UPDATE_REPO", "")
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

	// Lists and the overview must stay metadata-only after the one-time issuance response.
	for _, path := range []string{"/api/console/keys", "/api/console/overview"} {
		resp := adminDo(http.MethodGet, path, nil)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || bytes.Contains(raw, []byte(keyData.Plaintext)) {
			t.Fatalf("response %s leaked an API key secret: status=%d body=%s", path, resp.StatusCode, raw)
		}
	}
	// Revealing is an explicit POST and requires CSRF; new hash-only keys cannot be revealed later.
	noCSRF, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/console/keys/"+keyData.Key.ID+"/reveal", bytes.NewReader([]byte("{}")))
	for _, c := range cookies {
		noCSRF.AddCookie(c)
	}
	noCSRFResp, err := http.DefaultClient.Do(noCSRF)
	if err != nil || noCSRFResp.StatusCode != http.StatusForbidden {
		t.Fatalf("reveal without CSRF expected 403, err=%v resp=%v", err, noCSRFResp)
	}
	noCSRFResp.Body.Close()
	revealResp := adminDo(http.MethodPost, "/api/console/keys/"+keyData.Key.ID+"/reveal", map[string]any{})
	revealBody, _ := io.ReadAll(revealResp.Body)
	revealResp.Body.Close()
	if revealResp.StatusCode != http.StatusConflict || !bytes.Contains(revealBody, []byte("ROBIN_KEY_SECRET_UNAVAILABLE")) {
		t.Fatalf("hash-only key reveal expected 409 unavailable, status=%d body=%s", revealResp.StatusCode, revealBody)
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
	if len(liveModelsBody.Data) != 4 {
		t.Fatalf("expected 4 live models for Pro account (excluding Ultra-only gemini-carbon), got %d: %+v", len(liveModelsBody.Data), liveModelsBody.Data)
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

	// 10. 验证 /api/admin/update 与 /api/admin/update/check 需要管理员鉴权并返回有效 JSON
	unauthUpd, err := http.Get(ts.URL + "/api/admin/update")
	if err != nil || unauthUpd.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/admin/update, got err=%v resp=%v", err, unauthUpd)
	}
	unauthUpd.Body.Close()

	updGet := adminDo(http.MethodGet, "/api/admin/update", nil)
	if updGet.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/admin/update expected 200, got %d", updGet.StatusCode)
	}
	var updBody struct {
		CurrentVersion string `json:"current_version"`
		LatestVersion  string `json:"latest_version"`
	}
	_ = json.NewDecoder(updGet.Body).Decode(&updBody)
	updGet.Body.Close()
	if updBody.CurrentVersion != "v"+Version {
		t.Fatalf("expected current_version=v%s, got %+v", Version, updBody)
	}

	// 11. 验证 /api/admin/usage 统计与清空接口（需要管理员鉴权）
	unauthUsage, err := http.Get(ts.URL + "/api/admin/usage?days=7")
	if err != nil || unauthUsage.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/admin/usage, got err=%v resp=%v", err, unauthUsage)
	}
	unauthUsage.Body.Close()

	usageGet := adminDo(http.MethodGet, "/api/admin/usage?days=7", nil)
	if usageGet.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/admin/usage expected 200, got %d", usageGet.StatusCode)
	}
	var usageRep struct {
		Days   int `json:"days"`
		Totals struct {
			Requests    int64 `json:"requests"`
			TotalTokens int64 `json:"total_tokens"`
		} `json:"totals"`
		Recent []any `json:"recent"`
	}
	_ = json.NewDecoder(usageGet.Body).Decode(&usageRep)
	usageGet.Body.Close()
	if usageRep.Days != 7 || usageRep.Totals.Requests < 4 || usageRep.Totals.TotalTokens <= 0 || len(usageRep.Recent) < 4 {
		t.Fatalf("expected recorded usage across OpenAI/Responses/Anthropic calls, got %+v", usageRep)
	}

	clrResp := adminDo(http.MethodPost, "/api/admin/usage/clear", nil)
	if clrResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/admin/usage/clear expected 200, got %d", clrResp.StatusCode)
	}
	clrResp.Body.Close()

	usageAfter := adminDo(http.MethodGet, "/api/admin/usage?days=7", nil)
	var afterRep struct {
		Totals struct {
			Requests int64 `json:"requests"`
		} `json:"totals"`
	}
	_ = json.NewDecoder(usageAfter.Body).Decode(&afterRep)
	usageAfter.Body.Close()
	if afterRep.Totals.Requests != 0 {
		t.Fatalf("expected 0 requests after clear, got %d", afterRep.Totals.Requests)
	}

	_ = time.Second
}

func extractWireModeAndThinking(t *testing.T, body []byte) (hasMode bool, mode uint64, hasThink bool, think uint64, smart uint64) {
	t.Helper()
	dec := wire.NewStreamFrameDecoder(wire.MaxMessageBytes)
	frames, err := dec.Feed(body)
	if err != nil || len(frames) == 0 {
		t.Fatalf("failed to decode outbound gRPC frames: err=%v len=%d", err, len(frames))
	}
	outer, err := wire.Parse(frames[0])
	if err != nil {
		t.Fatalf("parse frame1 outer: %v", err)
	}
	f1000, _ := wire.FindOne(outer, 1000, wire.WireBytes)
	if f1000 == nil {
		t.Fatal("missing field 1000 in frame1")
	}
	initFields, _ := wire.Parse(f1000.Payload)
	f1001, _ := wire.FindOne(initFields, 1001, wire.WireBytes)
	if f1001 == nil {
		t.Fatal("missing field 1001 in initFields")
	}
	wrap1001, _ := wire.Parse(f1001.Payload)
	tplField, _ := wire.FindOne(wrap1001, 1, wire.WireBytes)
	if tplField == nil {
		t.Fatal("missing template field 1")
	}
	tpl, _ := wire.Parse(tplField.Payload)
	if m, _ := wire.FindOne(tpl, 47, wire.WireVarint); m != nil {
		hasMode = true
		mode, _ = wire.ScalarUint64(m)
	}
	if th, _ := wire.FindOne(tpl, 48, wire.WireVarint); th != nil {
		hasThink = true
		think, _ = wire.ScalarUint64(th)
	}
	if sm, _ := wire.FindOne(tpl, 56, wire.WireVarint); sm != nil {
		smart, _ = wire.ScalarUint64(sm)
	}
	return
}

func TestModelEffortsStrictTierVisibilityAndWireFields(t *testing.T) {
	var upstreamHits int
	var lastWireBody []byte
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		upstreamHits++
		lastWireBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		// Return response frame matching requested mode (or auto)
		hasMode, mode, _, _, _ := extractWireModeAndThinking(t, lastWireBody)
		respMode := uint64(3)
		if hasMode {
			respMode = mode
		}
		modelResp := wire.Concat(
			wire.FieldString(1, "resp-eff"),
			wire.FieldBytes(2, wire.FieldString(1, "OK")),
		)
		clientResp := wire.Concat(
			wire.FieldBytes(1, modelResp),
			wire.FieldBytes(2, wire.Concat(wire.FieldString(1, "conv-eff"), wire.FieldString(2, "req-eff"))),
			wire.FieldVarint(9, 1),
			wire.FieldString(30, "Gemini"),
			wire.FieldVarint(41, respMode),
			wire.FieldVarint(42, 2),
		)
		framed, _ := wire.FrameGRPC(wire.FieldBytes(1003, wire.FieldBytes(1, clientResp)))
		_, _ = w.Write(framed)
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "admin123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, apiKey, err := st.CreateAPIKey("eff-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	listModels := func() map[string]struct {
		DefaultEffort  string
		UpstreamEffort string
	} {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /v1/models failed: err=%v resp=%v", err, resp)
		}
		defer resp.Body.Close()
		var out struct {
			Data []struct {
				ID                             string `json:"id"`
				DefaultReasoningEffort         string `json:"default_reasoning_effort"`
				UpstreamDefaultReasoningEffort string `json:"upstream_default_reasoning_effort"`
			} `json:"data"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		m := make(map[string]struct {
			DefaultEffort  string
			UpstreamEffort string
		}, len(out.Data))
		for _, item := range out.Data {
			m[item.ID] = struct {
				DefaultEffort  string
				UpstreamEffort string
			}{item.DefaultReasoningEffort, item.UpstreamDefaultReasoningEffort}
		}
		return m
	}

	postJSON := func(path, payload string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(payload))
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

	// 1. Free / Plus / Unknown 仅可见 3 个模型，调用 gemini-neon 返回 403 中文提示且不打上游
	for _, tierCase := range []struct {
		id     string
		status string
		tier   string
	}{
		{"acc_free", "ok", "free"},
		{"acc_plus", "ok", "plus"},
		{"acc_unk", "unqueried", "unknown"},
	} {
		for _, a := range st.ListAccounts() {
			_ = st.DeleteAccount(a.ID)
		}
		_, _ = st.UpsertAccount(&store.AccountRecord{
			ID: tierCase.id, Email: tierCase.id + "@test", Enabled: true, AccessToken: "tok",
			ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
			Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: tierCase.status, Tier: tierCase.tier},
		})
		got := listModels()
		if len(got) != 3 || got["gemini-neon"].UpstreamEffort != "" || got["gemini-carbon"].UpstreamEffort != "" {
			t.Fatalf("tier=%s expected only 3 models (auto/flash-lite/helium), got %+v", tierCase.tier, got)
		}
		if _, ok := got["gemini-auto"]; !ok {
			t.Fatalf("tier=%s missing gemini-auto", tierCase.tier)
		}
		if _, ok := got["gemini-flash-lite"]; !ok {
			t.Fatalf("tier=%s missing gemini-flash-lite", tierCase.tier)
		}
		if _, ok := got["gemini-helium"]; !ok {
			t.Fatalf("tier=%s missing gemini-helium", tierCase.tier)
		}

		hitsBefore := upstreamHits
		code, body := postJSON("/v1/chat/completions", `{"model":"gemini-neon","messages":[{"role":"user","content":"hi"}]}`)
		if code != http.StatusForbidden || !strings.Contains(body, "无 Pro / Ultra 资格账号") || upstreamHits != hitsBefore {
			t.Fatalf("tier=%s calling gemini-neon expected 403 without upstream hit, got code=%d body=%s hits=%d", tierCase.tier, code, body, upstreamHits-hitsBefore)
		}
	}

	// 2. Pro 账号开放 4 个模型（含 gemini-neon，排除 gemini-carbon），硬写 gemini-carbon 返回 403 中文提示
	for _, a := range st.ListAccounts() {
		_ = st.DeleteAccount(a.ID)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_pro", Email: "pro@test", Enabled: true, AccessToken: "tok",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	})
	proModels := listModels()
	if len(proModels) != 4 {
		t.Fatalf("pro tier expected 4 models, got %+v", proModels)
	}
	if _, hasCarbon := proModels["gemini-carbon"]; hasCarbon {
		t.Fatal("pro tier must hide gemini-carbon")
	}
	hitsBefore := upstreamHits
	code, body := postJSON("/v1/chat/completions", `{"model":"gemini-carbon","messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusForbidden || !strings.Contains(body, "无 Ultra 资格账号") || upstreamHits != hitsBefore {
		t.Fatalf("pro calling gemini-carbon expected 403 without upstream hit, got code=%d body=%s", code, body)
	}

	// 3. 加入 Ultra 账号后 5 个模型全开，验证各模型独立 model_efforts、别名@档位与四级优先级
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_ultra", Email: "ultra@test", Enabled: true, AccessToken: "tok",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "ultra"},
	})
	_, _ = st.UpdateSettings(func(cfg *store.Settings) error {
		cfg.ModelEfforts = map[string]string{
			"gemini-neon":     "low",
			"gemini-hydrogen": "none",
		}
		cfg.ModelAliases = map[string]string{
			"fast-carbon": "gemini-carbon@low",
		}
		return nil
	})
	ultraModels := listModels()
	if len(ultraModels) != 6 { // 5 canonical + 1 alias
		t.Fatalf("ultra tier + 1 alias expected 6 models, got %+v", ultraModels)
	}
	if ultraModels["gemini-neon"].DefaultEffort != "low" || ultraModels["gemini-neon"].UpstreamEffort != "high" {
		t.Fatalf("unexpected gemini-neon efforts: %+v", ultraModels["gemini-neon"])
	}
	if ultraModels["gemini-helium"].DefaultEffort != "none" || ultraModels["gemini-carbon"].DefaultEffort != "high" {
		t.Fatalf("unexpected model efforts: helium=%+v carbon=%+v", ultraModels["gemini-helium"], ultraModels["gemini-carbon"])
	}
	if ultraModels["fast-carbon"].DefaultEffort != "low" {
		t.Fatalf("expected alias fast-carbon default effort=low, got %+v", ultraModels["fast-carbon"])
	}
	if ultraModels["gemini-auto"].DefaultEffort != "" || ultraModels["gemini-auto"].UpstreamEffort != "" {
		t.Fatalf("gemini-auto must not expose reasoning effort, got %+v", ultraModels["gemini-auto"])
	}

	// 3a. 控制台配置生效（gemini-neon -> low => thinking_level=1）
	code, body = postJSON("/v1/chat/completions", `{"model":"gemini-neon","messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("chat gemini-neon failed: %d %s", code, body)
	}
	_, mode, hasThink, think, _ := extractWireModeAndThinking(t, lastWireBody)
	if mode != 3 || !hasThink || think != 1 {
		t.Fatalf("expected console effort low -> think=1, got mode=%d hasThink=%v think=%d", mode, hasThink, think)
	}

	// 3b. 请求参数覆盖控制台配置（reasoning_effort=none => thinking_level=0）
	code, body = postJSON("/v1/chat/completions", `{"model":"gemini-neon","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("chat gemini-neon none failed: %d %s", code, body)
	}
	_, _, _, think, _ = extractWireModeAndThinking(t, lastWireBody)
	if think != 0 {
		t.Fatalf("expected req reasoning_effort=none -> think=0, got %d", think)
	}

	// 3c. @<effort> 后缀覆盖请求参数与控制台配置（gemini-neon@high + reasoning_effort=none => think=2）
	code, body = postJSON("/v1/chat/completions", `{"model":"gemini-neon@high","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("chat gemini-neon@high failed: %d %s", code, body)
	}
	_, _, _, think, _ = extractWireModeAndThinking(t, lastWireBody)
	if think != 2 {
		t.Fatalf("expected suffix @high to beat request none -> think=2, got %d", think)
	}

	// 3d. 别名目标携带 @low（fast-carbon -> gemini-carbon@low => mode=8, think=1）
	code, body = postJSON("/v1/responses", `{"model":"fast-carbon","input":"hi"}`)
	if code != 200 {
		t.Fatalf("responses fast-carbon failed: %d %s", code, body)
	}
	_, mode, _, think, _ = extractWireModeAndThinking(t, lastWireBody)
	if mode != 8 || think != 1 {
		t.Fatalf("expected alias fast-carbon -> mode=8 think=1, got mode=%d think=%d", mode, think)
	}

	// 3e. Anthropic /v1/messages 支持 @low 后缀及控制台配置
	code, body = postJSON("/v1/messages", `{"model":"gemini-hydrogen","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("anthropic gemini-hydrogen failed: %d %s", code, body)
	}
	_, mode, _, think, _ = extractWireModeAndThinking(t, lastWireBody)
	if mode != 1 || think != 0 {
		t.Fatalf("expected anthropic console effort none -> mode=1 think=0, got mode=%d think=%d", mode, think)
	}

	// 3f. gemini-auto 拒绝 @low 后缀（400），普通请求忽略思考参数且省略字段 47/48、开启 smartModelSelection=1
	code, _ = postJSON("/v1/chat/completions", `{"model":"gemini-auto@low","messages":[{"role":"user","content":"hi"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("gemini-auto@low must be rejected with 400, got %d", code)
	}
	code, body = postJSON("/v1/chat/completions", `{"model":"gemini-auto","reasoning_effort":"high","thinking_level":2,"messages":[{"role":"user","content":"hi"}]}`)
	if code != 200 {
		t.Fatalf("gemini-auto with thinking params must succeed, got %d %s", code, body)
	}
	hasMode, _, hasThink, _, smart := extractWireModeAndThinking(t, lastWireBody)
	if hasMode || hasThink || smart != 1 {
		t.Fatalf("gemini-auto must omit fields 47/48 and set smart=1, got hasMode=%v hasThink=%v smart=%d", hasMode, hasThink, smart)
	}
}

func TestErrorsNeverLockModelsOrDowngradeTierAndPreconditionNeverAutoAcceptTerms(t *testing.T) {
	// 场景状态机：
	// "region_403"        -> 上游返回 HTTP 403 + Grpc-Message: unsupported location
	// "precond_reject"    -> ProcessQuery 返回 gRPC 9（不写 rejected，返回 412，绝不自动确认）
	// "precond_persist"   -> ProcessQuery 持续返回 gRPC 9（不写 rejected，返回 412）
	// "refresh_503"       -> GetUserStatus 返回 503（不得降级已有 Pro 套餐）
	// "ok"                -> 恢复正常返回 200
	mode := "region_403"
	var acceptCalls int

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCGetUserStatus:
			w.WriteHeader(http.StatusServiceUnavailable)
		case wire.RPCGetUsageInfo:
			w.WriteHeader(http.StatusServiceUnavailable)
		case wire.RPCGetTermsVersion:
			w.WriteHeader(http.StatusServiceUnavailable)
		case wire.RPCAcceptTerms:
			acceptCalls++
			w.WriteHeader(http.StatusServiceUnavailable)
		case wire.RPCProcessQuery:
			switch mode {
			case "region_403":
				w.Header().Set("Grpc-Message", "User location is not supported for the API use.")
				w.WriteHeader(http.StatusForbidden)
			case "precond_reject", "precond_persist":
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Status", "9")
				w.Header().Set("Grpc-Message", "terms required")
				w.WriteHeader(http.StatusOK)
			default:
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Status", "0")
				_, _ = w.Write(buildTestRobinFrame("conv-recovered", "恢复后正常响应"))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "admin123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID: "acc_pro_1", Email: "pro@test.local", Enabled: true,
		AccessToken: "valid-tok", RefreshToken: "valid-ref",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Terms:        oauth.TermsInfo{Status: "unknown"},
	})
	_, apiKey, err := st.CreateAPIKey("k1")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	assertProModelsIntact := func(stage string) {
		t.Helper()
		acc, ok := st.GetAccount("acc_pro_1")
		if !ok || acc.Subscription.ConfirmedTier() != "pro" {
			t.Fatalf("[%s] Pro ConfirmedTier degraded: %+v", stage, acc)
		}
		if ms, has := acc.ModelStates["gemini-neon"]; has && ms.State == "rejected" {
			t.Fatalf("[%s] must never write rejected into ModelStates: %+v", stage, acc.ModelStates)
		}
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("[%s] GET /v1/models failed: %v %v", stage, err, resp)
		}
		defer resp.Body.Close()
		var body struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		foundNeon := false
		for _, m := range body.Data {
			if m.ID == "gemini-neon" {
				foundNeon = true
			}
		}
		if len(body.Data) != 4 || !foundNeon {
			t.Fatalf("[%s] Pro /v1/models must keep all 4 models including gemini-neon, got %+v", stage, body.Data)
		}
	}

	callNeon := func() (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-neon","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST chat: %v", err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 1. 断网 / 代理不可达：返回清晰中文报错，不降级套餐、不隐藏模型
	eng.RobinOrigin = "http://127.0.0.1:1"
	code, body := callNeon()
	if code != http.StatusBadGateway || !strings.Contains(body, "网络/代理不可达") {
		t.Fatalf("dial fail expected 502 Chinese error, got %d %s", code, body)
	}
	assertProModelsIntact("after_dial_fail")
	eng.RobinOrigin = mockUpstream.URL

	// 2. 节点地区不受支持（HTTP 403）：返回清晰中文地区提示，不误报无套餐资格、不隐藏模型、不触发确认 RPC
	mode = "region_403"
	code, body = callNeon()
	if code != http.StatusForbidden || !strings.Contains(body, "节点地区不受支持") || strings.Contains(body, "无 Pro") {
		t.Fatalf("region 403 expected region Chinese error, got %d %s", code, body)
	}
	if acceptCalls != 0 {
		t.Fatalf("region 403 must not call AcceptMainTerms, acceptCalls=%d", acceptCalls)
	}
	assertProModelsIntact("after_region_403")

	// 3. 持续 gRPC 9（条款未确认）：返回 412 中文提示，绝不自动确认、绝不写入 rejected、不隐藏模型
	mode = "precond_persist"
	code, body = callNeon()
	if code != http.StatusPreconditionFailed || !strings.Contains(body, "服务条款未确认") {
		t.Fatalf("precondition persist expected 412 terms error, got %d %s", code, body)
	}
	if acceptCalls != 0 {
		t.Fatalf("ordinary inference must not auto-accept terms, acceptCalls=%d", acceptCalls)
	}
	assertProModelsIntact("after_precond_persist")

	// 4. 订阅刷新接口 503 失败：必须完整保留已有 Pro 套餐，绝不降级成 unknown/free
	_, _, _ = srv.refreshSingleAccount(t.Context(), "acc_pro_1", "pro@test.local")
	assertProModelsIntact("after_refresh_503")

	// 5. gRPC 9 即使上游后续已可成功，普通推理仍不得自动调用确认 RPC，需管理员明确操作
	mode = "ok"
	code, body = callNeon()
	if code != http.StatusOK || !strings.Contains(body, "恢复后正常响应") {
		t.Fatalf("expected 200 after recovery, got %d %s", code, body)
	}
	if acceptCalls != 0 {
		t.Fatalf("acceptCalls must remain 0 throughout ordinary inference, got %d", acceptCalls)
	}
	accFinal, _ := st.GetAccount("acc_pro_1")
	if accFinal.LastErrorCode != "" {
		t.Fatalf("expected LastErrorCode cleared after recovery, got %q", accFinal.LastErrorCode)
	}
}

func TestOAuthExplicitTermsChoiceAuditAndRepeatedCallback(t *testing.T) {
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-oauth-client.apps.googleusercontent.com")
	var (
		mu          sync.Mutex
		acceptCalls int
	)
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "oauth-access",
				"refresh_token": "oauth-refresh",
				"expires_in":    3600,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"email":          "oauth@example.test",
				"email_verified": true,
				"sub":            "sub_oauth_1",
				"name":           "OAuth User",
			})
		case wire.RPCGetTermsVersion:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(1, 1))
			_, _ = w.Write(f)
		case wire.RPCAcceptTerms:
			mu.Lock()
			acceptCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		case wire.RPCGetUserStatus:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(21, 2))
			_, _ = w.Write(f)
		case wire.RPCGetUsageInfo:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "pass-oauth-12345")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"
	srv := NewServer(eng)
	srv.UserInfoURL = mockUpstream.URL + "/userinfo"
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	loginResp, err := http.Post(ts.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"pass-oauth-12345"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v resp=%v", err, loginResp)
	}
	var loginData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginData)
	cookies := loginResp.Cookies()
	loginResp.Body.Close()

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
		req.Header.Set("X-CSRF-Token", loginData.CSRFToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	begin := func(accept bool) (string, string) {
		resp := adminDo(http.MethodPost, "/api/console/accounts/oauth/begin", map[string]any{"accept_terms": accept})
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("oauth begin failed %d: %s", resp.StatusCode, string(b))
		}
		var out struct {
			FlowID           string `json:"flow_id"`
			AuthorizationURL string `json:"authorization_url"`
			RedirectURI      string `json:"redirect_uri"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		parsed, _ := url.Parse(out.AuthorizationURL)
		return out.FlowID, out.RedirectURI + "/?state=" + url.QueryEscape(parsed.Query().Get("state")) + "&code=valid-code"
	}

	flowNoTerms, cbNoTerms := begin(false)
	first := adminDo(http.MethodPost, "/api/console/accounts/oauth/"+flowNoTerms+"/callback", map[string]string{"callback_url": cbNoTerms})
	firstRaw, _ := io.ReadAll(first.Body)
	first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("callback without terms failed %d: %s", first.StatusCode, string(firstRaw))
	}
	mu.Lock()
	if acceptCalls != 0 {
		mu.Unlock()
		t.Fatalf("unchecked OAuth must not call AcceptMainTerms, got %d", acceptCalls)
	}
	mu.Unlock()
	var firstOut struct {
		Account struct {
			ID    string          `json:"id"`
			Terms oauth.TermsInfo `json:"terms"`
		} `json:"account"`
	}
	if err := json.Unmarshal(firstRaw, &firstOut); err != nil || firstOut.Account.ID == "" {
		t.Fatalf("unexpected first callback body: %v %s", err, string(firstRaw))
	}
	repeat := adminDo(http.MethodPost, "/api/console/accounts/oauth/"+flowNoTerms+"/callback", map[string]any{"callback_url": cbNoTerms, "accept_terms": true})
	repeatRaw, _ := io.ReadAll(repeat.Body)
	repeat.Body.Close()
	if repeat.StatusCode != http.StatusConflict || !strings.Contains(string(repeatRaw), "ROBIN_OAUTH_NOT_PENDING") {
		t.Fatalf("repeated callback expected 409 ROBIN_OAUTH_NOT_PENDING, got %d %s", repeat.StatusCode, string(repeatRaw))
	}
	mu.Lock()
	if acceptCalls != 0 {
		mu.Unlock()
		t.Fatalf("repeated callback must not call AcceptMainTerms, got %d", acceptCalls)
	}
	mu.Unlock()
	if acc, _ := st.GetAccount(firstOut.Account.ID); acc.Terms.Status == "accepted" {
		t.Fatalf("repeated callback changed terms to accepted: %+v", acc.Terms)
	}

	flowWithTerms, cbWithTerms := begin(true)
	second := adminDo(http.MethodPost, "/api/console/accounts/oauth/"+flowWithTerms+"/callback", map[string]string{"callback_url": cbWithTerms})
	secondRaw, _ := io.ReadAll(second.Body)
	second.Body.Close()
	if second.StatusCode != http.StatusOK {
		t.Fatalf("checked OAuth callback failed %d: %s", second.StatusCode, string(secondRaw))
	}
	mu.Lock()
	if acceptCalls != 1 {
		mu.Unlock()
		t.Fatalf("explicit checked OAuth must call AcceptMainTerms once, got %d", acceptCalls)
	}
	mu.Unlock()
	var secondOut struct {
		Account struct {
			ID    string          `json:"id"`
			Terms oauth.TermsInfo `json:"terms"`
		} `json:"account"`
	}
	_ = json.Unmarshal(secondRaw, &secondOut)
	acc, _ := st.GetAccount(secondOut.Account.ID)
	if acc.Terms.Status != "accepted" || acc.Terms.Version != 1 || acc.Terms.AcceptedAt == "" {
		t.Fatalf("explicit OAuth terms not persisted: %+v", acc.Terms)
	}
	foundAudit := false
	for _, ev := range st.AuditEvents() {
		if ev.Action == "account.reconnected" && ev.Detail == "version=1 operator=admin_oauth accepted_at="+acc.Terms.AcceptedAt {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Fatalf("expected OAuth terms audit with version/operator/accepted_at, got %+v", st.AuditEvents())
	}
}

func TestAdminTermsActionRecordsVersionOperatorAndFailsClosed(t *testing.T) {
	var acceptCalls int
	var acceptPathCalls int
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCGetTermsVersion:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(1, 3))
			_, _ = w.Write(f)
		case wire.RPCAcceptTerms:
			acceptPathCalls++
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		case wire.RPCProcessQuery:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "9")
			w.Header().Set("Grpc-Message", "terms required")
			_, _ = w.Write(nil)
		default:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "pass-terms-12345")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_terms_1",
		Email:        "terms@example.test",
		Subject:      "sub_terms_1",
		Enabled:      true,
		AccessToken:  "terms-token",
		RefreshToken: "terms-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Terms:        oauth.TermsInfo{Status: "unknown"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	loginResp, err := http.Post(ts.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"pass-terms-12345"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v resp=%v", err, loginResp)
	}
	var loginData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginData)
	cookies := loginResp.Cookies()
	loginResp.Body.Close()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/console/accounts/acc_terms_1/terms", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-CSRF-Token", loginData.CSRFToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST terms: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("admin terms expected 200, got %d %s", resp.StatusCode, string(b))
	}
	acc, _ := st.GetAccount("acc_terms_1")
	if acc.Terms.Status != "accepted" || acc.Terms.Version != 3 || acc.Terms.AcceptedAt == "" {
		t.Fatalf("terms metadata not recorded: %+v", acc.Terms)
	}
	if acceptPathCalls != 1 || acceptCalls != 0 {
		t.Fatalf("expected explicit admin path to call AcceptTerms once, got acceptPathCalls=%d acceptCalls=%d", acceptPathCalls, acceptCalls)
	}
	found := false
	for _, ev := range st.AuditEvents() {
		if ev.Action == "account.terms.accepted" && ev.Target == "acc_terms_1" && strings.Contains(ev.Detail, "version=3 operator=admin_console accepted_at="+acc.Terms.AcceptedAt) {
			found = true
			break
		}
	}
	if !found || !strings.Contains(string(raw), "ok") {
		t.Fatalf("expected audit detail and ok response, audit=%+v body=%s", st.AuditEvents(), string(raw))
	}
}

func TestAdminTermsEndpointReportsStorageFailureWithoutPublishing(t *testing.T) {
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "test-oauth-client.apps.googleusercontent.com")
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCGetTermsVersion:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(1, 4))
			_, _ = w.Write(f)
		case wire.RPCAcceptTerms:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		default:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		}
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "pass-terms-fail")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_terms_storage",
		Email:        "terms-storage@example.test",
		Subject:      "sub_terms_storage",
		Enabled:      true,
		AccessToken:  "terms-token",
		RefreshToken: "terms-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Terms:        oauth.TermsInfo{Status: "unknown"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"
	srv := NewServer(eng)
	defer srv.CloseFlows()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	loginResp, err := http.Post(ts.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"pass-terms-fail"}`))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v resp=%v", err, loginResp)
	}
	var loginData struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginData)
	cookies := loginResp.Cookies()
	loginResp.Body.Close()

	if err := os.Mkdir(filepath.Join(st.DataDir(), "state.json"), 0o700); err != nil {
		// state.json already exists; replace it with a directory so rename fails.
		if removeErr := os.Remove(filepath.Join(st.DataDir(), "state.json")); removeErr != nil {
			t.Fatalf("remove state.json: %v", removeErr)
		}
		if mkErr := os.Mkdir(filepath.Join(st.DataDir(), "state.json"), 0o700); mkErr != nil {
			t.Fatalf("mkdir state.json: %v", mkErr)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/console/accounts/acc_terms_storage/terms", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-CSRF-Token", loginData.CSRFToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST terms: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(raw), "ROBIN_STORAGE_FAIL") {
		t.Fatalf("expected 500 ROBIN_STORAGE_FAIL, got %d %s", resp.StatusCode, string(raw))
	}
	acc, _ := st.GetAccount("acc_terms_storage")
	if acc.Terms.Status == "accepted" {
		t.Fatalf("failed terms save must not publish terms: %+v", acc.Terms)
	}
}
