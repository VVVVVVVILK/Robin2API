package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/browserid"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// fakeWebBrowser stands in for the server browser: it records what it was opened with and answers the export
// with prepared data.
type fakeWebBrowser struct {
	mu        sync.Mutex
	options   browserid.Options
	navigated []string
	page      string
	exported  []byte
	exportErr error
	closed    atomic.Bool
}

func (b *fakeWebBrowser) Navigate(ctx context.Context, rawURL string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.navigated = append(b.navigated, rawURL)
	return nil
}

func (b *fakeWebBrowser) CurrentURL(ctx context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.page, nil
}

func (b *fakeWebBrowser) Evaluate(ctx context.Context, expression string) (any, error) {
	return nil, nil
}

func (b *fakeWebBrowser) Close() error {
	b.closed.Store(true)
	return nil
}

func (b *fakeWebBrowser) ExportStorageStateJSON(ctx context.Context) ([]byte, string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.exported, b.page, b.exportErr
}

func (b *fakeWebBrowser) visits() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.navigated...)
}

// newWebLoginServer prepares a server whose console is signed in, with the server browser available and one
// AIStudio2API fingerprint that comes with a login state.
func newWebLoginServer(t *testing.T) (*Server, func(string, string, string) (int, map[string]any), string) {
	t.Helper()
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	t.Cleanup(srv.CloseFlows)
	call := consoleCaller(t, srv)
	binary := filepath.Join(t.TempDir(), "camoufox-bin")
	mustWrite(t, binary, "#!/bin/sh\nexit 0\n")
	srv.CamoufoxPath = binary
	dataDir := st.DataDir()
	mustWrite(t, filepath.Join(dataDir, "fingerprints", "ais", "alice@gmail.com", fingerprintFileName), `{"os":"windows"}`)
	mustWrite(t, filepath.Join(dataDir, "logins", "ais", "alice@gmail.com", loginStateFileName),
		`{"cookies":[{"name":"SID","value":"g-account","domain":".google.com","path":"/","expires":4102444800,"httpOnly":true,"secure":true}],"origins":[]}`)
	return srv, call, dataDir
}

func waitWebStage(t *testing.T, call func(string, string, string) (int, map[string]any), id, stage string) map[string]any {
	t.Helper()
	var last map[string]any
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		status, data := call(http.MethodGet, "/api/console/weblogin/"+id, "")
		last = data
		if status == http.StatusOK && data["status"] == stage {
			return data
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("web login %s did not reach stage %q: %v", id, stage, last)
	return nil
}

func waitBrowserSlot(t *testing.T, srv *Server) {
	t.Helper()
	busy := "still set"
	for i := 0; i < 500 && busy != ""; i++ {
		srv.browserMu.Lock()
		busy = srv.browserBusy
		srv.browserMu.Unlock()
		if busy != "" {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if busy != "" {
		t.Fatalf("the server browser slot was not released (busy=%q)", busy)
	}
}

// The exported data of a browser that was opened with the Google login state and then signed in to X.
const webLoginExport = `{"cookies":[
 {"name":"SID","value":"g-account","domain":".google.com","path":"/","expires":4102444800,"httpOnly":true,"secure":true,"sameSite":"None"},
 {"name":"__Secure-1PSID","value":"g-account","domain":".google.com","path":"/","expires":4102444800,"httpOnly":true,"secure":true,"sameSite":"None"},
 {"name":"auth_token","value":"x-secret","domain":".x.com","path":"/","expires":4102444800,"httpOnly":true,"secure":true,"sameSite":"None"},
 {"name":"ct0","value":"x-csrf","domain":".x.com","path":"/","expires":-1,"httpOnly":false,"secure":true,"sameSite":"Lax"},
 {"name":"guest_id","value":"t","domain":".twitter.com","path":"/","expires":4102444800,"httpOnly":false,"secure":true,"sameSite":"Lax"}],
 "origins":[{"origin":"https://x.com","localStorage":[{"name":"dmc","value":"1"}]},
 {"origin":"https://accounts.google.com","localStorage":[{"name":"gs","value":"x"}]}]}`

// Opening a page in the server browser uses the chosen fingerprint, its login state and the exit; saving keeps
// only the login state of the page's own site, in a file only the service user can read.
func TestWebLoginSavesOnlyTheSitesLoginState(t *testing.T) {
	srv, call, dataDir := newWebLoginServer(t)

	var browser fakeWebBrowser
	browser.page = "https://x.com/home"
	browser.exported = []byte(webLoginExport)
	stateInWork := ""
	previousOpen := openWebLoginBrowser
	t.Cleanup(func() { openWebLoginBrowser = previousOpen })
	openWebLoginBrowser = func(ctx context.Context, options browserid.Options) (webLoginBrowser, error) {
		browser.mu.Lock()
		browser.options = options
		browser.mu.Unlock()
		data, err := os.ReadFile(filepath.Join(options.AccountDir, browserid.StorageStateFile))
		stateInWork = string(data)
		if err != nil {
			stateInWork = ""
		}
		return &browser, nil
	}

	const begin = "/api/console/weblogin/begin"
	status, data := call(http.MethodPost, begin, `{"url":"https://x.com/i/flow/signup","fingerprint":{"source":"ais","name":"alice@gmail.com"}}`)
	if status != http.StatusOK {
		t.Fatalf("begin: got %d %v", status, data)
	}
	id, _ := data["id"].(string)
	if id == "" || data["login_reused"] != true {
		t.Fatalf("begin: got %v, want an id and login_reused true", data)
	}
	open := waitWebStage(t, call, id, webStageOpen)
	if open["url"] != "https://x.com/i/flow/signup" || open["saved_to"] != "" || open["cookies"] != float64(0) {
		t.Fatalf("open status: %v", open)
	}
	if visits := browser.visits(); len(visits) != 1 || visits[0] != "https://x.com/i/flow/signup" {
		t.Fatalf("the browser was sent to %v", visits)
	}
	if browser.options.AccountDir != srv.fingerprints.workDir(id) || !browser.options.LoadStorageState || browser.options.Proxy != "" {
		t.Fatalf("browser options: account dir %q (work dir %q), login state %t, proxy %q",
			browser.options.AccountDir, srv.fingerprints.workDir(id), browser.options.LoadStorageState, browser.options.Proxy)
	}
	if !strings.Contains(stateInWork, "g-account") {
		t.Fatalf("the browser's working directory holds %q, want the copy of the AIStudio2API login state", stateInWork)
	}

	// While this window is open no other server browser can be started, Google authorisation included.
	if status, data = call(http.MethodPost, "/api/console/accounts/oauth/browser/begin", `{"fingerprint":{"source":"new"}}`); status != http.StatusConflict || data["error"].(map[string]any)["code"] != "ROBIN_BROWSER_BUSY" {
		t.Fatalf("authorising while a page is open: got %d %v, want 409 ROBIN_BROWSER_BUSY", status, data)
	}

	if status, data = call(http.MethodPost, "/api/console/weblogin/"+id+"/save", ""); status != http.StatusAccepted {
		t.Fatalf("save: got %d %v", status, data)
	}
	done := waitWebStage(t, call, id, webStageDone)
	const saved = "weblogins/x.com/alice@gmail.com/storage-state.json"
	if done["saved_to"] != saved || done["cookies"] != float64(2) || done["error"] != nil {
		t.Fatalf("done status: %v", done)
	}
	if visits := browser.visits(); len(visits) != 2 || !strings.HasPrefix(visits[1], "data:text/html") {
		t.Fatalf("after saving the browser should show the notice page, it was sent to %v", visits)
	}
	waitBrowserSlot(t, srv)
	for !browser.closed.Load() {
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(srv.fingerprints.workDir(id)); err == nil {
		t.Fatalf("the working directory with the copy of the login state must be removed with the browser")
	}

	path := filepath.Join(dataDir, "weblogins", "x.com", "alice@gmail.com", loginStateFileName)
	savedData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("saved login state: %v", err)
	}
	var state struct {
		Cookies []struct {
			Name, Domain, Value string
		}
		Origins []struct {
			Origin string
		}
	}
	if err := json.Unmarshal(savedData, &state); err != nil {
		t.Fatalf("saved login state is not JSON: %v", err)
	}
	if len(state.Cookies) != 2 || state.Cookies[0].Name != "auth_token" || state.Cookies[1].Name != "ct0" {
		t.Fatalf("saved cookies: %+v, want only the two of x.com", state.Cookies)
	}
	if strings.Contains(string(savedData), "google") || strings.Contains(string(savedData), "g-account") {
		t.Fatalf("the Google login state must not be saved a second time: %s", savedData)
	}
	if len(state.Origins) != 1 || state.Origins[0].Origin != "https://x.com" {
		t.Fatalf("saved origins: %+v, want only https://x.com", state.Origins)
	}
	if runtime.GOOS != "windows" {
		for _, directory := range []string{"weblogins", filepath.Join("weblogins", "x.com"), filepath.Join("weblogins", "x.com", "alice@gmail.com")} {
			if info, err := os.Stat(filepath.Join(dataDir, directory)); err != nil || info.Mode().Perm() != 0o700 {
				t.Fatalf("%s: mode %v err %v, want 0700", directory, info.Mode().Perm(), err)
			}
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("saved login state: mode %v err %v, want 0600", info.Mode().Perm(), err)
		}
	}
	noteData, err := os.ReadFile(filepath.Join(filepath.Dir(path), webSourceFileName))
	if err != nil || !strings.Contains(string(noteData), `"account":"alice@gmail.com"`) || strings.Contains(string(noteData), "g-account") {
		t.Fatalf("note next to the saved login state: %s err %v", noteData, err)
	}

	// The finished opening stays readable until its window is closed.
	if status, data = call(http.MethodGet, "/api/console/weblogin/"+id, ""); status != http.StatusOK || data["status"] != webStageDone {
		t.Fatalf("status after saving: got %d %v", status, data)
	}
	if status, _ = call(http.MethodDelete, "/api/console/weblogin/"+id, ""); status != http.StatusNoContent {
		t.Fatalf("closing the window: got %d, want %d", status, http.StatusNoContent)
	}
	if status, _ = call(http.MethodGet, "/api/console/weblogin/"+id, ""); status != http.StatusNotFound {
		t.Fatalf("status of a closed window: got %d, want %d", status, http.StatusNotFound)
	}
	// A finished opening is not reported as running, so a reloaded page does not reopen its window.
	if running := srv.runningWebLogin(); running != nil {
		t.Fatalf("runningWebLogin after the window was closed: %v", running)
	}
}

// Closing the window without saving keeps nothing: no file is written and the working copy of the login state
// is removed.
func TestWebLoginCloseSavesNothing(t *testing.T) {
	srv, call, dataDir := newWebLoginServer(t)
	browser := &fakeWebBrowser{page: "https://x.com/home", exported: []byte(webLoginExport)}
	previousOpen := openWebLoginBrowser
	t.Cleanup(func() { openWebLoginBrowser = previousOpen })
	openWebLoginBrowser = func(ctx context.Context, options browserid.Options) (webLoginBrowser, error) { return browser, nil }

	status, data := call(http.MethodPost, "/api/console/weblogin/begin", `{"url":"https://x.com/i/flow/signup","fingerprint":{"source":"ais","name":"alice@gmail.com"},"reuse_login":false}`)
	if status != http.StatusOK || data["login_reused"] != false {
		t.Fatalf("begin without the login state: got %d %v", status, data)
	}
	id, _ := data["id"].(string)
	waitWebStage(t, call, id, webStageOpen)
	if browser.options.LoadStorageState {
		t.Fatalf("the browser was started with a login state although it was not asked for")
	}
	if status, _ = call(http.MethodDelete, "/api/console/weblogin/"+id, ""); status != http.StatusNoContent {
		t.Fatalf("closing the window: got %d, want %d", status, http.StatusNoContent)
	}
	waitBrowserSlot(t, srv)
	if _, err := os.Stat(filepath.Join(dataDir, webLoginDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("closing the window must not save anything (stat %s: %v)", webLoginDirName, err)
	}
	if _, err := os.Stat(srv.fingerprints.workDir(id)); err == nil {
		t.Fatalf("the working directory must be removed with the browser")
	}
	if status, data = call(http.MethodPost, "/api/console/weblogin/"+id+"/save", ""); status != http.StatusNotFound {
		t.Fatalf("saving in a closed window: got %d %v, want %d", status, data, http.StatusNotFound)
	}
}

// When the site left no login information, the window stays open and says why, so the operator can sign in
// first and save again.
func TestWebLoginSaveFailureKeepsTheWindowOpen(t *testing.T) {
	_, call, dataDir := newWebLoginServer(t)
	browser := &fakeWebBrowser{page: "https://x.com/home", exportErr: errors.New("隔离浏览器没有可导出的 Cookie")}
	previousOpen := openWebLoginBrowser
	t.Cleanup(func() { openWebLoginBrowser = previousOpen })
	openWebLoginBrowser = func(ctx context.Context, options browserid.Options) (webLoginBrowser, error) { return browser, nil }

	status, data := call(http.MethodPost, "/api/console/weblogin/begin", `{"url":"https://x.com/","fingerprint":{"source":"ais","name":"alice@gmail.com"}}`)
	if status != http.StatusOK {
		t.Fatalf("begin: got %d %v", status, data)
	}
	id, _ := data["id"].(string)
	waitWebStage(t, call, id, webStageOpen)
	if status, _ = call(http.MethodPost, "/api/console/weblogin/"+id+"/save", ""); status != http.StatusAccepted {
		t.Fatalf("save: got %d, want %d", status, http.StatusAccepted)
	}
	reopened := waitWebStage(t, call, id, webStageOpen)
	if !strings.Contains(reopened["message"].(string), "没有保存成") {
		t.Fatalf("status after a failed save: %v, want the window open again with the reason", reopened)
	}
	if browser.closed.Load() {
		t.Fatalf("the window must stay open after a failed save")
	}
	if _, err := os.Stat(filepath.Join(dataDir, webLoginDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed save must not leave a file behind (stat %s: %v)", webLoginDirName, err)
	}
	if status, _ = call(http.MethodDelete, "/api/console/weblogin/"+id, ""); status != http.StatusNoContent {
		t.Fatalf("closing the window: got %d, want %d", status, http.StatusNoContent)
	}
}

// Wrong addresses, fingerprints that are not an existing one, and a busy or missing server browser are
// answered before anything is started.
func TestWebLoginBeginRejectsBadRequests(t *testing.T) {
	srv, call, _ := newWebLoginServer(t)
	const alice = `"fingerprint":{"source":"ais","name":"alice@gmail.com"}`
	for _, tc := range []struct {
		body string
		code string
	}{
		{`{"url":"ftp://x.com/",` + alice + `}`, "ROBIN_WEBLOGIN_URL_INVALID"},
		{`{"url":"javascript:alert(1)",` + alice + `}`, "ROBIN_WEBLOGIN_URL_INVALID"},
		{`{"url":"https://user:pass@x.com/",` + alice + `}`, "ROBIN_WEBLOGIN_URL_INVALID"},
		{`{` + alice + `}`, "ROBIN_WEBLOGIN_URL_INVALID"},
		{`{"url":"https://x.com/"}`, "ROBIN_WEBLOGIN_FINGERPRINT_REQUIRED"},
		{`{"url":"https://x.com/","fingerprint":{"source":"new"}}`, "ROBIN_WEBLOGIN_FINGERPRINT_REQUIRED"},
		{`{"url":"https://x.com/","fingerprint":{"source":"account"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"url":"https://x.com/","fingerprint":{"source":"ais","name":"nobody@gmail.com"}}`, "ROBIN_FINGERPRINT_MISSING"},
		{`{"url":"https://x.com/","fingerprint":{"source":"ais"}}`, "ROBIN_FINGERPRINT_REQUIRED"},
		{`{"url":"https://x.com/","fingerprint":{"source":"other"}}`, "ROBIN_WEBLOGIN_FINGERPRINT_REQUIRED"},
		{`{not json`, "ROBIN_WEBLOGIN_REQUEST_INVALID"},
	} {
		status, data := call(http.MethodPost, "/api/console/weblogin/begin", tc.body)
		failure, _ := data["error"].(map[string]any)
		if status != http.StatusBadRequest || failure["code"] != tc.code {
			t.Fatalf("begin %s: got %d %v, want 400 %s", tc.body, status, data, tc.code)
		}
	}
	if status, _ := call(http.MethodGet, "/api/console/weblogin/begin", ""); status != http.StatusMethodNotAllowed {
		t.Fatalf("GET begin: got %d, want %d", status, http.StatusMethodNotAllowed)
	}
	// Another server browser is running.
	srv.browserMu.Lock()
	srv.browserBusy = "some-flow"
	srv.browserMu.Unlock()
	if status, data := call(http.MethodPost, "/api/console/weblogin/begin", `{"url":"https://x.com/",`+alice+`}`); status != http.StatusConflict {
		t.Fatalf("begin while another browser runs: got %d %v, want 409", status, data)
	}
	srv.browserMu.Lock()
	srv.browserBusy = ""
	srv.browserMu.Unlock()
	// The server browser is not configured.
	previous := srv.CamoufoxPath
	srv.CamoufoxPath = ""
	status, data := call(http.MethodPost, "/api/console/weblogin/begin", `{"url":"https://x.com/",`+alice+`}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("begin without a server browser: got %d %v, want 503", status, data)
	}
	srv.CamoufoxPath = previous
	// Nothing is open: its status and its window are not found.
	if status, _ = call(http.MethodGet, "/api/console/weblogin/nope", ""); status != http.StatusNotFound {
		t.Fatalf("status of an unknown window: got %d, want %d", status, http.StatusNotFound)
	}
	if status, _ = call(http.MethodPost, "/api/console/weblogin/nope/save", ""); status != http.StatusNotFound {
		t.Fatalf("save in an unknown window: got %d, want %d", status, http.StatusNotFound)
	}
}

func TestFilterLoginState(t *testing.T) {
	for _, tc := range []struct {
		name     string
		host     string
		data     string
		cookies  []string
		origins  int
		wantFail bool
	}{
		{name: "the site's cookies stay, other sites go", host: "x.com", data: webLoginExport, cookies: []string{"auth_token", "ct0"}, origins: 1},
		{name: "nothing of this site", host: "x.com", data: `{"cookies":[{"name":"SID","value":"g","domain":".google.com","path":"/"}],"origins":[]}`, wantFail: true},
		{name: "under a second-level suffix", host: "www.shop.x.co.uk", data: `{"cookies":[{"name":"a","value":"1","domain":".x.co.uk","path":"/"},{"name":"b","value":"2","domain":".co.uk","path":"/"},{"name":"c","value":"3","domain":".www.shop.x.co.uk","path":"/"}],"origins":[]}`, cookies: []string{"a", "c"}},
		{name: "an address", host: "127.0.0.1", data: `{"cookies":[{"name":"sid","value":"1","domain":"127.0.0.1","path":"/"},{"name":"other","value":"2","domain":"x.com","path":"/"}],"origins":[]}`, cookies: []string{"sid"}},
		{name: "not the expected format", host: "x.com", data: `[1,2]`, wantFail: true},
	} {
		kept, count, err := filterLoginState([]byte(tc.data), tc.host)
		if tc.wantFail {
			var saveErr *webSaveError
			if err == nil || !errors.As(err, &saveErr) {
				t.Fatalf("%s: got err %v, want an error the operator can act on", tc.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var state struct {
			Cookies []struct{ Name string }
			Origins []json.RawMessage
		}
		if err := json.Unmarshal(kept, &state); err != nil {
			t.Fatalf("%s: saved data is not JSON: %v", tc.name, err)
		}
		if count != len(tc.cookies) || len(state.Cookies) != len(tc.cookies) {
			t.Fatalf("%s: kept %d cookies (%v), want %v", tc.name, count, state.Cookies, tc.cookies)
		}
		for i, name := range tc.cookies {
			if state.Cookies[i].Name != name {
				t.Fatalf("%s: cookie %d is %q, want %q", tc.name, i, state.Cookies[i].Name, name)
			}
		}
		if len(state.Origins) != tc.origins {
			t.Fatalf("%s: kept %d origins, want %d", tc.name, len(state.Origins), tc.origins)
		}
	}
}

func TestSiteRootAndSiteName(t *testing.T) {
	for host, want := range map[string]string{
		"x.com": "x.com", "www.aistudio.google.com": "google.com", "shop.x.co.uk": "x.co.uk", "www.gov.uk": "www.gov.uk",
		"127.0.0.1": "127.0.0.1", "localhost": "localhost", "X.COM.": "x.com",
	} {
		if got := siteRoot(host); got != want {
			t.Fatalf("siteRoot(%q) = %q, want %q", host, got, want)
		}
	}
	for host, want := range map[string]string{"x.com": "x.com", "X.COM": "x.com", "www.aistudio.google.com": "www.aistudio.google.com", "127.0.0.1": "127.0.0.1"} {
		got, err := webSiteName(host)
		if err != nil || got != want {
			t.Fatalf("webSiteName(%q) = %q, %v; want %q", host, got, err, want)
		}
	}
	for _, host := range []string{"", "::1", "-x.com", "x..com", "a/b"} {
		if got, err := webSiteName(host); err == nil {
			t.Fatalf("webSiteName(%q) = %q, want an error", host, got)
		}
	}
}
