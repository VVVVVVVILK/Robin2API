package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/egress"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// The console offers to sign in to Google inside the server's browser only when that browser is installed.
// The fingerprint to use is checked before an authorisation link is created, so a wrong choice leaves nothing
// behind. The remote window is a WebSocket opened with the console session's cookie: only the console's own
// pages may open it.
func TestBrowserAuthorisationGuards(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	defer srv.CloseFlows()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/console/fingerprints")
	if err != nil {
		t.Fatalf("anonymous GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous fingerprints GET: got %d, want %d", resp.StatusCode, http.StatusUnauthorized)
	}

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

	call := func(method, path, body string, headers map[string]string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		for _, c := range cookies {
			req.AddCookie(c)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if method != http.MethodGet {
			req.Header.Set("X-CSRF-Token", setupData.CSRFToken)
		}
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		answer, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer answer.Body.Close()
		data := map[string]any{}
		raw, _ := io.ReadAll(answer.Body)
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &data)
		}
		return answer.StatusCode, data
	}
	errorCode := func(data map[string]any) string {
		if inner, ok := data["error"].(map[string]any); ok {
			code, _ := inner["code"].(string)
			return code
		}
		return ""
	}

	// Without a server browser the console is told why the option is missing.
	status, data := call(http.MethodGet, "/api/console/fingerprints", "", nil)
	if status != http.StatusOK {
		t.Fatalf("fingerprints GET: got %d, want %d (%v)", status, http.StatusOK, data)
	}
	if browser, _ := data["browser"].(map[string]any); browser["ready"] != false || browser["reason"] == "" {
		t.Fatalf("browser without an installed program: got %v", data["browser"])
	}
	if _, ok := data["ais"].([]any); !ok {
		t.Fatalf("ais list must be an empty list, got %#v", data["ais"])
	}
	status, data = call(http.MethodPost, "/api/console/accounts/oauth/browser/begin", `{}`, nil)
	if status != http.StatusServiceUnavailable || errorCode(data) != "ROBIN_BROWSER_UNAVAILABLE" {
		t.Fatalf("begin without a server browser: got %d %v", status, data)
	}

	// With a server browser configured, the fingerprints copied from AIStudio2API are listed.
	browser := filepath.Join(t.TempDir(), "camoufox-bin")
	mustWrite(t, browser, "#!/bin/sh\nexit 0\n")
	srv.CamoufoxPath = browser
	aisDir := filepath.Join(st.DataDir(), "fingerprints", "ais")
	mustWrite(t, filepath.Join(aisDir, "alice@gmail.com", fingerprintFileName), `{"os":"windows"}`)
	mustWrite(t, filepath.Join(aisDir, "bob@gmail.com", fingerprintFileName), `{"os":"win`)
	status, data = call(http.MethodGet, "/api/console/fingerprints", "", nil)
	if status != http.StatusOK {
		t.Fatalf("fingerprints GET: got %d", status)
	}
	if br, _ := data["browser"].(map[string]any); br["ready"] != true {
		t.Fatalf("browser with an installed program: got %v", data["browser"])
	}
	ais, _ := data["ais"].([]any)
	if len(ais) != 1 {
		t.Fatalf("listed fingerprints: got %d, want 1 (only complete files): %#v", len(ais), ais)
	}
	if item, _ := ais[0].(map[string]any); item["name"] != "alice@gmail.com" {
		t.Fatalf("listed fingerprint: got %v", ais[0])
	}

	// A fingerprint that cannot be used is reported before any authorisation session is created.
	for _, tc := range []struct {
		body string
		code string
	}{
		{`{"fingerprint":{"source":"ais","name":""}}`, "ROBIN_FINGERPRINT_REQUIRED"},
		{`{"fingerprint":{"source":"ais","name":"bob@gmail.com"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"fingerprint":{"source":"ais","name":"../alice@gmail.com"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"fingerprint":{"source":"ais","name":"nobody@gmail.com"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"target_account_id":"acct_none","fingerprint":{"source":"account"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"fingerprint":{"source":"shop"}}`, "ROBIN_FINGERPRINT_INVALID"},
	} {
		status, data = call(http.MethodPost, "/api/console/accounts/oauth/browser/begin", tc.body, nil)
		if status != http.StatusBadRequest || errorCode(data) != tc.code {
			t.Fatalf("begin %s: got %d %v, want 400 %s", tc.body, status, data, tc.code)
		}
	}
	status, _ = call(http.MethodPost, "/api/console/accounts/oauth/browser/begin", `{not json`, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("begin with malformed JSON: got %d, want %d", status, http.StatusBadRequest)
	}
	srv.flowMu.Lock()
	flows := len(srv.flows)
	srv.flowMu.Unlock()
	if flows != 0 {
		t.Fatalf("refused choices must not leave an authorisation session behind: %d left", flows)
	}
	if _, err := os.Stat(srv.fingerprints.workDir("")); err == nil {
		t.Fatalf("refused choices must not create working directories")
	}

	// A usable choice gets past the fingerprint check: a brand-new fingerprint (the default) and one copied
	// from AIStudio2API. The browser configured above is not a real one, so starting it fails: the session
	// reports why, and closing the window discards it.
	for _, choice := range []string{`{"fingerprint":{"source":"new"}}`, `{"fingerprint":{"source":"ais","name":"alice@gmail.com"}}`} {
		status, data = call(http.MethodPost, "/api/console/accounts/oauth/browser/begin", choice, nil)
		if status != http.StatusOK {
			t.Fatalf("begin with a usable fingerprint (%s): got %d %v", choice, status, data)
		}
		flowID, _ := data["flow_id"].(string)
		if flowID == "" {
			t.Fatalf("begin did not return a session: %v", data)
		}
		// While it runs, the console is told about it, so a reloaded page can open its window again.
		status, data = call(http.MethodGet, "/api/console/fingerprints", "", nil)
		if running, _ := data["running"].(map[string]any); running != nil && running["flow_id"] != flowID {
			t.Fatalf("running authorisation: got %v, want none or %s", data["running"], flowID)
		}
		var last map[string]any
		for i := 0; i < 50; i++ {
			status, last = call(http.MethodGet, "/api/console/accounts/oauth/browser/"+flowID, "", nil)
			if status == http.StatusOK && last["status"] == browserStageFailed {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if last == nil || last["status"] != browserStageFailed {
			t.Fatalf("session with a browser that cannot start: got %v, want status %q", last, browserStageFailed)
		}
		if failure, _ := last["error"].(map[string]any); failure["code"] != "ROBIN_BROWSER_START_FAIL" {
			t.Fatalf("failure of a browser that cannot start: got %v", last["error"])
		}
		// The stage is reported first; the server browser is released a moment later, when the run returns.
		busy := "still set"
		for i := 0; i < 100 && busy != ""; i++ {
			srv.browserMu.Lock()
			busy = srv.browserBusy
			srv.browserMu.Unlock()
			if busy != "" {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if busy != "" {
			t.Fatalf("a finished attempt must free the server browser for the next one, busy=%q", busy)
		}
		if _, err := os.Stat(srv.fingerprints.workDir(flowID)); err == nil {
			t.Fatalf("the working copy of the fingerprint must be removed with the session's browser")
		}
		status, _ = call(http.MethodDelete, "/api/console/accounts/oauth/browser/"+flowID, "", nil)
		if status != http.StatusNoContent {
			t.Fatalf("closing the window: got %d, want %d", status, http.StatusNoContent)
		}
		status, data = call(http.MethodGet, "/api/console/accounts/oauth/browser/"+flowID, "", nil)
		if status != http.StatusNotFound {
			t.Fatalf("a closed session: got %d %v, want %d", status, data, http.StatusNotFound)
		}
	}

	// The remote window is refused for every other site, and an unknown session is not found.
	view := "/api/console/accounts/oauth/browser/flow_missing/view"
	for _, origin := range []string{"", "https://console.example"} {
		headers := map[string]string{}
		if origin != "" {
			headers["Origin"] = origin
		}
		status, data = call(http.MethodGet, view, "", headers)
		if status != http.StatusForbidden {
			t.Fatalf("remote window with origin %q: got %d %v, want %d", origin, status, data, http.StatusForbidden)
		}
	}
	host := strings.TrimPrefix(ts.URL, "http://")
	status, data = call(http.MethodGet, view, "", map[string]string{"Origin": "http://" + host})
	if status != http.StatusNotFound {
		t.Fatalf("remote window of an unknown session: got %d %v, want %d", status, data, http.StatusNotFound)
	}
	status, data = call(http.MethodGet, "/api/console/accounts/oauth/browser/flow_missing", "", nil)
	if status != http.StatusNotFound || errorCode(data) != "ROBIN_OAUTH_EXPIRED" {
		t.Fatalf("status of an unknown session: got %d %v", status, data)
	}
	// Nothing runs any more at this point.
	status, data = call(http.MethodGet, "/api/console/fingerprints", "", nil)
	if status != http.StatusOK || data["running"] != nil {
		t.Fatalf("running authorisation after every session ended: got %d %v", status, data["running"])
	}

	// The account list tells which accounts keep a fingerprint.
	status, data = call(http.MethodGet, "/api/console/overview", "", nil)
	if status != http.StatusOK {
		t.Fatalf("overview: got %d", status)
	}
	if accounts, ok := data["accounts"].([]any); !ok || len(accounts) != 0 {
		t.Fatalf("overview accounts: got %#v", data["accounts"])
	}
}

// A brand-new fingerprint takes its language and time zone from the account's exit, the way AIStudio2API does
// when an account is added; a fingerprint that is reused keeps what is saved in its file.
func TestNewFingerprintFollowsExit(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	defer srv.CloseFlows()

	previous := lookupExitEnvironment
	t.Cleanup(func() { lookupExitEnvironment = previous })
	lookups := 0
	lookupExitEnvironment = func(ctx context.Context, browserProxy, locale, timezone string) (egress.Exit, error) {
		lookups++
		if browserProxy != "http://127.0.0.1:28201" || locale != "" || timezone != "" {
			t.Fatalf("the exit was looked up with %q %q %q, want the browser's exit only", browserProxy, locale, timezone)
		}
		return egress.Exit{IP: "203.0.113.7", Locale: "en-US", Timezone: "America/Los_Angeles"}, nil
	}
	for _, tc := range []struct {
		source   fingerprintSource
		locale   string
		timezone string
	}{
		{fingerprintSource{Source: "new"}, "en-US", "America/Los_Angeles"},
		{fingerprintSource{Source: "ais", Name: "alice@gmail.com"}, "", ""},
		{fingerprintSource{Source: "account"}, "", ""},
	} {
		locale, timezone := srv.fingerprintEnvironment(context.Background(), tc.source, "http://127.0.0.1:28201")
		if locale != tc.locale || timezone != tc.timezone {
			t.Fatalf("source %s: got %q %q, want %q %q", tc.source.Source, locale, timezone, tc.locale, tc.timezone)
		}
	}
	if lookups != 1 {
		t.Fatalf("the exit was looked up %d times, want once (only for a brand-new fingerprint)", lookups)
	}

	lookupExitEnvironment = func(ctx context.Context, browserProxy, locale, timezone string) (egress.Exit, error) {
		return egress.Exit{Locale: "zh-CN", Timezone: "Asia/Shanghai"}, errors.New("lookup failed")
	}
	locale, timezone := srv.fingerprintEnvironment(context.Background(), fingerprintSource{Source: "new"}, "")
	if locale != "" || timezone != "" {
		t.Fatalf("when the exit cannot be looked up the defaults must be used, got %q %q", locale, timezone)
	}
}

// The server browser signs in through the network the account itself uses. Re-authorising an account that has
// its own exit, with the proxy field left empty, must not fall back to the global exit: Google would see the
// login from another network than the one the account's requests leave from afterwards.
func TestBrowserExitFollowsTheAccount(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	for _, record := range []*store.AccountRecord{
		{ID: "acct_exit", Email: "with-exit@gmail.com", Enabled: true, Proxy: "http://user:secret@127.0.0.1:28201"},
		{ID: "acct_global", Email: "global-exit@gmail.com", Enabled: true},
	} {
		if _, err := st.UpsertAccount(record); err != nil {
			t.Fatalf("UpsertAccount(%s): %v", record.ID, err)
		}
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	defer srv.CloseFlows()

	const stored = "http://user:secret@127.0.0.1:28201"
	for _, tc := range []struct {
		proxyText, targetID, want string
	}{
		{"", "acct_exit", stored},                                         // emptied field: the account's own exit
		{proxy.MaskURL(stored), "acct_exit", stored},                      // the masked text shown in the form: the same
		{"http://127.0.0.1:28202", "acct_exit", "http://127.0.0.1:28202"}, // a new address wins
		{"", "acct_global", ""},                                           // this account uses the global exit
		{"", "", ""},                                                      // a new account, nothing typed
		{"http://127.0.0.1:28202", "", "http://127.0.0.1:28202"},          // a new account with an address
		{"", "acct_missing", ""},                                          // unknown account
	} {
		resolved, err := srv.resolveAccountProxy(tc.proxyText, tc.targetID)
		if err != nil {
			t.Fatalf("resolveAccountProxy(%q, %s): %v", tc.proxyText, tc.targetID, err)
		}
		if got := srv.accountExit(resolved, tc.targetID); got != tc.want {
			t.Fatalf("exit for proxy=%q target=%s: got %q, want %q", tc.proxyText, tc.targetID, got, tc.want)
		}
	}
}
