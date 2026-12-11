package gateway

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Every Google account can keep a browser fingerprint in the same file format AIStudio2API uses, so one
// account can present the same device to Google in both services. A fingerprint copied from AIStudio2API
// is listed only when its file is complete; a name that is not a plain directory name is refused; the
// fingerprint an authorisation actually used is saved for its account afterwards.
func TestFingerprintStoreFiles(t *testing.T) {
	root := t.TempDir()
	f := newFingerprintStore(root)
	aisDir := filepath.Join(root, "fingerprints", "ais")
	valid := `{"os":"windows","screen":{"w":1920,"h":1080},"fonts":["Arial"]}`
	mustWrite(t, filepath.Join(aisDir, "alice@gmail.com", fingerprintFileName), valid)
	mustWrite(t, filepath.Join(aisDir, "bob@gmail.com", fingerprintFileName), `{"os":"windows","screen"`) // half written
	mustWrite(t, filepath.Join(aisDir, "-not a name", fingerprintFileName), valid)                        // not usable as a directory name here
	if err := os.MkdirAll(filepath.Join(aisDir, "carol@gmail.com"), 0o700); err != nil {                  // no file yet
		t.Fatalf("mkdir: %v", err)
	}

	if got := f.listAIS(); len(got) != 1 || got[0].Name != "alice@gmail.com" || got[0].UsedBy != "" {
		t.Fatalf("listAIS before use: got %+v, want only alice@gmail.com", got)
	}

	// An account that is authorised with a brand-new fingerprint does not take any AIStudio2API fingerprint.
	if err := f.prepare("flow_new", fingerprintSource{Source: "new"}, ""); err != nil {
		t.Fatalf("prepare new: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.workDir("flow_new"), fingerprintFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("prepare new must leave the working directory without a fingerprint, stat err=%v", err)
	}
	mustWrite(t, filepath.Join(f.workDir("flow_new"), fingerprintFileName), valid)
	if err := f.promote("flow_new", "acct_new", fingerprintSource{Source: "new"}); err != nil {
		t.Fatalf("promote new: %v", err)
	}
	f.removeWork("flow_new")
	if _, err := os.Stat(f.workDir("flow_new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removeWork: working directory still exists")
	}
	if !f.hasAccount("acct_new") {
		t.Fatalf("hasAccount(acct_new) = false after promote")
	}

	// The fingerprint of an AIStudio2API account is copied into the working directory byte for byte.
	if err := f.prepare("flow_ais", fingerprintSource{Source: "ais", Name: "alice@gmail.com"}, ""); err != nil {
		t.Fatalf("prepare ais: %v", err)
	}
	copied, err := os.ReadFile(filepath.Join(f.workDir("flow_ais"), fingerprintFileName))
	if err != nil || string(copied) != valid {
		t.Fatalf("copied fingerprint: err=%v body=%q", err, copied)
	}
	if err := f.promote("flow_ais", "acct_one", fingerprintSource{Source: "ais", Name: "alice@gmail.com"}); err != nil {
		t.Fatalf("promote ais: %v", err)
	}
	f.removeWork("flow_ais")
	got := f.listAIS()
	if len(got) != 1 || got[0].UsedBy != "acct_one" {
		t.Fatalf("listAIS after use: got %+v, want alice@gmail.com used by acct_one", got)
	}

	// Re-authorising that account reuses the fingerprint it was authorised with.
	if err := f.prepare("flow_again", fingerprintSource{Source: "account"}, "acct_one"); err != nil {
		t.Fatalf("prepare account: %v", err)
	}
	again, _ := os.ReadFile(filepath.Join(f.workDir("flow_again"), fingerprintFileName))
	if string(again) != valid {
		t.Fatalf("account fingerprint changed: %q", again)
	}
	// Doing so keeps the note of where that fingerprint came from, so it is still listed as the one in use.
	if err := f.promote("flow_again", "acct_one", fingerprintSource{Source: "account"}); err != nil {
		t.Fatalf("promote account again: %v", err)
	}
	if got := f.listAIS(); len(got) != 1 || got[0].UsedBy != "acct_one" {
		t.Fatalf("listAIS after re-authorising with the same fingerprint: got %+v, want alice@gmail.com still used by acct_one", got)
	}
	f.removeWork("flow_again")

	// Names are used as directory names only; anything else, and every incomplete or missing file, is refused.
	for _, bad := range []fingerprintSource{
		{Source: "ais", Name: "../alice@gmail.com"},
		{Source: "ais", Name: "alice@gmail.com/x"},
		{Source: "ais", Name: "bob@gmail.com"}, // half written
		{Source: "ais", Name: "carol@gmail.com"},
		{Source: "ais", Name: "nobody@gmail.com"},
		{Source: "account"}, // the account has no fingerprint
		{Source: "shop", Name: "alice@gmail.com"},
	} {
		if err := f.prepare("flow_bad", bad, "acct_missing"); err == nil {
			t.Fatalf("prepare %+v: succeeded, want an error", bad)
		}
	}
	if err := f.prepare("flow_bad", fingerprintSource{Source: "account"}, "acct_one"); err != nil {
		t.Fatalf("prepare existing account: %v", err)
	}
	f.removeWork("flow_bad")
	f.removeWork("flow_again")

	var source fingerprintSource
	data, err := os.ReadFile(filepath.Join(root, "fingerprints", "accounts", "acct_one", "source.json"))
	if err != nil || json.Unmarshal(data, &source) != nil || source != (fingerprintSource{Source: "ais", Name: "alice@gmail.com"}) {
		t.Fatalf("saved source: err=%v body=%q", err, data)
	}
	// File permissions are a Unix notion; the service only runs on Linux servers.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, "fingerprints", "accounts", "acct_one", fingerprintFileName))
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("fingerprint file must be readable by its owner only: err=%v mode=%v", err, info)
		}
	}
	// Removing the account removes its fingerprint as well; anything but a plain account id is ignored.
	f.removeAccount("../" + "accounts")
	if !f.hasAccount("acct_one") {
		t.Fatalf("removeAccount with a path must leave the stored fingerprints alone")
	}
	f.removeAccount("acct_one")
	if f.hasAccount("acct_one") {
		t.Fatalf("removeAccount: the fingerprint of the removed account is still there")
	}
}

// Working directories left behind by a previous run are removed when the service starts: no authorisation is
// in progress at that moment, so nothing kept in them is needed any more.
func TestFingerprintStoreRemovesStaleWork(t *testing.T) {
	f := newFingerprintStore(t.TempDir())
	mustWrite(t, filepath.Join(f.workDir("flow_old"), fingerprintFileName), `{"os":"windows"}`)
	f.removeStaleWork()
	if _, err := os.Stat(filepath.Join(f.root, "work")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale working directories must be removed at start")
	}
}

// The login state AIStudio2API keeps for an account is copied next to the fingerprints, so the server browser is
// already signed in when that account is authorised here. It is offered only when its file is complete, it reaches
// the browser through the working directory of that one authorisation, and it is gone with it.
func TestLoginStateFromAIStudio(t *testing.T) {
	root := t.TempDir()
	f := newFingerprintStore(root)
	fingerprints := filepath.Join(root, "fingerprints", "ais")
	logins := filepath.Join(root, "logins", "ais")
	const state = `{"cookies":[{"name":"SID","value":"s3cret","domain":".google.com","path":"/","secure":true}],"origins":[]}`
	for _, name := range []string{"alice@gmail.com", "bob@gmail.com", "carol@gmail.com"} {
		mustWrite(t, filepath.Join(fingerprints, name, fingerprintFileName), `{"os":"windows"}`)
	}
	mustWrite(t, filepath.Join(logins, "alice@gmail.com", loginStateFileName), state)
	mustWrite(t, filepath.Join(logins, "alice@gmail.com", loginSourceFileName), `{"proxy":"http://user:***@127.0.0.1:28201"}`)
	mustWrite(t, filepath.Join(logins, "carol@gmail.com", loginStateFileName), `{"cookies":[`) // still being written
	mustWrite(t, filepath.Join(logins, "dave@gmail.com", loginStateFileName), state)           // no fingerprint to go with it
	mustWrite(t, filepath.Join(fingerprints, "erin@gmail.com", fingerprintFileName), `{"os":"windows"}`)
	mustWrite(t, filepath.Join(logins, "erin@gmail.com", loginStateFileName), `[]`) // JSON, but not a login state
	// A file larger than the limit is not taken for a login state (a sparse file: it needs no disk space).
	mustWrite(t, filepath.Join(fingerprints, "frank@gmail.com", fingerprintFileName), `{"os":"windows"}`)
	if err := os.MkdirAll(filepath.Join(logins, "frank@gmail.com"), 0o700); err != nil {
		t.Fatalf("mkdir oversize login state: %v", err)
	}
	oversize, err := os.OpenFile(filepath.Join(logins, "frank@gmail.com", loginStateFileName), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("create oversize login state: %v", err)
	}
	if err := oversize.Truncate(loginStateMaxBytes + 1); err != nil {
		t.Fatalf("enlarge oversize login state: %v", err)
	}
	oversize.Close()

	listed := f.listAIS()
	if len(listed) != 5 {
		t.Fatalf("listed fingerprints: got %+v, want five", listed)
	}
	for _, item := range listed {
		wantLogin, wantExit := item.Name == "alice@gmail.com", ""
		if wantLogin {
			wantExit = "http://user:***@127.0.0.1:28201"
		}
		if item.LoginState != wantLogin || item.LoginExit != wantExit {
			t.Fatalf("listed %s: login state %t exit %q, want %t %q", item.Name, item.LoginState, item.LoginExit, wantLogin, wantExit)
		}
	}

	for _, tc := range []struct{ flow, name string }{{"flow_alice", "alice@gmail.com"}, {"flow_bob", "bob@gmail.com"}} {
		if err := f.prepare(tc.flow, fingerprintSource{Source: "ais", Name: tc.name}, ""); err != nil {
			t.Fatalf("prepare %s: %v", tc.flow, err)
		}
	}
	for _, tc := range []struct {
		flow, name string
		want       bool
	}{
		{"flow_alice", "alice@gmail.com", true},
		{"flow_bob", "bob@gmail.com", false},     // this account has no login state here
		{"flow_alice", "carol@gmail.com", false}, // still being written over in AIStudio2API
		{"flow_alice", "erin@gmail.com", false},  // JSON, but not a login state
		{"flow_alice", "frank@gmail.com", false}, // larger than the limit
		{"flow_alice", "../alice@gmail.com", false},
		{"flow_alice", "", false},
	} {
		got, err := f.prepareLogin(tc.flow, tc.name)
		if err != nil || got != tc.want {
			t.Fatalf("prepareLogin(%s, %q): got %t, %v; want %t", tc.flow, tc.name, got, err, tc.want)
		}
	}

	copied, err := os.ReadFile(filepath.Join(f.workDir("flow_alice"), loginStateFileName))
	if err != nil || string(copied) != state {
		t.Fatalf("login state handed to the browser: err=%v body=%q", err, copied)
	}
	// File permissions are a Unix notion; the service only runs on Linux servers.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(f.workDir("flow_alice"), loginStateFileName))
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("login state must be readable by its owner only: err=%v mode=%v", err, info)
		}
	}
	if _, err := os.Stat(filepath.Join(f.workDir("flow_bob"), loginStateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an account without a login state must not get one, err=%v", err)
	}
	f.removeWork("flow_alice")
	if _, err := os.Stat(f.workDir("flow_alice")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removeWork: the working directory with the login state still exists")
	}
	// The file can break between the listing and the start of an authorisation. What was checked is what gets
	// copied, so a broken one is left out and the browser starts from the sign-in page instead of failing on it.
	mustWrite(t, filepath.Join(logins, "alice@gmail.com", loginStateFileName), `{"cookies":[`)
	if got, err := f.prepareLogin("flow_late", "alice@gmail.com"); err != nil || got {
		t.Fatalf("a login state that broke after the listing must not be handed over: got %t, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(f.workDir("flow_late"), loginStateFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nothing may be written for a broken login state, err=%v", err)
	}
}

func mustWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
