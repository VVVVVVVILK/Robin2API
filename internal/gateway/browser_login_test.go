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

	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/egress"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// consoleCaller signs in to the console of srv once and returns a function that makes requests with that
// session; it answers with the status and the decoded JSON body.
func consoleCaller(t *testing.T, srv *Server) func(method, path, body string) (int, map[string]any) {
	t.Helper()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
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
	return func(method, path, body string) (int, map[string]any) {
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
}

// Authorising with a fingerprint from AIStudio2API hands the login state of the same account to the server
// browser, so Google already knows the account. It is left out when the operator unticks it, and for a
// fingerprint that has none.
func TestBrowserAuthorisationUsesLoginState(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	defer srv.CloseFlows()
	call := consoleCaller(t, srv)

	browser := filepath.Join(t.TempDir(), "camoufox-bin")
	mustWrite(t, browser, "#!/bin/sh\nexit 0\n")
	srv.CamoufoxPath = browser
	dataDir := st.DataDir()
	const state = `{"cookies":[{"name":"SID","value":"s3cret","domain":".google.com","path":"/","secure":true}],"origins":[]}`
	for _, name := range []string{"alice@gmail.com", "bob@gmail.com"} {
		mustWrite(t, filepath.Join(dataDir, "fingerprints", "ais", name, fingerprintFileName), `{"os":"windows"}`)
	}
	mustWrite(t, filepath.Join(dataDir, "logins", "ais", "alice@gmail.com", loginStateFileName), state)
	mustWrite(t, filepath.Join(dataDir, "logins", "ais", "alice@gmail.com", loginSourceFileName), `{"proxy":"http://127.0.0.1:28201"}`)

	// The console is told which fingerprints come with a login state, and the exit the account uses in AIStudio2API.
	status, data := call(http.MethodGet, "/api/console/fingerprints", "")
	if status != http.StatusOK {
		t.Fatalf("fingerprints GET: got %d %v", status, data)
	}
	ais, _ := data["ais"].([]any)
	if len(ais) != 2 {
		t.Fatalf("listed fingerprints: got %v, want two", data["ais"])
	}
	byName := map[string]map[string]any{}
	for _, entry := range ais {
		if item, ok := entry.(map[string]any); ok {
			byName[item["name"].(string)] = item
		}
	}
	if byName["alice@gmail.com"]["login_state"] != true || byName["alice@gmail.com"]["login_exit"] != "http://127.0.0.1:28201" {
		t.Fatalf("alice must be listed with her login state and exit: %v", byName["alice@gmail.com"])
	}
	if byName["bob@gmail.com"]["login_state"] != false || byName["bob@gmail.com"]["login_exit"] != nil {
		t.Fatalf("bob has no login state here: %v", byName["bob@gmail.com"])
	}

	// The exit of a brand-new fingerprint is not looked up over the network, and the browser is replaced by a
	// stub that records what it was given and refuses to start.
	previousLookup, previousOpen := lookupExitEnvironment, openAuthorisationBrowser
	t.Cleanup(func() { lookupExitEnvironment, openAuthorisationBrowser = previousLookup, previousOpen })
	lookupExitEnvironment = func(context.Context, string, string, string) (egress.Exit, error) {
		return egress.Exit{Locale: "en-US", Timezone: "America/Los_Angeles"}, nil
	}
	type opened struct {
		options browserid.Options
		state   string
		found   bool
	}
	seen := make(chan opened, 1)
	openAuthorisationBrowser = func(ctx context.Context, options browserid.Options) (*browserid.Session, error) {
		item := opened{options: options}
		data, err := os.ReadFile(filepath.Join(options.AccountDir, browserid.StorageStateFile))
		item.found, item.state = err == nil, string(data)
		seen <- item
		return nil, errors.New("browser stopped by the test")
	}

	const begin = "/api/console/accounts/oauth/browser/begin"
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"fingerprint":{"source":"ais","name":"alice@gmail.com"}}`, true},                    // brought along by default
		{`{"fingerprint":{"source":"ais","name":"alice@gmail.com"},"reuse_login":true}`, true}, // asked for
		{`{"fingerprint":{"source":"ais","name":"alice@gmail.com"},"reuse_login":false}`, false},
		{`{"fingerprint":{"source":"ais","name":"bob@gmail.com"}}`, false}, // no login state for this account
		{`{"fingerprint":{"source":"new"}}`, false},
	} {
		status, data := call(http.MethodPost, begin, tc.body)
		if status != http.StatusOK {
			t.Fatalf("begin %s: got %d %v", tc.body, status, data)
		}
		flowID, _ := data["flow_id"].(string)
		if flowID == "" || data["login_reused"] != tc.want {
			t.Fatalf("begin %s: got %v, want login_reused %t", tc.body, data, tc.want)
		}
		var item opened
		select {
		case item = <-seen:
		case <-time.After(5 * time.Second):
			t.Fatalf("begin %s: the server browser was not started", tc.body)
		}
		if item.options.LoadStorageState != tc.want || item.found != tc.want {
			t.Fatalf("begin %s: the browser loads the login state %t, file in its directory %t; want %t %t",
				tc.body, item.options.LoadStorageState, item.found, tc.want, tc.want)
		}
		if tc.want && item.state != state {
			t.Fatalf("begin %s: the browser was given %q", tc.body, item.state)
		}
		// The status of the session tells the same.
		var last map[string]any
		for i := 0; i < 50; i++ {
			status, last = call(http.MethodGet, "/api/console/accounts/oauth/browser/"+flowID, "")
			if status == http.StatusOK && last["status"] == browserStageFailed {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if last == nil || last["status"] != browserStageFailed || last["login_reused"] != tc.want {
			t.Fatalf("status of %s: got %v, want a failed run with login_reused %t", tc.body, last, tc.want)
		}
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
			t.Fatalf("begin %s: the server browser was not released", tc.body)
		}
		if _, err := os.Stat(srv.fingerprints.workDir(flowID)); err == nil {
			t.Fatalf("begin %s: the working directory with the login state must be removed with the browser", tc.body)
		}
		if status, _ := call(http.MethodDelete, "/api/console/accounts/oauth/browser/"+flowID, ""); status != http.StatusNoContent {
			t.Fatalf("closing the window: got %d, want %d", status, http.StatusNoContent)
		}
	}
}
