package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/conversations"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func TestV6AnthropicAlignmentValidationDocumentsSingleCallAndContextAdvice(t *testing.T) {
	e := newDCTestEnv(t)
	_, err := e.st.UpdateSettings(func(c *store.Settings) error { c.PrefixCacheEnabled = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var sawDoc atomic.Bool
	var reply atomic.Value
	reply.Store("ok")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		sawDoc.Store(bytes.Contains(raw, []byte("ANTHROPIC_DOC_SENTINEL")))
		calls.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		_, _ = w.Write(v4Frame("conv-anth-v6", reply.Load().(string), "Gemini Neon", 3, true))
	}))
	defer upstream.Close()
	e.eng.RobinOrigin = upstream.URL
	e.eng.RPC.Origin = upstream.URL

	send := func(body map[string]any) (*http.Response, []byte) {
		t.Helper()
		resp := e.request(http.MethodPost, "/v1/messages", body, e.keyAlpha, false, false)
		return resp, readBody(t, resp)
	}

	// 1. 错配 tool_use_id 应在上游前返回 400 ROBIN_TOOL_HISTORY_INVALID。
	before := calls.Load()
	resp, raw := send(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 128,
		"messages": []any{
			map[string]any{"role": "user", "content": "run"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "inspect", "input": map[string]any{}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_wrong", "content": "bad"}}},
		},
	})
	if resp.StatusCode != http.StatusBadRequest || calls.Load() != before || !bytes.Contains(raw, []byte("ROBIN_TOOL_HISTORY_INVALID")) {
		t.Fatalf("wrong tool_use_id should fail pre-upstream: status=%d calls=%d body=%s", resp.StatusCode, calls.Load()-before, raw)
	}

	// 2. 用户内联文本 document 应透传至上游。
	sawDoc.Store(false)
	before = calls.Load()
	resp, raw = send(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 128,
		"messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "read doc"},
				map[string]any{"type": "document", "title": "spec.md", "source": map[string]any{"type": "text", "media_type": "text/markdown", "data": "ANTHROPIC_DOC_SENTINEL"}},
			}},
		},
	})
	if resp.StatusCode != http.StatusOK || calls.Load() != before+1 || !sawDoc.Load() {
		t.Fatalf("inline document failed: status=%d calls=%d sawDoc=%v body=%s", resp.StatusCode, calls.Load()-before, sawDoc.Load(), raw)
	}

	// 3. disable_parallel_tool_use=true 在上游持续返回双调用时应纠偏一次后返回 502。
	reply.Store("checking\n" + strings.Repeat("```tool_call\n{\"name\":\"inspect\",\"arguments\":{}}\n```\n", 2))
	before = calls.Load()
	resp, raw = send(map[string]any{
		"model":       "claude-sonnet-4-5",
		"max_tokens":  128,
		"tools":       []any{map[string]any{"name": "inspect", "input_schema": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true},
		"messages":    []any{map[string]any{"role": "user", "content": "inspect once"}},
	})
	if resp.StatusCode != http.StatusBadGateway || calls.Load()-before != 2 || !bytes.Contains(raw, []byte("ROBIN_PARALLEL_TOOL_CALLS_DISABLED")) {
		t.Fatalf("disable_parallel_tool_use failed: status=%d calls=%d body=%s", resp.StatusCode, calls.Load()-before, raw)
	}

	// 4. 超过 3.5 MiB 历史阈值时应返回 X-Robin-Context-Advice 响应头。
	reply.Store("ack")
	longMsg := strings.Repeat("x", cache.CompactThreshold+2048)
	resp, raw = send(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 128,
		"messages":   []any{map[string]any{"role": "user", "content": longMsg}},
	})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Robin-Context-Advice") != "compact-completed-turns" {
		t.Fatalf("expected context advice header: status=%d advice=%q body=%.200s", resp.StatusCode, resp.Header.Get("X-Robin-Context-Advice"), raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out["type"] != "message" {
		t.Fatalf("unexpected anthropic response: err=%v body=%.200s", err, raw)
	}
}

func TestV6OptimisticSingleCallStreamingFirstByte(t *testing.T) {
	e := newDCTestEnv(t)
	releaseSecond := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write(v4Frame("conv-opt-stream", "first chunk ready ", "Gemini Neon", 3, false))
		if flusher != nil {
			flusher.Flush()
		}
		<-releaseSecond
		_, _ = w.Write(v4Frame("conv-opt-stream", "first chunk ready and finished.", "Gemini Neon", 3, true))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer upstream.Close()
	e.eng.RobinOrigin = upstream.URL
	e.eng.RPC.Origin = upstream.URL

	payload, _ := json.Marshal(map[string]any{
		"model":               "gemini-neon",
		"stream":              true,
		"parallel_tool_calls": false,
		"tools":               []any{map[string]any{"type": "function", "name": "inspect", "parameters": map[string]any{"type": "object"}}},
		"input":               "just reply in text",
	})
	req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/v1/responses", bytes.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+e.keyAlpha)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Robin-Stream-Single-Call", "optimistic")

	resp, err := e.client.Do(req)
	if err != nil {
		close(releaseSecond)
		t.Fatalf("stream request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		close(releaseSecond)
		raw := readBody(t, resp)
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, raw)
	}

	firstDeltaCh := make(chan string, 1)
	doneCh := make(chan string, 1)
	go func() {
		var all strings.Builder
		buf := make([]byte, 4096)
		sentFirst := false
		for {
			n, rErr := resp.Body.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				all.WriteString(chunk)
				if !sentFirst && strings.Contains(all.String(), "first chunk ready") {
					sentFirst = true
					firstDeltaCh <- all.String()
				}
			}
			if rErr != nil {
				break
			}
		}
		doneCh <- all.String()
	}()

	select {
	case <-firstDeltaCh:
		close(releaseSecond)
	case <-time.After(3 * time.Second):
		close(releaseSecond)
		t.Fatal("optimistic SingleCall stream did not flush first prose delta before stream completion")
	}

	fullSSE := <-doneCh
	if !strings.Contains(fullSSE, "and finished.") || !strings.Contains(fullSSE, "response.completed") {
		t.Fatalf("incomplete optimistic SSE output: %s", fullSSE)
	}
}

func TestV6HealthzBuildMetadataAndStrictMode(t *testing.T) {
	e := newDCTestEnv(t)
	prevCommit, prevTime := BuildCommit, BuildTime
	defer func() {
		BuildCommit = prevCommit
		BuildTime = prevTime
	}()
	BuildCommit = "deadbeef"
	BuildTime = "2026-12-24T16:30:00Z"

	// 1. 正常状态返回 200 并包含构建元数据。
	resp, err := e.client.Get(e.ts.URL + "/healthz?strict=1")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	raw := readBody(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal healthz: %v", err)
	}
	if body["status"] != "ok" || body["build_commit"] != "deadbeef" || body["build_time"] != "2026-12-24T16:30:00Z" {
		t.Fatalf("unexpected healthz body: %+v", body)
	}

	// 2. 模拟台账损坏导致 conversations 不健康时，默认 /healthz 保持 200 degraded，strict=1 返回 503。
	if err := os.WriteFile(filepath.Join(e.dataDir, "conversations.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("corrupt conversations.json: %v", err)
	}
	_, _ = e.srv.dc.conv.ListJobs(context.Background(), conversations.Principal{AdminID: "healthcheck-test"})
	if e.srv.dc.conv.Healthy() {
		t.Fatal("expected conversations service to become unhealthy after corrupt ledger read")
	}
	respDefault, err := e.client.Get(e.ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz default: %v", err)
	}
	rawDefault := readBody(t, respDefault)
	if respDefault.StatusCode != http.StatusOK || !bytes.Contains(rawDefault, []byte(`"status":"degraded"`)) {
		t.Fatalf("default /healthz mismatch: status=%d body=%s", respDefault.StatusCode, rawDefault)
	}

	respStrict, err := e.client.Get(e.ts.URL + "/healthz?strict=1")
	if err != nil {
		t.Fatalf("GET /healthz?strict=1: %v", err)
	}
	rawStrict := readBody(t, respStrict)
	if respStrict.StatusCode != http.StatusServiceUnavailable || !bytes.Contains(rawStrict, []byte(`"status":"degraded"`)) {
		t.Fatalf("strict /healthz mismatch: status=%d body=%s", respStrict.StatusCode, rawStrict)
	}
}
