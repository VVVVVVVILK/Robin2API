package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
)

// The console lists the exits of the host's node bridge from an operator-written file. The file only supplies
// names and loopback ports (the proxy address is built from the port, so the file cannot send an account to an
// arbitrary host). Entries that cannot be used are dropped one by one, a file that is missing, half written,
// unreadable or too large counts as "no list", long texts are shortened, and the console session is required.
func TestEgressNodesList(t *testing.T) {
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	srv := NewServer(engine.New(st, proxy.NewDialer("")))
	defer srv.CloseFlows()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/console/egress/nodes")
	if err != nil {
		t.Fatalf("anonymous GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous GET: got %d, want %d", resp.StatusCode, http.StatusUnauthorized)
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

	call := func(method string, withCSRF bool) (int, http.Header, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+"/api/console/egress/nodes", nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		if withCSRF {
			req.Header.Set("X-CSRF-Token", setupData.CSRFToken)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s failed: %v", method, err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		return res.StatusCode, res.Header, body
	}
	nodesOf := func(body map[string]any) []map[string]any {
		t.Helper()
		raw, _ := body["nodes"].([]any)
		out := make([]map[string]any, 0, len(raw))
		for _, item := range raw {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	path := filepath.Join(t.TempDir(), "nodes.json")
	writeList := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("writing the list file: %v", err)
		}
	}

	// 1. No list configured, or the list the bridge will write does not exist yet: both mean "not available".
	if status, _, body := call(http.MethodGet, true); status != http.StatusOK || body["available"] != false || len(nodesOf(body)) != 0 {
		t.Fatalf("without a list file: status=%d body=%v", status, body)
	}
	srv.EgressNodesFile = filepath.Join(t.TempDir(), "missing.json")
	if status, _, body := call(http.MethodGet, true); status != http.StatusOK || body["available"] != false {
		t.Fatalf("missing list file: status=%d body=%v", status, body)
	}

	// 2. GET and HEAD serve the list (HEAD without a body); another method is refused, and only after the CSRF check.
	if status, _, _ := call(http.MethodHead, true); status != http.StatusOK {
		t.Fatalf("HEAD: got %d, want %d", status, http.StatusOK)
	}
	if status, _, _ := call(http.MethodPost, false); status != http.StatusForbidden {
		t.Fatalf("POST without the CSRF token: got %d, want %d", status, http.StatusForbidden)
	}
	if status, header, _ := call(http.MethodPost, true); status != http.StatusMethodNotAllowed || header.Get("Allow") != http.MethodGet {
		t.Fatalf("POST: got %d (Allow %q), want %d", status, header.Get("Allow"), http.StatusMethodNotAllowed)
	}

	// 3. Usable entries next to broken ones of every kind: only the broken ones are dropped.
	writeList(`{"updated_at":" 2026-12-11 11:00:00 ","nodes":[
	  {"name":"US-Residential","port":28201,"proxy":"http://elsewhere.test:1","place":"Palo Alto / US","country":"US","google_ok":true,"source":"residential"},
	  {"name":"HK 01","port":28202,"place":"Hong Kong / HK","country":"HK","google_ok":false},
	  {"name":"","port":28203},
	  {"name":"port zero","port":0},
	  {"name":"port too high","port":70000},
	  {"name":"line\nbreak","port":28204},
	  {"name":"port as text","port":"28205"},
	  {"name":"port as fraction","port":28206.0},
	  {"name":123,"port":28207},
	  {"name":"flag as text","port":28208,"google_ok":"true"},
	  {"port":28209},
	  "not an object"
	]}`)
	srv.EgressNodesFile = path
	status, _, body := call(http.MethodGet, true)
	nodes := nodesOf(body)
	if status != http.StatusOK || body["available"] != true || body["updated_at"] != "2026-12-11 11:00:00" || len(nodes) != 2 {
		t.Fatalf("with the list file: status=%d body=%v", status, body)
	}
	if nodes[0]["name"] != "US-Residential" || nodes[0]["port"] != float64(28201) || nodes[0]["google_ok"] != true {
		t.Fatalf("first node: %v", nodes[0])
	}
	if nodes[0]["proxy"] != "http://127.0.0.1:28201" {
		t.Fatalf("the proxy address must be built from the port, got %v", nodes[0]["proxy"])
	}
	if nodes[1]["name"] != "HK 01" || nodes[1]["google_ok"] != false || nodes[1]["proxy"] != "http://127.0.0.1:28202" {
		t.Fatalf("second node: %v", nodes[1])
	}

	// 4. Long texts are shortened before they are echoed to the console.
	writeList(`{"updated_at":"` + strings.Repeat("u", 60) + `","nodes":[{"name":"` + strings.Repeat("长", 200) + `","port":28210,"place":"` +
		strings.Repeat("p", 200) + `","country":"` + strings.Repeat("C", 20) + `","source":"` + strings.Repeat("s", 60) + `"}]}`)
	_, _, body = call(http.MethodGet, true)
	nodes = nodesOf(body)
	if len(nodes) != 1 {
		t.Fatalf("single long node: %v", body)
	}
	name, _ := nodes[0]["name"].(string)
	place, _ := nodes[0]["place"].(string)
	source, _ := nodes[0]["source"].(string)
	updatedAt, _ := body["updated_at"].(string)
	if len([]rune(name)) != 120 || len([]rune(place)) != 120 || nodes[0]["country"] != "CCCCCCCC" || len([]rune(source)) != 40 || len([]rune(updatedAt)) != 40 {
		t.Fatalf("texts must be shortened to 120/120/8/40/40 characters, got %d/%d/%d/%d/%d",
			len([]rune(name)), len([]rune(place)), len(nodes[0]["country"].(string)), len([]rune(source)), len([]rune(updatedAt)))
	}

	// 5. A list that is half written, not JSON, of the wrong shape, unreadable or far too large is "not available".
	for name, content := range map[string]string{
		"half written":  `{"updated_at":"2026-12-11 11:00:00","nodes":[{"name":"A","po`,
		"not JSON":      "exit nodes: none",
		"wrong shape":   `{"nodes":{"a":1}}`,
		"no node array": `[{"name":"A","port":28201}]`,
	} {
		writeList(content)
		if status, _, body := call(http.MethodGet, true); status != http.StatusOK || body["available"] != false || len(nodesOf(body)) != 0 {
			t.Fatalf("%s list: status=%d body=%v", name, status, body)
		}
	}
	srv.EgressNodesFile = t.TempDir() // a directory cannot be read as the list
	if status, _, body := call(http.MethodGet, true); status != http.StatusOK || body["available"] != false || len(nodesOf(body)) != 0 {
		t.Fatalf("unreadable list: status=%d body=%v", status, body)
	}
	big := filepath.Join(t.TempDir(), "big.json")
	if err := os.WriteFile(big, bytes.Repeat([]byte(" "), (1<<20)+16), 0o644); err != nil {
		t.Fatalf("writing the oversized list: %v", err)
	}
	srv.EgressNodesFile = big
	if status, _, body := call(http.MethodGet, true); status != http.StatusOK || body["available"] != false || len(nodesOf(body)) != 0 {
		t.Fatalf("oversized list: status=%d body=%v", status, body)
	}

	// 6. The number of exits offered at once is bounded.
	var list strings.Builder
	list.WriteString(`{"nodes":[`)
	for i := 0; i < 205; i++ {
		if i > 0 {
			list.WriteString(",")
		}
		fmt.Fprintf(&list, `{"name":"N%d","port":%d}`, i, 28201+i%50)
	}
	list.WriteString("]}")
	writeList(list.String())
	srv.EgressNodesFile = path
	if _, _, body = call(http.MethodGet, true); len(nodesOf(body)) != 200 {
		t.Fatalf("the list must be bounded to 200 exits, got %d", len(nodesOf(body)))
	}
}
