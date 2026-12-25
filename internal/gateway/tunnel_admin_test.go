package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vilk/robin2api/internal/cftunnel"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

func newTestTunnelGateway(t *testing.T) (*Server, *http.Cookie, string) {
	t.Helper()
	st, err := store.Open(t.TempDir(), "secret123")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	eng := engine.New(st, proxy.NewDialer(""))
	srv := NewServer(eng)
	t.Cleanup(func() {
		srv.CloseFlows()
		eng.Shutdown()
	})

	// Sign in to admin console to obtain session cookie + CSRF token.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/console/auth/login", strings.NewReader(`{"password":"secret123"}`))
	loginRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 || loginResp.CSRFToken == "" {
		t.Fatalf("missing session cookie or csrf token")
	}
	return srv, cookies[0], loginResp.CSRFToken
}

func TestTunnelAdminAPIKeyGateAndTokenRedaction(t *testing.T) {
	srv, cookie, csrf := newTestTunnelGateway(t)

	// 1. Starting tunnel without any API Key must fail with 400 ROBIN_TUNNEL_API_KEY_REQUIRED.
	req := httptest.NewRequest(http.MethodPost, "/api/admin/tunnel/start", strings.NewReader(`{"mode":"quick"}`))
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ROBIN_TUNNEL_API_KEY_REQUIRED") {
		t.Fatalf("expected 400 ROBIN_TUNNEL_API_KEY_REQUIRED, got %d %s", rec.Code, rec.Body.String())
	}

	// 2. Saving an invalid Named Tunnel token must fail with 400 ROBIN_TUNNEL_TOKEN_INVALID.
	reqBad := httptest.NewRequest(http.MethodPatch, "/api/admin/tunnel/config", strings.NewReader(`{"mode":"named","token":"not-a-valid-token"}`))
	reqBad.AddCookie(cookie)
	reqBad.Header.Set("X-CSRF-Token", csrf)
	recBad := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest || !strings.Contains(recBad.Body.String(), "ROBIN_TUNNEL_TOKEN_INVALID") {
		t.Fatalf("expected 400 ROBIN_TUNNEL_TOKEN_INVALID, got %d %s", recBad.Code, recBad.Body.String())
	}

	// 3. Save a valid Named Tunnel token (as full cloudflared command) and verify redaction everywhere.
	rawPayload, _ := json.Marshal(map[string]any{
		"a": "acct-999",
		"t": "11223344-5566-4777-8888-99aabbccddee",
		"s": base64.StdEncoding.EncodeToString([]byte("top-secret-named-tunnel-key")),
	})
	rawTok := base64.StdEncoding.EncodeToString(rawPayload)
	cfgBody, _ := json.Marshal(map[string]any{
		"mode":        "named",
		"token":       "cloudflared service install " + rawTok,
		"allow_admin": false,
	})
	reqCfg := httptest.NewRequest(http.MethodPatch, "/api/admin/tunnel/config", bytes.NewReader(cfgBody))
	reqCfg.AddCookie(cookie)
	reqCfg.Header.Set("X-CSRF-Token", csrf)
	recCfg := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recCfg, reqCfg)
	if recCfg.Code != http.StatusOK {
		t.Fatalf("save tunnel config failed: %d %s", recCfg.Code, recCfg.Body.String())
	}
	if strings.Contains(recCfg.Body.String(), rawTok) {
		t.Fatalf("raw tunnel token leaked in config response: %s", recCfg.Body.String())
	}

	// Verify GET /api/console/overview and GET /api/console/settings NEVER expose raw token.
	for _, ep := range []string{"/api/console/overview", "/api/console/settings", "/api/admin/tunnel"} {
		greq := httptest.NewRequest(http.MethodGet, ep, nil)
		greq.AddCookie(cookie)
		grec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(grec, greq)
		if grec.Code != http.StatusOK {
			t.Fatalf("GET %s failed: %d", ep, grec.Code)
		}
		if strings.Contains(grec.Body.String(), rawTok) {
			t.Fatalf("raw tunnel token leaked in %s: %s", ep, grec.Body.String())
		}
	}

	// 4. Verify public tunnel isolation on Server.Handler():
	// /healthz allowed, / and /api/console/overview blocked with 403.
	pubHealth := cftunnel.WithTunnelRequest(httptest.NewRequest(http.MethodGet, "/healthz", nil))
	recH := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recH, pubHealth)
	if recH.Code != http.StatusOK {
		t.Fatalf("public /healthz expected 200, got %d", recH.Code)
	}

	pubAdmin := cftunnel.WithTunnelRequest(httptest.NewRequest(http.MethodGet, "/api/console/overview", nil))
	recA := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recA, pubAdmin)
	if recA.Code != http.StatusForbidden || !strings.Contains(recA.Body.String(), "ROBIN_TUNNEL_ADMIN_FORBIDDEN") {
		t.Fatalf("public /api/console/overview expected 403, got %d %s", recA.Code, recA.Body.String())
	}

	pubRoot := cftunnel.WithTunnelRequest(httptest.NewRequest(http.MethodGet, "/", nil))
	recR := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recR, pubRoot)
	if recR.Code != http.StatusForbidden {
		t.Fatalf("public / expected 403, got %d", recR.Code)
	}
}
