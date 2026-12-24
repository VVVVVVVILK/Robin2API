package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"

	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func v4Frame(convID, text, attr string, mode uint64, completed bool) []byte {
	modelResp := wire.Concat(
		wire.FieldString(1, "resp-1"),
		wire.FieldBytes(2, wire.FieldString(1, text)),
	)
	parts := [][]byte{
		wire.FieldBytes(1, modelResp),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, convID), wire.FieldString(2, "req-1"))),
		wire.FieldString(30, attr),
		wire.FieldVarint(41, mode),
		wire.FieldVarint(42, 2),
	}
	if completed {
		parts = append(parts, wire.FieldVarint(9, 1))
	}
	clientResp := wire.Concat(parts...)
	cont := wire.Concat(wire.FieldString(1, convID), wire.FieldBytes(2, []byte("tok-1")))
	outer := wire.Concat(
		wire.FieldBytes(1003, wire.FieldBytes(1, clientResp)),
		wire.FieldBytes(1014, wire.FieldBytes(1, cont)),
	)
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func TestV4LargeHistory(t *testing.T) {
	e := newDCTestEnv(t)
	_, err := e.st.UpdateSettings(func(c *store.Settings) error { c.PrefixCacheEnabled = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(404)
			return
		}
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.Write(v4Frame("conv-big", "ack", "Gemini Neon", 3, true))
	}))
	defer upstream.Close()
	e.eng.RobinOrigin = upstream.URL
	e.eng.RPC.Origin = upstream.URL
	text := strings.Repeat("a", (4<<20)-1024)
	input := []any{map[string]any{"role": "user", "content": text}}
	for i := 0; i < 4; i++ {
		key := "large"
		if i == 3 {
			key = "cold"
		}
		data, _ := json.Marshal(map[string]any{"model": "gemini-neon", "store": false, "prompt_cache_key": key, "input": input})
		req, _ := http.NewRequest("POST", e.ts.URL+"/v1/responses", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+e.keyAlpha)
		req.Header.Set("X-Robin-Prefix-Reuse", "session")
		r, err := e.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw := readBody(t, r)
		t.Logf("large %d state=%s raw=%d http=%d attempts=%d", i, r.Header.Get("X-Robin-Prefix-Cache"), len(data), r.StatusCode, attempts.Load())
		if i == 3 {
			if r.StatusCode != 413 || !bytes.Contains(raw, []byte("ROBIN_PROMPT_OVERFLOW")) || attempts.Load() != 3 {
				t.Fatalf("cold replay: %d %.200s", r.StatusCode, raw)
			}
			return
		}
		if r.StatusCode != 200 || (i == 2 && r.Header.Get("X-Robin-Prefix-Cache") != "hit") {
			t.Fatalf("continuation: %d %.200s", r.StatusCode, raw)
		}
		input = append(input, map[string]any{"role": "assistant", "content": "ack"}, map[string]any{"role": "user", "content": strings.Repeat("z", 1+1024*i)})
	}
}
func TestV4ToolFile(t *testing.T) {
	file := func(s string) any {
		return map[string]any{"type": "input_file", "file_data": "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte(s))}
	}
	text, _, err := extractToolOutput([]any{file("marker-42")}, 1)
	if err != nil || !strings.Contains(text, "marker-42") {
		t.Fatal(text, err)
	}
	for _, bad := range []any{[]any{file("x"), file(strings.Repeat("a", maxToolTextBytes))}, []any{file("\xff")}, []any{map[string]any{"type": "unknown"}}, []any{map[string]any{"type": "input_file", "file_id": "id"}}} {
		if _, _, err := extractToolOutput(bad, 1); err == nil {
			t.Fatal("invalid tool output accepted")
		}
	}
}
func TestV4SingleCall(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		for _, stream := range []bool{false, true} {
			for _, strict := range []bool{true, false} {
				e := newDCTestEnv(t)
				e.replyText = "review\n" + strings.Repeat("```tool_call\n{\"name\":\"inspect\",\"arguments\":{}}\n```\n", 2)
				fn := map[string]any{"name": "inspect", "parameters": map[string]any{"type": "object"}}
				body := map[string]any{"model": "gemini-neon", "stream": stream}
				if strict {
					body["parallel_tool_calls"] = false
				}
				if path == "/v1/responses" {
					fn["type"] = "function"
					body["tools"] = []any{fn}
					body["input"] = "inspect"
				} else {
					body["messages"] = []any{map[string]any{"role": "user", "content": "inspect"}}
					body["tools"] = []any{map[string]any{"type": "function", "function": fn}}
				}
				r := e.request("POST", path, body, e.keyAlpha, false, false)
				raw := readBody(t, r)
				e.callsMu.Lock()
				n := e.calls[wire.RPCProcessQuery]
				e.callsMu.Unlock()
				if strict && (n != 2 || r.StatusCode != 502 || bytes.Contains(raw, []byte("inspect")) || !bytes.Contains(raw, []byte("ROBIN_PARALLEL_TOOL_CALLS_DISABLED"))) || !strict && (r.StatusCode != 200 || bytes.Count(raw, []byte("inspect")) < 2 || n != 1) {
					t.Errorf("%s stream=%v strict=%v status=%d calls=%d %.250s", path, stream, strict, r.StatusCode, n, raw)
				}
			}
		}
	}
}
