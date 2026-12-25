package engine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

func buildMockRobinResponse(convID, text, attr string, mode uint64, completed bool) []byte {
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

func TestEngineEmptyResponseSingleAutoRetryAndPrefixCache(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		if n == 1 {
			// 首次尝试返回空白内容，触发单次自动重试
			_, _ = w.Write(buildMockRobinResponse("conv-1", "   ", "Gemini Neon", 3, true))
			return
		}
		if n == 2 {
			// 自动重试成功并写入多轮缓存游标
			_, _ = w.Write(buildMockRobinResponse("conv-1", "Hello from turn 1", "Gemini Neon", 3, true))
			return
		}
		// 第 2 轮命中缓存复用同一会话
		_, _ = w.Write(buildMockRobinResponse("conv-1", "Continued answer", "Gemini Neon", 3, true))
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpdateSettings(func(s *store.Settings) error {
		s.PrefixCacheEnabled = true
		return nil
	})
	_, _ = st.UpsertAccount(&store.AccountRecord{
		Email: "pro@example.com", Subject: "sub_pro", Enabled: true,
		AccessToken: "valid-token", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	})

	eng := New(st, proxy.NewDialer(""))
	eng.HTTPClient = srv.Client()
	eng.RobinOrigin = srv.URL

	// 第 1 轮：触发空响应单次自动重试并写入前缀缓存游标
	var streamed strings.Builder
	res1, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_1",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "Say hi"}},
		FullPrompt:    "[Conversation]\n[User]\nSay hi",
		OnTextDelta: func(d string) error {
			streamed.WriteString(d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Turn 1 failed: %v", err)
	}
	if res1.Model != "gemini-neon" || res1.Text != "Hello from turn 1" || streamed.String() != "Hello from turn 1" {
		t.Fatalf("unexpected Turn 1 result: %+v (streamed=%q)", res1, streamed.String())
	}
	if res1.PrefixCacheState != "seed" {
		t.Fatalf("expected prefix cache seed on turn 1, got %q", res1.PrefixCacheState)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 upstream calls (1 empty + 1 auto-retry), got %d", calls.Load())
	}

	// 第 2 轮全量回放命中缓存
	res2, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_1",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages: []cache.ChatMessage{
			{Role: "user", Content: "Say hi"},
			{Role: "assistant", Content: "Hello from turn 1"},
			{Role: "user", Content: "Follow up"},
		},
		FullPrompt: "[Conversation]\n[User]\nSay hi\n\n[Assistant]\nHello from turn 1\n\n[User]\nFollow up" + strings.Repeat("x", 400),
	})
	if err != nil {
		t.Fatalf("Turn 2 failed: %v", err)
	}
	if res2.PrefixCacheState != "hit" || res2.Text != "Continued answer" || res2.CachedTokens <= 0 {
		t.Fatalf("expected Prefix-Cache hit with cached tokens, got %+v", res2)
	}
}

func buildMockThoughtsOnlyFrame(convID, thought, attr string, mode uint64) []byte {
	modelResp := wire.Concat(
		wire.FieldString(1, "resp-thought"),
		wire.FieldBytes(12, wire.FieldString(1, thought)),
	)
	clientResp := wire.Concat(
		wire.FieldBytes(1, modelResp),
		wire.FieldBytes(2, wire.Concat(wire.FieldString(1, convID), wire.FieldString(2, "req-thought"))),
		wire.FieldString(30, attr),
		wire.FieldVarint(41, mode),
		wire.FieldVarint(42, 2),
	)
	outer := wire.Concat(
		wire.FieldBytes(1003, wire.FieldBytes(1, clientResp)),
	)
	framed, _ := wire.FrameGRPC(outer)
	return framed
}

func newTestEngine(t *testing.T, srv *httptest.Server) *Engine {
	t.Helper()
	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		Email: "ultra@example.com", Subject: "sub_ultra", Enabled: true,
		AccessToken: "valid-token", ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "ultra"},
	})
	eng := New(st, proxy.NewDialer(""))
	eng.HTTPClient = srv.Client()
	eng.RobinOrigin = srv.URL
	return eng
}

func TestEnginePostTextIdleGraceFinishesWithoutCompletedOrEOF(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wire.RPCDeleteConversation {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = w.Write(buildMockRobinResponse("conv-idle-1", "收到请讲，", "Gemini Carbon", 8, false))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(25 * time.Millisecond)

		_, _ = w.Write(buildMockRobinResponse("conv-idle-1", "收到请讲，正文已完成。", "Gemini Carbon", 8, false))
		if flusher != nil {
			flusher.Flush()
		}

		// 模拟上游既不发 completed、也不关闭连接（无 EOF），直到客户端取消请求。
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 80 * time.Millisecond

	// 1) 流式（OnTextDelta != nil）
	var streamed strings.Builder
	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_idle",
		Partition:     "chat",
		Model:         "gemini-carbon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "只回复一句确认"}},
		FullPrompt:    "[Conversation]\n[User]\n只回复一句确认",
		OnTextDelta: func(d string) error {
			streamed.WriteString(d)
			return nil
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("streaming ExecuteTurn should finish cleanly on postTextIdleGrace, got error: %v", err)
	}
	if res.Text != "收到请讲，正文已完成。" || streamed.String() != "收到请讲，正文已完成。" {
		t.Fatalf("unexpected text=%q streamed=%q", res.Text, streamed.String())
	}
	if res.FinishReason != "stop" {
		t.Fatalf("expected finish_reason=stop, got %q", res.FinishReason)
	}
	if elapsed < 70*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("expected idle termination around postTextIdleGrace, elapsed=%v", elapsed)
	}

	// 2) 非流式（OnTextDelta == nil）同样能按 postTextIdleGrace 完整收尾
	startNonStream := time.Now()
	resNS, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_idle_ns",
		Partition:     "chat",
		Model:         "gemini-carbon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "非流式确认"}},
		FullPrompt:    "[Conversation]\n[User]\n非流式确认",
	})
	elapsedNS := time.Since(startNonStream)
	if err != nil {
		t.Fatalf("non-stream ExecuteTurn should finish cleanly on postTextIdleGrace, got error: %v", err)
	}
	if resNS.Text != "收到请讲，正文已完成。" || resNS.FinishReason != "stop" || resNS.CompletionTokens <= 0 {
		t.Fatalf("unexpected non-stream result: %+v", resNS)
	}
	if elapsedNS < 70*time.Millisecond || elapsedNS > 2*time.Second {
		t.Fatalf("expected non-stream idle termination around postTextIdleGrace, elapsed=%v", elapsedNS)
	}
}

func TestEngineThinkingPhaseWithoutTextDoesNotTriggerIdleGrace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		// 纯思考帧（无任何正文），随后停顿远超 postTextIdleGrace，不应触发提前收尾。
		_, _ = w.Write(buildMockThoughtsOnlyFrame("conv-think-1", "正在进行长思考推理...", "Gemini Carbon", 8))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-time.After(180 * time.Millisecond):
		case <-r.Context().Done():
			return
		}

		// 思考结束后再发送正文与 completed，正常收尾。
		_, _ = w.Write(buildMockRobinResponse("conv-think-1", "思考完成后的完整正文", "Gemini Carbon", 8, true))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 60 * time.Millisecond
	var streamed strings.Builder
	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_think",
		Partition:     "chat",
		Model:         "gemini-carbon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "请仔细思考后回答"}},
		FullPrompt:    "[Conversation]\n[User]\n请仔细思考后回答",
		OnTextDelta: func(d string) error {
			streamed.WriteString(d)
			return nil
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurn failed during thinking pause: %v", err)
	}
	if res.Text != "思考完成后的完整正文" || streamed.String() != "思考完成后的完整正文" {
		t.Fatalf("unexpected text=%q streamed=%q", res.Text, streamed.String())
	}
	if res.FinishReason != "stop" {
		t.Fatalf("expected finish_reason=stop, got %q", res.FinishReason)
	}
	if elapsed < 160*time.Millisecond {
		t.Fatalf("expected turn to wait through thinking phase, elapsed=%v", elapsed)
	}
}

func TestEngineOpenToolFenceDoesNotTriggerPostTextIdleGrace(t *testing.T) {
	pol, err := toolproto.CompilePolicy([]toolproto.ToolDeclaration{
		{
			Type: "function",
			Function: toolproto.FunctionSchema{
				Name: "read_file",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
	}, "auto")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}

	part1 := "先读取文件：\n```tool_call\n{\"name\":\"read_file\","
	part2 := part1 + "\"arguments\":{\"path\":\"README.md\"}}\n```"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		// 发送未闭合的 tool_call 围栏，停顿超过 postTextIdleGrace，绝不能提前截断。
		_, _ = w.Write(buildMockRobinResponse("conv-tool-open", part1, "Gemini Neon", 3, false))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-time.After(160 * time.Millisecond):
		case <-r.Context().Done():
			return
		}

		// 补全并闭合围栏后正常结束。
		_, _ = w.Write(buildMockRobinResponse("conv-tool-open", part2, "Gemini Neon", 3, true))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 60 * time.Millisecond
	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_tool_open",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Policy:        pol,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "读一下 README"}},
		FullPrompt:    "[Conversation]\n[User]\n读一下 README",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurn failed while tool fence was open: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("expected 1 read_file tool call, got %+v", res.ToolCalls)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %q", res.FinishReason)
	}
	if elapsed < 140*time.Millisecond {
		t.Fatalf("expected turn to wait for open tool fence to close, elapsed=%v", elapsed)
	}
}

func TestEnginePostToolIdlePriorityOverPostTextIdle(t *testing.T) {
	pol, err := toolproto.CompilePolicy([]toolproto.ToolDeclaration{
		{
			Type: "function",
			Function: toolproto.FunctionSchema{
				Name: "read_file",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{"type": "string"},
					},
					"required": []any{"path"},
				},
			},
		},
	}, "auto")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}

	// 故意不带末尾换行，同时验证闭合 ``` 无尾换行场景也能命中 postToolIdleGrace 快收。
	full := "先读取文件：\n```tool_call\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"README.md\"}}\n```"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		// 同时具备正文与闭合的 tool_call，但不发 completed 也不发 EOF，验证优先走 postToolIdleGrace(70ms)。
		_, _ = w.Write(buildMockRobinResponse("conv-tool-prio", full, "Gemini Neon", 3, false))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostToolIdleGrace = 70 * time.Millisecond
	eng.PostTextIdleGrace = 5 * time.Second
	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_tool_prio",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Policy:        pol,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "读一下 README"}},
		FullPrompt:    "[Conversation]\n[User]\n读一下 README",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurn failed on postToolIdleGrace priority: %v", err)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("expected 1 read_file tool call, got %+v", res.ToolCalls)
	}
	if res.FinishReason != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %q", res.FinishReason)
	}
	if elapsed < 60*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("expected fast postToolIdleGrace instead of postTextIdleGrace, elapsed=%v", elapsed)
	}
}

func TestSplitModelEffortSuffixAndFourTierPriority(t *testing.T) {
	cases := []struct {
		raw      string
		wantBase string
		wantEff  string
	}{
		{"gemini-neon@none", "gemini-neon", "none"},
		{"gemini-neon@off", "gemini-neon", "none"},
		{"gemini-neon@minimal", "gemini-neon", "none"},
		{"gemini-neon@0", "gemini-neon", "none"},
		{"gemini-neon@low", "gemini-neon", "low"},
		{"gemini-neon@1", "gemini-neon", "low"},
		{"gemini-neon@medium", "gemini-neon", "medium"},
		{"gemini-carbon@high", "gemini-carbon", "high"},
		{"gemini-carbon@xhigh", "gemini-carbon", "high"},
		{"gemini-carbon@2", "gemini-carbon", "high"},
		{"gemini-neon-low", "gemini-neon", "low"},
		{"gemini-neon-medium", "gemini-neon", "medium"},
		{"gemini-neon-high", "gemini-neon", "high"},
		{"gemini-neon-off", "gemini-neon", "none"},
		{"gemini-neon-none", "gemini-neon", "none"},
		{"gemini-flash-lite", "gemini-flash-lite", ""},
		{"gemini-neon@invalid", "gemini-neon@invalid", ""},
		{"gemini-auto", "gemini-auto", ""},
	}
	for _, tc := range cases {
		base, eff := SplitModelEffortSuffix(tc.raw)
		if base != tc.wantBase || eff != tc.wantEff {
			t.Fatalf("SplitModelEffortSuffix(%q) = (%q, %q), want (%q, %q)", tc.raw, base, eff, tc.wantBase, tc.wantEff)
		}
	}

	neon, _ := CanonicalModel("gemini-neon")
	autoSpec, _ := CanonicalModel("gemini-auto")
	intPtr := func(v int) *int { return &v }

	// 4. 兜底默认 high -> 2
	if lvl, err := ResolveEffectiveThinkingLevel(neon, "", nil, "", ""); err != nil || lvl != 2 {
		t.Fatalf("tier 4 default: got (%d, %v), want (2, nil)", lvl, err)
	}
	// 3. 控制台配置覆盖默认
	if lvl, err := ResolveEffectiveThinkingLevel(neon, "", nil, "", "low"); err != nil || lvl != 1 {
		t.Fatalf("tier 3 console: got (%d, %v), want (1, nil)", lvl, err)
	}
	// 2. 请求参数覆盖控制台配置
	if lvl, err := ResolveEffectiveThinkingLevel(neon, "", nil, "none", "low"); err != nil || lvl != 0 {
		t.Fatalf("tier 2 reqEffort: got (%d, %v), want (0, nil)", lvl, err)
	}
	if lvl, err := ResolveEffectiveThinkingLevel(neon, "", intPtr(0), "", "high"); err != nil || lvl != 0 {
		t.Fatalf("tier 2 explicit thinking_level: got (%d, %v), want (0, nil)", lvl, err)
	}
	// 1. 模型名 @<effort> 后缀覆盖请求参数与控制台配置
	if lvl, err := ResolveEffectiveThinkingLevel(neon, "low", intPtr(0), "none", "high"); err != nil || lvl != 1 {
		t.Fatalf("tier 1 suffix: got (%d, %v), want (1, nil)", lvl, err)
	}
	// 3 (异步 Deep Think) 继续返回 422
	if _, err := ResolveEffectiveThinkingLevel(neon, "", intPtr(3), "", ""); err == nil {
		t.Fatal("expected 422 error for thinking_level=3")
	} else if te, ok := err.(*TurnError); !ok || te.Status != 422 {
		t.Fatalf("expected TurnError 422, got %+v", err)
	}
	// gemini-auto 始终忽略所有思考档位配置与请求参数
	if lvl, err := ResolveEffectiveThinkingLevel(autoSpec, "high", intPtr(2), "high", "low"); err != nil || lvl != 0 {
		t.Fatalf("gemini-auto must ignore thinking levels, got (%d, %v)", lvl, err)
	}
}

func TestEngineOmitsTemporaryChatField31AndDeletesOneShotConversation(t *testing.T) {
	var sawField31 atomic.Bool
	var deleteCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		switch r.URL.Path {
		case wire.RPCDeleteConversation:
			deleteCount.Add(1)
			f, _ := wire.FrameGRPC(nil)
			_, _ = w.Write(f)
		case wire.RPCProcessQuery:
			body, _ := io.ReadAll(r.Body)
			dec := wire.NewStreamFrameDecoder(wire.MaxMessageBytes)
			frames, err := dec.Feed(body)
			if err == nil && len(frames) > 0 {
				if outer, err := wire.Parse(frames[0]); err == nil {
					if f1000, _ := wire.FindOne(outer, 1000, wire.WireBytes); f1000 != nil {
						if initF, err := wire.Parse(f1000.Payload); err == nil {
							if f1001, _ := wire.FindOne(initF, 1001, wire.WireBytes); f1001 != nil {
								if wrap, err := wire.Parse(f1001.Payload); err == nil {
									if tplF, _ := wire.FindOne(wrap, 1, wire.WireBytes); tplF != nil {
										if tpl, err := wire.Parse(tplF.Payload); err == nil {
											if f31, _ := wire.FindOne(tpl, 31, wire.WireVarint); f31 != nil {
												sawField31.Store(true)
											}
										}
									}
								}
							}
						}
					}
				}
			}
			_, _ = w.Write(buildMockRobinResponse("conv-cleanup-1", "普通对话响应正常", "Gemini Neon", 3, true))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)

	// 1. 默认未开启 prefix_cache：不发 field 31，且回合结束后异步清理会话记录
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_clean",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "你好"}},
		FullPrompt:    "[Conversation]\n[User]\n你好",
	})
	if err != nil || res.Text != "普通对话响应正常" {
		t.Fatalf("ExecuteTurn failed: res=%+v err=%v", res, err)
	}
	if sawField31.Load() {
		t.Fatal("outbound ProcessQuery request must NOT encode field 31 (TemporaryChat)")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && deleteCount.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if deleteCount.Load() != 1 {
		t.Fatalf("expected 1 async DeleteConversation call for one-shot turn, got %d", deleteCount.Load())
	}

	// 2. 开启 prefix_cache 且成功入池续聊：不删除会话，保留多轮续聊游标
	_, _ = eng.Store.UpdateSettings(func(s *store.Settings) error {
		s.PrefixCacheEnabled = true
		return nil
	})
	res2, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_clean",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "开启续聊缓存"}},
		FullPrompt:    "[Conversation]\n[User]\n开启续聊缓存",
	})
	if err != nil || res2.PrefixCacheState != "seed" {
		t.Fatalf("expected prefix cache seed, got res=%+v err=%v", res2, err)
	}
	time.Sleep(120 * time.Millisecond)
	if deleteCount.Load() != 1 {
		t.Fatalf("prefix-cached conversation must NOT be deleted, deleteCount=%d", deleteCount.Load())
	}
}

func TestDeleteConversationBoundedWorkerQueueBurstDropAndShutdown(t *testing.T) {
	// 1. 突发 32 个清理任务（大于 8 个固定 worker）：经有界队列全部消化，零丢弃，Shutdown 优雅排空退出
	var handled atomic.Int32
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == wire.RPCDeleteConversation {
			time.Sleep(10 * time.Millisecond)
			handled.Add(1)
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer fastSrv.Close()

	eng1 := newTestEngine(t, fastSrv)
	eng1.RPC.Origin = fastSrv.URL
	eng1.RPC.HTTPClient = fastSrv.Client()
	const burst = 32
	for i := 0; i < burst; i++ {
		if !eng1.enqueueDeleteConversation(eng1.RPC, "tok", fmt.Sprintf("conv-burst-%d", i)) {
			t.Fatalf("burst task %d unexpectedly dropped", i)
		}
	}
	eng1.Shutdown()
	if got := handled.Load(); got != burst {
		t.Fatalf("expected all %d burst deletes drained before Shutdown returned, got %d", burst, got)
	}
	// 停机后再次入队直接返回 false，不 panic
	if eng1.enqueueDeleteConversation(eng1.RPC, "tok", "conv-after-shutdown") {
		t.Fatal("enqueue after Shutdown must return false")
	}

	// 2. 上游卡死 + 队列满时：入队立即可返不阻塞并触发 Debug 日志；Shutdown 超时后强制取消且不泄漏协程
	blocked := make(chan struct{})
	var startedWorkers atomic.Int32
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedWorkers.Add(1)
		select {
		case <-r.Context().Done():
		case <-blocked:
		}
	}))
	defer func() {
		close(blocked)
		stallSrv.Close()
	}()

	eng2 := newTestEngine(t, stallSrv)
	eng2.RPC.Origin = stallSrv.URL
	eng2.RPC.HTTPClient = stallSrv.Client()
	eng2.deleteWorkerCount = 2
	eng2.deleteQueueCap = 4
	eng2.deleteShutdownGrace = 80 * time.Millisecond
	var dropLogs atomic.Int32
	eng2.DebugLog = func(mod, format string, args ...any) {
		if strings.Contains(format, "清理队列已满") {
			dropLogs.Add(1)
		}
	}

	// 先填满 2 个 worker 并确认均已进入卡死上游
	for i := 0; i < 2; i++ {
		eng2.enqueueDeleteConversation(eng2.RPC, "tok", fmt.Sprintf("conv-stall-w%d", i))
	}
	waitDeadline := time.Now().Add(time.Second)
	for time.Now().Before(waitDeadline) && startedWorkers.Load() < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	if startedWorkers.Load() < 2 {
		t.Fatalf("expected 2 workers stalled in upstream, got %d", startedWorkers.Load())
	}

	// 填满 cap=4 的缓冲队列并继续突发投递 10 条，验证完全非阻塞且记录 Debug 丢弃日志
	start := time.Now()
	accepted, dropped := 0, 0
	for i := 0; i < 14; i++ {
		if eng2.enqueueDeleteConversation(eng2.RPC, "tok", fmt.Sprintf("conv-stall-q%d", i)) {
			accepted++
		} else {
			dropped++
		}
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("enqueue blocked when queue was full: elapsed=%v", time.Since(start))
	}
	if accepted != 4 || dropped != 10 {
		t.Fatalf("expected accepted=4 dropped=10, got accepted=%d dropped=%d", accepted, dropped)
	}
	if dropLogs.Load() != 10 {
		t.Fatalf("expected 10 Debug drop logs, got %d", dropLogs.Load())
	}

	// Shutdown 应在 grace 后取消卡死请求并干净回收全部 worker（二次调用幂等）
	shutStart := time.Now()
	eng2.Shutdown()
	eng2.Shutdown()
	if time.Since(shutStart) > time.Second {
		t.Fatalf("Shutdown hung on stalled delete workers: elapsed=%v", time.Since(shutStart))
	}
	runtime.Gosched()
}
