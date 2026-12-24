package gateway

import (
	"bytes"
	"encoding/json"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestV5Gateway(t *testing.T) {
	e := newDCTestEnv(t)
	_, err := e.st.UpdateSettings(func(c *store.Settings) error { c.PrefixCacheEnabled = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	var hasFile atomic.Bool
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(404)
			return
		}
		b, _ := io.ReadAll(r.Body)
		hasFile.Store(bytes.Contains(b, []byte("FILE_SENTINEL")) || bytes.Contains(b, []byte("custom_sentinel")))
		n.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.Write(v4Frame("conv-review", "ack", "Gemini Neon", 3, true))
	}))
	defer u.Close()
	e.eng.RobinOrigin = u.URL
	e.eng.RPC.Origin = u.URL
	type M = map[string]any
	send := func(label, path string, body M) M {
		body["model"] = "gemini-neon"
		data, _ := json.Marshal(body)
		q, _ := http.NewRequest("POST", e.ts.URL+"/v1/"+path, bytes.NewReader(data))
		q.Header.Set("Authorization", "Bearer "+e.keyAlpha)
		q.Header.Set("X-Robin-Prefix-Reuse", "session")
		hasFile.Store(false)
		before := n.Load()
		r, err := e.client.Do(q)
		if err != nil {
			t.Fatal(err)
		}
		raw := readBody(t, r)
		var d M
		if err = json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s status=%d calls=%d file=%v store=%v cache=%s err=%v", label, r.StatusCode, n.Load()-before, hasFile.Load(), d["store"], r.Header.Get("X-Robin-Prefix-Cache"), d["error"])
		switch label {
		case "chat_wrong_id", "chat_missing", "chat_duplicate", "responses_wrong_id", "grammar", "file_ref":
			if r.StatusCode != 400 || n.Load() != before {
				t.Fatalf("%s should reject before upstream", label)
			}
		default:
			if r.StatusCode != 200 || n.Load() != before+1 {
				t.Fatalf("%s unexpected upstream behavior", label)
			}
		}
		switch label {
		case "user_file", "tool_file", "chat_file", "custom_decl":
			if !hasFile.Load() {
				t.Fatal(label, "not forwarded")
			}
		case "long_delta", "long_resume":
			if d["store"] != true || r.Header.Get("X-Robin-Prefix-Cache") != "hit" || r.Header.Get("X-Robin-Context-Advice") == "" {
				t.Fatal("lost history", label)
			}
		}
		return d
	}
	user := M{"role": "user", "content": "read"}
	orphan := M{"role": "tool", "tool_call_id": "other", "content": "value"}
	assistant := M{"role": "assistant", "tool_calls": []any{M{"type": "function", "id": "first", "function": M{"name": "read", "arguments": "{}"}}}}
	send("chat_wrong_id", "chat/completions", M{"messages": []any{user, assistant, orphan}})
	send("chat_missing", "chat/completions", M{"messages": []any{user, assistant, user}})
	send("responses_wrong_id", "responses", M{"input": []any{user, M{"type": "function_call", "call_id": "first", "name": "read", "arguments": "{}"}, M{"type": "function_call_output", "call_id": "other", "output": "value"}}})
	file := M{"type": "input_file", "file_data": "data:text/plain;base64,RklMRV9TRU5USU5FTA=="}
	send("chat_file", "chat/completions", M{"messages": []any{M{"role": "user", "content": []any{M{"type": "file", "file": file}}}}})
	send("file_ref", "responses", M{"input": []any{M{"role": "user", "content": []any{M{"type": "input_file", "file_id": "unavailable"}}}}})
	send("grammar", "responses", M{"input": "read", "tools": []any{M{"type": "custom", "name": "inspect", "format": M{"type": "grammar"}}}})
	send("user_file", "responses", M{"input": []any{M{"role": "user", "content": []any{M{"type": "input_text", "text": "read file"}, file}}}})
	send("tool_file", "responses", M{"input": []any{user, M{"type": "function_call", "call_id": "first", "name": "read", "arguments": "{}"}, M{"type": "function_call_output", "call_id": "first", "output": []any{file}}}})
	send("custom_decl", "responses", M{"input": "inspect", "tools": []any{M{"type": "custom", "name": "custom_sentinel"}}})
	send("chat_duplicate", "chat/completions", M{"messages": []any{user, assistant, M{"role": "tool", "tool_call_id": "first", "content": "one"}, M{"role": "tool", "tool_call_id": "first", "content": "two"}}})
	send("custom_tool", "responses", M{"input": []any{user, M{"type": "custom_tool_call", "call_id": "first", "name": "read", "input": "x"}, M{"type": "custom_tool_call_output", "call_id": "first", "output": "value"}}})
	d := send("long_seed", "responses", M{"store": true, "prompt_cache_key": "big", "input": strings.Repeat("x", (4<<20)-2048)})
	d = send("long_delta", "responses", M{"store": true, "prompt_cache_key": "big", "previous_response_id": d["id"], "input": strings.Repeat("z", 4096)})
	send("long_resume", "responses", M{"store": true, "prompt_cache_key": "big", "previous_response_id": d["id"], "input": "next"})
}
func TestV5CustomRoundTrip(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e := newDCTestEnv(t)
		e.replyText = "```tool_call\n{\"name\":\"note\",\"arguments\":{\"input\":\"first\\nsecond\"}}\n```"
		type M = map[string]any
		body := M{"model": "gemini-neon", "input": "write", "stream": stream, "tools": []any{M{"type": "custom", "name": "note", "format": M{"type": "text"}}}, "tool_choice": M{"type": "custom", "name": "note"}}
		r := e.request("POST", "/v1/responses", body, e.keyAlpha, false, false)
		raw := readBody(t, r)
		if r.StatusCode != 200 {
			t.Fatalf("custom failed %d %.300s", r.StatusCode, raw)
		}
		var d M
		if stream {
			var delta, done string
			for _, line := range strings.Split(string(raw), "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var event M
				if err := json.Unmarshal([]byte(line[6:]), &event); err != nil {
					t.Fatal(err)
				}
				switch event["type"] {
				case "response.custom_tool_call_input.delta":
					delta += event["delta"].(string)
				case "response.custom_tool_call_input.done":
					done = event["input"].(string)
				case "response.completed":
					d = event["response"].(M)
				}
			}
			if delta != "first\nsecond" || done != delta || bytes.Contains(raw, []byte("function_call_arguments")) {
				t.Fatalf("bad custom stream %.600s", raw)
			}
		} else if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		items := d["output"].([]any)
		call := items[len(items)-1].(M)
		if call["type"] != "custom_tool_call" || call["name"] != "note" || call["input"] != "first\nsecond" || call["arguments"] != nil {
			t.Fatal(call)
		}
		msgs, _, err := normalizeResponsesInput("", append(items, M{"type": "custom_tool_call_output", "call_id": call["call_id"], "output": "ok"}), 1)
		if err != nil || validateToolHistory(msgs) != nil {
			t.Fatal("custom round trip failed", err)
		}
	}
}
