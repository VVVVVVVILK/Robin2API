package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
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
