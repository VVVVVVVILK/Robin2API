package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/logging"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func TestAdminModelsSyncDynamicCatalogAliasAndAttributionLog(t *testing.T) {
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)

		modelResp := wire.Concat(
			wire.FieldString(1, "resp-he-1"),
			wire.FieldBytes(2, wire.FieldString(1, "收到")),
		)
		clientResp := wire.Concat(
			wire.FieldBytes(1, modelResp),
			wire.FieldBytes(2, wire.Concat(wire.FieldString(1, "conv-he-1"), wire.FieldString(2, "req-he-1"))),
			wire.FieldVarint(9, 1),
			wire.FieldString(30, "Used Helium High model"),
			wire.FieldVarint(41, 1),
			wire.FieldVarint(42, 2),
		)
		outer := wire.FieldBytes(1003, wire.FieldBytes(1, clientResp))
		framed, _ := wire.FrameGRPC(outer)
		_, _ = w.Write(framed)
	}))
	defer mockUpstream.Close()

	remoteCatalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"version": 1,
			"updated_at": "2026-12-21",
			"models": [
				{"id": "gemini-helium", "name": "Gemini Helium", "mode_category": 1, "min_tier": "free", "context_window": 512000, "max_tokens": 16384, "reasoning": true, "aliases": ["gemini-hydrogen"]},
				{"id": "gemini-krypton", "name": "Gemini Krypton", "mode_category": 7, "min_tier": "free", "context_window": 512000, "max_tokens": 16384, "reasoning": true},
				{"id": "gemini-xenon", "name": "Gemini Xenon", "mode_category": 9, "min_tier": "ultra", "context_window": 512000, "max_tokens": 16384, "reasoning": true}
			]
		}`))
	}))
	defer remoteCatalogSrv.Close()

	st, err := store.Open(t.TempDir(), "adminpass123")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_free_sync",
		Email:        "free@example.test",
		Enabled:      true,
		AccessToken:  "valid-token",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "free"},
	})
	_, apiKey, err := st.CreateAPIKey("sync-test-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.Catalog.SetURL(remoteCatalogSrv.URL)
	eng.Catalog.SetHTTPClient(remoteCatalogSrv.Client())

	logger := logging.New("info", 200)
	logger.SetOutput(io.Discard)
	srv := NewServerWithLogger(eng, logger)
	defer srv.CloseFlows()
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	// 1. 管理员登录并触发 POST /api/admin/models/sync
	jar, _ := cookiejar.New(nil)
	adminCli := &http.Client{Jar: jar}
	loginResp, err := adminCli.Post(apiSrv.URL+"/api/console/auth/login", "application/json", strings.NewReader(`{"password":"adminpass123"}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	var loginOut struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginOut)
	loginResp.Body.Close()
	if loginResp.StatusCode != 200 || loginOut.CSRFToken == "" {
		t.Fatalf("login failed: status=%d csrf=%q", loginResp.StatusCode, loginOut.CSRFToken)
	}

	syncReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/api/admin/models/sync", nil)
	syncReq.Header.Set("X-CSRF-Token", loginOut.CSRFToken)
	syncResp, err := adminCli.Do(syncReq)
	if err != nil {
		t.Fatalf("POST /api/admin/models/sync: %v", err)
	}
	syncBody, _ := io.ReadAll(syncResp.Body)
	syncResp.Body.Close()
	if syncResp.StatusCode != 200 || !strings.Contains(string(syncBody), `"source":"remote"`) || !strings.Contains(string(syncBody), `"gemini-krypton"`) {
		t.Fatalf("unexpected sync response: status=%d body=%s", syncResp.StatusCode, string(syncBody))
	}

	// 2. /v1/models 实时反映远程目录与 min_tier（free 账号可见 helium/krypton，隐藏 ultra 模型 xenon）
	mReq, _ := http.NewRequest(http.MethodGet, apiSrv.URL+"/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+apiKey)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	mBody, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if !strings.Contains(string(mBody), `"gemini-helium"`) || !strings.Contains(string(mBody), `"gemini-krypton"`) || strings.Contains(string(mBody), `"gemini-xenon"`) {
		t.Fatalf("unexpected /v1/models after sync: %s", string(mBody))
	}

	// 3. 硬写无资格的远程 ultra 模型返回 403 中文提示
	xReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-xenon","messages":[{"role":"user","content":"hi"}]}`))
	xReq.Header.Set("Authorization", "Bearer "+apiKey)
	xReq.Header.Set("Content-Type", "application/json")
	xResp, err := http.DefaultClient.Do(xReq)
	if err != nil {
		t.Fatalf("POST xenon: %v", err)
	}
	xBody, _ := io.ReadAll(xResp.Body)
	xResp.Body.Close()
	if xResp.StatusCode != http.StatusForbidden || !strings.Contains(string(xBody), "无 Ultra 资格账号") {
		t.Fatalf("expected 403 ultra tier error for gemini-xenon, got %d %s", xResp.StatusCode, string(xBody))
	}

	// 4. 使用旧别名 gemini-hydrogen 调用成功（路由到 gemini-helium mode 1），且日志打印 attr="Used Helium High model"
	cReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-hydrogen","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	cReq.Header.Set("Authorization", "Bearer "+apiKey)
	cReq.Header.Set("Content-Type", "application/json")
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatalf("POST gemini-hydrogen: %v", err)
	}
	cBody, _ := io.ReadAll(cResp.Body)
	cResp.Body.Close()
	if cResp.StatusCode != http.StatusOK || !strings.Contains(string(cBody), `"model":"gemini-helium"`) {
		t.Fatalf("expected 200 with canonical model gemini-helium, got %d %s", cResp.StatusCode, string(cBody))
	}

	foundAttrLog := false
	for _, e := range logger.Query(100, "", "") {
		if strings.Contains(e.Message, `attr="Used Helium High model"`) {
			foundAttrLog = true
			break
		}
	}
	if !foundAttrLog {
		t.Fatalf("expected completion log to contain attr=\"Used Helium High model\", got logs=%+v", logger.Query(20, "", ""))
	}
}
