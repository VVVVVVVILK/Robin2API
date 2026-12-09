package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/wire"
)

func setupMockGateway(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string) {
	t.Helper()
	mockUpstream := httptest.NewServer(handler)
	t.Cleanup(mockUpstream.Close)

	st, err := store.Open(t.TempDir(), "test-admin-pass-123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_st_1",
		Email:        "st@example.test",
		Enabled:      true,
		AccessToken:  "valid-token",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	_, rawKey, err := st.CreateAPIKey("st-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"

	srv := NewServer(eng)
	t.Cleanup(srv.CloseFlows)

	apiSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(apiSrv.Close)
	return apiSrv, rawKey
}

func TestSillyTavernMeowssiahToolCallingKeepaliveAndRecovery(t *testing.T) {
	origDelay, origInterval := keepaliveStartDelay, keepaliveInterval
	keepaliveStartDelay = 30 * time.Millisecond
	keepaliveInterval = 25 * time.Millisecond
	t.Cleanup(func() {
		keepaliveStartDelay = origDelay
		keepaliveInterval = origInterval
	})

	var attempts atomic.Int32
	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		attempt := attempts.Add(1)
		time.Sleep(85 * time.Millisecond) // trigger keepalive heartbeats before upstream finishes
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		if attempt == 1 {
			// Simulate model forgetting tool_call fence on attempt 1 -> automatic recovery should retry!
			_, _ = w.Write(buildTestRobinFrame("conv-meow-1", "普通文本没有包进 tool_call"))
			return
		}
		// Attempt 2: multi-line Chinese soliumbra_reply with raw unescaped newlines inside JSON string
		reply := "```tool_call\n{\"name\":\"soliumbra_reply\",\"arguments\":{\"think_nya\":\"喵呼呼！\n第一行思考\n第二行思考\",\"game_content\":\"<game>\n建安初年，许都城外。\n</game>\"}}\n```\n"
		_, _ = w.Write(buildTestRobinFrame("conv-meow-2", reply))
	})

	sig := "skip_thought_signature_validator"
	reqPayload := map[string]any{
		"model":              "gemini-neon",
		"stream":             false,
		"temperature":        1.09,
		"top_p":              0.98,
		"top_k":              64,
		"min_p":              0,
		"repetition_penalty": 1,
		"verbosity":          "auto",
		"reasoning_effort":   1024, // numeric slider value from SillyTavern
		"tools": []map[string]any{
			{
				"type": "function",
				"function": map[string]any{
					"name":        "soliumbra_reply",
					"description": "SoliUmbra output tool",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"think_nya":    map[string]any{"type": "string"},
							"game_content": map[string]any{"type": "string"},
						},
						"required":         []string{"think_nya", "game_content"},
						"propertyOrdering": []string{"think_nya", "game_content"},
					},
				},
			},
			{
				"type": "function",
				"function": map[string]any{
					"name":       "context",
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}},
				},
			},
		},
		"tool_choice": "required",
		"toolConfig": map[string]any{
			"functionCallingConfig": map[string]any{
				"mode":                 "ANY",
				"allowedFunctionNames": []string{"soliumbra_reply"},
			},
		},
		"messages": []map[string]any{
			{"role": "system", "content": "SPECIAL INSTRUCTION: think silently if needed. EFFORT LEVEL: 0."},
			{"role": "user", "content": "请读取 context 并开始互动游戏。"},
			{"role": "assistant", "content": "<think>收到喵！</think>", "thoughtSignature": sig},
			{
				"role":             "assistant",
				"thoughtSignature": sig,
				"tool_calls": []map[string]any{
					{
						"index": 0,
						"id":    "call_init_context_00",
						"type":  "function",
						"function": map[string]any{
							"name":      "context",
							"arguments": map[string]any{"query": "init_world"}, // object form
						},
						"signature":     sig,
						"extra_content": map[string]any{"google": map[string]any{"thoughtSignature": sig}},
					},
				},
			},
			{"role": "tool", "tool_call_id": "call_init_context_00", "name": "context", "content": `{"world":"三国"}`},
		},
	}

	rawReq, _ := json.Marshal(reqPayload)
	httpReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", bytes.NewReader(rawReq))
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(bodyBytes))
	}
	if resp.Header.Get("X-Robin-Keepalive") != "1" {
		t.Fatalf("expected X-Robin-Keepalive=1 header on slow non-stream turn, got %q", resp.Header.Get("X-Robin-Keepalive"))
	}
	if !strings.HasPrefix(string(bodyBytes), "\n") {
		t.Fatalf("expected leading newline keepalive bytes, got %q", string(bodyBytes[:min(20, len(bodyBytes))]))
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected 2 upstream attempts (1 recovery retry), got %d", attempts.Load())
	}

	var parsed struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				ToolCalls []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		t.Fatalf("failed to parse non-stream keepalive JSON: %v (raw=%q)", err, string(bodyBytes))
	}
	if len(parsed.Choices) != 1 || parsed.Choices[0].FinishReason != "tool_calls" || len(parsed.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("unexpected choices: %+v", parsed.Choices)
	}
	tc := parsed.Choices[0].Message.ToolCalls[0]
	if tc.Function.Name != "soliumbra_reply" {
		t.Fatalf("expected soliumbra_reply, got %q", tc.Function.Name)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		t.Fatalf("invalid tool arguments JSON: %v", err)
	}
	if !strings.Contains(args["think_nya"], "\n第一行思考") || !strings.Contains(args["game_content"], "<game>\n建安初年") {
		t.Fatalf("unexpected parsed multi-line arguments: %+v", args)
	}
}

func TestStreamingKeepaliveDuringToolCallBuffering(t *testing.T) {
	origDelay, origInterval := keepaliveStartDelay, keepaliveInterval
	keepaliveStartDelay = 25 * time.Millisecond
	keepaliveInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		keepaliveStartDelay = origDelay
		keepaliveInterval = origInterval
	})

	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(85 * time.Millisecond)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		reply := "```tool_call\n{\"name\":\"mvu.update_var\",\"arguments\":\"{\\\"hp\\\":95}\"}\n```\n"
		_, _ = w.Write(buildTestRobinFrame("conv-sse-ka", reply))
	})

	reqPayload := map[string]any{
		"model":  "gemini-neon",
		"stream": true,
		"tools": []map[string]any{
			{
				"type": "function",
				"function": map[string]any{
					"name":       "mvu.update_var",
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"hp": map[string]any{"type": "integer"}}},
				},
			},
		},
		"messages": []map[string]any{
			{"role": "system", "content": "只含系统消息的插件请求"},
		},
	}

	rawReq, _ := json.Marshal(reqPayload)
	httpReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", bytes.NewReader(rawReq))
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("POST stream: %v", err)
	}
	defer resp.Body.Close()
	rawSSE, _ := io.ReadAll(resp.Body)
	sseText := string(rawSSE)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, sseText)
	}
	if !strings.Contains(sseText, ": keepalive\n\n") {
		t.Fatalf("expected SSE : keepalive comment while buffering tool call, got %q", sseText)
	}
	if !strings.Contains(sseText, `"name":"mvu.update_var"`) || !strings.Contains(sseText, `"finish_reason":"tool_calls"`) || !strings.Contains(sseText, "data: [DONE]") {
		t.Fatalf("expected complete streamed tool_calls SSE payload, got %q", sseText)
	}
}

func TestStreamingRequiredToolCallAutoRecoveryAndMidStreamRevision(t *testing.T) {
	// 1. 流式 + tool_choice=required：首轮输出纯文本时不应过早下发并锁死重试，必须自动纠偏重试成功
	var attempts atomic.Int32
	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		if n == 1 {
			_, _ = w.Write(buildTestRobinFrame("conv-req-1", "艾米轻轻哼了一声，忘了包进工具块。"))
			return
		}
		_, _ = w.Write(buildTestRobinFrame("conv-req-2", "```json\n{\"name\":\"mvu.update_var\",\"arguments\":{\"hp\":80}}\n```"))
	})

	reqPayload := map[string]any{
		"model":       "gemini-neon",
		"stream":      true,
		"tool_choice": "required",
		"tools": []map[string]any{
			{
				"type": "function",
				"function": map[string]any{
					"name":       "mvu.update_var",
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"hp": map[string]any{"type": "integer"}}, "required": []string{"hp"}},
				},
			},
		},
		"messages": []map[string]any{
			{"role": "user", "content": "请更新角色血量"},
		},
	}
	rawReq, _ := json.Marshal(reqPayload)
	httpReq, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", bytes.NewReader(rawReq))
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("POST stream required tool: %v", err)
	}
	rawSSE, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || attempts.Load() != 2 {
		t.Fatalf("expected 200 with 2 attempts, got status=%d attempts=%d body=%s", resp.StatusCode, attempts.Load(), string(rawSSE))
	}
	if !strings.Contains(string(rawSSE), `"name":"mvu.update_var"`) || !strings.Contains(string(rawSSE), `"finish_reason":"tool_calls"`) {
		t.Fatalf("expected recovered tool_calls in SSE stream, got %s", string(rawSSE))
	}

	// 2. 流式正文输出中途上游对前文做轻微标点修订时，后续正文不得被静默截断
	revSrv, revKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		flusher, _ := w.(http.Flusher)
		f1 := buildTestRobinFrame("conv-rev-1", "艾米任由他揉着脑袋，眉眼间那丝紧绷的神色渐渐舒展开来，偏过脸轻轻哼了一声。")
		_, _ = w.Write(f1)
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(15 * time.Millisecond)
		// 第 2 帧对前文标点微调（“。”→“：”），同时追加完整后续剧情
		f2 := buildTestRobinFrame("conv-rev-1", "艾米任由他揉着脑袋，眉眼间那丝紧绷的神色渐渐舒展开来，偏过脸轻轻哼了一声：“下午两点准时带无人机往西坡走。”完整结尾。")
		_, _ = w.Write(f2)
	})
	revReq, _ := http.NewRequest(http.MethodPost, revSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-neon","stream":true,"messages":[{"role":"user","content":"继续写"}]}`))
	revReq.Header.Set("Authorization", "Bearer "+revKey)
	revReq.Header.Set("Content-Type", "application/json")
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatalf("POST stream revision: %v", err)
	}
	revSSE, _ := io.ReadAll(revResp.Body)
	revResp.Body.Close()
	if !strings.Contains(string(revSSE), "完整结尾") {
		t.Fatalf("expected post-revision continuation without truncation, got %s", string(revSSE))
	}
}
