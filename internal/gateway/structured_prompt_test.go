package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vilk/robin2api/internal/cache"
	"github.com/vilk/robin2api/internal/engine"
	"github.com/vilk/robin2api/internal/oauth"
	"github.com/vilk/robin2api/internal/proxy"
	"github.com/vilk/robin2api/internal/store"
	"github.com/vilk/robin2api/internal/toolproto"
	"github.com/vilk/robin2api/internal/wire"
)

func TestAssembleTurnPromptStructuredTailPlacementWithoutConflictingToolHint(t *testing.T) {
	pol, err := toolproto.CompilePolicy([]toolproto.ToolDeclaration{
		{
			Type: "function",
			Function: toolproto.FunctionSchema{
				Name:        "fetch_latest_draft_input",
				Description: "Already called; write complete reply.",
				Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		},
	}, "none")
	if err != nil {
		t.Fatalf("CompilePolicy: %v", err)
	}
	rf, err := toolproto.NormalizeResponseFormat(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   "staged_manuscript_6",
			"strict": true,
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"seg_1":         map[string]any{"type": "string"},
					"tw_postscript": map[string]any{"type": "string"},
				},
				"required":             []any{"seg_1", "tw_postscript"},
				"additionalProperties": false,
			},
		},
	})
	if err != nil {
		t.Fatalf("NormalizeResponseFormat: %v", err)
	}

	origSys := "ORIGINAL_PRESET_SYSTEM_BLOCK_UNMODIFIED"
	origUser := "ORIGINAL_USER_MESSAGE_UNMODIFIED"
	_, full, err := assembleTurnPrompt([]cache.ChatMessage{
		{Role: "system", Content: origSys},
		{Role: "user", Content: origUser},
	}, pol, rf)
	if err != nil {
		t.Fatalf("assembleTurnPrompt: %v", err)
	}
	if !strings.Contains(full, origSys) || !strings.Contains(full, origUser) {
		t.Fatalf("original user/system messages altered")
	}
	if !strings.Contains(full, "## Required JSON Schema Output (staged_manuscript_6)") {
		t.Fatalf("expected original upstream BuildStructuredInstruction preserved")
	}
	if strings.Contains(full, "[Output Format]") {
		t.Fatalf("must not add any custom [Output Format] tail prompt")
	}
	if !strings.HasSuffix(full, "</dialogue>") {
		t.Fatalf("expected prompt to end cleanly with </dialogue> when tool_choice=none, got tail: %q", full[max(0, len(full)-60):])
	}
}

func TestGatewayStructuredOutputSingleShotWithThinkAndRawNewlines(t *testing.T) {
	var upstreamCalls atomic.Int32
	mockReply := "<think>先构思场景细节。</think>\n```json\n{\n  \"seg_1\": \"<p>第一段第一行\n第一段第二行</p>\",\n  \"seg_2\": \"第二段\",\n  \"tw_postscript\": \"附言\",\n}\n```"

	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wire.RPCProcessQuery {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Grpc-Status", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "0")
		w.WriteHeader(http.StatusOK)

		modelResp := wire.Concat(
			wire.FieldString(1, "resp-struct-1"),
			wire.FieldBytes(2, wire.FieldString(1, mockReply)),
		)
		clientResp := wire.Concat(
			wire.FieldBytes(1, modelResp),
			wire.FieldBytes(2, wire.Concat(wire.FieldString(1, "conv-struct"), wire.FieldString(2, "req-struct"))),
			wire.FieldVarint(9, 1),
			wire.FieldString(30, "Gemini Neon"),
			wire.FieldVarint(41, 3),
			wire.FieldVarint(42, 2),
		)
		outer := wire.FieldBytes(1003, wire.FieldBytes(1, clientResp))
		framed, _ := wire.FrameGRPC(outer)
		_, _ = w.Write(framed)
	}))
	defer mockUpstream.Close()

	st, err := store.Open(t.TempDir(), "pass123456")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	_, _ = st.UpsertAccount(&store.AccountRecord{
		ID:           "acc_pro_struct",
		Email:        "pro@example.test",
		Enabled:      true,
		AccessToken:  "valid-token",
		RefreshToken: "valid-refresh",
		ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
		Subscription: oauth.SubscriptionInfo{Status: "ok", Tier: "pro"},
	})
	_, apiKey, err := st.CreateAPIKey("struct-key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	eng := engine.New(st, proxy.NewDialer(""))
	eng.HTTPClient = mockUpstream.Client()
	eng.RobinOrigin = mockUpstream.URL
	srv := NewServer(eng)
	defer srv.CloseFlows()
	apiSrv := httptest.NewServer(srv.Handler())
	defer apiSrv.Close()

	reqBody := `{
		"model": "gemini-neon",
		"stream": true,
		"tools": [{"type":"function","function":{"name":"fetch_latest_draft_input","description":"already called","parameters":{"type":"object","properties":{}}}}],
		"tool_choice": "none",
		"response_format": {
			"type": "json_schema",
			"json_schema": {
				"name": "staged_manuscript_6",
				"strict": true,
				"schema": {
					"type": "object",
					"properties": {
						"seg_1": {"type": "string"},
						"seg_2": {"type": "string"},
						"tw_postscript": {"type": "string"}
					},
					"required": ["seg_1", "seg_2", "tw_postscript"],
					"additionalProperties": false
				}
			}
		},
		"messages": [{"role": "user", "content": "开始写作"}]
	}`

	req, _ := http.NewRequest(http.MethodPost, apiSrv.URL+"/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(raw))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected zero retries (exactly 1 upstream call), got %d", upstreamCalls.Load())
	}

	var combined strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		p := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if p == "[DONE]" {
			continue
		}
		var ev struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(p), &ev) == nil && len(ev.Choices) > 0 {
			combined.WriteString(ev.Choices[0].Delta.Content)
		}
	}
	outJSON := combined.String()
	var parsed map[string]string
	if err := json.Unmarshal([]byte(outJSON), &parsed); err != nil {
		t.Fatalf("SSE output is not valid JSON (%v): %q", err, outJSON)
	}
	if parsed["seg_1"] != "<p>第一段第一行\n第一段第二行</p>" || parsed["seg_2"] != "第二段" || parsed["tw_postscript"] != "附言" {
		t.Fatalf("unexpected parsed JSON fields: %+v", parsed)
	}
	if strings.Contains(outJSON, `\u003c`) {
		t.Fatalf("HTML tags should remain unescaped in JSON output: %s", outJSON)
	}
}
