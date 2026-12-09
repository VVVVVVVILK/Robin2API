package oauth

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/wire"
)

func TestPKCELoopbackAndManualCallbackPaste(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Form.Get("grant_type") != "authorization_code" || r.Form.Get("code") != "auth-code-77" || r.Form.Get("code_verifier") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "mock-access-token",
			"refresh_token": "mock-refresh-token",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	flow, err := StartManualFlow(context.Background(), Config{
		ClientID:   "test-client.apps.googleusercontent.com",
		TokenURL:   tokenSrv.URL,
		HTTPClient: tokenSrv.Client(),
		Timeout:    30 * time.Second,
	})
	if err != nil {
		t.Fatalf("StartManualFlow failed: %v", err)
	}
	defer flow.Close("ROBIN_TEST_CLOSED")

	// 错误的 state 应返回校验失败且保持流程有效
	if _, err := flow.CompleteCallbackURL("?state=wrong&code=auth-code-77"); err == nil {
		t.Fatal("expected error for wrong state")
	}

	// 粘贴有效回调链接应完成令牌交换
	pasted := flow.RedirectURI + "/?state=" + url.QueryEscape(flow.State) + "&code=auth-code-77"
	toks, err := flow.CompleteCallbackURL(pasted)
	if err != nil {
		t.Fatalf("CompleteCallbackURL failed: %v", err)
	}
	if toks.AccessToken != "mock-access-token" || toks.RefreshToken != "mock-refresh-token" {
		t.Fatalf("unexpected tokens: %+v", toks)
	}

	// 重复提交同一回调必须被拒绝
	if _, err := flow.CompleteCallbackURL(pasted); err == nil {
		t.Fatal("expected ROBIN_OAUTH_SESSION_CONSUMED on replay")
	}
}

func TestResolveOAuthClientDefaultAndEnvOverride(t *testing.T) {
	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "")
	t.Setenv("ROBIN_OAUTH_CLIENT_SECRET", "")
	t.Setenv("ROBIN_CONFIG_FILE", t.TempDir()+"/nonexistent.json")

	var defCfg Config
	ResolveOAuthClient(&defCfg)
	if defCfg.ClientID != DefaultClientID || defCfg.ClientSecret != DefaultClientSecret {
		t.Fatalf("expected built-in fallback credentials, got id=%q secret_len=%d", defCfg.ClientID, len(defCfg.ClientSecret))
	}

	t.Setenv("ROBIN_OAUTH_CLIENT_ID", "custom-client.apps.googleusercontent.com")
	var envCfg Config
	ResolveOAuthClient(&envCfg)
	if envCfg.ClientID != "custom-client.apps.googleusercontent.com" || envCfg.ClientSecret != "" {
		t.Fatalf("expected env override without default secret leak, got id=%q secret=%q", envCfg.ClientID, envCfg.ClientSecret)
	}
}

func TestSubscriptionTierAndDeepEligibility(t *testing.T) {
	// Pro (tier 2) 可用 gemini-carbon；Free (1) 与 Plus (4) 默认排除。
	proPayload := wire.Concat(wire.FieldVarint(21, 2), wire.FieldVarint(29, 0))
	sub, err := DecodeSubscriptionResponse(proPayload)
	if err != nil {
		t.Fatalf("DecodeSubscriptionResponse(pro): %v", err)
	}
	if sub.Tier != "pro" || sub.Status != "ok" || sub.IsConfirmedDeepExcluded() {
		t.Fatalf("pro should be eligible for gemini-carbon: %+v", sub)
	}

	plusPayload := wire.FieldVarint(21, 4)
	subPlus, err := DecodeSubscriptionResponse(plusPayload)
	if err != nil {
		t.Fatalf("DecodeSubscriptionResponse(plus): %v", err)
	}
	if subPlus.Tier != "plus" || !subPlus.IsConfirmedDeepExcluded() {
		t.Fatalf("plus should be excluded from gemini-carbon: %+v", subPlus)
	}

	freePayload := wire.FieldVarint(21, 1)
	subFree, err := DecodeSubscriptionResponse(freePayload)
	if err != nil {
		t.Fatalf("DecodeSubscriptionResponse(free): %v", err)
	}
	if !subFree.IsConfirmedFree() || !subFree.IsConfirmedDeepExcluded() {
		t.Fatalf("free should be excluded from gemini-neon & gemini-carbon: %+v", subFree)
	}
}

func TestDecodeUsageInfo(t *testing.T) {
	var pctBytes [4]byte
	binary.LittleEndian.PutUint32(pctBytes[:], math.Float32bits(0.425))
	tagPct := wire.AppendVarint(nil, (2<<3)|uint64(wire.WireFixed32))
	pctField := append(tagPct, pctBytes[:]...)

	row := wire.Concat(
		wire.FieldBytes(1, wire.FieldVarint(1, 1800000000)),
		pctField,
		wire.FieldString(3, "Weekly Pro Pool"),
	)
	group := wire.Concat(wire.FieldVarint(1, 1), wire.FieldBytes(2, row))
	payload := wire.FieldBytes(3, group)

	rows, err := DecodeUsageInfo(payload)
	if err != nil || len(rows) != 1 {
		t.Fatalf("DecodeUsageInfo failed: %+v, err=%v", rows, err)
	}
	if rows[0].Label != "Weekly Pro Pool" || rows[0].ProviderPercent == nil || *rows[0].ProviderPercent != 42.5 {
		t.Fatalf("unexpected usage row: %+v", rows[0])
	}
}
