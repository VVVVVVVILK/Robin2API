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
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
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
	if resp.Header.Get("X-Robin-Keepalive") != "" {
		t.Fatalf("non-stream must not emit X-Robin-Keepalive, got %q", resp.Header.Get("X-Robin-Keepalive"))
	}
	if strings.HasPrefix(string(bodyBytes), "\n") {
		t.Fatalf("non-stream must not emit leading keepalive newline, got %q", string(bodyBytes[:min(20, len(bodyBytes))]))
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
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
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

func buildIncompleteCarbonFrame(convID, text string) []byte {
	modelResp := wire.Concat(
		wire.FieldString(1, "resp-carbon-1"),
		wire.FieldBytes(2, wire.FieldString(1, text)),
	)
	clientResp := wire.Concat(
		wire.FieldBytes(1, modelResp),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, convID), wire.FieldString(2, "req-carbon-1"))),
		wire.FieldString(30, "Gemini Carbon"),
		wire.FieldVarint(41, 8),
		wire.FieldVarint(42, 2),
	)
	outer := wire.FieldBytes(1003, wire.FieldBytes(1, clientResp))
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func TestGatewayIdleTerminationWithoutCompletedOrEOFStreamingAndNonStreaming(t *testing.T) {
	origDelay, origInterval := keepaliveStartDelay, keepaliveInterval
	keepaliveStartDelay = 30 * time.Millisecond
	keepaliveInterval = 25 * time.Millisecond
	t.Cleanup(func() {
		keepaliveStartDelay = origDelay
		keepaliveInterval = origInterval
	})

	const part1 = "山风顺着采石场空旷的岩壁缓缓吹过，"
	const fullText = "山风顺着采石场空旷的岩壁缓缓吹过，远处的松林翻起一阵阵低沉沙哑的绿浪。"

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = w.Write(buildIncompleteCarbonFrame("conv-carbon-hang", part1))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write(buildIncompleteCarbonFrame("conv-carbon-hang", fullText))
		if flusher != nil {
			flusher.Flush()
		}
		// 模拟上游吐完正文后既不发 Completed 也不发 EOF，挂起直到网关 idle 取消。
		<-r.Context().Done()
	}))
	t.Cleanup(mockUpstream.Close)

	st, err := store.Open(t.TempDir(), "test-admin-pass-123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_ultra_1",
		Email:        "ultra@example.test",
		Enabled:      true,
		AccessToken:  "valid-token",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "ultra"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	_, apiKey, err := st.CreateAPIKey("idle-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	eng.RPC.Origin = mockUpstream.URL
	eng.TokenURL = mockUpstream.URL + "/token"
	eng.PostTextIdleGrace = 90 * time.Millisecond

	srv := NewServer(eng)
	t.Cleanup(srv.CloseFlows)
	apiSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(apiSrv.Close)

	doPost := func(path, body string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s expected 200, got %d: %s", path, resp.StatusCode, string(raw))
		}
		return resp, raw
	}

	// 1. OpenAI /v1/chat/completions 非流式（完整 JSON，默认不提前提交保活响应）
	resp, raw := doPost("/v1/chat/completions", `{"model":"gemini-carbon","stream":false,"messages":[{"role":"user","content":"继续"}]}`)
	if resp.Header.Get("X-Robin-Keepalive") != "" {
		t.Fatalf("chat non-stream must not emit X-Robin-Keepalive, got %q", resp.Header.Get("X-Robin-Keepalive"))
	}
	if strings.HasPrefix(string(raw), "\n") {
		t.Fatalf("chat non-stream must not emit leading keepalive newline, got %q", string(raw[:min(24, len(raw))]))
	}
	var chatOut struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &chatOut); err != nil {
		t.Fatalf("chat non-stream JSON unmarshal failed: %v (raw=%q)", err, string(raw))
	}
	if len(chatOut.Choices) != 1 || chatOut.Choices[0].FinishReason != "stop" || chatOut.Choices[0].Message.Content != fullText || chatOut.Usage.CompletionTokens <= 0 {
		t.Fatalf("unexpected chat non-stream output: %+v", chatOut)
	}

	// 2. OpenAI /v1/chat/completions 流式
	_, raw = doPost("/v1/chat/completions", `{"model":"gemini-carbon","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"继续"}]}`)
	chatSSE := string(raw)
	if !strings.Contains(chatSSE, part1) || !strings.Contains(chatSSE, "低沉沙哑的绿浪。") || !strings.Contains(chatSSE, `"finish_reason":"stop"`) || !strings.Contains(chatSSE, `"completion_tokens":`) || !strings.Contains(chatSSE, "data: [DONE]") {
		t.Fatalf("incomplete chat stream SSE: %s", chatSSE)
	}

	// 3. OpenAI /v1/responses 非流式
	resp, raw = doPost("/v1/responses", `{"model":"gemini-carbon","stream":false,"input":"继续"}`)
	if resp.Header.Get("X-Robin-Keepalive") != "" {
		t.Fatalf("responses non-stream must not emit X-Robin-Keepalive, got %q", resp.Header.Get("X-Robin-Keepalive"))
	}
	var respOut struct {
		Status     string `json:"status"`
		OutputText string `json:"output_text"`
		Usage      struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &respOut); err != nil {
		t.Fatalf("responses non-stream JSON unmarshal failed: %v (raw=%q)", err, string(raw))
	}
	if respOut.Status != "completed" || respOut.OutputText != fullText || respOut.Usage.OutputTokens <= 0 {
		t.Fatalf("unexpected responses non-stream output: %+v", respOut)
	}

	// 4. OpenAI /v1/responses 流式
	_, raw = doPost("/v1/responses", `{"model":"gemini-carbon","stream":true,"input":"继续"}`)
	respSSE := string(raw)
	if !strings.Contains(respSSE, "event: response.output_text.done") || !strings.Contains(respSSE, fullText) || !strings.Contains(respSSE, "event: response.completed") {
		t.Fatalf("incomplete responses stream SSE: %s", respSSE)
	}

	// 5. Anthropic /v1/messages 非流式
	resp, raw = doPost("/v1/messages", `{"model":"gemini-carbon","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"继续"}]}`)
	if resp.Header.Get("X-Robin-Keepalive") != "" {
		t.Fatalf("anthropic non-stream must not emit X-Robin-Keepalive, got %q", resp.Header.Get("X-Robin-Keepalive"))
	}
	var anthOut struct {
		Type       string `json:"type"`
		StopReason string `json:"stop_reason"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Usage struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &anthOut); err != nil {
		t.Fatalf("anthropic non-stream JSON unmarshal failed: %v (raw=%q)", err, string(raw))
	}
	if anthOut.Type != "message" || anthOut.StopReason != "end_turn" || len(anthOut.Content) != 1 || anthOut.Content[0].Text != fullText || anthOut.Usage.OutputTokens <= 0 {
		t.Fatalf("unexpected anthropic non-stream output: %+v", anthOut)
	}

	// 6. Anthropic /v1/messages 流式
	_, raw = doPost("/v1/messages", `{"model":"gemini-carbon","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"继续"}]}`)
	anthSSE := string(raw)
	if !strings.Contains(anthSSE, "event: content_block_delta") || !strings.Contains(anthSSE, `"stop_reason":"end_turn"`) || !strings.Contains(anthSSE, "event: message_stop") {
		t.Fatalf("incomplete anthropic stream SSE: %s", anthSSE)
	}
}

func TestNonStreamKeepaliveDoesNotOverrideLateUpstreamStatuses(t *testing.T) {
	origDelay := keepaliveStartDelay
	keepaliveStartDelay = 20 * time.Millisecond
	t.Cleanup(func() { keepaliveStartDelay = origDelay })

	for _, tc := range []struct {
		name       string
		upstream   int
		wantStatus int
		wantCode   string
	}{
		{name: "chat-late-429", upstream: http.StatusTooManyRequests, wantStatus: http.StatusTooManyRequests, wantCode: "ROBIN_QUOTA_DEPLETED"},
		{name: "responses-late-503", upstream: http.StatusServiceUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "ROBIN_UPSTREAM_DOWN"},
		{name: "anthropic-late-503", upstream: http.StatusServiceUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "ROBIN_UPSTREAM_DOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != wire.RPCProcessQuery {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				time.Sleep(70 * time.Millisecond)
				w.Header().Set("Grpc-Message", "late upstream failure")
				w.WriteHeader(tc.upstream)
			})
			path := "/v1/chat/completions"
			rawReq := []byte(`{"model":"gemini-neon","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
			if tc.name == "responses-late-503" {
				path = "/v1/responses"
				rawReq = []byte(`{"model":"gemini-neon","stream":false,"input":"hi"}`)
			} else if tc.name == "anthropic-late-503" {
				path = "/v1/messages"
				rawReq = []byte(`{"model":"gemini-neon","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
			}
			req, err := http.NewRequest(http.MethodPost, apiSrv.URL+path, bytes.NewReader(rawReq))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST %s: %v", path, err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("expected real late status %d on %s, got %d body=%s", tc.wantStatus, path, resp.StatusCode, string(raw))
			}
			if resp.Header.Get("X-Robin-Keepalive") != "" {
				t.Fatalf("non-stream error must not include keepalive header, got %q", resp.Header.Get("X-Robin-Keepalive"))
			}
			if !strings.Contains(string(raw), tc.wantCode) {
				t.Fatalf("expected error code %s, got %s", tc.wantCode, string(raw))
			}
		})
	}
}

func TestNonStreamResponseWaitsBeforeFirstHeartbeatAndKeepsRetryAfterMapping(t *testing.T) {
	origDelay := keepaliveStartDelay
	keepaliveStartDelay = 35 * time.Millisecond
	t.Cleanup(func() { keepaliveStartDelay = origDelay })

	apiSrv, apiKey := setupMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		time.Sleep(80 * time.Millisecond)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		_, _ = w.Write(buildTestRobinFrame("conv-before-heartbeat", "首心跳前已完成"))
	})
	req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gemini-neon","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST chat: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Robin-Keepalive") != "" || strings.HasPrefix(string(raw), "\n") || !strings.Contains(string(raw), "首心跳前已完成") {
		t.Fatalf("expected clean non-stream success before heartbeat window, status=%d keepalive=%q body=%s", resp.StatusCode, resp.Header.Get("X-Robin-Keepalive"), string(raw))
	}

	kw, stop := newNonstreamKeepalive(httptest.NewRecorder())
	defer stop()
	if kw.Committed() {
		t.Fatal("default non-stream keepalive must never commit early")
	}
	kw.WriteHeader(http.StatusTooManyRequests)
	if kw.Committed() {
		t.Fatal("writing an error status must not be treated as early 200 keepalive commit")
	}
}
