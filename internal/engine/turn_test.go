package engine

import (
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

func TestExecuteTurnNeverAutoAcceptsTermsOnPreconditionOrRegion(t *testing.T) {
	var (
		acceptCalls  atomic.Int32
		processCalls atomic.Int32
	)
	mode := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case wire.RPCAcceptTerms:
			acceptCalls.Add(1)
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			_, _ = w.Write(nil)
		case wire.RPCGetTermsVersion:
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			f, _ := wire.FrameGRPC(wire.FieldVarint(1, 2))
			_, _ = w.Write(f)
		case wire.RPCProcessQuery:
			processCalls.Add(1)
			switch mode.Load() {
			case 0:
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Status", "9")
				w.Header().Set("Grpc-Message", "terms required")
			case 1:
				w.Header().Set("Grpc-Message", "User location is not supported for the API use.")
				w.WriteHeader(http.StatusForbidden)
			default:
				w.Header().Set("Content-Type", "application/grpc")
				w.Header().Set("Grpc-Status", "0")
				_, _ = w.Write(buildMockRobinResponse("conv-terms-ok", "条款已确认后正常响应", "Gemini Neon", 3, true))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir(), "pass-engine-terms")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_engine_terms",
		Email:        "engine@example.test",
		Subject:      "sub_engine_terms",
		Enabled:      true,
		AccessToken:  "valid-token",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
		Terms:        oauth.TermsInfo{Status: "unknown"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	eng.HTTPClient = srv.Client()
	eng.RobinOrigin = srv.URL
	eng.RPC.Origin = srv.URL

	mode.Store(0)
	_, err = eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:    "key_engine_terms",
		Partition:  "chat",
		Model:      "gemini-neon",
		Messages:   []cache.ChatMessage{{Role: "user", Content: "hi"}},
		FullPrompt: "[Conversation]\n[User]\nhi",
	})
	te, ok := err.(*TurnError)
	if !ok || te.Status != 412 || te.Code != "ROBIN_UPSTREAM_PRECONDITION" || !te.PreconditionFail {
		t.Fatalf("gRPC 9 expected 412 ROBIN_UPSTREAM_PRECONDITION, got %#v", err)
	}
	if acceptCalls.Load() != 0 {
		t.Fatalf("ordinary ExecuteTurn must not call AcceptMainTerms, got %d", acceptCalls.Load())
	}

	mode.Store(1)
	_, err = eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:    "key_engine_terms",
		Partition:  "chat",
		Model:      "gemini-neon",
		Messages:   []cache.ChatMessage{{Role: "user", Content: "hi"}},
		FullPrompt: "[Conversation]\n[User]\nhi",
	})
	te, ok = err.(*TurnError)
	if !ok || te.Status != 403 || te.Code != "ROBIN_UPSTREAM_FORBIDDEN" || te.PreconditionFail {
		t.Fatalf("region restriction expected 403 ROBIN_UPSTREAM_FORBIDDEN, got %#v", err)
	}
	if acceptCalls.Load() != 0 {
		t.Fatalf("region restriction must not call AcceptMainTerms, got %d", acceptCalls.Load())
	}
	if processCalls.Load() != 2 {
		t.Fatalf("expected exactly two ProcessQuery calls, got %d", processCalls.Load())
	}

	mode.Store(2)
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:    "key_engine_terms",
		Partition:  "chat",
		Model:      "gemini-neon",
		Messages:   []cache.ChatMessage{{Role: "user", Content: "hi"}},
		FullPrompt: "[Conversation]\n[User]\nhi",
	})
	if err != nil || res.Text != "条款已确认后正常响应" {
		t.Fatalf("accepted/compatible path expected normal success, res=%+v err=%v", res, err)
	}
	if acceptCalls.Load() != 0 {
		t.Fatalf("normal execution must not call AcceptMainTerms, got %d", acceptCalls.Load())
	}
}

func TestEnsureValidAccessTokenReturnsErrorWhenRefreshSaveFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-access",
			"refresh_token": "new-refresh",
			"expires_in":    3600,
		})
	}))
	defer srv.Close()

	st, err := store.Open(t.TempDir(), "pass-engine-refresh")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_refresh_fail",
		Email:        "refresh@example.test",
		Subject:      "sub_refresh_fail",
		Enabled:      true,
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		ExpiresAt:    time.Now().Add(-time.Minute).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", Status: "ok", Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	eng.HTTPClient = srv.Client()
	eng.TokenURL = srv.URL + "/token"
	dir := st.DataDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json.tmp.block"), []byte("x"), 0o600); err != nil {
		t.Fatalf("seed tmp: %v", err)
	}
	// Force the atomic rename target to fail by replacing state.json with a directory.
	if err := os.Remove(filepath.Join(dir, "state.json")); err != nil {
		t.Fatalf("remove state.json: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "state.json"), 0o700); err != nil {
		t.Fatalf("mkdir state.json: %v", err)
	}
	token, err := eng.EnsureValidAccessToken(context.Background(), "acc_refresh_fail")
	if err == nil || token != "" {
		t.Fatalf("expected refresh save failure, token=%q err=%v", token, err)
	}
	te, ok := err.(*TurnError)
	if !ok || te.Code != "ROBIN_STORAGE_FAIL" || te.Status != 500 {
		t.Fatalf("expected ROBIN_STORAGE_FAIL/500, got %#v", err)
	}
	acc, _ := st.GetAccount("acc_refresh_fail")
	if acc.AccessToken != "old-access" || acc.RefreshToken != "old-refresh" || acc.ExpiresAt < 0 || acc.ExpiresAt > time.Now().UnixMilli() {
		t.Fatalf("failed refresh must not publish new tokens, got %+v", acc)
	}
	if acc.LastErrorCode != "" {
		t.Fatalf("failed refresh must not publish last-error mutation, got %+v", acc)
	}
}

func TestPersistAccountStateThrottlingAndImmediateRecovery(t *testing.T) {
	st, err := store.Open(t.TempDir(), "pass-throttle")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_thr",
		Email:        "thr@example.test",
		Subject:      "sub_thr",
		Enabled:      true,
		AccessToken:  "at",
		RefreshToken: "rt",
		Subscription: oauth.SubscriptionInfo{Source: "official", Status: "ok", Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	writes := 0
	st.SetWriteFailureForTest(func(path string, data []byte, perm os.FileMode) error {
		writes++
		return os.WriteFile(path, data, perm)
	})
	defer st.SetWriteFailureForTest(nil)

	eng := New(st, proxy.NewDialer(""))
	eng.AccountStatePersistInterval = 5 * time.Minute
	eng.ErrorPersistInterval = 1 * time.Minute
	spec, _ := CanonicalModel("gemini-neon")

	// 1. 首次验证应落盘 1 次；连续重复验证在节流窗口内不再写盘。
	eng.persistAccountSuccessThrottled("acc_thr", spec, true, nil)
	if writes != 1 {
		t.Fatalf("first verified persist writes=%d, want 1", writes)
	}
	for i := 0; i < 5; i++ {
		eng.persistAccountSuccessThrottled("acc_thr", spec, true, nil)
	}
	if writes != 1 {
		t.Fatalf("throttled verified persists should stay at 1 write, got %d", writes)
	}

	// 2. 相同错误码在窗口内节流，切换错误码立即落盘。
	eng.persistAccountErrorThrottled("acc_thr", "ROBIN_QUOTA_DEPLETED", "gemini-neon")
	eng.persistAccountErrorThrottled("acc_thr", "ROBIN_QUOTA_DEPLETED", "gemini-neon")
	if writes != 2 {
		t.Fatalf("duplicate error should throttle to 2 total writes, got %d", writes)
	}
	eng.persistAccountErrorThrottled("acc_thr", "ROBIN_UPSTREAM_DOWN", "gemini-neon")
	if writes != 3 {
		t.Fatalf("new error code should persist immediately (3 writes), got %d", writes)
	}

	// 3. 恢复成功后即使验证仍在窗口内，清空错误码必须立即落盘。
	eng.persistAccountSuccessThrottled("acc_thr", spec, true, nil)
	if writes != 4 {
		t.Fatalf("error recovery must flush immediately (4 writes), got %d", writes)
	}
	acc, _ := st.GetAccount("acc_thr")
	if acc.LastErrorCode != "" || acc.ModelStates[spec.ID].State != "verified" {
		t.Fatalf("unexpected account state after recovery: %+v", acc)
	}

	// 4. 被动额度首次写入及剩余比例变化立即落盘，相同快照节流。
	rem80 := 80.0
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	pq1 := &oauth.QuotaInfo{Source: "official", Status: "ok", UpdatedAt: nowISO, RemainingPercent: &rem80, Budgets: []oauth.QuotaBudget{{SourcePath: "b1", RemainingPercent: &rem80}}}
	eng.persistAccountSuccessThrottled("acc_thr", spec, true, pq1)
	if writes != 5 {
		t.Fatalf("first passive quota should persist (5 writes), got %d", writes)
	}
	eng.persistAccountSuccessThrottled("acc_thr", spec, true, pq1)
	if writes != 5 {
		t.Fatalf("unchanged passive quota should throttle (5 writes), got %d", writes)
	}
	rem70 := 70.0
	pq2 := &oauth.QuotaInfo{Source: "official", Status: "ok", UpdatedAt: nowISO, RemainingPercent: &rem70, Budgets: []oauth.QuotaBudget{{SourcePath: "b1", RemainingPercent: &rem70}}}
	eng.persistAccountSuccessThrottled("acc_thr", spec, true, pq2)
	if writes != 6 {
		t.Fatalf("changed passive quota should persist immediately (6 writes), got %d", writes)
	}
}

func TestEnginePassiveQuotaCallbackAndStreamingFallbackConsistency(t *testing.T) {
	// 1. OnPassiveQuota callback fires only when passive quota is actually persisted.
	st, err := store.Open(t.TempDir(), "admin-pass")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_pq",
		Email:        "pq@example.test",
		Subject:      "sub_pq",
		Enabled:      true,
		AccessToken:  "tok",
		RefreshToken: "rt",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Source: "official", RPC: "GetUserStatus", Status: "ok", Tier: "pro"},
	}); err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	eng := New(st, proxy.NewDialer(""))
	eng.AccountStatePersistInterval = 5 * time.Minute
	var cbCount int
	eng.OnPassiveQuota = func(accountID string, pq *oauth.QuotaInfo) {
		if accountID == "acc_pq" && pq != nil {
			cbCount++
		}
	}
	spec, _ := CanonicalModel("gemini-neon")
	rem80 := 80.0
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	pq := &oauth.QuotaInfo{Source: "official", Status: "ok", UpdatedAt: nowISO, RemainingPercent: &rem80, Budgets: []oauth.QuotaBudget{{SourcePath: "b1", RemainingPercent: &rem80}}}
	eng.persistAccountSuccessThrottled("acc_pq", spec, true, pq)
	eng.persistAccountSuccessThrottled("acc_pq", spec, true, pq)
	if cbCount != 1 {
		t.Fatalf("expected OnPassiveQuota called once on throttled identical updates, got %d", cbCount)
	}

	// 2. Streaming XML fallback tool call does not leak into streamed prose and extracts cleanly at EOF.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		_, _ = w.Write(buildMockRobinResponse(
			"conv-xml-fb",
			"Running check <tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}</tool_call>",
			"Gemini Neon",
			3,
			true,
		))
	}))
	defer srv.Close()
	eng.HTTPClient = srv.Client()
	eng.RobinOrigin = srv.URL
	eng.RPC.Origin = srv.URL
	pol, err := toolproto.CompilePolicy([]toolproto.ToolDeclaration{
		{Type: "function", Function: toolproto.FunctionSchema{Name: "read_file"}},
	}, "auto")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}
	var streamed strings.Builder
	res, turnErr := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "owner_1",
		Partition:     "openai",
		Model:         "gemini-neon",
		ThinkingLevel: 1,
		FullPrompt:    "check a.go",
		Policy:        pol,
		OnTextDelta: func(delta string) error {
			streamed.WriteString(delta)
			return nil
		},
	})
	if turnErr != nil {
		t.Fatalf("ExecuteTurn: %+v", turnErr)
	}
	if strings.Contains(streamed.String(), "<tool_call>") {
		t.Fatalf("streamed prose leaked <tool_call>: %q", streamed.String())
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("expected 1 fallback read_file tool call, got %+v", res.ToolCalls)
	}
	if !strings.HasPrefix(res.Text, streamed.String()) {
		t.Fatalf("final text %q does not preserve streamed prefix %q", res.Text, streamed.String())
	}
}
