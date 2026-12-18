package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

func buildMockResponseWithCompleteness(convID, text, attr string, mode uint64, completed bool, completenessState *uint64) []byte {
	modelParts := [][]byte{
		wire.FieldString(1, "resp-1"),
		wire.FieldBytes(2, wire.FieldString(1, text)),
	}
	if completenessState != nil {
		modelParts = append(modelParts, wire.FieldVarint(19, *completenessState))
	}
	modelResp := wire.Concat(modelParts...)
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

func TestClassifyTextIdleTier(t *testing.T) {
	jsonObjRF := &toolproto.ResponseFormat{Type: "json_object"}
	stagedRF := &toolproto.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &toolproto.JSONSchemaSpec{
			Name: "staged_2",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"seg_1": map[string]any{"type": "string"},
					"seg_2": map[string]any{"type": "string"},
				},
				"required":             []any{"seg_1", "seg_2"},
				"additionalProperties": false,
			},
		},
	}

	cases := []struct {
		name     string
		text     string
		rf       *toolproto.ResponseFormat
		mustTool bool
		hasTool  bool
		want     textIdleTier
	}{
		{name: "cjk period", text: "正文已经完整结束。", want: idleTierNatural},
		{name: "english period after number", text: "173 * 49 = 8477.", want: idleTierNatural},
		{name: "closed think tag and sentence", text: "<think>推演完毕</think>\n回答好了！", want: idleTierNatural},
		{name: "closed code fence", text: "代码如下：\n```go\nfunc main() {}\n```", want: idleTierNatural},
		{name: "inline backtick think tag not unclosed", text: "酒馆里可以用 `<think>` 标签来折叠思考。", want: idleTierNatural},
		{name: "think tag inside closed code block ignored", text: "示例：\n```xml\n<think>示例\n```\n", want: idleTierNatural},
		{name: "inline triple backticks not open fence", text: "用 ```hello``` 表示代码。", want: idleTierNatural},
		{name: "mid sentence chinese", text: "我认为这个问题可以分为三个部分，首先", want: idleTierMidSentence},
		{name: "mid sentence comma", text: "第一步打开开关，", want: idleTierMidSentence},
		{name: "mid sentence english", text: "The answer is", want: idleTierMidSentence},
		{name: "bare numbered list marker", text: "步骤如下：\n1.", want: idleTierMidSentence},
		{name: "bare bullet marker", text: "列表：\n*", want: idleTierMidSentence},
		{name: "unclosed backtick fence", text: "```go\nfunc main() {", want: idleTierUnclosed},
		{name: "unclosed tilde fence", text: "~~~python\nprint(1)", want: idleTierUnclosed},
		{name: "unclosed think tag", text: "<think>\n正在思考第一点。", want: idleTierUnclosed},
		{name: "unclosed uppercase think tag", text: "<THINK>reasoning.", want: idleTierUnclosed},
		{name: "partial trailing think tag", text: "好的 <think", want: idleTierUnclosed},
		{name: "self closing think tag is closed", text: "<think/>完成。", want: idleTierNatural},
		{name: "structured json incomplete", text: `{"a": 1,`, rf: jsonObjRF, want: idleTierUnclosed},
		{name: "structured json complete", text: `{"a": 1}`, rf: jsonObjRF, want: idleTierNatural},
		{name: "structured json fenced complete", text: "```json\n{\"a\": 1}\n```", rf: jsonObjRF, want: idleTierNatural},
		{name: "structured schema missing required field stays unclosed", text: `{"seg_1": "只有第一段"}`, rf: stagedRF, want: idleTierUnclosed},
		{name: "structured schema complete after think tag", text: "<think>ok</think>\n{\"seg_1\":\"一\",\"seg_2\":\"二\"}", rf: stagedRF, want: idleTierNatural},
		{name: "forced tool missing", text: "让我查一下。", mustTool: true, hasTool: false, want: idleTierUnclosed},
		{name: "forced tool present", text: "查到了。", mustTool: true, hasTool: true, want: idleTierNatural},
		{name: "unclosed sillytavern game tag", text: "<game>\n建安初年，许都城外。", want: idleTierUnclosed},
		{name: "closed sillytavern game tag", text: "<game>\n建安初年，许都城外。\n</game>", want: idleTierNatural},
		{name: "unclosed mvu UpdateVariable tag", text: "<UpdateVariable>\nHP = 100。", want: idleTierUnclosed},
		{name: "unclosed custom standalone block tag", text: "<MeowPanel>\n第一段剧情结束了。", want: idleTierUnclosed},
		{name: "closed custom standalone block tag", text: "<MeowPanel>\n第一段剧情结束了。\n</MeowPanel>", want: idleTierNatural},
		{name: "inline placeholder angle brackets not unclosed", text: "请把回调地址 <url> 复制到输入框。", want: idleTierNatural},
		{name: "html void br tag not unclosed", text: "第一行<br>第二行。", want: idleTierNatural},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyTextIdleTier(tc.text, tc.rf, tc.mustTool, tc.hasTool)
			if got != tc.want {
				t.Fatalf("classifyTextIdleTier(%q) = %v, want %v", tc.text, got, tc.want)
			}
		})
	}
}

func TestTextIdleDurationForTier(t *testing.T) {
	if got := textIdleDurationForTier(12*time.Second, idleTierNatural, true); got != 12*time.Second {
		t.Fatalf("natural=%v, want 12s", got)
	}
	if got := textIdleDurationForTier(12*time.Second, idleTierMidSentence, true); got != 20*time.Second {
		t.Fatalf("mid=%v, want 20s", got)
	}
	if got := textIdleDurationForTier(12*time.Second, idleTierUnclosed, true); got != 40*time.Second {
		t.Fatalf("unclosed=%v, want 40s", got)
	}
	if got := textIdleDurationForTier(30*time.Second, idleTierNatural, true); got != 30*time.Second {
		t.Fatalf("natural 30s=%v, want 30s", got)
	}
	if got := textIdleDurationForTier(30*time.Second, idleTierMidSentence, true); got != 50*time.Second {
		t.Fatalf("mid 30s=%v, want 50s", got)
	}
	if got := textIdleDurationForTier(30*time.Second, idleTierUnclosed, true); got != 90*time.Second {
		t.Fatalf("unclosed 30s=%v, want 90s", got)
	}
	if got := textIdleDurationForTier(40*time.Second, idleTierMidSentence, true); got != 60*time.Second {
		t.Fatalf("capped mid=%v, want 60s", got)
	}
	if got := textIdleDurationForTier(40*time.Second, idleTierUnclosed, true); got != 90*time.Second {
		t.Fatalf("capped unclosed=%v, want 90s", got)
	}
}

func TestEngineCompletenessState2TriggersFastCompleteGrace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		s1 := uint64(1)
		s2 := uint64(2)
		_, _ = w.Write(buildMockResponseWithCompleteness("conv-mf19", "第一段", "Gemini Hydrogen", 1, false, &s1))
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(20 * time.Millisecond)
		// 只置位 ModelResponse field 19 = 2，不置位 ClientResponse field 9 = 1，也不发 EOF。
		_, _ = w.Write(buildMockResponseWithCompleteness("conv-mf19", "第一段，已完成。", "Gemini Hydrogen", 1, false, &s2))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostCompleteGrace = 60 * time.Millisecond
	eng.PostTextIdleGrace = 5 * time.Second

	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_mf19",
		Partition:     "chat",
		Model:         "gemini-hydrogen",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "测试 mf19"}},
		FullPrompt:    "[Conversation]\n[User]\n测试 mf19",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurn failed: %v", err)
	}
	if res.Text != "第一段，已完成。" {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("expected fast completeGrace via mf.19==2, elapsed=%v", elapsed)
	}
}

func TestEngineDuplicateFramesDoNotResetIdleGrace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		s1 := uint64(1)
		frame := buildMockResponseWithCompleteness("conv-dup", "重复帧不会重置计时器。", "Gemini Hydrogen", 1, false, &s1)
		// 每 25ms 持续重发完全相同的快照帧，模拟上游卡死重复刷帧。
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		_, _ = w.Write(frame)
		if flusher != nil {
			flusher.Flush()
		}
		for {
			select {
			case <-ticker.C:
				if _, err := w.Write(frame); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			case <-r.Context().Done():
				return
			}
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 90 * time.Millisecond

	start := time.Now()
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_dup",
		Partition:     "chat",
		Model:         "gemini-hydrogen",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "测试重复帧"}},
		FullPrompt:    "[Conversation]\n[User]\n测试重复帧",
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ExecuteTurn failed: %v", err)
	}
	if res.Text != "重复帧不会重置计时器。" {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if elapsed < 75*time.Millisecond || elapsed > 600*time.Millisecond {
		t.Fatalf("duplicate frames should not postpone idle grace, elapsed=%v", elapsed)
	}
}

func TestEngineUnclosedThinkTagExtendsIdleGrace(t *testing.T) {
	part1 := "<think>\n让我仔细推演一下这个设定。"
	part2 := part1 + "\n</think>\n推演完毕，这是最终回答。"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = w.Write(buildMockRobinResponse("conv-think-tag", part1, "Gemini Neon", 3, false))
		if flusher != nil {
			flusher.Flush()
		}
		// 停顿 140ms：大于基础自然收尾 70ms，但小于未闭合保护 233ms。
		select {
		case <-time.After(140 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(buildMockRobinResponse("conv-think-tag", part2, "Gemini Neon", 3, true))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 70 * time.Millisecond

	var streamed strings.Builder
	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_think_tag",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "请用 think 标签"}},
		FullPrompt:    "[Conversation]\n[User]\n请用 think 标签",
		OnTextDelta: func(d string) error {
			streamed.WriteString(d)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ExecuteTurn failed during unclosed <think> pause: %v", err)
	}
	if res.Text != part2 || streamed.String() != part2 {
		t.Fatalf("unclosed <think> truncated prematurely: text=%q streamed=%q", res.Text, streamed.String())
	}
}

func TestEngineIdleCutWithoutCompletedDoesNotSeedPrefixCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		s1 := uint64(1)
		_, _ = w.Write(buildMockResponseWithCompleteness("conv-nocache", "未收到完成标记的正文。", "Gemini Hydrogen", 1, false, &s1))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	_, _ = eng.Store.UpdateSettings(func(s *store.Settings) error {
		s.PrefixCacheEnabled = true
		return nil
	})
	eng.PostTextIdleGrace = 70 * time.Millisecond

	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_nocache",
		Partition:     "chat",
		Model:         "gemini-hydrogen",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "测试缓存保护"}},
		FullPrompt:    "[Conversation]\n[User]\n测试缓存保护",
	})
	if err != nil {
		t.Fatalf("ExecuteTurn failed: %v", err)
	}
	if res.Text != "未收到完成标记的正文。" {
		t.Fatalf("unexpected text: %q", res.Text)
	}
	if res.PrefixCacheState == "seed" {
		t.Fatalf("idle cut without completed should not seed prefix cache, got %q", res.PrefixCacheState)
	}
}

func TestEngineCompletenessState2SeedsPrefixCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		s2 := uint64(2)
		_, _ = w.Write(buildMockResponseWithCompleteness("conv-cache-mf19", "通过 mf19 完成的正文。", "Gemini Hydrogen", 1, false, &s2))
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	_, _ = eng.Store.UpdateSettings(func(s *store.Settings) error {
		s.PrefixCacheEnabled = true
		return nil
	})
	eng.PostCompleteGrace = 60 * time.Millisecond
	eng.PostTextIdleGrace = 5 * time.Second

	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_cache_mf19",
		Partition:     "chat",
		Model:         "gemini-hydrogen",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "测试 mf19 缓存"}},
		FullPrompt:    "[Conversation]\n[User]\n测试 mf19 缓存",
	})
	if err != nil {
		t.Fatalf("ExecuteTurn failed: %v", err)
	}
	if res.PrefixCacheState != "seed" {
		t.Fatalf("expected prefix cache seed when mf.19==2, got %q", res.PrefixCacheState)
	}
}

func TestEngineUnclosedCodeFenceExtendsIdleGrace(t *testing.T) {
	part1 := "示例如下：\n```go\nfunc main() {"
	part2 := part1 + "\n\tfmt.Println(\"ok\")\n}\n```"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		_, _ = w.Write(buildMockRobinResponse("conv-code-fence", part1, "Gemini Neon", 3, false))
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-time.After(140 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(buildMockRobinResponse("conv-code-fence", part2, "Gemini Neon", 3, true))
		if flusher != nil {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	eng := newTestEngine(t, srv)
	eng.PostTextIdleGrace = 70 * time.Millisecond

	res, err := eng.ExecuteTurn(context.Background(), TurnRequest{
		OwnerID:       "key_code_fence",
		Partition:     "chat",
		Model:         "gemini-neon",
		ThinkingLevel: 2,
		Messages:      []cache.ChatMessage{{Role: "user", Content: "写段代码"}},
		FullPrompt:    "[Conversation]\n[User]\n写段代码",
	})
	if err != nil {
		t.Fatalf("ExecuteTurn failed during unclosed code fence pause: %v", err)
	}
	if res.Text != part2 {
		t.Fatalf("unclosed code fence truncated prematurely: got %q", res.Text)
	}
}

func TestSettingsPostTextIdleGraceNormalization(t *testing.T) {
	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if got := st.Settings().PostTextIdleGraceMs; got != 30000 {
		t.Fatalf("default PostTextIdleGraceMs = %d, want 30000", got)
	}
	cfg, err := st.UpdateSettings(func(s *store.Settings) error {
		s.PostTextIdleGraceMs = 15000
		return nil
	})
	if err != nil || cfg.PostTextIdleGraceMs != 15000 {
		t.Fatalf("expected 15000, got %d (err=%v)", cfg.PostTextIdleGraceMs, err)
	}
	cfg, err = st.UpdateSettings(func(s *store.Settings) error {
		s.PostTextIdleGraceMs = 500 // below minimum 3000ms
		return nil
	})
	if err != nil || cfg.PostTextIdleGraceMs != 30000 {
		t.Fatalf("expected fallback 30000 for out-of-range low, got %d (err=%v)", cfg.PostTextIdleGraceMs, err)
	}
}
